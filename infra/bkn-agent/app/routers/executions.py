# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Narrow user execution surface; legacy service routes remain unchanged."""

import asyncio
import hashlib
import logging
import json
import uuid
from dataclasses import dataclass
from typing import Annotated, Any, Awaitable, Callable

import anyio
from fastapi import APIRouter, Depends, Header, HTTPException
from fastapi.responses import StreamingResponse
from pydantic import ValidationError
from sqlalchemy.ext.asyncio import AsyncSession

from app import dao
from app import extension
from app.assistant import usage
from app.auth import Account
from app.commons.i18n import build_error_content
from app.config import config
from app.core import builtin_tools
from app.core.agent_settings import merge
from app.core.graph import stream_chat, thread_in_use
from app.core import llm
from app.core.llm import build_chat_model
from app.core.public_chat import PublicChat
from app.db import SessionLocal, get_session
from app.errors import err, not_found
from app.model_manager import resolve_authorized_model
from app.models import AgentOut, AgentSetting, ChatRequest, ExecutionOut, ExecutionRequest
from app.public_auth import (
    PUBLIC_AGENT_IDS,
    authorize_execution,
    authorize_network_setting,
    builtin_served,
    get_execution_account,
)

logger = logging.getLogger("bkn-agent.executions")
router = APIRouter()
_PROTOCOL = "public-execution-v1"
# Like the existing chat/thread guard, this is deliberately single-replica.
_active: dict[str, asyncio.Task] = {}
_thread_claims: set[str] = set()


def _layer(row) -> AgentSetting | None:
    """A stored layer that no longer validates is skipped rather than failing runs."""
    if row is None:
        return None
    try:
        return AgentSetting.model_validate(row.f_content)
    except ValueError:
        return None


def _identity(account: Account) -> dict:
    return {"account_id": account.account_id, "account_type": account.account_type}


def failure_of(code: str | None) -> dict:
    """The terminal error: the code's own localized text, and the upstream's
    error when it gave one. A failure that says more than its code is kept as
    JSON: with the upstream's error, or, of a structured execution's rejected
    result, with the stage, field and reason of the check that failed."""
    diagnostic = None
    if code and code.startswith("{"):
        try:
            candidate = json.loads(code)
            if isinstance(candidate, dict) and isinstance(candidate.get("code"), str):
                diagnostic = candidate
                code = candidate["code"]
        except ValueError:
            pass
    code = code if code and code.startswith("BknAgent.") else "BknAgent.Execution.Failed"
    error = {"code": code, "detail": build_error_content(code)["detail"]}
    if diagnostic:
        error.update({key: diagnostic[key] for key in ("stage", "field", "reason") if isinstance(diagnostic.get(key), str)})
        if isinstance(diagnostic.get("upstream"), dict):
            error["upstream"] = diagnostic["upstream"]
    return error


def _decode(task) -> ExecutionOut:
    data = json.loads(task.output) if task.output else None
    status = task.status
    if task.status == "failed" and task.failure_detail == "cancelled":
        status = "cancelled"
    return ExecutionOut(
        run_id=task.task_id,
        agent_id=task.agent_id,
        thread_id=task.parent_thread_id,
        status=status,
        result=data if status == "succeeded" else None,
        error=failure_of(task.failure_detail) if status == "failed" else None,
    )


async def _authorize_structured(
    structured: extension.StructuredExecution, account: Account, kn_id: str, request: dict
) -> None:
    """What a structured run needs of its account: what the execution says, or
    by default write access to the network's settings, since most of them design
    something for the network."""
    if structured.authorize is not None:
        await structured.authorize(account, kn_id, request)
    else:
        await authorize_network_setting(account, kn_id, write=True)


async def _owned(session, run_id, account):
    task = await dao.get_task(session, run_id, account_id=account.account_id)
    info = (task.input or {}) if task else {}
    structured = extension.structured_execution(info.get("protocol") or "")
    if (
        not task
        or (info.get("protocol") != _PROTOCOL and structured is None)
        or info.get("subject") != _identity(account)
    ):
        raise not_found("task", run_id)
    scope = info["request"]["context"]
    project_id = scope.get("project_id")
    if project_id is not None:
        project = extension.project_chat_execution(task.agent_id)
        if (not project or not builtin_served(task.agent_id) or account.delegation is not None
                or account.account_type != "user" or structured is not None):
            raise not_found("task", run_id)
        await project.authorize(account, project_id)
        return task
    kn_id = scope["kn_id"]
    # An execution credential reaches only runs on its network and Agent: any
    # other run of the same person is not there for it.
    if account.delegation is not None and (
        info["protocol"] != _PROTOCOL
        or kn_id != account.delegation.kn_id
        or task.agent_id != account.delegation.agent_id
    ):
        raise not_found("task", run_id)
    if structured is not None:
        if task.agent_id != structured.agent_id or not info.get(structured.request_key):
            raise not_found("task", run_id)
        await _authorize_structured(structured, account, kn_id, info[structured.request_key])
    else:
        await authorize_execution(account, kn_id)
    return task


@router.get("/executions/{run_id}", response_model=ExecutionOut)
async def get_execution(
    run_id: str,
    account: Account = Depends(get_execution_account),
    session: AsyncSession = Depends(get_session),
):
    return _decode(await _owned(session, run_id, account))


@router.post("/executions/{run_id}/cancel", response_model=ExecutionOut)
async def cancel_execution(
    run_id: str,
    account: Account = Depends(get_execution_account),
    session: AsyncSession = Depends(get_session),
):
    task = await _owned(session, run_id, account)
    driver = _active.get(run_id)
    if task.status in {"pending", "running"} and driver is not None:
        if not driver.cancelling():
            driver.cancel()
        # Cancellation is a request. GET observes the persisted terminal after
        # the generator's finally; do not claim cancellation before it happens.
    elif task.status == "pending":
        await dao.finish_execution(
            session, run_id, "failed", failure_detail="cancelled"
        )
        session.expire_all()
        task = await dao.get_task(session, run_id, account_id=account.account_id)
    return _decode(task)


@router.post(
    "/executions",
    response_class=StreamingResponse,
    responses={
        200: {
            "description": "SSE: meta, reasoning, token, tool_started, tool_finished, usage, result, terminal. "
            "reasoning carries the model's streamed thinking when it provides any; it is never "
            "part of the answer. "
            "Each event carries run_id and sequence. result.content.answer is the last "
            "assistant message; text streamed before tool calls is progress, not the answer. "
            "A built-in provider may check that message against what the run found; when a "
            "figure disagrees it is rewritten once without tools, and the rewrite, which is "
            "not streamed as tokens, is the answer. "
            "result.content.incomplete_reason is present only when the answer is incomplete: length "
            "means the model's output limit still cut it short after it was asked to write it shorter. "
            "The execution still succeeds; show the answer as possibly incomplete. "
            "result.content.interaction_id is present only when Context Loader opened "
            "a lifecycle-issued Interaction; GET and replay retain the same reference. "
            "result.content.citations lists the source-text blocks (instances of an object type "
            "tagged bkn_source_text) that this run's search_instance or query_object_instance "
            "returned and whose block_id property the answer writes out as a whole identifier, in "
            "the order the answer first writes them: {index, document_name, document_id, "
            "content_version, block_id, chunk_id, page_no, section_path, char_start, char_end, "
            "excerpt, object_type_id, tool_call_id}, a field the network does not model being null. "
            "A block_id with no letter is never matched, and one that several retrieved documents "
            "share is cited only for the documents the answer also names. bkn-agent builds it from "
            "the tool results, not from the model; it is empty when nothing qualifies. A result "
            "stored before this field existed has no citations key: read it as empty. "
            "tool_finished of a built-in provider's tool may carry progress, {<result key>: what "
            "the run planned since the previous one}, to show before the run ends; the final "
            "result stays authoritative. "
            "Successful result is persisted before "
            "result/terminal; terminal.status is succeeded/failed/cancelled. Retries return "
            "meta and the existing terminal; an active retry returns 409. Disconnect cancels execution. "
            "While a run is quiet, the stream sends an SSE comment line (`: ping`) every "
            "BKN_AGENT_SSE_HEARTBEAT_S seconds (15 by default), so a proxy does not close it as idle; "
            "it carries no event and clients ignore it.",
            "content": {"text/event-stream": {"schema": {"type": "string"}}},
        }
    },
)
async def execute(
    req: ExecutionRequest,
    account: Account = Depends(get_execution_account),
    session: AsyncSession = Depends(get_session),
    thinking_mode: Annotated[str, Header(
        alias="x-bkn-agent-thinking-mode",
        description="`enabled` or `disabled` turns the model's reasoning on or off for the whole run, "
        "as for /chat and the task routes; `first` turns it on for the first model call of the "
        "question only (deciding what it needs) and off for the reads and the answer after it. "
        "Any other value leaves it to the model.",
    )] = "",
):
    # A reasoning model can spend minutes thinking between tool calls. The model is built both while
    # the run is set up and while it streams, so both see the mode.
    thinking_token = llm.set_thinking_mode(thinking_mode)
    try:
        response = await _execute_impl(req, account, session)
    finally:
        llm.reset_thinking_mode(thinking_token)
    response.body_iterator = llm.with_thinking_mode(response.body_iterator, thinking_mode)
    return response


async def execute_structured(
    req: ExecutionRequest,
    account: Account,
    session: AsyncSession,
    structured: extension.StructuredExecution,
    design: Any,
):
    """Run a structured execution (see ``extension.StructuredExecution``) for
    ``design``, its request, as ``req`` asks; the route that serves it builds
    ``req`` from the request."""
    return await _execute_impl(req, account, session, structured, design)


class _NeverRaised(Exception):
    """Stands for a structured execution's error on a run that has none."""


async def _execute_impl(
    req: ExecutionRequest,
    account: Account,
    session: AsyncSession,
    structured: extension.StructuredExecution | None = None,
    design: Any = None,
):
    project = extension.project_chat_execution(req.agent_id)
    project_id = req.context.project_id
    if (project_id is not None) != (project is not None) or (project and structured):
        raise err(409, "BknAgent.Execution.Unsupported")
    if not project and req.turn_context is not None:
        raise err(409, "BknAgent.Execution.Unsupported")
    # Only the built-in Agents admitted on the public surface run here.
    if not project and req.agent_id not in PUBLIC_AGENT_IDS and not (
        structured and req.agent_id == structured.agent_id
    ):
        raise not_found("agent", req.agent_id)
    # Built-in Agents behind Professional features answer as missing below it.
    if not builtin_served(req.agent_id):
        raise not_found("agent", req.agent_id)
    if req.context.purpose and req.agent_id != "eval_assistant":
        raise err(409, "BknAgent.Execution.Unsupported")
    # A draft revision belongs to the draft: alone it reads the draft; beside another
    # version it has nothing to pin and is dropped, so the question still runs.
    if req.context.draft_revision is not None and req.context.kn_version != "draft":
        if req.context.kn_version is None:
            req.context.kn_version = "draft"
        else:
            req.context.draft_revision = None
    # An execution credential acts only on the network and Agent it was issued for.
    if account.delegation is not None and (
        structured
        or project
        or req.agent_id != account.delegation.agent_id
        or req.context.kn_id != account.delegation.kn_id
    ):
        raise err(403, "BknAgent.Execution.Forbidden")
    agent = await dao.get_agent(session, req.agent_id)
    if not agent or agent.status != "published" or agent.mode != "chat":
        raise not_found("agent", req.agent_id)
    if project:
        if account.account_type != "user":
            raise err(403, "BknAgent.Execution.Forbidden")
        await project.authorize(account, project_id)
    elif structured:
        if account.account_type != "user":
            raise err(403, "BknAgent.Execution.Forbidden")
        await _authorize_structured(
            structured, account, req.context.kn_id, design.model_dump(mode="json")
        )
    else:
        await authorize_execution(account, req.context.kn_id)
    if structured and (agent.tools or agent.skills):
        raise err(409, "BknAgent.Execution.Unsupported")
    if not structured and any(
        ref.get("type") not in ("context_loader", "builtin") for ref in agent.tools
    ):
        raise err(409, "BknAgent.Execution.Unsupported")
    try:
        provider = builtin_tools.provider_of(agent.tools)
    except ValueError:
        raise err(409, "BknAgent.Execution.Unsupported")
    if project:
        if (provider is None or provider.name != project.provider_name or agent.skills
                or any(ref.get("type") != "builtin" for ref in agent.tools)):
            raise err(409, "BknAgent.Execution.Unsupported")
        try:
            provider_context = project.turn_context_model.model_validate(req.turn_context or {})
        except ValidationError:
            raise err(400, "BknAgent.Execution.Unsupported") from None
        network_row = None
    else:
        provider_context = _provider_context(req, provider)
        network_row = await dao.get_network_setting(session, agent.agent_id, req.context.kn_id)
    user_row = await dao.get_user_setting(session, agent.agent_id, account.account_id)
    effective = merge(
        agent,
        _layer(network_row),
        network_row.f_version if network_row else 0,
        _layer(user_row),
        user_row.f_version if user_row else 0,
    )
    agent = effective.agent
    if req.context.purpose == "eval_root_cause":
        # A prompt is not a sandbox. Remove all runtime tools/skills regardless
        # of shared/network/user configuration; supplemental reads are performed
        # by Eval against the requesting user's frozen evidence references.
        agent = agent.model_copy(update={"tools": [], "skills": []})
        effective.allowed_tools = set()
        effective.allowed_builtin_tools = set()
        provider, provider_context = None, None
    if structured and (agent.tools or agent.skills):
        raise err(409, "BknAgent.Execution.Unsupported")

    # Without a model choice the request is stored (and fingerprinted) as before.
    request_data = req.model_dump(
        mode="json", exclude={"model_id"} if req.model_id is None else None
    )
    # Unset optional scope stays out of the record, so the fingerprint and the
    # thread's context check match requests made before these fields existed.
    for name in ("purpose", "kn_version", "draft_revision", "workshop_task"):
        if getattr(req.context, name) is None:
            request_data["context"].pop(name, None)
    if project:
        request_data["context"] = {"project_id": project_id}
        request_data["turn_context"] = provider_context.model_dump(mode="json")
    else:
        request_data["context"].pop("project_id", None)
        request_data.pop("turn_context", None)
    design_data = design.model_dump(mode="json") if structured else None
    model_id = design.model_id if structured else req.model_id
    protocol = structured.protocol if structured else _PROTOCOL
    fingerprint = hashlib.sha256(
        json.dumps(design_data or request_data, sort_keys=True).encode()
    ).hexdigest()
    run_id = str(
        uuid.uuid5(
            uuid.NAMESPACE_URL,
            json.dumps(
                [account.account_type, account.account_id, req.client_request_id]
            ),
        )
    )
    previous = await dao.get_task(session, run_id, account_id=account.account_id)
    if previous:
        return _replay(previous, fingerprint, account, protocol)
    # What other services run for the user with an execution credential is not the user's own use.
    counted = account.account_type == "user" and account.delegation is None
    if counted:
        await usage.check_limit(session, account)
    thread_id = req.thread_id or str(uuid.uuid4())
    if req.thread_id:
        row = await dao.get_thread_row(session, thread_id)
        origin = await dao.execution_thread_input(session, thread_id)
        if (
            not row
            or row.f_account_id != account.account_id
            or row.f_agent_id != agent.agent_id
            or not origin
            or origin.get("protocol") != protocol
            or origin.get("subject") != _identity(account)
        ):
            raise not_found("thread", thread_id)
        if origin["request"]["context"] != request_data["context"]:
            raise err(409, "BknAgent.Execution.Conflict")
        if project and (origin["request"].get("turn_context") or {}).get("conversation_id") != request_data["turn_context"].get("conversation_id"):
            raise err(409, "BknAgent.Execution.Conflict")
        if structured and origin.get(structured.request_key, {}).get("scope") != design_data["scope"]:
            raise err(409, "BknAgent.Execution.Conflict")
        # The model chosen when the thread began stays for every later turn.
        origin_model = (
            origin.get(structured.request_key, {}) if structured else origin["request"]
        ).get("model_id")
        if origin_model != model_id:
            raise err(409, "BknAgent.Execution.Conflict")
    if model_id:
        selected_model = await resolve_authorized_model(model_id)
        if selected_model.model_type != "llm":
            raise err(400, "BknAgent.Execution.Unsupported")
        agent = agent.model_copy(
            update={"model": selected_model.model_name}
        )
    # A running delete holds the thread as in use, and a delete refuses a
    # claimed thread. One that finished during the checks above is caught by
    # reading the row again, so the turn cannot recreate a deleted thread.
    if thread_id in _thread_claims or thread_in_use(thread_id):
        raise err(409, "BknAgent.Thread.Busy", thread_id=thread_id)
    _thread_claims.add(thread_id)
    try:
        if req.thread_id:
            # A fresh session: this request's transaction may still see the row.
            async with SessionLocal() as fresh:
                if not await dao.get_thread_row(fresh, thread_id):
                    raise not_found("thread", thread_id)
        agent_version = await dao.current_version(session, agent.agent_id)
        task_input = {
            "protocol": protocol,
            "subject": _identity(account),
            "request": request_data,
            **({structured.request_key: design_data} if structured else {}),
            "fingerprint": fingerprint,
            "agent_snapshot": agent.model_dump(mode="json"),
            "setting_versions": effective.versions,
            # The Agent version (model, tools, limits, Prompt version) this run used.
            "agent_version": agent_version.f_version if agent_version else None,
        }
        created = await dao.reserve_execution(
            session, run_id, agent.agent_id, task_input, account.account_id, thread_id
        )
        if not created:
            _thread_claims.discard(thread_id)
            return _replay(
                await dao.get_task(session, run_id, account_id=account.account_id),
                fingerprint,
                account,
                protocol,
            )
    except BaseException:
        _thread_claims.discard(thread_id)
        raise
    public = PublicChat(
        run_id,
        req.context.kn_id,
        kn_version=req.context.kn_version,
        draft_revision=req.context.draft_revision,
        project_id=project_id,
    )
    public.instructions = effective.instructions
    public.allowed_tools = effective.allowed_tools
    public.allowed_builtin_tools = effective.allowed_builtin_tools
    run = (
        builtin_tools.Run(
            provider=provider,
            kn_id=req.context.kn_id,
            context=provider_context,
            account_id=account.account_id,
            account_type=account.account_type,
            run_id=run_id,
            project_id=project_id,
        )
        if provider
        else None
    )
    public.builtin_run = run
    if structured:
        public.invalid_code = structured.invalid_code

    async def on_stored(status: str):
        if public.usage:
            async with SessionLocal() as counting:
                await usage.record(counting, account, source="page", model=agent.model or "", usage=public.usage)

    return _response(turn_events(Turn(
        run_id=run_id,
        thread_id=thread_id,
        agent=agent,
        account=account,
        message=req.message,
        context=request_data["context"],
        public=public,
        run=run,
        structured=structured,
        design=design,
        on_stored=on_stored if counted else None,
    )))


@dataclass
class Turn:
    """One admitted turn: its record is reserved and its thread claimed. The
    entry points check their own requests; from here on they share one path."""

    run_id: str
    thread_id: str
    agent: AgentOut
    account: Account
    message: str
    # What the result repeats of the request's scope.
    context: dict
    public: PublicChat
    run: builtin_tools.Run | None = None
    structured: extension.StructuredExecution | None = None
    design: Any = None
    # Added to the Agent's own prompt; a structured turn has its own.
    system_extension: str | None = None
    # Takes the record into running; False when something ended it first.
    begin: Callable[[AsyncSession, str], Awaitable[bool]] = dao.begin_execution
    # An entry point whose runs can wait for the user: stores what the run waits
    # for and returns what to keep on its record and the events that say it.
    on_pause: Callable[[], Awaitable[tuple[dict, list[str]]]] | None = None
    # Called with the outcome once it is stored, paused included.
    on_stored: Callable[[str], Awaitable[None]] | None = None


async def turn_events(turn: Turn):
    run_id, thread_id, agent, account = turn.run_id, turn.thread_id, turn.agent, turn.account
    public, run, structured, design = turn.public, turn.run, turn.structured, turn.design
    extension_text = structured.instructions(design) if structured else turn.system_extension
    provider = run.provider if run else None
    _active[run_id] = asyncio.current_task()
    status, output, failure = "failed", None, "cancelled"
    stream = None
    proposal = None
    fragment = None
    paused, pause_events = None, []
    try:
        timeout_s = (
            agent.limits.timeout_s
            if agent.limits and agent.limits.timeout_s
            else config.DEFAULT_TIMEOUT_S
        )
        async with asyncio.timeout(public.time_left(timeout_s)), SessionLocal() as execution_session:
            yield public.event(
                "meta", {"thread_id": thread_id, "agent_id": agent.agent_id}
            )
            if not await turn.begin(execution_session, run_id):
                yield public.event("terminal", {"status": "cancelled"})
                return
            # load_tools builds this run's built-in tools from it.
            builtin_tools.set_current(run)
            stream = await stream_chat(
                execution_session,
                agent,
                ChatRequest(
                    agent_id=agent.agent_id,
                    thread_id=thread_id,
                    message=turn.message,
                    response_format=structured.schema(design) if structured else None,
                ),
                account.account_id,
                account.account_type,
                public=public,
                **({"system_extension": extension_text} if extension_text else {}),
            )
            async for event in stream:
                # Old graph emits done/error after its own cleanup; public
                # protocol owns persistence and emits exactly one terminal.
                if event.startswith("event: done\n"):
                    status, failure = "succeeded", None
                elif event.startswith("event: paused\n") and turn.on_pause:
                    status, failure = "paused", None
                elif event.startswith("event: error\n"):
                    status = "failed"
                    data = json.loads(event.split("data: ", 1)[1])
                    if structured and data["code"] == structured.invalid_code:
                        failure = structured.failure(structured.schema_error())
                    elif data.get("upstream"):
                        failure = json.dumps(
                            {"code": data["code"], "upstream": data["upstream"]}, ensure_ascii=False
                        )
                    else:
                        failure = data["code"]
                elif structured and event.startswith("event: structured\n"):
                    data = json.loads(event.split("data: ", 1)[1])
                    try:
                        proposal = structured.validate(data["content"], design)
                    except structured.error as error:
                        model = build_chat_model(
                            agent.model,
                            streaming=False,
                            max_output_tokens=agent.limits.max_output_tokens if agent.limits else None,
                        )
                        proposal = await structured.repair(model, data["content"], design, error)
                    public.final = structured.summary(proposal)
                elif not event.startswith("event: meta\n"):
                    yield event
        if status == "paused":
            paused, pause_events = await turn.on_pause()
            paused["usage"] = public.usage
            paused["spent"] = public.spending()
        if status == "succeeded":
            if structured and proposal is None:
                raise ValueError(f"{structured.agent_id} did not return its {structured.result_key}")
            if run is not None:
                try:
                    fragment = provider.result(run)
                except ValueError:
                    logger.exception("public execution %s returned an invalid %s", run_id, provider.result_key)
                    raise err(500, "BknAgent.Execution.ResultInvalid")
            answer = public.final if public.final is not None else "".join(public.answer)
            output = json.dumps(
                {
                    "answer": answer,
                    # A structured summary is written here, not by the model.
                    **({"incomplete_reason": "length"} if public.cut_short and not structured else {}),
                    "context": turn.context,
                    **({"interaction_id": public.interaction_id} if public.interaction_id else {}),
                    "prompt_version": public.prompt_version,
                    "usage": public.usage or None,
                    # Built from the source-text blocks this run's tools
                    # returned, never written by the model.
                    "citations": public.citations(answer),
                    **({structured.result_key: proposal} if structured else {}),
                    **({provider.result_key: fragment} if run is not None else {}),
                },
                ensure_ascii=False,
            )
    except asyncio.CancelledError:
        # An explicit cancel can still send its terminal. On disconnect the
        # transport may refuse it; the persisted state remains authoritative.
        status, failure = "failed", "cancelled"
    except TimeoutError:
        status = "failed"
        failure = "BknAgent.Chat.Timeout"
    except (structured.error if structured else _NeverRaised) as exc:
        status = "failed"
        failure = structured.failure(exc)
        logger.warning(
            "%s rejected run_id=%s failure=%s", structured.result_key, run_id, failure
        )
    except HTTPException as exc:
        status = "failed"
        failure = (
            exc.detail.get("code", "BknAgent.Execution.Failed")
            if isinstance(exc.detail, dict)
            else "BknAgent.Execution.Failed"
        )
    except Exception:
        logger.exception("public execution %s failed outside the chat loop", run_id)
        status = "failed"
        failure = "BknAgent.Execution.Failed"
    finally:
        # The tool loop is over. A later stop cannot interrupt the terminal
        # commit; its response may remain running until GET observes it.
        _active.pop(run_id, None)

        # A fresh session is required: the stream may have disconnected or
        # the original session may be in a failed transaction.
        async def finish():
            try:
                try:
                    if stream is not None:
                        await stream.aclose()
                finally:
                    async with SessionLocal() as cleanup_session:
                        if status == "paused":
                            await dao.pause_execution(cleanup_session, run_id, paused)
                        else:
                            await dao.finish_execution(
                                cleanup_session, run_id, status, output, failure
                            )
                    if turn.on_stored:
                        try:
                            await turn.on_stored(status)
                        except Exception:
                            # Bookkeeping; the run's own record is already stored.
                            logger.exception("public execution %s could not be counted", run_id)
            finally:
                _active.pop(run_id, None)
                _thread_claims.discard(thread_id)

        # Starlette cancels the streaming scope on disconnect. Shield the
        # DB commit in this same task/context, without detached cleanup jobs.
        with anyio.CancelScope(shield=True):
            await finish()
    if status == "succeeded":
        if structured:
            yield public.event(structured.result_key, {"content": proposal})
        yield public.event(
            "usage",
            {"available": bool(public.usage), "usage": public.usage or None},
        )
        yield public.event("result", {"content": json.loads(output)})
    for event in pause_events:
        yield event
    yield public.event(
        "terminal",
        {
            "status": status
            if status in ("succeeded", "paused")
            else "cancelled"
            if failure == "cancelled"
            else "failed",
            **(
                {"error": failure_of(failure)}
                if failure and failure != "cancelled"
                else {}
            ),
        },
    )


# Kept so that a task nobody awaits is not collected.
_driven: set[asyncio.Task] = set()


def detached(events):
    """The events of a run that is driven in a task of its own: a reader that leaves does not end it."""
    queue: asyncio.Queue = asyncio.Queue()

    async def drive():
        try:
            async for event in events:
                queue.put_nowait(event)
        except Exception:
            logger.exception("a detached run broke off")
        finally:
            queue.put_nowait(None)

    task = asyncio.create_task(drive())
    _driven.add(task)
    task.add_done_callback(_driven.discard)

    async def read():
        while (event := await queue.get()) is not None:
            yield event

    return read()


async def shutdown() -> None:
    """End the detached runs as cancelled."""
    for task in _driven:
        # Only one still in its turn: what stores the outcome is not interrupted.
        if task in _active.values() and not task.cancelling():
            task.cancel()
    await asyncio.gather(*_driven, return_exceptions=True)


def _provider_context(req: ExecutionRequest, provider):
    """The request context a builtin provider reads. What a page sends never refuses
    the question: context an Agent has no provider for is ignored, and a provider's
    context that is missing or not valid is read as empty."""
    if provider is None:
        return None
    value = getattr(req.context, provider.context_key, None)
    try:
        return provider.context_model.model_validate(value or {})
    except ValidationError as exc:
        logger.warning(
            "%s context not valid, read as empty: %s", provider.name, exc.errors()[0].get("msg", "")
        )
        return provider.context_model.model_validate({})


_HEARTBEAT = b": ping\n\n"


class _HeartbeatResponse(StreamingResponse):
    """An event stream that writes an SSE comment line whenever it has been quiet for
    `config.SSE_HEARTBEAT_S`. A model thinking or a tool running can send nothing for minutes,
    and a proxy closes a connection that stays quiet for its read timeout; a closed connection
    cancels the run, unless it is `detached`. The events are still read in this task, so a cancel,
    the run's timeout and a disconnect reach the generator as before; the beat only writes between
    them."""

    async def stream_response(self, send):
        await send({"type": "http.response.start", "status": self.status_code, "headers": self.raw_headers})
        loop = asyncio.get_running_loop()
        interval = config.SSE_HEARTBEAT_S
        lock = asyncio.Lock()
        last = loop.time()

        async def write(chunk, more=True):
            nonlocal last
            async with lock:
                await send({"type": "http.response.body", "body": chunk, "more_body": more})
                last = loop.time()

        async def beat():
            while True:
                await asyncio.sleep(max(0.0, last + interval - loop.time()))
                if loop.time() - last >= interval:
                    await write(_HEARTBEAT)

        heartbeat = asyncio.create_task(beat()) if interval > 0 else None
        if heartbeat is not None:
            # A beat that failed on a closed connection says nothing the stream does not.
            heartbeat.add_done_callback(lambda task: task.cancelled() or task.exception())
        try:
            async for chunk in self.body_iterator:
                if not isinstance(chunk, bytes | memoryview):
                    chunk = chunk.encode(self.charset)
                await write(chunk)
        finally:
            if heartbeat is not None:
                heartbeat.cancel()
        await write(b"", more=False)


def _response(events):
    return _HeartbeatResponse(
        events,
        media_type="text/event-stream",
        headers={"Cache-Control": "no-cache", "X-Accel-Buffering": "no"},
    )


def _replay(task, fingerprint, account, protocol=_PROTOCOL):
    if (
        not task
        or (task.input or {}).get("protocol") != protocol
        or task.input.get("subject") != _identity(account)
        or task.input.get("fingerprint") != fingerprint
    ):
        raise err(409, "BknAgent.Execution.Conflict")
    result = _decode(task)
    if result.status in {"pending", "running"}:
        raise err(409, "BknAgent.Execution.Conflict")
    scope = task.input["request"]["context"]
    public = PublicChat(task.task_id, scope.get("kn_id"), project_id=scope.get("project_id"))

    async def events():
        yield public.event(
            "meta", {"thread_id": task.parent_thread_id, "agent_id": task.agent_id}
        )
        structured = extension.structured_execution(protocol)
        if result.result is not None:
            if structured is not None:
                yield public.event(
                    structured.result_key, {"content": result.result.get(structured.result_key)}
                )
            yield public.event("result", {"content": result.result})
        yield public.event(
            "terminal",
            {
                "status": result.status,
                **({"error": result.error} if result.error else {}),
            },
        )

    return _response(events())
