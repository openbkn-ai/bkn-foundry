# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Who calls: the user whose token the request carries.

A token is checked on every request and not remembered, so that a sign-out counts at once.
"""

from __future__ import annotations

from functools import cached_property
from typing import Annotated, Any

from fastapi import Depends, Request

from .errors import IDENTITY_MISSING, UNAUTHORIZED, RequestError
from .peers import Peers

APP_KEY = "bak_"
EXECUTION = "bex_"  # a background run, for the user who has ordered it


def signed_in_user(request: Request) -> str:
    """The id of the user of the public API. An AppKey and the credential of a background run are not
    accepted: what is done there takes a person at a browser."""
    token = _bearer(request)
    if token and not token.startswith((APP_KEY, EXECUTION)):
        if user := _person(request.app.state.peers.introspect(token)):
            return user
    raise RequestError(401, UNAUTHORIZED, "A user's sign-in token is required.")


User = Annotated[str, Depends(signed_in_user)]


class Caller:
    """For whom a service of the platform makes a call. That service passes the user's token on: an
    account id alone proves nothing. The token is looked at only when the user matters."""

    def __init__(self, peers: Peers, token: str | None, kn_id: str | None):
        self._peers = peers
        self._token = token
        self._kn_id = kn_id

    @cached_property
    def user(self) -> str:
        user = self._token and _person(self._introspected(self._token))
        # Tokens can outlive the account.
        if not user or not self._peers.enabled([user]).get(user):
            raise RequestError(
                409, IDENTITY_MISSING, "The call does not come from a user who can be verified."
            )
        return user

    def _introspected(self, token: str) -> dict[str, Any]:
        if token.startswith(APP_KEY):
            return self._peers.introspect_key(token)
        if token.startswith(EXECUTION):
            found = self._peers.introspect_execution(token)
            # It is good for one knowledge network.
            return found if self._kn_id and found.get("kn_id") == self._kn_id else {}
        return self._peers.introspect(token)


def caller_of(request: Request, kn_id: str | None) -> Caller:
    return Caller(request.app.state.peers, _bearer(request), kn_id)


def _bearer(request: Request) -> str | None:
    scheme, _, token = request.headers.get("authorization", "").partition(" ")
    return token.strip() or None if scheme.lower() == "bearer" else None


def _person(found: dict[str, Any]) -> str | None:
    """The user a token was issued to."""
    user = found.get("sub")
    if found.get("active") is not True or not isinstance(user, str) or not user:
        return None
    # The token of an application is issued to itself, and it can have AppKeys.
    return None if user == found.get("client_id") or found.get("account_type") == "app" else user
