# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

import asyncio
import json
from types import SimpleNamespace

import httpx
import openai
import pytest
from langchain.agents import create_agent
from langchain_core.messages import AIMessage, AIMessageChunk, HumanMessage, message_chunk_to_message
from langchain_core.tools import tool
from langchain_openai import ChatOpenAI

from app.core.unfinished_answer import (
    CALL_AGAIN,
    CONTINUE,
    CUT_CALL,
    SHORTER,
    StreamedText,
    UnfinishedAnswer,
    unfinished,
)


class _Request(SimpleNamespace):
    def override(self, **changes):
        return _Request(**{**self.__dict__, **changes})


def _reply(content: str, finish: str | None = "stop", tool_calls=None, usage=None) -> AIMessage:
    return AIMessage(
        content=content,
        tool_calls=tool_calls or [],
        response_metadata={"finish_reason": finish} if finish else {},
        usage_metadata=usage,
    )


def _run(replies: list[AIMessage]):
    seen = []

    async def handler(request):
        seen.append(request.messages)
        return SimpleNamespace(result=[replies[len(seen) - 1]], structured_response=None)

    question = [HumanMessage("库存多少")]
    response = asyncio.run(UnfinishedAnswer().awrap_model_call(_Request(messages=question), handler))
    return response.result[-1], seen


def test_a_finished_answer_or_a_tool_call_passes_through():
    assert unfinished(_reply("合计 534。")) is None
    assert unfinished(_reply("", tool_calls=[{"name": "run_cypher", "args": {}, "id": "c1"}])) is None
    last, seen = _run([_reply("合计 534。")])
    assert last.content == "合计 534。" and len(seen) == 1


def test_a_reply_cut_by_length_is_finished():
    last, seen = _run([_reply("Now let me count the inventor", "length"), _reply("合计 534。")])
    assert last.content == "合计 534。"
    # The model sees what it said so far and is asked for the whole answer, shorter.
    assert seen[1][-2].content == "Now let me count the inventor"
    assert seen[1][-1].content == CONTINUE + SHORTER


def test_a_tool_call_the_output_limit_stops_never_runs_with_half_of_its_arguments():
    half = AIMessageChunk("Deleting.", tool_call_chunks=[
        {"name": "read", "args": '{"id": "1"}', "id": "c1", "index": 0},
        {"name": "delete", "args": '{"ids": "a1,b2,c', "id": "c2", "index": 1},
    ])
    end = AIMessageChunk("", response_metadata={"finish_reason": "length"}, chunk_position="last")
    cut = message_chunk_to_message(half + end)
    assert cut.tool_calls[1]["args"] == {"ids": "a1,b2,c"}, "LangChain closes it: that is why it has to be stopped"
    parts = _reply("", tool_calls=[{"name": "delete", "args": {"ids": "a1"}, "id": "c3"}])
    last, seen = _run([cut, parts])
    assert last.tool_calls == parts.tool_calls
    assert seen[1][-1].content == CUT_CALL and seen[1][-2].content == "Deleting." and not seen[1][-2].tool_calls
    # Cut each time: nothing is left to run, and the closing call answers.
    last, seen = _run([cut] * 3)
    assert len(seen) == 3 and not last.tool_calls and not last.content


def test_a_tool_call_written_as_text_is_asked_again_without_the_markup():
    written = "Now let me count.<｜｜DSML｜｜invoke name=\"run_cypher\">..."
    assert unfinished(_reply(written)) == "dsml"
    last, seen = _run([_reply(written), _reply("合计 534。")])
    assert last.content == "合计 534。"
    assert seen[1][-2].content == "Now let me count."
    assert seen[1][-1].content == CONTINUE


def test_the_replies_sent_back_count_in_the_usage():
    """Regression: the run's usage is read from the state, where only the last reply
    lands, so a reply cut at the output limit and each retry went uncounted."""

    def usage(i, o):
        return {"input_tokens": i, "output_tokens": o, "total_tokens": i + o}

    last, _ = _run([_reply("Now let", "length", usage=usage(100, 1000)), _reply("合计 534。", usage=usage(120, 30))])
    assert last.content == "合计 534。"
    assert last.usage_metadata == usage(220, 1030)
    last, _ = _run([_reply("合计 534。", usage=usage(100, 30))])
    assert last.usage_metadata == usage(100, 30)


def test_it_gives_up_after_the_retries():
    cut = _reply("Now let", "length")
    last, seen = _run([cut, cut, cut, _reply("never asked")])
    assert len(seen) == 3 and last.content == "Now let"


def test_a_tool_call_still_written_as_text_after_the_retries_reaches_no_one():
    """Regression: a model that wrote a tool call as text on every try had the DSML markup
    shown to the user as its answer. What it said before the markup only announces the
    call (#3564), so nothing is left and the closing call answers."""
    written = "先看看库存。<｜｜DSML｜｜invoke name=\"run_cypher\">..."
    last, seen = _run([_reply(written), _reply(written), _reply(written)])
    assert len(seen) == 3
    assert last.content == ""
    # Nothing but markup leaves nothing to show either.
    last, _ = _run([_reply("<｜｜DSML｜｜invoke>")] * 3)
    assert last.content == ""


def test_markup_without_its_opening_is_cut_where_it_starts_not_at_an_earlier_less_than():
    """Regression: the cut went back to the last "<" before the marker, so an answer that
    compares with "<" lost everything after it when the markup did not open with one."""
    written = "库存 < 安全线的物料有 3 个。｜DSML｜invoke"
    _, seen = _run([_reply(written), _reply("合计 534。")])
    assert seen[1][-2].content == "库存 < 安全线的物料有 3 个。"
    _, seen = _run([_reply("库存 < 安全线的物料有 3 个。DSML｜invoke"), _reply("合计 534。")])
    assert seen[1][-2].content == "库存 < 安全线的物料有 3 个。"


def test_a_short_reply_that_does_not_read_as_ended_is_logged_not_retried(caplog):
    last, seen = _run([_reply("Now let me count the inventor")])
    assert len(seen) == 1 and last.content == "Now let me count the inventor"
    assert "tail='Now let me count the inventor'" in caplog.text


def _unparsed(content: str = "") -> AIMessage:
    """A reply shaped like the one in #3564: two calls whose arguments broke on markup."""
    bad = {"type": "invalid_tool_call", "name": "query_object_instance", "args": '{"a": "</x', "error": None}
    return AIMessage(
        content=content,
        invalid_tool_calls=[{**bad, "id": "bad-1"}, {**bad, "id": "bad-2"}],
        response_metadata={"finish_reason": "tool_calls"},
    )


def test_a_tool_call_that_does_not_parse_is_asked_again_without_it():
    """Regression (#3564): invalid calls with no text ended the loop unnoticed."""
    assert unfinished(_unparsed()) == "invalid_tool_call"
    last, seen = _run([_unparsed(), _reply("合计 534。")])
    assert last.content == "合计 534。"
    # The provider refuses a history with a call and no result: nothing of it goes back.
    assert [m.content for m in seen[1]] == ["库存多少", CALL_AGAIN]
    last, seen = _run([_unparsed("我来查一下。"), _reply("合计 534。")])
    assert seen[1][-2].content == "我来查一下。" and not seen[1][-2].invalid_tool_calls


def test_calls_that_never_parse_leave_nothing_behind():
    last, seen = _run([_unparsed("我来查一下。")] * 3)
    assert len(seen) == 3
    assert last.content == "" and not last.invalid_tool_calls and not last.tool_calls


@pytest.mark.parametrize("size", [1, 3, 7, 1000])
def test_streamed_text_never_shows_markup_however_it_is_split(size):
    for written, shown in [
        ("先看看库存。<｜｜DSML｜｜invoke name=\"run_cypher\">...", "先看看库存。"),
        ("<｜DSML｜function_calls>", ""),
        ("库存 < 安全线，DS 与 <D 都是正文。<", "库存 < 安全线，DS 与 <D 都是正文。<"),
    ]:
        stream = StreamedText()
        parts = [stream.feed(written[i : i + size]) for i in range(0, len(written), size)]
        assert "".join([*parts, stream.end()]) == shown == stream.text


def test_a_call_that_does_not_parse_beside_one_that_does_is_dropped():
    """It never runs, so it would stay in the history without a result."""
    call = {"name": "run_cypher", "args": {}, "id": "good"}
    mixed = _unparsed("我来查一下。").model_copy(update={"tool_calls": [call]})
    last, seen = _run([mixed])
    assert len(seen) == 1
    assert [c["id"] for c in last.tool_calls] == ["good"] and not last.invalid_tool_calls
    assert last.content == "我来查一下。"


@pytest.mark.parametrize("interrupted", [
    _reply("", "length"),
    _unparsed(),
    _reply("<｜｜DSML｜｜invoke>"),
    _reply("合计 23。"),
])
def test_continuation_preserves_current_tool_pages(interrupted):
    import json

    from langchain_core.messages import ToolMessage

    from app.core.context_budget import ToolResultBudget, budget_messages
    from app.core.tool_budget import ToolBudgetNotice

    messages = [HumanMessage("审核全部概念")]
    for i, count in enumerate((8, 8, 7)):
        call_id = f"page-{i}"
        messages.extend([
            AIMessage(content="", tool_calls=[{"name": "get_concepts", "args": {"offset": i * 8}, "id": call_id}]),
            ToolMessage(content=json.dumps([{"name": f"concept-{i}-{j}", "definition": "x" * 1000} for j in range(count)]), tool_call_id=call_id, name="get_concepts"),
        ])
    seen = []
    budget = ToolResultBudget(10000, 200000, 3)
    notice = ToolBudgetNotice(6, {"left": 3})

    async def model(request):
        seen.append(request.messages)
        reply = interrupted if len(seen) == 1 else _reply("合计 23。")
        return SimpleNamespace(result=[reply], structured_response=None)

    async def budgeted(request):
        return await budget.awrap_model_call(request, model)

    async def with_notice(request):
        return await notice.awrap_model_call(request, budgeted)

    asyncio.run(UnfinishedAnswer().awrap_model_call(_Request(messages=messages), with_notice))
    for request in seen:
        pages = [json.loads(m.content) for m in request if isinstance(m, ToolMessage)]
        assert [len(page) for page in pages] == [8, 8, 7]
    later = budget_messages([*messages, AIMessage("合计 23。"), HumanMessage("下一问")], 10000, 200000, 3)
    assert all("earlier question omitted" in m.content for m in later if isinstance(m, ToolMessage))


def _model_service(broken: dict | None, whole: list[dict]):
    """A model service whose stream breaks off after the tool's name: with the error `broken`, as
    one that checks a call's arguments once they are written does, or with the connection. Asked
    for a whole reply it gives the next of `whole`."""
    asked = []

    def answer(request: httpx.Request) -> httpx.Response:
        asked.append(json.loads(request.content).get("stream", False))
        if not asked[-1]:
            return httpx.Response(200, json={
                "id": "2", "object": "chat.completion", "created": 1, "model": "m",
                "choices": [{"index": 0, "finish_reason": "stop", "message": {"role": "assistant", **whole.pop(0)}}],
            })
        call = {"index": 0, "id": "c0", "type": "function", "function": {"name": "edit_app", "arguments": ""}}
        opened = {"id": "1", "object": "chat.completion.chunk", "created": 1, "model": "m",
                  "choices": [{"index": 0, "finish_reason": None, "delta": {"role": "assistant", "content": "", "tool_calls": [call]}}]}

        async def frames():
            yield f"data: {json.dumps(opened)}\n\n".encode()
            if broken is None:
                raise httpx.RemoteProtocolError("peer closed connection")
            yield f"data: {json.dumps({'error': broken})}\n\n".encode()

        return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=frames())

    model = ChatOpenAI(
        base_url="http://model", api_key="x", model="m", streaming=True, max_retries=0,
        http_async_client=httpx.AsyncClient(transport=httpx.MockTransport(answer)),
    )
    return model, asked


def _agent_run(model) -> tuple[list, list]:
    ran = []

    @tool
    def edit_app(title: str) -> str:
        """Changes the app."""
        ran.append(title)
        return "ok"

    async def run():
        agent = create_agent(model, [edit_app], middleware=[UnfinishedAnswer()])
        shown = []
        async for chunk, _ in agent.astream({"messages": [("user", "rename")]}, stream_mode="messages"):
            if isinstance(chunk, AIMessage) and chunk.content:
                shown.append(chunk.content)
        return shown

    return asyncio.run(run()), ran


@pytest.mark.parametrize(
    "broken", [{"message": "bad upstream reply", "type": "server_error", "code": "upstream_protocol"}, None]
)
def test_a_call_whose_stream_breaks_off_is_asked_for_whole(broken):
    call = {"id": "c1", "type": "function", "function": {"name": "edit_app", "arguments": '{"title": "Machines"}'}}
    model, asked = _model_service(
        broken, [{"content": "", "tool_calls": [call]}, {"content": "Renamed."}],
    )
    shown, ran = _agent_run(model)
    assert ran == ["Machines"] and shown == ["Renamed."]
    assert asked == [True, False, True, False]


def test_a_stream_the_model_service_refuses_is_not_asked_again():
    model, asked = _model_service({"message": "no balance", "type": "insufficient_quota"}, [])
    with pytest.raises(openai.APIError):
        _agent_run(model)
    assert asked == [True]
