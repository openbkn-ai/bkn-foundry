import asyncio
import json
import logging

import aiomysql.connection
import pytest
from langchain_core.messages import AIMessage, HumanMessage, ToolMessage
from langgraph.checkpoint.mysql.aio import AIOMySQLSaver
from langgraph.checkpoint.serde.jsonplus import JsonPlusSerializer
from pymysql import converters

from app.core import checkpoint


def test_checkpoint_restores_callable_bytes_escape_when_pymysql_exports_sentinel(monkeypatch):
    monkeypatch.setattr(
        aiomysql.connection, "escape_bytes_prefixed", "DO NOT IMPORT THIS!!!"
    )

    ensure_safe_escape = getattr(checkpoint, "_ensure_safe_aiomysql_bytes_escape", None)
    assert callable(ensure_safe_escape)
    ensure_safe_escape()

    assert aiomysql.connection.escape_bytes_prefixed is converters.escape_bytes
    connection = object.__new__(aiomysql.connection.Connection)
    connection._writer = None
    assert connection.escape(b"\x00\xff") == converters.escape_bytes(b"\x00\xff")


def test_checkpoint_keeps_existing_callable_bytes_escape(monkeypatch):
    original = lambda value: "escaped"  # noqa: E731 - exact identity is the behavior
    monkeypatch.setattr(aiomysql.connection, "escape_bytes_prefixed", original)

    ensure_safe_escape = getattr(checkpoint, "_ensure_safe_aiomysql_bytes_escape", None)
    assert callable(ensure_safe_escape)
    ensure_safe_escape()

    assert aiomysql.connection.escape_bytes_prefixed is original


def test_checkpoint_restores_missing_bytes_escape_symbol(monkeypatch):
    monkeypatch.delattr(aiomysql.connection, "escape_bytes_prefixed", raising=False)

    checkpoint._ensure_safe_aiomysql_bytes_escape()

    assert aiomysql.connection.escape_bytes_prefixed is converters.escape_bytes


def test_checkpoint_read_of_cut_json_logs_the_limits_and_raises(monkeypatch, caplog):
    async def cut(self, config):
        json.loads('[["messages", "msgpack", "gqht')

    monkeypatch.setattr(AIOMySQLSaver, "aget_tuple", cut)
    saver = object.__new__(checkpoint._mysql_saver_class())

    with caplog.at_level(logging.ERROR), pytest.raises(checkpoint.ThreadUnreadable) as raised:
        asyncio.run(saver.aget_tuple({"configurable": {"thread_id": "t-cut"}}))

    # A typed failure, so the run can close from its own copy and the caller
    # gets BknAgent.Thread.Unreadable instead of BknAgent.Chat.Failed.
    assert raised.value.thread_id == "t-cut"
    assert isinstance(raised.value.__cause__, json.JSONDecodeError)
    assert "t-cut" in caplog.text
    assert "group_concat_max_len" in caplog.text
    assert "max_allowed_packet" in caplog.text


def _tool_round(n: int) -> list:
    rows = [{"project_code": f"PRJ-{n}-{i:04d}", "status": "approved", "amount": i * 10} for i in range(200)]
    return [
        AIMessage(content="", tool_calls=[{"id": f"c{n}", "name": "query_object_instance", "args": {}}]),
        ToolMessage(content=json.dumps({"datas": rows}), tool_call_id=f"c{n}", name="query_object_instance"),
    ]


def test_large_thread_blob_is_stored_compressed_and_reads_back():
    thread = [HumanMessage(content="Question"), *_tool_round(1), *_tool_round(2)]
    plain = JsonPlusSerializer().dumps_typed(thread)

    typ, blob = checkpoint.CompressingSerializer().dumps_typed(thread)

    assert typ == "msgpack+zlib"
    assert len(blob) * 4 < len(plain[1])
    assert checkpoint.CompressingSerializer().loads_typed((typ, blob)) == thread


def test_small_blobs_and_blobs_saved_before_compression_read_as_before():
    serde = checkpoint.CompressingSerializer()
    thread = [HumanMessage(content="Question"), *_tool_round(1)]
    saved_before = JsonPlusSerializer().dumps_typed(thread)

    assert serde.dumps_typed(["small"]) == JsonPlusSerializer().dumps_typed(["small"])
    assert serde.dumps_typed(None) == ("null", b"")
    assert serde.loads_typed(saved_before) == thread
