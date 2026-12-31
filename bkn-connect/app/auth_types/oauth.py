# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""OAuth: one account that all callers share, or each caller's own.

``f_oauth`` and ``f_secret`` hold the platform's client at the authorization server; the tokens are in
``t_connection_grant``. Handing them out is still to come.
"""

from __future__ import annotations

from collections.abc import Sequence
from datetime import UTC, datetime
from typing import Any

from sqlalchemy.engine import Engine, Row

from .. import db, state
from ..crypto import KeyRing
from ..errors import NOT_IMPLEMENTED, RequestError, invalid_parameter
from ..oauth import client, grants
from ..resource_types import ResourceType
from ..state import State
from .base import Item, Material


class OAuth:
    def __init__(self, shared: bool):
        self._shared = shared

    def new(
        self, items: Sequence[Item], resource_type: ResourceType, keys: KeyRing, aad: str
    ) -> dict[str, Any]:
        _no_items(items)
        return {"f_generation": 0}

    def replaced(
        self, row: Row, items: Sequence[Item], resource_type: ResourceType, keys: KeyRing
    ) -> dict[str, Any]:
        _no_items(items)
        return {}

    def holder(self, user: str) -> str | None:
        return grants.SHARED if self._shared else grants.holder_of(user)

    def state(self, row: Row, keys: KeyRing) -> State:
        if not row.f_oauth:
            return state.incomplete(state.CLIENT_MISSING)
        if row.f_secret and row.f_key_id not in keys:
            return state.invalid(state.KEY_MISSING)
        if row.f_rejected_at:
            return state.invalid(state.CLIENT_REJECTED)
        if self._shared and (problem := _grant_problem(row, keys)):
            return problem
        if row.f_test_error:
            return state.incomplete(state.TEST_FAILED)
        return state.READY if row.f_tested_at else state.incomplete(state.NOT_TESTED)

    def shown(self, row: Row) -> dict[str, Any]:
        this = client.of(row)
        if this is None:
            return {}
        expires = this.secret_expires_at and datetime.fromtimestamp(this.secret_expires_at, UTC)
        return {
            "oauth": {
                "authorization_server": this.issuer,
                "registration": this.registration,
                "client_id": this.client_id,
                "has_secret": row.f_secret is not None,
                "secret_expire_time": db.time_text(expires),
                "scopes": this.scopes,
                "redirect_uri": this.redirect_uri,
            }
        }

    def material(self, engine: Engine, keys: KeyRing, row: Row) -> Material:
        raise _to_come()

    def rejected(self, engine: Engine, keys: KeyRing, row: Row, generation: int, status: int) -> None:
        raise _to_come()

    def tested(self, engine: Engine, row: Row, generation: int, error: str | None) -> bool:
        raise _to_come()


def _grant_problem(row: Row, keys: KeyRing) -> State | None:
    if row.shared_status is None:
        return state.incomplete(state.UNAUTHORIZED)
    if row.shared_status != grants.ACTIVE:
        return state.invalid(state.GRANT_EXPIRED)
    if row.shared_key_id not in keys:
        return state.invalid(state.KEY_MISSING)
    return state.invalid(state.SCOPE_INSUFFICIENT) if row.shared_needed_scopes else None


def _no_items(items: Sequence[Item]) -> None:
    if items:
        raise invalid_parameter("static_items", "not_used")


def _to_come() -> RequestError:
    return RequestError(501, NOT_IMPLEMENTED, "Tokens are not handed out yet.")
