# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Background runs: decide, go on, read what they made."""

from collections.abc import Awaitable, Callable
from typing import Any

from fastapi import APIRouter
from pydantic import BaseModel, Field

from app.assistant import agent_run, approvals, background, notify, registry, store, tasks
from app.assistant.common import text
from app.assistant.deps import Body, Mark, Session, User
from app.assistant.i18n import tr
from app.assistant.tables import ApprovalRow
from app.errors import err, not_found
from app.routers.assistant import Approval, Decision, _checked_decisions
from app.routers.assistant_tasks import AssistantTask, _owned, _shown

router = APIRouter(prefix="/me/assistant")


class BackgroundDecision(Body):
    decisions: dict[str, Decision] = Field(description="One for every item, by item_id.")
    same_action_no_ask: bool = Field(
        default=False, description="Take up to 50 more steps of the kinds approved here without asking, in this run."
    )


class RevertItem(Body):
    item_id: str
    reason: str = Field(default="", max_length=500)


class Revert(Body):
    items: list[RevertItem] = Field(min_length=1, max_length=50)


class RunOutput(BaseModel):
    run_id: str
    answer: str
    citations: list[dict[str, Any]]
    summary: str | None
    feedback: Mark | None


class Evidence(BaseModel):
    label: str
    link: str | None = None


class ResultItem(BaseModel):
    item_id: str
    title: str
    diff: str
    evidence: list[Evidence]
    explanation: str
    reverted: bool
    undoable: bool = Field(default=True, description="Whether it can be taken back by itself.")


class Comparison(BaseModel):
    metric: str
    before: Any
    after: Any


class RunResult(BaseModel):
    items: list[ResultItem] = Field(default_factory=list)
    validation: list[Comparison] = Field(default_factory=list)
    note: str | None = None
    link: str | None = None
    open: bool = Field(default=False, description="Whether it still waits to be reviewed and published.")


def _wrong_state(reason: str = ""):
    return err(
        409, "BknAgent.Assistant.TaskStateChanged",
        reason=reason or text(*tr("The task has moved on.")),
    )


@router.post("/approvals/{approval_id}/decision", response_model=Approval, status_code=202)
async def decide(approval_id: str, req: BackgroundDecision, account: User, session: Session):
    """Decide the card of a background run, which then goes on in the background. A card of a conversation answers 409: send its decision to /executions/{run_id}/resume. One decided before answers 409, one that ran out or whose run was cancelled 410."""
    card = await approvals.owned(session, account, approval_id)
    if card is None:
        raise not_found("approval", approval_id)
    if card.f_task_id is None:
        raise _wrong_state(text(*tr("Confirm it in the conversation.")))

    def gone(card: ApprovalRow):
        if card.f_status == "decided":
            return err(409, "BknAgent.Approval.Decided")
        return err(410, "BknAgent.Approval.Expired")

    if approvals.out(card)["status"] != "pending":
        raise gone(card)
    decisions = _checked_decisions(card, req.decisions)
    if not await background.decide(session, account, card, decisions, req.same_action_no_ask):
        raise gone(await session.get(ApprovalRow, approval_id, populate_existing=True))
    return approvals.out(await session.get(ApprovalRow, approval_id, populate_existing=True))


@router.post("/tasks/{task_id}/continue", response_model=AssistantTask, status_code=202)
async def go_on(task_id: str, account: User, session: Session):
    """Continue a run held up by a restart, a lapsed authorization or an approval given elsewhere."""
    if not await background.go_on(account, await _owned(session, account, task_id)):
        raise _wrong_state()
    return await _shown(session, task_id)


@router.post("/tasks/{task_id}/rerun", response_model=AssistantTask, status_code=202)
async def rerun(task_id: str, account: User, session: Session):
    """Run a failed or cancelled run again, as a new task."""
    try:
        row = await background.rerun(account, await _owned(session, account, task_id))
    except registry.Rejected as exc:
        raise _wrong_state(str(exc)) from None
    if row is None:
        raise _wrong_state()
    return await _shown(session, row.f_task_id)


@router.get("/tasks/{task_id}/output", response_model=RunOutput)
async def output(task_id: str, account: User, session: Session):
    """The whole answer of a background run."""
    row = await _owned(session, account, task_id)
    read = await agent_run.read_answer(session, row) if row.f_type in store.BACKGROUND else None
    if read is None:
        raise not_found("run", task_id)
    answer, citations = read
    return {
        "run_id": row.f_external_ref["run_id"], "answer": answer, "citations": citations, "summary": row.f_summary,
        "feedback": (await store.marks(session, account, [task_id])).get(task_id),
    }


@router.get("/tasks/{task_id}/result", response_model=RunResult)
async def result(task_id: str, account: User, session: Session):
    """What an optimization changed in the draft, and how the network did before and after."""
    row = await _owned(session, account, task_id)
    if row.f_type != registry.OPTIMIZATION_TASK or not row.f_result:
        raise not_found("run", task_id)
    return (await background.settle(row, registry.TaskContext.of_request(account))).f_result


async def _change_result(
    task_id: str, account: User, session: Session,
    change: Callable[[registry.SubAgentSpec, registry.TaskContext, dict], Awaitable[dict]],
) -> dict:
    ctx = registry.TaskContext.of_request(account)
    row = await background.settle(await _owned(session, account, task_id), ctx)
    if task_id in background.changing or "revert" not in store.out(row)["actions"]:
        raise _wrong_state()
    if not (spec := registry.subagents().get(row.f_payload["agent"])):
        raise _wrong_state(text(*tr("What it needs was turned off.")))
    background.changing.add(task_id)
    try:
        changed = await change(spec, ctx, row.f_result)
        await store.keep(task_id, f_result=changed)
    except registry.Rejected as exc:
        raise _wrong_state(str(exc)) from None
    except (registry.CallFailed, registry.CallTimeout) as exc:
        raise err(502, "BknAgent.Assistant.TaskCallFailed", reason=tasks.refusal(exc)) from None
    finally:
        background.changing.discard(task_id)
    if not changed.get("open"):
        notify.close(f"optimization:{task_id}")
    return await _shown(session, task_id)


@router.post("/tasks/{task_id}/revert", response_model=AssistantTask)
async def revert(task_id: str, req: Revert, account: User, session: Session):
    """Take single changes of an optimization out of the draft again; the reasons are remembered for later runs."""
    items = [item.model_dump() for item in req.items]
    return await _change_result(task_id, account, session, lambda spec, ctx, now: spec.revert(ctx, now, items))


@router.post("/tasks/{task_id}/abandon", response_model=AssistantTask)
async def abandon(task_id: str, account: User, session: Session):
    """Drop everything an optimization changed. Answers 409 when the draft holds changes of others."""
    return await _change_result(task_id, account, session, lambda spec, ctx, now: spec.abandon(ctx, now))
