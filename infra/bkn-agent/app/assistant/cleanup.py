# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Once a day: drop what is older than it is kept, in small batches."""

import logging
from datetime import timedelta

from sqlalchemy import delete, select

from app import dao, db
from app.assistant import approvals, grants, schedules, store
from app.assistant.common import today
from app.assistant.tables import (
    ApprovalRow, AssistantTaskRow, AssistantThreadRow, MessageRecipientRow, MessageRow, ScheduleRow,
    UsageDailyRow,
)
from app.config import config
from app.dao import _now_ms
from app.models import TaskRow
from app.routers import threads

logger = logging.getLogger("bkn-agent.cleanup")

_BATCH = 200


async def _batches(column, *where):
    """The ids matching `where`, a batch at a time; each batch must be gone before the next."""
    last = None
    while True:
        after = [column > last] if last is not None else []
        async with db.SessionLocal() as session:
            ids = (
                await session.execute(select(column).where(*where, *after).order_by(column).limit(_BATCH))
            ).scalars().all()
        if not ids:
            return
        last = ids[-1]
        yield ids


async def _delete(*statements) -> None:
    async with db.SessionLocal() as session:
        for statement in statements:
            await session.execute(statement)
        await session.commit()


async def run() -> None:
    now = _now_ms()
    before = now - config.ASSISTANT_RETENTION_DAYS * schedules.DAY_MS

    old_task = (AssistantTaskRow.f_finish_time < before, AssistantTaskRow.f_status.notin_(store.UNFINISHED))
    async for ids in _batches(AssistantTaskRow.f_task_id, *old_task):
        async with db.SessionLocal() as session:
            rows = (
                await session.execute(select(AssistantTaskRow).where(AssistantTaskRow.f_task_id.in_(ids)))
            ).scalars().all()
        # The answers of the assistant's own background runs; no other row of t_agent_task.
        runs = [
            run_id for row in rows
            if row.f_type in store.BACKGROUND and (run_id := (row.f_external_ref or {}).get("run_id"))
        ]
        await _delete(
            delete(TaskRow).where(TaskRow.f_task_id.in_(runs)),
            delete(AssistantTaskRow).where(AssistantTaskRow.f_task_id.in_(ids)),
        )

    async for ids in _batches(
        ApprovalRow.f_approval_id, ApprovalRow.f_create_time < before, ApprovalRow.f_status != "pending"
    ):
        await _delete(delete(ApprovalRow).where(ApprovalRow.f_approval_id.in_(ids)))

    async for ids in _batches(MessageRow.f_message_id, MessageRow.f_create_time < before):
        await _delete(
            delete(MessageRecipientRow).where(MessageRecipientRow.f_message_id.in_(ids)),
            delete(MessageRow).where(MessageRow.f_message_id.in_(ids)),
        )

    async for ids in _batches(AssistantThreadRow.f_thread_id, AssistantThreadRow.f_last_active_time < before):
        for thread_id in ids:
            try:
                async with db.SessionLocal() as session:
                    await threads._delete_thread(session, thread_id)
                    await dao.drop_paused_executions(session, thread_id)
                    await approvals.supersede(session, thread_id=thread_id)
                    await session.execute(
                        delete(AssistantThreadRow).where(AssistantThreadRow.f_thread_id == thread_id)
                    )
                    await session.commit()
            except Exception as exc:  # Busy or unreachable: tomorrow.
                logger.warning("conversation %s was not deleted: %s", thread_id, type(exc).__name__)

    oldest_day = today() - timedelta(days=config.ASSISTANT_USAGE_RETENTION_DAYS)
    await _delete(delete(UsageDailyRow).where(UsageDailyRow.f_day < oldest_day.isoformat()))

    await _delete(delete(ScheduleRow).where(
        ScheduleRow.f_status == "deleted", ScheduleRow.f_update_time < now - schedules.RESTORE_MS
    ))
    await _delete(delete(ScheduleRow).where(
        ScheduleRow.f_status.in_(("finished", "expired")), ScheduleRow.f_update_time < before,
    ))

    # Grants bkn-safe could not be told to withdraw when their schedule was turned off.
    async for ids in _batches(
        ScheduleRow.f_schedule_id, ScheduleRow.f_status.in_(("paused", "expired")), ScheduleRow.f_grant_id.is_not(None)
    ):
        for schedule_id in ids:
            async with db.SessionLocal() as session:
                row = await session.get(ScheduleRow, schedule_id)
            try:
                await grants.revoke_standing(row.f_grant_id)
                await schedules.patch(schedule_id, f_grant_id=None)
            except Exception as exc:
                logger.warning("standing grant of schedule %s was not revoked: %s", schedule_id, type(exc).__name__)
