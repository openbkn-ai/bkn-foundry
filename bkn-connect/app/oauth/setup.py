# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""An administrator sets up how to sign in to a connection: where, and as which client.

A client belongs to one authorization server, and what users have authorized belongs to the client.
Another server or client id therefore ends every grant of the connection.
"""

from __future__ import annotations

import json
from collections.abc import Sequence
from dataclasses import asdict, dataclass, field
from typing import Any

from sqlalchemy import Connection, update
from sqlalchemy.engine import Engine, Row

from .. import connections, db
from ..config import Settings
from ..crypto import KeyRing, env_aad
from ..errors import (
    CONFIRMATION_REQUIRED,
    SETTINGS_CHANGED,
    RequestError,
    invalid_parameter,
    reference_not_found,
)
from ..outbound import Outbound
from ..resource_types import RESOURCE_TYPES
from . import client, discovery, grants, registration
from .client import Client
from .discovery import AuthorizationServer, ProtectedResource
from .registration import CIMD, DYNAMIC, MANUAL, Registered


@dataclass(frozen=True)
class Wish:
    """What an administrator has entered."""

    authorization_server: str
    registration: str
    client_id: str | None
    # None: the stored one stays. Empty: the client has none.
    client_secret: str | None = field(repr=False)
    scopes: list[str]
    confirmed_hosts: Sequence[str]
    void_grants: bool
    register_again: bool


def discover(
    http: Outbound, row: Row, authorization_server: str | None
) -> tuple[ProtectedResource, AuthorizationServer | None]:
    """The second one only if an administrator has named it, or it is on the resource's own host."""
    probe = RESOURCE_TYPES[row.f_type].probe
    try:
        resource = discovery.resource_of(http, row.f_address, probe, row.f_verify_tls)
    except RequestError as exc:
        # An administrator who knows better can go on.
        usable = exc.extra["reason"] in (discovery.NOT_FOUND, discovery.RESOURCE_MISMATCH)
        if authorization_server is None or not usable:
            raise
        resource = discovery.undescribed(row.f_address)
    if authorization_server is None and len(resource.authorization_servers) == 1:
        (only,) = resource.authorization_servers
        if discovery.host_of(only) == discovery.host_of(row.f_address):
            authorization_server = only
    if authorization_server is None:
        return resource, None
    return resource, discovery.server_of(http, authorization_server, row.f_verify_tls)


def save(
    engine: Engine, settings: Settings, http: Outbound, row: Row, service: str, account: str, wish: Wish
) -> Row:
    """``row`` is the connection as the permission was checked for it."""
    if not settings.oauth:
        raise client.unavailable(client.NO_PUBLIC_URL)
    old, verify = client.of(row), row.f_verify_tls
    resource, server = discover(http, row, wish.authorization_server)
    if wish.registration not in registration.available(server, settings):
        raise invalid_parameter("registration", "not_offered")
    registered = _known(wish, server, settings, old)
    same = old is not None and (old.issuer, old.client_id) == (
        server.issuer,
        registered.client_id if registered else None,
    )
    _confirmed(engine, row, wish, server, same)
    if registered is None:
        registered = registration.register(http, server, settings, wish.scopes, verify)
    new = Client(
        issuer=server.issuer,
        authorization_endpoint=server.authorization_endpoint,
        token_endpoint=server.token_endpoint,
        revocation_endpoint=server.revocation_endpoint,
        iss_required=server.names_itself,
        registration=wish.registration,
        client_id=registered.client_id,
        token_auth=registered.token_auth,
        secret_expires_at=registered.secret_expires_at,
        redirect_uri=registration.redirect_uri(settings),
        resource=resource.resource,
        scopes=wish.scopes,
    )
    secret = _secret(row, settings.secret_keys, registered, keep=same and wish.client_secret is None)
    return _stored(engine, row, service, account, new, secret, same)


def _known(
    wish: Wish, server: AuthorizationServer, settings: Settings, old: Client | None
) -> Registered | None:
    """The client, unless it is to be registered now."""
    if wish.registration == MANUAL:
        if not wish.client_id:
            raise invalid_parameter("client_id", "missing")
        same = old and (old.issuer, old.client_id) == (server.issuer, wish.client_id)
        kept = wish.client_secret is None and same and old.token_auth != registration.NONE
        if not wish.client_secret and not kept:
            return Registered(wish.client_id)
        expires = old.secret_expires_at if kept else None
        return Registered(wish.client_id, wish.client_secret, registration.token_auth(server), expires)
    for name in ("client_id", "client_secret"):
        if getattr(wish, name):
            raise invalid_parameter(name, "not_used")
    if wish.registration == CIMD:
        return Registered(registration.document_uri(settings))
    if (
        old is None
        or wish.register_again
        or (old.registration, old.issuer) != (DYNAMIC, server.issuer)
        or old.redirect_uri != registration.redirect_uri(settings)
    ):
        return None
    return Registered(old.client_id, None, old.token_auth, old.secret_expires_at)


def _confirmed(engine: Engine, row: Row, wish: Wish, server: AuthorizationServer, same: bool) -> None:
    """What an administrator has to know before it happens, all at once."""
    needed = {}
    hosts = [h for h in server.other_hosts(row.f_address) if h not in wish.confirmed_hosts]
    if hosts:
        needed["hosts"] = hosts
    if not same and not wish.void_grants:
        count = grants.counts(engine, row.f_connection_id).get(row.f_connection_id, 0)
        if count:
            needed["grant_count"] = count
    if needed:
        raise RequestError(
            409, CONFIRMATION_REQUIRED, "The change has to be confirmed.", **{"hosts": [], **needed}
        )


def _secret(row: Row, keys: KeyRing, registered: Registered, keep: bool) -> dict[str, Any]:
    if keep:
        return {}
    if not registered.secret:
        return {"f_secret": None, "f_key_id": None}
    aad = env_aad(row.f_connection_id, row.f_env)
    kid, secret = keys.encrypt({"client_secret": registered.secret}, aad)
    return {"f_secret": secret, "f_key_id": kid}


def _stored(
    engine: Engine, row: Row, service: str, account: str, new: Client, secret: dict[str, Any], same: bool
) -> Row:
    con, env = db.connection, db.connection_env
    connection_id = row.f_connection_id

    def work(c: Connection) -> Row:
        # Held until the end of the transaction, so that no grant of the old client is stored after
        # those there are were ended. ``grants.store`` takes the same lock, as its first one, too.
        if not connections.lock(c, connection_id):
            raise reference_not_found()
        if connections.find(c, connection_id, service).f_generation != row.f_generation:
            raise RequestError(409, SETTINGS_CHANGED, "The settings were changed in the meantime.")
        changed = {"f_updated_by": account, "f_updated_at": db.utcnow()}
        c.execute(
            update(env)
            .where(env.c.f_connection_id == connection_id, env.c.f_env == row.f_env)
            .values(
                f_oauth=json.dumps(asdict(new), ensure_ascii=False),
                f_generation=row.f_generation + 1,
                # What is known about the old settings does not hold for the new ones.
                f_rejected_at=None,
                f_tested_at=None,
                f_test_error=None,
                **secret,
                **changed,
            )
        )
        c.execute(update(con).where(con.c.f_connection_id == connection_id).values(changed))
        if not same:
            grants.end_all(c, connection_id, row.f_env)
        return connections.find(c, connection_id, service)

    return db.transaction(engine, work)
