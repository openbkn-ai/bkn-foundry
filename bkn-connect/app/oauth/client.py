# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The platform as a client of a connection's authorization server.

Everything but the secret is in ``f_oauth``. It is fixed when an administrator saves it (``setup``):
what the server says of itself later changes nothing.
"""

from __future__ import annotations

import base64
import json
import logging
from dataclasses import dataclass
from typing import Any
from urllib.parse import quote_plus

from sqlalchemy import Connection, update
from sqlalchemy.engine import Row

from .. import db, outbound
from ..config import Settings
from ..crypto import KeyRing, env_aad
from ..errors import OAUTH_UNAVAILABLE, RequestError
from ..outbound import Outbound, OutboundError
from ..state import CLIENT_MISSING, CLIENT_REJECTED, KEY_MISSING
from . import registration

log = logging.getLogger("bkn_connect")

# Why a connection cannot be authorized now.
NOT_OAUTH = "not_oauth"
NO_PUBLIC_URL = "no_public_url"
CALLBACK_CHANGED = "callback_changed"

# Why a token request failed, besides CLIENT_REJECTED and the reasons of ``outbound``.
REFUSED = "refused"

# The last one is GitHub's.
_CLIENT_ERRORS = {"invalid_client", "unauthorized_client", "incorrect_client_credentials"}


@dataclass(frozen=True)
class Client:
    issuer: str
    authorization_endpoint: str
    token_endpoint: str
    revocation_endpoint: str | None
    iss_required: bool
    registration: str
    client_id: str
    token_auth: str
    secret_expires_at: int | None
    # As the authorization server knows it. The platform's address may change afterwards.
    redirect_uri: str
    resource: str
    scopes: list[str]


class TokenError(Exception):
    """No token. ``reason`` is one of the above or of ``outbound``, ``error`` what the server says."""

    def __init__(self, reason: str, error: str | None = None):
        super().__init__(reason)
        self.reason = reason
        self.error = error


def unavailable(reason: str, **extra: Any) -> RequestError:
    return RequestError(
        409, OAUTH_UNAVAILABLE, "The connection cannot be authorized.", reason=reason, **extra
    )


def of(row: Row) -> Client | None:
    return Client(**json.loads(row.f_oauth)) if row.f_oauth else None


def problem(row: Row, settings: Settings) -> str | None:
    """Why nobody can authorize the connection now."""
    if not settings.oauth:
        return NO_PUBLIC_URL
    client = of(row)
    if client is None:
        return CLIENT_MISSING
    if row.f_secret and row.f_key_id not in settings.secret_keys:
        return KEY_MISSING
    # The server would refuse the address, after the user has left the platform.
    return None if client.redirect_uri == registration.redirect_uri(settings) else CALLBACK_CHANGED


def secret_of(row: Row, keys: KeyRing) -> str | None:
    """Raises ``crypto.KeyMissing``."""
    if row.f_secret is None:
        return None
    aad = env_aad(row.f_connection_id, row.f_env)
    return keys.decrypt(row.f_key_id, row.f_secret, aad)["client_secret"]


def token_request(
    http: Outbound, client: Client, secret: str | None, verify: bool, form: dict[str, str]
) -> dict[str, Any]:
    """The answer to ``form``, with a usable access token in it."""
    try:
        answer = _post(http, client, secret, verify, client.token_endpoint, form)
    except OutboundError as exc:
        raise TokenError(exc.reason) from None
    if answer.status >= 500:
        log.warning("%s: %d", client.token_endpoint, answer.status)
        raise TokenError(outbound.UNREACHABLE)
    found = answer.object() or {}
    if found.get("error") or answer.status == 401:
        # Also with a status of 200: some servers do that.
        error = registration.error_code(found.get("error"))
        log.warning("%s refused a token: %d %s", client.token_endpoint, answer.status, error)
        rejected = error in _CLIENT_ERRORS or (error is None and answer.status == 401)
        raise TokenError(CLIENT_REJECTED if rejected else REFUSED, error)
    usable = str(found.get("token_type")).lower() == "bearer" and _is_token(found.get("access_token"))
    if answer.status != 200 or not usable:
        log.warning("%s: %d without a usable token", client.token_endpoint, answer.status)
        raise TokenError(outbound.UNUSABLE_ANSWER)
    return found


def _is_token(value: Any) -> bool:
    # It goes into a header.
    return isinstance(value, str) and value.isascii() and value.isprintable() and value.strip(" ") != ""


def judged(c: Connection, row: Row, accepted: bool) -> None:
    """The authorization server has accepted the client, or not. Unless it was replaced since."""
    env = db.connection_env
    this = (env.c.f_connection_id == row.f_connection_id, env.c.f_env == row.f_env)
    rejected_at = None if accepted else db.rejected()
    unchanged = env.c.f_generation == row.f_generation
    c.execute(update(env).where(*this, unchanged).values(f_rejected_at=rejected_at))


def revoke(http: Outbound, client: Client, secret: str | None, verify: bool, tokens: dict[str, str]) -> None:
    """Tell the authorization server that the tokens are not used any more. Nothing depends on it."""
    if not client.revocation_endpoint:
        return
    # A refresh token takes the access tokens along (RFC 7009, section 2.1).
    kind = "refresh_token" if tokens.get("refresh_token") else "access_token"
    form = {"token": tokens[kind], "token_type_hint": kind}
    try:
        status = _post(http, client, secret, verify, client.revocation_endpoint, form).status
    except OutboundError as exc:
        status = exc.reason
    if status != 200:
        log.warning("%s did not revoke a token: %s", client.revocation_endpoint, status)


def _post(
    http: Outbound, client: Client, secret: str | None, verify: bool, url: str, form: dict[str, str]
) -> outbound.Answer:
    headers = {"Accept": "application/json"}
    if secret is None:
        form = {**form, "client_id": client.client_id}
    elif client.token_auth == registration.POST:
        form = {**form, "client_id": client.client_id, "client_secret": secret}
    else:
        # RFC 6749, section 2.3.1: both are encoded like a form first.
        both = f"{quote_plus(client.client_id)}:{quote_plus(secret)}"
        headers["Authorization"] = "Basic " + base64.b64encode(both.encode()).decode()
    return http.send("POST", url, verify=verify, headers=headers, form=form)
