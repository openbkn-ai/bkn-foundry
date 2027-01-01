# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""References: which resources use a connection. The last one removed takes the connection along."""

from __future__ import annotations

import logging
from collections.abc import Collection
from datetime import datetime, timedelta

from sqlalchemy import Connection, delete, select
from sqlalchemy.engine import Engine, Row

from . import connections, db
from .connections import Resource
from .errors import RequestError, reference_not_found

log = logging.getLogger("bkn_connect")

# A service registers a reference before it commits its own change. An unreported reference younger
# than this may belong to a change that is under way.
UNREPORTED_AGE = timedelta(minutes=10)


def add(engine: Engine, connection_id: str, resource: Resource) -> None:
    def work(c: Connection) -> None:
        if not connections.lock(c, connection_id):
            raise reference_not_found()
        connections.find(c, connection_id, resource.service)
        connections.refer(c, connection_id, resource)

    db.transaction(engine, work)


def remove(
    engine: Engine,
    service: str,
    resource_type: str,
    resource_id: str,
    *,
    slot: str | None = None,
    connection_id: str | None = None,
    created_before: datetime | None = None,
) -> tuple[list[str], list[Row]]:
    """The connections that lost references, and those of them that were deleted with the last one. That
    there is none to remove is not an error."""
    ref = db.connection_ref
    chosen = [
        ref.c.f_env == db.PROD,
        ref.c.f_service == service,
        ref.c.f_resource_type == resource_type,
        ref.c.f_resource_id == resource_id,
    ]
    if slot is not None:
        chosen.append(ref.c.f_slot == slot)
    if connection_id is not None:
        chosen.append(ref.c.f_connection_id == connection_id)
    if created_before is not None:
        chosen.append(ref.c.f_created_at < created_before)
    with engine.connect() as c:
        ids = c.scalars(select(ref.c.f_connection_id).where(*chosen).distinct()).all()

    def work(c: Connection, found: str) -> tuple[int, Row | None]:
        connection = connections.lock(c, found)
        if not connection:
            return 0, None
        count = c.execute(delete(ref).where(ref.c.f_connection_id == found, *chosen)).rowcount
        return count, connection if count and connections.delete_unused(c, found) else None

    lost, deleted = [], []
    for found in ids:
        count, connection = db.transaction(engine, lambda c, found=found: work(c, found))
        if count:
            lost.append(found)
        if connection:
            deleted.append(connection)
            log.info("connection %s deleted: nothing refers to it any more", found)
    return lost, deleted


def reconcile(
    engine: Engine, service: str, reported: Collection[tuple[str, Resource]]
) -> tuple[int, list[str], list[tuple[str, Resource]], list[Row]]:
    """Make the references of ``service`` those it reports. How many were added, the connection of each
    one removed, the reported ones that cannot be added (the connection is gone, or not this
    resource's), and the connections deleted with the removed ones."""
    ref = db.connection_ref.c
    # Taken first, so that a reference added from here on is not older.
    before = db.utcnow() - UNREPORTED_AGE
    with engine.connect() as c:
        rows = c.execute(select(ref).where(ref.f_env == db.PROD, ref.f_service == service)).all()
    existing = {
        (r.f_connection_id, Resource(service, r.f_resource_type, r.f_resource_id, r.f_slot)): r.f_created_at
        for r in rows
    }
    wanted = dict.fromkeys(reported)
    added, removed, refused, deleted = 0, [], [], []
    for connection_id, resource in wanted:
        if (connection_id, resource) in existing:
            continue
        try:
            add(engine, connection_id, resource)
            added += 1
        except RequestError:
            refused.append((connection_id, resource))
    for (connection_id, resource), created_at in existing.items():
        if (connection_id, resource) in wanted or created_at >= before:
            continue
        lost, gone = remove(
            engine,
            service,
            resource.type,
            resource.id,
            slot=resource.slot,
            connection_id=connection_id,
            created_before=before,
        )
        removed += lost
        deleted += gone
    return added, removed, refused, deleted


def listed(
    engine: Engine,
    *,
    service: str | None = None,
    resource_type: str | None = None,
    ids: Collection[str] = (),
    connection_id: str | None = None,
) -> list[Row]:
    """The references, each with its connection."""
    ref = db.connection_ref.c
    connection = connections.with_settings().subquery()
    query = (
        select(ref.f_service, ref.f_resource_type, ref.f_resource_id, ref.f_slot, connection)
        .join(connection, connection.c.f_connection_id == ref.f_connection_id)
        .where(ref.f_env == db.PROD)
        .order_by(ref.f_resource_type, ref.f_resource_id, ref.f_slot, ref.f_connection_id)
    )
    if service is not None:
        query = query.where(ref.f_service == service)
    if connection_id is not None:
        query = query.where(ref.f_connection_id == connection_id)
    if resource_type is not None:
        query = query.where(ref.f_resource_type == resource_type)
    if ids:
        query = query.where(ref.f_resource_id.in_(ids))
    with engine.connect() as c:
        return list(c.execute(query))
