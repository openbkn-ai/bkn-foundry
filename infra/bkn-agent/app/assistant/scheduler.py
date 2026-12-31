# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The one loop behind everything that happens while no request is running."""

import asyncio
import logging
import time

from fastapi import HTTPException
from sqlalchemy import func, select, update

from app import db, observability
from app.assistant import (
    background, cleanup, extraction, grants, history, notify, registry, schedules, store, usage,
)
from app.assistant.common import today
from app.assistant.i18n import tr
from app.assistant.tables import AssistantTaskRow, MessageRecipientRow, ScheduleRow
from app.auth import Account
from app.commons import locale
from app.config import config
from app.dao import _now_ms

logger = logging.getLogger("bkn-agent.scheduler")

_BATCH = 100
_AT_ONCE = 5
_loop: asyncio.Task | None = None
# Models are asked there: on its own, so that nothing due waits for an answer.
_extracting: asyncio.Task | None = None
# The credential each standing grant was last turned into, kept while it lasts.
_credentials: dict[str, grants.Grant] = {}


def start() -> None:
    """Called once at startup; does nothing when it already runs."""
    global _loop
    if _loop is None or _loop.done():
        _loop = asyncio.get_running_loop().create_task(_run())


async def stop() -> None:
    """Called at shutdown."""
    global _loop, _extracting
    running = [task for task in (_loop, _extracting) if task]
    for task in running:
        task.cancel()
    await asyncio.gather(*running, return_exceptions=True)
    _loop = _extracting = None


async def _run() -> None:
    global _extracting
    background_at, cleaned = 0.0, None
    while True:
        await _guarded(tick)
        if time.monotonic() - background_at >= 60:
            background_at = time.monotonic()
            await _guarded(background.tick)
        if _extracting is None or _extracting.done():
            _extracting = asyncio.get_running_loop().create_task(_guarded(extraction.tick))
        if cleaned != today():
            cleaned = today()
            await _guarded(cleanup.run)
        await asyncio.sleep(config.ASSISTANT_SCHEDULER_TICK_S)


async def _guarded(job, *args) -> None:
    try:
        await job(*args)
    except Exception:
        logger.exception("%s failed", job.__name__)


async def _active(*where) -> list[ScheduleRow]:
    async with db.SessionLocal() as session:
        query = select(ScheduleRow).where(ScheduleRow.f_status == "active", *where)
        return list((await session.execute(query)).scalars())


def _turned_off(row: ScheduleRow) -> bool:
    """By the administrator, for everyone: it stays due until it is turned on again."""
    return (row.f_trigger != "time" and not config.ASSISTANT_EVENTS_ENABLED) or (
        row.f_kind == "kn_optimize" and not config.ASSISTANT_OPTIMIZER_ENABLED
    )


async def tick() -> None:
    """Expire what ran out, then take up what is due."""
    now, room = _now_ms(), asyncio.Semaphore(_AT_ONCE)
    for row in await _active(ScheduleRow.f_expire_time <= now + schedules.EXPIRY_NOTICE_MS):
        await _guarded(_expiring, row, now)

    async def one(row: ScheduleRow) -> None:
        async with room:
            await background.apart(_guarded(_fire_as_made, row))

    due = [row for row in await _active(ScheduleRow.f_next_run_time <= now) if not _turned_off(row)]
    # A reminder does not wait for conditions, which other services answer.
    due.sort(key=lambda row: (row.f_trigger != "time", row.f_next_run_time))
    await asyncio.gather(*(one(row) for row in due[:_BATCH]))


async def _fire_as_made(row: ScheduleRow) -> None:
    """In the language the schedule was made in: runs, cards and reminders take it over."""
    locale.set_effective_locale(row.f_payload["language"])
    await fire(row)


async def _expiring(row: ScheduleRow, now: int) -> None:
    if row.f_expire_time <= now:
        await schedules.stop(row, schedules.say(row, *tr("It expired")), "expired")
    elif not row.f_payload.get("expiry_told"):
        day = schedules.when(row.f_expire_time, row.f_timezone)
        await schedules.patch(row.f_schedule_id, payload={"expiry_told": True})
        schedules.tell(row, notify.SCHEDULE_REMINDER, {"text": schedules.say(
            row, *tr("The schedule “{title}” expires on {day}. Renew it to keep it.", title=row.f_title, day=day)
        )})


async def _claim(row: ScheduleRow, **values) -> bool:
    """One conditional update: of everyone who saw the row due, one gets it."""
    async with db.SessionLocal() as session:
        result = await session.execute(
            update(ScheduleRow)
            .where(
                ScheduleRow.f_schedule_id == row.f_schedule_id,
                ScheduleRow.f_status == "active",
                ScheduleRow.f_next_run_time == row.f_next_run_time,
            )
            .values(**values)
        )
        await session.commit()
        return result.rowcount == 1


async def fire(row: ScheduleRow) -> None:
    now = _now_ms()
    if row.f_expire_time and row.f_expire_time <= now:
        return
    if row.f_trigger != "time":
        if await _claim(row, f_next_run_time=now + config.ASSISTANT_CONDITION_CHECK_S * 1000):
            await _check(row, now)
        return
    if row.f_cron:
        values = {"f_next_run_time": schedules.next_run(row.f_cron, row.f_timezone, now)}
    else:
        values = {"f_next_run_time": None, "f_status": "finished"}
    if not await _claim(row, **values):
        return
    observability.record_fact(
        "assistant.schedule.due", schedule_id=row.f_schedule_id, kind=row.f_kind, late_ms=now - row.f_next_run_time
    )
    if now - row.f_next_run_time > schedules.HOUR_MS:
        missed = schedules.say(row, *tr("Missed"))
        await _record(row, "cancelled", missed)
        # Caught up once, and only when a run was due within the last hour.
        if not row.f_cron or schedules.next_run(row.f_cron, row.f_timezone, now - schedules.HOUR_MS) > now:
            await _end_one_off(row, missed)
            return
    await _start(row)


async def _end_one_off(row: ScheduleRow, reason: str = "") -> None:
    """A one-off schedule that sent nothing out: there is no next time, so its user is told
    here, and it has no more use for its grant."""
    if row.f_cron or row.f_trigger != "time":
        return
    if reason and row.f_notify_policy != "never":
        schedules.tell(row, notify.SCHEDULE_FINISHED, {"title": row.f_title, "outcome": reason})
    if row.f_grant_id:
        await grants.revoke_standing(row.f_grant_id)
        await schedules.patch(row.f_schedule_id, f_grant_id=None)


async def _record(row: ScheduleRow, status: str, detail: str | None = None, **fields) -> None:
    """A line in the history for what did not become a run of an Agent."""
    observability.record_fact(
        "assistant.schedule.ended", schedule_id=row.f_schedule_id, kind=row.f_kind, trigger=row.f_trigger, status=status
    )
    async with db.SessionLocal() as session:
        session.add(store.new_row(
            Account(row.f_account_id, row.f_account_type),
            type=f"schedule.{row.f_kind}" if status == "succeeded" else "schedule.run",
            title=row.f_title, status=status, origin="schedule", f_schedule_id=row.f_schedule_id,
            f_detail=detail[:500] if detail else None, f_thread_id=row.f_thread_id, **fields,
        ))
        await session.commit()


async def _unfinished(row: ScheduleRow) -> bool:
    async with db.SessionLocal() as session:
        return (
            await session.execute(
                select(AssistantTaskRow.f_task_id)
                .where(
                    AssistantTaskRow.f_schedule_id == row.f_schedule_id,
                    AssistantTaskRow.f_status.in_(store.UNFINISHED),
                )
                .limit(1)
            )
        ).first() is not None


async def _start(row: ScheduleRow, mark: str | None = None) -> None:
    if row.f_kind not in schedules.AGENT_KINDS:
        try:
            said = row.f_payload["text"] if row.f_kind == "reminder" else await _digest(row)
            if mark is not None:
                said += "\n" + row.f_condition["last_text"]
            schedules.tell(row, notify.SCHEDULE_REMINDER, {"text": said})
            await _record(row, "succeeded", f_summary=said[:1000])
        except Exception:
            logger.exception("schedule %s failed", row.f_schedule_id)
            await schedules.failed(row, schedules.say(row, *tr("it could not be run")))
            return
        await schedules.patch(
            row.f_schedule_id, f_last_run_time=_now_ms(), f_failure_count=0,
            cursor=None if mark is None else {"mark": mark},
        )
        return

    if await _unfinished(row):
        await _record(row, "cancelled", schedules.say(row, *tr("The last run is still waiting")))
        await _end_one_off(row)
        return
    account = Account(row.f_account_id, row.f_account_type)
    try:
        async with db.SessionLocal() as session:
            await usage.check_limit(session, account)
        if mark is not None:
            await schedules.patch(row.f_schedule_id, cursor={"pending": mark})
        await background.dispatch(
            account, [schedules.run_request(row.f_payload, row.f_title)], origin="schedule",
            thread_id=row.f_thread_id, schedule=row, payload={"cursor": (row.f_cursor or {}).get("signals")},
        )
    except (registry.Rejected, grants.Refused, HTTPException) as exc:
        status = getattr(exc, "status_code", None)
        detail = exc.detail if status else None
        reason = (detail.get("detail") or detail.get("description")) if isinstance(detail, dict) else str(exc)
        if isinstance(exc, grants.Refused):
            reason = _refused(row)
        if status == 429 and row.f_trigger != "time":
            # Asked for again at every check until tomorrow: once in the history is enough.
            day = today().isoformat()
            if row.f_condition.get("refused_day") == day:
                return
            await schedules.patch(row.f_schedule_id, condition={"refused_day": day})
        await _record(row, "cancelled" if status == 429 else "failed", reason)
        if isinstance(exc, grants.Refused) and (row.f_cron or row.f_trigger != "time"):
            await schedules.stop(row, reason)  # No later run will be let through either.
        elif status != 429:  # A used-up limit is not the schedule's fault.
            await schedules.failed(row, reason)
        await _end_one_off(row, reason)
        return
    await schedules.patch(row.f_schedule_id, f_last_run_time=_now_ms())


def _refused(row: ScheduleRow) -> str:
    return schedules.say(row, *tr("You may no longer view the network"))


async def _credential(row: ScheduleRow) -> str:
    held = _credentials.get(row.f_grant_id)
    if held is None or held.expires_at - 60 < time.time():
        held = await grants.exchange(row.f_grant_id, f"schedule-{row.f_schedule_id[:8]}")
        _credentials[row.f_grant_id] = held
    return held.authorization


async def _draft_waits(row: ScheduleRow) -> bool:
    """Whether a run handed over a draft the user has not published or dropped."""
    async with db.SessionLocal() as session:
        ended = (
            await session.execute(
                select(AssistantTaskRow)
                .where(
                    AssistantTaskRow.f_schedule_id == row.f_schedule_id,
                    AssistantTaskRow.f_type == registry.OPTIMIZATION_TASK,
                    AssistantTaskRow.f_status.in_(registry.FINISHED),
                )
                .order_by(AssistantTaskRow.f_create_time.desc())
                .limit(10)
            )
        ).scalars().all()
    for task in ended:
        if (task.f_result or {}).get("open") and (await background.settle_away(task)).f_result.get("open"):
            return True
    return False


async def _check(row: ScheduleRow, now: int) -> None:
    """Look at an event's or goal's condition, without a model, and run when it asks for it."""
    condition = row.f_condition
    try:
        watched = schedules.condition_of(condition["name"])
        credential = await _credential(row) if row.f_grant_id else None
        context = registry.TaskContext(Account(row.f_account_id, row.f_account_type), credential)
        reading = await watched.read(context, row.f_payload.get("kn_id", ""), watched.params.model_validate(condition["params"]))
    except Exception as exc:
        logger.warning("condition of schedule %s was not read: %s", row.f_schedule_id, type(exc).__name__)
        observability.record_fact("assistant.condition.not_read", name=condition["name"], schedule_id=row.f_schedule_id)
        failures = condition.get("read_failures", 0) + 1
        await schedules.patch(row.f_schedule_id, condition={"read_failures": failures})
        if failures >= schedules.MAX_FAILURES or isinstance(exc, grants.Refused):
            why = schedules.say(row, *tr("The condition could not be read"))
            if isinstance(exc, (grants.Refused, registry.Rejected)):
                why = _refused(row) if isinstance(exc, grants.Refused) else str(exc)
            await schedules.stop(row, why)
        return
    row = await schedules.patch(row.f_schedule_id, condition={
        "read_failures": 0, "last_value": reading.value, "last_text": reading.text, "checked_at": now,
    })
    condition = row.f_condition
    observability.record_fact(
        "assistant.condition.read", name=condition["name"], schedule_id=row.f_schedule_id, value=reading.value,
        target=condition.get("target"),
    )

    if row.f_trigger == "goal":
        if reading.value is None:
            return  # Nothing to judge by now, such as a draft not validated yet. That is no failure.
        operator, target = condition["operator"], condition["target"]
        if schedules.OPERATORS[operator](reading.value, target):
            await schedules.patch(row.f_schedule_id, condition={"judge": False, "no_improvement": 0})
            return
        if condition.get("judge"):
            gained = (reading.value - condition["value_before"]) * (1 if operator.startswith(">") else -1)
            flat = 0 if gained > 0 else condition.get("no_improvement", 0) + 1
            await schedules.patch(row.f_schedule_id, condition={"judge": False, "no_improvement": flat})
            if flat >= schedules.MAX_FAILURES:
                why = schedules.say(
                    row, *tr(
                        "No improvement in {flat} runs. Now {text}, target {operator} {target:g}",
                        flat=flat, text=reading.text, operator=operator, target=target,
                    )
                )
                if stuck := await _last_said(row):
                    why += schedules.say(row, *tr(". The last run: {stuck}", stuck=stuck))
                await schedules.stop(row, why)
                return
    else:
        mark = schedules.mark_of(condition, reading)
        if not mark:  # Not met: the next time it is, that is new.
            await schedules.patch(row.f_schedule_id, cursor={"mark": ""})
            return
        if mark == (row.f_cursor or {}).get("mark"):
            return

    if await _unfinished(row):
        return
    gap_ms = schedules.min_interval_s(row.f_kind) * 1000 if row.f_kind in schedules.AGENT_KINDS else 0
    if row.f_last_run_time and now - row.f_last_run_time < gap_ms:
        return
    if row.f_trigger == "goal":
        spent = condition.get("week_tokens", 0) if condition.get("week") == schedules.week_of(row, now) else 0
        if spent >= condition["weekly_tokens"] or await _draft_waits(row):
            return
        await schedules.patch(row.f_schedule_id, condition={"value_before": reading.value})
        await _start(row)
    else:
        await _start(row, mark)


async def _last_said(row: ScheduleRow) -> str:
    """What the schedule's last finished run concluded: for a goal, where it is stuck."""
    async with db.SessionLocal() as session:
        said = (
            await session.execute(
                select(AssistantTaskRow.f_summary)
                .where(AssistantTaskRow.f_schedule_id == row.f_schedule_id, AssistantTaskRow.f_status == "succeeded")
                .order_by(AssistantTaskRow.f_create_time.desc())
                .limit(1)
            )
        ).scalar_one_or_none()
    return (said or "")[:200]


# What a digest lists of each kind of thing done, the newest of it.
_DIGEST_TITLES = 3


async def _digest(row: ScheduleRow) -> str:
    """What was done since the last one: the same as search_history finds; no model."""
    since = row.f_last_run_time or _now_ms() - row.f_payload.get("days", 1) * schedules.DAY_MS
    account = Account(row.f_account_id, row.f_account_type)
    named = {
        "task": tr("tasks"), "schedule": tr("schedules"), "approval": tr("confirmations"),
        "conversation": tr("conversations"), "message": tr("messages"),
    }
    failed, begin = schedules.say(row, *tr(" (failed)")), schedules.when(since, row.f_timezone)
    lines = []
    async with db.SessionLocal() as session:
        for kind, called in named.items():
            found = await history.search(session, account, since_ms=since, kind=kind, limit=_DIGEST_TITLES)
            if not found["total"]:
                continue
            titles = schedules.say(row, *tr("; ")).join(
                one["title"][:40] + (failed if "failed" in (one["outcome"] or "") else "") for one in found["entries"]
            )
            more = schedules.say(row, *tr(" and more")) if found["total"] > len(found["entries"]) else ""
            lines.append(schedules.say(row, *tr(
                "{total} {called}: {titles}{more}", total=found["total"], called=called, titles=titles, more=more,
            )))
        unread = (
            await session.execute(
                select(func.count()).select_from(MessageRecipientRow).where(
                    MessageRecipientRow.f_recipient_id == row.f_account_id,
                    MessageRecipientRow.f_read_time.is_(None),
                )
            )
        ).scalar_one()
    if unread:
        lines.append(schedules.say(row, *tr("{unread} unread messages", unread=unread)))
    lines = lines or [schedules.say(row, *tr("Nothing was done"))]
    return "\n".join([schedules.say(row, *tr("Since {begin}", begin=begin)), *lines])
