# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Sending a user to the authorization server, and what happens when they come back.

Nothing is stored in between. What is needed on the way back is in ``state``, encrypted. A cookie ties
it to the browser it was made in: otherwise somebody could have another person sign in at the
authorization server and get that person's account for their own user, or the other way round.
"""

from __future__ import annotations

import base64
import hashlib
import hmac
import logging
import re
import secrets
import time
from collections.abc import Mapping
from dataclasses import dataclass, field
from typing import Any
from urllib.parse import parse_qsl, unquote, urlencode, urlsplit

from sqlalchemy import Connection, update
from sqlalchemy.engine import Engine, Row

from .. import connections, db
from ..config import Settings
from ..crypto import KeyMissing, KeyRing, SecretKeyError
from ..outbound import Outbound
from ..state import CLIENT_REJECTED, KEY_MISSING
from . import client, discovery, grants
from .client import REFUSED, TokenError
from .registration import error_code

log = logging.getLogger("bkn_connect")

LIFETIME = 600  # seconds between leaving and coming back

# How it ended, for the page the user returns to; besides the reasons of a TokenError.
SUCCEEDED = "succeeded"
INVALID_REQUEST = "invalid_request"
EXPIRED = "expired"
OTHER_BROWSER = "other_browser"
SETTINGS_CHANGED = "settings_changed"
ISSUER_MISMATCH = "issuer_mismatch"
DECLINED = "declined"

_AAD = "oauth-state"
# The characters of base64 that mean something in a query.
_TO_QUERY = str.maketrans("+/=", "-_~")
_FROM_QUERY = str.maketrans("-_~", "+/=")
# A path in Studio. "//host" and "/\\host" are other places to a browser.
_IN_SITE = re.compile(r"/(?![/\\])[^\\\x00-\x20\x7f-\uffff]*")


@dataclass(frozen=True)
class Departure:
    url: str
    cookie: str
    value: str = field(repr=False)


@dataclass(frozen=True)
class Return:
    result: str
    # Where in Studio to go. None: nobody knows where the user came from.
    page: str | None = None
    # What was authorized, and by whom.
    row: Row | None = None
    actor: str | None = None

    @property
    def path(self) -> str:
        """The page, told how it ended."""
        at = urlsplit(self.page or "/")
        query = [*parse_qsl(at.query, keep_blank_values=True), ("authorization", self.result)]
        return at._replace(query=urlencode(query)).geturl()


def is_in_site(path: str) -> bool:
    if not _IN_SITE.fullmatch(path):
        return False
    return ".." not in unquote(urlsplit(path).path).split("/")


def begin(settings: Settings, engine: Engine, row: Row, holder: str, actor: str, page: str) -> Departure:
    """``row`` is a connection for which ``client.problem`` finds nothing."""
    this, now = client.of(row), int(time.time())
    before = grants.find(engine, row.f_connection_id, holder)
    needed = grants.scopes_of(before.f_needed_scopes) if before else []
    scopes = list(dict.fromkeys([*this.scopes, *needed]))
    verifier, nonce = secrets.token_urlsafe(48), secrets.token_urlsafe(32)
    digest = _digest(nonce)
    state = _sealed(
        settings.secret_keys,
        {
            "connection": row.f_connection_id,
            "generation": row.f_generation,
            "holder": holder,
            "actor": actor,
            "scopes": scopes,
            "verifier": verifier,
            "cookie": digest,
            "page": page,
            "expires": now + LIFETIME,
        },
    )
    challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
    query = {
        "response_type": "code",
        "client_id": this.client_id,
        "redirect_uri": this.redirect_uri,
        "state": state,
        "code_challenge": challenge,
        "code_challenge_method": "S256",
        "resource": this.resource,
    }
    if scopes:
        query["scope"] = " ".join(scopes)
    if discovery.OFFLINE in scopes:
        # OpenID Connect gives a refresh token only after it has asked the user.
        query["prompt"] = "consent"
    at = urlsplit(this.authorization_endpoint)
    # It may have a query of its own.
    url = at._replace(query=urlencode([*parse_qsl(at.query, keep_blank_values=True), *query.items()]))
    return Departure(url.geturl(), _cookie(digest), nonce)


def finish(
    settings: Settings,
    engine: Engine,
    http: Outbound,
    query: Mapping[str, str],
    cookies: Mapping[str, str],
) -> tuple[Return, str | None]:
    """How it ended, and the cookie that is of no use any more."""
    given = _opened(settings.secret_keys, query.get("state", ""))
    if given is None:
        return Return(INVALID_REQUEST), None
    page, cookie = given["page"], _cookie(given["cookie"])
    nonce = cookies.get(cookie)
    if given["expires"] < time.time():
        return Return(EXPIRED, page), cookie
    if nonce is None or not hmac.compare_digest(_digest(nonce), given["cookie"]):
        return Return(OTHER_BROWSER, page), None
    result, row = _authorized(settings, engine, http, query, given)
    return Return(result, page, row, given["actor"]), cookie


def _authorized(
    settings: Settings, engine: Engine, http: Outbound, query: Mapping[str, str], given: dict[str, Any]
) -> tuple[str, Row | None]:
    with engine.connect() as c:
        row = _current(c, given)
    if row is None:
        return SETTINGS_CHANGED, None
    this = client.of(row)
    # RFC 9207: whether the answer is from the server the user was sent to. Before anything else in it
    # is looked at.
    issuer = query.get("iss")
    if this.iss_required if issuer is None else issuer != this.issuer:
        return ISSUER_MISMATCH, None
    if "error" in query or not query.get("code"):
        error = error_code(query.get("error"))
        log.info("%s did not authorize connection %s: %s", this.issuer, row.f_connection_id, error)
        return DECLINED if error == "access_denied" else REFUSED, None
    form = {
        "grant_type": "authorization_code",
        "code": query["code"],
        "redirect_uri": this.redirect_uri,
        "code_verifier": given["verifier"],
        "resource": this.resource,
    }
    env = db.connection_env
    setting = (env.c.f_connection_id == row.f_connection_id, env.c.f_env == row.f_env)
    unchanged = (*setting, env.c.f_generation == row.f_generation)
    try:
        secret = client.secret_of(row, settings.secret_keys)
        answer = client.token_request(http, this, secret, row.f_verify_tls, form)
    except KeyMissing:
        return KEY_MISSING, None
    except TokenError as exc:
        if exc.reason == CLIENT_REJECTED:
            with engine.begin() as c:
                c.execute(update(env).where(*unchanged).values(f_rejected_at=db.utcnow()))
        return exc.reason, None

    def work(c: Connection) -> bool:
        # Held until the end of the transaction, so that the connection is not deleted and its client
        # not replaced while the grant is stored. Everybody who does that takes this lock first.
        if not connections.lock(c, row.f_connection_id) or _current(c, given) is None:
            return False
        grants.store(c, settings.secret_keys, row, given["holder"], given["actor"], answer, given["scopes"])
        # The authorization server has just accepted the client.
        c.execute(update(env).where(*unchanged).values(f_rejected_at=None))
        return True

    return (SUCCEEDED, row) if db.transaction(engine, work) else (SETTINGS_CHANGED, None)


def _current(c: Connection, given: dict[str, Any]) -> Row | None:
    """The connection, if it is still as it was when the user left."""
    con = db.connection.c.f_connection_id
    row = c.execute(connections.with_settings().where(con == given["connection"])).one_or_none()
    if row is None or row.f_generation != given["generation"] or not row.f_oauth:
        return None
    return row


def _digest(nonce: str) -> str:
    return hashlib.sha256(nonce.encode()).hexdigest()


def _cookie(digest: str) -> str:
    # One for each departure: two pages can be open at the same time.
    return "bkn_connect_" + digest[:12]


def _sealed(keys: KeyRing, values: dict[str, Any]) -> str:
    kid, blob = keys.encrypt(values, _AAD)
    return f"{kid}.{blob.translate(_TO_QUERY)}"


def _opened(keys: KeyRing, state: str) -> dict[str, Any] | None:
    kid, _, blob = state.partition(".")
    try:
        return keys.decrypt(kid, blob.translate(_FROM_QUERY), _AAD)
    except (SecretKeyError, ValueError):
        return None
