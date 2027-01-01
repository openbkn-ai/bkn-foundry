# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What users have authorized: one grant for each connection and holder.

A holder is ``shared``, or ``user:<id>`` for that user alone.
"""

from __future__ import annotations

import base64
import json
import time
import uuid
from collections.abc import Sequence
from datetime import timedelta
from typing import Any

from sqlalchemy import Connection, delete, func, insert, select, update
from sqlalchemy.engine import Engine, Row

from .. import db
from ..crypto import KeyRing, grant_aad
from .discovery import scopes_in

SHARED = "shared"
_USER = "user:"

ACTIVE, INVALID = "active", "invalid"
# Why a grant is not active any more. REFUSED: the authorization server did not renew it.
EXPIRED, REFUSED, CLIENT_CHANGED = "expired", "refused", "client_changed"

_grant = db.connection_grant


def holder_of(user: str) -> str:
    return _USER + user


def user_of(holder: str) -> str | None:
    """None when it is the one for all."""
    return holder.removeprefix(_USER) if holder.startswith(_USER) else None


def find(engine: Engine, connection_id: str, holder: str) -> Row | None:
    with engine.connect() as c:
        return c.execute(select(_grant).where(*_is(connection_id, holder))).one_or_none()


def of_holder(engine: Engine, holder: str) -> list[Row]:
    query = select(_grant).where(_grant.c.f_holder == holder, _grant.c.f_env == db.PROD)
    with engine.connect() as c:
        return list(c.execute(query.order_by(_grant.c.f_authorized_at.desc(), _grant.c.f_grant_id)))


def counts(engine: Engine, connection_id: str | None = None) -> dict[str, int]:
    """How many grants of a connection can be used. Connections without any are left out."""
    con = _grant.c.f_connection_id
    query = select(con, func.count()).where(_grant.c.f_status == ACTIVE, _grant.c.f_env == db.PROD)
    if connection_id is not None:
        query = query.where(con == connection_id)
    with engine.connect() as c:
        return {found: count for found, count in c.execute(query.group_by(con))}


def store(
    c: Connection,
    keys: KeyRing,
    row: Row,
    holder: str,
    account: str,
    answer: dict[str, Any],
    asked: Sequence[str],
) -> None:
    """Keep the tokens in ``answer``, of the token endpoint. Needs the lock of the connection."""
    where = _is(row.f_connection_id, holder)
    before = c.scalar(select(_grant.c.f_generation).where(*where))
    kid, secret = keys.encrypt(_tokens_in(answer), grant_aad(row.f_connection_id, row.f_env, holder))
    now = db.utcnow()
    # Left out when it is what was asked for (RFC 6749, section 5.1).
    scopes = scopes_in(answer["scope"]) if isinstance(answer.get("scope"), str) else tuple(asked)
    values = {
        "f_status": ACTIVE,
        "f_reason": None,
        # From the clock: a grant that is made anew after a revocation does not repeat a generation
        # that a calling service may still report as rejected.
        "f_generation": max((before or 0) + 1, time.time_ns() // 1_000_000),
        "f_secret": secret,
        "f_key_id": kid,
        "f_scopes": json.dumps(scopes) if scopes else None,
        "f_needed_scopes": None,
        "f_account": _account(answer.get("id_token")),
        "f_expires_at": expiry(answer),
        "f_lock_until": None,
        "f_authorized_by": account,
        "f_authorized_at": now,
        "f_last_used_at": None,
    }
    # Its owner may have revoked it since: ``remove`` does not wait for the lock.
    if before is not None and c.execute(update(_grant).where(*where).values(values)).rowcount:
        return
    this = {"f_connection_id": row.f_connection_id, "f_env": row.f_env, "f_holder": holder}
    c.execute(insert(_grant).values(f_grant_id=str(uuid.uuid4()), **this, **values))


def _tokens_in(answer: dict[str, Any]) -> dict[str, str]:
    named = {k: answer.get(k) for k in ("access_token", "refresh_token")}
    return {k: v for k, v in named.items() if isinstance(v, str) and v}


def expiry(answer: dict[str, Any]) -> Any:
    """When the access token expires; None when the server does not say."""
    try:
        seconds = int(answer["expires_in"])
        return db.utcnow() + timedelta(seconds=seconds) if seconds > 0 else None
    except (KeyError, TypeError, ValueError, OverflowError):
        return None


def end_all(c: Connection, connection_id: str, env: str) -> None:
    """The client they were made for is gone. Needs the lock of the connection."""
    c.execute(
        update(_grant)
        .where(_grant.c.f_connection_id == connection_id, _grant.c.f_env == env)
        .values(
            f_status=INVALID,
            f_reason=CLIENT_CHANGED,
            # A refresh that is under way does not store its result.
            f_generation=_grant.c.f_generation + 1,
            f_secret=None,
            f_key_id=None,
            f_needed_scopes=None,
            f_expires_at=None,
            f_lock_until=None,
        )
    )


def remove(engine: Engine, *which: Any) -> Row | None:
    """Delete the one grant ``which`` describes. Returns what it was."""
    while True:
        with engine.begin() as c:
            row = c.execute(select(_grant).where(*which)).one_or_none()
            if row is None:
                return None
            # Not one that was refreshed since: its new token has to be revoked, not the old one.
            same = (_grant.c.f_grant_id == row.f_grant_id, _grant.c.f_generation == row.f_generation)
            if c.execute(delete(_grant).where(*same)).rowcount:
                return row


def lock(engine: Engine, grant: Row, seconds: int) -> bool:
    """Whether the caller is now the one to renew ``grant``. A lock that is not given back ends."""
    now, until = db.utcnow(), _grant.c.f_lock_until
    free = until.is_(None) | (until < now)
    return _change(engine, grant, free, f_lock_until=now + timedelta(seconds=seconds))


def unlock(engine: Engine, grant: Row) -> None:
    _change(engine, grant, f_lock_until=None)


def renew(engine: Engine, keys: KeyRing, grant: Row, tokens: dict[str, str], answer: dict[str, Any]) -> None:
    """Keep what the token endpoint gave for the refresh token in ``tokens``, and give back the lock."""
    # Not every server gives another refresh token.
    aad = grant_aad(grant.f_connection_id, grant.f_env, grant.f_holder)
    kid, secret = keys.encrypt({**tokens, **_tokens_in(answer)}, aad)
    values = {
        "f_generation": grant.f_generation + 1,
        "f_secret": secret,
        "f_key_id": kid,
        "f_expires_at": expiry(answer),
        "f_lock_until": None,
    }
    if isinstance(answer.get("scope"), str):
        values["f_scopes"] = json.dumps(scopes_in(answer["scope"]))
    _change(engine, grant, **values)


def end(engine: Engine, grant: Row, reason: str) -> None:
    """Its holder has to sign in again. The generation stays: it is this one that has ended."""
    _change(
        engine,
        grant,
        f_status=INVALID,
        f_reason=reason,
        f_secret=None,
        f_key_id=None,
        f_expires_at=None,
        f_lock_until=None,
    )


def ask_for(engine: Engine, grant: Row, scopes: Sequence[str]) -> None:
    """Scopes to ask for as well when its holder signs in the next time."""
    needed = scopes_in([*scopes_of(grant.f_needed_scopes), *scopes])
    _change(engine, grant, f_needed_scopes=json.dumps(needed))


def used(engine: Engine, grant: Row) -> None:
    """Accurate to the minute: a write with every call would be too much."""
    now, last = db.utcnow(), grant.f_last_used_at
    if last is None or now - last > timedelta(minutes=1):
        _change(engine, grant, f_last_used_at=now)


def _change(engine: Engine, grant: Row, *where: Any, **values: Any) -> bool:
    """Only as long as it is the active grant that was read: not one that was made or renewed since."""
    this = (_grant.c.f_grant_id == grant.f_grant_id, _grant.c.f_generation == grant.f_generation)
    change = update(_grant).where(*this, _grant.c.f_status == ACTIVE, *where).values(values)
    return db.transaction(engine, lambda c: c.execute(change).rowcount) > 0


def is_current(engine: Engine, connection_id: str, generation: int) -> bool:
    """Whether somebody's active grant of the connection has this generation."""
    this = (_grant.c.f_connection_id == connection_id, _grant.c.f_env == db.PROD)
    current = (_grant.c.f_generation == generation, _grant.c.f_status == ACTIVE)
    with engine.connect() as c:
        return c.execute(select(_grant.c.f_grant_id).where(*this, *current).limit(1)).first() is not None


def users(engine: Engine) -> list[str]:
    """Everybody who has a grant of their own."""
    own = _grant.c.f_holder.startswith(_USER)
    with engine.connect() as c:
        return [
            holder.removeprefix(_USER)
            for holder in c.scalars(select(_grant.c.f_holder).where(own).distinct())
        ]


def forget(engine: Engine, user: str) -> int:
    """Delete all grants of ``user``. Returns how many there were."""
    with engine.begin() as c:
        return c.execute(delete(_grant).where(_grant.c.f_holder == holder_of(user))).rowcount


def scopes_of(column: str | None) -> list[str]:
    return json.loads(column) if column else []


def shared(connection_id: str) -> tuple:
    return _is(connection_id, SHARED)


def own(grant_id: str, user: str) -> tuple:
    return _grant.c.f_grant_id == grant_id, _grant.c.f_holder == holder_of(user)


def tokens_of(row: Row, keys: KeyRing) -> dict[str, str] | None:
    """Raises ``crypto.KeyMissing``."""
    if row.f_secret is None:
        return None
    aad = grant_aad(row.f_connection_id, row.f_env, row.f_holder)
    return keys.decrypt(row.f_key_id, row.f_secret, aad)


def _is(connection_id: str, holder: str) -> tuple:
    c = _grant.c
    return c.f_connection_id == connection_id, c.f_env == db.PROD, c.f_holder == holder


def _account(id_token: Any) -> str | None:
    """What to call the account. Not verified, as it is only shown."""
    try:
        payload = id_token.split(".")[1]
        claims = json.loads(base64.urlsafe_b64decode(payload + "=" * (-len(payload) % 4)))
        names = [claims.get(claim) for claim in ("preferred_username", "email", "name", "sub")]
    except (AttributeError, IndexError, ValueError):
        return None
    for name in names:
        if isinstance(name, str) and name.strip():
            return name.strip()[:255]
    return None
