# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Handing out the credential for one call, and what the other side said about it."""

from __future__ import annotations

from sqlalchemy.engine import Engine, Row

from . import connections
from .auth_types import AUTH_TYPES, Call, Material
from .connections import Resource
from .errors import TARGET_NOT_ALLOWED, RequestError
from .resource_types import RESOURCE_TYPES


def find(engine: Engine, connection_id: str, resource: Resource, target: str) -> Row:
    """The connection of ``resource``, if its credential may be sent to ``target``."""
    with engine.connect() as c:
        row = connections.find(c, connection_id, resource.service, resource)
    if not RESOURCE_TYPES[row.f_type].allows(target, row.f_address):
        raise RequestError(403, TARGET_NOT_ALLOWED, "The target is not the address of the connection.")
    return row


def issue(call: Call) -> Material:
    return AUTH_TYPES[call.row.f_auth_type].material(call)


def reject(call: Call, generation: int, status: int, challenge: str) -> Material:
    """``generation`` was answered with 401 or 403. Returns a newer credential for one more try, if
    there is one; otherwise raises."""
    return AUTH_TYPES[call.row.f_auth_type].renewed(call, generation, status, challenge)


def record_test(engine: Engine, connection_id: str, service: str, generation: int, error: str | None) -> bool:
    with engine.connect() as c:
        row = connections.find(c, connection_id, service)
    return AUTH_TYPES[row.f_auth_type].tested(engine, row, generation, error)
