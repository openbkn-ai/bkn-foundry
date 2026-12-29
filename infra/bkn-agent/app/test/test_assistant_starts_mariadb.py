# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Runs that start at the same moment, on a real MariaDB: SQLite has no gap locks.

Only a disposable random database on an isolated MariaDB is touched.
"""

import asyncio
import os
import uuid

import pymysql
import pytest
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import async_sessionmaker, create_async_engine

from app import dao
from app.models import Base, TaskRow


@pytest.mark.skipif(not os.getenv("BKN_AGENT_TEST_MARIADB_HOST"), reason="isolated MariaDB not configured")
def test_runs_that_start_together_do_not_block_each_other():
    host, port = os.environ["BKN_AGENT_TEST_MARIADB_HOST"], int(os.getenv("BKN_AGENT_TEST_MARIADB_PORT", "3306"))
    name = "assistant_starts_" + uuid.uuid4().hex
    admin = pymysql.connect(host=host, port=port, user="root", password="", autocommit=True)

    async def start(factory, ready: asyncio.Barrier, thread_id: str):
        async with factory() as session:
            await session.execute(select(1))
            await ready.wait()
            await dao.drop_paused_executions(session, thread_id)
            await dao.reserve_execution(session, str(uuid.uuid4()), "agent", {}, "user-1", thread_id)

    async def run():
        engine = create_async_engine(f"mysql+aiomysql://root:@{host}:{port}/{name}?charset=utf8mb4", pool_size=10)
        factory = async_sessionmaker(engine, expire_on_commit=False)
        try:
            async with engine.begin() as connection:
                await connection.run_sync(lambda sync: Base.metadata.create_all(sync, tables=[TaskRow.__table__]))
            for _ in range(5):
                ready = asyncio.Barrier(10)
                await asyncio.gather(*(start(factory, ready, str(uuid.uuid4())) for _ in range(10)))
            async with factory() as session:
                assert await session.scalar(select(func.count()).select_from(TaskRow)) == 50
                await session.execute(TaskRow.__table__.update().values(f_status="paused"))
                await session.commit()
                [one, other] = (await session.execute(select(TaskRow.f_parent_thread_id).limit(2))).scalars()
                await dao.drop_paused_executions(session, one)
                await session.commit()
                assert await dao.paused_execution(session, one) is None
                assert await dao.paused_execution(session, other)
        finally:
            await engine.dispose()

    try:
        with admin.cursor() as cursor:
            cursor.execute(f"CREATE DATABASE `{name}` CHARACTER SET utf8mb4")
        asyncio.run(run())
    finally:
        with admin.cursor() as cursor:
            cursor.execute(f"DROP DATABASE IF EXISTS `{name}`")
        admin.close()
