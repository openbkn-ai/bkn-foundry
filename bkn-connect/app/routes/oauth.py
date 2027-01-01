# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The part of the public API that is about OAuth: setting it up, signing in, revoking.

Two routes are open. The callback is called by a browser that comes from the authorization server; it
is checked with ``state`` and a cookie. The client's description is read by authorization servers.
"""

from __future__ import annotations

import dataclasses
from typing import Annotated, Any, Literal
from urllib.parse import urlsplit

from fastapi import APIRouter, BackgroundTasks, Depends, Path, Query, Request, Response
from fastapi.responses import RedirectResponse
from pydantic import AfterValidator, Field
from pydantic_core import PydanticCustomError
from sqlalchemy.engine import Row

from .. import audit, authz, caller, connections
from ..auth_types import AUTH_TYPES
from ..crypto import KeyMissing
from ..db import time_text
from ..errors import RESOURCE_NOT_FOUND, RequestError
from ..oauth import client, flow, grants, registration, setup
from ..oauth.discovery import AuthorizationServer, host_of, proposed_scopes
from ..state import CLIENT_REJECTED
from .public import PREFIX, details, find, forbidden, not_found, shown_address
from .shared import Body, ConnectionId, Uuid, http_address


def _in_site(value: str) -> str:
    if not flow.is_in_site(value):
        raise PydanticCustomError("not_in_site", "not a path in Studio")
    return value


Address = Annotated[str, Field(max_length=2048), AfterValidator(http_address)]
Scope = Annotated[str, Field(max_length=255, pattern=r"^[\x21\x23-\x5b\x5d-\x7e]+$")]


class DiscoverBody(Body):
    authorization_server: Address | None = None


class ClientBody(Body):
    authorization_server: Address
    registration: Literal["manual", "cimd", "dynamic"]
    client_id: Annotated[str, Field(min_length=1, max_length=2048, pattern=r"^[ -~]+$")] | None = None
    client_secret: Annotated[str, Field(max_length=2048, pattern=r"^[ -~]*$")] | None = Field(
        default=None, repr=False
    )
    scopes: Annotated[list[Scope], Field(max_length=100)]
    confirmed_hosts: Annotated[list[Annotated[str, Field(max_length=255)]], Field(max_length=10)] = []
    void_grants: bool = False
    register_again: bool = False


class AuthorizeBody(Body):
    return_to: Annotated[str, Field(max_length=1024), AfterValidator(_in_site)]


def _editable(request: Request, user: str, connection_id: str, action: str | None) -> authz.Connection:
    """The connection, if ``user`` may change it. ``action``: what a refusal is recorded as."""
    connection = find(request, user, connection_id)
    if authz.MODIFY not in connection.operations:
        if action:
            request.app.state.audit.record(request, audit.user(user), action, connection.row, 403)
        raise forbidden()
    return connection


def _oauth_only(connection: authz.Connection, user: str) -> None:
    if AUTH_TYPES[connection.row.f_auth_type].holder(user) is None:
        raise client.unavailable(client.NOT_OAUTH)


def _server(request: Request, row: Row, server: AuthorizationServer | None) -> dict[str, Any] | None:
    return server and {
        "issuer": server.issuer,
        "other_hosts": server.other_hosts(row.f_address),
        "registrations": registration.available(server, request.app.state.settings),
        "scopes_supported": server.scopes,
    }


def _grant(row: Row | None) -> dict[str, Any] | None:
    return row and {
        "id": row.f_grant_id,
        "status": row.f_status,
        "reason": row.f_reason,
        "account": row.f_account,
        "scopes": grants.scopes_of(row.f_scopes),
        "missing_scopes": grants.scopes_of(row.f_needed_scopes),
        "authorize_time": time_text(row.f_authorized_at),
        "last_use_time": time_text(row.f_last_used_at),
    }


def _revoke_there(request: Request, grant: Row, connection: Row | None) -> None:
    """Tell the authorization server as well. It is of no consequence when that fails."""
    platform = request.app.state
    keys = platform.settings.secret_keys
    this = connection and client.of(connection)
    try:
        tokens = grants.tokens_of(grant, keys)
        if this and tokens:
            secret = client.secret_of(connection, keys)
            client.revoke(platform.outbound, this, secret, connection.f_verify_tls, tokens)
    except KeyMissing:
        pass


def router() -> APIRouter:
    api = APIRouter(prefix=PREFIX, dependencies=[Depends(caller.signed_in_user)])

    @api.post("/connections/{connection_id}/oauth/discover")
    def discover_authorization_server(
        request: Request, user: caller.User, connection_id: ConnectionId, body: DiscoverBody
    ) -> dict:
        platform = request.app.state
        connection = _editable(request, user, connection_id, None)
        _oauth_only(connection, user)
        if not platform.settings.oauth:
            raise client.unavailable(client.NO_PUBLIC_URL)
        row = connection.row
        resource, server = setup.discover(platform.outbound, row, body.authorization_server)
        own = host_of(row.f_address)
        return {
            "resource": resource.resource,
            "authorization_servers": [
                {"issuer": issuer, "same_host": host_of(issuer) == own}
                for issuer in resource.authorization_servers
            ],
            "server": _server(request, row, server),
            "scopes": proposed_scopes(resource, server),
            "redirect_uri": registration.redirect_uri(platform.settings),
        }

    @api.put("/connections/{connection_id}/oauth/client")
    def save_client(
        request: Request, user: caller.User, connection_id: ConnectionId, body: ClientBody
    ) -> dict:
        platform = request.app.state
        connection = _editable(request, user, connection_id, audit.UPDATE_CLIENT)
        _oauth_only(connection, user)
        row = setup.save(
            platform.engine,
            platform.settings,
            platform.outbound,
            connection.row,
            connection.service,
            user,
            setup.Wish(**dict(body)),
        )
        platform.audit.record(request, audit.user(user), audit.UPDATE_CLIENT, row, 200)
        platform.notices.settle(connection_id)
        return details(request, dataclasses.replace(connection, row=row))

    @api.post("/connections/{connection_id}/authorize")
    def authorize_connection(
        request: Request,
        response: Response,
        user: caller.User,
        connection_id: ConnectionId,
        body: AuthorizeBody,
    ) -> dict:
        platform = request.app.state
        settings = platform.settings
        connection = find(request, user, connection_id)
        row = connection.row
        if not connection.may_authorize(user):
            platform.audit.record(request, audit.user(user), audit.AUTHORIZE, row, 403)
            raise forbidden()
        _oauth_only(connection, user)
        if problem := client.problem(row, settings):
            raise client.unavailable(
                problem, redirect_uri=registration.redirect_uri(settings) if settings.oauth else None
            )
        holder = AUTH_TYPES[row.f_auth_type].holder(user)
        departure = flow.begin(settings, platform.engine, row, holder, user, body.return_to)
        response.set_cookie(departure.cookie, departure.value, max_age=flow.LIFETIME, **_cookie(request))
        response.headers["Cache-Control"] = "no-store"
        return {"authorization_url": departure.url}

    @api.delete("/connections/{connection_id}/shared-grant", status_code=204)
    def revoke_shared_grant(
        request: Request, user: caller.User, connection_id: ConnectionId, later: BackgroundTasks
    ) -> None:
        platform = request.app.state
        row = _editable(request, user, connection_id, audit.REVOKE).row
        if grant := grants.remove(platform.engine, *grants.shared(connection_id)):
            platform.audit.record(request, audit.user(user), audit.REVOKE, row, 204)
            platform.notices.settle(connection_id)
            later.add_task(_revoke_there, request, grant, row)

    @api.get("/me/connections/{connection_id}")
    def show_my_connection(request: Request, user: caller.User, connection_id: ConnectionId) -> dict:
        platform = request.app.state
        connection = find(request, user, connection_id)
        row = connection.row
        if AUTH_TYPES[row.f_auth_type].holder(user) != grants.holder_of(user):
            raise not_found()
        if not connection.may_authorize(user):
            raise forbidden()
        this = client.of(row)
        return {
            "id": row.f_connection_id,
            "name": row.f_name,
            "type": row.f_type,
            "host": host_of(row.f_address),
            "authorization_server": this and this.issuer,
            "unavailable": client.problem(row, platform.settings),
            "grant": _grant(grants.find(platform.engine, connection_id, grants.holder_of(user))),
        }

    @api.get("/me/grants")
    def list_my_grants(request: Request, user: caller.User) -> dict:
        engine = request.app.state.engine
        mine = grants.of_holder(engine, grants.holder_of(user))
        known = connections.by_id(engine, {grant.f_connection_id for grant in mine})
        entries = [
            {
                **_grant(grant),
                "connection": {
                    "id": row.f_connection_id,
                    "name": row.f_name,
                    "type": row.f_type,
                    "address": shown_address(row),
                },
            }
            for grant in mine
            if (row := known.get(grant.f_connection_id))
        ]
        return {"entries": entries, "total": len(entries)}

    @api.delete("/me/grants/{grant_id}", status_code=204)
    def revoke_my_grant(
        request: Request, user: caller.User, grant_id: Annotated[Uuid, Path()], later: BackgroundTasks
    ) -> None:
        platform = request.app.state
        grant = grants.remove(platform.engine, *grants.own(grant_id, user))
        if grant is None:
            raise RequestError(404, RESOURCE_NOT_FOUND, "You have no such authorization.")
        row = connections.by_id(platform.engine, [grant.f_connection_id]).get(grant.f_connection_id)
        if row:
            platform.audit.record(request, audit.user(user), audit.REVOKE, row, 204)
        platform.notices.settle(grant.f_connection_id)
        later.add_task(_revoke_there, request, grant, row)

    return api


def open_router() -> APIRouter:
    api = APIRouter(prefix=PREFIX)

    @api.get("/oauth/callback", status_code=303, response_class=RedirectResponse)
    def return_from_authorization_server(
        request: Request,
        state: Annotated[str, Query()] = "",
        code: Annotated[str | None, Query()] = None,
        iss: Annotated[str | None, Query()] = None,
        error: Annotated[str | None, Query()] = None,
    ) -> Response:
        platform = request.app.state
        settings = platform.settings
        if not settings.oauth:
            raise client.unavailable(client.NO_PUBLIC_URL)
        query = {"state": state, "code": code, "iss": iss, "error": error}
        given = {name: value for name, value in query.items() if value is not None}
        back, cookie = flow.finish(settings, platform.engine, platform.outbound, given, request.cookies)
        if back.result == flow.SUCCEEDED:
            platform.audit.record(request, audit.user(back.actor), audit.AUTHORIZE, back.row, 303)
            platform.notices.settle(back.row.f_connection_id)
        elif back.result == CLIENT_REJECTED:
            # The user cannot do anything about it.
            platform.notices.tell(back.row.f_connection_id, grants.SHARED)
        response = RedirectResponse(settings.studio_url + back.path, 303)
        # This address has the code in it.
        response.headers["Referrer-Policy"] = "no-referrer"
        response.headers["Cache-Control"] = "no-store"
        if cookie:
            response.delete_cookie(cookie, **_cookie(request))
        return response

    @api.get("/oauth/client-metadata.json")
    def show_client_metadata(request: Request) -> dict:
        settings = request.app.state.settings
        if not settings.client_metadata_document:
            raise RequestError(404, RESOURCE_NOT_FOUND, "Not found.")
        return registration.document(settings)

    return api


def _cookie(request: Request) -> dict[str, Any]:
    back = urlsplit(registration.redirect_uri(request.app.state.settings))
    # Lax: it is sent when the authorization server sends the browser back.
    return {"path": back.path, "secure": back.scheme == "https", "httponly": True, "samesite": "lax"}
