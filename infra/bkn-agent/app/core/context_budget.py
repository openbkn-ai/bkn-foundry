# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Keep what the model receives bounded on the public surface.

Three layers, all driven by the merged AgentLimits:

- ToolResultBudget caps each tool result of the current question in the copy
  sent to the model, keeps the most recent results that fit the question's
  result budget and replaces older ones with a placeholder naming the call, and
  reduces earlier questions' results to placeholders. The checkpointed
  ToolMessage keeps the full content, so evidence hashed over the real result
  still matches.
- RepeatedReadCache answers a read call that repeats one already made for the
  current question from that earlier result instead of querying again.
- TurnSummarization (LangChain's SummarizationMiddleware) rewrites earlier
  questions into a summary once the context grows past a token threshold; this
  one does change the saved thread. The current question is never summarized.

A surface whose history only grows gets ToolResultCap instead of ToolResultBudget.
"""

import json
import logging
from typing import Any

from langchain.agents.middleware import AgentMiddleware, SummarizationMiddleware
from langchain_core.messages import AIMessage, ToolMessage, get_buffer_string

from app.core.turn_messages import is_instruction, is_user_message
from app.core.unfinished_answer import UnfinishedAnswer
from app.models import AgentLimits

logger = logging.getLogger("bkn-agent.context-budget")

# Schema and discovery results are large but bounded; they get the wider cap.
SCHEMA_TOOLS = frozenset(
    {
        "get_kn_detail",
        "search_schema",
        "get_object_types",
        "get_relation_types",
        "get_action_info",
        "search_capabilities",
    }
)

# Calls that only read, so repeating one within a question returns the same data.
# get_action_execution and list_action_executions stay out: their results change
# as actions run.
READ_TOOLS = SCHEMA_TOOLS | {
    "list_knowledge_networks",
    "search_instance",
    "query_object_instance",
    "query_instance_subgraph",
    "explore_subgraph",
    "get_logic_properties_values",
    "query_metric",
    "drill_through_metric",
    "run_cypher",
}

_EARLIER_TURN = (
    "[Tool result from an earlier question omitted. Its answer above already "
    "summarizes it; query again if exact data is needed.]"
)

_SUMMARY_STUB = "[Tool result omitted; the answer that follows summarizes it.]"

_NOT_AGAIN = "If the call changed something, it was carried out; do not repeat it then."

_ARGS_CHARS = 300


def _text_of(content: Any) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "".join(
            block.get("text", "") if isinstance(block, dict) else str(block)
            for block in content
        )
    return str(content)


def _limit_of(message: ToolMessage, data_chars: int, schema_chars: int) -> int:
    return schema_chars if message.name in SCHEMA_TOOLS else data_chars


def cap_tool_message(
    message: ToolMessage, data_chars: int, schema_chars: int
) -> ToolMessage:
    limit = _limit_of(message, data_chars, schema_chars)
    text = _text_of(message.content)
    if len(text) <= limit:
        return message
    dropped = len(text) - limit
    # Narrower filters would split the rows into pages, and earlier pages are
    # dropped from context before the last one arrives; fewer columns keep them whole.
    note = (
        f"\n\n...[Result truncated: about {dropped} characters omitted; do not treat "
        "this as the complete data. To get every row, query again returning only "
        "the columns you need, in the tool's most compact response format, or "
        "aggregating; do not split the rows into pages.]"
    )
    return message.model_copy(update={"content": text[:limit] + note})


def _call_label(call: dict | None) -> str:
    if not call:
        return "a tool call"
    args = json.dumps(call.get("args", {}), ensure_ascii=False, sort_keys=True)
    if len(args) > _ARGS_CHARS:
        args = args[:_ARGS_CHARS] + "…"
    return f"{call.get('name', 'tool')} {args}"


def cleared_placeholder(call: dict | None, size: int) -> str:
    return (
        f"[Earlier tool result omitted to save context: {_call_label(call)}, about "
        f"{size} characters. Use what you already drew from it; running the identical "
        f"call again returns the same data. {_NOT_AGAIN}]"
    )


# The current question is never summarized, so its kept results together stay
# under this many characters whatever the per-result caps add up to: about 86k
# tokens even for Chinese text (~1.4 characters per token), which leaves room in
# a 128k-token context window. The latest result is always kept.
QUESTION_RESULT_CHARS = 120000


def unseen_placeholder(call: dict | None, size: int) -> str:
    # Parallel results can pass the total before the model reads any of them.
    # Telling it to reuse one would be false, and repeating the identical call
    # would only swap the results again, so ask for a smaller query instead.
    return (
        f"[Tool result not shown: {_call_label(call)}, about {size} characters. It did "
        "not fit this question's context budget together with the newer results, so "
        "you have not seen it. Repeating the identical call returns the same data; "
        "query again with fewer columns or a narrower filter, or make the calls one "
        f"at a time. {_NOT_AGAIN}]"
    )


def _kept_results(
    messages: list, current: int, data_chars: int, schema_chars: int, keep: int
) -> set[int]:
    """Indexes of the current question's results the model receives.

    The most recent results are kept while their capped size fits in
    keep x data_chars, and always at least keep of them, but beyond the latest
    one no result is kept past QUESTION_RESULT_CHARS in total.
    """
    budget = keep * data_chars
    kept: set[int] = set()
    used = 0
    for i in range(len(messages) - 1, current, -1):
        m = messages[i]
        if not isinstance(m, ToolMessage):
            continue
        capped = min(len(_text_of(m.content)), _limit_of(m, data_chars, schema_chars))
        fits = used + capped <= QUESTION_RESULT_CHARS and (
            len(kept) < keep or used + capped <= budget
        )
        if not kept or fits:
            kept.add(i)
            used += capped
    return kept


def budget_messages(
    messages: list, data_chars: int, schema_chars: int, keep: int
) -> list:
    """The copy of messages the model receives.

    The current question keeps its most recent results while their capped size
    fits in keep x data_chars, and always at least keep of them, so one large
    result and several small ones stay visible together, but beyond the latest
    one no result is kept past QUESTION_RESULT_CHARS in total, so fewer than keep
    may remain. A dropped result says whether the model ever saw it: it did only
    if the result was kept in the first request after it arrived. Results an
    earlier question ended on without a reply (it was stopped, or waited for the
    user, who asked something else) count with the current one: no answer
    summarizes them, and they may say that a step was or was not run. Earlier
    questions keep their answers; their raw tool results would only grow every
    later turn's input, so they become placeholders.
    """
    current = max(
        (i for i, m in enumerate(messages) if is_user_message(m)),
        default=-1,
    )
    current = max((i for i, m in enumerate(messages[: max(current, 0)]) if isinstance(m, AIMessage)), default=current)
    calls = {
        call["id"]: call
        for m in messages
        if isinstance(m, AIMessage)
        for call in m.tool_calls
    }
    model_turns = [i for i, m in enumerate(messages) if isinstance(m, AIMessage)]
    shown: dict[int, set[int]] = {}

    def seen(i: int) -> bool:
        # The first model message after a result answered the request that
        # carried it; that request applied the same rule to the messages before.
        nxt = next((j for j in model_turns if j > i), None)
        if nxt is None:
            return False
        if nxt not in shown:
            shown[nxt] = _kept_results(messages[:nxt], current, data_chars, schema_chars, keep)
        return i in shown[nxt]

    kept = _kept_results(messages, current, data_chars, schema_chars, keep)
    messages = list(messages)
    for i, m in enumerate(messages):
        if not isinstance(m, ToolMessage):
            continue
        if i < current:
            messages[i] = m.model_copy(update={"content": _EARLIER_TURN})
        elif i in kept:
            messages[i] = cap_tool_message(m, data_chars, schema_chars)
        else:
            describe = cleared_placeholder if seen(i) else unseen_placeholder
            placeholder = describe(calls.get(m.tool_call_id), len(_text_of(m.content)))
            messages[i] = m.model_copy(update={"content": placeholder, "artifact": None})
    return messages


class ToolResultBudget(AgentMiddleware):
    """Truncate and drop tool results in the request only (see budget_messages)."""

    def __init__(self, data_chars: int, schema_chars: int, keep: int):
        super().__init__()
        self.data_chars = data_chars
        self.schema_chars = schema_chars
        self.keep = keep

    def _request(self, request):
        return request.override(
            messages=budget_messages(
                request.messages, self.data_chars, self.schema_chars, self.keep
            )
        )

    def wrap_model_call(self, request, handler):
        return handler(self._request(request))

    async def awrap_model_call(self, request, handler):
        return await handler(self._request(request))


def _same_call(a: dict, b: dict) -> bool:
    return a.get("name") == b.get("name") and json.dumps(
        a.get("args", {}), sort_keys=True
    ) == json.dumps(b.get("args", {}), sort_keys=True)


def earlier_result(messages: list, call: dict) -> ToolMessage | None:
    """The successful result of an identical read call made for this question.

    Any other kind of call since that read, a write among them, may have changed
    the data, so the read runs again.
    """
    if call.get("name") not in READ_TOOLS:
        return None
    start = max(
        (i for i, m in enumerate(messages) if is_user_message(m)), default=-1
    )
    turn = messages[start + 1 :]
    ids = {
        c["id"]
        for m in turn
        if isinstance(m, AIMessage)
        for c in m.tool_calls
        if c["id"] != call.get("id") and _same_call(c, call)
    }
    found = next(
        (
            m
            for m in reversed(turn)
            if isinstance(m, ToolMessage) and m.tool_call_id in ids and m.status != "error"
        ),
        None,
    )
    if found is None:
        return None
    # From the step that made the read up to now, including calls run beside it.
    origin = next(
        i
        for i, m in enumerate(turn)
        if isinstance(m, AIMessage)
        and any(c["id"] == found.tool_call_id for c in m.tool_calls)
    )
    for m in turn[origin:]:
        if isinstance(m, AIMessage) and any(
            c["name"] not in READ_TOOLS for c in m.tool_calls
        ):
            return None
    return found


class RepeatedReadCache(AgentMiddleware):
    """Answer a repeated read call from its earlier result in the saved thread."""

    @staticmethod
    def _cached(request) -> ToolMessage | None:
        state = request.state
        messages = state.get("messages", []) if isinstance(state, dict) else []
        found = earlier_result(messages, request.tool_call)
        if found is None:
            return None
        return found.model_copy(update={"tool_call_id": request.tool_call["id"], "id": None})

    def wrap_tool_call(self, request, handler):
        return self._cached(request) or handler(request)

    async def awrap_tool_call(self, request, handler):
        return self._cached(request) or await handler(request)


class TurnSummarization(SummarizationMiddleware):
    """Summarize earlier questions only, never the one being answered.

    LangChain's cutoff may fall inside the current question, which removes the
    question itself from the saved thread. Its summary input must also start at a
    question inside the trim window; with raw tool results in the way none does,
    and the summary degrades to a fixed "too long" line.

    A summary that fails leaves the messages as they are, and the next question tries
    again. LangChain would save the error text in their place.
    """

    _failed = False  # One instance serves one execution.

    async def abefore_model(self, state, runtime):
        if self._failed:
            return None
        try:
            return await super().abefore_model(state, runtime)
        except Exception as e:
            self._failed = True
            logger.warning("earlier questions were not summarized: %s", e)
            return None

    async def _acreate_summary(self, messages_to_summarize: list) -> str:
        trimmed = self._trim_messages_for_summary(messages_to_summarize)
        if not trimmed:
            raise ValueError("the conversation is too long to summarize")
        reply = await self.model.ainvoke(
            self.summary_prompt.format(messages=get_buffer_string(trimmed, format="xml")).rstrip(),
            config={"metadata": {"lc_source": "summarization"}},
        )
        if not (summary := reply.text.strip()):
            raise ValueError("the model returned an empty summary")
        return summary

    def _determine_cutoff_index(self, messages: list) -> int:
        cutoff = super()._determine_cutoff_index(messages)
        questions = [i for i, m in enumerate(messages) if is_user_message(m)]
        if not questions:
            return 0
        # What is said right before a question belongs to it: the page, the day, attached files.
        start = questions[-1]
        while start and is_instruction(messages[start - 1]):
            start -= 1
        cutoff = min(cutoff, start)
        # Only an earlier summary before the question: nothing new to fold in.
        earlier = messages[:cutoff]
        if all(m.additional_kwargs.get("lc_source") == "summarization" for m in earlier):
            return 0
        return cutoff

    def _trim_messages_for_summary(self, messages: list) -> list:
        stubbed = [
            m.model_copy(update={"content": _SUMMARY_STUB})
            if isinstance(m, ToolMessage)
            else m
            for m in messages
        ]
        return super()._trim_messages_for_summary(stubbed)


def append_only_messages(messages: list, data_chars: int, schema_chars: int) -> list:
    """The copy of messages the model receives when its history should only grow.

    Every result is capped and sent the same in later requests, so that a request starts
    with the bytes of the one before. Past QUESTION_RESULT_CHARS in total the oldest are
    replaced until half of that is left: the start changes once in many steps, not at
    each. The latest result always stays, and one shorter than its note.
    """
    calls = {call["id"]: call for m in messages if isinstance(m, AIMessage) for call in m.tool_calls}
    out = list(messages)
    shown: list[tuple[int, int]] = []  # index and size, oldest first
    total, answered = 0, -1
    for i, m in enumerate([*messages, None]):
        if isinstance(m, ToolMessage):
            out[i] = cap_tool_message(m, data_chars, schema_chars)
            size = min(len(_text_of(m.content)), _limit_of(m, data_chars, schema_chars))
            if size > len(cleared_placeholder(calls.get(m.tool_call_id), size)):
                shown.append((i, size))
                total += size
        elif m is None or isinstance(m, AIMessage):  # a request was sent, or is about to be
            if total > QUESTION_RESULT_CHARS:
                while len(shown) > 1 and total > QUESTION_RESULT_CHARS // 2:
                    index, size = shown.pop(0)
                    total -= size
                    old = messages[index]
                    describe = cleared_placeholder if index < answered else unseen_placeholder
                    note = describe(calls.get(old.tool_call_id), len(_text_of(old.content)))
                    out[index] = old.model_copy(update={"content": note, "artifact": None})
            answered = i
    return out


class ToolResultCap(ToolResultBudget):
    """Cap the results of a history that only grows (see append_only_messages)."""

    def _request(self, request):
        return request.override(
            messages=append_only_messages(request.messages, self.data_chars, self.schema_chars)
        )


def context_middleware(
    limits: AgentLimits, summary_model, append_only_after: int | None = None
) -> list[AgentMiddleware]:
    """Middleware for one public execution, from the merged limits.

    With append_only_after, results are replaced only when together they are too long
    (see PublicChat), and the summary starts at that many tokens.
    """
    summarize_after = append_only_after or limits.summarize_after_tokens
    return [
        TurnSummarization(
            summary_model,
            trigger=("tokens", summarize_after),
            keep=("messages", 20),
            trim_tokens_to_summarize=summarize_after,
        ),
        RepeatedReadCache(),
        UnfinishedAnswer(),
        (ToolResultCap if append_only_after else ToolResultBudget)(
            limits.data_result_chars,
            limits.schema_result_chars,
            limits.keep_tool_results,
        ),
    ]
