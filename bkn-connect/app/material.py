# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Handing out the credential for one call, and what the other side said about it."""

from __future__ import annotations

from sqlalchemy.engine import Engine, Row

from . import connections
from .auth_types import AUTH_TYPES, Material
from .connections import Resource
from .crypto import KeyRing
from .errors import TARGET_NOT_ALLOWED, RequestError
from .resource_types import RESOURCE_TYPES


def issue(engine: Engine, keys: KeyRing, connection_id: str, resource: Resource, target: str) -> Material:
    row = _find(engine, connection_id, resource, target)
    return AUTH_TYPES[row.f_auth_type].material(engine, keys, row)


def reject(
    engine: Engine,
    keys: KeyRing,
    connection_id: str,
    resource: Resource,
    target: str,
    generation: int,
    status: int,
) -> Material:
    """``generation`` was answered with 401 or 403. Returns a newer credential for one more try, if
    there is one; otherwise raises."""
    row = _find(engine, connection_id, resource, target)
    if row.f_generation == generation:
        AUTH_TYPES[row.f_auth_type].rejected(engine, keys, row, generation, status)
        # It was replaced in the meantime.
        row = _find(engine, connection_id, resource, target)
    return AUTH_TYPES[row.f_auth_type].material(engine, keys, row)


def record_test(engine: Engine, connection_id: str, service: str, generation: int, error: str | None) -> bool:
    with engine.connect() as c:
        row = connections.find(c, connection_id, service)
    return AUTH_TYPES[row.f_auth_type].tested(engine, row, generation, error)


def _find(engine: Engine, connection_id: str, resource: Resource, target: str) -> Row:
    with engine.connect() as c:
        row = connections.find(c, connection_id, resource.service, resource)
    if not RESOURCE_TYPES[row.f_type].allows(target, row.f_address):
        raise RequestError(403, TARGET_NOT_ALLOWED, "The target is not the address of the connection.")
    return row
