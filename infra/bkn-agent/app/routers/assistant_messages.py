# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Messages, their recipients, history and feedback."""

import json
import uuid
from datetime import date
from typing import Annotated, Literal

from fastapi import APIRouter, HTTPException, Query, Response
from pydantic import BaseModel, Field
from sqlalchemy import delete, select, update
from sqlalchemy.exc import IntegrityError

from app import dao
from app.assistant import history, messages, registry, store
from app.assistant.deps import Body, Limit, Listed, Session, User
from app.assistant.paging import page as paged
from app.assistant.tables import FeedbackRow, MessageRecipientRow, MessageRow
from app.config import config
from app.errors import err, not_found
from app.public_auth import authorize_execution
from app.routers import executions
from app.routers.assistant import _PROTOCOL

router = APIRouter(prefix="/me/assistant")


class Person(BaseModel):
    id: str
    name: str = Field(description="Empty when bkn-safe cannot say.")


class Message(BaseModel):
    message_id: str
    sender: Person
    recipients: list[Person]
    body: str
    links: list[str]
    created_at: int
    read_at: int | None = Field(description="When the caller, as a recipient, read it.")


class MessageList(Listed):
    entries: list[Message]


class Candidate(BaseModel):
    id: str
    name: str
    account: str
    departments: list[str]


class Candidates(BaseModel):
    entries: list[Candidate]


class HistoryEntry(BaseModel):
    kind: Literal["task", "schedule", "approval", "conversation", "message"]
    id: str
    title: str
    outcome: str | None
    at: int
    link: str | None


class History(Listed):
    entries: list[HistoryEntry]


class NewFeedback(Body):
    run_id: str = Field(min_length=1, max_length=50)
    rating: Literal["right", "wrong"]
    comment: str = Field(default="", max_length=500)


class Feedback(BaseModel):
    feedback_id: str
    run_id: str
    kn_id: str
    rating: Literal["right", "wrong"]
    comment: str | None
    created_at: int


@router.get("/messages", response_model=MessageList)
async def list_messages(
    account: User, session: Session, box: Literal["inbox", "sent"] = "inbox", limit: Limit = 20,
    cursor: str | None = None,
):
    where = [
        MessageRow.f_sender_id == account.account_id
        if box == "sent"
        else MessageRow.f_message_id.in_(messages.received_by(account))
    ]
    found = await paged(
        session, MessageRow, where, MessageRow.f_create_time, MessageRow.f_message_id, limit=limit, cursor=cursor
    )
    return {**found, "entries": await messages.outs(session, account, found["entries"])}


@router.get("/messages/{message_id}", response_model=Message)
async def get_message(message_id: str, account: User, session: Session):
    """Reading a received message marks it read."""
    row = await session.get(MessageRow, message_id)
    mine = await session.get(MessageRecipientRow, (message_id, account.account_id))
    if row is None or (mine is None and row.f_sender_id != account.account_id):
        raise not_found("message", message_id)
    if mine is not None and mine.f_read_time is None:
        await session.execute(
            update(MessageRecipientRow)
            .where(
                MessageRecipientRow.f_message_id == message_id,
                MessageRecipientRow.f_recipient_id == account.account_id,
            )
            .values(f_read_time=dao._now_ms())
        )
        await session.commit()
    return (await messages.outs(session, account, [row]))[0]


@router.get("/recipients", response_model=Candidates)
async def recipients(account: User, q: Annotated[str, Query(max_length=100)] = ""):
    """People a message can go to, as bkn-safe finds them for this user."""
    try:
        return await registry.TaskContext.of_request(account, 10).call(
            "GET", f"{config.BKN_SAFE_BASE}/people", params={"q": q, "limit": 20}
        )
    except (registry.CallFailed, registry.CallTimeout):
        raise err(503, "BknAgent.Execution.Unavailable") from None


@router.get("/history", response_model=History)
async def get_history(
    account: User,
    session: Session,
    first: Annotated[date | None, Query(alias="from")] = None,
    last: Annotated[date | None, Query(alias="to")] = None,
    kind: Literal["task", "schedule", "approval", "conversation", "message"] | None = None,
    q: Annotated[str | None, Query(max_length=100)] = None,
    limit: Limit = 20,
    cursor: str | None = None,
):
    return await history.search(
        session, account, start=first, end=last, kind=kind, q=q, limit=limit, cursor=cursor
    )


async def _network_of(session, account, run_id: str) -> str:
    """The network of a run of the user's own: a background run or an assistant execution."""
    row = await store.owned(session, account, run_id)
    if row is not None and row.f_type in store.BACKGROUND:
        return (row.f_payload or {}).get("kn_id") or ""
    task = await dao.get_task(session, run_id, account_id=account.account_id)
    info = (task.input or {}) if task else {}
    if info.get("protocol") != _PROTOCOL or info.get("subject") != executions._identity(account):
        raise not_found("run", run_id)
    asked = (json.loads(task.output or "{}").get("assistant_result") or {}).get("networks")
    return asked[-1] if asked else ((info.get("request") or {}).get("page") or {}).get("kn_id") or ""


@router.post("/feedback", response_model=Feedback)
async def mark_answer(req: NewFeedback, account: User, session: Session):
    """Mark an answer as right or wrong; marking it again replaces the mark."""
    kn_id = await _network_of(session, account, req.run_id)
    if kn_id:
        # The page named it, which proves nothing: a mark counts for everyone on the network.
        try:
            await authorize_execution(account, kn_id)
        except HTTPException as exc:
            if exc.status_code != 403:
                raise
            kn_id = ""
    mine = select(FeedbackRow).where(
        FeedbackRow.f_account_id == account.account_id, FeedbackRow.f_run_id == req.run_id
    )
    row = await session.scalar(mine)
    if row is None:
        row = FeedbackRow(
            f_feedback_id=str(uuid.uuid4()), f_account_id=account.account_id, f_run_id=req.run_id,
            f_kn_id=kn_id,
        )
        session.add(row)

    def mark(row: FeedbackRow) -> None:
        if row.f_rating != req.rating:
            row.f_rating, row.f_create_time = req.rating, dao._now_ms()
        row.f_comment = req.comment

    mark(row)
    try:
        await session.commit()
    except IntegrityError:  # Marked twice at once; the other one made the row.
        await session.rollback()
        row = await session.scalar(mine)
        mark(row)
        await session.commit()
    return {
        "feedback_id": row.f_feedback_id, "run_id": row.f_run_id, "kn_id": row.f_kn_id,
        "rating": row.f_rating, "comment": row.f_comment, "created_at": row.f_create_time,
    }


@router.delete("/feedback/{feedback_id}", status_code=204)
async def unmark(feedback_id: str, account: User, session: Session):
    result = await session.execute(
        delete(FeedbackRow).where(
            FeedbackRow.f_feedback_id == feedback_id, FeedbackRow.f_account_id == account.account_id
        )
    )
    if not result.rowcount:
        raise not_found("feedback", feedback_id)
    await session.commit()
    return Response(status_code=204)
