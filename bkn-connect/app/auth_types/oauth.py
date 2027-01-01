# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""OAuth: one account that all callers share, or each caller's own.

``f_oauth`` and ``f_secret`` hold the platform's client at the authorization server; the tokens are in
``t_connection_grant``.
"""

from __future__ import annotations

from collections.abc import Sequence
from datetime import UTC, datetime
from typing import Any

from sqlalchemy import update
from sqlalchemy.engine import Engine, Row

from .. import db, state
from ..crypto import KeyMissing, KeyRing
from ..errors import AUTHORIZATION_REQUIRED, IDP_UNREACHABLE, RequestError, invalid_parameter
from ..oauth import client, grants, tokens
from ..oauth.challenge import bearer
from ..oauth.discovery import scopes_in
from ..resource_types import ResourceType
from ..state import State
from .base import FORBIDDEN, Call, Item, Material, Problem, for_administrator, of_settings, unusable

# The page in Studio where users sign in for themselves.
SIGN_IN = "/connections/authorize"
# What it means for all when the shared account has to sign in.
_SHARED = {
    tokens.NEVER: state.UNAUTHORIZED,
    tokens.EXPIRED: state.GRANT_EXPIRED,
    tokens.SCOPE: state.SCOPE_INSUFFICIENT,
}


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

    def material(self, call: Call) -> Material:
        return self._material(call, None)

    def renewed(self, call: Call, generation: int, status: int, challenge: str) -> Material:
        if status == 401:
            return self._material(call, generation)
        grant = grants.find(call.engine, call.row.f_connection_id, self._holder(call))
        if grant is None or (grant.f_status, grant.f_generation) != (grants.ACTIVE, generation):
            return self._material(call, None)
        # The token itself was accepted, and goes on being used for what it is allowed to do.
        asked = bearer([challenge])
        missing = set(scopes_in(asked.get("scope"))) - set(grants.scopes_of(grant.f_scopes))
        if asked.get("error") != "insufficient_scope" or not missing:
            # Signing in again would change nothing.
            raise unusable(FORBIDDEN)
        grants.ask_for(call.engine, grant, sorted(missing))
        raise self._unauthorized(call, tokens.SCOPE)

    def tested(self, engine: Engine, row: Row, generation: int, error: str | None) -> bool:
        if not grants.is_current(engine, row.f_connection_id, generation):
            return False
        env = db.connection_env
        this = (env.c.f_connection_id == row.f_connection_id, env.c.f_env == row.f_env)
        # ``row`` was read before the grant: if its client is another one now, so is the generation.
        change = update(env).where(*this, env.c.f_generation == row.f_generation)
        with engine.begin() as c:
            hit = c.execute(change.values(f_tested_at=db.utcnow(), f_test_error=error))
        return bool(hit.rowcount)

    def problems(self, engine: Engine, row: Row, holder: str) -> list[Problem]:
        connection_id, user = row.f_connection_id, grants.user_of(holder)
        grant = grants.find(engine, connection_id, holder)
        sign_in = f"{SIGN_IN}/{connection_id}"
        found = []
        if row.f_rejected_at and user is None:
            found.append(of_settings("client.rejected", row))
        if grant is None:
            # That nobody has signed in for all is what an administrator has wanted.
            if user is not None:
                found.append(Problem("grant.missing", f"never:{connection_id}:{user}", (user,), sign_in))
            return found
        expired = grant.f_status != grants.ACTIVE
        if expired or grant.f_needed_scopes:
            # Not the generation, which is another one after every renewal.
            key = f"grant:{grant.f_grant_id}:{grant.f_authorized_at:%Y%m%d%H%M%S%f}"
            if user is None:
                found.append(for_administrator("shared_grant.expired", key, row, grant.f_authorized_by))
            else:
                kind = "grant.expired" if expired else "grant.insufficient"
                found.append(Problem(kind, key, (user,), sign_in))
        return found

    def _holder(self, call: Call) -> str:
        return grants.SHARED if self._shared else grants.holder_of(call.caller.user)

    def _material(self, call: Call, rejected: int | None) -> Material:
        if not call.row.f_oauth:
            raise unusable(state.CLIENT_MISSING)
        holder = self._holder(call)
        try:
            token = tokens.access_token(call.settings, call.engine, call.http, call.row, holder, rejected)
        except KeyMissing:
            raise unusable(state.KEY_MISSING) from None
        except tokens.Unauthorized as exc:
            raise self._unauthorized(call, exc.situation) from None
        except client.TokenError as exc:
            if exc.reason == state.CLIENT_REJECTED:
                call.tell(grants.SHARED)
                raise unusable(state.CLIENT_REJECTED) from None
            message = "The authorization server did not renew the token."
            raise RequestError(502, IDP_UNREACHABLE, message, reason=exc.reason) from None
        if call.row.f_rejected_at:
            # To renew the token, the client was accepted again.
            call.settle()
        return Material(
            token.generation, {"Authorization": f"Bearer {token.value}"}, expires_at=token.expires_at
        )

    def _unauthorized(self, call: Call, situation: str) -> RequestError:
        call.tell(self._holder(call))
        if self._shared:
            return unusable(_SHARED[situation])
        studio = call.settings.studio_url
        return RequestError(
            409,
            AUTHORIZATION_REQUIRED,
            "The user has to sign in to the external system.",
            situation=situation,
            authorize_url=studio and f"{studio}{SIGN_IN}/{call.row.f_connection_id}",
        )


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
