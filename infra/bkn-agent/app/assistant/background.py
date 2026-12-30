# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Runs of an Agent nobody watches: queued, run, paused for the user or for outside work, ended.

A run is one row of the task table and, for each start, one run record like that of any
other execution; its thread is the task's id. It acts with an execution credential held in
memory only, which ends with each part of the run. Single replica, like the rest of the
service: what is queued or running lives in this process.
"""

import asyncio
import contextvars
import copy
import logging
import time
import uuid
import weakref
from collections.abc import Coroutine
from dataclasses import dataclass, field
from datetime import datetime
from typing import Any

from fastapi import HTTPException
from pydantic import BaseModel, Field
from sqlalchemy import delete, func, select

from app import auth, dao, db, observability
from app.assistant import agent_run, approvals, grants, notify, registry, store, targets, usage
from app.assistant.common import day_start, refuse_credentials, text, today
from app.assistant.i18n import tr
from app.assistant.tables import ApprovalRow, AssistantTaskRow, ScheduleRow
from app.auth import Account
from app.commons import locale
from app.config import config
from app.dao import _now_ms
from app.errors import err
from app.extension import OWN_ENTRY_AGENT_IDS
from app.models import AgentOut, TaskRow
from app.public_auth import BUILTIN_AGENT_IDS, authorize_execution, builtin_served
from app.routers import executions, threads

logger = logging.getLogger("bkn-agent.assistant.background")

# How long a run may still get a new credential after the user last had a hand in it.
_GRANTED_FOR_MS = 6 * 3600 * 1000
# A credential with less left than this is replaced before a part starts.
_CREDENTIAL_LEFT_S = 900
# What the runs said is dropped this long after they ended; their answers stay.
_KEEP_THREADS_MS = 24 * 3600 * 1000
_BATCH = 100
# How long a cancelled run may take to stop before its row is closed without it.
_STOPS_WITHIN_S = 5
# How often one looks whether handed-over results were published, and for how long.
_SETTLE_EACH_S = 600
_OPEN_FOR_MS = 90 * 24 * 3600 * 1000


class RunRequest(BaseModel):
    # A name in registry.subagents(), "composed", or the id of an Agent the user may use.
    agent: str
    kn_id: str
    goal: str = Field(max_length=4000)
    title: str = Field(default="", max_length=200)
    # Only for "composed": the part it plays and the query tools it gets.
    role: str = Field(default="", max_length=500)
    tools: list[str] = Field(default_factory=list, max_length=20)


@dataclass
class _Part:
    """A run between two stops."""

    task_id: str
    account: Account
    # 0 asked for just now, 1 by the clock, 2 by an event or a goal.
    priority: int = 0
    grant: grants.Grant | None = None
    # The user's own Authorization, from the moment they decide something: confirmed
    # steps are done as them. Never stored.
    credential: str | None = None
    # What each waiting step gets; None starts the run, or starts it over.
    resume: dict[str, Any] | None = None
    job: asyncio.Task | None = None
    # The user cancelled it, or the service is going down: the row is dealt with elsewhere.
    stopped: bool = False
    # Put aside for outside work, with its credential.
    waits: bool = False
    over: asyncio.Event = field(default_factory=asyncio.Event)


class _Lapsed(Exception):
    """The run went on without its user for longer than they stand behind it."""


_queued: list[_Part] = []
_running: dict[str, _Part] = {}
_waiting: dict[str, _Part] = {}
# Runs an answer is waiting for right now; it tells of them itself.
_watched: set[str] = set()
# Results somebody is taking back or closing right now.
changing: set[str] = set()
_settled_at = -float(_SETTLE_EACH_S)
_closing = False
# Held per account from counting the runs of the day until the new ones are stored.
_sending: weakref.WeakValueDictionary[tuple[str, str], asyncio.Lock] = weakref.WeakValueDictionary()


# ---- What may be sent out ----


@dataclass(frozen=True)
class _Plan:
    spec: registry.SubAgentSpec | None
    agent: AgentOut


def _agent_id(name: str) -> str:
    spec = registry.subagents().get(name)
    return spec.agent_id if spec else registry.WORKER if name == registry.COMPOSED else name


def _no_access() -> registry.Rejected:
    return registry.Rejected(text(*tr("You may not view this network.")))


async def may_view(account: Account, kn_id: str) -> None:
    try:
        await authorize_execution(account, kn_id)
    except HTTPException as exc:
        raise (_no_access() if exc.status_code == 403 else exc) from None


async def _plan(account: Account, request: RunRequest, credential: str | None) -> _Plan:
    """Whether they may view the network is not looked at: bkn-safe says so when it issues
    the credential, and only the run into that network fails."""
    spec = registry.subagents().get(request.agent)
    unknown = registry.Rejected(text(*tr("There is no Agent {agent} you can use.", agent=request.agent)))
    if spec and not registry.served(spec.edition):
        raise registry.Rejected(text(*tr("This needs the {edition} edition.", edition=spec.edition)))
    if spec and spec.task_type == registry.OPTIMIZATION_TASK and not config.ASSISTANT_OPTIMIZER_ENABLED:
        raise registry.Rejected(text(*tr("The administrator turned this off.")))
    if other := set(request.tools) - registry.QUERY_TOOLS:
        allowed = sorted(registry.QUERY_TOOLS)
        raise registry.Rejected(text(*tr(
            "These tools cannot be given: {other}. These can: {allowed}.",
            other=sorted(other), allowed=list(allowed),
        )))
    agent_id = _agent_id(request.agent)
    custom = not spec and request.agent != registry.COMPOSED
    if custom and agent_id in BUILTIN_AGENT_IDS:
        raise unknown
    async with db.SessionLocal() as session:
        agent = await dao.get_agent(session, agent_id)
    if not agent or agent.status != "published" or agent.mode != "chat" or agent_id in OWN_ENTRY_AGENT_IDS:
        raise unknown
    queries = any(ref.get("type") == "context_loader" for ref in agent.tools) or (spec and spec.allowed_tools)
    if not builtin_served(agent_id) or not queries:
        raise unknown
    if custom and not await targets.may_use(account, agent):
        raise unknown
    if spec and spec.authorize:
        await spec.authorize(registry.TaskContext(account, credential), request.kn_id)
    return _Plan(spec, agent)


async def check(account: Account, request: RunRequest) -> None:
    """Raise registry.Rejected unless the user could send this out now: the Agent is
    known, served, usable by them, and they may view the network."""
    await _plan(account, request, auth.caller_token())
    await may_view(account, request.kn_id)


async def _check_day(session, account: Account, more: int) -> None:
    sent = (
        await session.execute(
            select(func.count()).select_from(AssistantTaskRow).where(
                AssistantTaskRow.f_account_id == account.account_id,
                AssistantTaskRow.f_account_type == account.account_type,
                AssistantTaskRow.f_type.in_(store.BACKGROUND),
                AssistantTaskRow.f_create_time >= day_start(today()),
            )
        )
    ).scalar_one()
    if sent + more > config.ASSISTANT_RUNS_PER_DAY:
        raise err(429, "BknAgent.Assistant.RunsLimit", limit=config.ASSISTANT_RUNS_PER_DAY)


async def dispatch(
    account: Account,
    requests: list[RunRequest],
    *,
    origin: str,
    thread_id: str | None = None,
    schedule: ScheduleRow | None = None,
    payload: dict[str, Any] | None = None,
) -> list[AssistantTaskRow]:
    """Queue runs sent out together. Raises registry.Rejected, or the 429 of a used-up
    daily limit. `payload` is added to each run's own (signals to look at). With a
    schedule its standing grant is used and grants.Refused raised; otherwise the
    signed-in user's rights now, and a run bkn-safe refuses is recorded as failed."""
    for request in requests:
        refuse_credentials([request.goal, request.role, request.title])
    ids = [str(uuid.uuid4()) for _ in requests]
    held: dict[str, grants.Grant] = {}
    rows = []
    try:
        if schedule is not None:
            held = {id_: await grants.exchange(schedule.f_grant_id, id_) for id_ in ids}
        credential = held[ids[0]].authorization if held else auth.caller_token()
        plans = [await _plan(account, request, credential) for request in requests]
        lock = _sending.setdefault((account.account_type, account.account_id), asyncio.Lock())
        async with lock:
            async with db.SessionLocal() as session:
                await usage.check_limit(session, account)
                await _check_day(session, account, len(requests))
            for id_, request, plan in zip(ids, requests, plans):
                state = {"status": "queued"}
                if schedule is None:
                    try:
                        held[id_] = await grants.issue(account, request.kn_id, plan.agent.agent_id, id_)
                    except grants.Refused:
                        state = {"status": "failed", "f_detail": str(_no_access())}
                if id_ in held:
                    state["f_external_ref"] = _ref(held[id_])
                rows.append(store.new_row(
                    account,
                    type=plan.spec.task_type if plan.spec else registry.SUBAGENT_TASK,
                    title=request.title or " ".join(request.goal.split())[:60],
                    origin=origin,
                    f_task_id=id_,
                    f_group_id=ids[0] if thread_id and schedule is None else None,
                    f_schedule_id=schedule.f_schedule_id if schedule else None,
                    f_thread_id=thread_id,
                    f_payload={
                        **request.model_dump(exclude={"title"}),
                        "locale": locale.get_effective_locale(),
                        "granted_until": _now_ms() + _GRANTED_FOR_MS,
                        **(payload or {}),
                    },
                    **state,
                ))
            async with db.SessionLocal() as session:
                session.add_all(rows)
                await session.commit()
    except BaseException:
        for grant in held.values():
            await grants.revoke(grant)
        raise
    priority = 0 if schedule is None else 1 if schedule.f_trigger == "time" else 2
    for row in rows:
        if row.f_status == "queued":
            _enqueue(_Part(row.f_task_id, account, priority, held[row.f_task_id]))
    return rows


# ---- The queue ----


def _enqueue(part: _Part) -> None:
    _queued.append(part)
    _pump()


def _pump() -> None:
    """Start what there is room for. Waiting runs take no room."""
    if _closing:
        return
    for part in sorted(_queued, key=lambda p: p.priority):
        if len(_running) >= config.ASSISTANT_RUNS_TOTAL:
            return
        if sum(p.account == part.account for p in _running.values()) >= config.ASSISTANT_RUNS_PER_USER:
            continue
        _queued.remove(part)
        _running[part.task_id] = part
        # A context of its own: an inherited one would make the run a sub-graph of the
        # answer that sent it out.
        part.job = asyncio.get_running_loop().create_task(_run(part), context=contextvars.Context())
        part.job.add_done_callback(lambda _, part=part: _left(part))


def _left(part: _Part) -> None:
    if _running.get(part.task_id) is part:
        del _running[part.task_id]
    part.over.set()
    _pump()


def _live(task_id: str) -> _Part | None:
    return _running.get(task_id) or next((p for p in _queued if p.task_id == task_id), None)


async def wait(task_ids: list[str], timeout_s: float) -> None:
    """Return when none of the runs is queued or running any more, or after timeout_s."""
    _watched.update(task_ids)
    try:
        async with asyncio.timeout(timeout_s):
            for task_id in task_ids:
                if part := _live(task_id):
                    await part.over.wait()
    except TimeoutError:
        pass
    finally:
        _watched.difference_update(task_ids)


# ---- One part of a run ----


async def _run(part: _Part) -> None:
    try:
        await _work(part)
    except _Lapsed:
        await _ask_back(part.task_id)
    except (registry.Rejected, grants.Refused, HTTPException) as exc:
        limit = getattr(exc, "status_code", None) == 429
        await _finish(part.task_id, "failed", f_reason="limit" if limit else None, f_detail=_reason(exc))
    except Exception:
        logger.exception("background run %s failed", part.task_id)
        await _finish(part.task_id, "failed", f_detail=text(*tr("The run failed.")))
    finally:
        if part.grant and not part.waits:
            await grants.revoke(part.grant)


async def apart(work: Coroutine[Any, Any, None]) -> None:
    """Await it in a context of its own: the language and the user it acts as end with it."""
    await asyncio.get_running_loop().create_task(work, context=contextvars.Context())


async def _ask_back(task_id: str) -> None:
    await _hold(
        await _task(task_id), "grant_expired",
        text(*tr("The authorization ran out. Continue to go on.")),
    )


async def _hold(task: AssistantTaskRow, reason: str, detail: str, **fields: Any) -> None:
    """Have the run wait until its user says to go on, and remind them of it."""
    key = f"continue:{uuid.uuid4().hex}"  # Of this wait: a reminder that was closed is not opened again.
    payload = {**(fields.pop("f_payload", None) or task.f_payload), "held": key}
    if not await store.move(
        task.f_task_id, "needs_attention", f_reason=reason, f_detail=detail, f_payload=payload, **fields
    ):
        return
    notify.publish(
        notify.APPROVAL_PENDING, key, [task.f_account_id],
        text(*tr("Waiting for you to continue: {title}", title=task.f_title)),
        params={"title": task.f_title}, link=f"/account/assistant?task={task.f_task_id}",
        action=("review", text(*tr("Review"))), todo=True,
    )


def _released(task: AssistantTaskRow) -> None:
    if key := (task.f_payload or {}).get("held"):
        notify.close(key)


def _ref(grant: grants.Grant | None, run_id: str | None = None) -> dict[str, str]:
    """What a task keeps of the part of its run at work: its record, and the grant it acts
    with, to be withdrawn when this process ends without doing so."""
    held = {"grant_id": grant.grant_id, "grant_run_id": grant.run_id} if grant else {}
    return {**({"run_id": run_id} if run_id else {}), **held}


def _reason(exc: Exception) -> str:
    if isinstance(exc, grants.Refused):
        return str(_no_access())
    if isinstance(exc, HTTPException):
        return exc.detail["detail"] if isinstance(exc.detail, dict) else str(exc.detail)
    return str(exc)


async def _task(task_id: str) -> AssistantTaskRow:
    async with db.SessionLocal() as session:
        return await session.get(AssistantTaskRow, task_id)


async def _authorized(part: _Part, task: AssistantTaskRow) -> None:
    """Have the part hold a credential that lasts, and act with it from here on."""
    old = part.grant
    if old is None or old.expires_at - time.time() < _CREDENTIAL_LEFT_S:
        schedule = None
        if task.f_schedule_id:
            async with db.SessionLocal() as session:
                schedule = await session.get(ScheduleRow, task.f_schedule_id)
        if schedule and schedule.f_grant_id:
            part.grant = await grants.exchange(schedule.f_grant_id, task.f_task_id)
        elif task.f_payload["granted_until"] > _now_ms():
            part.grant = await _issue(part.account, task)
        else:
            raise _Lapsed()
        if old:
            await grants.revoke(old)
    observability.set_context(observability.build_context({
        "x-account-id": part.account.account_id,
        "x-account-type": part.account.account_type,
        "x-bkn-delegation-id": part.grant.grant_id,
    }))
    auth.set_caller_token(part.grant.authorization)


async def _issue(account: Account, task: AssistantTaskRow) -> grants.Grant:
    return await grants.issue(account, task.f_payload["kn_id"], _agent_id(task.f_payload["agent"]), task.f_task_id)


def _context(part: _Part, task: AssistantTaskRow, agent_id: str) -> registry.SubAgentContext:
    async def check_grant() -> None:
        await part.grant.check()

    return registry.SubAgentContext(
        account=part.account,
        task_id=task.f_task_id,
        agent_id=agent_id,
        kn_id=task.f_payload["kn_id"],
        goal=task.f_payload["goal"],
        payload=dict(task.f_payload),
        credential=lambda: part.grant.authorization if part.grant else None,
        check_grant=check_grant,
        result=dict(task.f_result or {}),
        schedule_id=task.f_schedule_id,
        thread_id=task.f_thread_id,
    )


def _source(task: AssistantTaskRow) -> str:
    if task.f_type == registry.OPTIMIZATION_TASK:
        return "optimization"
    return "schedule" if task.f_schedule_id else "subagent"


async def _work(part: _Part) -> None:
    task = await _task(part.task_id)
    locale.set_effective_locale(task.f_payload["locale"])
    begun = {} if task.f_start_time else {"f_start_time": _now_ms()}
    if not await store.move(part.task_id, "running", only_from={"queued", "running"}, f_waiting=None, **begun):
        return  # Cancelled meanwhile.
    if not task.f_start_time:
        # The limit may be used up since the run was queued; one already begun goes on.
        async with db.SessionLocal() as session:
            await usage.check_limit(session, part.account)
    await _authorized(part, task)
    before = (task.f_external_ref or {}).get("run_id")
    await store.keep(part.task_id, f_external_ref=_ref(part.grant, before))
    request = RunRequest.model_validate({**task.f_payload, "title": ""})
    plan = await _plan(part.account, request, part.grant.authorization)
    spec, ctx = plan.spec, _context(part, task, plan.agent.agent_id)
    if spec and spec.prepare_input and "message" not in ctx.payload:
        prepared = await spec.prepare_input(ctx)
        if prepared is None:
            await _succeed(ctx, registry.SubAgentConclusion(
                summary=ctx.result.get("summary") or text(*tr("There was nothing to do.")),
                needs_attention=bool(ctx.result.get("needs_attention")),
            ))
            return
        ctx.payload["message"] = prepared.message
        await store.keep(part.task_id, f_payload=ctx.payload, f_result=ctx.result)

    outcome = await agent_run.run(
        ctx, spec, plan.agent, source=_source(task), credential=part.credential, resume=part.resume
    )
    if part.stopped:
        return
    if outcome.status == "paused":
        await _pause(part, ctx, outcome)
    elif outcome.status != "succeeded":
        await _finish(
            part.task_id, "failed", f_detail=outcome.failure or text(*tr("The run was cut off.")),
            f_payload=ctx.payload, f_external_ref=_ref(part.grant, outcome.run_id),
        )
    else:
        if spec and spec.on_result:
            await spec.on_result(ctx, outcome.conclusion)
        left_out = not spec and any(ref.get("type") != "context_loader" for ref in plan.agent.tools)
        notes = [
            text(*tr("The answer was too long and breaks off at the end.")) if outcome.cut_off else "",
            text(*tr("Some of its tools are not available in the background.")) if left_out else "",
        ]
        await _succeed(
            ctx, outcome.conclusion, f_external_ref=_ref(part.grant, outcome.run_id),
            f_detail=" ".join(filter(None, notes)) or None,
        )


async def _succeed(ctx: registry.SubAgentContext, conclusion: registry.SubAgentConclusion, **fields: Any) -> None:
    await _finish(
        ctx.task_id, "succeeded",
        f_summary=(ctx.result.get("summary") or conclusion.summary)[:1000],
        f_link=ctx.result.get("link"),
        f_payload=ctx.payload,
        f_result={**conclusion.model_dump(exclude={"summary"}), **ctx.result},
        **fields,
    )


async def _pause(part: _Part, ctx: registry.SubAgentContext, outcome: agent_run.Outcome) -> None:
    """Take up one thing the run waits for. What else it waits for asks again once it goes on."""
    kept = {
        "f_payload": ctx.payload, "f_result": ctx.result, "f_external_ref": _ref(part.grant, outcome.run_id)
    }
    waits: dict[str, list[tuple[str, dict]]] = {}
    for id_, value in outcome.waits:
        waits.setdefault(value["kind"], []).append((id_, value))
    if steps := [value for _, value in waits.get("approval", [])][: approvals.MAX_ITEMS]:
        taken = ctx.payload.get("no_ask") or {}
        card = await approvals.create(
            part.account, part.task_id, outcome.run_id,
            [{**step, "used": len(taken.get(step["same_action"], []))} for step in steps], task_id=part.task_id,
        )
        if not await store.move(
            part.task_id, "needs_attention", only_from={"running"}, f_reason="approval", f_detail=None, **kept
        ):
            async with db.SessionLocal() as session:
                await approvals.supersede(session, run_id=outcome.run_id)
                await session.commit()
            return
        first = steps[0]["card"]["title"]
        title = first if len(steps) == 1 else text(*tr("{first} and others, {count} in all", first=first, count=len(steps)))
        notify.publish(
            notify.APPROVAL_PENDING, card.f_approval_id, [part.account.account_id],
            text(*tr("Waiting for you: {title}", title=title)), params={"title": title},
            link=f"/account/assistant?approval={card.f_approval_id}", action=("review", text(*tr("Review"))), todo=True,
        )
    elif held := waits.get("governance"):
        value = held[0][1]
        await _hold(
            await _task(part.task_id), "governance", value["detail"], only_from={"running"},
            f_link=value["link"], **kept,
        )
    else:
        id_, value = waits["wait_external"][0]
        part.waits = True
        _waiting[part.task_id] = part
        if not await store.move(
            part.task_id, "running", only_from={"running"}, f_waiting={"id": id_, "ref": value["ref"]}, **kept
        ):
            await _forget(part.task_id)


async def _forget(task_id: str) -> None:
    """Drop a run put aside, with its credential."""
    if (part := _waiting.pop(task_id, None)) and part.grant:
        await grants.revoke(part.grant)


# ---- The end ----


async def _finish(task_id: str, status: str, **fields: Any) -> bool:
    if status != "succeeded":
        fields |= await _left_behind(task_id)
    if not await store.move(task_id, status, **fields):
        return False
    await _tell(task_id)
    return True


async def _left_behind(task_id: str) -> dict[str, Any]:
    """What a run that ends without a conclusion has done until then, for its user."""
    task = await _task(task_id)
    spec = registry.subagents().get(task.f_payload["agent"])
    if spec is None or spec.on_failure is None:
        return {}
    ctx = _context(_Part(task_id, _account(task)), task, spec.agent_id)
    try:
        await spec.on_failure(ctx)
    except Exception:
        logger.exception("what run %s left behind could not be described", task_id)
    return {"f_result": ctx.result, "f_link": ctx.result.get("link") or task.f_link} if ctx.result else {}


async def _tell(task_id: str) -> None:
    try:
        task = await _task(task_id)
        begun = task.f_start_time or task.f_finish_time
        observability.record_fact(
            "assistant.run.ended", task_id=task_id, type=task.f_type, origin=task.f_origin, status=task.f_status,
            queued_ms=begun - task.f_create_time, lasted_ms=task.f_finish_time - begun,
            input_tokens=task.f_input_tokens, output_tokens=task.f_output_tokens,
        )
        await _ended(task)
    except Exception:
        logger.exception("the end of run %s could not be told", task_id)


async def _ended(task: AssistantTaskRow) -> None:
    from app.assistant import schedules  # It imports this module.

    if task.f_type == registry.OPTIMIZATION_TASK and (task.f_result or {}).get("open"):
        network = task.f_result.get("network") or task.f_payload["kn_id"]
        told = text(*tr("The changes to {network} are ready for review", network=network))
        if task.f_status != "succeeded":
            told = text(*tr("The run on {network} ended early; review its changes", network=network))
        notify.publish(
            notify.OPTIMIZATION_FINISHED, f"optimization:{task.f_task_id}", [task.f_account_id], told,
            params={"network": network, "changes": str(len(task.f_result.get("items") or []))},
            link=f"/account/assistant?task={task.f_task_id}", action=("view_result", text(*tr("View result"))),
            todo=True,
        )
    if task.f_schedule_id:
        await schedules.run_finished(task)
        return
    group = [task]
    if task.f_group_id:
        async with db.SessionLocal() as session:
            group = (
                await session.execute(select(AssistantTaskRow).where(AssistantTaskRow.f_group_id == task.f_group_id))
            ).scalars().all()
    if any(row.f_status in store.UNFINISHED or row.f_task_id in _watched for row in group):
        return
    finished = sum(row.f_status == "succeeded" for row in group)
    failed = sum(row.f_status == "failed" for row in group)
    if (task.f_result or {}).get("open") or not finished + failed:
        return
    group_id = task.f_group_id or task.f_task_id
    link = f"/account/assistant?group={group_id}" if task.f_group_id else f"/account/assistant?task={task.f_task_id}"
    notify.publish(
        notify.GROUP_FINISHED, f"group:{group_id}", [task.f_account_id],
        text(*tr("Background tasks ended: {finished} done, {failed} failed", finished=finished, failed=failed)),
        params={"finished": str(finished), "failed": str(failed)}, link=link,
        action=("view_group", text(*tr("View"))),
    )


# ---- What the user does with a run ----


async def _close_cards(session, task_id: str, status: str) -> None:
    """End the undecided cards of a run, with their reminders."""
    rows = (
        await session.execute(
            select(ApprovalRow).where(ApprovalRow.f_task_id == task_id, ApprovalRow.f_status == "pending")
        )
    ).scalars().all()
    for row in rows:
        row.f_status, row.f_update_time = status, _now_ms()
    await session.commit()
    for row in rows:
        notify.close(row.f_approval_id)


async def _stop(task_id: str) -> None:
    """End what a run that was cancelled still has going."""
    part = _live(task_id)
    if part:
        part.stopped = True
        if part.job:
            part.job.cancel()
            await asyncio.wait({part.job}, timeout=_STOPS_WITHIN_S)
        else:
            _queued.remove(part)
            part.over.set()
            await grants.revoke(part.grant) if part.grant else None
    await _forget(task_id)
    async with db.SessionLocal() as session:
        await _close_cards(session, task_id, "superseded")
        await dao.drop_paused_executions(session, task_id)
        await session.commit()


async def cancel(task: AssistantTaskRow) -> bool:
    """False when the run had ended."""
    if not await store.move(task.f_task_id, "cancelled"):
        return False
    _released(task)
    await _stop(task.f_task_id)
    if left := await _left_behind(task.f_task_id):  # Only now does nothing add to it any more.
        await store.keep(task.f_task_id, **left)
    await _tell(task.f_task_id)
    return True


async def settle(task: AssistantTaskRow, ctx: registry.TaskContext) -> AssistantTaskRow:
    """Close a result its user published or dropped on another page. Unchanged when that
    cannot be told now."""
    spec = registry.subagents().get((task.f_payload or {}).get("agent"))
    if task.f_task_id in changing or not (task.f_result or {}).get("open") or not (spec and spec.settle):
        return task
    changing.add(task.f_task_id)
    try:
        now = await spec.settle(ctx, copy.deepcopy(task.f_result))
        if now is None:
            return task
        await store.keep(task.f_task_id, f_result=now)
    except (registry.Rejected, registry.CallFailed, registry.CallTimeout) as exc:
        logger.info("how the result of run %s stands was not read: %s", task.f_task_id, exc)
        return task
    finally:
        changing.discard(task.f_task_id)
    if not now.get("open"):
        notify.close(f"optimization:{task.f_task_id}")
    return await _task(task.f_task_id)


async def settle_away(task: AssistantTaskRow) -> AssistantTaskRow:
    """The same without its user, in the run's own language."""
    locale.set_effective_locale(task.f_payload["locale"])
    return await settle(task, registry.TaskContext(_account(task)))


async def _granted(account: Account, task: AssistantTaskRow) -> grants.Grant:
    try:
        return await _issue(account, task)
    except grants.Refused:
        raise err(403, "BknAgent.Execution.Forbidden") from None


async def decide(session, account: Account, card: ApprovalRow, decisions: dict, no_ask: bool = False) -> bool:
    """Take a decision and let the run go on in the background; False when somebody
    decided first or it is too late. With `no_ask` later steps of the kinds approved here
    are taken without asking."""
    task = await store.owned(session, account, card.f_task_id)
    if task is None or task.f_status != "needs_attention" or task.f_reason != "approval":
        return False
    # Before the card is decided: without a credential the run could not go on.
    grant = await _granted(account, task)
    payload = {**task.f_payload, "granted_until": _now_ms() + _GRANTED_FOR_MS}
    if no_ask:
        refused, approved = (
            {
                item["same_action"] for item in card.f_items
                if item.get("same_action") and (decisions[item["item_id"]]["type"] == "reject") is no
            }
            for no in (True, False)
        )
        # A kind the user turned down on this very card is asked about again.
        kinds = {**(payload.get("no_ask") or {}), **{kind: [] for kind in sorted(approved)}}
        payload["no_ask"] = {kind: taken for kind, taken in kinds.items() if kind not in refused}
    if not (
        await approvals.decide(session, card, decisions, account)
        and await store.move(task.f_task_id, "queued", only_from={"needs_attention"}, f_payload=payload)
    ):
        await grants.revoke(grant)
        return False
    notify.close(card.f_approval_id)
    _enqueue(_Part(task.f_task_id, account, 0, grant, auth.caller_token(), decisions))
    return True


async def go_on(account: Account, task: AssistantTaskRow) -> bool:
    """Continue a run that a restart, a lapsed authorization or an approval given
    elsewhere holds up; False when it does not wait for that."""
    if task.f_status != "needs_attention" or task.f_reason not in store.CONTINUABLE:
        return False
    grant = await _granted(account, task)
    payload = {**task.f_payload, "granted_until": _now_ms() + _GRANTED_FOR_MS}
    outside = task.f_reason == "grant_expired" and task.f_waiting
    resume = None
    if task.f_reason == "governance":
        async with db.SessionLocal() as session:
            cards = await approvals.of_thread(session, task.f_task_id)
        resume = {item["item_id"]: "again" for card in cards for item in card.f_items if item["state"] == "held"}
    if not await store.move(
        task.f_task_id, "running" if outside else "queued", only_from={"needs_attention"}, f_payload=payload
    ):
        await grants.revoke(grant)
        return False
    _released(task)
    part = _Part(task.f_task_id, account, 0, grant, auth.caller_token(), resume)
    if outside:
        part.waits = True
        _waiting[part.task_id] = part
    else:
        _enqueue(part)
    return True


async def rerun(account: Account, task: AssistantTaskRow) -> AssistantTaskRow | None:
    """The same run once more, as a new one; None when it did not fail and was not cancelled."""
    if task.f_type not in store.BACKGROUND or task.f_status not in ("failed", "cancelled"):
        return None
    request = RunRequest.model_validate({**task.f_payload, "title": task.f_title})
    rows = await dispatch(
        account, [request], origin="assistant", thread_id=task.f_thread_id,
        payload={"cursor": task.f_payload["cursor"]} if "cursor" in task.f_payload else None,
    )
    return rows[0]


async def drop_outputs(session, account: Account, thread_id: str) -> None:
    """Forget what the ended runs a conversation sent out said; their cards stay. The caller commits."""
    rows = (
        await session.execute(
            select(AssistantTaskRow).where(
                AssistantTaskRow.f_account_id == account.account_id,
                AssistantTaskRow.f_account_type == account.account_type,
                AssistantTaskRow.f_thread_id == thread_id,
                AssistantTaskRow.f_type.in_(store.BACKGROUND),
                AssistantTaskRow.f_status.in_(registry.FINISHED),
            )
        )
    ).scalars().all()
    for row in rows:
        await threads._delete_thread(session, row.f_task_id)
        row.f_external_ref = None
    # Every part of a run has a record of its own, under the run's own thread.
    await session.execute(delete(TaskRow).where(TaskRow.f_parent_thread_id.in_([row.f_task_id for row in rows])))


# ---- The clock ----


async def _select(*where, limit: int | None = None) -> list[AssistantTaskRow]:
    async with db.SessionLocal() as session:
        query = select(AssistantTaskRow).where(*where).order_by(AssistantTaskRow.f_update_time).limit(limit)
        return list((await session.execute(query)).scalars())


def _account(task: AssistantTaskRow) -> Account:
    return Account(task.f_account_id, task.f_account_type)


async def recover() -> None:
    """At startup: say of what the last process left behind that it stopped. It waits for
    its user, who may not want it done again."""
    global _closing
    _closing = False
    try:
        await apart(_recover())
    except Exception:
        logger.exception("background runs of the last process could not be taken up; startup continues")


async def _recover() -> None:
    mine = AssistantTaskRow.f_type.in_(store.BACKGROUND)
    for task in await _select(mine, AssistantTaskRow.f_status.in_(("queued", "running"))):
        # Its credential was in the memory of that process.
        if grant_id := (task.f_external_ref or {}).get("grant_id"):
            await grants.revoke(grants.Grant(grant_id, task.f_external_ref["grant_run_id"], "", 0))
        if not task.f_waiting:  # tick() asks after the outside work.
            await _interrupted(task)
    asked = await _select(mine, AssistantTaskRow.f_status == "needs_attention", AssistantTaskRow.f_reason == "approval")
    async with db.SessionLocal() as session:
        cards = await store.pending_cards(session, [task.f_task_id for task in asked])
    for task in asked:
        if task.f_task_id not in cards:  # Decided just before the process ended.
            await _interrupted(task)
    # A start whose answer never came: the work may be there.
    for task in await _select(~mine, AssistantTaskRow.f_status == "starting"):
        await store.move(task.f_task_id, "unknown", only_from={"starting"})


async def _interrupted(task: AssistantTaskRow) -> None:
    locale.set_effective_locale(task.f_payload["locale"])
    async with db.SessionLocal() as session:
        steps = await approvals.steps_of(session, task.f_task_id)
    if step := next((one for one in steps if one["state"] == "running"), None):
        name = step["title"]
        await _hold(
            task, "restart",
            text(*tr(
                "The service restarted while “{name}” was running, so its outcome is unknown. Look at its record "
                "before you continue.",
                name=name,
            )),
            **({"f_link": step["record_link"]} if step["record_link"] else {}),
        )
        return
    await _hold(
        task, "restart", text(*tr("Interrupted by a restart of the service. You can continue it."))
    )


async def _expired(task_id: str) -> None:
    async with db.SessionLocal() as session:
        await _close_cards(session, task_id, "expired")
    locale.set_effective_locale((await _task(task_id)).f_payload["locale"])
    observability.record_fact("assistant.approval.expired", task_id=task_id)
    await _finish(task_id, "cancelled", f_detail=text(*tr("Nobody confirmed it in time.")))
    await _stop(task_id)


async def tick() -> None:
    """Once a minute: ask after outside work, end cards nobody decided, see which results
    were published meanwhile, drop what old runs said."""
    global _settled_at
    mine = AssistantTaskRow.f_type.in_(store.BACKGROUND)
    waiting = [
        task for task in await _select(mine, AssistantTaskRow.f_status == "running")
        if task.f_waiting and _live(task.f_task_id) is None
    ]
    room = asyncio.Semaphore(5)

    async def one(work):
        async with room:
            await apart(work)

    await asyncio.gather(*(one(_poll(task)) for task in waiting))
    if time.monotonic() - _settled_at >= _SETTLE_EACH_S:
        _settled_at = time.monotonic()
        ended = await _select(
            AssistantTaskRow.f_type == registry.OPTIMIZATION_TASK, AssistantTaskRow.f_status.in_(registry.FINISHED),
            AssistantTaskRow.f_finish_time > _now_ms() - _OPEN_FOR_MS,
        )
        await asyncio.gather(*(one(settle_away(task)) for task in ended if (task.f_result or {}).get("open")))

    async with db.SessionLocal() as session:
        late = (
            await session.execute(
                select(ApprovalRow.f_task_id).where(
                    ApprovalRow.f_run_kind == "background", ApprovalRow.f_status == "pending",
                    ApprovalRow.f_expire_time <= _now_ms(),
                ).limit(_BATCH)
            )
        ).scalars().all()
    for task_id in late:
        await apart(_expired(task_id))

    for task in await _select(
        mine, AssistantTaskRow.f_status.in_(registry.FINISHED), AssistantTaskRow.f_checked_time.is_(None),
        AssistantTaskRow.f_finish_time < _now_ms() - _KEEP_THREADS_MS,
        AssistantTaskRow.f_update_time > _now_ms() - 30 * _KEEP_THREADS_MS, limit=_BATCH,
    ):
        try:
            async with db.SessionLocal() as session:
                await threads._delete_thread(session, task.f_task_id)
                await session.commit()
            await store.keep(task.f_task_id, f_checked_time=_now_ms())
        except Exception as exc:  # Busy or unreachable: the next time.
            logger.warning("the thread of run %s was not deleted: %s", task.f_task_id, type(exc).__name__)


async def _poll(task: AssistantTaskRow) -> None:
    """Ask after the outside work a run waits for, and let the run go on when it is over."""
    locale.set_effective_locale(task.f_payload["locale"])
    part = _waiting.setdefault(task.f_task_id, _Part(task.f_task_id, _account(task), waits=True))
    try:
        await _authorized(part, task)
        await part.grant.check()
        ctx = _context(part, task, _agent_id(task.f_payload["agent"]))
        said = await registry.subagents()[task.f_payload["agent"]].poll_external(ctx, task.f_waiting["ref"])
    except _Lapsed:
        await _ask_back(task.f_task_id)
        await _forget(task.f_task_id)
        return
    except (grants.Refused, registry.Rejected, KeyError) as exc:
        await _finish(
            task.f_task_id, "failed",
            f_detail=text(*tr("What it needs was turned off.")) if isinstance(exc, KeyError) else _reason(exc),
        )
        await _forget(task.f_task_id)
        return
    except Exception as exc:  # Unreachable: asked again in a minute.
        logger.warning("the work run %s waits for was not read: %s", task.f_task_id, type(exc).__name__)
        return
    if ctx.payload != task.f_payload:
        await store.keep(task.f_task_id, f_payload=ctx.payload)
    # Cancelled while asking: its credential is gone.
    if said is not None and _waiting.pop(task.f_task_id, None) is part:
        _enqueue(_Part(part.task_id, part.account, 0, part.grant, part.credential, {task.f_waiting["id"]: said}))


async def shutdown() -> None:
    """Stop what runs here; recover() finds the rows as they are."""
    global _closing
    _closing = True
    # The chat runs whose readers may be gone too.
    await executions.shutdown()
    jobs = [part.job for part in _running.values()]
    for part in _running.values():
        part.stopped = True
        part.job.cancel()
    await asyncio.gather(*jobs, return_exceptions=True)
    for part in [*_queued, *_waiting.values()]:
        if part.grant:
            await grants.revoke(part.grant)
    _queued.clear()
    _waiting.clear()
