# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What only a real MariaDB shows: the migration's tables, and requests at the same time."""

import time
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime
from threading import Barrier, Event

import pytest
from sqlalchemy import delete, func, insert, inspect, select, update

from app import connections, crypto, db, main, references
from app.auth_types import Item
from app.errors import RequestError
from app.oauth import grants
from app.rekey import rekey

from .conftest import DSN, PUBLIC, SERVICE, issue, new_connection, resource
from .oauth_steps import authorize, come_back, create, leave, refusal, result, save, shown, sign_in
from .test_internal_api import count, material
from .test_oauth_tokens import as_user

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
    assert removal.result() == ([connection_id], [])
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
    issued = issue(engine, crypto.KeyRing(new), connection_id)
    assert (issued.generation, issued.headers) == (2, {"Authorization": "new"})


def test_replacements_at_the_same_time_each_count(engine, keys, pool):
    connection_id = connections.create(engine, keys, new_connection(), resource(), "k", "u1")[
        0
    ].f_connection_id

    def replace(n):
        items = [Item("header", "Authorization", f"v{n}")]
        return connections.change(engine, keys, connection_id, SERVICE, "u1", items=items)[0].f_generation

    assert sorted(pool.map(replace, range(20))) == list(range(2, 22))


@pytest.fixture
def held(monkeypatch):
    """Stop a function of ``grants`` after its work, in the middle of the transaction it belongs to."""
    reached, go = Event(), Event()

    def hold(name):
        original = getattr(grants, name)

        def and_wait(*args):
            original(*args)
            reached.set()
            assert go.wait(10)

        monkeypatch.setattr(grants, name, and_wait)
        return reached, go

    yield hold
    go.set()


@pytest.fixture
def returning(api, editor, provider):
    """A connection, and the address at which a user comes back who has just agreed."""
    connection_id = create(api)
    assert save(editor, connection_id).status_code == 200
    return connection_id, sign_in(provider, leave(editor, connection_id))


@pytest.fixture
def colleague(signed_in):
    client = signed_in()
    client.base_url = PUBLIC
    return client


def grant(engine):
    with engine.connect() as c:
        return c.execute(select(db.connection_grant)).one_or_none()


def test_a_client_is_not_replaced_while_a_grant_of_it_is_stored(
    engine, pool, editor, colleague, returning, held
):
    connection_id, back = returning
    reached, go = held("store")
    coming = pool.submit(come_back, editor, back)
    assert reached.wait(5)
    saving = pool.submit(save, colleague, connection_id, client_id="other", void_grants=True)
    assert waits(saving)
    go.set()
    assert result(coming.result()) == "succeeded" and saving.result().status_code == 200
    assert (grant(engine).f_status, grant(engine).f_reason) == (grants.INVALID, grants.CLIENT_CHANGED)
    assert grant(engine).f_secret is None


def test_no_grant_is_stored_for_a_client_that_is_being_replaced(
    engine, pool, editor, colleague, returning, held
):
    connection_id, back = returning
    reached, go = held("end_all")
    saving = pool.submit(save, colleague, connection_id, client_id="other", void_grants=True)
    assert reached.wait(5)
    coming = pool.submit(come_back, editor, back)
    assert waits(coming)
    go.set()
    assert saving.result().status_code == 200 and result(coming.result()) == "settings_changed"
    assert grant(engine) is None


def test_of_two_clients_saved_at_the_same_time_one_is_refused(
    engine, pool, editor, colleague, returning, held
):
    connection_id, _ = returning
    reached, go = held("end_all")
    first = pool.submit(save, editor, connection_id, client_id="first")
    assert reached.wait(5)
    second = pool.submit(save, colleague, connection_id, client_id="second")
    assert waits(second)
    go.set()
    assert first.result().status_code == 200
    assert refusal(second.result())[:2] == (409, "SETTINGS_CHANGED")
    assert shown(editor, connection_id)["oauth"]["client_id"] == "first"


def test_a_connection_is_not_deleted_while_a_grant_is_stored(engine, pool, editor, returning, held):
    connection_id, back = returning
    reached, go = held("store")
    coming = pool.submit(come_back, editor, back)
    assert reached.wait(5)
    removal = pool.submit(references.remove, engine, SERVICE, "mcp", "m1")
    assert waits(removal)
    go.set()
    assert result(coming.result()) == "succeeded" and removal.result()[0] == [connection_id]
    assert [rows(engine, t) for t in db.metadata.tables.values()] == [0] * 5


def test_people_who_come_back_at_the_same_time_make_one_grant(engine, pool, editor, provider, returning):
    connection_id, back = returning
    ways = [back, *(sign_in(provider, leave(editor, connection_id)) for _ in range(9))]
    assert [result(answer) for answer in pool.map(lambda url: come_back(editor, url), ways)] == [
        "succeeded"
    ] * 10
    assert grant(engine).f_status == grants.ACTIVE


def test_a_grant_that_is_revoked_while_it_is_renewed_is_there_afterwards(
    engine, editor, provider, returning, monkeypatch
):
    connection_id, back = returning
    assert result(come_back(editor, back)) == "succeeded"
    again = sign_in(provider, leave(editor, connection_id))
    original = grants._account

    def revoked_meanwhile(id_token):
        # After the grant there is was looked for, and before it is written.
        assert grants.remove(engine, *grants.shared(connection_id))
        return original(id_token)

    monkeypatch.setattr(grants, "_account", revoked_meanwhile)
    assert result(come_back(editor, again)) == "succeeded"
    assert grant(engine).f_status == grants.ACTIVE


def test_two_processes_tell_once(engine, platform, user, provider, personal, replicas, notices, monkeypatch):
    """Twenty calls at the same time. None of them waits for bkn-notify."""
    answered, publish, tried = Event(), platform.publish, []

    def slowly(**body):
        tried.append(body["dedup_key"])
        assert answered.wait(10), "a call waited"
        return publish(**body)

    monkeypatch.setattr(platform, "publish", slowly)
    everybody = Barrier(20)

    def call(n):
        everybody.wait()
        return material(replicas[n % 2], personal, slot="release", headers=as_user("u-2"))

    with ThreadPoolExecutor(20) as pool:
        assert {answer.status_code for answer in pool.map(call, range(20))} == {409}
    answered.set()
    assert eventually(lambda: platform.notices) and len(set(tried)) == 1
    assert notices() == [("grant.missing", "u-2", True)]
    assert authorize(user("u-2"), provider, personal) == "succeeded"
    assert notices() == [("grant.missing", "u-2", False)]
    # One of the two may have written it down again meanwhile, but sees that it is solved.
    assert eventually(lambda: count(engine, db.connection_notice) == 0)


def eventually(met):
    for _ in range(100):
        if met():
            return True
        time.sleep(0.05)
    return False
