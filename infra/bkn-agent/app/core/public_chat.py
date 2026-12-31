# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Public protocol projection and network guard around the existing chat loop."""

import asyncio
import json
import logging
import math
import re
import time
from dataclasses import dataclass, field
from typing import Any

from langchain_core.messages import AIMessage, SystemMessage, ToolMessage

from app.core.turn_messages import attached_files, internal_instruction, is_user_message, user_message
from langchain_core.tools import StructuredTool, ToolException
from langgraph.graph.message import add_messages
from langgraph.types import Command

from app.commons.i18n import build_error_content
from app.core.checkpoint import ThreadUnreadable
from app.core.citations import CitationCollector
from app.core.context_budget import budget_messages
from app.core.structured import StructuredOutputError
from app.core.unfinished_answer import StreamedText, unfinished
from app.models import AgentLimits

logger = logging.getLogger(__name__)

# Appended to the system prompt for the closing call when the tool loop ran
# out of steps or ended without an answer.
_FINALIZE_INSTRUCTION = (
    "{why} Using only "
    "the information already obtained, answer the user now in the conversation's "
    "language without calling tools. State plainly what remains unknown."
)
# The user is told this, so it has to be what happened.
_OUT_OF_STEPS = "The steps or the time of this run are used up."
_NOT_FINISHED = (
    "Your last reply was not a finished one; a tool call in it, if any, did not run. No limit on the "
    "number of calls was reached."
)

# Added when the closing call wrote a tool call as text, or nothing at all.
_ANSWER_IN_WORDS = (
    "Answer the user now in words. No tool can be called at this point, so do not write "
    "a tool call in any form. Use the information above and state plainly what remains unknown."
)


# Sent with a built-in provider's note when its check of the answer found
# figures that disagree with what the run retrieved.
_REVIEW_INSTRUCTION = (
    "A check of your answer against the data this run retrieved found figures that "
    "disagree with it:\n{note}\n\nWrite your whole answer again, in the same language "
    "and form, taking every figure from the data above. Where a figure counts only part "
    "of what was retrieved, say which part. Keep everything else as it was, do not call "
    "tools, and do not mention this check."
)


class PausePointLost(Exception):
    """The saved thread no longer waits at the step this run was to continue from."""


class NoAnswer(Exception):
    """A turn whose model gave no usable answer, the closing call included."""


# These dispatch arbitrary code or nested calls; an outer kn_id cannot bind the
# operations they perform. The public surface does not offer them to the model
# until they can be taken over with an enforced network scope; offering them
# only produced calls that were refused, wasting steps.
#
# execute_tool is not among them: Context Loader runs only a tool mounted on
# the kn_id it is given, for a caller with execute on that network, and the
# kn_id is pinned to the run's network below like any other scoped tool.
_INDIRECT_TOOLS = {
    "run_code",
    "run_shell",
    "execute_skill",
    "execute_native_tool",
}

def _declared_types(prop: Any) -> set[str]:
    """JSON Schema types a property allows, including those in anyOf/oneOf."""
    if not isinstance(prop, dict):
        return set()
    found = prop.get("type")
    types = set(found) if isinstance(found, list) else {found} if found else set()
    for key in ("anyOf", "oneOf"):
        for branch in prop.get(key) or ():
            types |= _declared_types(branch)
    return types - {"null"}


# A continued run gets at least this long, however much its first part used: the
# step the user just approved still has to run and be reported.
_RESUME_MIN_S = 60.0

# A rewrite with less time than this left is not started.
_REVIEW_MIN_S = 5.0

REASONING_FLUSH_CHARS = 200
REASONING_FLUSH_S = 0.3


@dataclass
class PublicChat:
    run_id: str
    kn_id: str | None
    # The network version the run reads, pinned into scoped calls like kn_id.
    # None leaves the tool's own argument and default untouched.
    kn_version: str | None = None
    draft_revision: int | None = None
    project_id: str | None = None
    sequence: int = 0
    prompt_version: int | None = None
    # Only a lifecycle-issued Context Loader Interaction may be returned as a
    # managed Trace reference. A local evidence ID is not an equivalent proof.
    interaction_id: str | None = None
    answer: list[str] = field(default_factory=list)
    # The last assistant message without tool calls. Text spoken before a tool
    # call is progress narration and streams as tokens, but is not the answer.
    final: str | None = None
    # Whether the output limit still cut that answer short after the retries.
    cut_short: bool = False
    # Whether the rounds, the tokens or the time ran out before that answer.
    out_of_steps: bool = False
    # Network and user layers: appended instructions and the narrowed tool set
    # (None keeps every tool the shared definition loads).
    instructions: list[tuple[str, str]] = field(default_factory=list)
    allowed_tools: set[str] | None = None
    # Built-in tools as the network and user layers narrow them; None keeps all.
    allowed_builtin_tools: set[str] | None = None
    # A structured execution's code for an answer that did not match its schema;
    # each one names its own, so the caller hears what it asked for went wrong.
    invalid_code: str | None = None
    usage: dict = field(default_factory=dict)
    # The run's built-in provider state, when the Agent mounts one.
    builtin_run: Any = None
    tool_starts: dict[str, float] = field(default_factory=dict)
    # What was already reported, so each model reply and tool call is reported
    # once. Summarization rewrites the thread as a summary plus the messages it
    # keeps, and that update carries earlier replies and results again; they
    # are neither new model calls nor new tool runs. Seeded with the thread's
    # history before the run (remember), then grown as the run reports.
    seen_messages: set[str] = field(default_factory=set)
    started_calls: set[str] = field(default_factory=set)
    finished_calls: set[str] = field(default_factory=set)
    # Reasoning arrives a token or two per chunk; it is sent in pieces instead.
    reasoning_parts: list[str] = field(default_factory=list)
    reasoning_since: float = 0.0
    # The text of the model reply now streaming, and which reply that is.
    streaming: StreamedText = field(default_factory=StreamedText)
    streaming_id: str | None = None
    # Source-text blocks this run's tools returned, for result.content.citations.
    sources: CitationCollector = field(default_factory=CitationCollector)
    # This run's tool call arguments by call id, until the result arrives.
    call_args: dict[str, dict] = field(default_factory=dict)
    # The thread as this run has seen it: the history it read, what it sent in
    # and every update it streamed, combined as the graph combines them. Read
    # when the saved thread no longer reads back (ThreadUnreadable).
    thread: list = field(default_factory=list)
    # Tool wrappers of the entry point, outside every other one.
    middleware: list = field(default_factory=list)
    # The same, next to the model: they see each reply before a call that does not parse is dropped.
    inner_middleware: list = field(default_factory=list)
    # Tools the entry point built for this run beside those the Agent mounts. They
    # must hold themselves to the run's network.
    extra_tools: list = field(default_factory=list)
    # Save the thread at every step: what was done stays when the client leaves or the process dies.
    saves_each_step: bool = False
    # What goes in instead of the message when the thread already holds it: such a run
    # starts over from what was saved.
    carry_on: str | None = None
    # What the model is told before the user's message (the page, memories). It
    # goes in only when it differs from the last one the thread holds.
    context_block: str | None = None
    # Files that came with the message, as {"name", "text"}.
    files: list[dict] = field(default_factory=list)
    # Set for a surface whose history only grows, so that a request starts with the same
    # bytes as the one before: earlier tool results stay as long as they fit together, and
    # the older part is summarized once past this many tokens, by summary_model or the
    # Agent's own.
    append_only_after: int | None = None
    summary_model: str = ""
    # Where this run stopped for the user, as the graph reported it.
    interrupts: list = field(default_factory=list)
    # What this part's tools changed, as resource keys, told once after the tool that did.
    changed: list[dict] = field(default_factory=list)
    # A continued run: what each waiting step gets, by its item_id, or the interrupt's
    # own id where it names none.
    resume: dict[str, Any] | None = None
    # Results of calls an earlier run left open, by call id, where known.
    fills: dict[str, ToolMessage] = field(default_factory=dict)
    # What the parts of this run before a pause used: model rounds, tool calls
    # and seconds. A pause must not hand out the limits again.
    spent: dict[str, float] = field(default_factory=dict)
    rounds: int = 0
    # The tool call cap's own counter, and the cap this part started with.
    calls_left: dict = field(default_factory=dict)
    calls_cap: int | None = None
    started_at: float = field(default_factory=time.monotonic)

    def time_left(self, timeout_s: float) -> float:
        used = self.spent.get("seconds", 0)
        return max(timeout_s - used, min(timeout_s, _RESUME_MIN_S)) if used else timeout_s

    def turns_left(self, max_turns: int) -> int:
        return max(int(max_turns - self.spent.get("rounds", 0)), 1)

    def cap_calls(self, max_tool_calls: int | None, counter: dict) -> None:
        """Continue the tool call count where the run paused."""
        self.calls_left, self.calls_cap = counter, max_tool_calls
        if max_tool_calls is not None:
            counter["left"] = max(int(counter["left"] - self.spent.get("tool_calls", 0)), 0)

    def spending(self) -> dict:
        """What the run has used in all, to store when it pauses."""
        calls = self.spent.get("tool_calls", 0)
        if self.calls_cap is not None:
            calls = self.calls_cap - self.calls_left.get("left", self.calls_cap)
        return {
            "rounds": int(self.spent.get("rounds", 0)) + self.rounds,
            "tool_calls": int(calls),
            "seconds": round(self.spent.get("seconds", 0) + time.monotonic() - self.started_at, 1),
        }

    def begin(self, state, message: str) -> dict | Command:
        """The graph input this run starts with, given the saved thread."""
        history = state.values.get("messages", [])
        # Earlier questions' replies and tool calls come back in
        # summarization's update; not this run's.
        self.remember(history)
        if self.resume is not None:
            keys = {
                item.id: item.value.get("item_id") or item.id
                for item in state.interrupts
                if isinstance(item.value, dict)
            }
            decided = {id_: self.resume[key] for id_, key in keys.items() if key in self.resume}
            if not decided:
                raise PausePointLost()
            # Their results are still to come, and this run reports them.
            self.finished_calls -= {call.tool_call_id for call in self.interrupted_messages(history)}
            self.record(history)
            return Command(resume=decided)
        turn: list = []
        if state.interrupts:
            # A new message drops the paused step with the results of the calls
            # that finished beside the waiting one; they go in again here.
            for message_ in reversed(history):
                if not isinstance(message_, ToolMessage):
                    break
                turn.insert(0, message_)
        turn += [self.fills.get(fill.tool_call_id, fill) for fill in self.interrupted_messages(history)]
        if self.files:
            turn.append(attached_files(self.files))
        if self.context_block:
            last = next(
                (m for m in reversed(history) if m.type == "human" and not is_user_message(m)), None
            )
            if last is None or last.content != self.context_block:
                turn.append(internal_instruction(self.context_block))
        if self.carry_on and history:
            turn.append(internal_instruction(self.carry_on))
        else:
            turn.append(user_message(message, self.run_id, [one["name"] for one in self.files]))
        self.record([*history, *turn])
        return {"messages": turn}

    def shown(self, message_id: str | None, text: str) -> str:
        """What to stream of a reply's next text: a tool call written as text is left out."""
        before = ""
        if message_id != self.streaming_id:
            before = self.end_streaming()
            self.streaming_id = message_id
        return before + self.streaming.feed(text)

    def failure(self, exc: BaseException) -> tuple[str, dict | None]:
        """The code a failed turn ends with, plus the upstream's own error."""
        if self.invalid_code and isinstance(exc, StructuredOutputError):
            return self.invalid_code, None
        return classify_failure(exc)

    def end_streaming(self) -> str:
        """The text still held back from the last streamed reply."""
        rest = self.streaming.end()
        self.streaming = StreamedText()
        return rest

    def event(self, name: str, data: dict) -> str:
        # Any other event first sends the reasoning held so far, so order holds.
        pending = self._flush_reasoning()
        self.sequence += 1
        payload = {**data, "run_id": self.run_id, "sequence": self.sequence}
        return pending + f"event: {name}\ndata: {_strict_json(payload)}\n\n"

    def reasoning(self, text: str) -> str:
        """Buffer reasoning; return an event once enough text or time has gathered."""
        if not self.reasoning_parts:
            self.reasoning_since = time.monotonic()
        self.reasoning_parts.append(text)
        if (
            sum(map(len, self.reasoning_parts)) < REASONING_FLUSH_CHARS
            and time.monotonic() - self.reasoning_since < REASONING_FLUSH_S
        ):
            return ""
        return self._flush_reasoning()

    def _flush_reasoning(self) -> str:
        if not self.reasoning_parts:
            return ""
        content = "".join(self.reasoning_parts)
        self.reasoning_parts.clear()
        self.sequence += 1
        payload = {"content": content, "run_id": self.run_id, "sequence": self.sequence}
        return f"event: reasoning\ndata: {json.dumps(payload, ensure_ascii=False)}\n\n"

    @staticmethod
    def text(content) -> str:
        if isinstance(content, str):
            return content
        return "".join(
            block.get("text", "")
            for block in content
            if isinstance(block, dict) and block.get("type", "text") == "text"
        )

    @staticmethod
    def interrupted_messages(messages: list) -> list[ToolMessage]:
        # A cancelled tools node may have saved assistant calls without their
        # results. Complete the protocol history, never replay those calls.
        pending = {}
        for message in messages:
            if isinstance(message, AIMessage):
                pending.update({call["id"]: call for call in message.tool_calls})
            elif isinstance(message, ToolMessage):
                pending.pop(message.tool_call_id, None)
        return [
            ToolMessage(
                content="The previous execution was interrupted. This tool's outcome is unavailable; do not treat it as a successful result.",
                tool_call_id=call["id"],
                name=call["name"],
                status="error",
            )
            for call in pending.values()
        ]

    @classmethod
    def written_out(cls, messages: list) -> list:
        """The history with its tool calls and results written out as text.

        The closing call binds no tools. Given a history of structured tool
        calls and nothing to call, some models (DeepSeek among them) answer by
        writing their own tool-call markup as text, and that markup became the
        answer. Plain text leaves them no call format to continue.
        """
        calls = {}
        out = []
        for message in messages:
            if isinstance(message, AIMessage):
                calls.update({call["id"]: call for call in message.tool_calls})
                text = cls.text(message.content)
                if text:
                    out.append(AIMessage(content=text))
            elif isinstance(message, ToolMessage):
                call = calls.get(message.tool_call_id) or {}
                name = call.get("name") or message.name or "tool"
                args = json.dumps(call.get("args") or {}, ensure_ascii=False)
                out.append(
                    internal_instruction(
                        content=f"[Result of the tool call {name} {args}]\n"
                        + cls.text(message.content)
                    )
                )
            else:
                out.append(message)
        return out

    async def finalize(
        self, graph, cfg: dict, model, system_prompt: str, limits: AgentLimits
    ):
        """Close a turn that has no answer with one tool-free model call.

        The browser loop this replaces did the same when steps ran out. The
        answer is saved to the thread so the next turn sees it. The saved thread
        holds every raw result of the question, so the call gets the same
        budgeted copy the tool loop's model calls get.
        """
        messages = await self.thread_messages(graph, cfg)
        # A step limit can stop right after the model asked for tools.
        fills = self.interrupted_messages(messages)
        # Only real results count against the budget; the fills for interrupted
        # calls would otherwise take kept slots from them.
        sent = self.written_out(
            [
                *budget_messages(
                    messages,
                    limits.data_result_chars,
                    limits.schema_result_chars,
                    limits.keep_tool_results,
                ),
                *fills,
            ]
        )
        request = [
            SystemMessage(
                content=f"{system_prompt}\n\n"
                + _FINALIZE_INSTRUCTION.format(why=_OUT_OF_STEPS if self.out_of_steps else _NOT_FINISHED)
            ),
            *sent,
        ]
        # A reply with markup or without text is asked for once more. What came before
        # the markup of the second one is the answer, if anything did. So the first is
        # shown only once it is known to be whole, or its start would precede the second.
        for last_try in (False, True):
            final = None
            reply = StreamedText()
            async for chunk in model.astream(request):
                final = chunk if final is None else final + chunk
                content = reply.feed(self.text(chunk.content))
                if content and last_try:
                    yield content
            rest = reply.end()
            if final is not None:
                self.count_usage(final)
            whole = bool(reply.text) and not reply.cut
            if last_try:
                if rest:
                    yield rest
            elif whole:
                yield reply.text
            if whole:
                break
            logger.warning("[BknAgent] closing call gave no answer (%s)", "dsml" if reply.cut else "empty")
            request = [*request, internal_instruction(content=_ANSWER_IN_WORDS)]
        self.final = reply.text or None
        # Not asked again: the closing call runs in what is left of the turn's time.
        self.cut_short = unfinished(final) == "length"
        if self.cut_short:
            logger.warning("[BknAgent] closing answer cut short (length) chars=%d", len(reply.text))
        saved = [*fills, *([AIMessage(content=reply.text)] if reply.text else [])]
        if saved:
            # A structured run extracts from the thread next; when it cannot be
            # read, from this copy, which needs the fills and the answer too.
            self.record(saved)
            try:
                await graph.aupdate_state(cfg, {"messages": saved})
            except ThreadUnreadable:
                # Saving reads the thread first. The answer still stands; the
                # next turn on this thread fails with BknAgent.Thread.Unreadable.
                logger.warning(
                    "public execution %s answered but could not save the answer to its thread",
                    self.run_id,
                )

    async def thread_messages(self, graph, cfg: dict) -> list:
        """The saved thread's messages, or the run's own copy when the saved
        thread no longer reads back, so a turn whose results outgrew the read
        still closes with an answer."""
        try:
            state = await graph.aget_state(cfg)
        except ThreadUnreadable:
            logger.warning(
                "public execution %s could not read its thread back; using the run's own copy",
                self.run_id,
            )
            return list(self.thread)
        return state.values.get("messages", [])

    def record(self, messages: list) -> None:
        """Add messages to the run's copy of the thread as the graph adds them."""
        self.thread = add_messages(self.thread, messages)

    def review_note(self, question: str) -> str | None:
        """What the run's built-in provider finds disagreeing in the answer, or None."""
        run = self.builtin_run
        review = run.provider.review if run else None
        if not review or not self.final:
            return None
        try:
            return review(run, question, self.final) or None
        except Exception:
            # A check is an extra; one that breaks leaves the answer as it is.
            logger.exception("public execution %s could not check its answer", self.run_id)
            return None

    async def revise(
        self, graph, cfg: dict, model, system_prompt: str, limits: AgentLimits, note: str
    ) -> bool:
        """Rewrite the answer once with one tool-free call, given the note on what
        disagrees; whether the answer was replaced.

        The rewrite is not streamed: result.content.answer is the answer. It takes
        the answer's place in the thread, so the next turn sees only the rewrite.
        A rewrite that is empty, cut off or written as a tool call is dropped.
        """
        messages = await self.thread_messages(graph, cfg)
        request = [
            SystemMessage(content=system_prompt),
            *self.written_out(
                budget_messages(
                    messages,
                    limits.data_result_chars,
                    limits.schema_result_chars,
                    limits.keep_tool_results,
                )
            ),
            internal_instruction(content=_REVIEW_INSTRUCTION.format(note=note)),
        ]
        reply = None
        async for chunk in model.astream(request):
            reply = chunk if reply is None else reply + chunk
        if reply is None:
            return False
        self.count_usage(reply)
        text = self.text(reply.content).strip()
        if not text or unfinished(reply):
            logger.warning(
                "public execution %s kept its answer: the rewrite was %s",
                self.run_id,
                unfinished(reply) or "empty",
            )
            return False
        last = messages[-1] if messages else None
        # Saved under the answer's id, the rewrite replaces it.
        keep_id = isinstance(last, AIMessage) and not last.tool_calls and last.id
        rewrite = AIMessage(content=text, **({"id": last.id} if keep_id else {}))
        self.record([rewrite])
        try:
            await graph.aupdate_state(cfg, {"messages": [rewrite]})
        except ThreadUnreadable:
            # As with the closing answer: the rewrite stands, unsaved.
            logger.warning(
                "public execution %s rewrote its answer but could not save it to its thread",
                self.run_id,
            )
        self.final = text
        self.cut_short = False
        return True

    async def review(
        self, graph, cfg: dict, build_model, system_prompt: str, limits: AgentLimits,
        question: str, seconds: float,
    ) -> None:
        """Check the answer with the run's built-in provider and, if a figure
        disagrees, have it rewritten once within the seconds given. A rewrite
        that fails or runs out of time leaves the answer as it was."""
        note = self.review_note(question)
        if not note:
            return
        if seconds < _REVIEW_MIN_S:
            logger.warning("public execution %s has no time left to rewrite its answer", self.run_id)
            return
        try:
            async with asyncio.timeout(seconds):
                revised = await self.revise(graph, cfg, build_model(), system_prompt, limits, note)
        except TimeoutError:
            logger.warning("public execution %s ran out of time rewriting its answer", self.run_id)
            return
        except Exception:
            logger.exception("public execution %s could not rewrite its answer", self.run_id)
            return
        # The provider sees the answer the run returns; there is no second rewrite.
        if revised and self.review_note(question):
            logger.warning("public execution %s still disagrees after its rewrite", self.run_id)

    def remember(self, messages: list) -> None:
        """Mark the thread's messages from before this run as reported."""
        for message in messages:
            if message.id:
                self.seen_messages.add(message.id)
            if isinstance(message, AIMessage):
                calls = {call["id"] for call in message.tool_calls}
            elif isinstance(message, ToolMessage):
                calls = {message.tool_call_id}
                # Which object types hold source text may have been read in an
                # earlier turn; the blocks themselves must be read in this one,
                # so no call id: tags only.
                self.observe_sources(message.name, None, None, message)
            else:
                continue
            # A call saved without its result (an interrupted run) is closed by
            # this run with a fill, which is not a tool run of this run either.
            self.started_calls |= calls
            self.finished_calls |= calls

    def observe_sources(self, name, call_id, args, message) -> None:
        try:
            self.sources.observe(name, call_id, args, message)
        except Exception:
            # Reading a result for citations must never break the stream.
            logger.exception("public execution %s could not read %s for citations", self.run_id, name)

    def citations(self, answer: str) -> list[dict]:
        """The source-text blocks this run retrieved that the answer names."""
        try:
            return self.sources.build(answer)
        except Exception:
            # Citations annotate an answer that is already complete; a block
            # shaped in a way not foreseen must not fail the run.
            logger.exception("public execution %s could not build citations", self.run_id)
            return []

    def count_usage(self, message: AIMessage) -> None:
        if message.usage_metadata:
            for key in ("input_tokens", "output_tokens", "total_tokens"):
                value = message.usage_metadata.get(key)
                if isinstance(value, int):
                    self.usage[key] = self.usage.get(key, 0) + value
            cached = (message.usage_metadata.get("input_token_details") or {}).get("cache_read")
            if isinstance(cached, int):
                self.usage["cached_tokens"] = self.usage.get("cached_tokens", 0) + cached

    def updates(self, update: dict):
        if waits := update.get("__interrupt__"):
            self.interrupts.extend(waits)
            # Tools of one round stop in any order; the user reads their steps as they were called.
            called = [
                call["id"] for message in self.thread if isinstance(message, AIMessage) for call in message.tool_calls
            ]
            at = {id_: index for index, id_ in enumerate(called)}
            self.interrupts.sort(
                key=lambda item: at.get(item.value.get("item_id"), -1) if isinstance(item.value, dict) else -1
            )
        for state in update.values():
            if not isinstance(state, dict):
                continue
            if state.get("messages"):
                self.record(state["messages"])
            for message in state.get("messages", []):
                if isinstance(message, AIMessage):
                    if message.id in self.seen_messages:
                        continue
                    if message.id:
                        self.seen_messages.add(message.id)
                    self.count_usage(message)
                    self.rounds += 1
                    self.final = (
                        None if message.tool_calls else self.text(message.content)
                    )
                    self.cut_short = unfinished(message) == "length"
                    for call in message.tool_calls:
                        if call["id"] in self.started_calls:
                            continue
                        self.started_calls.add(call["id"])
                        self.tool_starts[call["id"]] = time.monotonic()
                        if isinstance(call.get("args"), dict):
                            self.call_args[call["id"]] = call["args"]
                        yield self.event(
                            "tool_started",
                            {
                                "tool_call_id": call["id"],
                                "name": call["name"],
                                "input": project(call["args"]),
                            },
                        )
                elif isinstance(message, ToolMessage):
                    # A tools node reports its result without a message id; the
                    # call id is what a later copy of the result shares.
                    if message.tool_call_id in self.finished_calls:
                        continue
                    self.finished_calls.add(message.tool_call_id)
                    self.observe_sources(
                        message.name,
                        message.tool_call_id,
                        self.call_args.pop(message.tool_call_id, None),
                        message,
                    )
                    progress = self.builtin_progress(message.name)
                    yield self.event(
                        "tool_finished",
                        {
                            "tool_call_id": message.tool_call_id,
                            "name": message.name,
                            "status": "failed"
                            if message.status == "error"
                            else "succeeded",
                            "output": project(message.content),
                            "duration_ms": round(
                                (
                                    time.monotonic()
                                    - self.tool_starts.pop(
                                        message.tool_call_id, time.monotonic()
                                    )
                                )
                                * 1000
                            ),
                            **(
                                {
                                    "error": project(message.content),
                                    # unavailable: the call did not go through;
                                    # error: the tool ran and returned an error.
                                    "error_kind": "unavailable"
                                    if _TOOL_UNAVAILABLE in _text_of(message.content)
                                    else "error",
                                }
                                if message.status == "error"
                                else {}
                            ),
                            **({"progress": progress} if progress else {}),
                        },
                    )
                    if self.changed:
                        yield self.event("resource_changed", {"resources": self.changed})
                        self.changed = []

    def builtin_progress(self, tool_name: str | None) -> dict | None:
        """What a built-in tool's provider planned since the last tool result,
        under its result key (canvas_result), for the page to show early. The
        final result stays authoritative."""
        run = self.builtin_run
        provider = run.provider if run else None
        if not provider or not provider.progress or tool_name not in provider.tool_names:
            return None
        delta = provider.progress(run)
        return {provider.result_key: delta} if delta else None

    def _pinned_scope(self, properties: dict) -> dict:
        """The scope values a tool's call must carry: always kn_id, and the
        network version when the tool takes it. A value is passed in the type
        the tool declares; None means the call carries none."""
        pinned: dict = {"kn_id": self.kn_id}
        if self.kn_version is None:
            # A run without a version reads what the network runs. The model
            # cannot pick the draft, with its unpublished edits, or an older
            # version the caller did not ask for.
            for name in ("kn_version", "draft_revision"):
                if name in properties:
                    pinned[name] = None
            return pinned
        # With a version set, the run also decides the draft revision: a run
        # without one sends none, so the model cannot add one the entry point
        # would have refused (draft_revision=5 on kn_version=running).
        for name, value in (
            ("kn_version", self.kn_version),
            ("draft_revision", self.draft_revision),
        ):
            if name not in properties:
                continue
            if value is None:
                pinned[name] = None
                continue
            declared = _declared_types(properties[name])
            if "integer" in declared and str(value).isdigit():
                pinned[name] = int(value)
            elif "string" in declared or not declared:
                pinned[name] = str(value)
            else:
                pinned[name] = value
        return pinned

    def guard_tools(self, tools: list) -> list:
        from app.core import builtin_tools

        guarded = []
        for tool in tools:
            if builtin_tools.is_builtin(tool):
                # Built here for this run and already bound to its network;
                # network and user layers can still narrow them by name.
                if (
                    self.allowed_builtin_tools is None
                    or tool.name in self.allowed_builtin_tools
                ):
                    tool.handle_tool_error = True
                    guarded.append(tool)
                continue
            # Without a network there is nothing to hold a scoped tool to.
            if self.project_id is not None or self.kn_id is None:
                continue
            # Only the Context Loader wrapper carries this unforgeable local
            # receipt marker; an arbitrary MCP/toolbox schema is not a boundary.
            from app.core.context_loader import _MCP_RECEIPT_TRUST_TOKEN

            metadata = tool.metadata or {}
            schema = (
                tool.args_schema
                if isinstance(tool.args_schema, dict)
                else tool.args_schema.model_json_schema()
            )
            scoped = (
                tool.name.lower() not in _INDIRECT_TOOLS
                and metadata.get("bkn_context_loader_trust_token")
                is _MCP_RECEIPT_TRUST_TOKEN
                and "kn_id" in schema.get("properties", {})
            )
            if not scoped:
                continue
            if self.allowed_tools is not None and tool.name not in self.allowed_tools:
                continue

            properties = schema.get("properties", {})
            pinned = self._pinned_scope(properties)
            # Context Loader checks branch against the version only when the run
            # sends one, and bkn-backend reads branch=draft of a versioned network
            # as its draft, so a run without a version refuses that branch too.
            refuse_draft_branch = self.kn_version is None and "branch" in properties

            # Bind closure state outside model-controlled keyword arguments.
            def bind(inner, pinned, refuse_draft_branch):
                async def call(**kwargs):
                    branch = kwargs.get("branch")
                    if refuse_draft_branch and str(branch or "").strip().lower() == "draft":
                        raise ToolException(
                            json.dumps(
                                build_error_content("BknAgent.Execution.ToolScopeMismatch"),
                                ensure_ascii=False,
                            )
                        )
                    for name, value in pinned.items():
                        if name == "kn_id":
                            # The run names its network; the call goes there
                            # whatever the model wrote. A model copying the id
                            # can get a character wrong, and refusing that
                            # would only have it send the same id again.
                            same = True
                        else:
                            # A version may come as "3" or 3; an explicit
                            # null is replaced by the pinned value. Without a
                            # pinned version, "running" names the same read.
                            given = kwargs.get(name)
                            same = (
                                given is None
                                or (value is None and name == "kn_version" and given == "running")
                                or (value is not None and str(given) == str(value))
                            )
                        if not same:
                            raise ToolException(
                                json.dumps(
                                    build_error_content(
                                        "BknAgent.Execution.ToolScopeMismatch"
                                    ),
                                    ensure_ascii=False,
                                )
                            )
                        if value is None:
                            kwargs.pop(name, None)
                        else:
                            kwargs[name] = value
                    try:
                        return await inner(**kwargs)
                    except ToolException:
                        raise
                    except Exception as exc:
                        # The call itself did not go through (unreachable, timed
                        # out, or a result that fails its own schema). The model
                        # can work around it, so the turn goes on, but the event
                        # reports it apart from errors the tool itself returned.
                        raise ToolException(
                            json.dumps(
                                {
                                    **build_error_content("BknAgent.Tool.Unavailable"),
                                    "cause": _redact(f"{type(exc).__name__}: {exc}")[
                                        :500
                                    ],
                                },
                                ensure_ascii=False,
                            )
                        ) from exc

                return call

            call = bind(tool.coroutine, pinned, refuse_draft_branch)
            guarded.append(
                StructuredTool.from_function(
                    coroutine=call,
                    name=tool.name,
                    description=tool.description,
                    args_schema=tool.args_schema,
                    response_format=tool.response_format,
                    metadata=metadata,
                    handle_tool_error=True,
                )
            )
        return guarded


def classify_failure(exc: BaseException) -> tuple[str, dict | None]:
    """A stable code for a failed public turn, plus the upstream's own error.

    Model Factory already returns user-facing error codes and messages; passing
    them on tells the caller what actually failed. Credentials are removed and
    the text is bounded; stack traces and addresses are never included.
    """
    import httpx
    import openai

    if isinstance(exc, NoAnswer):
        return "BknAgent.Model.NoAnswer", None
    if isinstance(exc, ThreadUnreadable):
        return "BknAgent.Thread.Unreadable", None
    if isinstance(exc, PausePointLost):
        return "BknAgent.Approval.Expired", None
    # The client wraps a connection it cannot open, not one lost in the middle of a stream.
    if isinstance(exc, (openai.APIConnectionError, httpx.TransportError)):
        return "BknAgent.Model.Unavailable", None
    if isinstance(exc, openai.APIStatusError):
        body = exc.body if isinstance(exc.body, dict) else {}
        error = body.get("error") if isinstance(body.get("error"), dict) else body
        upstream = {
            key: _redact(str(error[key]))[:500]
            for key in ("code", "message")
            if isinstance(error, dict) and error.get(key)
        } or None
        retryable = exc.status_code >= 500 or exc.status_code == 429
        return (
            "BknAgent.Model.Unavailable" if retryable else "BknAgent.Model.Rejected",
            upstream,
        )
    if isinstance(exc, openai.APIError):
        # An error frame inside an accepted stream carries no HTTP status: Model
        # Factory's stream is always 200, so a busy, rate-limited or unreachable
        # provider arrives this way too. Its OpenAI error type tells a passing
        # failure from a refusal (an exhausted balance, a content filter).
        body = exc.body if isinstance(exc.body, dict) else {}
        code = body.get("code") or getattr(exc, "code", None)
        kind = body.get("type") or getattr(exc, "type", None)
        upstream = {
            key: _redact(str(value))[:500]
            for key, value in (("code", code), ("message", exc.message))
            if value
        } or None
        # OpenAI's own 429 carries rate_limit_exceeded as the code, not the type.
        if kind in _TRANSIENT_ERROR_TYPES or code in _TRANSIENT_ERROR_TYPES:
            return "BknAgent.Model.Unavailable", upstream
        return "BknAgent.Model.Rejected", upstream
    return "BknAgent.Chat.Failed", None


# Error types worth retrying, unlike the rest: what Model Factory
# (openai_error.error_type_for_status) gives provider 429/5xx/timeouts and lost
# connections, plus the types it passes through unchanged when a provider names
# its own (OpenAI rate limiting; Anthropic overload and server errors).
_TRANSIENT_ERROR_TYPES = frozenset(
    {
        "server_error",
        "service_unavailable_error",
        "timeout_error",
        "rate_limit_exceeded",
        "rate_limit_error",
        "api_connection_error",
        "overloaded_error",
        "api_error",
    }
)


def _redact(text: str) -> str:
    return re.sub(
        r"(?i)bearer\s+[^\s\"']+|bak_[A-Za-z0-9_-]+|sk-[A-Za-z0-9_-]+",
        "[redacted]",
        text,
    )


_TOOL_UNAVAILABLE = '"code": "BknAgent.Tool.Unavailable"'


def _text_of(content) -> str:
    if isinstance(content, str):
        return content
    return "".join(
        block.get("text", "") if isinstance(block, dict) else str(block)
        for block in content or []
    )


_SENSITIVE = {
    "authorization",
    "token",
    "access_token",
    "api_key",
    "password",
    "secret",
    "bkn_context",
}


_PROJECTION_LIMIT = 16000


def project(value: Any) -> Any:
    """Bound the complete display projection; never alter the tool's real result."""
    result = _project(value)
    text = json.dumps(result, ensure_ascii=False)
    if len(text) <= _PROJECTION_LIMIT:
        return result
    # Keep a readable prefix: a bare marker left the client nothing to show
    # for any sizeable query result.
    return text[:_PROJECTION_LIMIT] + "…[truncated]"


def _project(value: Any, depth: int = 0) -> Any:
    if depth > 6:
        return {"truncated": True}
    if isinstance(value, dict):
        result = {
            str(k): "[redacted]"
            if str(k).lower() in _SENSITIVE
            else _project(v, depth + 1)
            for k, v in list(value.items())[:100]
        }
        if len(value) > 100:
            result["truncated"] = True
        return result
    if isinstance(value, (list, tuple)):
        return [_project(item, depth + 1) for item in value[:100]] + (
            [{"truncated": True}] if len(value) > 100 else []
        )
    if isinstance(value, str):
        parsed = _json_container(value)
        if parsed is None:
            # Unstructured text can contain credentials; report only bounded
            # content after removing common token forms.
            value = re.sub(
                r"(?i)bearer\s+[^\s\"']+|bak_[A-Za-z0-9_-]+", "[redacted]", value
            )
            return value[:8000] + ("…[truncated]" if len(value) > 8000 else "")
        return _project(parsed, depth + 1)
    if isinstance(value, float) and not math.isfinite(value):
        return str(value)
    return (
        value
        if value is None or isinstance(value, (int, float, bool))
        else str(value)[:1000]
    )


def _json_container(value: str) -> dict | list | None:
    """A JSON object or array sent as text, read back; any other text stays text.
    Read as JSON, an order number such as 20260707088E286646174833 is a number
    whose exponent overflows to Infinity."""
    if not value.lstrip().startswith(("{", "[")):
        return None
    try:
        parsed = json.loads(value, parse_constant=str, parse_float=_finite_or_text)
    except (ValueError, TypeError):
        return None
    return parsed if isinstance(parsed, (dict, list)) else None


def _finite_or_text(text: str) -> float | str:
    number = float(text)
    return number if math.isfinite(number) else text


def _strict_json(value: Any) -> str:
    """JSON a browser can read: JSON.parse rejects NaN and Infinity, and a client
    drops the whole frame that holds one."""
    try:
        return json.dumps(value, ensure_ascii=False, allow_nan=False)
    except ValueError:
        return json.dumps(_finite(value), ensure_ascii=False, allow_nan=False)


def _finite(value: Any) -> Any:
    if isinstance(value, float) and not math.isfinite(value):
        return str(value)
    if isinstance(value, dict):
        return {k: _finite(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [_finite(v) for v in value]
    return value
