"""Laying out the analysis path of a change.

The AI lays it out from the network's structure alone, reading no data, so it
comes back in moments: the steps from the change to the conclusion, each with
what it rests on in the network. The person reads it and has it built, or says
what to change and has it laid out again.
"""

from __future__ import annotations

import json

from app.core.whatif import spec
from app.core.whatif.loop import Hooks, Refused, Tool, run_loop
from app.core.whatif.stage import Stage, StageFailed
from app.commons.i18n import whatif as wi

def _step_schema() -> dict:
    return {
        "type": "object",
        "properties": {
            "id": {"type": "string"},
            "label": {"type": "string"},
            "does": {"type": "string"},
            "kind": {"type": "string", "enum": list(spec.RESULT_KINDS), "description": wi.text("plan.STEP_SCHEMA.3")},
            "types": {"type": "array", "items": {"type": "string"}},
            "relations": {"type": "array", "items": {"type": "string"}},
            "after": {"type": "array", "items": {"type": "string"}},
            "optional": {"type": "boolean", "description": wi.text("plan.STEP_SCHEMA.1")},
            "adjust": {
                "type": "array",
                "items": {"type": "string"},
                "description": wi.text("plan.STEP_SCHEMA.2"),
            },
        },
        "required": ["id", "label", "does", "kind", "types", "relations", "after"],
    }


def asked(question: str, previous: dict | None, feedback: str | None) -> str:
    """The question, or with the path laid out before and what to change in it."""
    if previous and feedback and feedback.strip():
        return (
            wi.text("plan.asked.1", question=question, dumps=json.dumps(previous['steps'], ensure_ascii=False), strip=feedback.strip())
        )
    return question


async def plan_path(
    stage: Stage, kn: dict, question: str, previous: dict | None = None, feedback: str | None = None
) -> dict:
    """The first path that holds; StageFailed with why none came."""
    kept: dict = {}
    last_problem = ""

    async def propose(args: dict) -> str:
        nonlocal last_problem
        path = spec.path_of(args)
        problems = [path] if isinstance(path, str) else spec.path_problems(path, kn) if path else [wi.text("plan.plan_path.1")]
        if problems:
            last_problem = "\n".join(problems)
            raise Refused(last_problem)
        kept["path"] = path
        return wi.text("plan.plan_path.2")

    stage.progress.set(phase="planning")
    hooks = Hooks(on_tokens=lambda total: stage.progress.set(tokens=total), on_thought=stage.progress.think)
    tool = Tool(
        name="propose_path",
        description=wi.text("plan.plan_path.3"),
        parameters={"type": "object", "properties": {"steps": {"type": "array", "items": _step_schema()}}, "required": ["steps"]},
        run=propose,
    )
    user = wi.text("plan.plan_path.4", describe_kn=spec.describe_kn(kn), asked=asked(question, previous, feedback))
    await run_loop(
        model_name=stage.model_name,
        system=stage.system,
        user=user,
        tools=[tool],
        max_steps=stage.max_steps,
        max_output_tokens=stage.max_output_tokens,
        done=lambda: "path" in kept,
        hooks=hooks,
        remind=lambda: wi.text("plan.plan_path.7"),
    )
    if "path" in kept:
        return kept["path"]
    raise StageFailed(wi.text("plan.plan_path.5", last_problem=last_problem) if last_problem else wi.text("plan.plan_path.6"))
