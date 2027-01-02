# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The internal API, ``/api/bkn-connect/in/v1``. The gateway does not route it.

Every request names the calling service and proves it with that service's key.
"""

from __future__ import annotations

import hmac
from functools import partial
from typing import Annotated, Literal

from fastapi import APIRouter, Depends, Header, Query, Request, Response
from pydantic import AfterValidator, Field, model_validator
from pydantic_core import PydanticCustomError

from .. import audit, connections, db, material, references
from ..auth_types import AUTH_TYPES, Call, Material
from ..caller import caller_of
from ..connections import NewConnection, Resource
from ..errors import UNAUTHORIZED, RequestError
from ..oauth import grants
from ..resource_types import RESOURCE_TYPES
from .shared import Body, ConnectionId, ItemsBody, Uuid, http_address, items_of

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


# Ids, account names and keys are compared as they are and stored in ASCII columns.
Ascii = Annotated[str, Field(min_length=1, max_length=128, pattern=r"^[!-~]+$")]
Name = Annotated[str, Field(min_length=1, max_length=255, pattern=r"^[^\x00-\x1f\x7f]+$")]
ResourceTypeId = Annotated[str, _registered(RESOURCE_TYPES)]
AuthTypeId = Annotated[str, _registered(AUTH_TYPES)]

# The user whose request the calling service handles. Recorded, not checked: the service is trusted.
Account = Annotated[Ascii, Header(alias="X-Account-Id")]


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


class CreateBody(Body):
    name: Name
    address: Annotated[str, Field(max_length=2048), AfterValidator(http_address)]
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


def _call(request: Request, service: str, connection_id: str, body: MaterialBody) -> Call:
    state = request.app.state
    row = material.find(state.engine, connection_id, body.resource.of(service), body.target)
    # Whoever edits a resource or tests a connection sees what comes of it.
    seen = body.purpose == "test" or body.resource.slot not in RESOURCE_TYPES[row.f_type].public_slots
    return Call(
        row,
        caller_of(request, body.kn_id),
        state.engine,
        state.settings,
        state.outbound,
        tell=(lambda holder: None) if seen else partial(state.notices.tell, connection_id),
        settle=partial(state.notices.settle, connection_id),
    )


def _material(response: Response, issued: Material) -> dict:
    response.headers["Cache-Control"] = "no-store"
    return {
        "generation": issued.generation,
        "headers": issued.headers,
        "query": issued.query,
        "expires_at": db.time_text(issued.expires_at),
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
            body.name, body.address, body.verify_tls, body.auth_type, items_of(body.static_items)
        )
        connection, is_new = connections.create(
            state.engine, state.settings.secret_keys, new, body.resource.of(service), idempotency_key, account
        )
        if is_new:
            state.audit.record(request, audit.sent_by(service, account), audit.CREATE, connection, 201)
        response.status_code = 201 if is_new else 200
        return {"id": connection.f_connection_id}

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
        row, replaced = connections.change(
            state.engine,
            keys,
            connection_id,
            service,
            account,
            name=body.name,
            verify_tls=body.verify_tls,
            items=None if body.static_items is None else items_of(body.static_items),
        )
        if replaced:
            actor = audit.sent_by(service, account)
            state.audit.record(request, actor, audit.REPLACE_CREDENTIAL, row, 200)
            state.notices.settle(connection_id)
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
        return _material(response, material.issue(_call(request, service, connection_id, body)))

    @api.post("/connections/{connection_id}/invalidate")
    def invalidate_material(
        request: Request,
        response: Response,
        service: CallingService,
        connection_id: ConnectionId,
        body: InvalidateBody,
    ) -> dict:
        call = _call(request, service, connection_id, body)
        return _material(response, material.reject(call, body.generation, body.status, body.challenge))

    @api.post("/connections/{connection_id}/test-result")
    def record_test_result(
        request: Request, service: CallingService, connection_id: ConnectionId, body: TestResultBody
    ) -> dict:
        state = request.app.state
        recorded = material.record_test(state.engine, connection_id, service, body.generation, body.error)
        if recorded:
            state.notices.settle(connection_id)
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
        account: Annotated[Ascii | None, Header(alias="X-Account-Id")] = None,
    ) -> None:
        state = request.app.state
        lost, deleted = references.remove(
            state.engine,
            service,
            resource_type,
            resource_id,
            slot=slot,
            connection_id=connection_id,
        )
        for connection in deleted:
            state.audit.record(request, audit.sent_by(service, account), audit.DELETE, connection, 204)
        for lost_id in lost:
            state.notices.settle(lost_id)

    @api.get("/references/states")
    def list_reference_states(
        request: Request,
        service: CallingService,
        resource_type: Annotated[ResourceTypeId | None, Query()] = None,
        resource_id: Annotated[list[Ascii] | None, Query(max_length=200)] = None,
    ) -> dict:
        state = request.app.state
        entries, counts = [], grants.counts(state.engine)
        for row in references.listed(
            state.engine, service=service, resource_type=resource_type, ids=resource_id or ()
        ):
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
                    "grant_count": counts.get(row.f_connection_id, 0),
                }
            )
        return {"entries": entries}

    @api.post("/references/reconcile")
    def reconcile_references(request: Request, service: CallingService, body: ReconcileBody) -> dict:
        state = request.app.state
        added, removed, refused, deleted = references.reconcile(
            state.engine, service, [(r.connection_id, r.of(service)) for r in body.references]
        )
        for connection in deleted:
            state.audit.record(request, audit.sent_by(service, None), audit.DELETE, connection, 200)
        for lost_id in removed:
            state.notices.settle(lost_id)
        return {
            "added": added,
            "removed": len(removed),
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
