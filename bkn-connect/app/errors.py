# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The platform's error response: ``error_code``, ``message`` and ``trace_id``.

Nothing from the request is repeated in it. A request may carry credentials, and FastAPI's own
validation errors quote the rejected value.
"""

from __future__ import annotations

from typing import Any

from fastapi import FastAPI, Request
from fastapi.exceptions import RequestValidationError
from fastapi.responses import JSONResponse
from starlette.exceptions import HTTPException

INVALID_PARAMETER = "INVALID_PARAMETER"
UNAUTHORIZED = "UNAUTHORIZED"
FORBIDDEN = "FORBIDDEN"
RESOURCE_NOT_FOUND = "RESOURCE_NOT_FOUND"
METHOD_NOT_ALLOWED = "METHOD_NOT_ALLOWED"
INTERNAL_ERROR = "INTERNAL_ERROR"
IDEMPOTENCY_CONFLICT = "IDEMPOTENCY_CONFLICT"
REFERENCE_NOT_FOUND = "REFERENCE_NOT_FOUND"
REFERENCE_CONFLICT = "REFERENCE_CONFLICT"
TARGET_NOT_ALLOWED = "TARGET_NOT_ALLOWED"
CREDENTIAL_INVALID = "CREDENTIAL_INVALID"
AUTHORIZATION_REQUIRED = "AUTHORIZATION_REQUIRED"
IDENTITY_MISSING = "IDENTITY_MISSING"
IDP_UNREACHABLE = "IDP_UNREACHABLE"
KEY_MISSING = "KEY_MISSING"
IDENTITY_UNAVAILABLE = "IDENTITY_UNAVAILABLE"
OAUTH_UNAVAILABLE = "OAUTH_UNAVAILABLE"
CONFIRMATION_REQUIRED = "CONFIRMATION_REQUIRED"
SETTINGS_CHANGED = "SETTINGS_CHANGED"
DISCOVERY_FAILED = "DISCOVERY_FAILED"
REGISTRATION_FAILED = "REGISTRATION_FAILED"


class RequestError(Exception):
    """An answer other than success. ``extra``: further fields of the body."""

    def __init__(self, status: int, code: str, message: str, **extra: Any):
        super().__init__(message)
        self.status = status
        self.code = code
        self.message = message
        self.extra = extra


def invalid_parameter(field: str, reason: str) -> RequestError:
    """For what a type cannot check, in the form of the framework's validation errors."""
    details = [{"field": field, "reason": reason}]
    return RequestError(400, INVALID_PARAMETER, f"Invalid parameter: {field}", details=details)


def reference_not_found() -> RequestError:
    # The same for a connection of another service: that it exists is not the caller's business.
    return RequestError(404, REFERENCE_NOT_FOUND, "This service has no such reference to the connection.")


def _response(request: Request, status: int, code: str, message: str, **extra: Any) -> JSONResponse:
    request.state.error_code = code  # for the request log
    body = {"error_code": code, "message": message, "trace_id": request.state.trace_id, **extra}
    return JSONResponse(body, status_code=status)


def _field(error: dict[str, Any]) -> str:
    return ".".join(str(part) for part in error["loc"] if part != "body") or "body"


def install(app: FastAPI) -> None:
    @app.exception_handler(RequestError)
    async def request_error(request: Request, exc: RequestError) -> JSONResponse:
        return _response(request, exc.status, exc.code, exc.message, **exc.extra)

    @app.exception_handler(RequestValidationError)
    async def validation_error(request: Request, exc: RequestValidationError) -> JSONResponse:
        # Only where and what kind: the messages, too, can quote the value.
        details = [{"field": _field(e), "reason": e["type"]} for e in exc.errors()]
        fields = ", ".join(dict.fromkeys(d["field"] for d in details))
        return _response(request, 400, INVALID_PARAMETER, f"Invalid parameter: {fields}", details=details)

    @app.exception_handler(HTTPException)
    async def http_error(request: Request, exc: HTTPException) -> JSONResponse:
        if exc.status_code == 404:
            return _response(request, 404, RESOURCE_NOT_FOUND, "Not found.")
        if exc.status_code == 405:
            return _response(request, 405, METHOD_NOT_ALLOWED, "Method not allowed.")
        code = INVALID_PARAMETER if exc.status_code < 500 else INTERNAL_ERROR
        return _response(request, exc.status_code, code, "The request could not be processed.")
