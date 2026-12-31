# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Connections: creating and changing them, and finding one for its user.

A connection belongs to one resource of one service. It exists as long as that resource refers to it.
"""

from __future__ import annotations

import logging
import uuid
from collections.abc import Collection, Sequence
from dataclasses import dataclass, field

from sqlalchemy import Connection, delete, insert, select, update
from sqlalchemy.engine import Engine, Row
from sqlalchemy.exc import IntegrityError

from . import db
from .auth_types import AUTH_TYPES, Item
from .crypto import KeyRing, env_aad
from .errors import IDEMPOTENCY_CONFLICT, REFERENCE_CONFLICT, REFERENCE_NOT_FOUND, RequestError
from .oauth.grants import SHARED
from .resource_types import RESOURCE_TYPES

log = logging.getLogger("bkn_connect")


@dataclass(frozen=True)
class Resource:
    """The user of a connection: one version (``slot``) of a resource of a service."""

    service: str
    type: str
    id: str
    slot: str


@dataclass(frozen=True)
class NewConnection:
    name: str
    address: str
    verify_tls: bool
    auth_type: str
    items: Sequence[Item] = field(repr=False)


def not_found() -> RequestError:
    # The same for a connection of another service: that it exists is not the caller's business.
    return RequestError(404, REFERENCE_NOT_FOUND, "This service has no such reference to the connection.")


def with_settings():
    """Connections with their settings, one row each. When and by whom: of the settings. The columns of
    a shared grant are ``shared_…``, without its tokens and all NULL when there is none."""
    con, env, grant = db.connection, db.connection_env, db.connection_grant
    joined = con.join(
        env, (env.c.f_connection_id == con.c.f_connection_id) & (env.c.f_env == db.PROD)
    ).outerjoin(
        grant,
        (grant.c.f_connection_id == con.c.f_connection_id)
        & (grant.c.f_env == db.PROD)
        & (grant.c.f_holder == SHARED),
    )
    shared = (c.label("shared_" + c.name.removeprefix("f_")) for c in grant.c if c.name != "f_secret")
    return select(*(c for c in con.c if c.name not in env.c), *env.c, *shared).select_from(joined)


def find(c: Connection, connection_id: str, service: str, resource: Resource | None = None) -> Row:
    """The connection, if ``service`` has a reference to it (from ``resource``, when given)."""
    ref = db.connection_ref
    mine = select(ref.c.f_connection_id).where(ref.c.f_env == db.PROD, ref.c.f_service == service)
    if resource:
        mine = mine.where(*_is(resource))
    con = db.connection.c.f_connection_id
    row = c.execute(with_settings().where(con == connection_id, con.in_(mine))).one_or_none()
    if row is None:
        raise not_found()
    return row


def by_id(engine: Engine, ids: Collection[str]) -> dict[str, Row]:
    """Those of the connections that exist."""
    if not ids:
        return {}
    with engine.connect() as c:
        rows = c.execute(with_settings().where(db.connection.c.f_connection_id.in_(ids)))
        return {row.f_connection_id: row for row in rows}


def lock(c: Connection, connection_id: str) -> Row | None:
    """Hold the connection until the transaction ends. None when it does not exist.

    To be the first statement: what the transaction reads afterwards is then what others committed
    before. Every change of the references goes through here, so that a connection is not deleted for
    want of references while one is being added.
    """
    con = db.connection
    return c.execute(select(con).where(con.c.f_connection_id == connection_id).with_for_update()).first()


def create(
    engine: Engine, keys: KeyRing, new: NewConnection, resource: Resource, idempotency_key: str, account: str
) -> tuple[Row, bool]:
    """The connection, and whether it is new.

    The connection and its first reference are written together. The same key again returns the same
    connection, whatever its credentials are now.
    """
    resource_type, auth_type = RESOURCE_TYPES[resource.type], AUTH_TYPES[new.auth_type]
    con = db.connection.c

    def insert_new(c: Connection) -> Row:
        connection_id, now = str(uuid.uuid4()), db.utcnow()
        changed = {"f_updated_by": account, "f_updated_at": now}
        settings = auth_type.new(new.items, resource_type, keys, env_aad(connection_id, db.PROD))
        c.execute(
            insert(db.connection).values(
                f_connection_id=connection_id,
                f_type=resource.type,
                f_name=new.name,
                f_auth_type=new.auth_type,
                f_idempotency_key=idempotency_key,
                f_created_by=account,
                f_created_at=now,
                **changed,
            )
        )
        c.execute(
            insert(db.connection_env).values(
                f_connection_id=connection_id,
                f_env=db.PROD,
                f_address=new.address,
                f_verify_tls=new.verify_tls,
                **settings,
                **changed,
            )
        )
        refer(c, connection_id, resource)
        return find(c, connection_id, resource.service)

    def reuse(c: Connection, connection_id: str) -> Row | None:
        if not lock(c, connection_id):
            return None
        try:
            row = find(c, connection_id, resource.service)
            refer(c, connection_id, resource)
        except RequestError:
            row = None
        if row is None or (row.f_address, row.f_auth_type) != (new.address, new.auth_type):
            raise RequestError(
                409, IDEMPOTENCY_CONFLICT, "This Idempotency-Key was used for another connection."
            )
        return row

    for retry in (True, True, False):
        with engine.connect() as c:
            existing = c.scalar(select(con.f_connection_id).where(con.f_idempotency_key == idempotency_key))
        row = existing and db.transaction(engine, lambda c, found=existing: reuse(c, found))
        if row:
            return row, False
        try:
            return db.transaction(engine, insert_new), True
        except IntegrityError:
            # Another request with this key was faster: the next round finds its connection.
            if not retry:
                raise


def refer(c: Connection, connection_id: str, resource: Resource) -> None:
    """Add a reference, or renew it: ``references.reconcile`` spares the young ones. Needs the lock."""
    ref = db.connection_ref
    others = select(ref.c.f_slot).where(
        ref.c.f_connection_id == connection_id,
        (ref.c.f_service != resource.service)
        | (ref.c.f_resource_type != resource.type)
        | (ref.c.f_resource_id != resource.id),
    )
    if c.execute(others.limit(1)).first():
        raise RequestError(409, REFERENCE_CONFLICT, "The connection belongs to another resource.")
    now = db.utcnow()
    this = update(ref).where(ref.c.f_connection_id == connection_id, *_is(resource))
    if not c.execute(this.values(f_created_at=now)).rowcount:
        c.execute(
            insert(ref).values(
                f_connection_id=connection_id,
                f_env=db.PROD,
                f_service=resource.service,
                f_resource_type=resource.type,
                f_resource_id=resource.id,
                f_slot=resource.slot,
                f_created_at=now,
            )
        )


def _is(resource: Resource) -> tuple:
    ref = db.connection_ref.c
    return (
        ref.f_env == db.PROD,
        ref.f_service == resource.service,
        ref.f_resource_type == resource.type,
        ref.f_resource_id == resource.id,
        ref.f_slot == resource.slot,
    )


def change(
    engine: Engine,
    keys: KeyRing,
    connection_id: str,
    service: str,
    account: str,
    *,
    name: str | None = None,
    verify_tls: bool | None = None,
    items: Sequence[Item] | None = None,
) -> tuple[Row, bool]:
    """Change what may change in place, and whether the credential did. The address and the way to
    authenticate may not: whoever changed the address would receive the credential meant for the old
    one."""
    con, env = db.connection, db.connection_env

    def work(c: Connection) -> tuple[Row, bool]:
        if not lock(c, connection_id):
            raise not_found()
        row = find(c, connection_id, service)
        settings = {}
        if items is not None:
            settings = AUTH_TYPES[row.f_auth_type].replaced(row, items, RESOURCE_TYPES[row.f_type], keys)
        replaced = bool(settings)
        if verify_tls is not None and verify_tls != row.f_verify_tls:
            settings["f_verify_tls"] = verify_tls
        changed = {"f_updated_by": account, "f_updated_at": db.utcnow()}
        if settings:
            this = (env.c.f_connection_id == connection_id, env.c.f_env == db.PROD)
            c.execute(update(env).where(*this).values(**settings, **changed))
        if settings or name not in (None, row.f_name):
            this = con.c.f_connection_id == connection_id
            c.execute(update(con).where(this).values(f_name=name or row.f_name, **changed))
        return find(c, connection_id, service), replaced

    return db.transaction(engine, work)


def delete_unused(c: Connection, connection_id: str) -> bool:
    """Delete the connection with its credentials when nothing refers to it. Needs the lock."""
    ref = db.connection_ref.c
    if c.execute(select(ref.f_slot).where(ref.f_connection_id == connection_id).limit(1)).first():
        return False
    for table in (db.connection_notice, db.connection_grant, db.connection_env, db.connection):
        c.execute(delete(table).where(table.c.f_connection_id == connection_id))
    return True
