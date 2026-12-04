"""The what-if routes of the analysis canvas.

A stage (laying out the path, building the model, playing how each side
answers) is started here and runs in the background; the page reads where it
has got to, follows it as events, or stops it. Working a model out for a few
sets of values, which calls no AI, is answered at once. Each runs as the caller
on one knowledge network, which the caller must be able to read.
"""

from __future__ import annotations

import asyncio
import json
import time
from typing import Any

from fastapi import APIRouter, Body, Depends, Request
from fastapi.responses import StreamingResponse
from sqlalchemy.ext.asyncio import AsyncSession

from app.auth import Account
from app.config import config
from app.core import llm
from app.core.whatif import runs
from app.core.whatif.compute import SandboxError, current_caller
from app.db import SessionLocal, get_session
from app.errors import bad_request, err, not_found
from app.model_manager import resolve_authorized_model
from app.models import TaskRow
from app.public_auth import authorize_execution, get_public_account, get_served_agent
from app.commons.i18n import whatif as wi

router = APIRouter()

_TERMINAL = ("succeeded", "failed")
# How often a follower looks for news; the run writes at most once a second.
_POLL_S = 1.0


async def _owned(session: AsyncSession, run_id: str, account: Account) -> TaskRow:
    row = await session.get(TaskRow, run_id)
    # Someone else's run, or a task that is not a what-if stage, answers as missing.
    if row is None or row.f_account_id != account.account_id or row.f_agent_id not in runs.STAGE_AGENTS.values():
        raise not_found("run", run_id)
    return row


async def _read_again(session: AsyncSession, run_id: str, account: Account) -> TaskRow:
    """The run as it is now. Its row is written in the run's own sessions, and
    MariaDB's repeatable read keeps this request's first snapshot, so the
    request's transaction is ended before the row is read again."""
    await session.commit()
    session.expire_all()
    return await _owned(session, run_id, account)


@router.post("/whatif/runs")
async def start_run(
    head_request: Request,
    body: dict[str, Any] = Body(...),
    account: Account = Depends(get_public_account),
    session: AsyncSession = Depends(get_session),
):
    """Starts a stage. The body: stage (plan, build, game), kn (the network's
    structure), question, card (the what-if card it is for), model_id (the
    model picked, optional) and the stage's input: previous and feedback for
    plan, path for build, game {model, values, base, today, record} for game."""
    req = runs.stage_input(body)
    if isinstance(req, str):
        raise bad_request("BknAgent.Whatif.Invalid", reason=req)
    agent = await get_served_agent(session, runs.STAGE_AGENTS[req.stage])
    if agent is None or agent.status != "published":
        raise not_found("agent", runs.STAGE_AGENTS[req.stage])
    await authorize_execution(account, req.kn["id"])
    model_id = body.get("model_id")
    model_name = (await resolve_authorized_model(model_id)).model_name if isinstance(model_id, str) and model_id else ""
    # x-bkn-agent-thinking-mode turns the model's reasoning on or off for the run, as for tasks.
    thinking_token = llm.set_thinking_mode(head_request.headers.get("x-bkn-agent-thinking-mode", ""))
    try:
        run_id = await runs.start(agent, req, body, current_caller(account.account_id, account.account_type), model_name)
    finally:
        llm.reset_thinking_mode(thinking_token)
    return runs.view(await _read_again(session, run_id, account))


@router.get("/whatif/runs/{run_id}")
async def get_run(
    run_id: str,
    account: Account = Depends(get_public_account),
    session: AsyncSession = Depends(get_session),
):
    return runs.view(await _owned(session, run_id, account))


@router.post("/whatif/runs/{run_id}/cancel")
async def cancel_run(
    run_id: str,
    account: Account = Depends(get_public_account),
    session: AsyncSession = Depends(get_session),
):
    row = await _owned(session, run_id, account)
    if row.f_status not in _TERMINAL and not runs.stop(run_id):
        # Not running in this process: it was lost with an earlier one.
        row.f_status, row.f_failure_detail = "failed", runs.STOPPED
        await session.commit()
    await asyncio.sleep(0)
    return runs.view(await _read_again(session, run_id, account))


@router.get("/whatif/runs/{run_id}/events")
async def follow_run(
    run_id: str,
    account: Account = Depends(get_public_account),
    session: AsyncSession = Depends(get_session),
):
    """Server-sent events: `snapshot` with the run as it is, first at once and
    then whenever it changes, and `terminal` with the run as it ended. A
    comment line goes out when it is quiet, for a proxy not to cut it."""
    await _owned(session, run_id, account)

    async def events():
        seen = None
        quiet_since = time.monotonic()
        while True:
            async with SessionLocal() as reading:
                row = await reading.get(TaskRow, run_id)
                if row is None:
                    return
                view = runs.view(row)
            if view["status"] in _TERMINAL:
                yield _event("terminal", view)
                return
            if view["update_time"] != seen:
                seen = view["update_time"]
                quiet_since = time.monotonic()
                yield _event("snapshot", view)
            elif time.monotonic() - quiet_since >= config.SSE_HEARTBEAT_S > 0:
                quiet_since = time.monotonic()
                yield ": ping\n\n"
            await asyncio.sleep(_POLL_S)

    return StreamingResponse(
        events(),
        media_type="text/event-stream",
        headers={"Cache-Control": "no-cache", "X-Accel-Buffering": "no"},
    )


def _event(name: str, data: dict) -> str:
    return f"event: {name}\ndata: {json.dumps(data, ensure_ascii=False)}\n\n"


@router.post("/whatif/read")
async def read(
    body: dict[str, Any] = Body(...),
    account: Account = Depends(get_public_account),
):
    """Reads queries as a model reads them, with the same limits: {kn_id, queries: {name:
    cypher}} gives {rows: {name: count}, data: {name: [row]}}. For the rows a figure comes from,
    and a query the AI only looked with, run again."""
    kn_id = body.get("kn_id")
    queries = body.get("queries")
    if not isinstance(kn_id, str) or not kn_id or not isinstance(queries, dict):
        raise bad_request("BknAgent.Whatif.Invalid", reason=wi.text("api.read.1"))
    await authorize_execution(account, kn_id)
    try:
        return await runs.read(current_caller(account.account_id, account.account_type), kn_id, queries)
    except SandboxError as error:
        raise _compute_error(error) from None


@router.post("/whatif/compute")
async def compute(
    body: dict[str, Any] = Body(...),
    account: Account = Depends(get_public_account),
):
    """Works a model out for each set of values: {kn_id, model: {queries, code,
    params}, scenarios: [values]} gives {rows, results: [{output, result, ms}
    or {error, kind}]}."""
    kn_id = body.get("kn_id")
    model = body.get("model")
    scenarios = body.get("scenarios")
    if not isinstance(kn_id, str) or not kn_id or not isinstance(model, dict) or not isinstance(scenarios, list):
        raise bad_request("BknAgent.Whatif.Invalid", reason=wi.text("api.compute.1"))
    await authorize_execution(account, kn_id)
    try:
        return await runs.compute(current_caller(account.account_id, account.account_type), kn_id, model, scenarios)
    except SandboxError as error:
        raise _compute_error(error) from None


def _compute_error(error: SandboxError):
    # What the model or the queries got wrong is the request's; the rest is access or the platform.
    status = 422 if error.kind in ("query", "result") else 403 if error.kind == "access" else 503
    return err(status, "BknAgent.Whatif.Compute", reason=str(error), kind=error.kind)
