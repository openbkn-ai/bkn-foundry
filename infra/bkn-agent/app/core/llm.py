import asyncio
import json
import logging
import time
from uuid import uuid4
from contextvars import ContextVar, Token
from typing import Any, AsyncIterator, Optional

from langchain_core.outputs import ChatGenerationChunk, ChatResult
from langchain_openai import ChatOpenAI

from app import evidence, observability
from app.config import config


_thinking_mode: ContextVar[str] = ContextVar("bkn_agent_thinking_mode", default="")
_task_usage: ContextVar[Optional[dict]] = ContextVar("bkn_agent_task_usage", default=None)
_usage_checkpoint: ContextVar[Any] = ContextVar("bkn_agent_usage_checkpoint", default=None)


def set_usage_checkpoint(checkpoint):
    return _usage_checkpoint.set(checkpoint)


def reset_usage_checkpoint(token):
    _usage_checkpoint.reset(token)


async def checkpoint_usage():
    checkpoint = _usage_checkpoint.get()
    if checkpoint is not None:
        await checkpoint()


async def checkpoint_finished_usage():
    # Completion data is persisted again with the terminal task status.
    # A checkpoint write failure must not replace the original model outcome.
    try:
        await checkpoint_usage()
    except Exception:
        logging.getLogger(__name__).exception("Failed to checkpoint finished model usage")


def set_task_usage(usage: dict) -> Token:
    return _task_usage.set(usage)


def reset_task_usage(token: Token) -> None:
    _task_usage.reset(token)


def record_task_prompt(version: Optional[int]) -> None:
    usage = _task_usage.get()
    if usage is not None:
        usage["prompt_version"] = version


def _record_task_model(model: str, metadata: dict) -> None:
    usage = _task_usage.get()
    if usage is not None and usage.get("model") == model:
        # LangChain exposes the provider's response.model as model_name.
        usage["model_id"] = metadata.get("model_name") or metadata.get("model") or None


def _usage_counts(usage: Any) -> Optional[tuple[int, int]]:
    """Input and output tokens of one model reply, from LangChain's
    usage_metadata or the OpenAI-compatible token_usage; None when the
    provider reported neither."""
    if not isinstance(usage, dict):
        return None
    pairs = (("input_tokens", "output_tokens"), ("prompt_tokens", "completion_tokens"))
    for input_key, output_key in pairs:
        prompt, completion = usage.get(input_key), usage.get(output_key)
        if isinstance(prompt, int) and isinstance(completion, int) and prompt >= 0 and completion >= 0:
            return prompt, completion
    return None


def _cached_tokens(usage: dict) -> int:
    """How many of a reply's input tokens the provider read from its cache."""
    details = usage.get("input_token_details") or usage.get("prompt_tokens_details") or {}
    cached = details.get("cache_read", details.get("cached_tokens")) if isinstance(details, dict) else None
    return cached if isinstance(cached, int) and cached > 0 else 0


def _record_task_tokens(*candidates: Any) -> None:
    """Add one model reply's tokens to the task, from the first candidate that
    carries them. A reply with no usage leaves the totals as they are and is
    counted apart, so a total is never mistaken for complete."""
    usage = _task_usage.get()
    if usage is None:
        return
    for candidate in candidates:
        counts = _usage_counts(candidate)
        if counts is not None:
            usage["input_tokens"] = usage.get("input_tokens", 0) + counts[0]
            usage["output_tokens"] = usage.get("output_tokens", 0) + counts[1]
            usage["model_calls"] = usage.get("model_calls", 0) + 1
            if cached := _cached_tokens(candidate):
                usage["cached_tokens"] = usage.get("cached_tokens", 0) + cached
            return
    usage["unmetered_calls"] = usage.get("unmetered_calls", 0) + 1


async def _begin_model_request(kwargs: dict) -> Optional[dict]:
    usage = _task_usage.get()
    if usage is None or not usage.get("track_model_requests"):
        return None
    receipt = {
        "client_request_id": str(uuid4()),
        "started_at": time.time_ns() // 1_000_000,
        "status": "running",
    }
    kwargs["extra_headers"]["x-bkn-model-client-request-id"] = receipt["client_request_id"]
    if usage.get("metering_task_id"):
        kwargs["extra_headers"]["x-bkn-model-agent-task-id"] = usage["metering_task_id"]
    usage.setdefault("model_requests", []).append(receipt)
    await checkpoint_usage()
    return receipt


def _failed_completion_usage(error: BaseException) -> tuple[dict, tuple]:
    """A structured response can fail parsing after the provider has billed it."""
    completion = getattr(error, "completion", None)
    if completion is not None:
        usage = getattr(completion, "usage", None)
        if usage is not None and hasattr(usage, "model_dump"):
            counts = usage.model_dump()
            if _usage_counts(counts) is not None:
                return {"model_name": getattr(completion, "model", None)}, (counts,)
    response = getattr(error, "response", None)
    if response is not None and response.status_code == 200:
        try:
            body = response.json()
        except (ValueError, RuntimeError):
            return {}, ()
        if isinstance(body, dict) and _usage_counts(body.get("usage")) is not None:
            return {"model_name": body.get("model")}, (body["usage"],)
    return {}, ()


def _finish_model_request(receipt, metadata=None, candidates=(), error=None):
    if receipt is None:
        return
    metadata = metadata or {}
    headers = _header_map(metadata)
    response = getattr(error, "response", None)
    if response is not None:
        headers.update({str(k).lower(): str(v) for k, v in response.headers.items()})
        receipt["http_status"] = response.status_code
    gateway_id = headers.get("x-bkn-model-request-id")
    if gateway_id:
        receipt["gateway_request_id"] = gateway_id
    model_id = metadata.get("model_name") or metadata.get("model")
    if model_id:
        receipt["model_id"] = model_id
    for candidate in candidates:
        counts = _usage_counts(candidate)
        if counts is not None:
            receipt["input_tokens"], receipt["output_tokens"] = counts
            break
    receipt["finished_at"] = time.time_ns() // 1_000_000
    receipt["status"] = (
        "cancelled" if isinstance(error, (asyncio.CancelledError, GeneratorExit))
        else "failed" if error is not None
        else "succeeded"
    )


# `first` thinks for the first model call of each question and not after: on the agent loop
# (/chat, /executions) FirstCallThinking switches that call; everywhere else it is `disabled`.
THINKING_MODES = frozenset({"enabled", "disabled", "first"})


def set_thinking_mode(value: str) -> Token:
    normalized = value.strip().lower() if value else ""
    if normalized not in THINKING_MODES:
        normalized = ""
    return _thinking_mode.set(normalized)


def reset_thinking_mode(token: Token) -> None:
    _thinking_mode.reset(token)


def current_thinking_mode() -> str:
    return _thinking_mode.get()


async def with_thinking_mode(events: AsyncIterator[Any], thinking_mode: str) -> AsyncIterator[Any]:
    """Runs a stream with its request's thinking mode, which the request's own context no longer
    holds once the handler has returned. Closing it closes the stream it wraps, which may act on
    being closed (a public execution records the cancel of a client that went away)."""
    token = set_thinking_mode(thinking_mode)
    try:
        async for event in events:
            yield event
    finally:
        close = getattr(events, "aclose", None)
        if close is not None:
            await close()
        try:
            reset_thinking_mode(token)
        except ValueError:
            # Closed from another context, as on a client disconnect: the value goes with this one.
            pass


def _header_map(metadata: dict[str, Any] | None) -> dict[str, str]:
    headers = (metadata or {}).get("headers") or {}
    return {str(key).lower(): str(value) for key, value in headers.items()}


def _json_list(value: str | None) -> list[Any]:
    if not value:
        return []
    try:
        parsed = json.loads(value)
    except (TypeError, ValueError):
        return []
    return parsed if isinstance(parsed, list) else []


def _record_model_response(message: Any, operation_id: str) -> None:
    metadata = getattr(message, "response_metadata", None)
    headers = _header_map(metadata)
    additional_kwargs = getattr(message, "additional_kwargs", None) or {}
    body = additional_kwargs.get("bkn_trace") or {}
    if not isinstance(body, dict):
        body = {}

    event_id = (
        headers.get("bkn-evidence-event-id")
        or headers.get("bkn-fact-event-id")
        or body.get("source_event_id", "")
    )
    if not event_id:
        return

    adopted_source_event_ids = _json_list(headers.get("bkn-adopted-source-event-ids"))
    if "bkn-adopted-source-event-ids" not in headers:
        adopted_source_event_ids = body.get("adopted_source_event_ids") or []
    evidence_refs = _json_list(headers.get("bkn-fact-evidence-refs"))
    if "bkn-fact-evidence-refs" not in headers:
        evidence_refs = body.get("evidence_refs") or []
    business_refs = _json_list(headers.get("bkn-fact-business-refs"))
    if "bkn-fact-business-refs" not in headers:
        business_refs = body.get("business_refs") or []

    evidence.record_model_fact(
        event_id=event_id,
        operation_id=operation_id,
        adopted_source_event_ids=[
            value for value in adopted_source_event_ids if isinstance(value, str)
        ],
        evidence_refs=evidence_refs if isinstance(evidence_refs, list) else [],
        business_refs=business_refs if isinstance(business_refs, list) else [],
    )


class TraceChatOpenAI(ChatOpenAI):
    """Bind each real mf-model-api request to one operation and consume its fact receipt."""

    def _convert_chunk_to_generation_chunk(
        self, chunk, default_chunk_class, base_generation_info
    ):
        generation = super()._convert_chunk_to_generation_chunk(
            chunk, default_chunk_class, base_generation_info
        )
        # OpenAI-compatible reasoning models stream their thinking as
        # delta.reasoning_content, which langchain_openai drops. Keep it beside
        # the content so callers can show it; it is never sent back to the model.
        choices = chunk.get("choices") or []
        delta = (choices[0].get("delta") or {}) if choices else {}
        reasoning = delta.get("reasoning_content")
        if generation is not None and isinstance(reasoning, str) and reasoning:
            generation.message.additional_kwargs["reasoning_content"] = reasoning
        return generation

    async def _agenerate(
        self, messages, stop=None, run_manager=None, **kwargs
    ) -> ChatResult:
        operation_id, parent_event_id = evidence.new_operation()
        # Execution identity is required even when Evidence is disabled or its
        # start event was not admitted. Only causal fact headers are conditional.
        kwargs["extra_headers"] = {
            **(kwargs.get("extra_headers") or {}),
            **observability.outbound_headers(),
        }
        if operation_id and parent_event_id:
            kwargs["extra_headers"] = {
                **(kwargs.get("extra_headers") or {}),
                **observability.outbound_headers(),
                **evidence.operation_headers(operation_id, parent_event_id),
                **evidence.model_context_headers(messages, operation_id),
            }
        receipt = await _begin_model_request(kwargs)
        try:
            result = await super()._agenerate(messages, stop, run_manager, **kwargs)
        except BaseException as error:
            if receipt is not None:
                metadata, candidates = _failed_completion_usage(error)
                if metadata.get("model_name"):
                    _record_task_model(self.model_name, metadata)
                _finish_model_request(receipt, metadata, candidates, error)
                _record_task_tokens(*candidates)
                await checkpoint_finished_usage()
            raise
        metadata = dict(result.llm_output or {})
        candidates = ()
        if result.generations:
            metadata.update(result.generations[0].generation_info or {})
            metadata.update(result.generations[0].message.response_metadata)
            candidates = (
                getattr(result.generations[0].message, "usage_metadata", None),
                (result.llm_output or {}).get("token_usage"),
            )
            _record_task_model(self.model_name, metadata)
            _record_task_tokens(*candidates)
        elif receipt is not None:
            _record_task_tokens()
        _finish_model_request(receipt, metadata, candidates)
        if receipt is not None:
            await checkpoint_finished_usage()
        if operation_id and result.generations:
            _record_model_response(result.generations[0].message, operation_id)
        return result

    async def _astream(
        self, *args: Any, **kwargs: Any
    ) -> AsyncIterator[ChatGenerationChunk]:
        operation_id, parent_event_id = evidence.new_operation()
        messages = args[0] if args else kwargs.get("messages", [])
        # Execution identity is required even when Evidence is disabled or its
        # start event was not admitted. Only causal fact headers are conditional.
        kwargs["extra_headers"] = {
            **(kwargs.get("extra_headers") or {}),
            **observability.outbound_headers(),
        }
        if operation_id and parent_event_id:
            kwargs["extra_headers"] = {
                **(kwargs.get("extra_headers") or {}),
                **observability.outbound_headers(),
                **evidence.operation_headers(operation_id, parent_event_id),
                **evidence.model_context_headers(messages, operation_id),
            }
        response_metadata: dict[str, Any] = {}
        trace_body: dict[str, Any] = {}
        # The gateway takes the usage on a stream's chunks as running totals,
        # the last one counting (mf-model-api llm_utils); some upstreams repeat
        # them on every chunk and others send zeros before the real count. The
        # largest count of each field is that total, as the gateway meters it.
        stream_usage: Optional[dict[str, int]] = None
        receipt = await _begin_model_request(kwargs)
        try:
            async for chunk in super()._astream(*args, **kwargs):
                counts = _usage_counts(getattr(chunk.message, "usage_metadata", None))
                if counts is not None:
                    stream_usage = {
                        "input_tokens": max((stream_usage or {}).get("input_tokens", 0), counts[0]),
                        "output_tokens": max((stream_usage or {}).get("output_tokens", 0), counts[1]),
                    }
                if chunk.message.response_metadata:
                    response_metadata.update(chunk.message.response_metadata)
                if chunk.generation_info:
                    response_metadata.update(chunk.generation_info)
                candidate_body = chunk.message.additional_kwargs.get("bkn_trace")
                if isinstance(candidate_body, dict):
                    trace_body.update(candidate_body)
                yield chunk
        except BaseException as error:
            if receipt is not None:
                metadata, candidates = _failed_completion_usage(error)
                response_metadata.update(metadata)
                if metadata.get("model_name"):
                    _record_task_model(self.model_name, metadata)
                _finish_model_request(receipt, response_metadata, candidates or (stream_usage,), error)
                # An interrupted stream may contain partial usage only.
                _record_task_tokens(*candidates)
                await checkpoint_finished_usage()
            raise
        _finish_model_request(receipt, response_metadata, (stream_usage,))
        _record_task_model(self.model_name, response_metadata)
        _record_task_tokens(stream_usage)
        if receipt is not None:
            await checkpoint_finished_usage()
        if operation_id:
            receipt = type(
                "ModelFactReceipt",
                (),
                {
                    "response_metadata": response_metadata,
                    "additional_kwargs": {"bkn_trace": trace_body},
                },
            )()
            _record_model_response(receipt, operation_id)


def normalize_response_format(rf: Optional[dict[str, Any]]) -> Optional[dict[str, Any]]:
    """with_structured_output goes through convert_to_openai_function underneath:
    a bare JSON Schema without name/title is rejected as `Unsupported function`.
    Fill in a title when it is missing so callers may pass a bare schema."""
    if isinstance(rf, dict) and "title" not in rf and "name" not in rf:
        return {"title": "StructuredResponse", **rf}
    return rf


def build_chat_model(
    agent_model: str,
    streaming: bool = True,
    max_output_tokens: Optional[int] = None,
    thinking: Optional[str] = None,
) -> ChatOpenAI:
    """Every model call goes through mf-model-api (in-cluster /api/private). An
    empty model means the system default, resolved on the mf-model-api side; no
    model name is pinned here.

    streaming=False is for structured output: a structured call fetches the whole
    object at once, and some gateways emit a choices=None chunk while streaming
    structured results, which crashes langchain_openai. Non-streaming avoids it.

    max_output_tokens (limits.max_output_tokens) is passed through as the
    OpenAI-compatible max_tokens: a provider default output cap is commonly
    around 4096, which truncates long JSON such as catalog semantic
    understanding.

    thinking (`enabled` / `disabled`) overrides the request's thinking mode for this model. Under
    `first` the model is built without thinking; the agent loop's first call of a question goes to
    another one built with it (FirstCallThinking)."""
    kwargs = {"max_tokens": max_output_tokens} if max_output_tokens else {}
    thinking_mode = thinking if thinking is not None else current_thinking_mode()
    if thinking_mode == "first":
        thinking_mode = "disabled"
    if thinking_mode:
        kwargs["default_headers"] = {"x-bkn-model-thinking-mode": thinking_mode}
    if (_task_usage.get() or {}).get("track_model_requests"):
        kwargs["max_retries"] = 0
    return TraceChatOpenAI(
        base_url=config.MF_MODEL_API_PRIVATE_BASE,
        api_key="internal",
        model=agent_model or config.DEFAULT_MODEL,
        streaming=streaming,
        include_response_headers=True,
        **kwargs,
    )
