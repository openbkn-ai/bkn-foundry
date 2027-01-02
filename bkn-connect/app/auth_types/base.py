# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What a way to authenticate has to provide. Nothing outside this package asks which one it is.

``row`` is a connection with its settings, as ``connections.find`` returns it.
"""

from __future__ import annotations

from collections.abc import Callable, Sequence
from dataclasses import dataclass, field
from datetime import datetime
from typing import Any, Protocol

from sqlalchemy.engine import Engine, Row

from ..caller import Caller
from ..config import Settings
from ..crypto import KeyRing
from ..errors import CREDENTIAL_INVALID, RequestError
from ..outbound import Outbound
from ..resource_types import ResourceType
from ..state import State

# The credential was accepted, but not for what was to be done with it. Not a state of the connection.
FORBIDDEN = "forbidden"


@dataclass(frozen=True)
class Item:
    """A fixed header or query parameter. Without ``value``: the one that is stored, if any."""

    place: str  # header or query
    name: str
    value: str | None = field(default=None, repr=False)


@dataclass(frozen=True)
class Material:
    """What the calling service adds to its request, for one call."""

    generation: int
    headers: dict[str, str] = field(default_factory=dict, repr=False)
    query: dict[str, str] = field(default_factory=dict, repr=False)
    expires_at: datetime | None = None


@dataclass(frozen=True)
class Call:
    """A call of the external system that needs a credential, and what it takes to get one."""

    row: Row
    caller: Caller
    engine: Engine
    settings: Settings = field(repr=False)
    http: Outbound = field(repr=False)
    # To be called with a holder before the call fails for one of their ``AuthType.problems``.
    tell: Callable[[str], None]
    # To be called when one of the problems may be solved.
    settle: Callable[[], None]


@dataclass(frozen=True)
class Problem:
    """Why calls fail, when somebody can do something about it."""

    kind: str  # one of ``locale.notices.TITLES``
    # The same as long as the problem is. Once solved and there again, it is another one; only not for
    # users who have signed in and revoked that, as they know.
    key: str
    # The first one whose account is enabled is told.
    recipients: tuple[str, ...]
    page: str  # in Studio, where it can be solved


def for_administrator(kind: str, key: str, row: Row, account: str) -> Problem:
    """For ``account``, or else for whoever has created the connection."""
    return Problem(kind, key, (account, row.f_created_by), f"/data-connect?connection={row.f_connection_id}")


def of_settings(kind: str, row: Row) -> Problem:
    """What the one who last changed the settings has entered is rejected."""
    key = f"setting:{row.f_connection_id}:{row.f_rejected_at:%Y%m%d%H%M%S%f}"
    return for_administrator(kind, key, row, row.f_updated_by)


def unusable(reason: str) -> RequestError:
    """An administrator has to act."""
    return RequestError(409, CREDENTIAL_INVALID, "The credential cannot be used.", reason=reason)


class AuthType(Protocol):
    def new(
        self, items: Sequence[Item], resource_type: ResourceType, keys: KeyRing, aad: str
    ) -> dict[str, Any]:
        """The columns of ``t_connection_env`` for a new connection."""

    def replaced(
        self, row: Row, items: Sequence[Item], resource_type: ResourceType, keys: KeyRing
    ) -> dict[str, Any]:
        """The columns that change when ``items`` replace the stored ones; none when nothing does."""

    def holder(self, user: str) -> str | None:
        """Whose grant ``user`` makes by signing in to the other side. None: there is nothing to sign
        in to."""

    def state(self, row: Row, keys: KeyRing) -> State: ...

    def shown(self, row: Row) -> dict[str, Any]:
        """What the users of the connection see of it, besides the state. No secret."""

    def material(self, call: Call) -> Material: ...

    def renewed(self, call: Call, generation: int, status: int, challenge: str) -> Material:
        """The external system answered 401 or 403 to ``generation``, with ``challenge`` as its
        ``WWW-Authenticate``. Returns a newer credential for one more try, or raises."""

    def tested(self, engine: Engine, row: Row, generation: int, error: str | None) -> bool:
        """Keep the result of a test. False when it was of an old generation."""

    def problems(self, engine: Engine, row: Row, holder: str) -> list[Problem]:
        """What is wrong now for the calls that depend on ``holder``, the most important first. Only
        what somebody has to do something about who may not know."""
