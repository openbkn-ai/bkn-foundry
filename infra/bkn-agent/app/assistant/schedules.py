# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Schedules: what the assistant does at a time, on an event or to hold a goal."""

import logging
import operator
import re
import uuid
from datetime import UTC, datetime, timedelta
from typing import Any, Literal
from zoneinfo import ZoneInfo

from pydantic import BaseModel, Field, ValidationError
from sqlalchemy import func, select, update

from app import db, observability
from app.assistant import background, conditions, grants, notify, registry
from app.assistant.common import refuse_credentials, text
from app.assistant.i18n import tr
from app.assistant.tables import AssistantTaskRow, ScheduleRow
from app.auth import Account
from app.commons.locale import get_effective_locale
from app.config import config
from app.dao import _now_ms

logger = logging.getLogger("bkn-agent.schedules")

AGENT_KINDS = ("subagent", "kn_optimize")
HOUR_MS = 3600 * 1000
DAY_MS = 24 * HOUR_MS
# A standing grant lives at most this long, and so does a schedule until it is renewed.
LIFE_MS = 90 * DAY_MS
EXPIRY_NOTICE_MS = 7 * DAY_MS
RESTORE_MS = DAY_MS
MAX_OPTIMIZED_NETWORKS = 5
MAX_FAILURES = 3
WEEKLY_TOKENS = 500_000
OPERATORS = {">=": operator.ge, ">": operator.gt, "<=": operator.le, "<": operator.lt}


def min_interval_s(kind: str) -> int:
    return {
        "subagent": config.ASSISTANT_SUBAGENT_MIN_INTERVAL_S,
        "kn_optimize": config.ASSISTANT_OPTIMIZE_MIN_INTERVAL_S,
    }.get(kind, 900)


# ---- Cron, five fields ----

_RANGES = ((0, 59), (0, 23), (1, 31), (1, 12), (0, 7))


def _fields(cron: str) -> list[set[int]]:
    parts = cron.split()
    if len(parts) != 5:
        raise ValueError(cron)
    fields = []
    for part, (low, high) in zip(parts, _RANGES):
        values: set[int] = set()
        for piece in part.split(","):
            found = re.fullmatch(r"(\*|(\d+)(?:-(\d+))?)(?:/(\d+))?", piece)
            if not found:
                raise ValueError(cron)
            _, first, last, step = found.groups()
            start = int(first) if first else low
            end = int(last) if last else high if step or not first else start
            if not low <= start <= end <= high or step == "0":
                raise ValueError(cron)
            values.update(range(start, end + 1, int(step or 1)))
        fields.append(values)
    fields[4] = {day % 7 for day in fields[4]}
    return fields


def next_run(cron: str, zone: str, after_ms: int) -> int:
    """The first time after `after_ms` the clocks of `zone` match. A time the clocks skip
    runs an hour later; one they repeat runs once, unless every hour is asked for."""
    minutes, hours, days, months, weekdays = _fields(cron)
    parts = cron.split()
    either = not (parts[2].startswith("*") or parts[4].startswith("*"))
    tz = ZoneInfo(zone)
    day = datetime.fromtimestamp(after_ms / 1000, tz).date()
    for _ in range(3000):  # Past eight years: 29 February is the rarest day there is.
        matches = (day.day in days, day.isoweekday() % 7 in weekdays)
        if day.month in months and (any(matches) if either else all(matches)):
            found = []
            for hour in hours:
                for minute in minutes:
                    local = datetime(day.year, day.month, day.day, hour, minute, tzinfo=tz)
                    first = local.timestamp()
                    found.append(first)
                    again = local.replace(fold=1).timestamp()
                    if parts[1].startswith("*") and again > first:
                        found.append(again)
            later = [int(at * 1000) for at in found if at * 1000 > after_ms]
            if later:
                return min(later)
        day += timedelta(days=1)
    raise ValueError(cron)


def shortest_gap_s(cron: str) -> int:
    """The shortest time between two runs, as if every day could follow the one before."""
    minutes, hours, *_ = _fields(cron)
    times = sorted(hour * 60 + minute for hour in hours for minute in minutes)
    gaps = [b - a for a, b in zip(times, times[1:])] + [1440 - times[-1] + times[0]]
    return min(gaps) * 60


def next_runs(row: ScheduleRow, count: int = 3) -> list[int]:
    if row.f_trigger != "time" or row.f_status != "active":
        return []
    if not row.f_cron:
        return [row.f_run_at]
    runs, at = [], _now_ms()
    for _ in range(count):
        at = next_run(row.f_cron, row.f_timezone, at)
        runs.append(at)
    return runs


def when(at_ms: int, zone: str) -> str:
    return datetime.fromtimestamp(at_ms / 1000, ZoneInfo(zone)).strftime("%Y-%m-%d %H:%M")


_DAYS = (tr("Sunday"), tr("Monday"), tr("Tuesday"), tr("Wednesday"),
         tr("Thursday"), tr("Friday"), tr("Saturday"))


def recurrence(row: ScheduleRow) -> str | None:
    """When it runs, in words; the cron itself where there are none for it."""
    if row.f_trigger != "time":
        minutes = max(config.ASSISTANT_CONDITION_CHECK_S // 60, 1)
        return text(*tr("The condition is checked every {minutes} minutes", minutes=minutes))
    return in_words(row.f_cron) if row.f_cron else text(*tr("Once"))


def in_words(cron: str) -> str:
    minutes, hours, days, months, weekdays = cron.split()
    if months != "*" or not minutes.isdigit() or not hours.isdigit() or (days != "*" and weekdays != "*"):
        return cron
    at = f"{int(hours):02d}:{int(minutes):02d}"
    if days == weekdays == "*":
        return text(*tr("Every day at {at}", at=at))
    if days != "*":
        return text(*tr("On day {days} of every month at {at}", days=days, at=at)) if days.isdigit() else cron
    chosen = sorted(_fields(cron)[4], key=lambda day: day or 7)
    if chosen == [1, 2, 3, 4, 5]:
        return text(*tr("On weekdays at {at}", at=at))
    return text(*tr("Every {days} at {at}", days=[_DAYS[day] for day in chosen], at=at))


# ---- What is asked for ----


class _Times(BaseModel):
    cron: str | None = Field(None, max_length=100, description="Repeating: five cron fields.")
    run_at: str | None = Field(None, description="Once: local date and time, YYYY-MM-DDTHH:MM.")
    in_minutes: int | None = Field(None, ge=1, le=90 * 24 * 60, description="Once: this many minutes from now, instead of run_at.")


_NOTIFY = (
    "For runs of an Agent. on_problem: only when a run finds something to look at or fails; use it when the user "
    "wants to hear only if there is something. always: after every run, the usual."
)


class Changes(_Times):
    title: str | None = Field(None, min_length=1, max_length=200)
    text: str | None = Field(None, min_length=1, max_length=500, description="reminder: what to remind of.")
    channels: list[Literal["email", "feishu"]] | None = None
    notify: Literal["always", "on_problem", "never"] | None = Field(None, description=_NOTIFY)


class NewSchedule(_Times):
    title: str = Field(min_length=1, max_length=200)
    kind: Literal["reminder", "digest", "subagent", "kn_optimize"]
    trigger: Literal["time", "event", "goal"] = "time"
    timezone: str = Field("", max_length=64, description="IANA name; the browser's when left out.")
    text: str | None = Field(None, max_length=500, description="reminder: what to remind of, in the user's words.")
    days: int = Field(1, ge=1, le=90, description="digest: days the first one looks back; 1 for today.")
    channels: list[Literal["email", "feishu"]] = Field(
        default_factory=list, description="Only when the user asked to be reminded there."
    )
    notify: Literal["always", "on_problem", "never"] | None = Field(None, description=_NOTIFY)
    agent: str | None = Field(None, max_length=100, description="subagent: an Agent from the directory.")
    kn_id: str | None = Field(None, max_length=128, description="Knowledge network; the one on screen when left out.")
    goal: str | None = Field(None, max_length=4000, description="subagent: what each run is to do.")
    role: str = Field("", max_length=500, description="Only for the composed Agent.")
    tools: list[str] = Field(default_factory=list, max_length=20, description="Only for the composed Agent.")
    condition: str | None = Field(None, description="event, goal: a condition from the directory.")
    condition_params: dict[str, Any] = Field(default_factory=dict)
    operator: Literal[">=", ">", "<=", "<"] | None = Field(
        None, description="goal: how the value is to compare. event: run when the value comes to compare so."
    )
    target: float | None = Field(None, description="With operator: the value to compare with.")
    weekly_tokens: int = Field(WEEKLY_TOKENS, ge=1, description="goal: tokens a week.")


def _edition_needed(edition: str) -> registry.Rejected:
    name = tr("professional") if edition == "professional" else tr("enterprise")
    return registry.Rejected("edition_required: " + text(*tr("This needs the {name} edition.", name=name)))


def condition_of(name: str) -> registry.Condition:
    found = registry.conditions().get(name)
    if found is None:
        if name in conditions.NAMED_ONLY:
            raise _edition_needed(conditions.NAMED_ONLY[name])
        raise registry.Rejected(text(*tr("There is no such condition.")))
    if not registry.served(found.edition):
        raise _edition_needed(found.edition)
    return found


async def check_room(account: Account, kind: str, kn_id: str | None, schedule_id: str = "") -> None:
    """Raise Rejected when one more schedule of this kind cannot be on."""
    async with db.SessionLocal() as session:
        on = (
            await session.execute(
                select(ScheduleRow).where(
                    ScheduleRow.f_account_id == account.account_id,
                    ScheduleRow.f_account_type == account.account_type,
                    ScheduleRow.f_status == "active",
                    ScheduleRow.f_schedule_id != schedule_id,
                )
            )
        ).scalars().all()
    if len(on) >= config.ASSISTANT_SCHEDULES_PER_USER:
        limit = config.ASSISTANT_SCHEDULES_PER_USER
        raise registry.Rejected(text(*tr(
            "At most {limit} schedules can be on. Pause or delete one first.",
            limit=limit,
        )))
    networks = {row.f_payload.get("kn_id") for row in on if row.f_kind == "kn_optimize"}
    if kind == "kn_optimize" and len(networks | {kn_id}) > MAX_OPTIMIZED_NETWORKS:
        raise registry.Rejected(text(*tr(
            "Automatic optimization is limited to {max_optimized_networks} networks.",
            max_optimized_networks=MAX_OPTIMIZED_NETWORKS,
        )))


def _run_at_ms(value: str, zone: str) -> int:
    try:
        at = datetime.fromisoformat(value)
    except ValueError:
        raise registry.Rejected(text(*tr("The time is not valid."))) from None
    at_ms = int((at if at.tzinfo else at.replace(tzinfo=ZoneInfo(zone))).timestamp() * 1000)
    if not _now_ms() < at_ms <= _now_ms() + LIFE_MS:
        raise registry.Rejected(text(*tr("The time must be within the next 90 days.")))
    return at_ms


def _times(asked: _Times, kind: str, zone: str) -> tuple[str | None, int | None, int]:
    """The cron, the single time and the next run of what is asked for, checked."""
    if sum(map(bool, (asked.cron, asked.run_at, asked.in_minutes))) != 1:
        raise registry.Rejected(text(*tr("Give one of cron, run_at and in_minutes.")))
    now = _now_ms()
    if not asked.cron:
        at = asked.run_at or datetime.fromtimestamp(now / 1000 + asked.in_minutes * 60, UTC).isoformat()
        at_ms = _run_at_ms(at, zone)
        return None, at_ms, at_ms
    try:
        next_time = next_run(asked.cron, zone, now)
    except ValueError:
        raise registry.Rejected(text(*tr("The cron expression is not valid."))) from None
    if shortest_gap_s(asked.cron) < min_interval_s(kind):
        minutes = min_interval_s(kind) // 60
        raise registry.Rejected(text(*tr("Runs must be at least {minutes} minutes apart.", minutes=minutes)))
    return asked.cron, None, next_time


def amount(tokens: int) -> str:
    """As the pages show it: 500K, 1.5M."""
    for unit, size in (("M", 1_000_000), ("K", 1_000)):
        if tokens >= size:
            return f"{tokens / size:.1f}".removesuffix(".0") + unit
    return str(tokens)


def _limits(agent: str, kind: str) -> tuple[str, str]:
    """What one run may use and change, as the card and the schedule say it."""
    spec = registry.subagents().get(agent)
    budget = spec.budget if spec else registry.Budget()
    minutes = (budget.timeout_s or config.ASSISTANT_RUN_TIMEOUT_S) // 60
    calls = budget.max_tool_calls or config.ASSISTANT_RUN_TOOL_CALLS
    tokens = budget.max_tokens or config.ASSISTANT_RUN_TOKENS
    used = text(*tr(
        "Each run: up to {minutes} minutes, {calls} tool calls and {tokens} tokens",
        minutes=minutes, calls=calls, tokens=amount(tokens),
    ))
    if spec and spec.budget_note:
        used += text(*tr("; ")) + str(spec.budget_note)
    if kind == "kn_optimize":
        scope = text(*tr("Changes the candidate draft only; publishes nothing"))
    elif spec and spec.writes:
        named = ", ".join(sorted(spec.policies))
        scope = text(*tr("May change data ({named}); asks before a step that needs confirming", named=named))
    else:
        scope = text(*tr("Read only"))
    return used, scope


async def prepare(account: Account, asked: NewSchedule) -> ScheduleRow:
    """The row that would be saved, checked. Nothing is written and no grant is asked for."""
    now = _now_ms()
    agent_run = asked.kind in AGENT_KINDS
    refuse_credentials(asked.model_dump(include={"title", "text", "goal", "role", "condition_params"}))
    try:
        ZoneInfo(asked.timezone)
    except Exception:
        raise registry.Rejected(text(*tr("The time zone is not known."))) from None
    row = ScheduleRow(
        f_schedule_id=str(uuid.uuid4()), f_account_id=account.account_id, f_account_type=account.account_type,
        f_title=asked.title, f_kind=asked.kind, f_trigger=asked.trigger, f_timezone=asked.timezone,
        f_status="active", f_failure_count=0, f_expire_time=now + LIFE_MS,
        f_notify_policy=asked.notify or ("on_problem" if asked.kind == "kn_optimize" else "always"),
        f_create_time=now, f_update_time=now,
    )
    payload: dict[str, Any] = {"language": get_effective_locale(), "channels": asked.channels}

    watched = None
    if asked.trigger == "time":
        row.f_cron, row.f_run_at, row.f_next_run_time = _times(asked, asked.kind, asked.timezone)
    elif not config.ASSISTANT_EVENTS_ENABLED:
        raise registry.Rejected(text(*tr("The administrator turned events and goals off.")))
    elif asked.trigger == "goal" and not agent_run:
        raise registry.Rejected(text(*tr("A goal is for a schedule that sends an Agent; use an event for a reminder.")))
    else:
        watched = condition_of(asked.condition or "")

    if asked.kind == "reminder":
        if not asked.text:
            raise registry.Rejected(text(*tr("Say what to remind of.")))
        payload["text"] = asked.text
    if asked.kind == "digest":
        payload["days"] = asked.days
    if agent_run or (watched and watched.of_network):
        if not asked.kn_id:
            raise registry.Rejected(text(*tr("Name the knowledge network.")))
        payload["kn_id"] = asked.kn_id
    if agent_run:
        name, goal = asked.agent, asked.goal
        if asked.kind == "kn_optimize":
            optimizer = registry.optimizer()
            if optimizer is None or not registry.served(optimizer[1].edition):
                raise _edition_needed(optimizer[1].edition if optimizer else "professional")
            name = optimizer[0]
            goal = goal or text(*tr("Improve the network's draft from new signals"))
        if not name or not goal:
            raise registry.Rejected(text(*tr("Give the Agent and the goal.")))
        spec = registry.subagents().get(name)
        if spec and not registry.served(spec.edition):
            raise _edition_needed(spec.edition)
        await background.check(account, run_request(
            {"agent": name, "kn_id": asked.kn_id, "goal": goal, "role": asked.role, "tools": asked.tools}, asked.title
        ))
        budget, scope = _limits(name, asked.kind)
        payload |= {
            "agent": name, "agent_id": spec.agent_id if spec else name, "goal": goal, "role": asked.role,
            "tools": asked.tools, "budget": budget, "scope": scope,
        }

    if watched:
        if not agent_run and watched.of_network:
            await background.may_view(account, asked.kn_id)
        try:
            params = watched.params.model_validate(asked.condition_params)
        except ValidationError as exc:
            raise registry.Rejected(f"condition_params: {exc.errors()[0]['loc']} {exc.errors()[0]['msg']}") from None
        compares = asked.operator is not None or asked.target is not None
        if compares and (asked.operator is None or asked.target is None or not watched.goal):
            raise registry.Rejected(text(*tr("Comparing needs a comparable condition, operator and target.")))
        if asked.trigger == "goal" and not compares:
            raise registry.Rejected(text(*tr("A goal needs a comparable condition, operator and target.")))
        try:
            reading = await watched.read(registry.TaskContext.of_request(account), asked.kn_id or "", params)
        except (registry.CallFailed, registry.CallTimeout):
            reading = None
        if reading is None or (compares and reading.value is None):
            raise registry.Rejected(text(*tr("The condition cannot be read now.")))
        row.f_condition = {
            "name": watched.name, "params": params.model_dump(mode="json"), "operator": asked.operator,
            "target": asked.target, "last_value": reading.value, "last_text": reading.text, "checked_at": now,
            "weekly_tokens": asked.weekly_tokens if asked.trigger == "goal" else None,
        }
        # An event is what is new from now on; a goal that is not met starts at once.
        row.f_cursor = {"mark": mark_of(row.f_condition, reading)} if asked.trigger == "event" else None
        row.f_next_run_time = now if asked.trigger == "goal" else now + config.ASSISTANT_CONDITION_CHECK_S * 1000

    row.f_payload = payload
    await check_room(account, asked.kind, asked.kn_id)
    return row


def mark_of(condition: dict, reading: registry.Reading) -> str:
    """What an event has to show for itself; empty when there is nothing. With a comparison
    that is only that it holds: another value on the same side of the target is not news."""
    if not condition.get("operator"):
        return reading.mark
    met = reading.value is not None and OPERATORS[condition["operator"]](reading.value, condition["target"])
    return "met" if met else ""


def run_request(payload: dict, title: str) -> background.RunRequest:
    return background.RunRequest(
        agent=payload["agent"], kn_id=payload["kn_id"], goal=payload["goal"], title=title,
        role=payload.get("role", ""), tools=payload.get("tools", []),
    )


def _refused() -> registry.Rejected:
    return registry.Rejected(text(*tr("You may not view this network, or the account is disabled.")))


async def _grant(account: Account, row: ScheduleRow, expire_ms: int) -> str:
    try:
        return await grants.issue_standing(
            account, row.f_payload["kn_id"], row.f_payload.get("agent_id", grants.PROJECT), row.f_schedule_id,
            (expire_ms - _now_ms()) // 1000,
        )
    except grants.Refused:
        raise _refused() from None


async def create(account: Account, asked: NewSchedule, thread_id: str | None) -> ScheduleRow:
    row = await prepare(account, asked)
    row.f_thread_id = thread_id
    if row.f_payload.get("kn_id"):
        row.f_grant_id = await _grant(account, row, row.f_expire_time)
    async with db.SessionLocal() as session:
        session.add(row)
        await session.commit()
    return row


# ---- Changing one ----


async def owned(session, account: Account, schedule_id: str, *, deleted: bool = False) -> ScheduleRow | None:
    row = await session.get(ScheduleRow, schedule_id)
    if (
        row is None
        or (row.f_account_id, row.f_account_type) != (account.account_id, account.account_type)
        or (row.f_status == "deleted") != deleted
    ):
        return None
    return row


async def patch(
    schedule_id: str, *, payload: dict | None = None, condition: dict | None = None,
    cursor: dict | None = None, **fields: Any,
) -> ScheduleRow:
    """Change a schedule; the three JSON columns keep the keys not named."""
    async with db.SessionLocal() as session:
        row = await session.get(ScheduleRow, schedule_id)
        for column, change in (("f_payload", payload), ("f_condition", condition), ("f_cursor", cursor)):
            if change is not None:
                setattr(row, column, {**(getattr(row, column) or {}), **change})
        for column, value in fields.items():
            setattr(row, column, value)
        row.f_update_time = _now_ms()
        await session.commit()
        return row


def _not_now() -> registry.Rejected:
    return registry.Rejected(text(*tr("This cannot be done in the schedule's present state.")))


async def _activate(account: Account, row: ScheduleRow, expire_ms: int) -> ScheduleRow:
    now = _now_ms()
    if row.f_trigger != "time":
        next_time = now
        condition_of(row.f_condition["name"])
    elif row.f_cron:
        next_time = next_run(row.f_cron, row.f_timezone, now)
    elif row.f_run_at > now:
        next_time = row.f_run_at
    else:
        raise registry.Rejected(text(*tr("Its time has passed.")))
    await check_room(account, row.f_kind, row.f_payload.get("kn_id"), row.f_schedule_id)
    grant_id = None
    if row.f_payload.get("kn_id"):
        spec = registry.subagents().get(row.f_payload.get("agent"))
        if spec and not registry.served(spec.edition):
            raise _edition_needed(spec.edition)
        if row.f_grant_id:
            await grants.revoke_standing(row.f_grant_id)
        grant_id = await _grant(account, row, expire_ms)
    return await patch(
        row.f_schedule_id, f_status="active", f_grant_id=grant_id, f_expire_time=expire_ms,
        f_next_run_time=next_time, f_failure_count=0, payload={"expiry_told": False},
        condition={"read_failures": 0, "no_improvement": 0, "judge": False} if row.f_condition else None,
    )


def changed(row: ScheduleRow, asked: Changes) -> tuple[dict[str, Any], dict[str, Any]]:
    """The columns and the payload keys a change sets, checked against the schedule."""
    if row.f_status not in ("active", "paused"):
        raise _not_now()
    given = asked.model_dump(exclude_none=True)
    refuse_credentials(given)
    fields: dict[str, Any] = {"f_title": given["title"]} if "title" in given else {}
    if given.keys() & _Times.model_fields.keys():
        if row.f_trigger != "time":
            raise registry.Rejected(text(*tr("It does not run by the clock.")))
        cron, run_at, next_time = _times(asked, row.f_kind, row.f_timezone)
        fields |= {"f_cron": cron, "f_run_at": run_at}
        if row.f_status == "active":
            fields["f_next_run_time"] = next_time
    if "notify" in given:
        if row.f_kind not in AGENT_KINDS:
            raise registry.Rejected(text(*tr("Reminders and digests always tell the user.")))
        fields["f_notify_policy"] = given["notify"]
    if "text" in given and row.f_kind != "reminder":
        raise registry.Rejected(text(*tr("Only a reminder has a text.")))
    payload = {key: given[key] for key in ("text", "channels") if key in given}
    if not fields and not payload:
        raise registry.Rejected(text(*tr("Say what to change.")))
    return fields, payload


async def change(account: Account, row: ScheduleRow, asked: Changes) -> ScheduleRow:
    fields, payload = changed(row, asked)
    before = {
        "fields": {key: getattr(row, key) for key in ("f_title", "f_cron", "f_run_at", "f_notify_policy")},
        "payload": {key: row.f_payload.get(key) for key in ("text", "channels")},
    }
    return await patch(row.f_schedule_id, payload={**payload, "before": before}, **fields)


async def change_back(account: Account, row: ScheduleRow) -> ScheduleRow:
    """Undo the last change."""
    before = row.f_payload.get("before")
    if not before or row.f_status not in ("active", "paused"):
        raise _not_now()
    fields = dict(before["fields"])
    if row.f_trigger == "time" and row.f_status == "active":
        cron, run_at, now = fields["f_cron"], fields["f_run_at"], _now_ms()
        if not cron and run_at <= now:
            raise registry.Rejected(text(*tr("The time it had has passed.")))
        fields["f_next_run_time"] = next_run(cron, row.f_timezone, now) if cron else run_at
    return await patch(row.f_schedule_id, payload={**before["payload"], "before": None}, **fields)


async def _revoke(row: ScheduleRow) -> None:
    if row.f_grant_id:
        await grants.revoke_standing(row.f_grant_id)


async def pause(account: Account, row: ScheduleRow) -> ScheduleRow:
    if row.f_status != "active":
        raise _not_now()
    await _revoke(row)
    return await patch(row.f_schedule_id, f_status="paused", f_grant_id=None, f_next_run_time=None)


async def resume(account: Account, row: ScheduleRow) -> ScheduleRow:
    if row.f_status != "paused":
        raise _not_now()
    if row.f_expire_time <= _now_ms():
        raise registry.Rejected(text(*tr("It has expired; renew it.")))
    return await _activate(account, row, row.f_expire_time)


async def renew(account: Account, row: ScheduleRow) -> ScheduleRow:
    if row.f_status not in ("active", "paused", "expired"):
        raise _not_now()
    return await _activate(account, row, _now_ms() + LIFE_MS)


async def remove(account: Account, row: ScheduleRow) -> ScheduleRow:
    await _revoke(row)
    return await patch(
        row.f_schedule_id, f_status="deleted", f_grant_id=None, f_next_run_time=None,
        payload={"was": row.f_status},
    )


async def restore(account: Account, row: ScheduleRow) -> ScheduleRow:
    if row.f_status != "deleted" or row.f_update_time < _now_ms() - RESTORE_MS:
        raise _not_now()
    was = row.f_payload["was"]
    if was != "active":
        return await patch(row.f_schedule_id, f_status=was)
    if row.f_expire_time <= _now_ms():
        return await patch(row.f_schedule_id, f_status="expired")
    return await _activate(account, row, row.f_expire_time)


# ---- What happens without the user ----


def say(row: ScheduleRow, zh: str, en: str) -> str:
    """Words for work done while the user is away, in the language the schedule was made in."""
    return zh if str(row.f_payload.get("language", "")).startswith("zh") else en


def tell(row: ScheduleRow, kind: str, params: dict[str, str]) -> None:
    # A link of its own: with the same one it would join an unread notification, and what
    # joins one is not sent to email or Feishu again.
    link = f"/account/assistant?schedule={row.f_schedule_id}&at={_now_ms()}"
    notify.publish(
        kind, f"schedule:{row.f_schedule_id}:{uuid.uuid4().hex[:8]}", [row.f_account_id], row.f_title,
        params=params, link=link, channels=row.f_payload.get("channels") or None,
    )


async def stop(row: ScheduleRow, reason: str, status: str = "paused") -> None:
    """Turn a schedule off and say why. A grant bkn-safe could not withdraw stays on the
    row: nothing runs a schedule that is off, and the daily cleanup tries again."""
    fields: dict[str, Any] = {"f_status": status, "f_next_run_time": None}
    try:
        await _revoke(row)
        fields["f_grant_id"] = None
    except Exception as exc:
        logger.warning("standing grant of schedule %s was not revoked: %s", row.f_schedule_id, type(exc).__name__)
    await patch(row.f_schedule_id, **fields)
    observability.record_fact("assistant.schedule.stopped", schedule_id=row.f_schedule_id, kind=row.f_kind, status=status)
    tell(row, notify.SCHEDULE_PAUSED, {"title": row.f_title, "reason": reason})


async def failed(row: ScheduleRow, reason: str) -> None:
    """Count a failed run; the third in a row pauses the schedule."""
    async with db.SessionLocal() as session:
        await session.execute(
            update(ScheduleRow)
            .where(ScheduleRow.f_schedule_id == row.f_schedule_id)
            .values(f_failure_count=ScheduleRow.f_failure_count + 1)
        )
        await session.commit()
        current = await session.get(ScheduleRow, row.f_schedule_id)
    if current.f_failure_count >= MAX_FAILURES and current.f_status == "active":
        await stop(current, say(current, *tr(
            "{max_failures} failures in a row: {reason}",
            max_failures=MAX_FAILURES, reason=reason,
        )))


def week_of(row: ScheduleRow, at_ms: int) -> str:
    return datetime.fromtimestamp(at_ms / 1000, ZoneInfo(row.f_timezone)).strftime("%G-%V")


async def run_finished(task: AssistantTaskRow) -> None:
    """Told by app.assistant.background once a schedule's run ended, whatever the outcome."""
    async with db.SessionLocal() as session:
        row = await session.get(ScheduleRow, task.f_schedule_id)
    if row is None or row.f_status == "deleted":
        return
    result = task.f_result or {}
    if row.f_trigger == "goal":
        week, condition = week_of(row, _now_ms()), row.f_condition
        spent = condition.get("week_tokens", 0) if condition.get("week") == week else 0
        spent += (task.f_input_tokens or 0) + (task.f_output_tokens or 0)
        change = {"week": week, "week_tokens": spent}
        if task.f_status == "succeeded":
            # The next look, at once, tells whether the run got the value closer.
            change["judge"] = True
        row = await patch(
            row.f_schedule_id, condition=change,
            **({"f_next_run_time": _now_ms()} if row.f_status == "active" else {}),
        )
    if row.f_status == "finished" and row.f_grant_id:  # The one run of a one-off schedule.
        try:
            await _revoke(row)
            await patch(row.f_schedule_id, f_grant_id=None)
        except Exception as exc:
            logger.warning("standing grant of schedule %s was not revoked: %s", row.f_schedule_id, type(exc).__name__)
    cursor = {}
    if "mark" in (row.f_cursor or {}) and "pending" in row.f_cursor:
        cursor["mark"] = row.f_cursor["pending"]
    if task.f_status == "cancelled":
        # Cancelling, or leaving the card undecided, answers this event: it is not sent again.
        if cursor:
            await patch(row.f_schedule_id, cursor=cursor)
        return
    ok = task.f_status == "succeeded"
    if ok:
        if "cursor" in result:  # How far the optimizer read its signals.
            cursor["signals"] = result["cursor"]
        await patch(row.f_schedule_id, cursor=cursor or None, f_failure_count=0)
    # A conclusion that cannot be read counts as one to look at.
    attention = not ok or result.get("needs_attention", True) is not False
    told = result.get("open")  # By the reminder to review the result.
    if not told and (row.f_notify_policy == "always" or (row.f_notify_policy == "on_problem" and attention)):
        outcome = task.f_summary or task.f_detail or (
            say(row, *tr("Done")) if ok else say(row, *tr("Failed"))
        )
        tell(row, notify.SCHEDULE_FINISHED, {"title": row.f_title, "outcome": outcome})
    if not ok and task.f_reason != "limit":  # A used-up limit is not the schedule's fault.
        await failed(row, task.f_detail or say(row, *tr("the run failed")))


# ---- Shown ----


def out(row: ScheduleRow) -> dict:
    payload, condition = row.f_payload or {}, row.f_condition
    actions = {"active": ["pause", "renew", "delete"], "paused": ["resume", "renew", "delete"],
               "expired": ["renew", "delete"], "finished": ["delete"]}
    return {
        "schedule_id": row.f_schedule_id,
        "title": row.f_title,
        "kind": row.f_kind,
        "trigger": row.f_trigger,
        "status": row.f_status,
        "notify_policy": row.f_notify_policy,
        "channels": payload.get("channels", []),
        "cron": row.f_cron,
        "run_at": row.f_run_at,
        "recurrence": recurrence(row),
        "timezone": row.f_timezone,
        "text": payload.get("text"),
        "agent": payload.get("agent"),
        "kn_id": payload.get("kn_id"),
        "goal": payload.get("goal"),
        "budget": payload.get("budget"),
        "scope": payload.get("scope"),
        "condition": {
            key: condition.get(key)
            for key in ("name", "params", "operator", "target", "last_value", "last_text", "checked_at",
                        "weekly_tokens", "week_tokens")
        } if condition else None,
        "next_run_time": row.f_next_run_time,
        "next_runs": next_runs(row),
        "last_run_time": row.f_last_run_time,
        "expire_time": row.f_expire_time,
        "failure_count": row.f_failure_count,
        "actions": actions.get(row.f_status, []),
        "created_at": row.f_create_time,
        "updated_at": row.f_update_time,
    }


async def tokens_since(session, schedule_id: str, since_ms: int) -> dict:
    totals = (
        await session.execute(
            select(
                *(func.coalesce(func.sum(column), 0) for column in (
                    AssistantTaskRow.f_input_tokens, AssistantTaskRow.f_cached_tokens,
                    AssistantTaskRow.f_output_tokens,
                ))
            ).where(AssistantTaskRow.f_schedule_id == schedule_id, AssistantTaskRow.f_create_time >= since_ms)
        )
    ).one()
    return dict(zip(("input_tokens", "cached_tokens", "output_tokens"), map(int, totals)))
