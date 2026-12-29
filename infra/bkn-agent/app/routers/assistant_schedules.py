# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Schedules. They are made through the assistant only, so that confirming them has one place."""

from typing import Any, Literal

from fastapi import APIRouter, Response
from pydantic import BaseModel, Field
from sqlalchemy import select

from app.assistant import grants, registry, schedules, store
from app.assistant.deps import Limit, Listed, Session, User
from app.assistant.paging import page
from app.assistant.tables import AssistantTaskRow, ScheduleRow
from app.dao import _now_ms
from app.errors import err, not_found

router = APIRouter(prefix="/me/assistant")

Status = Literal["active", "paused", "finished", "expired"]


class Schedule(BaseModel):
    schedule_id: str
    title: str
    kind: Literal["reminder", "digest", "subagent", "kn_optimize"]
    trigger: Literal["time", "event", "goal"]
    status: Status | Literal["deleted"]
    notify_policy: Literal["always", "on_problem", "never"]
    channels: list[str]
    cron: str | None
    run_at: int | None
    recurrence: str | None = Field(description="When it runs, in words and in the caller's language.")
    timezone: str
    text: str | None
    agent: str | None
    kn_id: str | None
    goal: str | None
    budget: str | None
    scope: str | None
    condition: dict[str, Any] | None
    next_run_time: int | None
    next_runs: list[int]
    last_run_time: int | None
    expire_time: int | None
    failure_count: int
    actions: list[Literal["pause", "resume", "renew", "delete"]]
    created_at: int
    updated_at: int


class ScheduleDetail(Schedule):
    runs: list[dict[str, Any]]
    # Of the runs of the last 30 days. What the last one used is with it, the first of `runs`.
    usage: dict[str, int]


class ScheduleList(Listed):
    entries: list[Schedule]


async def _owned(session, account, schedule_id: str, *, deleted: bool = False) -> ScheduleRow:
    row = await schedules.owned(session, account, schedule_id, deleted=deleted)
    if row is None:
        raise not_found("schedule", schedule_id)
    return row


async def _change(change, account, row: ScheduleRow) -> dict:
    try:
        return schedules.out(await change(account, row))
    except (registry.Rejected, grants.Refused) as exc:
        raise err(409, "BknAgent.Assistant.ScheduleRejected", reason=str(exc)) from None


@router.get("/schedules", response_model=ScheduleList)
async def list_schedules(
    account: User, session: Session, status: Status | None = None, limit: Limit = 20, cursor: str | None = None
):
    where = [
        ScheduleRow.f_account_id == account.account_id,
        ScheduleRow.f_account_type == account.account_type,
        ScheduleRow.f_status == status if status else ScheduleRow.f_status != "deleted",
    ]
    listed = await page(
        session, ScheduleRow, where, ScheduleRow.f_create_time, ScheduleRow.f_schedule_id, limit=limit, cursor=cursor
    )
    return {**listed, "entries": [schedules.out(row) for row in listed["entries"]]}


@router.get("/schedules/{schedule_id}", response_model=ScheduleDetail)
async def get_schedule(schedule_id: str, account: User, session: Session):
    row = await _owned(session, account, schedule_id)
    runs = (
        await session.execute(
            select(AssistantTaskRow)
            .where(AssistantTaskRow.f_schedule_id == schedule_id)
            .order_by(AssistantTaskRow.f_create_time.desc())
            .limit(10)
        )
    ).scalars().all()
    return {
        **schedules.out(row),
        "runs": await store.outs(session, runs),
        "usage": await schedules.tokens_since(session, schedule_id, _now_ms() - 30 * schedules.DAY_MS),
    }


@router.post("/schedules/{schedule_id}/pause", response_model=Schedule)
async def pause_schedule(schedule_id: str, account: User, session: Session):
    return await _change(schedules.pause, account, await _owned(session, account, schedule_id))


@router.post("/schedules/{schedule_id}/resume", response_model=Schedule)
async def resume_schedule(schedule_id: str, account: User, session: Session):
    return await _change(schedules.resume, account, await _owned(session, account, schedule_id))


@router.post("/schedules/{schedule_id}/change-back", response_model=Schedule)
async def change_schedule_back(schedule_id: str, account: User, session: Session):
    """Undo the last change made to a schedule's time, words or notices."""
    return await _change(schedules.change_back, account, await _owned(session, account, schedule_id))


@router.post("/schedules/{schedule_id}/renew", response_model=Schedule)
async def renew_schedule(schedule_id: str, account: User, session: Session):
    return await _change(schedules.renew, account, await _owned(session, account, schedule_id))


@router.delete("/schedules/{schedule_id}", status_code=204, response_class=Response)
async def delete_schedule(schedule_id: str, account: User, session: Session):
    await _change(schedules.remove, account, await _owned(session, account, schedule_id))
    return Response(status_code=204)


@router.post("/schedules/{schedule_id}/restore", response_model=Schedule)
async def restore_schedule(schedule_id: str, account: User, session: Session):
    return await _change(schedules.restore, account, await _owned(session, account, schedule_id, deleted=True))
