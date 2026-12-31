# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What a user may do with a connection: what they may do with the resource that uses it.

The resource is the one on record, never one named in the request.
"""

from __future__ import annotations

from dataclasses import dataclass

from sqlalchemy.engine import Engine, Row

from . import references
from .peers import Peers
from .resource_types import RESOURCE_TYPES

VIEW = "view"
MODIFY = "modify"


@dataclass(frozen=True)
class Connection:
    """A connection and what one user may do with it."""

    row: Row  # with its settings
    references: list[Row]
    operations: list[str]

    @property
    def service(self) -> str:
        return self.references[0].f_service


def connections(
    engine: Engine, peers: Peers, user: str, connection_id: str | None = None
) -> list[Connection]:
    """All connections, or the one. When bkn-safe cannot be asked, there is no answer at all: a list
    with some of them left out would look complete."""
    found: dict[str, list[Row]] = {}
    for row in references.listed(engine, connection_id=connection_id):
        found.setdefault(row.f_connection_id, []).append(row)
    # The references of a connection are all of the same resource: ``connections.refer`` sees to it.
    asked = {connection: _in_safe(rows[0]) for connection, rows in found.items()}
    granted = peers.operations(user, list(dict.fromkeys(asked.values())))
    return [
        Connection(rows[0], rows, _operations(rows[0], granted.get(asked[connection], frozenset())))
        for connection, rows in found.items()
    ]


def _in_safe(reference: Row) -> tuple[str, str]:
    return RESOURCE_TYPES[reference.f_resource_type].safe_type, reference.f_resource_id


def _operations(reference: Row, granted: frozenset[str]) -> list[str]:
    kind = RESOURCE_TYPES[reference.f_resource_type]
    if kind.view not in granted:
        return []
    return [VIEW, MODIFY] if kind.modify in granted else [VIEW]
