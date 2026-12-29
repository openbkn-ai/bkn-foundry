# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Tools that make and manage schedules."""

import json
from functools import partial
from typing import Literal
from urllib.parse import quote

from langchain_core.tools import StructuredTool, ToolException
from pydantic import BaseModel, Field
from sqlalchemy import select

from app import dao, db
from app.assistant import notify, registry, schedules
from app.assistant.common import account_of, refusals, show, text, tool
from app.assistant.i18n import tr
from app.assistant.tables import ScheduleRow
from app.config import config
from app.core import builtin_tools
from app.core.autonomy import ApprovalCard, ResourceKey, ToolPolicy, Undo
from app.dao import _now_ms


class _Manage(BaseModel):
    action: Literal["list", "change", "pause", "resume", "renew", "delete"]
    schedule_id: str | None = Field(None, description="From list; not needed to list.")
    changes: schedules.Changes | None = Field(None, description="Only for change: what is to be different.")


async def _owned(run: builtin_tools.Run, schedule_id: str | None) -> ScheduleRow:
    async with db.SessionLocal() as session:
        row = await schedules.owned(session, account_of(run), schedule_id or "")
    if row is None:
        raise ToolException("There is no such schedule; call manage_schedules with action list for the ids.")
    return row


def _asked(run: builtin_tools.Run, args: dict) -> schedules.NewSchedule:
    page = run.context
    if args.get("cron") or args.get("run_at"):  # The user may have set one on the card.
        args = {**args, "in_minutes": None}
    return schedules.NewSchedule(**{
        **args, "kn_id": args.get("kn_id") or page.kn_id, "timezone": args.get("timezone") or page.timezone,
    })


def _changes(asked) -> schedules.Changes:
    return schedules.Changes.model_validate(asked or {})


async def _shown(run: builtin_tools.Run, row: ScheduleRow) -> str:
    item = schedules.out(row)
    show(run, "schedules", item, key="schedule_id")
    said = {
        "schedule_id": row.f_schedule_id,
        "status": row.f_status,
        "when": item["recurrence"],
        "next_runs": [schedules.when(at, row.f_timezone) for at in item["next_runs"]],
        "timezone": row.f_timezone,
    }
    if row.f_status == "active" and (off := await notify.off_channels(account_of(run), item["channels"])):
        said["note"] = off
    return json.dumps(said, ensure_ascii=False)


def build(run: builtin_tools.Run) -> list[StructuredTool]:
    async def create_schedule(**args) -> str:
        with refusals():
            row = await schedules.create(account_of(run), _asked(run, args), run.state.get("thread_id"))
        return await _shown(run, row)

    async def manage_schedules(action: str, schedule_id: str | None = None, changes=None) -> str:
        if action == "list":
            async with db.SessionLocal() as session:
                rows = (
                    await session.execute(
                        select(ScheduleRow)
                        .where(
                            ScheduleRow.f_account_id == run.account_id,
                            ScheduleRow.f_account_type == run.account_type,
                            ScheduleRow.f_status != "deleted",
                        )
                        .order_by(ScheduleRow.f_create_time.desc())
                        .limit(50)
                    )
                ).scalars().all()
            for row in rows:
                show(run, "schedules", schedules.out(row), key="schedule_id")
            return json.dumps(
                [
                    {"schedule_id": r.f_schedule_id, "title": r.f_title, "kind": r.f_kind,
                     "trigger": r.f_trigger, "status": r.f_status}
                    for r in rows
                ],
                ensure_ascii=False,
            )
        row = await _owned(run, schedule_id)
        do = {"pause": schedules.pause, "resume": schedules.resume, "renew": schedules.renew,
              "delete": schedules.remove, "change": partial(schedules.change, asked=_changes(changes))}[action]
        with refusals():
            row = await do(account_of(run), row)
        return await _shown(run, row)

    return [
        tool(
            create_schedule, "create_schedule",
            "Set up something to happen at a time (cron or run_at), on an event or to hold a goal: a reminder, "
            "a digest of what was done, runs of an Agent, or optimizing a network.",
            schedules.NewSchedule,
        ),
        tool(
            manage_schedules, "manage_schedules",
            "List, change (time, words, where to tell), pause, resume, renew or delete the user's schedules.", _Manage,
        ),
    ]


# The network and the Agent of a schedule in the user's words, not by their ids.


async def _network(run: builtin_tools.Run, kn_id: str) -> str:
    try:
        return (await registry.TaskContext.of_request(account_of(run)).call(
            "GET", f"{config.BKN_BACKEND_BASE}/knowledge-networks/{quote(kn_id, safe='')}"
        )).get("name") or kn_id
    except (registry.CallFailed, registry.CallTimeout):
        return kn_id


async def _agent(payload: dict) -> str:
    if spec := registry.subagents().get(payload["agent"]):
        return str(spec.summary)
    if payload["agent"] == registry.COMPOSED:
        return payload["role"] or text(*tr("Put together for this"))
    async with db.SessionLocal() as session:
        agent = await dao.get_agent(session, payload["agent_id"])
    return agent.name if agent else payload["agent"]


def _watched(condition: dict) -> str:
    """What a schedule waits for or holds, in the user's words."""
    said = str(schedules.condition_of(condition["name"]).summary)
    said = said.partition(text(*tr(" (")))[0]  # What the model is told of the params.
    params = condition["params"] or {}
    outcomes = {"succeeded": text(*tr("succeeded")), "failed": text(*tr("failed"))}
    named = [
        str(registry.adapters()[value].title) if value in registry.adapters() else outcomes.get(value, str(value))
        for key, value in params.items() if value not in ("any", None) and not key.endswith("_id")  # The reading names it.
    ]
    return text(*tr("{said}: {named}", said=said, named=named)) if named else said


async def _describe_create(run: builtin_tools.Run, args: dict) -> ApprovalCard:
    with refusals():
        row = await schedules.prepare(account_of(run), _asked(run, args))
    payload, condition = row.f_payload, row.f_condition
    impact = []
    if row.f_trigger == "time":
        times = "\n".join(schedules.when(at, row.f_timezone) for at in schedules.next_runs(row))
        impact.append(text(*tr("Runs: ")) + f"{schedules.recurrence(row)} ({row.f_timezone})")
        impact.append(text(*tr("Next: ")) + times)
    else:
        watched = _watched(condition)
        if condition["operator"]:
            watched += f" {condition['operator']} {condition['target']:g}"
        impact.append(text(*tr("Condition: ")) + watched)
        impact.append(text(*tr("Now: ")) + condition["last_text"])
        impact.append(schedules.recurrence(row))
        if condition["weekly_tokens"]:
            impact.append(text(*tr("Weekly budget: ")) + f"{schedules.amount(condition['weekly_tokens'])} token")
    if days := payload.get("days"):
        said = text(*tr("Covers the last {days} days", days=days))
        impact.append(said if row.f_run_at else said + text(*tr(", later ones what is new since")))
    if kn_id := payload.get("kn_id"):
        impact.append(text(*tr("Network: ")) + await _network(run, kn_id))
    if row.f_kind in schedules.AGENT_KINDS:
        impact += [
            text(*tr("Agent: ")) + await _agent(payload),
            payload["budget"],
            text(*tr("Allowed: ")) + payload["scope"],
            {
                "always": text(*tr("Tells you after every run")),
                "on_problem": text(*tr("Tells you only when it finds something or fails")),
                "never": text(*tr("Sends no notice")),
            }[row.f_notify_policy],
        ]
    if payload["channels"]:
        named = {"email": text(*tr("email")), "feishu": text(*tr("Feishu"))}
        impact.append(text(*tr("Also sent by: ")) + text(*tr(", ")).join(map(named.get, payload["channels"])))
    if not row.f_run_at:
        impact.append(text(*tr("Expires: ")) + schedules.when(row.f_expire_time, row.f_timezone))
    return ApprovalCard(
        title=text(*tr("Create the schedule {title}", title=row.f_title)),
        target=payload.get("goal") or payload.get("text"),
        impact=impact,
    )


async def _describe_manage(run: builtin_tools.Run, args: dict) -> ApprovalCard:
    row = await _owned(run, args.get("schedule_id"))
    names = {
        "pause": text(*tr("Pause the schedule")), "resume": text(*tr("Resume the schedule")),
        "renew": text(*tr("Renew the schedule for 90 days")),
        "delete": text(*tr("Delete the schedule")), "list": text(*tr("List schedules")),
        "change": text(*tr("Change the schedule")),
    }
    payload = row.f_payload
    impact = [payload["budget"], text(*tr("Allowed: ")) + payload["scope"]] if "scope" in payload else []
    if args["action"] == "change":
        with refusals():
            fields, said = schedules.changed(row, _changes(args.get("changes")))
        if at := fields.get("f_next_run_time"):
            impact.append(text(*tr("Next run: ")) + schedules.when(at, row.f_timezone))
        impact += [str(value) for value in (fields.get("f_title"), said.get("text")) if value]
    if args["action"] == "renew":
        impact.append(text(*tr("Expires: ")) + schedules.when(_now_ms() + schedules.LIFE_MS, row.f_timezone))
    return ApprovalCard(title=names[args["action"]], target=row.f_title, impact=impact, state={"status": row.f_status})


def _changed(args: dict, result: str) -> list[ResourceKey]:
    if args.get("action") == "list":
        return []
    return [ResourceKey(type="schedule", id=args.get("schedule_id") or json.loads(result)["schedule_id"])]


def _undo_create(_: dict, result: str) -> Undo:
    return Undo(method="DELETE", path=f"/schedules/{json.loads(result)['schedule_id']}")


def _undo_manage(args: dict, _: str) -> Undo | None:
    back = {"pause": ("POST", "/resume"), "resume": ("POST", "/pause"), "delete": ("POST", "/restore"),
            "change": ("POST", "/change-back")}
    if args["action"] not in back:
        return None
    method, path = back[args["action"]]
    return Undo(method=method, path=f"/schedules/{args['schedule_id']}{path}")


POLICIES = {
    # One that sends an Agent out is always confirmed.
    "create_schedule": ToolPolicy(
        lambda args: "L2" if args.get("kind") in ("reminder", "digest") else "L3",
        may_be_unasked=True,
        describe=_describe_create, resources=_changed, undo=_undo_create,
        # Only one of them is there; the other may replace it.
        editable=frozenset({"cron", "run_at"}),
    ),
    # Renewing gives an Agent another 90 days to act while the user is away.
    "manage_schedules": ToolPolicy(
        lambda args: {"list": "L0", "renew": "L3"}.get(args.get("action"), "L2"),
        may_be_unasked=True,
        describe=_describe_manage, resources=_changed, undo=_undo_manage,
    ),
}
