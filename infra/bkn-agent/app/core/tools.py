import logging
import re
from typing import Any

from langchain_core.tools import StructuredTool
from pydantic_core import to_jsonable_python

from app import evidence, extension, observability
from app.core import builtin_tools, context_loader
from app.errors import bad_request

logger = logging.getLogger("bkn-agent.tools")


def _mcp_result_body_and_content(result: Any) -> tuple[dict[str, Any] | None, Any]:
    """Extract MCP structured content while preserving the model-visible content."""
    if isinstance(result, dict):
        return result, result
    if not isinstance(result, tuple) or len(result) != 2:
        return None, result
    content, artifact = result
    if not isinstance(artifact, dict):
        return None, content
    for key in ("structured_content", "structuredContent"):
        structured = artifact.get(key)
        if isinstance(structured, dict):
            return structured, content
    return None, content


def _context_loader_allowed_tools(tool_refs: list[dict]) -> set[str] | None:
    """Merge the allowlists of the Context Loader references.

    An older agent that declares no allowed_tools keeps loading everything; when
    every reference declares one, the union applies. A new read-only agent can
    therefore narrow precisely without changing how existing agents behave.
    """
    allow_list: set[str] = set()
    for ref in tool_refs:
        if ref.get("type") != "context_loader":
            continue
        allowed = ref.get("allowed_tools")
        if allowed is None:
            return None
        allow_list.update(str(name) for name in allowed)
    return allow_list


# LLM tool-name constraint, following the OpenAI function name rules.
_NAME_RE = re.compile(r"[^a-zA-Z0-9_-]")


def _safe_name(name: str, tool_id: str) -> str:
    cleaned = _NAME_RE.sub("_", name or "")[:64]
    if not re.search(r"[a-zA-Z0-9]", cleaned):
        cleaned = f"tool_{tool_id[:8]}"
    return cleaned


def _check_ref_types(tool_refs: list[dict]) -> None:
    """Reject a ref type nothing knows. toolbox and mcp are known (Professional)
    even where this edition cannot load them; see _split_paid_refs."""
    for ref in tool_refs:
        kind = ref.get("type")
        if kind not in ("agent", "context_loader", "builtin", *extension.PAID_TOOL_TYPES):
            raise bad_request("BknAgent.ToolRef.UnknownType", ref=str(ref))


def _split_paid_refs(tool_refs: list[dict]) -> tuple[list[dict], list[dict], list[dict]]:
    """Return (toolbox refs, mcp refs, the rest), skipping the paid refs this
    edition cannot run.

    An agent saved under Professional keeps its refs when the deployment drops to
    Community; it must still run, so the paid refs are skipped with a logged
    reason instead of failing the run.
    """
    toolbox = [r for r in tool_refs if r.get("type") == "toolbox"]
    mcp = [r for r in tool_refs if r.get("type") == "mcp"]
    rest = [r for r in tool_refs if r.get("type") not in extension.PAID_TOOL_TYPES]
    if extension.mounts() is None and (toolbox or mcp):
        logger.warning(
            "[Tools] skipped %d toolbox and %d mcp tool reference(s): they need the "
            "Professional edition, which is not available in this deployment",
            len(toolbox),
            len(mcp),
        )
        return [], [], rest
    return toolbox, mcp, rest


async def _agent_tool(
    ref: dict, account_id: str, account_type: str, depth: int, parent_thread_id: str | None
) -> StructuredTool:
    """Wrap a mode=task agent as a tool (agent-as-tool). Execution follows the
    same path as /run, and the persisted task carries parent_thread_id so a
    sub-task stays just as observable."""
    from app import dao
    from app.core import runner
    from app.db import SessionLocal
    from app.public_auth import get_served_agent

    agent_id = ref.get("agent_id")
    if not agent_id:
        raise bad_request("BknAgent.ToolRef.AgentIdMissing", ref=str(ref))
    async with SessionLocal() as session:
        sub_agent = await get_served_agent(session, agent_id)
    # Same door as /run (mode=task) and /invoke (published): otherwise a draft
    # or chat agent could be executed statelessly through a tool reference,
    # bypassing the semantics every other API entry point enforces.
    if not sub_agent or sub_agent.status != "published":
        raise bad_request("BknAgent.ToolRef.AgentUnavailable", agent_id=agent_id)
    if sub_agent.mode != "task":
        raise bad_request("BknAgent.ToolRef.AgentNotTask", agent_id=agent_id, mode=sub_agent.mode)

    async def call_sub_agent(message: str) -> str:
        """Call a child agent for a one-shot task and return its final response."""
        async with SessionLocal() as session:
            task = await dao.create_task(
                session, sub_agent.agent_id, {"message": message}, account_id, parent_thread_id
            )
            await dao.set_task_status(session, task.task_id, "running")
        event = evidence.agent_as_tool_invoked(
            parent_thread_id=parent_thread_id,
            child_task_id=task.task_id,
            child_agent_id=sub_agent.agent_id,
            depth=depth + 1,
            message_hash=evidence.hash_value(message),
            operation_name="bkn.agent.agent_as_tool",
        )
        await evidence.submit_events([event] if event else [], account_id, account_type)
        try:
            output = await runner.run_agent_once(
                sub_agent,
                message,
                {},
                [],
                None,
                account_id,
                account_type,
                depth=depth + 1,
                task_id=task.task_id,
            )
        except Exception as e:
            async with SessionLocal() as session:
                await dao.set_task_status(session, task.task_id, "failed", failure_detail=str(e))
            raise
        async with SessionLocal() as session:
            await dao.set_task_status(session, task.task_id, "succeeded", output=output)
        return output

    name = _derive_agent_tool_name(ref, sub_agent.name, sub_agent.agent_id)
    description = (
        ref.get("description")
        or f"Call the child agent '{sub_agent.name}' for a one-shot task."
    )
    return StructuredTool.from_function(coroutine=call_sub_agent, name=name, description=description)


def _derive_agent_tool_name(ref: dict, agent_name: str, agent_id: str) -> str:
    """OpenAI-legal tool name for an agent-as-tool.

    AgentSpec.name allows Chinese and up to 100 chars, but an OpenAI function
    name must be ASCII [a-zA-Z0-9_-] and <=64 — so a raw `agent_{name}` like
    `agent_语义理解` makes the model 400 on every call before the tool even
    runs, and agent-as-tool is a core capability with a wide blast radius. Run
    the explicit (AgentToolRef.name) or derived name through the same sanitizer
    the toolbox tools use: it strips illegal chars, truncates to 64, and falls
    back to `tool_{agent_id prefix}` when nothing usable survives. Semantics are
    carried by the description instead.
    """
    raw_name = ref.get("name") or f"agent_{agent_name}"
    return _safe_name(raw_name, agent_id)


async def load_tools(
    tool_refs: list[dict],
    account_id: str,
    account_type: str,
    depth: int = 0,
    parent_thread_id: str | None = None,
    skill_ids: list[str] | None = None,
) -> list[Any]:
    _check_ref_types(tool_refs)
    toolbox_refs, mcp_refs, _ = _split_paid_refs(tool_refs)
    paid = extension.mounts()
    # Built-in tools come first so they win name collisions: they are the
    # platform's own and must not be displaced by an external tool of the same
    # name.
    tools: list[Any] = []
    for ref in tool_refs:
        if isinstance(ref, dict) and ref.get("type") == "builtin":
            reason = builtin_tools.unknown_reason(ref)
            if reason:
                raise bad_request("BknAgent.ToolRef.BuiltinUnknown", ref=reason)
            tools.extend(builtin_tools.tools_for(ref))
    # Professional: execution-factory toolboxes. Only explicit type=toolbox
    # entries are loaded and a failure is an error: agent.tools is the complete
    # tool set, so declaring nothing means having no tools.
    if paid is not None and toolbox_refs:
        tools.extend(await paid.load_toolbox_tools(toolbox_refs, account_id, account_type))
    if context_loader.wanted(tool_refs):
        # Only use the session the caller (runner or graph) already opened; never
        # open one here.
        #
        # This used to read `current_session() or await open_session()`, meant to
        # cover callers that invoke load_tools directly. In practice that leaked:
        # when the main handshake failed it opened a second interaction, while
        # the finally block in graph closes only the cl_session it holds (None at
        # that point), so the fallback interaction could never be closed. The
        # server allows one active interaction per conversation, so every turn
        # leaked one and the next turn was blocked by interaction_in_progress —
        # from its second turn onward a thread could never obtain tools again.
        #
        # No session means no tools. open_session already logged a warning, and
        # leaving the failure where it can be seen beats silently opening an
        # interaction nobody can close.
        session = context_loader.current_session()
        if session is not None:
            tools.extend(session.tools(_context_loader_allowed_tools(tool_refs)))
    if paid is not None and mcp_refs:
        tools.extend(await paid.load_mcp_tools(mcp_refs, account_id, account_type))
    for ref in tool_refs:
        if ref.get("type") == "agent":
            tools.append(await _agent_tool(ref, account_id, account_type, depth, parent_thread_id))

    # Professional: the read_skill_file tool never grows a tools node on its own:
    # it either rides along with existing tools or mounts once skills are
    # declared, which are the only thing it can read. If an agent with no tools
    # and no skills grew a tools node just for it, the model could still burn a
    # turn on an empty tool call — exactly the shape of #447.
    mount_skill_reader = paid is not None and (bool(tools) or bool(skill_ids))

    # Deduplicate name collisions, first one wins: builtin > toolbox > mcp > agent.
    # When mounted, read_skill_file claims its name up front: it is a first-class
    # part of skill loading and a design invariant, so a user tool of the same
    # name must not displace it — the user tool is dropped instead, with a
    # warning.
    reader = paid.skill_reader_tool(account_id, account_type) if mount_skill_reader else None
    seen: set[str] = {reader.name} if reader else set()
    deduped: list[Any] = []
    for t in tools:
        name = getattr(t, "name", None)
        if name in seen:
            logger.warning("[Tools] duplicate tool name %s dropped", name)
            continue
        if name:
            seen.add(name)
        deduped.append(t)
    if reader:
        deduped.append(reader)
    return deduped


def instrument_tool_calls(tools: list[Any], account_id: str, account_type: str) -> list[Any]:
    """Give every non-native LangChain tool call its own causal operation.

    Toolbox tools already emit at the HTTP boundary and carry a native marker,
    so wrapping them again would create duplicate business events.
    """
    instrumented: list[Any] = []
    for tool in tools:
        metadata = dict(getattr(tool, "metadata", None) or {})
        inner = getattr(tool, "coroutine", None)
        if inner is None or metadata.get("bkn_trace_native"):
            instrumented.append(tool)
            continue
        tool_name = str(getattr(tool, "name", "tool"))
        tool_id = str(metadata.get("bkn_tool_id") or tool_name)

        async def _traced(
            __inner=inner,
            __tool_name=tool_name,
            __tool_id=tool_id,
            __trust_mcp_receipt=(
                metadata.get("bkn_context_loader_trust_token")
                is context_loader._MCP_RECEIPT_TRUST_TOKEN
            ),
            **kwargs,
        ):
            operation_id, parent_event_id = evidence.new_operation()
            called = evidence.tool_called(
                tool_id=__tool_id,
                tool_name=__tool_name,
                toolbox_id=None,
                args_hash=evidence.hash_value(to_jsonable_python(kwargs)),
                operation_name="bkn.agent.tool.call",
                operation_id=operation_id,
                causation_event_id=parent_event_id,
            )
            headers = evidence.operation_headers(operation_id, called["event_id"] if called else parent_event_id or "")
            header_token = observability.set_operation_headers(headers)
            try:
                result = await __inner(**kwargs)
            except Exception as exc:
                observed = evidence.tool_result_observed(
                    tool_id=__tool_id,
                    tool_name=__tool_name,
                    toolbox_id=None,
                    result_hash=None,
                    result_length=None,
                    result_count=None,
                    success=False,
                    operation_name="bkn.agent.tool.call",
                    error_hash=evidence.hash_value(f"{type(exc).__name__}:{exc}"),
                    operation_id=operation_id,
                    causation_event_id=called["event_id"] if called else parent_event_id or "",
                )
                await evidence.submit_events([event for event in (called, observed) if event], account_id, account_type)
                raise
            finally:
                observability.reset_operation_headers(header_token)
            result_body, result_content = _mcp_result_body_and_content(result)
            result_text = result if isinstance(result, str) else str(result)
            observed = evidence.tool_result_observed(
                tool_id=__tool_id,
                tool_name=__tool_name,
                toolbox_id=None,
                result_hash=evidence.hash_value(result),
                result_length=len(result_text),
                result_count=evidence.result_count(result),
                success=True,
                operation_name="bkn.agent.tool.call",
                operation_id=operation_id,
                causation_event_id=called["event_id"] if called else parent_event_id or "",
            )
            evidence.record_fact_receipt(
                operation_id=operation_id,
                body=result_body,
                context_hash=evidence.tool_message_context_hash(result_content),
                trust_mcp_receipt=__trust_mcp_receipt,
            )
            await evidence.submit_events([event for event in (called, observed) if event], account_id, account_type)
            return result

        instrumented.append(tool.model_copy(update={"coroutine": _traced}))
    return instrumented


def apply_tool_call_cap(
    tools: list[Any],
    max_tool_calls: int | None,
    account_id: str = "",
    account_type: str = "",
    budget: dict | None = None,
) -> list[Any]:
    """Enforce AgentLimits.max_tool_calls. Once the turn's tool-call budget is
    spent, the tools return a notice string the model can converge on, rather
    than the limit being silently ignored. None means unlimited. `budget`, when
    given, is filled with the counter the calls draw on ("left"), so the budget
    notice reads the calls left from it."""
    if max_tool_calls is None:
        return tools
    if budget is None:
        budget = {}
    budget.update(left=max(max_tool_calls, 0), exhausted_emitted=False)
    capped: list[Any] = []
    for t in tools:
        inner = getattr(t, "coroutine", None)
        if inner is None:  # A synchronous tool (none are produced today) is left as it is
            capped.append(t)
            continue

        tool_name = getattr(t, "name", None)

        async def _guarded(
            __inner=inner,
            __tool_name=tool_name,
            __response_format=getattr(t, "response_format", "content"),
            **kwargs,
        ):
            if budget["left"] <= 0:
                if not budget["exhausted_emitted"]:
                    budget["exhausted_emitted"] = True
                    event = evidence.tool_budget_exhausted(
                        max_tool_calls=max_tool_calls,
                        operation_name="bkn.agent.tool.call",
                        tool_name=__tool_name,
                    )
                    await evidence.submit_events([event] if event else [], account_id, account_type)
                # The wording has to be categorical: with a mere "just answer"
                # the model keeps probing with retries and burns turns (observed
                # on the VM: nine empty turns before it converged).
                # This steers how the model should answer next, so it follows
                # the system-prompt boundary rather than the tool-description
                # one above; see the note in core/skills.py and #826.
                notice = (
                    f"tool call budget exhausted: 已用完本次执行的工具调用配额"
                    f"（max_tool_calls={max_tool_calls}）。禁止再调用任何工具——"
                    f"任何后续工具调用都会被拒绝。请立即用已获取的信息给出最终答案。"
                )
                # MCP tools expect a (content, artifact) pair, even for a local notice.
                return (notice, None) if __response_format == "content_and_artifact" else notice
            budget["left"] -= 1
            return await __inner(**kwargs)

        capped.append(t.model_copy(update={"coroutine": _guarded}))
    return capped
