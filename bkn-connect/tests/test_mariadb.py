# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What only a real MariaDB shows: the migration's tables, and requests at the same time."""

from concurrent.futures import ThreadPoolExecutor
from datetime import datetime

import pytest
from sqlalchemy import delete, func, insert, inspect, select, update

from app import connections, crypto, db, main, material, references
from app.auth_types import Item
from app.errors import RequestError
from app.rekey import rekey

from .conftest import ADDRESS, DSN, SERVICE, new_connection, resource

pytestmark = pytest.mark.mariadb


@pytest.fixture(autouse=True)
def on_mariadb(mariadb):
    assert mariadb, f"{DSN} is not set"


def test_the_tables_are_as_described(engine):
    main.check_tables(engine)
    found = inspect(engine)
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


def test_a_row_keeps_microseconds_and_long_ciphertext(engine):
    ring = crypto.KeyRing(crypto.new_key_entry())
    kid, blob = ring.encrypt({"token": "t" * 70_000}, crypto.env_aad("c1", "prod"))
    at = datetime(2026, 12, 31, 23, 59, 59, 999999)
    with engine.begin() as c:
        c.execute(
            insert(db.connection_env).values(
                f_connection_id="c1", f_address="https://例子.example/mcp", f_secret=blob, f_key_id=kid,
                f_updated_by="u1", f_updated_at=at,
            )
        )  # fmt: skip
        row = c.execute(select(db.connection_env)).one()
    assert (row.f_env, row.f_generation, row.f_verify_tls, row.f_updated_at) == ("prod", 0, True, at)
    assert ring.decrypt(row.f_key_id, row.f_secret, crypto.env_aad("c1", "prod")) == {"token": "t" * 70_000}


@pytest.fixture
def keys():
    return crypto.KeyRing(crypto.new_key_entry())


@pytest.fixture
def pool():
    with ThreadPoolExecutor(20) as pool:
        yield pool


def rows(engine, table):
    with engine.connect() as c:
        return c.scalar(select(func.count()).select_from(table))


def test_one_key_makes_one_connection(engine, keys, pool):
    for n in range(10):
        made = [
            pool.submit(connections.create, engine, keys, new_connection(), resource(f"m{n}"), f"k{n}", "u1")
            for _ in range(20)
        ]
        results = [f.result() for f in made]
        assert len({connection.f_connection_id for connection, _ in results}) == 1
        assert sum(is_new for _, is_new in results) == 1
        assert [rows(engine, t) for t in db.metadata.tables.values()] == [n + 1, n + 1, 0, n + 1, 0]


def waits(future):
    with pytest.raises(TimeoutError):
        future.result(timeout=0.3)
    return True


def test_a_connection_is_not_deleted_while_a_reference_is_added(engine, keys, pool):
    connection_id = connections.create(engine, keys, new_connection(), resource(), "k", "u1")[
        0
    ].f_connection_id
    with engine.begin() as c:
        connections.lock(c, connection_id)
        connections.refer(c, connection_id, resource(slot="release"))
        removal = pool.submit(references.remove, engine, SERVICE, "mcp", "m1", slot="draft")
        assert waits(removal)
    assert removal.result() == (1, [])
    assert [r.f_slot for r in references.listed(engine, ids=["m1"])] == ["release"]


def test_a_reference_is_not_added_while_the_connection_is_deleted(engine, keys, pool):
    connection_id = connections.create(engine, keys, new_connection(), resource(), "k", "u1")[
        0
    ].f_connection_id
    with engine.begin() as c:
        connections.lock(c, connection_id)
        c.execute(delete(db.connection_ref))
        connections.delete_unused(c, connection_id)
        addition = pool.submit(references.add, engine, connection_id, resource(slot="release"))
        assert waits(addition)
    with pytest.raises(RequestError, match="no such reference"):
        addition.result()
    assert [rows(engine, t) for t in db.metadata.tables.values()] == [0] * 5


def test_a_replacement_during_rekeying_is_kept(engine, pool):
    old, new = crypto.new_key_entry(), crypto.new_key_entry()
    before, after = crypto.KeyRing(f"{old},{new}"), crypto.KeyRing(f"{new},{old}")
    connection_id = connections.create(engine, before, new_connection(), resource(), "k", "u1")[
        0
    ].f_connection_id
    env = db.connection_env
    kid, secret = before.encrypt({"header:authorization": "new"}, crypto.env_aad(connection_id, "prod"))
    with engine.begin() as c:
        c.execute(update(env).values(f_secret=secret, f_key_id=kid, f_generation=2))
        rekeying = pool.submit(rekey, engine, after)
        assert waits(rekeying)
    assert rekeying.result() == (1, {})
    issued = material.issue(engine, crypto.KeyRing(new), connection_id, resource(), ADDRESS)
    assert (issued.generation, issued.headers) == (2, {"Authorization": "new"})


def test_replacements_at_the_same_time_each_count(engine, keys, pool):
    connection_id = connections.create(engine, keys, new_connection(), resource(), "k", "u1")[
        0
    ].f_connection_id

    def replace(n):
        items = [Item("header", "Authorization", f"v{n}")]
        return connections.change(engine, keys, connection_id, SERVICE, "u1", items=items)[0].f_generation

    assert sorted(pool.map(replace, range(20))) == list(range(2, 22))
