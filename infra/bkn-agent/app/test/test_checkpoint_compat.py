import asyncio
import json
import logging

import aiomysql.connection
import pytest
from langgraph.checkpoint.mysql.aio import AIOMySQLSaver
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

    with caplog.at_level(logging.ERROR), pytest.raises(json.JSONDecodeError):
        asyncio.run(saver.aget_tuple({"configurable": {"thread_id": "t-cut"}}))

    assert "t-cut" in caplog.text
    assert "group_concat_max_len" in caplog.text
    assert "max_allowed_packet" in caplog.text
