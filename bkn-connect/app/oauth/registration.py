# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Making the platform known to an authorization server, in one of three ways.

``manual``: an administrator has registered it there and enters the client id. ``cimd``: the client id
is the address of a document on the platform, which the server reads. ``dynamic``: the platform
registers itself (RFC 7591); no longer recommended, but some servers offer nothing else.
"""

from __future__ import annotations

import re
from dataclasses import dataclass, field
from typing import Any
from urllib.parse import urlsplit

from ..config import Settings
from ..errors import REGISTRATION_FAILED, RequestError
from ..outbound import Outbound, OutboundError
from .discovery import AuthorizationServer

PREFIX = "/api/bkn-connect/v1/oauth"
CLIENT_NAME = "OpenBKN"

MANUAL, CIMD, DYNAMIC = "manual", "cimd", "dynamic"
BASIC, POST, NONE = "client_secret_basic", "client_secret_post", "none"

_ERROR_CODE = re.compile(r"[a-z][a-z0-9_]{0,63}")


@dataclass(frozen=True)
class Registered:
    client_id: str
    secret: str | None = field(default=None, repr=False)
    token_auth: str = NONE
    secret_expires_at: int | None = None


def redirect_uri(settings: Settings) -> str:
    return f"{settings.public_url}{PREFIX}/callback"


def document_uri(settings: Settings) -> str:
    return f"{settings.public_url}{PREFIX}/client-metadata.json"


def available(server: AuthorizationServer, settings: Settings) -> list[str]:
    """In the order of preference."""
    found = [MANUAL]
    if server.reads_client_documents and settings.client_metadata_document:
        found.append(CIMD)
    if server.registration_endpoint:
        found.append(DYNAMIC)
    return found


def token_auth(server: AuthorizationServer) -> str:
    """How a client with a secret proves who it is. A server that does not say accepts the first."""
    offered = server.token_auth_methods or (BASIC,)
    return POST if POST in offered and BASIC not in offered else BASIC


def metadata(settings: Settings) -> dict[str, Any]:
    """The platform as a client."""
    back = redirect_uri(settings)
    local = urlsplit(back).hostname in ("localhost", "127.0.0.1", "::1")
    return {
        "client_name": CLIENT_NAME,
        "redirect_uris": [back],
        "grant_types": ["authorization_code", "refresh_token"],
        "response_types": ["code"],
        # A server may refuse an address on this machine for a web application.
        "application_type": "native" if local else "web",
    }


def document(settings: Settings) -> dict[str, Any]:
    return {
        "client_id": document_uri(settings),
        **metadata(settings),
        "token_endpoint_auth_method": NONE,
    }


def register(
    client: Outbound, server: AuthorizationServer, settings: Settings, scopes: list[str], verify: bool
) -> Registered:
    offered = server.token_auth_methods
    public = bool(offered) and NONE in offered and not {BASIC, POST} & set(offered)
    wish = {**metadata(settings), "token_endpoint_auth_method": NONE if public else token_auth(server)}
    if scopes:
        wish["scope"] = " ".join(scopes)
    headers = {"Accept": "application/json"}
    try:
        answer = client.send("POST", server.registration_endpoint, verify=verify, headers=headers, json=wish)
    except OutboundError as exc:
        raise _failed(exc.reason) from None
    found = answer.object() or {}
    if answer.status not in (200, 201):
        raise _failed("refused", error_code(found.get("error")))
    client_id, secret = found.get("client_id"), found.get("client_secret")
    if not is_client_id(client_id) or not (secret is None or isinstance(secret, str)):
        raise _failed("unusable_answer")
    expires = found.get("client_secret_expires_at")
    given = found.get("token_endpoint_auth_method")
    return Registered(
        client_id,
        secret or None,
        # The server may decide otherwise than was asked for.
        NONE if not secret else given if given in (BASIC, POST) else token_auth(server),
        expires if secret and isinstance(expires, int) and 0 < expires < 1 << 33 else None,
    )


def error_code(value: Any) -> str | None:
    """An error of the other side, if it looks like one: only then it may be passed on or logged."""
    return value if isinstance(value, str) and _ERROR_CODE.fullmatch(value) else None


def is_client_id(value: Any) -> bool:
    # RFC 6749, appendix A.1.
    return isinstance(value, str) and re.fullmatch(r"[\x20-\x7e]{1,2048}", value) is not None


def _failed(reason: str, error: str | None = None) -> RequestError:
    message = "The authorization server did not register the platform."
    return RequestError(502, REGISTRATION_FAILED, message, reason=reason, error=error)
