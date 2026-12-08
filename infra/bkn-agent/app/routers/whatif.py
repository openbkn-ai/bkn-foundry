"""The what-if routes of the analysis canvas.

A stage (laying out the path, building the model, playing how each side
answers) is started here and runs in the background; the page reads where it
has got to, follows it as events, or stops it. Working a model out for a few
sets of values, which calls no AI, is answered at once. Each runs as the caller
on one knowledge network, which the caller must be able to read.

What-ifs are an Enterprise feature: below it every route here answers 403
``BknAgent.Whatif.EditionRequired``, before anything else is checked.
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
from app.core.whatif import runs, spec
from app.core.whatif.compute import SandboxError, current_caller
from app.db import SessionLocal, get_session
from app.errors import bad_request, err, forbidden, not_found
from app.extension import enterprise
from app.model_manager import resolve_authorized_model
from app.models import TaskRow
from app.public_auth import authorize_execution, get_public_account, get_served_agent
from app.commons.i18n import whatif as wi


def _enterprise_only() -> None:
    # The licence is asked on every request, so a change takes effect without a restart.
    if not enterprise():
        raise forbidden("BknAgent.Whatif.EditionRequired")


router = APIRouter(dependencies=[Depends(_enterprise_only)])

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
    plan, path for build, game {model, values, base, today, record, objects?} for game,
    objects binding the game to those objects as /whatif/compute does; objects for a model
    without that parameter are refused (400) before any run starts.

    build also takes, each optional: capabilities (string[]; "objects" says the page takes
    a model with an objects parameter, which the builder may then write and is asked for);
    objects (1 to 500 text codes, refused with 400 otherwise: the objects the model is built
    for, which also says capabilities has "objects"; its objects parameter's default becomes
    them, and the build reads and tries the model with them); base_model (a what-if card's
    model to start from: queries at most 6 of at most 4000 characters each, code at most
    30000 characters, params that hold; one that does not is ignored; its generic is kept
    when it holds). A request without them builds as before.

    A model built with an objects parameter carries generic when the builder wrote one that
    holds: the question as asked, with all that names its objects replaced by exactly one
    {objects}, at most 400 characters, for the page to fill in with the objects a card is
    run for. question stays the user's own words.

    "values" in capabilities says the page fills in the values of the scenario shown. The
    model may then carry templates {question?, steps?: {step id: {label?, does?}}}: the
    question, and the label or does of a step, with the values of its number, choice or
    text parameters (never the objects parameter) written as placeholders {name}, name
    matching [A-Za-z_][A-Za-z0-9_]{0,39}; templates.question has at least one and no
    {objects}, and steps lists only fields with one. generic may then carry them as well.
    A value is put in once, in one pass, with no unit or thousands separator: a whole number
    as it is (1234567890123), another to 12 significant digits and not in exponent form
    (0.1 + 0.2 is 0.3, 0.00005 is 0.00005), choice and text as they are; a name that is no
    value parameter's, and {objects},
    stay as they are; with objects, the values first, then {objects}. Each template with the
    defaults put in is its plain text (question, and the step in path, which has no
    placeholder) as sameText compares them: after NFKC, without white space (as a
    JavaScript regular expression reads it), without thousands commas between digits
    (0-9), and without the trailing zeros of decimals (3.70 is 3.7, 20.0 is 20).
    The page keeps only templates that hold so, and shows a text filled in only where a
    value differs from its default. Without "values" nothing of this is asked for or
    given, and generic has no placeholder but {objects}.

    checks may also say that objects of the model's objects parameter were not found by
    its key, and that the model fails when its objects have no records in the data.

    "settled" in capabilities says the page tells a change to facts already settled apart.
    The builder is asked whether the change is one (a game that has ended, prices of a time
    gone by) and the model may then carry settled: why, at most 200 characters. No side can
    answer such a change: a game on a model with settled fails at once with why, and a game
    on any model fails with why when its AI finds no side left to answer the change.

    The progress of plan and build carries guidance {skills: [{id, name}]} when the network's
    Skills for the question were read (Professional edition) and given to the AI."""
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
    cypher}, objects?} gives {rows: {name: count}, data: {name: [row]}, read_at}. objects (1 to
    500 codes, all text or all numbers) go to every query as the Cypher parameter $objects; a
    query may also name $<query>__<column>, the values one column of another of the queries
    read, which is read first. read_at is when the reading started, in milliseconds. For the
    rows a figure comes from, and a query the AI only looked with, run again."""
    kn_id = body.get("kn_id")
    queries = body.get("queries")
    if not isinstance(kn_id, str) or not kn_id or not isinstance(queries, dict):
        raise bad_request("BknAgent.Whatif.Invalid", reason=wi.text("api.read.1"))
    objects = _objects(body)
    await authorize_execution(account, kn_id)
    try:
        return await runs.read(current_caller(account.account_id, account.account_type), kn_id, queries, objects)
    except SandboxError as error:
        raise _compute_error(error) from None


@router.post("/whatif/compute")
async def compute(
    body: dict[str, Any] = Body(...),
    account: Account = Depends(get_public_account),
):
    """Works a model out for each set of values, the data read once for all: {kn_id, model:
    {queries, code, params}, scenarios: [values], objects?, with_data?} gives {rows, read_at,
    objects?, results: [{output, result, ms} or {error, kind}], data?}. A model with an objects
    parameter is run for objects (1 to 500 codes, all text or all numbers), else for its
    default, in every scenario, and the objects it was run for come back; objects for a
    model without that parameter answer 422 (kind result). with_data true gives the rows
    read as well, as data: {name: [row]}. read_at is when the reading started, in milliseconds."""
    kn_id = body.get("kn_id")
    model = body.get("model")
    scenarios = body.get("scenarios")
    if not isinstance(kn_id, str) or not kn_id or not isinstance(model, dict) or not isinstance(scenarios, list):
        raise bad_request("BknAgent.Whatif.Invalid", reason=wi.text("api.compute.1"))
    objects = _objects(body)
    await authorize_execution(account, kn_id)
    try:
        return await runs.compute(
            current_caller(account.account_id, account.account_type),
            kn_id,
            model,
            scenarios,
            objects,
            with_data=body.get("with_data") is True,
        )
    except SandboxError as error:
        raise _compute_error(error) from None


def _objects(body: dict) -> list | None:
    """The objects a request binds the run to, None when it binds none; 400 when they are not codes."""
    if body.get("objects") is None:
        return None
    objects = spec.objects_binding(body["objects"])
    if objects is None:
        raise bad_request("BknAgent.Whatif.Invalid", reason=wi.text("spec.objects.1", OBJECTS_MAX=spec.OBJECTS_MAX))
    return objects


def _compute_error(error: SandboxError):
    # What the model or the queries got wrong is the request's; the rest is access or the platform.
    status = 422 if error.kind in ("query", "result") else 403 if error.kind == "access" else 503
    return err(status, "BknAgent.Whatif.Compute", reason=str(error), kind=error.kind)
