# Copyright openbkn.ai
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What the what-if loop tells as a reply streams: the output tokens the AI has written."""

import asyncio
import time

from langchain_core.messages import AIMessageChunk

from app.core.whatif import loop
from app.core.whatif.loop import Hooks


class Replies:
    """A model that streams the replies it is given, one per call."""

    def __init__(self, *replies):
        self.replies = list(replies)

    def astream(self, messages):
        chunks = self.replies.pop(0)

        async def stream():
            for chunk in chunks:
                yield chunk

        return stream()


def thinking(text):
    return AIMessageChunk(content="", additional_kwargs={"reasoning_content": text})


def usage(output):
    return AIMessageChunk(content="", usage_metadata={"input_tokens": 50, "output_tokens": output, "total_tokens": 50 + output})


def test_tokens_count_a_chunk_each_until_the_gateway_counts_them_and_add_up_across_replies():
    seen, thought = [], []
    hooks = Hooks(on_tokens=seen.append, on_thought=thought.append)
    model = Replies(
        [thinking("想"), thinking("一想"), AIMessageChunk(content="好"), usage(7)],
        # The gateway counts nothing for this one: its chunks are what it wrote.
        [AIMessageChunk(content="再"), AIMessageChunk(content="来")],
    )
    for _ in range(2):
        asyncio.run(loop._stream(model, [], {}, hooks, [time.monotonic()]))
    # A token a chunk while it streams; the gateway's 7 once the reply is done; then on from there.
    assert seen == [1, 2, 3, 7, 8, 9, 9]
    assert hooks.tokens == 9
    # The thinking is told as it comes, for the page to show.
    assert thought == ["想", "一想"]


def test_a_reply_that_ran_out_of_output_before_any_call_is_asked_to_call_rather_than_ending_the_loop(monkeypatch):
    sent = []

    class Model(Replies):
        def bind_tools(self, tools):
            return self

        def astream(self, messages):
            sent.append(list(messages))
            return super().astream(messages)

    called = []

    async def run(args):
        called.append(args)
        return "ok"

    model = Model(
        [thinking("想了很久"), AIMessageChunk(content="", response_metadata={"finish_reason": "length"})],
        [AIMessageChunk(content="", tool_call_chunks=[{"name": "try_model", "args": "{}", "id": "c1", "index": 0}])],
    )
    monkeypatch.setattr(loop, "build_chat_model", lambda name, max_output_tokens=None: model)
    tool = loop.Tool("try_model", "", {"type": "object", "properties": {}}, run)
    result = asyncio.run(
        loop.run_loop(model_name="m", system="s", user="u", tools=[tool], max_steps=5, max_output_tokens=10, done=lambda: bool(called))
    )
    assert called == [{}] and result.steps == 2
    # The empty reply is not sent back; what to do next is.
    assert [type(m).__name__ for m in sent[1]] == ["SystemMessage", "HumanMessage", "HumanMessage"]
    assert sent[1][-1].content == loop.cut_thought()


def _words_then(monkeypatch, *replies):
    """A loop run with a model that gives `replies` in turn, and the messages each call was sent."""
    sent = []

    class Model(Replies):
        def bind_tools(self, tools):
            return self

        def astream(self, messages):
            sent.append(list(messages))
            return super().astream(messages)

    monkeypatch.setattr(loop, "build_chat_model", lambda name, max_output_tokens=None: Model(*replies))
    return sent


def _call(name="propose_path"):
    return [AIMessageChunk(content="", tool_call_chunks=[{"name": name, "args": "{}", "id": "c1", "index": 0}])]


def _run(tool_runs, remind):
    async def run(args):
        tool_runs.append(args)
        return "ok"

    tool = loop.Tool("propose_path", "", {"type": "object", "properties": {}}, run)
    return asyncio.run(
        loop.run_loop(
            model_name="m", system="s", user="u", tools=[tool], max_steps=8, max_output_tokens=10,
            done=lambda: bool(tool_runs), remind=remind,
        )
    )


def test_an_ai_that_answers_in_words_before_handing_in_is_told_to_call_and_goes_on(monkeypatch):
    sent = _words_then(monkeypatch, [AIMessageChunk(content="路径如下：……")], _call())
    runs = []
    result = _run(runs, lambda: "请调用 propose_path")
    assert runs == [{}] and result.steps == 2
    assert [type(m).__name__ for m in sent[1]] == ["SystemMessage", "HumanMessage", "AIMessage", "HumanMessage"]
    assert sent[1][-1].content == "请调用 propose_path"


def test_it_is_told_at_most_so_many_times_and_an_empty_reply_is_not_sent_back(monkeypatch):
    words = [AIMessageChunk(content="")]
    sent = _words_then(monkeypatch, *[words] * (loop.REMINDS_MAX + 1), _call())
    runs = []
    result = _run(runs, lambda: "请调用 propose_path")
    # Told REMINDS_MAX times, then the words end the loop with nothing handed in.
    assert runs == [] and result.steps == loop.REMINDS_MAX + 1
    assert [type(m).__name__ for m in sent[-1]] == ["SystemMessage", "HumanMessage", *["HumanMessage"] * loop.REMINDS_MAX]


def test_words_end_the_loop_when_there_is_nothing_to_tell(monkeypatch):
    _words_then(monkeypatch, [AIMessageChunk(content="好了")], _call())
    runs = []
    assert _run(runs, lambda: None).steps == 1 and runs == []
    _words_then(monkeypatch, [AIMessageChunk(content="好了")], _call())
    assert _run([], None).steps == 1
