from fastapi import APIRouter, Depends, Response
from sqlalchemy.ext.asyncio import AsyncSession

from app import dao
from app.auth import Account, get_account
from app.core.checkpoint import ThreadUnreadable
from app.core.graph import (
    claim_thread,
    delete_thread_checkpoints,
    read_thread_messages,
    release_thread,
)
from app.db import get_session
from app.errors import err, not_found
from app.extension import OWN_ENTRY_AGENT_IDS, PROJECT_CHAT_AGENT_ID, project_chat_execution
from app.models import ThreadOut
from app.public_auth import get_public_account
from app.routers import executions

router = APIRouter()


async def _owned_row(session: AsyncSession, thread_id: str, account: Account):
    row = await dao.get_thread_row(session, thread_id)
    if not row or row.f_account_id != account.account_id or row.f_agent_id in OWN_ENTRY_AGENT_IDS:
        raise not_found("thread", thread_id)
    return row


@router.get("/threads/{thread_id}", response_model=ThreadOut)
async def get_thread(
    thread_id: str,
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
):
    row = await _owned_row(session, thread_id, account)
    try:
        messages = await read_thread_messages(thread_id)
    except ThreadUnreadable:
        raise err(500, "BknAgent.Thread.Unreadable") from None
    return ThreadOut(
        thread_id=row.f_thread_id,
        agent_id=row.f_agent_id,
        create_time=row.f_create_time,
        update_time=row.f_update_time,
        messages=messages,
    )


@router.delete("/threads/{thread_id}", status_code=204, response_class=Response)
async def delete_thread(
    thread_id: str,
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
):
    """Delete a thread's history: its checkpoints and its ownership row. Run records (tasks and executions that point at the thread) are kept: they have their own owner check and keep execution replay idempotent. Continuing the thread through /executions then answers 404; /chat with its id starts an empty thread, as with any unknown id. A thread with a turn in progress answers 409."""
    await _owned_row(session, thread_id, account)
    return await _delete_thread(session, thread_id)


@router.delete("/projects/{project_id}/conversations/{conversation_id}/threads", status_code=204, response_class=Response)
async def delete_project_conversation_threads(
    project_id: str,
    conversation_id: str,
    account: Account = Depends(get_public_account),
    session: AsyncSession = Depends(get_session),
):
    """Delete authorized conversation threads and checkpoints, keeping execution records for safe retries."""
    project = project_chat_execution(PROJECT_CHAT_AGENT_ID)
    if not project or account.account_type != "user" or account.delegation is not None:
        raise not_found("conversation", conversation_id)
    await project.authorize(account, project_id)
    thread_ids = await dao.project_conversation_threads(
        session, account.account_id, PROJECT_CHAT_AGENT_ID, project_id, conversation_id,
    )
    for thread_id in thread_ids:
        origin = await dao.execution_thread_input(session, thread_id)
        if (not origin or origin.get("subject") != executions._identity(account)
                or origin.get("request", {}).get("context", {}).get("project_id") != project_id):
            raise not_found("thread", thread_id)
        # Only the originating conversation owns the thread. An old turn
        # with a different conversation ID cannot claim or block its deletion.
        if (origin["request"].get("turn_context") or {}).get("conversation_id") != conversation_id:
            continue
        row = await dao.get_thread_row(session, thread_id)
        if row and (row.f_account_id != account.account_id or row.f_agent_id != PROJECT_CHAT_AGENT_ID):
            raise not_found("thread", thread_id)
        if thread_id in executions._thread_claims:
            raise err(409, "BknAgent.Thread.Busy", thread_id=thread_id)
        if row:
            await _delete_thread(session, thread_id)
    return Response(status_code=204)


async def _delete_thread(session: AsyncSession, thread_id: str) -> Response:
    # A public execution claims the thread before its turn starts; both guards
    # are single-replica, like the rest of thread serialization.
    if thread_id in executions._thread_claims or not claim_thread(thread_id):
        raise err(409, "BknAgent.Thread.Busy", thread_id=thread_id)
    try:
        # Checkpoints first: if that fails the row remains and a retry can finish.
        await delete_thread_checkpoints(thread_id)
        await dao.delete_thread_row(session, thread_id)
    finally:
        release_thread(thread_id)
    return Response(status_code=204)
