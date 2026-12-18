# Copyright openbkn.ai
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Reading back a thread whose checkpoint is larger than 1 MiB (#3544).

The saver reads blobs and pending writes through JSON_ARRAYAGG, which MariaDB
cuts at group_concat_max_len (1 MiB by default) with only a warning.

Only a disposable random database on an isolated MariaDB is touched.
"""
import asyncio
import base64
import json
import os
import random
import uuid

import pymysql
import pytest
from langchain_core.messages import AIMessage
from langgraph.graph import END, START, MessagesState, StateGraph

from app.config import config
from app.core.checkpoint import open_checkpointer
from app.test.checkpoint_ddl import checkpoint_ddl

# Past the 1 MiB default even after compression: random bytes do not shrink.
LARGE = base64.b64encode(random.Random(0).randbytes(1536 * 1024)).decode()
# Tool results repeat their keys and values; this shrinks well below 1 MiB.
ROWS = json.dumps([{"project_code": f"PRJ-{i:06d}", "status": "approved", "amount": i} for i in range(40000)])


async def _write_then_read(thread_id: str, content: str = LARGE):
    def _answer(state: MessagesState):
        return {"messages": [AIMessage(content=content)]}

    builder = StateGraph(MessagesState)
    builder.add_node("answer", _answer)
    builder.add_edge(START, "answer")
    builder.add_edge("answer", END)
    run = {"configurable": {"thread_id": thread_id}}
    async with open_checkpointer() as checkpointer:
        compiled = builder.compile(checkpointer=checkpointer)
        await compiled.ainvoke({"messages": [("user", "hi")]}, run)
    # A new connection, as finalize and the history endpoint get.
    async with open_checkpointer() as checkpointer:
        return await builder.compile(checkpointer=checkpointer).aget_state(run)


@pytest.fixture
def mariadb(monkeypatch):
    """A disposable database with the migration's checkpoint tables; yields the
    admin connection and the database name."""
    if not os.getenv("BKN_AGENT_TEST_MARIADB_HOST"):
        pytest.skip("isolated MariaDB not configured")
    host = os.environ["BKN_AGENT_TEST_MARIADB_HOST"]
    port = int(os.getenv("BKN_AGENT_TEST_MARIADB_PORT", "3306"))
    name = "checkpoint_size_" + uuid.uuid4().hex
    admin = pymysql.connect(host=host, port=port, user="root", password="", autocommit=True)
    with admin.cursor() as cursor:
        cursor.execute(f"CREATE DATABASE `{name}`")
    try:
        db = pymysql.connect(host=host, port=port, user="root", password="", database=name, autocommit=True)
        with db, db.cursor() as cursor:
            for statement in checkpoint_ddl():
                cursor.execute(statement)
        monkeypatch.setattr(config, "CHECKPOINTER_BACKEND", "mysql")
        monkeypatch.setattr(config, "CHECKPOINTER_ALLOW_RUNTIME_DDL", False)
        monkeypatch.setattr(config, "RDS_HOST", host)
        monkeypatch.setattr(config, "RDS_PORT", port)
        monkeypatch.setattr(config, "RDS_USER", "root")
        monkeypatch.setattr(config, "RDS_PASS", "")
        monkeypatch.setattr(config, "RDS_DBNAME", name)
        yield admin, name
    finally:
        with admin.cursor() as cursor:
            cursor.execute(f"DROP DATABASE `{name}`")
        admin.close()


def test_checkpoint_over_group_concat_default_reads_back_on_mariadb(mariadb):
    admin, _ = mariadb
    with admin.cursor() as cursor:
        cursor.execute("SELECT @@global.group_concat_max_len")
        limit = cursor.fetchone()[0]
    encoded = len(LARGE) * 4 // 3
    if limit >= encoded:
        pytest.skip(
            f"global group_concat_max_len {limit} already holds the {encoded}-byte base64, "
            "so this server cannot show the cut"
        )

    state = asyncio.run(_write_then_read("t-large"))

    assert [m.content for m in state.values["messages"]] == ["hi", LARGE]


def test_thread_of_tool_results_is_saved_compressed_on_mariadb(mariadb):
    admin, name = mariadb

    state = asyncio.run(_write_then_read("t-rows", ROWS))

    assert [m.content for m in state.values["messages"]] == ["hi", ROWS]
    with admin.cursor() as cursor:
        cursor.execute(
            f"SELECT type, LENGTH(`blob`) FROM `{name}`.checkpoint_blobs "
            "WHERE thread_id = %s AND channel = 'messages' ORDER BY LENGTH(`blob`) DESC LIMIT 1",
            ("t-rows",),
        )
        typ, stored = cursor.fetchone()
    assert typ == "msgpack+zlib"
    # Well inside MariaDB's 1 MiB default even after the read's base64.
    assert stored * 4 // 3 < 1024 * 1024 < len(ROWS)
