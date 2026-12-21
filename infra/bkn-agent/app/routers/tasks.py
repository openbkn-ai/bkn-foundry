import hashlib
import json

from fastapi import APIRouter, Depends, Header, Request
from sqlalchemy.ext.asyncio import AsyncSession

from app import dao
from app.auth import Account, get_account
from app.commons.locale import get_effective_locale
from app.core import llm, runner
from app.db import get_session
from app.errors import bad_request, not_found
from app.models import InvokeRequest, RunRequest, TaskOut
from app.public_auth import get_served_agent

router = APIRouter()


@router.post("/invoke/{agent_id}", response_model=TaskOut)
async def invoke(
    agent_id: str,
    req: InvokeRequest,
    head_request: Request,
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
):
    """Run once synchronously and return only when the task reaches a terminal state.

    Only a published agent may be called; a draft answers exactly like a missing
    one. Both chat and task modes are accepted. Execution is a single stateless
    turn and no thread is persisted, while the task record is still stored so the
    run stays observable.
    """
    agent = await get_served_agent(session, agent_id)
    if not agent or agent.status != "published":
        raise not_found("agent", agent_id)

    agent, execution = await dao.task_agent(session, agent, req.agent_version)
    if req.track_model_requests:
        execution["track_model_requests"] = True
    task_input = {
        "message": req.message,
        "prompt_vars": req.prompt_vars,
        "skills": req.skills,
        "prompt_override": req.prompt_override,
        "response_format": req.response_format,
        "agent_version": req.agent_version,
        "execution": execution,
    }
    task = await dao.create_task(session, agent.agent_id, task_input, account.account_id)
    thinking_token = llm.set_thinking_mode(head_request.headers.get("x-bkn-agent-thinking-mode", ""))
    try:
        await runner.execute_task(task.task_id, agent, task_input, account.account_id, account.account_type)
    finally:
        llm.reset_thinking_mode(thinking_token)
    session.expire_all()  # The runner writes the terminal state in its own session, so bypass this cache.
    return await dao.get_task(session, task.task_id)


@router.post("/run", response_model=TaskOut)
async def run(
    req: RunRequest,
    head_request: Request,
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
    idempotency_key: str | None = Header(default=None, min_length=1, max_length=200),
):
    agent = await get_served_agent(session, req.agent_id)
    if not agent:
        raise not_found("agent", req.agent_id)
    if agent.mode == "chat" and agent.status != "published":
        raise not_found("agent", req.agent_id)
    if agent.mode not in ("task", "chat"):
        raise bad_request("BknAgent.Task.ModeMismatch", agent_id=req.agent_id, mode=agent.mode)

    agent, execution = await dao.task_agent(session, agent, req.agent_version)
    if req.track_model_requests:
        execution["track_model_requests"] = True
    task_input = {
        "message": req.message,
        "prompt_vars": req.prompt_vars,
        "skills": req.skills,
        "prompt_override": req.prompt_override,
        "response_format": req.response_format,
        "agent_version": req.agent_version,
        "execution": execution,
    }
    created = True
    if idempotency_key is None:
        task = await dao.create_task(session, agent.agent_id, task_input, account.account_id)
    else:
        material = {
            "request": req.model_dump(mode="json", exclude=set() if req.track_model_requests else {"track_model_requests"}),
            "locale": get_effective_locale(),
            "thinking_mode": head_request.headers.get("x-bkn-agent-thinking-mode", ""),
        }
        request_hash = hashlib.sha256(
            json.dumps(material, sort_keys=True, ensure_ascii=False).encode()
        ).hexdigest()
        task_input["request_context"] = {
            "locale": material["locale"], "thinking_mode": material["thinking_mode"],
        }
        task, created = await dao.create_idempotent_task(
            session, agent.agent_id, task_input, account.account_id,
            account.account_type, idempotency_key, request_hash,
        )
    if created:
        thinking_token = llm.set_thinking_mode(head_request.headers.get("x-bkn-agent-thinking-mode", ""))
        try:
            runner.submit_task(task.task_id, agent, task_input, account.account_id, account.account_type)
        finally:
            llm.reset_thinking_mode(thinking_token)
    return task


@router.get("/tasks/{task_id}", response_model=TaskOut)
async def get_task(
    task_id: str,
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
):
    task = await dao.get_task(session, task_id, account_id=account.account_id)
    if not task:  # A non-owner answers like a missing task; existence is not disclosed.
        raise not_found("task", task_id)
    return task
