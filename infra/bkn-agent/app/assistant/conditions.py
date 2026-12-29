# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The conditions a schedule can watch without the paid distribution."""

from typing import Literal

from pydantic import BaseModel, Field
from sqlalchemy import func, select

from app import db
from app.assistant import registry, tasks
from app.assistant.i18n import tr
from app.assistant.tables import AssistantTaskRow, FeedbackRow

# Registered by the paid distribution; named here so that it can be said which edition they need.
NAMED_ONLY: dict[str, registry.Edition] = {
    "source_changed": "professional",
    "validation_result": "professional",
    "metric": "professional",
}


class _NoParams(BaseModel):
    pass


class _TaskFinished(BaseModel):
    task_type: str = Field(description="A task type, as start_task and the task list name it.", max_length=64)
    outcome: Literal["any", "succeeded", "failed"] = "any"


async def _marked_wrong(ctx: registry.TaskContext, kn_id: str, _: _NoParams) -> registry.Reading:
    async with db.SessionLocal() as session:
        where = (FeedbackRow.f_kn_id == kn_id) & (FeedbackRow.f_rating == "wrong")
        total = (await session.execute(select(func.count()).select_from(FeedbackRow).where(where))).scalar_one()
        newest = (
            await session.execute(
                select(FeedbackRow.f_create_time, FeedbackRow.f_feedback_id)
                .where(where)
                .order_by(FeedbackRow.f_create_time.desc(), FeedbackRow.f_feedback_id.desc())
                .limit(1)
            )
        ).first()
    said = registry.Text(*tr("{total} answers marked wrong", total=total))
    return registry.Reading(str(said), mark=f"{newest[0]}:{newest[1]}" if newest else "")


async def _task_finished(ctx: registry.TaskContext, _kn_id: str, params: _TaskFinished) -> registry.Reading:
    await tasks.refresh_away(ctx.account, params.task_type)
    statuses = ("succeeded", "failed") if params.outcome == "any" else (params.outcome,)
    async with db.SessionLocal() as session:
        newest = (
            await session.execute(
                select(AssistantTaskRow)
                .where(
                    AssistantTaskRow.f_account_id == ctx.account.account_id,
                    AssistantTaskRow.f_account_type == ctx.account.account_type,
                    AssistantTaskRow.f_type == params.task_type,
                    AssistantTaskRow.f_status.in_(statuses),
                    # A schedule's own runs would set it off again.
                    AssistantTaskRow.f_schedule_id.is_(None),
                )
                .order_by(AssistantTaskRow.f_finish_time.desc(), AssistantTaskRow.f_task_id.desc())
                .limit(1)
            )
        ).scalars().first()
    if newest is None:
        return registry.Reading(str(registry.Text(*tr("No finished task yet"))))
    ended = registry.Text(*tr("succeeded")) if newest.f_status == "succeeded" else registry.Text(*tr("failed"))
    said = registry.Text(*tr("{title}: {ended}", title=newest.f_title, ended=ended))
    return registry.Reading(str(said), mark=f"{newest.f_finish_time}:{newest.f_task_id}")


for _condition in (
    registry.Condition(
        "answer_marked_wrong",
        registry.Text(*tr("An answer of the network is newly marked wrong (no params)")),
        "community", False, _NoParams, _marked_wrong,
    ),
    registry.Condition(
        "task_finished",
        registry.Text(*tr(
            "A task of a type, started by the user, ended (params: task_type, outcome=any|succeeded|failed)",
        )),
        "community", False, _TaskFinished, _task_finished, of_network=False,
    ),
):
    registry.add_condition(_condition)
