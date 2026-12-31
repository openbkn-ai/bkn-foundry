# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""On a real MariaDB: the description in ``app.db`` is what the migration creates."""

import os
from datetime import datetime
from pathlib import Path

import pytest
from sqlalchemy import insert, inspect, make_url, select, text

from app import crypto, db, main

pytestmark = pytest.mark.mariadb

INIT = Path(__file__).parents[2] / "migrations/bkn-connect/mariadb/0.3.1/init.sql"


@pytest.fixture
def mariadb():
    url = make_url(os.environ["BKN_CONNECT_TEST_DSN"])
    assert url.database and "test" in url.database, "the schema's name has to contain 'test'"
    engine = db.connect(url)
    script = "\n".join(line for line in INIT.read_text("utf-8").splitlines() if not line.startswith("--"))
    statements = [s for s in script.split(";\n") if s.strip() and not s.strip().startswith("USE ")]
    with engine.begin() as c:
        for table in db.metadata.tables:
            c.execute(text(f"DROP TABLE IF EXISTS {table}"))
        for statement in statements:
            c.exec_driver_sql(statement.strip().rstrip(";").replace("%", "%%"))
    yield engine
    engine.dispose()


def test_the_tables_are_as_described(mariadb):
    main.check_tables(mariadb)
    found = inspect(mariadb)
    for table in db.metadata.sorted_tables:
        columns = {c["name"]: c for c in found.get_columns(table.name)}
        assert list(columns) == [c.name for c in table.columns]
        for column in table.columns:
            assert columns[column.name]["nullable"] == column.nullable, column
            length = getattr(column.type, "length", None)
            assert length is None or columns[column.name]["type"].length == length, column
        assert found.get_pk_constraint(table.name)["constrained_columns"] == [
            c.name for c in table.primary_key
        ]
        described = {i.name: [c.name for c in i.columns] for i in table.indexes}
        described |= {
            u.name: [c.name for c in u.columns] for u in table.constraints if u.name and hasattr(u, "columns")
        }
        assert {i["name"]: i["column_names"] for i in found.get_indexes(table.name)} == described


def test_a_row_keeps_microseconds_and_long_ciphertext(mariadb):
    ring = crypto.KeyRing(crypto.new_key_entry())
    kid, blob = ring.encrypt({"token": "t" * 70_000}, crypto.env_aad("c1", "prod"))
    at = datetime(2026, 12, 31, 23, 59, 59, 999999)
    with mariadb.begin() as c:
        c.execute(
            insert(db.connection_env).values(
                f_connection_id="c1", f_address="https://例子.example/mcp", f_secret=blob, f_key_id=kid,
                f_updated_by="u1", f_updated_at=at,
            )
        )  # fmt: skip
        row = c.execute(select(db.connection_env)).one()
    assert (row.f_env, row.f_generation, row.f_verify_tls, row.f_updated_at) == ("prod", 0, True, at)
    assert ring.decrypt(row.f_key_id, row.f_secret, crypto.env_aad("c1", "prod")) == {"token": "t" * 70_000}
