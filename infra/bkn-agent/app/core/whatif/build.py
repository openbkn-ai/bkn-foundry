"""Building a what-if model along the path the person confirmed.

The AI writes the model's queries, one for each step that reads data, all
handed in at once to read_data (with a few to look at the data by), then the
parameters, the assumptions and the script, which works a figure out for each
step of the path, and tries it with try_model. The first try whose result is
whole and passes the checks is kept and the run ends: polishing on costs minutes.
"""

from __future__ import annotations

import asyncio
import json
import re
import time
from dataclasses import dataclass, field
from typing import Any

from app.core.whatif import spec
from app.core.whatif.check import check_problems
from app.core.whatif.compute import CONCURRENCY, SandboxError, cypher, read_data, run_script
from app.core.whatif.loop import Hooks, LoopStopped, Refused, Tool, run_loop
from app.core.whatif.stage import Stage, StageFailed
from app.commons.i18n import whatif as wi

# Times a model the checks fault goes back to the AI; past them it is kept with what they found.
CHECK_ROUNDS = 2
# Rows of each query the AI sees; the model reads them all.
SAMPLE_ROWS = 10
# Times a query may be sent again to fix it; past them the model is written with what was read.
QUERY_FIXES = 2
# Queries to look at the data with besides the model's own; the model does not read them.
LOOKS_MAX = 4
# Times the AI may read: data the platform cannot give sends it after another way each time.
READ_ROUNDS = 4
# A column with at most this many values comes with how many rows have each.
VALUES_MAX = 12
STEPS_KEPT = 30


def no_assumptions() -> str:
    return wi.text("build.NO_ASSUMPTIONS.1")


_NAMED = re.compile(r"""\bdata\s*(?:\[\s*|\.get\(\s*)["']([A-Za-z_]\w*)["']""")


def values_of(rows: list[dict]) -> dict:
    """How many rows have each value of a column with few of them, for the AI to read a field by."""
    out: dict[str, dict] = {}
    for column in (rows[0] if rows else {}).keys():
        counts: dict[str, int] = {}
        for row in rows:
            value = row.get(column)
            key = json.dumps(value, ensure_ascii=False, separators=(",", ":")) if isinstance(value, (dict, list)) else _js_text(value)
            counts[key] = counts.get(key, 0) + 1
            if len(counts) > VALUES_MAX:
                break
        if len(counts) <= VALUES_MAX and len(counts) < len(rows):
            out[column] = counts
    return out


def _js_text(value: Any) -> str:
    """A value as the page's String() wrote it, so the counts read the same."""
    if value is None:
        return "null"
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, float) and value.is_integer():
        return str(int(value))
    return str(value)


def named_in(code: str) -> set[str]:
    """The queries a script names, as data["name"] or data.get("name")."""
    return set(_NAMED.findall(code))


def adjust_problems(params: list[dict], result: dict) -> list[str]:
    """What the list of a step a per-object parameter acts on lacks: each object
    has its code, in the headline's unit, the largest first."""
    unit = result["headline"].get("unit")
    at = list(dict.fromkeys(p["at"] for p in params if p.get("type") == "per_object" and p.get("at")))
    problems: list[str] = []
    for sid in at:
        step = (result.get("steps") or {}).get(sid) or {}
        items = step.get("items") or []
        if not any(item.get("key") for item in items):
            problems.append(wi.text("build.adjust_problems.1", sid=sid))
            continue
        units = list(dict.fromkeys(item.get("unit") or step.get("unit") or "" for item in items))
        if unit and any(other != unit for other in units):
            problems.append(
                wi.text("build.adjust_problems.2", sid=sid, unit=unit)
                + wi.text("spec.describe_path.5").join(other or wi.text("build.adjust_problems.3") for other in units)
            )
        sizes = [abs(item.get("value") or 0) for item in items]
        if any(i > 0 and size > sizes[i - 1] for i, size in enumerate(sizes)):
            problems.append(wi.text("build.adjust_problems.4", sid=sid))
    return problems


def place_problems(path: dict, params: Any) -> list[str]:
    """Where the parameters act that does not hold: a step not on the path, or a
    per-object step without its parameter."""
    listed = params if isinstance(params, list) else []
    ids = {step["id"] for step in path["steps"]}
    problems = [
        wi.text("build.place_problems.1", name=p.get('name'), at=p.get('at'))
        for p in listed
        if isinstance(p, dict) and p.get("at") is not None and str(p.get("at")) not in ids
    ]
    for step in path["steps"]:
        if not step.get("adjust"):
            continue
        if not any(
            isinstance(p, dict) and p.get("type") == "per_object" and p.get("at") == step["id"]
            and p.get("options") == step["adjust"]
            for p in listed
        ):
            problems.append(
                wi.text("build.place_problems.2", id=step['id'], dumps=json.dumps(step['adjust'], ensure_ascii=False, separators=(',', ':')))
            )
    return problems


def try_report(rows: dict, run: dict, path: dict, params: list[dict], assumptions: list[str]) -> str:
    """What the model reads of a try: the rows read, the output and the figures,
    and which steps of the path it has no figure for."""
    result = run["result"]
    missing = spec.steps_missing(path, result.get("steps"))
    lists = adjust_problems(params, result)
    output = run["output"]
    report: dict[str, Any] = {
        "rows": rows,
        "output": f"{output[:4000]}…" if len(output) > 4000 else output,
        "summary": result.get("summary") or wi.text("build.try_report.1"),
        "headline": result["headline"],
        "figures": result["figures"],
        "factors": {**result["factors"], "rows": result["factors"]["rows"][:10], "count": len(result["factors"]["rows"])},
        "steps": result.get("steps") or {},
    }
    if missing:
        report["missing"] = wi.text("build.try_report.2", joined=wi.text("spec.describe_path.5").join(missing))
    if lists:
        report["adjustable"] = wi.text("spec.describe_kn.1").join(lists)
    if not assumptions:
        report["assumptions"] = no_assumptions()
    return spec.dumps(report)


@dataclass
class _Read:
    query: str
    runs: int
    ok: bool
    probe: dict


@dataclass
class _Built:
    model: dict
    run: dict
    rows: dict

    def with_checks(self, checks: list[str]) -> "_Built":
        return _Built({**self.model, "checks": checks}, self.run, self.rows) if checks else self


@dataclass
class _State:
    reads: dict[str, _Read] = field(default_factory=dict)
    probes: list[dict] = field(default_factory=list)
    findings: list[dict] = field(default_factory=list)
    steps: list[dict] = field(default_factory=list)
    built: _Built | None = None
    draft: _Built | None = None
    sent_back: int = 0
    read_rounds: int = 0
    last_problem: str = ""
    lines: int = 0
    tail: str = ""


def _findings_schema(ids: list[str]) -> dict:
    return {
        "type": "array",
        "description": wi.text("build.findings_schema.1"),
        "items": {
            "type": "object",
            "properties": {
                "step": {"type": "string", "enum": ids, "description": wi.text("build.findings_schema.2")},
                "text": {"type": "string", "description": wi.text("build.findings_schema.3")},
            },
            "required": ["step", "text"],
        },
    }


async def build_model(stage: Stage, kn: dict, question: str, path: dict) -> dict:
    """The model last tried without an error, as {model, run, rows, note};
    StageFailed with why none ran."""
    state = _State()
    ids = [step["id"] for step in path["steps"]]
    progress = stage.progress

    def say(**fields: Any) -> None:
        progress.set(phase=fields.get("phase"), lines=fields.get("lines"), round=fields.get("round"))

    def note_step(tool: str, ok: bool, note: str, **read: Any) -> None:
        # A read says which query it was (name, purpose) and its rows, for the page to word.
        state.steps.append({"tool": tool, "ok": ok, "note": note, **read})
        progress.set(steps=state.steps[-STEPS_KEPT:])

    def emit_probes() -> None:
        progress.set(probes=[dict(probe) for probe in state.probes])

    def note_findings(said: Any) -> None:
        added = False
        for item in said if isinstance(said, list) else []:
            if not isinstance(item, dict):
                continue
            text = item.get("text").strip()[:200] if isinstance(item.get("text"), str) else ""
            step = item.get("step") if item.get("step") in ids else (state.probes[-1]["step"] if state.probes else None)
            if not text or not step or any(f["step"] == step and f["text"] == text for f in state.findings):
                continue
            state.findings.append({"step": step, "text": text})
            added = True
        if added:
            progress.set(findings=[dict(f) for f in state.findings])

    say(phase="reading")

    async def read_one(item: Any) -> dict:
        item = item if isinstance(item, dict) else {}
        name = item.get("name").strip() if isinstance(item.get("name"), str) else ""
        query = item.get("query") if isinstance(item.get("query"), str) else ""
        before = state.reads.get(name)
        problems = spec.query_problems({name: query})
        if problems:
            return {"name": name, "error": " ".join(problems)}
        if before is None and len(state.reads) >= spec.QUERIES_MAX + LOOKS_MAX:
            return {
                "name": name,
                "refused": wi.text("build.build_model.1", v=spec.QUERIES_MAX + LOOKS_MAX, QUERIES_MAX=spec.QUERIES_MAX, LOOKS_MAX=LOOKS_MAX),
            }
        # Fixing without end never gets to a model: past the fixes it is written with what read.
        if before is not None and before.runs > QUERY_FIXES:
            return {
                "name": name,
                "refused": wi.text("build.build_model.2", QUERY_FIXES=QUERY_FIXES),
            }
        probe = before.probe if before else {}
        probe.pop("rows", None)
        probe.pop("error", None)
        probe.update(
            step=item.get("step") if item.get("step") in ids else ids[0],
            purpose=(item.get("purpose") or "").strip() if isinstance(item.get("purpose"), str) else "",
            status="running",
            name=name,
            query=query,
        )
        if not probe["purpose"]:
            probe["purpose"] = wi.text("build.build_model.3")
        if before is None:
            state.probes.append(probe)
        read = _Read(query=query, runs=(before.runs if before else 0) + 1, ok=False, probe=probe)
        state.reads[name] = read
        emit_probes()
        try:
            text, capped = spec.limited(query)
            try:
                rows, cut = await cypher(stage.caller, kn["id"], text)
            except Exception as error:  # the platform's reason is what the AI fixes the query by
                raise _Unread(str(error), getattr(error, "reason", None)) from None
            if cut or (capped and len(rows) >= spec.ROW_CAP):
                raise _Unread(
                    wi.text("build.build_model.4", len=len(rows))
                )
            read.ok = True
            probe.update(status="done", rows=len(rows))
            note_step("read_data", True, "", name=name, purpose=probe["purpose"], rows=len(rows))
            return {"name": name, "total": len(rows), "rows": rows[:SAMPLE_ROWS], "values": values_of(rows)}
        except _Unread as error:
            message = str(error)
            # People are told why in short; the AI gets all the platform said.
            reason = (error.reason or message)[:200]
            probe.update(status="failed", error=reason)
            note_step("read_data", False, reason, name=name, purpose=probe["purpose"])
            return {"name": name, "error": message}
        finally:
            emit_probes()

    async def read_tool(args: dict) -> str:
        note_findings(args.get("findings"))
        state.read_rounds += 1
        if state.read_rounds > READ_ROUNDS:
            note_step("read_data", False, wi.text("build.build_model.7", READ_ROUNDS=READ_ROUNDS))
            say(phase="writing")
            return spec.dumps(
                {
                    "refused": wi.text("build.build_model.8", READ_ROUNDS=READ_ROUNDS)
                }
            )
        listed = args.get("queries") if isinstance(args.get("queries"), list) else []
        answers: list[dict] = []
        for start in range(0, len(listed), CONCURRENCY):
            answers.extend(await asyncio.gather(*(read_one(item) for item in listed[start:start + CONCURRENCY])))
        # With a query that did not read, the AI fixes it next; else it writes the model.
        say(phase="reading" if any(not r.ok for r in state.reads.values()) else "writing")
        return spec.dumps(answers)

    async def try_model(args: dict) -> str:
        note_findings(args.get("findings"))
        say(phase="trying")
        try:
            return await _try(args)
        finally:
            # Unless it is kept, the AI writes it again with what came back.
            if state.built is None:
                say(phase="writing")

    async def _try(args: dict) -> str:
        code = args.get("code") if isinstance(args.get("code"), str) else ""
        params = args.get("params")
        named = named_in(code)
        # The queries the script names, or every one read when it names none by name.
        used = [(name, r) for name, r in state.reads.items() if (name in named if named else r.ok)]
        problems = [
            *([wi.text("build.build_model.9")] if not state.reads else []),
            *(wi.text("build.build_model.10", name=name) for name in sorted(named) if state.reads and name not in state.reads),
            *(wi.text("build.build_model.11", name=name) for name, r in used if not r.ok),
            *(
                [wi.text("build.build_model.12", len=len(used), QUERIES_MAX=spec.QUERIES_MAX)]
                if len(used) > spec.QUERIES_MAX
                else []
            ),
            *spec.param_problems(params),
            *place_problems(path, params),
        ]
        if problems:
            state.last_problem = "\n".join(problems)
            note_step("try_model", False, problems[0])
            raise Refused(state.last_problem)
        sent = {name: r.query for name, r in used}
        queries = {name: spec.limited(r.query)[0] for name, r in used}
        try:
            read = await read_data(stage.caller, kn["id"], sent)
            run = await run_script(stage.caller, code, read["data"], spec.values_for(params, None))
        except SandboxError as error:
            state.last_problem = str(error)
            lines = [line for line in state.last_problem.splitlines() if line.strip()]
            note_step("try_model", False, (lines[-1] if lines else "")[:120])
            # Access and sandbox failures are not the model's to fix.
            if error.kind in ("access", "sandbox"):
                raise StageFailed(state.last_problem) from None
            raise Refused(state.last_problem) from None
        assumptions = [a for a in args.get("assumptions") or [] if isinstance(a, str)]
        candidate = _Built(
            model={
                "question": question,
                "queries": queries,
                "code": code,
                "params": params,
                "assumptions": assumptions,
                "path": path,
                "builtAt": int(time.time() * 1000),
            },
            run=run,
            rows=read["rows"],
        )
        headline = run["result"]["headline"]
        note_step("try_model", True, f"{headline['label']} {headline['value']}")
        progress.set(tried=run)
        report = try_report(read["rows"], run, path, params, assumptions)
        lacking = [
            *([] if run["result"].get("summary") else [wi.text("build.build_model.13")]),
            *(wi.text("build.build_model.14", sid=sid) for sid in spec.steps_missing(path, run["result"].get("steps"))),
            *adjust_problems(params, run["result"]),
            *([] if assumptions else [no_assumptions()]),
        ]
        if lacking:
            state.draft = candidate.with_checks(lacking)
            return report
        # Before it is kept: every way of changing it moves a figure, and the defaults leave each step a figure.
        say(phase="checking", round=state.sent_back + 1)
        found = await check_problems(
            params, path, run, lambda values: run_script(stage.caller, code, read["data"], values)
        )
        note_step("check", not found, found[0] if found else wi.text("build.build_model.15"))
        if found and state.sent_back < CHECK_ROUNDS:
            state.sent_back += 1
            state.draft = candidate.with_checks(found)
            return spec.dumps(
                {
                    **json.loads(report),
                    "checks": wi.text("build.build_model.16") + "\n".join(f"- {p}" for p in found),
                }
            )
        state.built = candidate.with_checks(found)
        return report

    def on_script_input(written: str) -> None:
        # The script's line breaks come escaped in the call's JSON.
        lines = written.count("\\n")
        if lines != state.lines:
            state.lines = lines
            progress.set(phase="writing", lines=lines)

    def on_try_start() -> None:
        state.lines = 0

    params_schema = {
        "type": "array",
        "items": {
            "type": "object",
            "properties": {
                "name": {"type": "string"},
                "label": {"type": "string"},
                "type": {"type": "string", "enum": list(spec.PARAM_TYPES)},
                "default": {},
                "at": {"type": "string", "enum": ids, "description": wi.text("build.build_model.17")},
                "min": {"type": "number"},
                "max": {"type": "number"},
                "step": {"type": "number"},
                "unit": {"type": "string"},
                "options": {"type": "array", "items": {"type": "string"}},
                "hint": {"type": "string"},
            },
            "required": ["name", "label", "type", "default"],
        },
    }
    tools = [
        Tool(
            name="read_data",
            description=(
                wi.text("build.build_model.18", SAMPLE_ROWS=SAMPLE_ROWS, QUERY_FIXES=QUERY_FIXES)
            ),
            parameters={
                "type": "object",
                "properties": {
                    "findings": _findings_schema(ids),
                    "queries": {
                        "type": "array",
                        "items": {
                            "type": "object",
                            "properties": {
                                "name": {"type": "string", "description": wi.text("build.build_model.19")},
                                "step": {"type": "string", "enum": ids, "description": wi.text("build.build_model.20")},
                                "purpose": {"type": "string", "description": wi.text("build.build_model.21")},
                                "query": {"type": "string"},
                            },
                            "required": ["name", "step", "purpose", "query"],
                        },
                    },
                },
                "required": ["queries"],
            },
            run=read_tool,
            on_start=lambda: say(phase="reading"),
        ),
        Tool(
            name="try_model",
            description=(
                wi.text("build.build_model.22")
            ),
            parameters={
                "type": "object",
                "properties": {
                    "findings": _findings_schema(ids),
                    "params": params_schema,
                    "assumptions": {"type": "array", "items": {"type": "string"}},
                    "code": {"type": "string"},
                },
                "required": ["params", "assumptions", "code"],
            },
            run=try_model,
            on_input=on_script_input,
            on_start=on_try_start,
        ),
    ]
    text = ""

    def on_text(delta: str) -> None:
        nonlocal text
        text += delta
        progress.set(text=text[-2000:])

    stalled = None
    user = (
        wi.text("build.build_model.23", describe_kn=spec.describe_kn(kn), describe_path=spec.describe_path(path, kn), question=question)
    )
    try:
        await run_loop(
            model_name=stage.model_name,
            system=stage.system,
            user=user,
            tools=tools,
            max_steps=stage.max_steps,
            max_output_tokens=stage.max_output_tokens,
            done=lambda: state.built is not None,
            hooks=Hooks(on_tokens=lambda total: progress.set(tokens=total), on_text=on_text),
        )
    except LoopStopped as error:
        stalled = str(error)
    # A model gone silent after a run keeps that run, with what it still lacked.
    done = state.built or (
        state.draft.with_checks([*(state.draft.model.get("checks") or []), stalled])
        if state.draft and stalled
        else state.draft
    )
    if done is None:
        raise StageFailed(
            stalled
            or (wi.text("build.build_model.24", last_problem=state.last_problem) if state.last_problem else wi.text("build.build_model.25"))
        )
    evidence = spec.evidence_of([p for p in state.probes if p.get("status") != "running"])
    model = {
        **done.model,
        **({"evidence": evidence} if evidence else {}),
        **({"findings": state.findings[: spec.EVIDENCE_MAX]} if state.findings else {}),
    }
    return {"model": model, "run": done.run, "rows": done.rows, "note": text.strip()}


class _Unread(Exception):
    """A query that did not read: all that was said, and why in short for people when known."""

    def __init__(self, text: str, reason: str | None = None):
        super().__init__(text)
        self.reason = reason
