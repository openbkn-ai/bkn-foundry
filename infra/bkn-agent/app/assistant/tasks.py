# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Work of other services: start it, read how it stands, cancel it, take it back.

Nothing polls in the background: rows are refreshed when someone reads them, with
that reader's own credential and no model call.
"""

import asyncio
import json
import logging
import uuid
from datetime import datetime
from typing import Any, Awaitable, Iterable

from sqlalchemy import and_, case, func, or_, select, update
from sqlalchemy.exc import IntegrityError

from app import db, observability
from app.assistant import registry, store
from app.assistant.common import text
from app.assistant.i18n import tr
from app.assistant.tables import AssistantTaskRow
from app.auth import Account
from app.config import config
from app.dao import _now_ms
from app.errors import bad_request

logger = logging.getLogger("bkn-agent.tasks")

_REFRESHED = ("starting", "running", "needs_attention", "unknown")
_MOST = 20
_AGAIN_MS = 10_000
_AT_ONCE = 5
_CALL_S = 3.0
_ALL_S = 12.0
# A start still unanswered after this was interrupted: its own call gives up after 30 s.
_STARTING_MS = 60_000
_LOST_MS = 120_000
_NOTIFIED_MS = 7 * 24 * 3600 * 1000


def _usable(task_type: str) -> registry.TaskAdapter | None:
    adapter = registry.adapters().get(task_type)
    return adapter if adapter and registry.served(adapter.edition) else None


def _mine(account: Account) -> tuple:
    return (
        AssistantTaskRow.f_account_id == account.account_id,
        AssistantTaskRow.f_account_type == account.account_type,
    )


async def _read(task_id: str) -> AssistantTaskRow:
    async with db.SessionLocal() as session:
        return await session.get(AssistantTaskRow, task_id)


async def changed(row: AssistantTaskRow, external_ref: dict | None = None) -> None:
    """Note what a task's work changed, for the pages that show it."""
    adapter = registry.adapters().get(row.f_type)
    if not adapter or not adapter.resources:
        return
    try:
        keys = adapter.resources(row.f_payload or {}, external_ref or row.f_external_ref or {})
        await store.record_changes(row.f_task_id, keys)
    except Exception:  # The task stands; a page that is not told reloads later.
        logger.exception("the changes of task %s could not be described", row.f_task_id)


def _reason(state: registry.TaskState) -> str | None:
    return (state.reason or "executor") if state.status == "needs_attention" else None


async def _apply(row: AssistantTaskRow, state: registry.TaskState, **fields: Any) -> None:
    """Move an unfinished row to what its executor says, unless something else moved it."""
    values = {
        "f_reason": _reason(state),
        "f_detail": state.detail,
        "f_link": state.link or row.f_link,
        **fields,
    }
    if state.status == row.f_status and all(getattr(row, key) == value for key, value in values.items()):
        return
    if await store.move(row.f_task_id, state.status, only_from={row.f_status}, **values):
        if state.status in registry.FINISHED:
            await changed(row, values.get("f_external_ref"))


# ---- Start ----


def _proposal(row: AssistantTaskRow) -> registry.Proposal:
    return registry.Proposal(title=row.f_title, payload=row.f_payload or {}, link=row.f_link)


async def _take_over(row: AssistantTaskRow, started: registry.Started) -> None:
    state = started.state
    if state.status is None:
        state = state.model_copy(update={"status": "running"})
    await _apply(row, state, f_external_ref=started.external_ref)


async def start(
    account: Account, adapter: registry.TaskAdapter, proposal: registry.Proposal, thread_id: str | None
) -> tuple[AssistantTaskRow, bool]:
    """Start what was prepared, once. False when an earlier start of the same is
    still not known to have failed, and its row is returned instead."""
    async with db.SessionLocal() as session:
        unsure = list(
            (
                await session.execute(
                    select(AssistantTaskRow).where(
                        *_mine(account),
                        AssistantTaskRow.f_type == adapter.type,
                        AssistantTaskRow.f_status.in_(("starting", "unknown")),
                    )
                )
            ).scalars()
        )
    for row in unsure:
        if row.f_payload != proposal.payload:
            continue
        await _refresh([row], account)
        row = await _read(row.f_task_id)
        if row.f_status != "failed":
            return row, False

    row = store.new_row(
        account, type=adapter.type, title=proposal.title, status="starting", origin="assistant",
        f_payload=proposal.payload, f_payload_version=adapter.payload_version, f_link=proposal.link,
        f_thread_id=thread_id, f_start_time=_now_ms(),
    )
    async with db.SessionLocal() as session:
        session.add(row)
        await session.commit()
    ctx = registry.TaskContext.of_request(account)
    try:
        await _take_over(row, await adapter.start(ctx, proposal))
    except registry.Rejected as exc:
        await store.move(row.f_task_id, "failed", f_detail=str(exc))
    except Exception as exc:
        status = exc.status if isinstance(exc, registry.CallFailed) else 500
        if status < 500:
            await store.move(row.f_task_id, "failed", f_detail=refusal(exc))
        else:
            # No clear answer: it may have gone through, so look and never send it again.
            if not isinstance(exc, (registry.CallTimeout, registry.CallFailed)):
                logger.exception("start of task %s ended without a result", row.f_task_id)
            await store.move(row.f_task_id, "unknown")
            try:
                found = await adapter.reconcile(ctx, proposal, row.f_start_time)
                if found:
                    await _take_over(await _read(row.f_task_id), found)
            except Exception as again:
                logger.warning("could not look for the work of task %s: %s", row.f_task_id, again)
    row = await _read(row.f_task_id)
    observability.record_fact("assistant.task.started", type=row.f_type, status=row.f_status)
    return row, True


def refusal(exc: Exception) -> str:
    """Why a service did not do what it was asked, in words for the user."""
    if isinstance(exc, registry.Rejected):
        return str(exc)
    if not isinstance(exc, registry.CallFailed):
        return text(*tr("The service did not answer; try again later."))
    said = {
        401: text(*tr("Your sign-in has expired; sign in again.")),
        403: text(*tr("You do not have permission to do this.")),
        404: text(*tr("It does not exist or was deleted.")),
        409: text(*tr("It changed in the meantime; ask again.")),
    }.get(exc.status, text(*tr("The service refused the request.")))
    return f"{said} {exc.detail}".strip()


# ---- Refresh on read ----


async def _status(ctx: registry.TaskContext, adapter: registry.TaskAdapter, row: AssistantTaskRow) -> Any:
    """What the executor says of a row: a TaskState, or for a start without an
    answer the Started it led to, or None."""
    if not row.f_external_ref:
        return await adapter.reconcile(ctx, _proposal(row), row.f_start_time or row.f_create_time)
    try:
        return await adapter.status(ctx, row.f_external_ref)
    except registry.CallFailed as exc:
        if exc.status == 403:  # What was read of it before is not shown any more.
            return registry.TaskState(status=row.f_status, detail=text(*tr("No permission")))
        if exc.status != 404:
            raise
        return registry.TaskState(status="failed", detail=text(*tr("The task no longer exists.")))


async def _bounded(reads: dict[Any, Awaitable]) -> tuple[dict, set]:
    """Run the reads a few at a time within one time limit: the answers by key, and
    the keys that failed or ran out of time."""
    if not reads:
        return {}, set()
    slots = asyncio.Semaphore(_AT_ONCE)

    async def one(read):
        async with slots:
            return await read

    tasks = {asyncio.create_task(one(read)): key for key, read in reads.items()}
    done, late = await asyncio.wait(tasks, timeout=_ALL_S)
    for task in late:
        task.cancel()
    await asyncio.gather(*late, return_exceptions=True)
    for read in reads.values():
        read.close()  # One that never got a slot.
    answers, failed = {}, {tasks[task] for task in late}
    for task in done:
        if error := task.exception():
            logger.info("could not read %s: %s", tasks[task], error)
            failed.add(tasks[task])
        else:
            answers[tasks[task]] = task.result()
    return answers, failed


async def _claim(rows: Iterable[AssistantTaskRow]) -> list[AssistantTaskRow]:
    """The rows not looked at in the last few seconds, now marked as looked at."""
    now, claimed = _now_ms(), []
    async with db.SessionLocal() as session:
        for row in rows:
            result = await session.execute(
                update(AssistantTaskRow)
                .where(
                    AssistantTaskRow.f_task_id == row.f_task_id,
                    or_(
                        AssistantTaskRow.f_checked_time.is_(None),
                        AssistantTaskRow.f_checked_time <= now - _AGAIN_MS,
                    ),
                )
                .values(f_checked_time=now)
            )
            if result.rowcount == 1:
                claimed.append(row)
        await session.commit()
    return claimed


async def _refresh(
    rows: list[AssistantTaskRow], account: Account, more: dict[Any, Awaitable] | None = None,
    ctx: registry.TaskContext | None = None,
) -> tuple[dict, set]:
    """Bring the rows up to date, as the signed-in user unless `ctx` says otherwise. `more`
    is read within the same limits; returns its answers, and the keys of everything that
    could not be read."""
    now = _now_ms()
    looked = []
    for row in rows:
        adapter = _usable(row.f_type)
        if row.f_type in store.BACKGROUND or not adapter or not (adapter.status and adapter.reconcile):
            continue
        if row.f_status == "starting" and now - (row.f_start_time or row.f_create_time) < _STARTING_MS:
            continue
        looked.append(row)
    looked = await _claim(looked)
    ctx = ctx or registry.TaskContext.of_request(account, _CALL_S)
    by_id = {row.f_task_id: row for row in looked}
    reads = {row.f_task_id: _status(ctx, _usable(row.f_type), row) for row in looked}
    answers, failed = await _bounded(reads | (more or {}))
    for task_id, row in by_id.items():
        if task_id in failed:
            continue
        answer = answers.pop(task_id)
        if isinstance(answer, registry.TaskState):
            if answer.status is None:
                failed.add(task_id)
            else:
                await _apply(row, answer)
        elif answer is not None:
            await _take_over(row, answer)
        elif now - (row.f_start_time or row.f_create_time) >= _LOST_MS:
            lost = text(*tr("The start led to nothing; ask again."))
            await _apply(row, registry.TaskState(status="failed", detail=lost))
        elif row.f_status == "starting":
            await _apply(row, registry.TaskState(status="unknown"))
    return answers, failed


async def refresh_one(account: Account, row: AssistantTaskRow) -> set[str]:
    """Bring one task up to date; returns its id when it could not be read."""
    _, failed = await _refresh([row] if row.f_status in _REFRESHED else [], account)
    return failed


async def refresh_away(account: Account, task_type: str) -> None:
    """Bring the user's tasks of one type up to date while they are not here."""
    async with db.SessionLocal() as session:
        rows = (
            await session.execute(
                select(AssistantTaskRow)
                .where(*_mine(account), AssistantTaskRow.f_type == task_type, AssistantTaskRow.f_status.in_(_REFRESHED))
                .order_by(AssistantTaskRow.f_update_time.desc())
                .limit(_MOST)
            )
        ).scalars().all()
    await _refresh(list(rows), account, ctx=registry.TaskContext(account, timeout_s=_CALL_S))


async def _add_found(
    account: Account, type: str, external_ref: dict, *, title: str, state: registry.TaskState,
    at: int | None,
) -> None:
    """Work the user started on a page: a row of its own, unless one tracks it already."""
    async with db.SessionLocal() as session:
        rows = (
            await session.execute(
                select(AssistantTaskRow).where(*_mine(account), AssistantTaskRow.f_type == type)
            )
        ).scalars().all()
    tracked = next((row for row in rows if row.f_external_ref == external_ref), None)
    if tracked:
        if state.status in registry.FINISHED and tracked.f_status in store.UNFINISHED:
            await _apply(tracked, state)
        return
    # A start of this type whose answer is missing may be this very work.
    if any(row.f_status in ("starting", "unknown") for row in rows):
        return
    finished = state.status in registry.FINISHED
    key = json.dumps([account.account_type, account.account_id, type, external_ref], sort_keys=True)
    at = at or _now_ms()
    row = store.new_row(
        account, type=type, title=title, status=state.status or "running", origin="page",
        f_task_id=str(uuid.uuid5(uuid.NAMESPACE_URL, key)), f_external_ref=external_ref,
        f_reason=_reason(state), f_detail=state.detail, f_link=state.link, f_create_time=at, f_start_time=at,
        f_checked_time=_now_ms(), **({"f_finish_time": at} if finished else {}),
    )
    async with db.SessionLocal() as session:
        session.add(row)
        try:
            await session.commit()
        except IntegrityError:  # Another read added it just now.
            pass


async def _notifications(ctx: registry.TaskContext) -> list[dict]:
    url = f"{config.BKN_NOTIFY_URL.rstrip('/')}/api/notify/v1/me/notifications"
    return (await ctx.call("GET", url, params={"limit": 50}))["entries"]


async def _add_notified(account: Account, notifications: list[dict]) -> None:
    kinds = registry.notification_kinds()
    for told in notifications:
        kind = kinds.get(told.get("kind"))
        if not kind:
            continue
        at = int(datetime.fromisoformat(told["created_at"]).timestamp() * 1000)
        ref = kind.external_ref(told)
        if not ref or at < _now_ms() - _NOTIFIED_MS:
            continue
        if kind.status == "needs_attention" and told.get("closed_at"):
            continue  # What waited is over.
        await _add_found(
            account, kind.task_type, ref, title=told.get("fallback_title") or kind.task_type,
            state=registry.TaskState(status=kind.status, link=told.get("link")), at=at,
        )


async def refresh(account: Account) -> tuple[list[str], set[str]]:
    """Bring the user's tasks up to date and take in what they started on a page.
    Returns the sources that could not be read, by the name the user knows, and the
    ids of the tasks whose state may be out of date."""
    async with db.SessionLocal() as session:
        rows = list(
            (
                await session.execute(
                    select(AssistantTaskRow)
                    .where(
                        *_mine(account),
                        AssistantTaskRow.f_status.in_(_REFRESHED),
                        AssistantTaskRow.f_type.not_in(store.BACKGROUND),
                    )
                    .order_by(AssistantTaskRow.f_update_time.desc())
                    .limit(_MOST)
                )
            ).scalars()
        )
    ctx = registry.TaskContext.of_request(account, _CALL_S)
    listed = {
        adapter.type: adapter for adapter in registry.adapters().values()
        if adapter.list_running and registry.served(adapter.edition)
    }
    more: dict[Any, Awaitable] = {kind: adapter.list_running(ctx) for kind, adapter in listed.items()}
    if config.BKN_NOTIFY_URL and registry.notification_kinds():
        more["notifications"] = _notifications(ctx)
    answers, failed = await _refresh(rows, account, more)
    for kind, adapter in listed.items():
        for work in answers.get(kind, []):
            await _add_found(
                account, kind, work.external_ref, title=work.title, state=work.state, at=work.started_at
            )
    missing = [str(adapter.title) for kind, adapter in listed.items() if kind in failed]
    try:
        if "notifications" in failed:
            raise registry.CallTimeout("notifications")
        await _add_notified(account, answers.get("notifications", []))
    except Exception:
        logger.warning("notifications could not be read", exc_info=True)
        missing.append(text(*tr("in-app notifications")))
    return missing, failed


# ---- Read ----


async def listing(
    session, account: Account, *, statuses: list[str] | None = None, group_id: str | None = None,
    type: str | None = None, schedule_id: str | None = None, limit: int = _MOST, cursor: str | None = None,
) -> dict:
    """A page of the user's tasks, those waiting for them first, then newest first."""
    where = [*_mine(account)]
    if statuses:
        where.append(AssistantTaskRow.f_status.in_(statuses))
    for column, value in (
        (AssistantTaskRow.f_group_id, group_id),
        (AssistantTaskRow.f_type, type),
        (AssistantTaskRow.f_schedule_id, schedule_id),
    ):
        if value:
            where.append(column == value)
    total = (await session.execute(select(func.count()).select_from(AssistantTaskRow).where(*where))).scalar_one()
    rank = case((AssistantTaskRow.f_status == "needs_attention", 0), else_=1)
    created, ident = AssistantTaskRow.f_create_time, AssistantTaskRow.f_task_id
    if cursor:
        try:
            last_rank, at, last_id = json.loads(cursor)
            if not (isinstance(last_rank, int) and isinstance(at, int) and isinstance(last_id, str)):
                raise ValueError(cursor)
        except (ValueError, TypeError):
            raise bad_request("BknAgent.ParamError.FormatError") from None
        older = or_(created < at, and_(created == at, ident < last_id))
        where.append(or_(rank > last_rank, and_(rank == last_rank, older)))
    rows = list(
        (
            await session.execute(
                select(AssistantTaskRow).where(*where).order_by(rank, created.desc(), ident.desc()).limit(limit + 1)
            )
        ).scalars()
    )
    more, rows = len(rows) > limit, rows[:limit]
    last = rows[-1] if more else None
    return {
        "entries": rows,
        "total": total,
        "next_cursor": json.dumps(
            [0 if last.f_status == "needs_attention" else 1, last.f_create_time, last.f_task_id]
        )
        if last
        else None,
    }


# ---- Cancel and take back ----


async def cancel(account: Account, row: AssistantTaskRow) -> bool:
    """Ask the executor to stop work of another service; False when it cannot be.
    Raises CallFailed, CallTimeout or Rejected."""
    adapter = _usable(row.f_type)
    if not (adapter and adapter.cancel and row.f_external_ref and row.f_status in store.UNFINISHED - {"unknown"}):
        return False
    state = await adapter.cancel(registry.TaskContext.of_request(account), row.f_external_ref)
    if state.status is not None:
        await _apply(row, state)
    return True


async def undo(account: Account, row: AssistantTaskRow) -> bool:
    """Take a start back; False when it cannot be, a day after it at the latest.
    Raises CallFailed, CallTimeout or Rejected."""
    adapter = _usable(row.f_type)
    if not adapter or "undo" not in store.out(row)["actions"]:
        return False
    await adapter.undo(registry.TaskContext.of_request(account), row.f_external_ref or {})
    if await store.move(row.f_task_id, "cancelled", only_from={"succeeded"}, f_detail=text(*tr("Undone"))):
        await changed(row)
    observability.record_fact("assistant.task.undone", type=row.f_type)
    return True
