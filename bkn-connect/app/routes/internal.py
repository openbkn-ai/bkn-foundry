# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The internal API, ``/api/bkn-connect/in/v1``. The gateway does not route it.

Every request names the calling service and proves it with that service's key.
"""

from __future__ import annotations

import hmac
from typing import Annotated

from fastapi import APIRouter, Depends, Header, Request

from ..errors import UNAUTHORIZED, RequestError

PREFIX = "/api/bkn-connect/in/v1"


def calling_service(
    request: Request,
    x_service_id: Annotated[str, Header()] = "",
    x_service_key: Annotated[str, Header()] = "",
) -> str:
    """The id of the calling service."""
    given = x_service_key.encode("utf-8")
    known = False
    for key in request.app.state.settings.service_keys.get(x_service_id, ()):
        # Compare with every key, in constant time, and do not stop at a match.
        known |= hmac.compare_digest(given, key.encode("utf-8"))
    if not known:
        raise RequestError(401, UNAUTHORIZED, "The calling service is unknown or its key is wrong.")
    return x_service_id


CallingService = Annotated[str, Depends(calling_service)]


def router() -> APIRouter:
    return APIRouter(prefix=PREFIX, dependencies=[Depends(calling_service)])
