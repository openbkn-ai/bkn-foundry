# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Who calls the public API: the user whose sign-in the request carries.

The token is checked on every request and not remembered, so that a sign-out counts at once.
"""

from __future__ import annotations

from typing import Annotated

from fastapi import Depends, Request

from .errors import UNAUTHORIZED, RequestError

# An AppKey and the credential of a background run. What is done here takes a person at a browser.
_NOT_A_SIGN_IN = ("bak_", "bex_")


def signed_in_user(request: Request) -> str:
    """The user's id."""
    scheme, _, token = request.headers.get("authorization", "").partition(" ")
    token = token.strip()
    if scheme.lower() != "bearer" or not token or token.startswith(_NOT_A_SIGN_IN):
        raise _refused()
    found = request.app.state.peers.introspect(token)
    user = found.get("sub")
    # The token of an application is issued to itself.
    if found.get("active") is not True or not isinstance(user, str) or not user:
        raise _refused()
    if user == found.get("client_id"):
        raise _refused()
    return user


def _refused() -> RequestError:
    return RequestError(401, UNAUTHORIZED, "A user's sign-in token is required.")


User = Annotated[str, Depends(signed_in_user)]
