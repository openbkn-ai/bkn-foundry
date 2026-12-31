# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""``x-trace-id`` on every response, one log line per request, and the answer to an unexpected error.

The log line has the path without its query: an OAuth callback carries the authorization code there.
"""

from __future__ import annotations

import logging
import re
import secrets
import time

from fastapi import FastAPI, Request, Response
from fastapi.responses import JSONResponse

from .errors import INTERNAL_ERROR

log = logging.getLogger("bkn_connect")

TRACE_HEADER = "x-trace-id"
_TRACE_ID = re.compile(r"[0-9a-f]{32}")


def _valid(value: str | None) -> str | None:
    value = (value or "").strip().lower()
    return value if _TRACE_ID.fullmatch(value) and value != "0" * 32 else None


def trace_id_of(request: Request) -> str:
    """The caller's trace, from ``x-trace-id`` or W3C ``traceparent``, or a new one."""
    parent = request.headers.get("traceparent", "").strip().split("-")
    return (
        _valid(request.headers.get(TRACE_HEADER))
        or (_valid(parent[1]) if len(parent) == 4 else None)
        or secrets.token_hex(16)
    )


def install(app: FastAPI) -> None:
    @app.middleware("http")
    async def trace(request: Request, call_next) -> Response:
        trace_id = request.state.trace_id = trace_id_of(request)
        started = time.monotonic()
        try:
            response = await call_next(request)
        except Exception as exc:
            # The type only: a message may quote what was being processed.
            frame = _last_frame(exc)
            log.error("request failed trace_id=%s error=%s at=%s", trace_id, type(exc).__name__, frame)
            request.state.error_code = INTERNAL_ERROR
            body = {"error_code": INTERNAL_ERROR, "message": "Internal error.", "trace_id": trace_id}
            response = JSONResponse(body, status_code=500)
        response.headers[TRACE_HEADER] = trace_id
        if not request.url.path.startswith("/health/"):
            log.info(
                "%s %s %d %s %dms trace_id=%s",
                request.method,
                request.url.path,
                response.status_code,
                getattr(request.state, "error_code", "-"),
                (time.monotonic() - started) * 1000,
                trace_id,
            )
        return response


def _last_frame(exc: BaseException) -> str:
    tb = exc.__traceback__
    while tb and tb.tb_next:
        tb = tb.tb_next
    return f"{tb.tb_frame.f_code.co_filename}:{tb.tb_lineno}" if tb else "unknown"
