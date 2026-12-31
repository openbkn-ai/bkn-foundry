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
from .auth_types import AUTH_TYPES
from .oauth.grants import holder_of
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

    def may_authorize(self, user: str) -> bool:
        """Whether ``user`` may sign in to the other side. For themselves, all users may, once others
        than its editors use the resource: they need not even be allowed to see it, as those who come
        by way of a knowledge network."""
        public = RESOURCE_TYPES[self.row.f_type].public_slots
        for_themselves = AUTH_TYPES[self.row.f_auth_type].holder(user) == holder_of(user)
        return MODIFY in self.operations or (
            for_themselves and any(reference.f_slot in public for reference in self.references)
        )


def connections(
    engine: Engine, peers: Peers, user: str, connection_id: str | None = None
) -> list[Connection]:
    """All connections, or the one. When bkn-safe cannot be asked, there is no answer at all: a list
    with some of them left out would look complete."""
    found: dict[str, list[Row]] = {}
    for row in references.listed(engine, connection_id=connection_id):
        found.setdefault(row.f_connection_id, []).append(row)
    # The references of a connection are all of the same resource: ``connections.refer`` sees to it.
    used_by = {
        connection: (rows[0].f_resource_type, rows[0].f_resource_id) for connection, rows in found.items()
    }
    visible = _allowed(peers, user, VIEW, set(used_by.values()))
    changeable = _allowed(peers, user, MODIFY, visible)
    return [
        Connection(
            rows[0],
            rows,
            [
                operation
                for operation, resources in ((VIEW, visible), (MODIFY, changeable))
                if used_by[connection] in resources
            ],
        )
        for connection, rows in found.items()
    ]


def _allowed(
    peers: Peers, user: str, operation: str, resources: set[tuple[str, str]]
) -> set[tuple[str, str]]:
    allowed = set()
    for resource_type in {resource_type for resource_type, _ in resources}:
        kind = RESOURCE_TYPES[resource_type]
        in_safe = {VIEW: kind.view, MODIFY: kind.modify}[operation]
        ids = [resource_id for of, resource_id in resources if of == resource_type]
        allowed |= {(resource_type, i) for i in peers.allowed(user, in_safe, kind.safe_type, ids)}
    return allowed
