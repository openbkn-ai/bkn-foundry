"""Running the stages of a what-if in the background.

A stage takes minutes, so it runs apart from the request that starts it: the
page can close and come back. The run is a task row; what it has got to is
kept in the row now and then, so whichever request reads it sees the latest,
and its outcome when it ends. The page writes the outcome into the what-if
card itself: this service never writes the analysis.
"""

from __future__ import annotations

import asyncio
import json
import logging
import time
from dataclasses import dataclass, field
from typing import Any

from app import dao, extension
from app.config import config
from app.core import llm
from app.core.prompt import resolve_prompt
from app.core.whatif import spec
from app.core.whatif.compute import Caller, SandboxError, read_data, run_script
from app.core.whatif.loop import LoopStopped
from app.core.whatif.stage import Progress, Stage, StageFailed
from app.db import SessionLocal
from app.models import AgentOut, TaskRow
from app.commons.i18n import whatif as wi

logger = logging.getLogger(__name__)

STAGE_AGENTS = {"plan": "whatif_planner", "build": "whatif_builder", "game": "whatif_game"}
# What a stage runs for at most when its Agent sets no limit.
STAGE_TIMEOUT_S = {"plan": 120, "build": 900, "game": 900}
STAGE_MAX_STEPS = {"plan": 6, "build": 40, "game": 40}
STAGE_MAX_OUTPUT = {"plan": 32_768, "build": 32_768, "game": 16_000}
# The stages that keep to the network's Skills, when the edition reads them.
SKILL_STAGES = ("plan", "build")
# The progress is written at most this often.
FLUSH_S = 1.0
STOPPED = wi.STOPPED  # the page compares this word as is: never translated

# The runs of this process, to stop one; and the run of each card, so a new one stops the old.
_running: dict[str, asyncio.Task] = {}
_card_runs: dict[tuple[str, str], str] = {}


def _now_ms() -> int:
    return int(time.time() * 1000)


@dataclass
class StageInput:
    """What a stage is started with, as the request gives it, checked."""

    stage: str
    kn: dict
    question: str
    card: str
    previous: dict | None = None
    feedback: str | None = None
    path: dict | None = None
    game: dict = field(default_factory=dict)
    # The objects a game is played for (game.objects), or a model is built for (objects of build).
    objects: list | None = None
    # A build's: the model it starts from (spec.base_model_of), and what the page can take ("objects").
    base_model: dict | None = None
    capabilities: list[str] = field(default_factory=list)


def stage_input(body: dict) -> StageInput | str:
    """The stage a request asks for, or what is wrong with it."""
    stage = body.get("stage")
    if stage not in STAGE_AGENTS:
        return wi.text("run.stage_input.1")
    kn = spec.kn_of(body.get("kn"))
    if kn is None:
        return wi.text("run.stage_input.2")
    question = body.get("question") if isinstance(body.get("question"), str) else ""
    if not question.strip():
        return wi.text("run.stage_input.3")
    card = body.get("card") if isinstance(body.get("card"), str) else ""
    if not card:
        return wi.text("run.stage_input.4")
    found = StageInput(stage=stage, kn=kn, question=question.strip(), card=card)
    if stage == "plan":
        previous = spec.path_of(body.get("previous"))
        found.previous = previous if isinstance(previous, dict) else None
        found.feedback = body.get("feedback") if isinstance(body.get("feedback"), str) else None
    if stage == "build":
        path = spec.path_of(body.get("path"))
        if not isinstance(path, dict):
            return wi.text("run.stage_input.5")
        found.path = path
        if body.get("objects") is not None:
            found.objects = spec.objects_binding(body["objects"])
            if found.objects is None or not all(isinstance(code, str) for code in found.objects):
                return wi.text("run.stage_input.objects", OBJECTS_MAX=spec.OBJECTS_MAX)
        capabilities = body.get("capabilities")
        found.capabilities = [c for c in capabilities if isinstance(c, str)] if isinstance(capabilities, list) else []
        if body.get("base_model") is not None:
            found.base_model = spec.base_model_of(body["base_model"])
            if found.base_model is None:
                # A model the page cannot hand on whole is built without, not refused.
                logger.warning("[BknAgent] what-if build for card %s: base_model is not a model to build on; ignored", card)
    if stage == "game":
        game = body.get("game")
        if not isinstance(game, dict) or not isinstance(game.get("model"), dict):
            return wi.text("run.stage_input.6")
        if "grow" in game and (
            not isinstance(game["grow"], str) or not game["grow"] or not isinstance(game.get("record"), dict)
        ):
            return wi.text("run.stage_input.grow")
        if game.get("objects") is not None:
            found.objects = spec.objects_binding(game["objects"])
            if found.objects is None:
                return wi.text("spec.objects.1", OBJECTS_MAX=spec.OBJECTS_MAX)
            # Refused here, before a run starts and stops the card's running one.
            if spec.objects_param(game["model"].get("params")) is None:
                return wi.text("run.objects.unused")
        found.game = game
    return found


def _bound(params: list, objects: list | None) -> list | None:
    """The objects a model is run for: those bound, else its objects parameter's default; None
    for a model without one. Objects bound to a model without one are refused (stage_input
    refuses them first; this holds for any other way in)."""
    param = spec.objects_param(params)
    if param is None:
        if objects is not None:
            raise SandboxError(wi.text("run.objects.unused"), "result")
        return None
    return list(objects) if objects is not None else param.get("default")


async def _set(task_id: str, **fields: Any) -> None:
    async with SessionLocal() as session:
        row = await session.get(TaskRow, task_id)
        if row is None:
            return
        for name, value in fields.items():
            setattr(row, name, value)
        row.f_update_time = _now_ms()
        await session.commit()


async def _stage_output(stage: Stage, req: StageInput) -> dict:
    if req.stage == "plan":
        from app.core.whatif.plan import plan_path

        return {"path": await plan_path(stage, req.kn, req.question, req.previous, req.feedback)}
    if req.stage == "build":
        from app.core.whatif.build import build_model

        return await build_model(
            stage,
            req.kn,
            req.question,
            req.path,
            base_model=req.base_model,
            objects=req.objects,
            capabilities=req.capabilities,
        )
    from app.core.whatif.game.engine import play_game

    game = req.game
    model = game["model"]
    # A change to facts already settled has no side left to answer it: nothing is played.
    settled = spec.settled_of(model.get("settled"))
    if settled:
        raise StageFailed(wi.text("game.play_game.settled", reason=settled))
    params = model.get("params") or []
    objects = _bound(params, req.objects)
    # The AI's own reads go with the same objects, for a query of its to name them as the model's do.
    stage.parameters = {"objects": objects} if objects is not None else None
    read = await read_data(stage.caller, req.kn["id"], model.get("queries") or {}, stage.parameters)
    values = spec.bound_values(params, game.get("values") if isinstance(game.get("values"), dict) else None, objects)
    base = game.get("base") if isinstance(game.get("base"), dict) else await run_script(
        stage.caller, model.get("code") or "", read["data"], values
    )
    record = await play_game(
        stage,
        kn=req.kn,
        model=model,
        values=values,
        base=base,
        data=read["data"],
        question=req.question,
        today=game.get("today") if isinstance(game.get("today"), str) else time.strftime("%Y-%m-%d"),
        record=game.get("record") if isinstance(game.get("record"), dict) else None,
        grow=game.get("grow"),
    )
    return {"record": record}


async def _execute(task_id: str, agent: AgentOut, req: StageInput, caller: Caller, execution: dict) -> None:
    """Runs a stage to its end and keeps the end in the row; progress on the way."""
    usage = llm.set_task_usage(execution)
    progress = Progress()
    dirty = asyncio.Event()
    progress.publish = lambda state: dirty.set()

    async def flush() -> None:
        while True:
            await dirty.wait()
            dirty.clear()
            await _set(task_id, f_progress=json.loads(json.dumps(progress.state, ensure_ascii=False)))
            await asyncio.sleep(FLUSH_S)

    flusher = asyncio.create_task(flush())
    limits = agent.limits
    timeout_s = (limits.timeout_s if limits and limits.timeout_s else None) or STAGE_TIMEOUT_S[req.stage]
    status, output, failure = "failed", None, None
    try:
        await _set(task_id, f_status="running")
        async with SessionLocal() as session:
            system, _, prompt_version = await resolve_prompt(
                session, agent, caller.account_id, None, {}, shared_only=True,
                **({"prompt_version": execution["prompt_version"]} if execution.get("prompt_version") else {}),
            )
        llm.record_task_prompt(prompt_version)
        system = await _with_skills(system, req, caller, progress)
        stage = Stage(
            model_name=execution.get("model") or "",
            system=system,
            max_steps=(limits.max_turns if limits and limits.max_turns else None) or STAGE_MAX_STEPS[req.stage],
            max_output_tokens=(limits.max_output_tokens if limits and limits.max_output_tokens else None)
            or STAGE_MAX_OUTPUT[req.stage],
            caller=caller,
            progress=progress,
            timeout_s=timeout_s,
        )
        async with asyncio.timeout(timeout_s):
            output = await _stage_output(stage, req)
        status = "succeeded"
    except asyncio.CancelledError:
        failure = STOPPED
    except TimeoutError:
        failure = wi.text("run.execute.1", v=timeout_s // 60 or 1)
    except (StageFailed, LoopStopped, SandboxError) as error:
        failure = str(error)
    except Exception as error:  # the run ends failed with why; the service goes on
        logger.exception("[BknAgent] what-if stage %s failed", req.stage)
        failure = f"{type(error).__name__}: {error}"
    finally:
        flusher.cancel()
        llm.reset_task_usage(usage)
        _running.pop(task_id, None)
        if _card_runs.get((caller.account_id, req.card)) == task_id:
            _card_runs.pop((caller.account_id, req.card), None)
        await asyncio.shield(
            _set(
                task_id,
                f_status=status,
                f_progress=json.loads(json.dumps(progress.state, ensure_ascii=False)),
                f_input={**(await _input(task_id)), "execution": execution},
                **({"f_output": json.dumps(output, ensure_ascii=False)} if output is not None else {}),
                **({"f_failure_detail": failure} if failure else {}),
            )
        )


async def _with_skills(system: str, req: StageInput, caller: Caller, progress: Progress) -> str:
    """The stage's prompt with the network's Skills for the question after it, as what adds to it,
    for laying out the path and building the model; the Skills read are told in the progress
    (guidance). As it is when the edition reads none or reading them fails."""
    if req.stage not in SKILL_STAGES:
        return system
    skills = await extension.network_skills(req.kn["id"], req.question, caller.account_id, caller.account_type)
    if not skills:
        return system
    progress.set(guidance={"skills": [{"id": skill["id"], "name": skill["name"]} for skill in skills]})
    return system + "".join(wi.text("run.skills.section", name=skill["name"], content=skill["content"]) for skill in skills)


async def _input(task_id: str) -> dict:
    async with SessionLocal() as session:
        row = await session.get(TaskRow, task_id)
        return dict(row.f_input or {}) if row else {}


async def start(agent: AgentOut, req: StageInput, body: dict, caller: Caller, model_name: str) -> str:
    """Starts a stage; a run of the same card still going is stopped first."""
    async with SessionLocal() as session:
        agent, execution = await dao.task_agent(session, agent, None)
        execution["model"] = model_name or agent.model or config.DEFAULT_MODEL
        task = await dao.create_task(
            session, agent.agent_id, {"whatif": body, "execution": execution}, caller.account_id
        )
    before = _card_runs.get((caller.account_id, req.card))
    if before and before in _running:
        _running[before].cancel()
    _card_runs[(caller.account_id, req.card)] = task.task_id
    _running[task.task_id] = asyncio.create_task(_execute(task.task_id, agent, req, caller, execution))
    return task.task_id


def stop(task_id: str) -> bool:
    """Stops a run of this process; False when it is not running here."""
    task = _running.get(task_id)
    if task is None:
        return False
    task.cancel()
    return True


def view(row: TaskRow) -> dict:
    """A run as the page reads it."""
    stage = next((s for s, agent_id in STAGE_AGENTS.items() if agent_id == row.f_agent_id), None)
    try:
        output = json.loads(row.f_output) if row.f_output else None
    except ValueError:
        output = None
    return {
        "run_id": row.f_task_id,
        "stage": stage,
        "status": row.f_status,
        "progress": row.f_progress or {},
        "output": output,
        "failure": row.f_failure_detail,
        "usage": {
            key: ((row.f_input or {}).get("execution") or {}).get(key)
            for key in ("model", "input_tokens", "output_tokens", "model_calls")
        },
        "create_time": row.f_create_time,
        "update_time": row.f_update_time,
    }


async def read(caller: Caller, kn_id: str, queries: dict, objects: list | None = None) -> dict:
    """Reads queries as a model reads them, for the page to show the rows a figure comes from;
    with `objects`, the queries read them as $objects."""
    return await read_data(caller, kn_id, queries, {"objects": objects} if objects is not None else None)


async def compute(
    caller: Caller, kn_id: str, model: dict, scenarios: list[dict], objects: list | None = None, with_data: bool = False
) -> dict:
    """Works a model out for each set of values: the data read once, the script
    run for each. A set that fails says why and leaves the others. A model with
    an objects parameter is run for `objects`, else its default, in every set;
    `with_data` gives the rows read as well."""
    params = model.get("params") if isinstance(model.get("params"), list) else []
    problems = spec.param_problems(params)
    if problems:
        raise SandboxError("\n".join(problems), "result")
    bound = _bound(params, objects)
    parameters = {"objects": bound} if bound is not None else None
    read = await read_data(caller, kn_id, model.get("queries") or {}, parameters)
    gate = asyncio.Semaphore(3)

    async def one(values: dict) -> dict:
        async with gate:
            started = time.monotonic()
            try:
                run = await run_script(caller, model.get("code") or "", read["data"], spec.bound_values(params, values, bound))
            except SandboxError as error:
                return {"error": str(error), "kind": error.kind}
            return {**run, "ms": int((time.monotonic() - started) * 1000)}

    results = await asyncio.gather(*(one(values if isinstance(values, dict) else {}) for values in scenarios[: spec.SCENARIOS_MAX]))
    return {
        "rows": read["rows"],
        "read_at": read["read_at"],
        **({"objects": bound} if bound is not None else {}),
        "results": list(results),
        **({"data": read["data"]} if with_data else {}),
    }
