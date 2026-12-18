import json
import logging
import zlib
from contextlib import asynccontextmanager

from langgraph.checkpoint.memory import MemorySaver
from langgraph.checkpoint.serde.jsonplus import JsonPlusSerializer

from app.config import config

_memory_saver = MemorySaver()
logger = logging.getLogger("bkn-agent.checkpoint")

# Blobs below this stay as they are; compressing them saves nothing that matters.
_COMPRESS_FROM = 4096
_ZLIB = "+zlib"


class CompressingSerializer(JsonPlusSerializer):
    """JsonPlusSerializer that stores large msgpack blobs zlib-compressed.

    A thread's message list is one blob holding every raw tool result of the
    question. It is read back with the other channels through one
    JSON_ARRAYAGG that the database caps. Tool results compress about four
    times over, so the same caps hold that much more.

    Compressed blobs are typed "msgpack+zlib"; blobs written before this, or
    below the threshold, keep their own type and read as before. A bkn-agent
    without this class cannot read a compressed blob.
    """

    def dumps_typed(self, obj):
        typ, data = super().dumps_typed(obj)
        if typ == "msgpack" and len(data) >= _COMPRESS_FROM:
            # Level 1: this runs on the event loop; higher levels gain a few
            # percent for two to three times the time.
            return typ + _ZLIB, zlib.compress(data, 1)
        return typ, data

    def loads_typed(self, data):
        typ, blob = data
        if typ.endswith(_ZLIB):
            return super().loads_typed((typ.removesuffix(_ZLIB), zlib.decompress(blob)))
        return super().loads_typed(data)


def _ensure_safe_aiomysql_bytes_escape() -> None:
    """PyMySQL 1.2.3 exports a non-callable legacy symbol used by aiomysql 0.2."""
    import aiomysql.connection
    from pymysql.converters import escape_bytes

    if not callable(getattr(aiomysql.connection, "escape_bytes_prefixed", None)):
        aiomysql.connection.escape_bytes_prefixed = escape_bytes


class ThreadUnreadable(Exception):
    """A thread's saved state could not be read back.

    The saved rows are whole; the read that joins them came back cut. A larger
    limit, or a new thread, reads again.
    """

    def __init__(self, thread_id: str | None):
        super().__init__(f"checkpoint of thread {thread_id} could not be read")
        self.thread_id = thread_id


def _mysql_saver_class():
    """AIOMySQLSaver that says why a checkpoint it read is not valid JSON."""
    from langgraph.checkpoint.mysql.aio import AIOMySQLSaver

    class _Saver(AIOMySQLSaver):
        async def aget_tuple(self, config):
            thread_id = config["configurable"].get("thread_id")
            try:
                return await super().aget_tuple(config)
            except json.JSONDecodeError as exc:
                logger.error(
                    "checkpoint of thread %s is not valid JSON; it may be larger "
                    "than group_concat_max_len or max_allowed_packet and was cut",
                    thread_id,
                )
                raise ThreadUnreadable(thread_id) from exc

    return _Saver


@asynccontextmanager
async def open_checkpointer():
    """Checkpointer backend: mysql (the shared openbkn database) or memory (for
    development, discarded on restart).

    The tables are created solely by migrations/bkn-agent/, executed by
    core-data-migrator; no DDL runs at runtime.
    CHECKPOINTER_ALLOW_RUNTIME_DDL=true exists only for the first start of a
    development environment.
    """
    if config.CHECKPOINTER_BACKEND == "memory":
        yield _memory_saver
        return

    import aiomysql

    _ensure_safe_aiomysql_bytes_escape()

    # Not AIOMySQLSaver.from_conn_string: it drops charset/collation, so the
    # session falls back to the server default (MariaDB 11 =
    # utf8mb4_uca1400_ai_ci) and comparing that against the table's
    # utf8mb4_unicode_ci raises 1267 Illegal mix of collations. The saver's
    # SELECT uses json_table(... CHARACTER SET utf8mb4) without COLLATE, which
    # picks the server-side default collation for that charset, and SET NAMES
    # alone does not cover it. character_set_collations (MariaDB 11.2+) pins the
    # session default for utf8mb4 to utf8mb4_unicode_ci as well.
    #
    # group_concat_max_len: the saver reads a thread's blobs through
    # JSON_ARRAYAGG, which MariaDB cuts at this length (1 MiB by default) with
    # only a warning, so a long tool loop's checkpoint came back as broken JSON.
    # GREATEST keeps a higher value the database was given.
    async with aiomysql.connect(
        host=config.RDS_HOST,
        port=config.RDS_PORT,
        user=config.RDS_USER,
        password=config.RDS_PASS,
        db=config.RDS_DBNAME,
        autocommit=True,
        charset="utf8mb4",
        init_command=(
            "SET SESSION character_set_collations='utf8mb4=utf8mb4_unicode_ci', "
            "collation_connection='utf8mb4_unicode_ci', "
            "group_concat_max_len=GREATEST(@@group_concat_max_len, @@max_allowed_packet)"
        ),
    ) as conn:
        saver = _mysql_saver_class()(conn=conn, serde=CompressingSerializer())
        if config.CHECKPOINTER_ALLOW_RUNTIME_DDL:
            await saver.setup()
        yield saver
