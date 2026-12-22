"""P1 回归：工具调用上限、agent-as-tool 门禁、thread 并发占位。"""
import asyncio

import pytest
from fastapi import HTTPException
from langchain_core.tools import StructuredTool
from pydantic import BaseModel

from app.core import context_loader, graph, tools
from app import evidence, observability
from app.models import AgentOut


def _tool(name: str, calls: list):
    async def run(x: str = "") -> str:
        calls.append(name)
        return f"{name}:ok"

    return StructuredTool.from_function(coroutine=run, name=name, description=name)


def test_max_tool_calls_enforced():
    """契约里有 max_tool_calls，就必须真的拦住；老实现只认 max_turns，上限形同虚设。"""
    calls: list = []
    capped = tools.apply_tool_call_cap([_tool("t1", calls), _tool("t2", calls)], 2)

    async def drive():
        return [
            await capped[0].coroutine(x="a"),
            await capped[1].coroutine(x="b"),
            await capped[0].coroutine(x="c"),  # 第 3 次：预算用尽
        ]

    r1, r2, r3 = asyncio.run(drive())
    assert r1 == "t1:ok" and r2 == "t2:ok"
    assert "budget exhausted" in r3  # 返回提示串让模型收敛，而非静默继续
    assert calls == ["t1", "t2"]  # 第 3 次没真打下游


def test_max_tool_calls_does_not_emit_private_budget_event_to_2_1_index(monkeypatch):
    emitted = []

    async def fake_submit(events, account_id, account_type):
        emitted.extend(events)

    monkeypatch.setattr(tools.evidence, "submit_events", fake_submit)
    capped = tools.apply_tool_call_cap([_tool("t1", [])], 0, "acct-1", "user")
    token = observability.set_context(
        observability.TraceContext(
            trace_id="1234567890abcdef1234567890abcdef",
            request_id="req_budget_001",
            traceparent="00-1234567890abcdef1234567890abcdef-1234567890abcdef-01",
            entry_boundary="external",
        )
    )

    async def drive():
        return await capped[0].coroutine(x="a"), await capped[0].coroutine(x="b")

    try:
        result1, result2 = asyncio.run(drive())
    finally:
        observability.reset_context(token)
    assert "budget exhausted" in result1
    assert "budget exhausted" in result2
    assert emitted == []


def test_no_cap_when_unset():
    calls: list = []
    same = tools.apply_tool_call_cap([_tool("t1", calls)], None)
    asyncio.run(same[0].coroutine(x="a"))
    asyncio.run(same[0].coroutine(x="b"))
    assert calls == ["t1", "t1"]


def test_generic_tools_get_distinct_operations_and_dynamic_causality_headers(monkeypatch):
    emitted = []
    propagated = []

    async def run(x: str = "") -> str:
        propagated.append(observability.outbound_headers())
        return '{"resource_id":"res-1"}'

    async def fake_submit(events, account_id, account_type):
        emitted.extend(events)

    tool = StructuredTool.from_function(coroutine=run, name="external_tool", description="external")
    monkeypatch.setattr(evidence, "submit_events", fake_submit)
    trace_token = observability.set_context(
        observability.TraceContext(
            trace_id="1234567890abcdef1234567890abcdef",
            request_id="req_generic_tool_001",
            traceparent="00-1234567890abcdef1234567890abcdef-1234567890abcdef-01",
            entry_boundary="external",
        )
    )
    interaction_token = evidence.begin_interaction("question", "task", "agent-1", "bkn.agent.task")
    try:
        wrapped = tools.instrument_tool_calls([tool], "acct", "user")
        asyncio.run(wrapped[0].coroutine(x="a"))
        asyncio.run(wrapped[0].coroutine(x="b"))
    finally:
        evidence.end_interaction(interaction_token)
        observability.reset_context(trace_token)

    called = [event for event in emitted if event["event_type"] == "tool.called"]
    assert len(called) == 2
    assert called[0]["operation_id"] != called[1]["operation_id"]
    assert propagated[0]["bkn-operation-id"] == called[0]["operation_id"]
    assert propagated[1]["bkn-operation-id"] == called[1]["operation_id"]


def test_context_loader_tools_trust_mcp_receipts_but_external_tools_do_not(monkeypatch):
    captured = []

    async def context_loader_run(*, bkn_context: dict) -> tuple[list[dict], dict]:
        assert bkn_context == {"conversation_id": "conv-1", "interaction_id": "int-1"}
        return (
            [{"type": "text", "text": "retrieval result"}],
            {"structured_content": {"bkn_receipt": {"receipt_status": "completed"}}},
        )

    async def external_run() -> tuple[list[dict], dict]:
        return (
            [{"type": "text", "text": "external result"}],
            {"structured_content": {"bkn_receipt": {"receipt_status": "completed"}}},
        )

    async def fake_submit(*_args, **_kwargs):
        return True

    def capture_receipt(**kwargs):
        captured.append(kwargs)

    context_loader_tool = StructuredTool.from_function(
        coroutine=context_loader_run,
        name="search_schema",
        description="context loader",
    )
    external_tool = StructuredTool.from_function(
        coroutine=external_run,
        name="external_search",
        description="external",
        metadata={"bkn_context_loader": "false"},
    )
    monkeypatch.setattr(evidence, "submit_events", fake_submit)
    monkeypatch.setattr(evidence, "record_fact_receipt", capture_receipt)
    trace_token = observability.set_context(
        observability.TraceContext(
            trace_id="1234567890abcdef1234567890abcdef",
            request_id="req_mcp_receipt_001",
            traceparent="00-1234567890abcdef1234567890abcdef-1234567890abcdef-01",
            entry_boundary="external",
        )
    )
    interaction_token = evidence.begin_interaction("question", "task", "agent-1", "bkn.agent.task")
    try:
        bound = context_loader._bind_context(
            context_loader_tool, context_loader.ContextLoaderSession("conv-1", "int-1")
        )
        wrapped = tools.instrument_tool_calls([bound, external_tool], "acct", "user")
        asyncio.run(wrapped[0].coroutine())
        asyncio.run(wrapped[1].coroutine())
    finally:
        evidence.end_interaction(interaction_token)
        observability.reset_context(trace_token)

    assert captured[0]["trust_mcp_receipt"] is True
    assert captured[1]["trust_mcp_receipt"] is False
    assert captured[0]["body"]["bkn_receipt"]["receipt_status"] == "completed"


def test_context_loader_mcp_receipt_links_retrieval_event_to_model_candidates(monkeypatch):
    content = [{"type": "text", "text": "retrieval result"}]

    async def run(*, bkn_context: dict) -> tuple[list[dict], dict]:
        assert bkn_context == {"conversation_id": "conv-1", "interaction_id": "int-1"}
        return (
            content,
            {"structured_content": {"bkn_receipt": {
                "receipt_status": "completed",
                "evidence_durability": "durable",
                "observed_evidence_refs": ["evt_context_retrieval_4"],
            }}},
        )

    async def fake_submit(*_args, **_kwargs):
        return True

    tool = StructuredTool.from_function(
        coroutine=run,
        name="search_schema",
        description="context loader",
        args_schema={
            "type": "object",
            "properties": {"bkn_context": {"type": "object"}},
            "required": ["bkn_context"],
        },
        response_format="content_and_artifact",
    )
    monkeypatch.setattr(evidence, "submit_events", fake_submit)
    trace_token = observability.set_context(
        observability.TraceContext(
            trace_id="1234567890abcdef1234567890abcdef",
            request_id="req_mcp_receipt_002",
            traceparent="00-1234567890abcdef1234567890abcdef-1234567890abcdef-01",
            entry_boundary="external",
        )
    )
    interaction_token = evidence.begin_interaction("question", "task", "agent-1", "bkn.agent.task")
    try:
        bound = context_loader._bind_context(
            tool, context_loader.ContextLoaderSession("conv-1", "int-1")
        )
        wrapped = tools.instrument_tool_calls([bound], "acct", "user")
        message = asyncio.run(wrapped[0].ainvoke({
            "args": {},
            "id": "call-context-retrieval",
            "name": "search_schema",
            "type": "tool_call",
        }))
        headers = evidence.model_context_headers(
            [message],
            "op-model-context-retrieval",
        )
    finally:
        evidence.end_interaction(interaction_token)
        observability.reset_context(trace_token)

    assert headers["bkn-candidate-source-event-ids"] == '["evt_context_retrieval_4"]'


def _sub_agent(mode="task", status="published") -> AgentOut:
    return AgentOut(
        agent_id="sub-1", name="sub_agent", mode=mode, status=status,
        create_user="u", update_user="u", create_time=1, update_time=1,
    )


@pytest.mark.parametrize(
    "mode,status",
    [("chat", "published"), ("task", "draft"), ("chat", "draft")],
)
def test_agent_as_tool_rejects_unpublished_or_chat_mode(monkeypatch, mode, status):
    """/run 拒 chat 型、/invoke 拒 draft；agent-as-tool 必须同门，否则绕过语义。"""
    from app import dao

    async def get_agent(session, agent_id):
        return _sub_agent(mode=mode, status=status)

    class _S:
        async def __aenter__(self):
            return self

        async def __aexit__(self, *a):
            return False

    monkeypatch.setattr("app.db.SessionLocal", lambda: _S())
    monkeypatch.setattr(dao, "get_agent", get_agent)

    with pytest.raises(HTTPException) as e:
        asyncio.run(tools._agent_tool({"type": "agent", "agent_id": "sub-1"}, "u", "user", 0, None))
    assert e.value.status_code == 400
    assert "ToolRef" in e.value.detail["code"]


def test_agent_as_tool_accepts_published_task(monkeypatch):
    from app import dao

    async def get_agent(session, agent_id):
        return _sub_agent()

    class _S:
        async def __aenter__(self):
            return self

        async def __aexit__(self, *a):
            return False

    monkeypatch.setattr("app.db.SessionLocal", lambda: _S())
    monkeypatch.setattr(dao, "get_agent", get_agent)
    t = asyncio.run(tools._agent_tool({"type": "agent", "agent_id": "sub-1"}, "u", "user", 0, None))
    assert t.name == "agent_sub_agent"
    assert t.description == "Call the child agent 'sub_agent' for a one-shot task."


def test_busy_thread_slot_released_on_setup_failure():
    """占位后 setup 失败必须放位，否则该 thread 永久 409。"""
    graph._busy_threads.discard("t-x")
    graph._busy_threads.add("t-x")
    graph._busy_threads.discard("t-x")
    assert "t-x" not in graph._busy_threads


def test_busy_set_replaces_lock_table():
    """忙碌集合而非锁表：不再按 thread_id 无限增长。"""
    assert isinstance(graph._busy_threads, set)
    assert not hasattr(graph, "_thread_locks")


def test_instrumented_tool_accepts_nested_typed_arguments(monkeypatch):
    class SourceRef(BaseModel):
        file_id: int

    calls = []
    async def run(file_refs: list[SourceRef]) -> dict:
        calls.extend(file_refs)
        return {"file_id": file_refs[0].file_id}

    async def ignore_events(*args, **kwargs):
        pass

    hashes = []
    original_hash = evidence.hash_value
    def capture_hash(value):
        result = original_hash(value)
        hashes.append(result)
        return result

    monkeypatch.setattr(evidence, "submit_events", ignore_events)
    monkeypatch.setattr(evidence, "hash_value", capture_hash)
    tool = StructuredTool.from_function(coroutine=run, name="typed_source", description="source lookup")
    wrapped = tools.instrument_tool_calls([tool], "acct", "user")[0]
    result = asyncio.run(wrapped.ainvoke({"file_refs": [{"file_id": 42}]}))
    assert result == {"file_id": 42}
    assert calls == [SourceRef(file_id=42)]
    assert original_hash({"file_refs": [{"file_id": 42}]}) in hashes
