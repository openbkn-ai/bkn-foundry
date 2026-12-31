import asyncio
import json
import logging
import uuid
from typing import AsyncIterator

from langchain.agents import create_agent
from langchain_core.messages import AIMessage, AIMessageChunk, HumanMessage, ToolMessage
from langgraph.errors import GraphRecursionError
from sqlalchemy.ext.asyncio import AsyncSession

from app import dao, evidence, observability
from app.config import config
from app.core import builtin_tools, context_loader
from app.core.checkpoint import open_checkpointer
from app.core.first_call_thinking import FirstCallThinking
from app.core.llm import build_chat_model, current_thinking_mode
from app.core.structured import structured_extract_with_path
from app.core.prompt import resolve_prompt
from app.core.agent_settings import instruction_block, shared_limits
from app.core.context_budget import context_middleware
from app.core.tool_budget import budget_instruction, budget_middleware
from app.core.public_chat import NoAnswer, PublicChat
from app.extension import load_skills
from app.core.turn_messages import is_user_message
from app.core.tools import apply_tool_call_cap, instrument_tool_calls, load_tools
from app.commons.i18n import build_error_content
from app.errors import err, not_found
from app.models import AgentOut, ChatRequest, ThreadMessage

# Thread-level serialization within one replica: a busy set rather than a lock
# table. A set fits because the policy is "busy means 409", not queueing: the
# claim has to happen in the same synchronous block as the check, otherwise the
# awaits during setup open a race window where two requests both pass the check,
# then queue up and interleave writes into the same checkpoint. Entries are
# discarded after use, so unlike a lock table it does not grow without bound per
# thread_id. Cross-replica serialization is still undecided: session stickiness
# or a database lock.
logger = logging.getLogger("bkn-agent.chat")

_busy_threads: set[str] = set()

# Kept from an answer's rewrite for the evidence and Context Loader calls that
# run before done, inside the same overall timeout.
_AFTER_REVIEW_S = 10.0


def _sse(event: str, data: dict) -> str:
    return f"event: {event}\ndata: {json.dumps(data, ensure_ascii=False)}\n\n"


def _stream_error(message_key: str, detail: str | None = None, **params) -> dict:
    """Build one SSE error event in the locale frozen for this request.

    The stream is opened inside the request context, so the generator still
    reads the same effective locale after the middleware has returned. ``code``
    stays the machine contract; ``detail`` may carry raw upstream text, which is
    left untranslated on purpose.
    """
    content = build_error_content(message_key, **params)
    return {"code": content["code"], "detail": detail if detail is not None else content["detail"]}


async def stream_chat(
    session: AsyncSession,
    agent: AgentOut,
    req: ChatRequest,
    account_id: str,
    account_type: str,
    *,
    public: PublicChat | None = None,
    system_extension: str | None = None,
) -> AsyncIterator[str]:
    thread_id = req.thread_id or str(uuid.uuid4())
    if thread_id in _busy_threads:
        raise err(409, "BknAgent.Thread.Busy", thread_id=thread_id)
    _busy_threads.add(thread_id)  # No await may sit between the check and the claim, or concurrent requests both pass

    # Bound before the try so the except branch can reference it safely when
    # setup raises early.
    cl_session = None

    try:
        thread_row = await dao.get_thread_row(session, thread_id)
        if thread_row:
            if thread_row.f_account_id != account_id:  # Do not disclose existence; answer exactly like a missing thread
                raise not_found("thread", thread_id)
            if thread_row.f_agent_id != agent.agent_id:
                raise err(
                    400,
                    "BknAgent.Thread.AgentMismatch",
                    thread_id=thread_id,
                    owner_agent_id=thread_row.f_agent_id,
                )
        await dao.touch_thread(session, thread_id, agent.agent_id, account_id)

        prompt_options = {"shared_only": True} if public else {}
        system_prompt, prompt_source, prompt_version = await resolve_prompt(
            session, agent, account_id, req.prompt_override, req.prompt_vars, **prompt_options
        )
        # Ends the read: the session would keep its pooled connection for the whole stream.
        await session.commit()
        if system_extension:
            system_prompt += "\n\n" + system_extension
        if public:
            public.prompt_version = prompt_version
            if public.project_id is not None:
                system_prompt += (
                    f"\nThe selected project is {public.project_id}. "
                    "Tools may only access this project. "
                )
            elif public.kn_id is None:
                # No network to hold a tool to, so only tools built here may load.
                if any(ref.get("type") != "builtin" for ref in agent.tools) or agent.skills:
                    raise err(409, "BknAgent.Execution.Unsupported")
                system_prompt += "\n"
            else:
                system_prompt += (
                    f"\nThe selected knowledge network is {public.kn_id}. "
                    "Tools may only access this network. "
                )
            system_prompt += (
                "Do not claim a tool succeeded when it returned an error."
            ) + instruction_block(public.instructions)
        skill_ids = list(dict.fromkeys([*agent.skills, *req.skills]))
        system_prompt += await load_skills(skill_ids, account_id, account_type)
        # Same order as the runner: the Context Loader session opens first, and
        # the interaction_id it receives is also the id of this evidence-chain
        # turn. load_tools reuses that open session rather than handshaking
        # again.
        if context_loader.wanted(agent.tools):
            # thread_id anchors the session, so every turn of one thread lands
            # in the same conversation.
            cl_session = await context_loader.open_session(
                req.message,
                agent_name=agent.name,
                host_conversation_key=thread_id,
                profile=context_loader.profile_of(agent.tools),
                **(
                    {"kn_version": public.kn_version, "draft_revision": public.draft_revision}
                    if public and public.kn_version is not None
                    else {}
                ),
            )
            if cl_session is not None:
                if public:
                    public.interaction_id = cl_session.interaction_id
                # Set only when a session was really opened.
                #
                # An earlier version reset this in the finally of _events(). That
                # is an async generator running in its own copied context, and
                # resetting the token across contexts raises
                # ValueError: Token was created in a different Context — thrown
                # at the top of the finally, which also wiped out the cleanup
                # that followed. So it is set and never reset.
                #
                # The version before that narrowed its lifetime to load_tools
                # only, and as a result the sub-agent of an agent-as-tool saw
                # current_session() as None throughout execution and answered
                # with zero CL tools, silently and without a warning. The scope
                # of this ContextVar is the whole turn, not just the loading
                # phase.
                #
                # Not resetting is safe: it lives in this request's own context
                # and dies with the request, whereas a cross-context reset (from
                # the generator or an aclose task) always raises ValueError.
                context_loader.set_current(cl_session)
        if public and context_loader.wanted(agent.tools) and cl_session is None:
            raise err(503, "BknAgent.Execution.Unavailable")
        tools = await load_tools(
            agent.tools,
            account_id,
            account_type,
            depth=0,
            parent_thread_id=thread_id,
            skill_ids=skill_ids,
        )
        if public:
            tools = [*public.guard_tools(tools), *public.extra_tools]
            # What the run's built-in tools are about, e.g. the network schema.
            extra = await builtin_tools.instructions()
            if extra:
                system_prompt += "\n\n" + extra
        tools = instrument_tool_calls(tools, account_id, account_type)
        limits = agent.limits or None
        max_turns = (
            limits.max_turns
            if limits and limits.max_turns
            else config.DEFAULT_MAX_TURNS
        )
        timeout_s = (
            limits.timeout_s
            if limits and limits.timeout_s
            else config.DEFAULT_TIMEOUT_S
        )
        if public:
            max_turns, timeout_s = public.turns_left(max_turns), public.time_left(timeout_s)
        max_out = limits.max_output_tokens if limits else None
        model = build_chat_model(agent.model, max_output_tokens=max_out)
        # Under `first` the model above thinks not; this one takes each question's first call.
        first_thinking = (
            [FirstCallThinking(build_chat_model(agent.model, max_output_tokens=max_out, thinking="enabled"))]
            if current_thinking_mode() == "first"
            else []
        )
        max_tool_calls = limits.max_tool_calls if limits else None
        tool_calls_left: dict = {}
        tools = apply_tool_call_cap(tools, max_tool_calls, account_id, account_type, tool_calls_left)
        if public:
            public.cap_calls(max_tool_calls, tool_calls_left)
        system_prompt += budget_instruction(max_tool_calls)
    except BaseException:
        _busy_threads.discard(thread_id)  # A failed setup must release the claim, or the thread answers 409 forever
        # When setup raises, _events() was never constructed, so its finally can
        # never run. If the handshake had already succeeded, that interaction
        # would stay active forever — deterministically so: every retry of the
        # same request leaks one more. This performs the cleanup instead.
        #
        # A failure inside the cleanup must not rewrite the original exception:
        # the caller needs to see why setup failed, not why cleanup did.
        try:
            await context_loader.close_session(
                cl_session, outcome="failed", reason="session setup failed; this turn never started"
            )
        except BaseException as close_err:  # noqa: BLE001 - a failed cleanup must not mask the original exception
            logger.warning(
                "[ContextLoader] cleanup after a failed setup also failed: %s", close_err
            )
        raise

    span_attrs = {
        "agent.id": agent.agent_id,
        "agent.name": agent.name,
        "thread.id": thread_id,
        "prompt.source": prompt_source,
        "prompt.version": prompt_version,
    }
    span_attrs.update(observability.context_attributes())

    async def _events() -> AsyncIterator[str]:
        answer_parts: list[str] = []
        # The terminal state the cleanup reports. _completed is set only when the
        # run actually reaches done, and the answer on the structured-output path
        # is not in answer_parts, so it is recorded separately in _final_answer.
        _completed = False
        _final_answer: str | None = None
        _failure_reason: str | None = "this turn produced no reply (an exception or a client disconnect)"
        tool_names: list[str] = []
        interaction_token = evidence.begin_interaction(
            req.message,
            "chat",
            agent.agent_id,
            "bkn.agent.chat",
            conversation_id=cl_session.conversation_id if cl_session else thread_id,
            interaction_id=cl_session.interaction_id if cl_session else None,
            owner=cl_session.owner if cl_session else None,
        )

        def token(content: str) -> str:
            """A public token event, its text also kept as part of the reply."""
            answer_parts.append(content)
            public.answer.append(content)
            return public.event("token", {"content": content})

        try:
            await evidence.submit_interaction_started(account_id, account_type)
            yield _sse("meta", {"thread_id": thread_id, "agent_id": agent.agent_id})
            with observability.span("agent.chat", span_attrs):
                async with open_checkpointer() as checkpointer:
                    graph = create_agent(
                        model,
                        tools,
                        system_prompt=system_prompt,
                        checkpointer=checkpointer,
                        # Legacy callers keep the unbounded history they had.
                        middleware=[
                            *(public.middleware if public else ()),
                            *first_thinking,
                            *(
                                context_middleware(
                                    shared_limits(agent),
                                    build_chat_model(
                                        public.summary_model or agent.model,
                                        streaming=False,
                                        max_output_tokens=max_out,
                                    ),
                                    public.append_only_after,
                                )
                                if public
                                else ()
                            ),
                            *(public.inner_middleware if public else ()),
                            *budget_middleware(max_tool_calls, tool_calls_left),
                        ],
                    )
                    cfg = {
                        "configurable": {"thread_id": thread_id},
                        # max_turns tool rounds plus the answering call. A round
                        # is model + tools; the public surface adds the
                        # summarization node before each model call.
                        "recursion_limit": max_turns * 3 + 2 if public else max_turns * 2 + 1,
                    }
                    try:
                        async with asyncio.timeout(timeout_s) as run_deadline:
                            graph_input = {"messages": [("user", req.message)]}
                            if public:
                                graph_input = public.begin(await graph.aget_state(cfg), req.message)
                            out_of_steps = False
                            # The public surface keeps part of the time budget to
                            # close the turn with an answer; legacy callers never
                            # hit this inner deadline.
                            loop_deadline = asyncio.timeout(
                                timeout_s - min(30, timeout_s * 0.2) if public else None
                            )
                            try:
                                async with loop_deadline:
                                    async for item in graph.astream(
                                        graph_input,
                                        cfg,
                                        stream_mode=["messages", "updates"] if public else "messages",
                                        # The thread is one blob of every message; saving it at
                                        # each step wrote it again per model and tool call. Saved
                                        # once on the way out, also when the deadline, the step
                                        # limit, an error or the cancel endpoint stops the loop.
                                        # A client disconnect cancels again while that save runs,
                                        # and a process that dies mid-turn never reaches it: such
                                        # a turn is not saved, except where the run asks for it.
                                        durability="async" if public and public.saves_each_step else "exit",
                                    ):
                                        if public:
                                            mode, payload = item
                                            if mode == "updates":
                                                # The reply is complete: its held end goes
                                                # out before the events of its tool calls.
                                                if content := public.end_streaming():
                                                    yield token(content)
                                                for event in public.updates(payload):
                                                    yield event
                                                continue
                                            chunk, meta = payload
                                        else:
                                            chunk, meta = item
                                        if public and meta.get("langgraph_node") not in (None, "model"):
                                            # Summarization calls a model inside middleware;
                                            # that text is not part of the answer, but the
                                            # call is one this run made, so its usage counts.
                                            if meta.get("lc_source") == "summarization" and isinstance(chunk, AIMessage):
                                                public.count_usage(chunk)
                                            continue
                                        if public and isinstance(chunk, AIMessageChunk):
                                            thinking = chunk.additional_kwargs.get("reasoning_content")
                                            if isinstance(thinking, str) and thinking:
                                                if event := public.reasoning(thinking):
                                                    yield event
                                        if isinstance(chunk, AIMessageChunk) or (public and isinstance(chunk, AIMessage)):
                                            content = public.shown(chunk.id, public.text(chunk.content)) if public else chunk.content
                                            if content:
                                                if public:
                                                    yield token(content)
                                                else:
                                                    answer_parts.append(content if isinstance(content, str) else str(content))
                                                    yield _sse("token", {"content": content})
                                            for tc in getattr(chunk, "tool_call_chunks", []) or []:
                                                if tc.get("name"):
                                                    tool_names.append(tc["name"])
                                                    if public:
                                                        continue
                                                    yield _sse(
                                                        "tool_call", {"name": tc["name"]}
                                                    )
                            except GraphRecursionError:
                                # Legacy callers keep the old failure; the public
                                # surface closes the turn with an answer instead.
                                if not public:
                                    raise
                                out_of_steps = True
                            except TimeoutError:
                                # Only the inner deadline is ours to absorb; the
                                # overall timeout still fails the turn.
                                if not (public and loop_deadline.expired()):
                                    raise
                                out_of_steps = True
                            # A loop cut off mid-reply leaves its held end here.
                            if public and (content := public.end_streaming()):
                                yield token(content)
                            if public and public.interrupts and not out_of_steps:
                                # The graph saved where it stopped. Whoever started
                                # the run stores the pause and says what it waits for.
                                _failure_reason = "this turn is paused and waits for the user"
                                yield _sse("paused", {"thread_id": thread_id})
                                return
                            if public:
                                public.out_of_steps = out_of_steps
                            if public and (out_of_steps or not public.final):
                                # The closing call only words what was found, in
                                # the time the loop left it: thinking first could
                                # spend all of it and lose the answer to the
                                # overall timeout.
                                closing_model = build_chat_model(
                                    agent.model, max_output_tokens=max_out, thinking="disabled"
                                )
                                async for content in public.finalize(
                                    graph, cfg, closing_model, system_prompt, shared_limits(agent)
                                ):
                                    yield token(content)
                                # A structured run reads its result from the history.
                                if not public.final and not req.response_format:
                                    raise NoAnswer()
                            if public and not req.response_format:
                                # A built-in provider may check the answer against
                                # what the run found; a figure that disagrees has it
                                # rewritten once, in the time left after what still
                                # has to run before done.
                                await public.review(
                                    graph,
                                    cfg,
                                    lambda: build_chat_model(
                                        agent.model, max_output_tokens=max_out, thinking="disabled"
                                    ),
                                    system_prompt,
                                    shared_limits(agent),
                                    req.message,
                                    run_deadline.when()
                                    - asyncio.get_running_loop().time()
                                    - _AFTER_REVIEW_S,
                                )
                            if public:
                                # Evidence and the lifecycle receipt record the
                                # answer, not the narration streamed before tools.
                                answer_parts[:] = [public.final] if public.final else []
                            if req.response_format:
                                # Extract the structure separately after the tool loop (native first,
                                # then the prompt fallback), under the same timeout.
                                messages = (
                                    await public.thread_messages(graph, cfg)
                                    if public
                                    else (await graph.aget_state(cfg)).values["messages"]
                                )
                                struct_model = build_chat_model(
                                    agent.model,
                                    streaming=False,
                                    max_output_tokens=max_out,
                                )
                                (
                                    obj,
                                    validation_path,
                                ) = await structured_extract_with_path(
                                    struct_model,
                                    messages,
                                    req.response_format,
                                    system_prompt,
                                )
                                _final_answer = json.dumps(obj, ensure_ascii=False)
                                yield _sse("structured", {"content": obj})
                                await _emit_chat_evidence(
                                    agent=agent,
                                    thread_id=thread_id,
                                    prompt_source=prompt_source,
                                    prompt_version=prompt_version,
                                    account_id=account_id,
                                    account_type=account_type,
                                    output=obj,
                                    claim_type="structured_output",
                                    response_format=req.response_format,
                                    structured_validation_path=validation_path,
                                    tool_names=tool_names,
                                )
                            elif answer_parts:
                                await _emit_chat_evidence(
                                    agent=agent,
                                    thread_id=thread_id,
                                    prompt_source=prompt_source,
                                    prompt_version=prompt_version,
                                    account_id=account_id,
                                    account_type=account_type,
                                    output="".join(answer_parts),
                                    claim_type="answer",
                                    response_format=None,
                                    structured_validation_path=None,
                                    tool_names=tool_names,
                                )
                        _completed = True
                        # Clean up before yielding done; it cannot be left to the
                        # finally.
                        #
                        # For SSE the finally hangs off the finalization of an
                        # async generator: the client disconnects as soon as it
                        # has read everything, the driving task is cancelled, the
                        # generator stays parked on a yield, and the finally only
                        # runs once GC triggers aclose — if it runs at all. Over
                        # three turns on the VM the observable result was that the
                        # interaction opened in turn one stayed active and turns
                        # two and three were both blocked by
                        # interaction_in_progress. Releasing cross-service state
                        # must not depend on when a generator is finalized.
                        # close_session is idempotent, so the one in the finally
                        # is only a backstop.
                        _answer_now = (
                            _final_answer if _final_answer is not None else "".join(answer_parts)
                        )
                        if _answer_now:
                            await context_loader.close_session(
                                cl_session, outcome="completed", answer=_answer_now
                            )
                        yield _sse("done", {"thread_id": thread_id})
                    except TimeoutError:
                        yield _sse("error", _stream_error("BknAgent.Chat.Timeout", timeout=timeout_s))
                    except Exception as e:  # Errors must be sent explicitly onto the stream, never swallowed
                        if public:
                            logger.exception("public execution %s failed", public.run_id)
                            code, upstream = public.failure(e)
                            yield _sse("error", {**_stream_error(code), "upstream": upstream})
                        else:
                            yield _sse("error", _stream_error("BknAgent.Chat.Failed", detail=str(e)))
        except (
            Exception
        ) as e:  # An assembly-stage failure (building the checkpointer or graph) must also
            # emit error rather than cutting the stream bare.
            yield _sse("error", _stream_error("BknAgent.Chat.Failed", detail=str(e)))
        finally:  # A normal end, a client disconnect (GeneratorExit), and an exception all release the claim
            # Releasing the claim is the first statement of the finally; nothing
            # that can raise may precede it.
            #
            # Everything that could sit in front of it is a mine. close_session
            # catches only Exception, so it stops neither the CancelledError of a
            # disconnect nor the BaseExceptionGroup of an MCP TaskGroup.
            # evidence.end_interaction resets a ContextVar, while this finally may
            # be driven by a GC-triggered aclose task — a different context, where
            # the reset always raises ValueError. If either one raises, the thread
            # stays stuck on 409 Thread.Busy until the process restarts.
            _busy_threads.discard(thread_id)
            try:
                evidence.end_interaction(interaction_token)
            except ValueError as e:  # A cross-context reset; this evidence-chain turn is already persisted
                logger.warning(
                    "[Chat] resetting the evidence interaction failed "
                    "(across contexts): %s", e
                )
            # The ContextVar is not reset here, because this function body may
            # run in a different context. It dies with the request context, so no
            # explicit reset is needed.
            # completed must carry an answer; without one it is rejected as
            # closure_manifest_invalid. Success is tracked by an explicit flag
            # rather than by "the answer is non-empty": the structured-output path
            # goes through the structured event and leaves answer_parts empty, so
            # an emptiness test would report a successful turn as failed — and
            # conversely, a stream that timed out halfway has a non-empty answer
            # without having completed.
            _answer = _final_answer if _final_answer is not None else "".join(answer_parts)
            _ok = _completed and bool(_answer)
            await context_loader.close_session(
                cl_session,
                outcome="completed" if _ok else "failed",
                answer=_answer if _ok else None,
                reason=None if _ok else _failure_reason,
            )

    return _events()


async def _emit_chat_evidence(
    *,
    agent: AgentOut,
    thread_id: str,
    prompt_source: str,
    prompt_version: str,
    account_id: str,
    account_type: str,
    output,
    claim_type: str,
    response_format: dict | None,
    structured_validation_path: str | None,
    tool_names: list[str],
) -> None:
    cid = evidence.claim_id(claim_type, thread_id, output)
    source_event_ids, operation_ids, evidence_refs, business_refs = (
        evidence.adopted_sources()
    )
    if not source_event_ids or not operation_ids:
        return
    artifact = evidence.result_artifact(
        output,
        claim_id_value=cid,
        business_refs=business_refs,
        account_id=account_id,
        account_type=account_type,
    )
    artifact_confirmed = await evidence.submit_artifact(artifact)
    if not artifact_confirmed:
        return
    claim_event = evidence.claim_created(
        claim_id_value=cid,
        claim_type=claim_type,
        claim_hash=evidence.hash_value(output),
        operation_name="bkn.agent.chat",
        source_event_ids=source_event_ids,
        operation_ids=operation_ids,
        causation_event_id=source_event_ids[-1] if source_event_ids else None,
        result_artifact_ref=evidence.artifact_ref(artifact),
    )
    events = [claim_event]
    if evidence_refs:
        events.append(
            evidence.evidence_refs_created(
                claim_id_value=cid,
                evidence_refs=evidence_refs,
                operation_name="bkn.agent.chat",
                causation_event_id=claim_event["event_id"] if claim_event else None,
            )
        )
    events.append(
        evidence.business_refs_resolved(
            claim_id_value=cid,
            business_refs=business_refs,
            operation_name="bkn.agent.chat",
            causation_event_id=claim_event["event_id"],
        )
    )
    await evidence.submit_events(
        [event for event in events if event], account_id, account_type
    )


def _text(content) -> str:
    if isinstance(content, str):
        return content
    return "".join(
        p.get("text", "") if isinstance(p, dict) else str(p) for p in content
    )


def claim_thread(thread_id: str) -> bool:
    """Take a thread out of use for a maintenance step such as deletion.

    Same busy set as a running turn, so a turn arriving meanwhile answers 409
    and a busy thread is not taken. Synchronous, like the claim in stream_chat.
    """
    if thread_id in _busy_threads:
        return False
    _busy_threads.add(thread_id)
    return True


def release_thread(thread_id: str) -> None:
    _busy_threads.discard(thread_id)


def thread_in_use(thread_id: str) -> bool:
    """Whether a turn or a maintenance step such as deletion holds the thread."""
    return thread_id in _busy_threads


async def delete_thread_checkpoints(thread_id: str) -> None:
    """Drop every checkpoint and pending write of a thread. The ownership check
    lives in the router layer."""
    async with open_checkpointer() as checkpointer:
        await checkpointer.adelete_thread(thread_id)


async def read_thread_messages(thread_id: str) -> list[ThreadMessage]:
    """Thread history reads the latest checkpointer checkpoint directly; the
    ownership check lives in the router layer."""
    async with open_checkpointer() as checkpointer:
        tup = await checkpointer.aget_tuple({"configurable": {"thread_id": thread_id}})
    if not tup:
        return []
    out: list[ThreadMessage] = []
    for m in tup.checkpoint.get("channel_values", {}).get("messages", []):
        if isinstance(m, HumanMessage):
            # The summary of earlier turns is written by the model, not said by the user.
            if not is_user_message(m) or m.additional_kwargs.get("lc_source") == "summarization":
                continue
            out.append(
                ThreadMessage(
                    role="user",
                    content=_text(m.content),
                    run_id=m.response_metadata.get("run_id"),
                    files=m.response_metadata.get("files") or [],
                )
            )
        elif isinstance(m, AIMessage):
            out.append(
                ThreadMessage(
                    role="assistant",
                    content=_text(m.content),
                    tool_calls=[tc["name"] for tc in m.tool_calls],
                    tool_call_ids=[tc["id"] or "" for tc in m.tool_calls],
                )
            )
        elif isinstance(m, ToolMessage):
            out.append(
                ThreadMessage(
                    role="tool",
                    content=_text(m.content),
                    tool_call_ids=[m.tool_call_id],
                    is_error=m.status == "error",
                )
            )
    return out
