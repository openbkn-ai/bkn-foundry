# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Tasks: work of other services and background runs."""

from typing import Annotated, Literal

from fastapi import APIRouter, Query
from pydantic import BaseModel, Field
from sqlalchemy import func, select

from app.assistant import approvals, background, registry, store, tasks
from app.assistant.deps import Limit, Listed, Session, User
from app.assistant.tables import ApprovalRow, AssistantTaskRow
from app.dao import _now_ms
from app.errors import err, not_found
from app.routers.assistant import ApprovalItem

router = APIRouter(prefix="/me/assistant")


class ChangedResource(BaseModel):
    seq: int
    type: str
    kn_id: str | None
    id: str
    instances: list[dict] | None = Field(None, exclude_if=lambda value: value is None)


class TaskUsage(BaseModel):
    input_tokens: int
    cached_tokens: int
    output_tokens: int


class AssistantTask(BaseModel):
    task_id: str
    type: str
    title: str
    status: registry.TaskStatus
    reason: Literal["approval", "action", "executor", "restart", "governance", "grant_expired"] | None
    detail: str | None
    summary: str | None
    origin: str
    group_id: str | None
    schedule_id: str | None
    thread_id: str | None
    approval_id: str | None
    link: str | None
    actions: list[str]
    changed_resources: list[ChangedResource]
    usage: TaskUsage
    stale: bool
    created_at: int
    finished_at: int | None
    updated_at: int


class AssistantTaskDetail(AssistantTask):
    items: list[ApprovalItem] = Field(description="The steps the run asked about, with what became of each.")
    changes: list[str] = Field(description="What the run says it changed, a line each.")
    needs_attention: bool = Field(description="Whether the run's conclusion asks the user to look at something.")


class TaskList(Listed):
    entries: list[AssistantTask]


class TaskSummary(BaseModel):
    awaiting_confirmation: int
    running: int
    needs_attention: int


async def _owned(session, account, task_id: str) -> AssistantTaskRow:
    if row := await store.owned(session, account, task_id):
        return row
    raise not_found("task", task_id)


async def _shown(session, task_id: str, stale: set[str] = frozenset()) -> dict:
    # A new transaction: the task was written through sessions of their own, and this one still
    # reads as of its first query under REPEATABLE READ.
    await session.commit()
    row = await session.get(AssistantTaskRow, task_id, populate_existing=True)
    return (await store.outs(session, [row], stale))[0]


@router.get("/tasks", response_model=TaskList)
async def list_tasks(
    account: User,
    session: Session,
    status: Annotated[list[registry.TaskStatus] | None, Query()] = None,
    group_id: str | None = None,
    type: str | None = None,
    schedule_id: str | None = None,
    limit: Limit = 20,
    cursor: str | None = None,
):
    _, stale = await tasks.refresh(account)
    page = await tasks.listing(
        session, account, statuses=status, group_id=group_id, type=type, schedule_id=schedule_id,
        limit=limit, cursor=cursor,
    )
    return {**page, "entries": await store.outs(session, page["entries"], stale)}


@router.get("/tasks/summary", response_model=TaskSummary)
async def summary(account: User, session: Session):
    """The counts on the assistant's badge. Reads the tables only."""
    waiting = (
        await session.execute(
            select(func.count()).select_from(ApprovalRow).where(
                ApprovalRow.f_account_id == account.account_id,
                ApprovalRow.f_account_type == account.account_type,
                ApprovalRow.f_status == "pending",
                ApprovalRow.f_expire_time > _now_ms(),
            )
        )
    ).scalar_one()
    counts = (
        await session.execute(
            select(AssistantTaskRow.f_status, AssistantTaskRow.f_reason, func.count())
            .where(
                AssistantTaskRow.f_account_id == account.account_id,
                AssistantTaskRow.f_account_type == account.account_type,
                AssistantTaskRow.f_status.in_(store.UNFINISHED),
            )
            .group_by(AssistantTaskRow.f_status, AssistantTaskRow.f_reason)
        )
    ).all()
    return {
        "awaiting_confirmation": waiting,
        "running": sum(n for status, _, n in counts if status != "needs_attention"),
        # A task waiting on its card is already counted with the cards.
        "needs_attention": sum(n for status, reason, n in counts if status == "needs_attention" and reason != "approval"),
    }


@router.get("/tasks/{task_id}", response_model=AssistantTaskDetail)
async def get_task(task_id: str, account: User, session: Session):
    row = await _owned(session, account, task_id)
    stale = await tasks.refresh_one(account, row)
    shown = await _shown(session, task_id, stale)
    result = row.f_result or {}
    return {
        **shown,
        "items": await approvals.steps_of(session, task_id) if row.f_type in store.BACKGROUND else [],
        "changes": result.get("changes") or [],
        "needs_attention": bool(result.get("needs_attention")),
    }


@router.post("/tasks/{task_id}/cancel", response_model=AssistantTask)
async def cancel_task(task_id: str, account: User, session: Session):
    row = await _owned(session, account, task_id)
    if row.f_type in store.BACKGROUND:
        done = await background.cancel(row)
    else:
        try:
            done = await tasks.cancel(account, row)
        except (registry.Rejected, registry.CallFailed, registry.CallTimeout) as exc:
            raise err(502, "BknAgent.Assistant.TaskCallFailed", reason=tasks.refusal(exc)) from None
    if not done:
        raise err(409, "BknAgent.Assistant.TaskNotCancellable")
    return await _shown(session, task_id)


@router.post("/tasks/{task_id}/undo", response_model=AssistantTask)
async def undo_task(task_id: str, account: User, session: Session):
    row = await _owned(session, account, task_id)
    try:
        done = await tasks.undo(account, row)
    except registry.Rejected as exc:
        raise err(409, "BknAgent.Assistant.TaskNotUndoable", reason=str(exc)) from None
    except (registry.CallFailed, registry.CallTimeout) as exc:
        raise err(502, "BknAgent.Assistant.TaskCallFailed", reason=tasks.refusal(exc)) from None
    if not done:
        raise err(409, "BknAgent.Assistant.TaskNotUndoable", reason="")
    return await _shown(session, task_id)
