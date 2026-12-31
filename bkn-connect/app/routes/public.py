# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The public API, ``/api/bkn-connect/v1``, for a signed-in user of Studio. No answer has a secret."""

from __future__ import annotations

import dataclasses
from typing import Annotated, Any, Literal
from urllib.parse import urlsplit

from fastapi import APIRouter, Depends, Query, Request

from .. import audit, authz, caller, connections
from ..auth_types import AUTH_TYPES
from ..errors import FORBIDDEN, RESOURCE_NOT_FOUND, RequestError
from .shared import Body, ConnectionId, ItemsBody, items_of, time_text

PREFIX = "/api/bkn-connect/v1"


class StaticItemsBody(Body):
    static_items: ItemsBody


def _shown_address(connection: authz.Connection) -> str:
    # The addresses of older MCP servers can have a credential in the query.
    return urlsplit(connection.row.f_address)._replace(query="").geturl()


def _entry(request: Request, connection: authz.Connection) -> dict[str, Any]:
    row = connection.row
    now = AUTH_TYPES[row.f_auth_type].state(row, request.app.state.settings.secret_keys)
    return {
        "id": row.f_connection_id,
        "name": row.f_name,
        "type": row.f_type,
        "auth_type": row.f_auth_type,
        "address": _shown_address(connection),
        "state": now.state,
        "reason": now.reason,
        "references": [
            {"resource_type": r.f_resource_type, "resource_id": r.f_resource_id, "slot": r.f_slot}
            for r in connection.references
        ],
        "operations": connection.operations,
        "create_time": time_text(row.f_created_at),
        "update_time": time_text(row.f_updated_at),
    }


def _details(request: Request, connection: authz.Connection) -> dict[str, Any]:
    row = connection.row
    try:
        creator = request.app.state.peers.names([row.f_created_by]).get(row.f_created_by)
    except RequestError:
        creator = None  # Not worth failing for.
    return {
        **_entry(request, connection),
        "verify_tls": row.f_verify_tls,
        "creator": {"id": row.f_created_by, "name": creator},
        "last_test": row.f_tested_at and {"time": time_text(row.f_tested_at), "error": row.f_test_error},
        "rejected_time": time_text(row.f_rejected_at),
        **AUTH_TYPES[row.f_auth_type].shown(row),
    }


def _find(request: Request, user: str, connection_id: str) -> authz.Connection:
    state = request.app.state
    for connection in authz.connections(state.engine, state.peers, user, connection_id):
        return connection
    raise RequestError(404, RESOURCE_NOT_FOUND, "There is no such connection.")


def _forbidden() -> RequestError:
    return RequestError(403, FORBIDDEN, "You do not have the permission for this on the connection.")


def router() -> APIRouter:
    api = APIRouter(prefix=PREFIX, dependencies=[Depends(caller.signed_in_user)])

    @api.get("/connections")
    def list_connections(
        request: Request,
        user: caller.User,
        keyword: Annotated[str, Query(max_length=255)] = "",
        state: Annotated[Literal["ready", "incomplete", "invalid"] | None, Query()] = None,
        sort: Annotated[Literal["name", "create_time", "update_time"], Query()] = "update_time",
        direction: Annotated[Literal["asc", "desc"], Query()] = "desc",
    ) -> dict:
        platform = request.app.state
        keyword = keyword.strip().casefold()
        entries = [
            _entry(request, connection)
            for connection in authz.connections(platform.engine, platform.peers, user)
            if authz.VIEW in connection.operations
        ]
        entries = [
            entry
            for entry in entries
            # Not in the whole address: whoever may see the connection could guess its query that way.
            if (keyword in entry["name"].casefold() or keyword in entry["address"].casefold())
            and state in (None, entry["state"])
        ]
        # Studio merges this with a list of Vega's, so the order is Vega's: names by code point, times
        # by millisecond, and among equals the id in the same direction.
        entries.sort(key=lambda entry: (entry[sort], entry["id"]), reverse=direction == "desc")
        return {"entries": entries, "total": len(entries)}

    @api.get("/connections/{connection_id}")
    def show_connection(request: Request, user: caller.User, connection_id: ConnectionId) -> dict:
        connection = _find(request, user, connection_id)
        if authz.VIEW not in connection.operations:
            raise _forbidden()
        return _details(request, connection)

    @api.put("/connections/{connection_id}/static-items")
    def replace_static_items(
        request: Request, user: caller.User, connection_id: ConnectionId, body: StaticItemsBody
    ) -> dict:
        platform = request.app.state
        connection = _find(request, user, connection_id)
        record = platform.audit.record
        if authz.MODIFY not in connection.operations:
            record(request, audit.user(user), audit.REPLACE_CREDENTIAL, connection.row, 403)
            raise _forbidden()
        row, replaced = connections.change(
            platform.engine,
            platform.settings.secret_keys,
            connection_id,
            connection.service,
            user,
            items=items_of(body.static_items),
        )
        if replaced:
            record(request, audit.user(user), audit.REPLACE_CREDENTIAL, row, 200)
        return _details(request, dataclasses.replace(connection, row=row))

    return api
