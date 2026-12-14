# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Regression (#3564): a public execution whose model wrote a tool call as text, or a
call that does not parse, reported success with the markup as its answer."""

import asyncio
from contextlib import asynccontextmanager

import pytest
from langchain_core.language_models.fake_chat_models import FakeMessagesListChatModel
from langchain_core.messages import AIMessage, AIMessageChunk
from langchain_core.outputs import ChatGenerationChunk
from langgraph.checkpoint.memory import MemorySaver

from app.test.test_public_execution import AUTH, BODY, URL, environment, parse_sse

MARKUP = '<｜｜DSML｜｜invoke name="run_cypher">MATCH (n) RETURN n'
ANSWER = "空载运行 30 分钟，复测驱动链张紧度。"


def _unparsed() -> AIMessage:
    return AIMessage(
        content="",
        invalid_tool_calls=[
            {"type": "invalid_tool_call", "name": "query_object_instance", "args": '{"a": "b"]</parameter>', "id": "bad", "error": None}
        ],
        response_metadata={"finish_reason": "tool_calls"},
    )


def _written(text: str) -> AIMessage:
    return AIMessage(content=text, response_metadata={"finish_reason": "stop"})


class Model(FakeMessagesListChatModel):
    """Plays its replies in order; a streamed one arrives a few characters at a time."""

    def bind_tools(self, tools, **kwargs):
        return self

    async def _astream(self, messages, stop=None, run_manager=None, **kwargs):
        reply = self._generate(messages).generations[0].message
        text = reply.content
        for start in range(0, len(text), 3):
            yield ChatGenerationChunk(message=AIMessageChunk(content=text[start : start + 3]))
        # As a provider streams them: calls in pieces, then the finish reason.
        yield ChatGenerationChunk(
            message=AIMessageChunk(
                content="",
                tool_call_chunks=[
                    {"name": c["name"], "args": c["args"], "id": c["id"], "index": i}
                    for i, c in enumerate(reply.invalid_tool_calls)
                ],
                response_metadata=reply.response_metadata,
            )
        )


def _execute(monkeypatch, replies):
    """One execution over the given replies: its events and the saved thread."""
    from app.core import graph

    saver = MemorySaver()
    seen = {}

    @asynccontextmanager
    async def checkpoint():
        yield saver

    async def tools(*args, **kwargs):
        return []

    async def run():
        async with environment(monkeypatch, stream=False) as (client, _, _):
            model = Model(responses=replies)
            monkeypatch.setattr(graph, "load_tools", tools)
            monkeypatch.setattr(graph, "build_chat_model", lambda *a, **k: model)
            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)
            response = await client.post(URL, json=BODY, headers=AUTH)
            seen["events"] = parse_sse(response.text)
            seen["text"] = response.text
            thread = next(data for event, data in seen["events"] if event == "meta")["thread_id"]
            saved = await saver.aget_tuple({"configurable": {"thread_id": thread}})
            seen["messages"] = saved.checkpoint["channel_values"]["messages"]

    asyncio.run(run())
    return seen


def _assert_nothing_shows_markup(seen):
    assert "DSML" not in seen["text"]
    assert all("DSML" not in str(m.content) for m in seen["messages"])
    assert all(not getattr(m, "invalid_tool_calls", None) for m in seen["messages"])


@pytest.mark.parametrize(
    "replies",
    [
        # The loop recovers when asked to call again.
        [_unparsed(), _written(ANSWER)],
        # The loop never recovers; the closing call answers, at once or asked again.
        [_unparsed(), _unparsed(), _unparsed(), _written(ANSWER)],
        [_unparsed(), _unparsed(), _unparsed(), _written(MARKUP), _written(ANSWER)],
    ],
)
def test_a_recovered_turn_answers_in_words(monkeypatch, replies):
    seen = _execute(monkeypatch, replies)
    events = seen["events"]
    assert events[-1][1]["status"] == "succeeded", seen["text"]
    assert next(d for e, d in events if e == "result")["content"]["answer"] == ANSWER
    assert seen["messages"][-1].content == ANSWER
    assert "tool_started" not in [e for e, _ in events]
    _assert_nothing_shows_markup(seen)


@pytest.mark.parametrize(
    "replies",
    [
        # The case reported: nothing but invalid calls, then markup from the closing call.
        [_unparsed(), _unparsed(), _unparsed(), _written(MARKUP), _written(MARKUP)],
        # The loop's own replies are markup until its retries run out.
        [_written(MARKUP)] * 5,
        # Nothing at all is no answer either.
        [_written("")] * 3,
    ],
)
def test_a_turn_without_an_answer_fails(monkeypatch, replies):
    seen = _execute(monkeypatch, replies)
    events = seen["events"]
    assert events[-1][1]["status"] == "failed", seen["text"]
    assert events[-1][1]["error"]["code"] == "BknAgent.Model.NoAnswer"
    assert "result" not in [e for e, _ in events]
    _assert_nothing_shows_markup(seen)
