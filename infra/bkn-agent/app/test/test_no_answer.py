# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Regression (#3564): a public execution whose model wrote a tool call as text, or a
call that does not parse, reported success with the markup as its answer."""

import asyncio
import json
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
                    for i, c in enumerate(
                        [
                            *({**c, "args": json.dumps(c["args"])} for c in reply.tool_calls),
                            *reply.invalid_tool_calls,
                        ]
                    )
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


def _streamed(events) -> str:
    return "".join(data["content"] for event, data in events if event == "token")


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
        # The start of a closing reply that is asked again is never shown.
        [_unparsed(), _unparsed(), _unparsed(), _written("部分结论。" + MARKUP), _written(ANSWER)],
    ],
)
def test_a_recovered_turn_answers_in_words(monkeypatch, replies):
    seen = _execute(monkeypatch, replies)
    events = seen["events"]
    assert events[-1][1]["status"] == "succeeded", seen["text"]
    assert next(d for e, d in events if e == "result")["content"]["answer"] == ANSWER
    assert seen["messages"][-1].content == ANSWER
    assert "tool_started" not in [e for e, _ in events]
    assert _streamed(events) == ANSWER
    _assert_nothing_shows_markup(seen)


def test_words_before_markup_on_every_try_are_not_the_answer(monkeypatch):
    """The loop's replies announce a call and write it as text; the closing call answers."""
    seen = _execute(monkeypatch, [_written("先看看库存。" + MARKUP)] * 3 + [_written(ANSWER)])
    events = seen["events"]
    assert events[-1][1]["status"] == "succeeded", seen["text"]
    assert next(d for e, d in events if e == "result")["content"]["answer"] == ANSWER
    assert seen["messages"][-1].content == ANSWER
    _assert_nothing_shows_markup(seen)


def test_the_closing_reply_asked_again_keeps_what_came_before_its_markup(monkeypatch):
    replies = [_unparsed()] * 3 + [_written(MARKUP), _written("部分结论。" + MARKUP)]
    seen = _execute(monkeypatch, replies)
    events = seen["events"]
    assert events[-1][1]["status"] == "succeeded", seen["text"]
    assert next(d for e, d in events if e == "result")["content"]["answer"] == "部分结论。"
    assert _streamed(events) == "部分结论。"
    _assert_nothing_shows_markup(seen)


def test_text_held_back_is_streamed_before_the_tool_events_of_its_reply(monkeypatch):
    """A reply ending like the start of the markup is held until the reply is complete."""
    calling = AIMessage(content="先查 D", tool_calls=[{"name": "look", "args": {}, "id": "c1"}])
    seen = _execute(monkeypatch, [calling, _written(ANSWER)])
    events = seen["events"]
    names = [e for e, _ in events]
    assert _streamed(events[: names.index("tool_started")]) == "先查 D", seen["text"]
    assert next(d for e, d in events if e == "result")["content"]["answer"] == ANSWER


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


def _cut(text: str) -> AIMessage:
    return AIMessage(content=text, response_metadata={"finish_reason": "length"})


@pytest.mark.parametrize(
    "replies, answer, reason",
    [
        # Cut on every try: the last reply is returned, marked.
        [[_cut("证据：p1b20（页1，776")] * 3, "证据：p1b20（页1，776", "length"],
        # The retry fits.
        [[_cut("证据：p1b20（页1，776"), _written(ANSWER)], ANSWER, None],
        # The loop gives no answer and the closing call's is cut.
        [[_unparsed()] * 3 + [_cut("部分结论")], "部分结论", "length"],
        [[_unparsed()] * 3 + [_written(ANSWER)], ANSWER, None],
    ],
)
def test_an_answer_cut_by_the_output_limit_says_so(monkeypatch, replies, answer, reason):
    """Regression: half a sentence was returned as a complete answer."""
    seen = _execute(monkeypatch, replies)
    events = seen["events"]
    content = next(d for e, d in events if e == "result")["content"]
    assert events[-1][1]["status"] == "succeeded", seen["text"]
    assert content["answer"] == answer
    assert content.get("incomplete_reason") == reason
    assert ("incomplete_reason" in content) == (reason is not None)
