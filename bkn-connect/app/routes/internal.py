# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The internal API, ``/api/bkn-connect/in/v1``. The gateway does not route it.

Every request names the calling service and proves it with that service's key.
"""

from __future__ import annotations

import hmac
import re
from datetime import UTC, datetime
from typing import Annotated, Literal
from urllib.parse import urlsplit

from fastapi import APIRouter, Depends, Header, Path, Query, Request, Response
from pydantic import AfterValidator, BaseModel, ConfigDict, Field, model_validator
from pydantic_core import PydanticCustomError

from .. import connections, material, references
from ..auth_types import AUTH_TYPES, Item, Material
from ..connections import NewConnection, Resource
from ..errors import UNAUTHORIZED, RequestError
from ..resource_types import RESOURCE_TYPES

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


def _registered(registry: dict) -> AfterValidator:
    def check(value: str) -> str:
        if value not in registry:
            raise PydanticCustomError("not_supported", "not supported")
        return value

    return AfterValidator(check)


def _slot_exists(resource_type: str, slot: str) -> None:
    if slot not in RESOURCE_TYPES[resource_type].slots:
        raise PydanticCustomError("unknown_slot", "unknown slot")


def _http_address(value: str) -> str:
    try:
        url = urlsplit(value)
        valid = url.scheme in ("http", "https") and bool(url.hostname) and url.port != 0
    except ValueError:
        valid = False
    # A credential in the address would be stored and shown in clear.
    if not valid or url.fragment or "@" in url.netloc or re.search(r"[\s\x00-\x1f\x7f]", value):
        raise PydanticCustomError("not_an_http_address", "not an HTTP address")
    return value


# Ids, account names and keys are compared as they are and stored in ASCII columns.
Ascii = Annotated[str, Field(min_length=1, max_length=128, pattern=r"^[!-~]+$")]
Uuid = Annotated[str, Field(pattern=r"^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$")]
Name = Annotated[str, Field(min_length=1, max_length=255, pattern=r"^[^\x00-\x1f\x7f]+$")]
ResourceTypeId = Annotated[str, _registered(RESOURCE_TYPES)]
AuthTypeId = Annotated[str, _registered(AUTH_TYPES)]

ConnectionId = Annotated[Uuid, Path()]
# The user whose request the calling service handles. Recorded, not checked: the service is trusted.
Account = Annotated[Ascii, Header(alias="X-Account-Id")]


class Body(BaseModel):
    model_config = ConfigDict(extra="forbid", hide_input_in_errors=True)


class ResourceBody(Body):
    type: ResourceTypeId
    id: Ascii
    slot: str

    @model_validator(mode="after")
    def _check_slot(self):
        _slot_exists(self.type, self.slot)
        return self

    def of(self, service: str) -> Resource:
        return Resource(service, self.type, self.id, self.slot)


class ItemBody(Body):
    place: Literal["header", "query"] = Field(alias="in")
    name: Annotated[str, Field(min_length=1, max_length=256)]
    value: Annotated[str, Field(min_length=1, max_length=8192)] | None = Field(default=None, repr=False)


ItemsBody = Annotated[list[ItemBody], Field(min_length=1, max_length=32)]


def _items(items: list[ItemBody]) -> list[Item]:
    return [Item(item.place, item.name, item.value) for item in items]


class CreateBody(Body):
    name: Name
    address: Annotated[str, Field(max_length=2048), AfterValidator(_http_address)]
    verify_tls: bool = True
    auth_type: AuthTypeId
    static_items: ItemsBody = Field(default_factory=list)
    resource: ResourceBody


class ChangeBody(Body):
    name: Name | None = None
    verify_tls: bool | None = None
    static_items: ItemsBody | None = None


class MaterialBody(Body):
    target: Annotated[str, Field(max_length=2048)]
    resource: ResourceBody
    kn_id: Ascii | None = None
    purpose: Literal["call", "test"] = "call"


class InvalidateBody(MaterialBody):
    generation: Annotated[int, Field(ge=0)]
    status: Literal[401, 403]
    challenge: str = Field(default="", max_length=2048, repr=False)


class TestResultBody(Body):
    generation: Annotated[int, Field(ge=0)]
    error: Literal["credential_rejected", "scope_insufficient", "forbidden", "protocol_error"] | None


class ReferenceBody(Body):
    connection_id: Uuid
    resource_type: ResourceTypeId
    resource_id: Ascii
    slot: str

    @model_validator(mode="after")
    def _check_slot(self):
        _slot_exists(self.resource_type, self.slot)
        return self

    def of(self, service: str) -> Resource:
        return Resource(service, self.resource_type, self.resource_id, self.slot)


class ReconcileBody(Body):
    references: Annotated[list[ReferenceBody], Field(max_length=20_000)]


def _time(value: datetime | None) -> str | None:
    return value and value.replace(tzinfo=UTC).isoformat().replace("+00:00", "Z")


def _material(response: Response, issued: Material) -> dict:
    response.headers["Cache-Control"] = "no-store"
    return {
        "generation": issued.generation,
        "headers": issued.headers,
        "query": issued.query,
        "expires_at": _time(issued.expires_at),
    }


def router() -> APIRouter:
    api = APIRouter(prefix=PREFIX, dependencies=[Depends(calling_service)])

    @api.post("/connections", status_code=201)
    def create_connection(
        request: Request,
        response: Response,
        service: CallingService,
        account: Account,
        idempotency_key: Annotated[Ascii, Header()],
        body: CreateBody,
    ) -> dict:
        state = request.app.state
        new = NewConnection(
            body.name, body.address, body.verify_tls, body.auth_type, _items(body.static_items)
        )
        connection_id, is_new = connections.create(
            state.engine, state.settings.secret_keys, new, body.resource.of(service), idempotency_key, account
        )
        response.status_code = 201 if is_new else 200
        return {"id": connection_id}

    @api.patch("/connections/{connection_id}")
    def change_connection(
        request: Request,
        service: CallingService,
        account: Account,
        connection_id: ConnectionId,
        body: ChangeBody,
    ) -> dict:
        state = request.app.state
        keys = state.settings.secret_keys
        row = connections.change(
            state.engine,
            keys,
            connection_id,
            service,
            account,
            name=body.name,
            verify_tls=body.verify_tls,
            items=None if body.static_items is None else _items(body.static_items),
        )
        now = AUTH_TYPES[row.f_auth_type].state(row, keys)
        return {
            "id": connection_id,
            "generation": row.f_generation,
            "state": now.state,
            "reason": now.reason,
        }

    @api.post("/connections/{connection_id}/material")
    def issue_material(
        request: Request,
        response: Response,
        service: CallingService,
        connection_id: ConnectionId,
        body: MaterialBody,
    ) -> dict:
        state = request.app.state
        issued = material.issue(
            state.engine, state.settings.secret_keys, connection_id, body.resource.of(service), body.target
        )
        return _material(response, issued)

    @api.post("/connections/{connection_id}/invalidate")
    def invalidate_material(
        request: Request,
        response: Response,
        service: CallingService,
        connection_id: ConnectionId,
        body: InvalidateBody,
    ) -> dict:
        state = request.app.state
        issued = material.reject(
            state.engine,
            state.settings.secret_keys,
            connection_id,
            body.resource.of(service),
            body.target,
            body.generation,
            body.status,
        )
        return _material(response, issued)

    @api.post("/connections/{connection_id}/test-result")
    def record_test_result(
        request: Request, service: CallingService, connection_id: ConnectionId, body: TestResultBody
    ) -> dict:
        recorded = material.record_test(
            request.app.state.engine, connection_id, service, body.generation, body.error
        )
        return {"recorded": recorded}

    @api.put("/references", status_code=204)
    def put_reference(request: Request, service: CallingService, body: ReferenceBody) -> None:
        references.add(request.app.state.engine, body.connection_id, body.of(service))

    @api.delete("/references", status_code=204)
    def delete_references(
        request: Request,
        service: CallingService,
        resource_type: Annotated[ResourceTypeId, Query()],
        resource_id: Annotated[Ascii, Query()],
        slot: Annotated[Ascii | None, Query()] = None,
        connection_id: Annotated[Uuid | None, Query()] = None,
    ) -> None:
        references.remove(
            request.app.state.engine,
            service,
            resource_type,
            resource_id,
            slot=slot,
            connection_id=connection_id,
        )

    @api.get("/references/states")
    def list_reference_states(
        request: Request,
        service: CallingService,
        resource_type: Annotated[ResourceTypeId | None, Query()] = None,
        resource_id: Annotated[list[Ascii] | None, Query(max_length=200)] = None,
    ) -> dict:
        state = request.app.state
        entries = []
        for row in references.listed(state.engine, service, resource_type, resource_id or ()):
            now = AUTH_TYPES[row.f_auth_type].state(row, state.settings.secret_keys)
            entries.append(
                {
                    "connection_id": row.f_connection_id,
                    "resource_type": row.f_resource_type,
                    "resource_id": row.f_resource_id,
                    "slot": row.f_slot,
                    "auth_type": row.f_auth_type,
                    "state": now.state,
                    "reason": now.reason,
                }
            )
        return {"entries": entries}

    @api.post("/references/reconcile")
    def reconcile_references(request: Request, service: CallingService, body: ReconcileBody) -> dict:
        added, removed, refused = references.reconcile(
            request.app.state.engine, service, [(r.connection_id, r.of(service)) for r in body.references]
        )
        return {
            "added": added,
            "removed": removed,
            "refused": [
                {
                    "connection_id": connection_id,
                    "resource_type": resource.type,
                    "resource_id": resource.id,
                    "slot": resource.slot,
                }
                for connection_id, resource in refused
            ],
        }

    return api
