# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The task table: one row for each piece of work, wherever it runs."""

import uuid
from typing import Any, Collection, Iterable

from sqlalchemy import select, update

from app import db
from app.assistant import registry
from app.assistant.tables import ApprovalRow, AssistantTaskRow, FeedbackRow
from app.auth import Account
from app.core.autonomy import ResourceKey
from app.dao import _now_ms

# Runs of an Agent in this process; every other type is work of another service.
BACKGROUND = frozenset({registry.SUBAGENT_TASK, registry.OPTIMIZATION_TASK})
UNFINISHED = frozenset({"queued", "starting", "running", "needs_attention", "unknown"})
CONTINUABLE = frozenset({"restart", "governance", "grant_expired"})
UNDO_FOR_MS = 24 * 3600 * 1000
_RECENT_MS = 24 * 3600 * 1000
_KEPT_CHANGES = 50


def new_row(account: Account, *, type: str, title: str, status: str, origin: str, **fields: Any) -> AssistantTaskRow:
    """A row to add in the caller's own transaction. `fields` are the row's other columns."""
    now = _now_ms()
    return AssistantTaskRow(
        **{
            "f_task_id": str(uuid.uuid4()),
            "f_account_id": account.account_id,
            "f_account_type": account.account_type,
            "f_type": type,
            "f_title": title[:200],
            "f_status": status,
            "f_origin": origin,
            "f_create_time": now,
            "f_update_time": now,
            **({"f_finish_time": now} if status in registry.FINISHED else {}),
            **fields,
        }
    )


async def owned(session, account: Account, task_id: str) -> AssistantTaskRow | None:
    row = await session.get(AssistantTaskRow, task_id)
    if row and (row.f_account_id, row.f_account_type) == (account.account_id, account.account_type):
        return row
    return None


async def move(task_id: str, status: str, *, only_from: Collection[str] | None = None, **fields: Any) -> bool:
    """Take a task to `status`, but only from one of `only_from` when given: False when
    something else moved it first. A finished task never moves again. Leaving
    needs_attention clears the reason."""
    now = _now_ms()
    values = {"f_status": status, "f_update_time": now, **fields}
    if status != "needs_attention":
        values.setdefault("f_reason", None)
        values.setdefault("f_detail", None)
    if status in registry.FINISHED:
        values |= {"f_finish_time": now, "f_waiting": None}
    if values.get("f_detail"):
        values["f_detail"] = values["f_detail"][:500]
    async with db.SessionLocal() as session:
        result = await session.execute(
            update(AssistantTaskRow)
            .where(
                AssistantTaskRow.f_task_id == task_id,
                AssistantTaskRow.f_status.in_(only_from if only_from is not None else UNFINISHED),
            )
            .values(**values)
        )
        await session.commit()
        return result.rowcount == 1


async def keep(task_id: str, **fields: Any) -> None:
    """Store what a run's code keeps, without moving the task."""
    async with db.SessionLocal() as session:
        await session.execute(update(AssistantTaskRow).where(AssistantTaskRow.f_task_id == task_id).values(**fields))
        await session.commit()


async def record_changes(task_id: str, keys: Iterable[ResourceKey]) -> None:
    """Number what a task changed, for the pages that poll it."""
    keys = list(keys)
    if not keys:
        return
    async with db.SessionLocal() as session:
        row = await session.get(AssistantTaskRow, task_id, with_for_update=True)
        kept = list(row.f_changed_resources or [])
        seq = kept[-1]["seq"] if kept else 0
        kept += [{"seq": seq + i, **key.model_dump()} for i, key in enumerate(keys, 1)]
        row.f_changed_resources = kept[-_KEPT_CHANGES:]
        row.f_update_time = _now_ms()
        await session.commit()


async def pending_cards(session, task_ids: Collection[str]) -> dict[str, str]:
    """The undecided card of each task, by task id."""
    if not task_ids:
        return {}
    rows = await session.execute(
        select(ApprovalRow.f_task_id, ApprovalRow.f_approval_id)
        .where(ApprovalRow.f_task_id.in_(task_ids), ApprovalRow.f_status == "pending")
        .order_by(ApprovalRow.f_create_time)
    )
    return dict(rows.all())


async def marks(session, account: Account, run_ids: Collection[str]) -> dict[str, dict]:
    """How the user marked the answers of these runs."""
    rows = await session.execute(
        select(FeedbackRow).where(FeedbackRow.f_account_id == account.account_id, FeedbackRow.f_run_id.in_(run_ids))
    )
    return {row.f_run_id: {"feedback_id": row.f_feedback_id, "rating": row.f_rating} for row in rows.scalars()}


async def overview(session, account: Account) -> list[str]:
    """A line each for the tasks that go on or ended within a day, the latest first; at
    most about 600 tokens. Reads the table only."""
    rows = (
        await session.execute(
            select(AssistantTaskRow)
            .where(
                AssistantTaskRow.f_account_id == account.account_id,
                AssistantTaskRow.f_account_type == account.account_type,
                AssistantTaskRow.f_status.in_(UNFINISHED)
                | (AssistantTaskRow.f_finish_time > _now_ms() - _RECENT_MS),
            )
            .order_by(AssistantTaskRow.f_create_time.desc())
            .limit(8)
        )
    ).scalars()
    lines = []
    for row in rows:
        # Why it stopped, in the service's own words: without them a reason gets made up.
        why = [row.f_reason, (row.f_detail or "")[:120] if row.f_status in ("failed", "needs_attention") else ""]
        said = ": ".join(filter(None, why))
        lines.append(f"- {row.f_title[:60]}: {row.f_status}{f' ({said})' if said else ''} [{row.f_task_id}]")
    return lines


def _actions(row: AssistantTaskRow, approval_id: str | None) -> list[str]:
    actions = []
    background = row.f_type in BACKGROUND
    if row.f_status == "needs_attention":
        if approval_id and row.f_reason == "approval":
            actions.append("decide")
        elif background and row.f_reason in CONTINUABLE:
            actions.append("continue")
    adapter = registry.adapters().get(row.f_type)
    if (
        adapter and adapter.undo and row.f_status == "succeeded" and row.f_origin == "assistant"
        and _now_ms() - (row.f_finish_time or 0) < UNDO_FOR_MS
    ):
        actions.append("undo")
    if row.f_status in UNFINISHED:
        if background or (adapter and adapter.cancel and row.f_external_ref and row.f_status != "unknown"):
            actions.append("cancel")
    if row.f_link:
        actions.append("open")
    if background:
        if row.f_status == "succeeded" and (row.f_external_ref or {}).get("run_id"):
            actions.append("view_output")
        if row.f_type == registry.OPTIMIZATION_TASK and row.f_result:
            actions.append("view_result")
            if row.f_status in registry.FINISHED and row.f_result.get("open"):
                actions += ["revert", "abandon"]
        if row.f_status in ("failed", "cancelled"):
            actions.append("rerun")
    return actions


def out(row: AssistantTaskRow, approval_id: str | None = None, stale: bool = False) -> dict:
    """A task as the API and the page beside an answer show it."""
    waiting = row.f_status == "needs_attention"
    detail = row.f_detail
    if row.f_status in UNFINISHED and row.f_type not in BACKGROUND and registry.missing_edition(row.f_type):
        stale = True
    return {
        "task_id": row.f_task_id,
        "type": row.f_type,
        "title": row.f_title,
        "status": row.f_status,
        "reason": row.f_reason if waiting else None,
        "detail": detail,
        "summary": row.f_summary,
        "origin": row.f_origin,
        "group_id": row.f_group_id,
        "schedule_id": row.f_schedule_id,
        "thread_id": row.f_thread_id,
        "approval_id": approval_id if waiting else None,
        "link": row.f_link,
        "actions": _actions(row, approval_id),
        "changed_resources": row.f_changed_resources or [],
        "usage": {
            "input_tokens": row.f_input_tokens or 0,
            "cached_tokens": row.f_cached_tokens or 0,
            "output_tokens": row.f_output_tokens or 0,
        },
        "stale": stale,
        "created_at": row.f_create_time,
        "finished_at": row.f_finish_time,
        "updated_at": row.f_update_time,
    }


async def outs(session, rows: Collection[AssistantTaskRow], stale: Collection[str] = ()) -> list[dict]:
    cards = await pending_cards(session, [r.f_task_id for r in rows if r.f_status == "needs_attention"])
    return [out(row, cards.get(row.f_task_id), row.f_task_id in stale) for row in rows]
