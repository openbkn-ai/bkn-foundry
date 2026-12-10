"""POST /executions passes x-bkn-agent-thinking-mode to the model, as /chat does."""
import asyncio

import httpx

from app.auth import Account
from app.db import get_session
from app.main import app
from app.public_auth import get_execution_account

URL = "/api/bkn-agent/v1/executions"
BODY = {
    "agent_id": "graph_explorer",
    "message": "Question",
    "client_request_id": "request-1",
    "context": {"kn_id": "network-1"},
}


def _run(monkeypatch, headers):
    from app.core import llm
    from app.routers import executions

    seen = {}

    async def execute_impl(_req, _account, _session):
        seen["setup"] = llm.current_thinking_mode()

        async def events():
            seen["stream"] = llm.current_thinking_mode()
            yield "event: terminal\ndata: {}\n\n"

        return executions._response(events())

    async def no_session():
        yield None

    monkeypatch.setattr(executions, "_execute_impl", execute_impl)
    app.dependency_overrides[get_execution_account] = lambda: Account("user-1", "user")
    app.dependency_overrides[get_session] = no_session

    async def run():
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://test") as client:
            return await client.post(URL, json=BODY, headers=headers)

    try:
        response = asyncio.run(run())
    finally:
        app.dependency_overrides.pop(get_execution_account, None)
        app.dependency_overrides.pop(get_session, None)
    assert response.status_code == 200
    assert response.text == "event: terminal\ndata: {}\n\n"
    return seen


def test_execution_turns_the_models_thinking_off_while_set_up_and_while_streaming(monkeypatch):
    seen = _run(monkeypatch, {"x-bkn-agent-thinking-mode": "disabled"})
    assert seen == {"setup": "disabled", "stream": "disabled"}


def test_execution_without_the_header_leaves_thinking_to_the_model(monkeypatch):
    seen = _run(monkeypatch, {})
    assert seen == {"setup": "", "stream": ""}


def test_first_passes_through_to_the_run(monkeypatch):
    seen = _run(monkeypatch, {"x-bkn-agent-thinking-mode": "first"})
    assert seen == {"setup": "first", "stream": "first"}


def test_first_call_is_the_first_reply_to_the_latest_question():
    from langchain_core.messages import AIMessage, HumanMessage, ToolMessage

    from app.core.first_call_thinking import is_first_call

    earlier = [HumanMessage("q1"), AIMessage("", tool_calls=[{"name": "t", "args": {}, "id": "a"}]),
               ToolMessage("r", tool_call_id="a"), AIMessage("answer 1")]
    assert is_first_call([HumanMessage("q1")])
    # A later question in the same thread thinks again for its own first call.
    assert is_first_call([*earlier, HumanMessage("q2")])
    assert not is_first_call([*earlier, HumanMessage("q2"), AIMessage("", tool_calls=[
        {"name": "t", "args": {}, "id": "b"}]), ToolMessage("r", tool_call_id="b")])


def test_a_model_built_under_first_thinks_not_unless_told(monkeypatch):
    from app.core import llm

    token = llm.set_thinking_mode("first")
    try:
        plain = llm.build_chat_model("m")
        thinking = llm.build_chat_model("m", thinking="enabled")
    finally:
        llm.reset_thinking_mode(token)
    assert plain.default_headers["x-bkn-model-thinking-mode"] == "disabled"
    assert thinking.default_headers["x-bkn-model-thinking-mode"] == "enabled"
    token = llm.set_thinking_mode("FIRST")
    try:
        assert llm.current_thinking_mode() == "first"
    finally:
        llm.reset_thinking_mode(token)
