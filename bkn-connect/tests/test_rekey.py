# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

from sqlalchemy import insert, select, update

from app import connections, crypto, db, material
from app.rekey import rekey

from .conftest import ADDRESS, VALUE, new_connection, resource


def ring(*entries):
    return crypto.KeyRing(",".join(entries))


def store(engine, keys, *names):
    made = [connections.create(engine, keys, new_connection(), resource(name), name, "u1") for name in names]
    return [connection.f_connection_id for connection, _ in made]


def add_grant(engine, keys, connection_id):
    kid, secret = keys.encrypt({"access": VALUE}, crypto.grant_aad(connection_id, "prod", "user:u1"))
    now = db.utcnow()
    grant = {
        "f_grant_id": "g1", "f_connection_id": connection_id, "f_holder": "user:u1", "f_status": "active",
        "f_generation": 3, "f_secret": secret, "f_key_id": kid, "f_authorized_by": "u1",
        "f_authorized_at": now,
    }  # fmt: skip
    with engine.begin() as c:
        c.execute(insert(db.connection_grant).values(grant))


def test_every_credential_is_encrypted_with_the_first_key(engine):
    old, new = crypto.new_key_entry(), crypto.new_key_entry()
    m1, _ = store(engine, ring(old), "m1", "m2")
    add_grant(engine, ring(old), m1)
    waiting = new_connection(value=None)
    connections.create(engine, ring(old), waiting, resource("m3"), "m3", "u1")
    store(engine, ring(new, old), "m4")

    assert rekey(engine, ring(new, old)) == (3, {})
    assert rekey(engine, ring(new, old)) == (0, {})
    issued = material.issue(engine, ring(new), m1, resource("m1"), ADDRESS)
    assert (issued.generation, issued.headers) == (1, {"Authorization": VALUE})
    with engine.connect() as c:
        grant = c.execute(select(db.connection_grant)).one()
    aad = crypto.grant_aad(m1, "prod", "user:u1")
    assert ring(new).decrypt(grant.f_key_id, grant.f_secret, aad) == {"access": VALUE}
    assert grant.f_generation == 3


def test_what_cannot_be_read_is_left_and_counted(engine, caplog):
    lost, old, new = (crypto.new_key_entry() for _ in range(3))
    store(engine, ring(lost), "m1")
    m2, m3 = store(engine, ring(old), "m2", "m3")
    with engine.begin() as c:
        env = db.connection_env.c
        copied = c.scalar(select(env.f_secret).where(env.f_connection_id == m2))
        c.execute(update(db.connection_env).where(env.f_connection_id == m3).values(f_secret=copied))
        before = c.execute(select(db.connection_env).where(env.f_connection_id != m2)).all()

    assert rekey(engine, ring(new, old)) == (1, {lost[:8]: 1, old[:8]: 1})
    with engine.connect() as c:
        assert c.execute(select(db.connection_env).where(env.f_connection_id != m2)).all() == before
    assert f"connection {m3} in t_connection_env is left as it is" in caplog.text
