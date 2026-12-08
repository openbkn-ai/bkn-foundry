"""The model loop of a what-if stage: the model streams, calls the stage's
tools, reads what they say back, until a tool takes what it hands in.

The stages keep their own loop rather than an agent graph: each stops the
moment its tool accepts (a path, a model, the last round), reports progress
while the model thinks and writes a tool's input, and sends back what the page
checks as the tool's answer for the model to fix.
"""

from __future__ import annotations

import asyncio
import json
import time
from dataclasses import dataclass, field
from typing import Any, Awaitable, Callable, Optional

from langchain_core.messages import AIMessage, AIMessageChunk, HumanMessage, SystemMessage, ToolMessage

from app.core.llm import build_chat_model
from app.commons.i18n import whatif as wi

# How long the model may stay silent before the run is stopped: a model that
# stops answering otherwise leaves the run waiting with no end. Its tools' runs
# do not count.
IDLE_LIMIT_S = 300
# How long the model may think without doing anything: a model thinking in
# circles keeps sending its thoughts, so it is never silent.
THINK_LIMIT_S = 600
# How many times a model that answers in words, with what its stage wants not handed in yet, is
# told to call the tool before the loop ends: some models say what they would hand in instead.
REMINDS_MAX = 2


def stalled() -> str:
    return wi.text("loop.STALLED.1", v=IDLE_LIMIT_S // 60)


def overthought() -> str:
    return wi.text("loop.OVERTHOUGHT.1", v=THINK_LIMIT_S // 60)


def cut_call() -> str:
    return wi.text("loop.CUT_CALL.1")


def cut_thought() -> str:
    return wi.text("loop.CUT_THOUGHT.1")


class Refused(Exception):
    """What a tool says back when it does not take what was handed in: sent to
    the model as the tool's answer, for it to fix and call again."""


class LoopStopped(Exception):
    """The loop could not go on: the model went silent, or thought too long."""


@dataclass
class Tool:
    name: str
    description: str
    parameters: dict
    run: Callable[[dict], Awaitable[str]]
    # Called with the input written so far while the model writes it.
    on_input: Optional[Callable[[str], None]] = None
    on_start: Optional[Callable[[], None]] = None


@dataclass
class Hooks:
    """What the loop tells about itself as it goes."""

    # The output tokens of the replies so far, across every loop run with these hooks.
    on_tokens: Callable[[int], None] = lambda total: None
    on_text: Callable[[str], None] = lambda text: None
    # The model's thinking as it comes, when it thinks before it answers.
    on_thought: Callable[[str], None] = lambda text: None
    on_call: Callable[[str], None] = lambda name: None
    tokens: int = 0


@dataclass
class LoopResult:
    steps: int = 0
    text: str = ""
    errors: list[str] = field(default_factory=list)


def _schema(tool: Tool) -> dict:
    return {"type": "function", "function": {"name": tool.name, "description": tool.description, "parameters": tool.parameters}}


async def _stream(model, messages, tools: dict[str, Tool], hooks: Hooks, acted: list[float]) -> AIMessageChunk:
    """One model reply, put together from its chunks, with the progress told as it comes."""
    merged: AIMessageChunk | None = None
    # The reply's output tokens: the gateway's count once it comes, a token a chunk until then.
    counted = streamed = 0
    stream = model.astream(messages).__aiter__()
    while True:
        try:
            chunk = await asyncio.wait_for(stream.__anext__(), timeout=IDLE_LIMIT_S)
        except StopAsyncIteration:
            break
        except asyncio.TimeoutError:
            raise LoopStopped(stalled()) from None
        merged = chunk if merged is None else merged + chunk
        reasoning = chunk.additional_kwargs.get("reasoning_content")
        output = (chunk.usage_metadata or {}).get("output_tokens")
        if isinstance(output, int) and output > counted:
            counted = output
        if reasoning or chunk.content or chunk.tool_call_chunks:
            streamed += 1
            hooks.on_tokens(hooks.tokens + max(counted, streamed))
        if isinstance(reasoning, str) and reasoning:
            hooks.on_thought(reasoning)
            if time.monotonic() - acted[0] > THINK_LIMIT_S:
                raise LoopStopped(overthought())
            continue
        acted[0] = time.monotonic()
        if isinstance(chunk.content, str) and chunk.content:
            hooks.on_text(chunk.content)
        for call in merged.tool_call_chunks or []:
            tool = tools.get(call.get("name") or "")
            if tool and tool.on_input and chunk.tool_call_chunks:
                tool.on_input(call.get("args") or "")
    hooks.tokens += counted or streamed
    hooks.on_tokens(hooks.tokens)
    return merged or AIMessageChunk(content="")


async def run_loop(
    *,
    model_name: str,
    system: str,
    user: str,
    tools: list[Tool],
    max_steps: int,
    max_output_tokens: int,
    done: Callable[[], bool],
    hooks: Hooks | None = None,
    remind: Callable[[], str | None] | None = None,
) -> LoopResult:
    """Runs the model with the tools until `done()` holds after a tool call, the
    model answers in words instead, or the steps run out. A model that answers in
    words is told what `remind()` says, when it says anything, and goes on, at most
    REMINDS_MAX times."""
    hooks = hooks or Hooks()
    by_name = {tool.name: tool for tool in tools}
    model = build_chat_model(model_name, max_output_tokens=max_output_tokens).bind_tools([_schema(t) for t in tools])
    messages: list[Any] = [SystemMessage(content=system), HumanMessage(content=user)]
    result = LoopResult()
    acted = [time.monotonic()]
    reminded = 0
    for _ in range(max_steps):
        result.steps += 1
        reply = await _stream(model, messages, by_name, hooks, acted)
        message = AIMessage(
            content=reply.content,
            additional_kwargs=reply.additional_kwargs,
            tool_calls=reply.tool_calls,
            id=reply.id,
        )
        if isinstance(reply.content, str):
            result.text += reply.content
        if not reply.tool_calls:
            if reply.invalid_tool_calls:
                # A call whose input did not parse, a long script cut short most often.
                messages.append(message)
                messages.append(HumanMessage(content=cut_call()))
                continue
            if (reply.response_metadata or {}).get("finish_reason") == "length":
                # Out of output before any call: all of it thought away, most often. The
                # reply said nothing to keep, so only what to do next goes on.
                if reply.content:
                    messages.append(message)
                messages.append(HumanMessage(content=cut_thought()))
                continue
            told = remind() if remind and reminded < REMINDS_MAX and not done() else None
            if not told:
                messages.append(message)
                break
            # An empty reply is not sent back (some gateways take no empty turn); what to do is.
            if reply.content:
                messages.append(message)
            reminded += 1
            messages.append(HumanMessage(content=told))
            continue
        messages.append(message)
        for call in reply.tool_calls:
            tool = by_name.get(call["name"])
            hooks.on_call(call["name"])
            if tool is None:
                answer = wi.text("loop.run_loop.1", name=call['name'])
            else:
                if tool.on_start:
                    tool.on_start()
                try:
                    answer = await tool.run(call.get("args") or {})
                except Refused as refusal:
                    answer = str(refusal)
                    result.errors.append(answer)
            acted[0] = time.monotonic()
            messages.append(ToolMessage(content=answer, tool_call_id=call["id"]))
        if done():
            break
    return result


def tool_input(args: Any) -> dict:
    """A tool's input as the model sent it: an object, else an empty one."""
    if isinstance(args, dict):
        return args
    if isinstance(args, str):
        try:
            value = json.loads(args)
        except ValueError:
            return {}
        return value if isinstance(value, dict) else {}
    return {}
