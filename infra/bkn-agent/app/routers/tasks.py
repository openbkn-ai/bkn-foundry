import hashlib
import json
from collections import Counter

import aiohttp
from fastapi import APIRouter, Depends, Header, Request
from sqlalchemy.ext.asyncio import AsyncSession

from app import dao
from app.auth import Account, get_account
from app.commons.locale import get_effective_locale
from app.core import llm, runner
from app.db import get_session
from app.config import config
from app.errors import bad_request, err, not_found
from app.extension import PROJECT_CHAT_AGENT_ID
from app.models import InvokeRequest, RunRequest, TaskModelBudget, TaskOut
from app.public_auth import get_served_agent

router = APIRouter()


async def resolve_task_model(agent, execution) -> TaskModelBudget:
    limits = agent.limits
    if not execution.get("agent_version") or not limits or not limits.max_output_tokens or not limits.timeout_s:
        raise err(409, "BknAgent.Task.ConfigurationUnavailable")
    try:
        async with aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=5)) as client:
            async with client.get(
                f"{config.MF_MODEL_API_PRIVATE_BASE}/model-capacity",
                params={"model": execution.get("model") or ""},
                allow_redirects=False,
            ) as response:
                if response.status != 200:
                    raise err(503, "BknAgent.Task.ConfigurationUnavailable")
                data = await response.json()
        return TaskModelBudget.model_validate({**data, "agent_version": execution["agent_version"],
            "max_output_tokens": limits.max_output_tokens, "timeout_s": limits.timeout_s})
    except (aiohttp.ClientError, TimeoutError, ValueError, TypeError):
        raise err(503, "BknAgent.Task.ConfigurationUnavailable") from None


@router.get("/agents/{agent_id}/task-model-budget", response_model=TaskModelBudget)
async def get_task_model_budget(agent_id: str, account: Account = Depends(get_account),
                                session: AsyncSession = Depends(get_session)):
    agent = await get_served_agent(session, agent_id)
    if not agent or agent.mode != "task" or agent.status != "published":
        raise not_found("agent", agent_id)
    snapshot = await dao.current_version(session, agent_id)
    if snapshot is None or snapshot.f_deleted:
        raise err(409, "BknAgent.Task.ConfigurationUnavailable")
    agent, execution = await dao.task_agent(session, agent, snapshot.f_version)
    if agent.tools or agent.skills:
        raise bad_request("BknAgent.Task.ModeMismatch", agent_id=agent_id, mode=agent.mode)
    return await resolve_task_model(agent, execution)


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
    if agent_id == PROJECT_CHAT_AGENT_ID:
        raise not_found("agent", agent_id)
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
    result = await dao.get_task(session, task.task_id)
    return await reconcile_model_usage(result, account)


@router.post("/run", response_model=TaskOut)
async def run(
    req: RunRequest,
    head_request: Request,
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
    idempotency_key: str | None = Header(default=None, min_length=1, max_length=200),
):
    if req.agent_id == PROJECT_CHAT_AGENT_ID:
        raise not_found("agent", req.agent_id)
    agent = await get_served_agent(session, req.agent_id)
    if not agent:
        raise not_found("agent", req.agent_id)
    if agent.mode == "chat" and agent.status != "published":
        raise not_found("agent", req.agent_id)
    if agent.mode not in ("task", "chat"):
        raise bad_request("BknAgent.Task.ModeMismatch", agent_id=req.agent_id, mode=agent.mode)

    request_hash = None
    if idempotency_key is not None:
        excluded = set() if req.track_model_requests else {"track_model_requests"}
        if req.planned_model is None:
            excluded.add("planned_model")
        material = {
            "request": req.model_dump(mode="json", exclude=excluded),
            "locale": get_effective_locale(),
            "thinking_mode": head_request.headers.get("x-bkn-agent-thinking-mode", ""),
        }
        request_hash = hashlib.sha256(
            json.dumps(material, sort_keys=True, ensure_ascii=False).encode()
        ).hexdigest()
        # Existing submissions remain discoverable even if model configuration
        # has changed since the original request was accepted.
        previous = await dao.find_idempotent_task(session, agent.agent_id, account.account_id,
                                                  account.account_type, idempotency_key, request_hash)
        if previous is not None:
            return previous

    agent, execution = await dao.task_agent(session, agent, req.agent_version)
    if req.planned_model is not None:
        if req.agent_version is None or agent.tools or agent.skills or req.skills:
            raise err(409, "BknAgent.Task.ConfigurationUnavailable")
        actual = await resolve_task_model(agent, execution)
        plan = req.planned_model
        if (plan.model_id != actual.model_id or plan.context_tokens != actual.context_tokens or
                plan.max_output_tokens > actual.max_output_tokens or plan.max_output_tokens >= actual.context_tokens):
            raise err(409, "BknAgent.Task.ConfigurationUnavailable")
        agent = agent.model_copy(update={"model": actual.model_name,
            "limits": agent.limits.model_copy(update={"max_output_tokens": plan.max_output_tokens})})
        execution.update(model=actual.model_name, model_id=actual.model_id)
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



def merge_model_usage(task: TaskOut, entries: list[dict]) -> TaskOut:
    """Rebuild totals from the original request identities, including late receipts."""
    receipts = task.model_requests
    if receipts is None or task.status not in ("succeeded", "failed"):
        return task
    for receipt in receipts:
        matching = [entry for entry in entries if isinstance(entry, dict)
                    and entry.get("client_request_id") == receipt.client_request_id]
        if len(matching) == 1:
            entry = matching[0]
            gateway_id = entry.get("gateway_request_id")
            counts = (entry.get("input_tokens"), entry.get("output_tokens"))
            if isinstance(gateway_id, str) and gateway_id and receipt.gateway_request_id in (None, gateway_id):
                receipt.gateway_request_id = gateway_id
                if isinstance(entry.get("metering_records"), list):
                    receipt.metering_records = entry["metering_records"]
                receipt.metering_state = "unconfirmed"
                if (entry.get("metering_state") == "confirmed"
                        and all(type(value) is int and value >= 0 for value in counts)
                        and type(entry.get("finished_at")) is int and entry["finished_at"] > 0):
                    receipt.input_tokens, receipt.output_tokens = counts
                    receipt.finished_at = receipt.finished_at or entry["finished_at"]
                    receipt.model_id = entry.get("model_id") or receipt.model_id
                    receipt.metering_state = "confirmed"
                    if receipt.status == "running":
                        receipt.status = "cancelled"
        if receipt.metering_state is None:
            # Only a gateway metering receipt can establish confirmation.
            receipt.metering_state = "unconfirmed"
    # A duplicate gateway ID is ambiguous and cannot contribute twice.
    gateway_ids = Counter(receipt.gateway_request_id for receipt in receipts if receipt.gateway_request_id)
    client_ids = Counter(receipt.client_request_id for receipt in receipts)
    def unique(receipt):
        return client_ids[receipt.client_request_id] == 1 and (
            not receipt.gateway_request_id or gateway_ids[receipt.gateway_request_id] == 1)
    for receipt in receipts:
        if not unique(receipt):
            receipt.metering_state = "unconfirmed"
    known = [receipt for receipt in receipts if receipt.input_tokens is not None
             and receipt.output_tokens is not None and unique(receipt)]
    task.input_tokens = sum(receipt.input_tokens for receipt in known) if known or not receipts else None
    task.output_tokens = sum(receipt.output_tokens for receipt in known) if known or not receipts else None
    task.model_calls = len(known)
    task.unmetered_calls = len(receipts) - len(known) + sum(
        receipt.metering_state != "confirmed" for receipt in known
    )
    return task


async def reconcile_model_usage(task: TaskOut, account: Account) -> TaskOut:
    if task.model_requests is None or task.status not in ("succeeded", "failed"):
        return task
    pending = any(receipt.metering_state != "confirmed" for receipt in task.model_requests)
    entries = []
    if pending:
        try:
            async with aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=4)) as client:
                async with client.get(
                    f"{config.MF_MODEL_API_PRIVATE_BASE}/model-request-receipts/{task.task_id}",
                    headers={"x-account-id": account.account_id, "x-account-type": account.account_type},
                    allow_redirects=False,
                ) as response:
                    if response.status == 200:
                        payload = await response.json()
                        if isinstance(payload, dict) and isinstance(payload.get("entries"), list):
                            entries = payload["entries"]
        except (aiohttp.ClientError, TimeoutError, ValueError, TypeError):
            pass
    return merge_model_usage(task, entries)


@router.get("/tasks/{task_id}", response_model=TaskOut)
async def get_task(
    task_id: str,
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
):
    task = await dao.get_task(session, task_id, account_id=account.account_id)
    if not task or task.agent_id == PROJECT_CHAT_AGENT_ID:  # Scoped runs use /executions.
        raise not_found("task", task_id)
    return await reconcile_model_usage(task, account)
