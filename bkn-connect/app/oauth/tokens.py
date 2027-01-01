# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The access token for one call, renewed when it is due.

An authorization server may take back a grant when its refresh token is used twice. So one request at a
time renews a grant, in whichever process, and the others wait for it. The lock is a column that is set
with a conditional update; no transaction is open while the authorization server is asked.
"""

from __future__ import annotations

import time
from dataclasses import dataclass, field
from datetime import datetime, timedelta

from sqlalchemy import select
from sqlalchemy.engine import Engine, Row

from .. import db
from ..config import Settings
from ..outbound import UNREACHABLE, Outbound
from ..state import CLIENT_REJECTED
from . import client, grants
from .client import TokenError

EARLY = timedelta(seconds=60)
LOCK = 30  # seconds; more than ``outbound.DEADLINE``
WAIT = 35  # for whoever has the lock
POLL = 0.2

# Why a holder has to sign in.
NEVER, EXPIRED, SCOPE = "never", "expired", "scope"

# The refresh token is not accepted any more. All other errors may pass, or are not the user's to solve.
# The second one is of servers that take the code from RFC 6750, the third GitHub's, the last Microsoft's.
_ENDED = {"invalid_grant", "invalid_token", "bad_refresh_token", "interaction_required"}


@dataclass(frozen=True)
class Token:
    generation: int
    value: str = field(repr=False)
    expires_at: datetime | None


class Unauthorized(Exception):
    def __init__(self, situation: str):
        super().__init__(situation)
        self.situation = situation


def access_token(
    settings: Settings, engine: Engine, http: Outbound, row: Row, holder: str, rejected: int | None = None
) -> Token:
    """``rejected``: a generation that the external system has not accepted.

    Raises ``Unauthorized``, ``TokenError`` and ``crypto.KeyMissing``."""
    deadline = time.monotonic() + WAIT
    first, waited = None, False
    while True:
        grant = grants.find(engine, row.f_connection_id, holder)
        if grant is None:
            raise Unauthorized(NEVER)
        if grant.f_status != grants.ACTIVE:
            raise Unauthorized(EXPIRED)
        tokens = grants.tokens_of(grant, settings.secret_keys)
        first = first or grant.f_generation
        # One that was made since is as new as it gets, however short it lasts.
        if grant.f_generation != first or (grant.f_generation != rejected and _is_fresh(grant, tokens)):
            grants.used(engine, grant)
            return Token(grant.f_generation, tokens["access_token"], grant.f_expires_at)
        if "refresh_token" not in tokens:
            grants.end(engine, grant, grants.EXPIRED)
        elif waited and grant.f_lock_until is None:
            # Whoever had the lock got no token. To try again one after the other would take minutes when
            # the server does not answer.
            raise TokenError(CLIENT_REJECTED if _is_client_rejected(engine, row) else UNREACHABLE)
        elif grants.lock(engine, grant, LOCK):
            _renew(settings, engine, http, row, grant, tokens)
        elif time.monotonic() > deadline:
            raise TokenError(UNREACHABLE)
        else:
            waited = True
            time.sleep(POLL)


def _is_fresh(grant: Row, tokens: dict[str, str]) -> bool:
    if grant.f_expires_at is None:
        # The server has not said when: until it is rejected.
        return True
    early = EARLY if "refresh_token" in tokens else timedelta()
    return grant.f_expires_at - early > db.utcnow()


def _renew(
    settings: Settings, engine: Engine, http: Outbound, row: Row, grant: Row, tokens: dict[str, str]
) -> None:
    """Needs the lock of ``grant``, and gives it back. What there is afterwards is in the database."""
    this = client.of(row)
    form = {
        "grant_type": "refresh_token",
        "refresh_token": tokens["refresh_token"],
        "resource": this.resource,
    }
    try:
        secret = client.secret_of(row, settings.secret_keys)
        answer = client.token_request(http, this, secret, row.f_verify_tls, form)
    except BaseException as exc:
        if isinstance(exc, TokenError) and exc.error in _ENDED:
            grants.end(engine, grant, grants.REFUSED)
            return
        if isinstance(exc, TokenError) and exc.reason == CLIENT_REJECTED:
            # Signing in again would not help: the grant stays.
            with engine.begin() as c:
                client.judged(c, row, accepted=False)
        grants.unlock(engine, grant)
        raise
    grants.renew(engine, settings.secret_keys, grant, tokens, answer)
    if row.f_rejected_at:
        with engine.begin() as c:
            client.judged(c, row, accepted=True)


def _is_client_rejected(engine: Engine, row: Row) -> bool:
    env = db.connection_env.c
    this = (env.f_connection_id == row.f_connection_id, env.f_env == row.f_env)
    with engine.connect() as c:
        return c.scalar(select(env.f_rejected_at).where(*this)) is not None
