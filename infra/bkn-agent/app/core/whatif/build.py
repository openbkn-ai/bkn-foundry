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
from app.core.whatif.check import check_problems, swap_problems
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
# How long before the stage's time runs out the AI is stopped, so the model last tried is kept rather than lost.
KEEP_MARGIN_S = 20
# Codes of the objects bound to the build listed in its message; the rest are counted.
OBJECTS_SHOWN = 20


def no_assumptions() -> str:
    return wi.text("build.NO_ASSUMPTIONS.1")


_NAMED = re.compile(r"""\bdata\s*(?:\[\s*|\.get\(\s*)["']([A-Za-z_]\w*)["']""")
_NAMES_OBJECTS = re.compile(r"\$objects(?![A-Za-z0-9_])")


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


def adjust_problems(params: list[dict], result: dict, path: dict | None = None) -> list[str]:
    """What the list of a step a per-object parameter acts on lacks: each object
    has its code, in the headline's unit, the largest first."""
    unit = result["headline"].get("unit")
    at = list(dict.fromkeys(p["at"] for p in params if p.get("type") == "per_object" and p.get("at")))
    problems: list[str] = []
    for sid in at:
        no = spec.step_no(path, sid) if path else sid
        step = (result.get("steps") or {}).get(sid) or {}
        items = step.get("items") or []
        if not any(item.get("key") for item in items):
            problems.append(spec.Problem(wi.text("build.adjust_problems.1", sid=sid), wi.text("build.adjust_problems.said1", no=no)))
            continue
        units = list(dict.fromkeys(item.get("unit") or step.get("unit") or "" for item in items))
        if unit and any(other != unit for other in units):
            problems.append(
                spec.Problem(
                    wi.text("build.adjust_problems.2", sid=sid, unit=unit)
                    + wi.text("spec.describe_path.5").join(other or wi.text("build.adjust_problems.3") for other in units),
                    wi.text("build.adjust_problems.said2", no=no),
                )
            )
        sizes = [abs(item.get("value") or 0) for item in items]
        if any(i > 0 and size > sizes[i - 1] for i, size in enumerate(sizes)):
            problems.append(spec.Problem(wi.text("build.adjust_problems.4", sid=sid), wi.text("build.adjust_problems.said4", no=no)))
    return problems


def _label(path: dict, sid: str) -> str:
    return next((step["label"] for step in path["steps"] if step["id"] == sid), sid)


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


def absent_problems(run: dict, data: dict) -> list[str]:
    """The columns the script read that its queries do not return, by query, with
    those the query does return: they read as empty, and what is decided by them
    comes to nothing without an error."""
    problems = []
    for name, keys in sorted((run.get("absent") or {}).items()):
        columns = sorted({key for row in data.get(name) or [] if isinstance(row, dict) for key in row})
        sep = wi.text("spec.describe_path.5")
        problems.append(
            spec.Problem(
                wi.text("build.absent_problems.1", name=name, keys=sep.join(keys), columns=sep.join(columns)),
                wi.text("build.absent_problems.said"),
            )
        )
    return problems


def try_report(
    rows: dict, run: dict, path: dict, params: list[dict], assumptions: list[str], absent: list[str] | None = None
) -> str:
    """What the model reads of a try: the rows read, the output and the figures,
    which steps of the path it has no figure for, and the columns it read that
    are not there."""
    result = run["result"]
    missing = spec.steps_missing(path, result.get("steps"))
    lists = adjust_problems(params, result)
    kinds = spec.kind_problems(path, result)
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
    if kinds:
        report["kinds"] = "\n".join(kinds)
    if not assumptions:
        report["assumptions"] = no_assumptions()
    if absent:
        report["absent"] = "\n".join(absent)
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
        """The model with what is still wrong with it, as the person reads it."""
        said = list(dict.fromkeys(spec.said_of(check) for check in checks))
        return _Built({**self.model, "checks": said}, self.run, self.rows) if said else self


@dataclass
class _State:
    reads: dict[str, _Read] = field(default_factory=dict)
    probes: list[dict] = field(default_factory=list)
    findings: list[dict] = field(default_factory=list)
    steps: list[dict] = field(default_factory=list)
    built: _Built | None = None
    draft: _Built | None = None
    sent_back: int = 0
    # What the checks sent back, so a switch's emptied steps go back only once.
    told: set[str] = field(default_factory=set)
    read_rounds: int = 0
    last_problem: str = ""
    lines: int = 0
    tail: str = ""


def objects_section(kn: dict, objects: list | None, base_model: dict | None) -> str:
    """What the message says of the objects the change is about: those bound to the build, with
    their type when the model built on says it; or, with none bound, that the objects the
    question names are to be a parameter."""
    if objects is None:
        return wi.text("build.objects.asked", OBJECTS_MAX=spec.OBJECTS_MAX)
    held = spec.objects_param((base_model or {}).get("params"))
    object_type = held.get("object_type") if held else None
    name = kn["objectTypes"].get(object_type, {}).get("name", object_type) if isinstance(object_type, str) else ""
    shown = wi.text("spec.describe_path.5").join(str(code) for code in objects[:OBJECTS_SHOWN])
    shown += "…" if len(objects) > OBJECTS_SHOWN else ""
    return wi.text("build.objects.bound", objects=f"{name} {shown}" if name else shown, count=len(objects))


def base_section(base_model: dict) -> str:
    """The model built before that this one starts from, as the AI reads it: its queries,
    parameters, definitions and script."""
    question = base_model.get("question")
    assumptions = "\n".join(f"- {a}" for a in base_model["assumptions"]) or wi.text("build.base_model.none")
    return wi.text(
        "build.base_model.1",
        question=wi.text("build.base_model.question", question=question) if question else "",
        queries="\n".join(f"- {name}: {query}" for name, query in base_model["queries"].items()),
        params=spec.dumps(base_model["params"]),
        assumptions=assumptions,
        code=base_model["code"],
    )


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


async def build_model(
    stage: Stage,
    kn: dict,
    question: str,
    path: dict,
    base_model: dict | None = None,
    objects: list | None = None,
    capabilities: list[str] | None = None,
) -> dict:
    """The model last tried without an error, as {model, run, rows, note};
    StageFailed with why none ran. With "objects" in `capabilities` (the page takes a model
    for objects), or `objects` bound, the model may have an objects parameter, and the
    message asks for one: the objects bound are its default, read and run with. With
    `base_model` (spec.base_model_of), the model starts from that one."""
    state = _State()
    ids = [step["id"] for step in path["steps"]]
    progress = stage.progress
    objects_on = objects is not None or "objects" in (capabilities or [])
    types = spec.PARAM_TYPES if objects_on else spec.BUILD_PARAM_TYPES

    def say(**fields: Any) -> None:
        progress.set(phase=fields.get("phase"), lines=fields.get("lines"), round=fields.get("round"))

    def note_step(tool: str, ok: bool, note: str, **read: Any) -> None:
        # A read says which query it was (name, purpose) and its rows, for the page to word.
        state.steps.append({"tool": tool, "ok": ok, "note": note, **read})
        progress.set(steps=state.steps[-STEPS_KEPT:])

    def emit_probes() -> None:
        progress.set(probes=[dict(probe) for probe in state.probes])

    def note_findings(said: Any) -> None:
        """What the AI says it made of the data: a step's findings said again replace those it said
        of the step before, so each try's restatement is not one more line saying the same."""
        fresh: list[dict] = []
        for item in said if isinstance(said, list) else []:
            if not isinstance(item, dict):
                continue
            text = item.get("text").strip()[:200] if isinstance(item.get("text"), str) else ""
            step = item.get("step") if item.get("step") in ids else (state.probes[-1]["step"] if state.probes else None)
            if not text or not step or any(f["step"] == step and f["text"] == text for f in fresh):
                continue
            fresh.append({"step": step, "text": text})
        if not fresh:
            return
        steps = {f["step"] for f in fresh}
        findings = [f for f in state.findings if f["step"] not in steps] + fresh
        if findings != state.findings:
            state.findings = findings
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
        # Unless the page takes a model for objects, no run gives a query $objects: a query that
        # names it (or objects the AI gives) is sent back now, while it can still be fixed.
        if not objects_on and ("objects" in item or _NAMES_OBJECTS.search(query)):
            return {"name": name, "error": wi.text("build.objects.off")}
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
        # The objects a query names as $objects: those bound to the build, else those the AI gives.
        named = list(objects) if objects is not None else spec.objects_binding(item.get("objects"))
        try:
            text, capped = spec.limited(query)
            try:
                rows, cut = await cypher(stage.caller, kn["id"], text, {"objects": named} if named else None)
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
        # Bound to objects, the model is for them: they are its objects parameter's default.
        if objects is not None and isinstance(params, list):
            params = [
                {**p, "default": list(objects)} if spec.is_record(p) and p.get("type") == "objects" else p for p in params
            ]
        named = named_in(code)
        # The queries the script names, or every one read when it names none by name.
        used = [(name, r) for name, r in state.reads.items() if (name in named if named else r.ok)]
        sent = {name: r.query for name, r in used}
        wrong_params = spec.param_problems(params, types)
        # A model for objects reads them as the page runs it with none bound: its default.
        holder = None if wrong_params else spec.objects_param(params)
        problems = [
            *([wi.text("build.build_model.9")] if not state.reads else []),
            *(wi.text("build.build_model.10", name=name) for name in sorted(named) if state.reads and name not in state.reads),
            *(wi.text("build.build_model.11", name=name) for name, r in used if not r.ok),
            *(
                [wi.text("build.build_model.12", len=len(used), QUERIES_MAX=spec.QUERIES_MAX)]
                if len(used) > spec.QUERIES_MAX
                else []
            ),
            *wrong_params,
            *place_problems(path, params),
            *spec.actual_problems(params, args.get("actual")),
            *(spec.objects_kn_problems(holder, kn) if holder else []),
            *(spec.hardcoded_problems(holder, sent, code) if holder else []),
        ]
        if problems:
            state.last_problem = "\n".join(problems)
            note_step("try_model", False, problems[0])
            raise Refused(state.last_problem)
        queries = {name: spec.limited(r.query)[0] for name, r in used}
        try:
            read = await read_data(stage.caller, kn["id"], sent, {"objects": holder.get("default")} if holder else None)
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
        note_step("try_model", True, f"{headline['label']} {spec.value_text(headline['value'], headline.get('unit'))}")
        progress.set(tried=run)
        absent = absent_problems(run, read["data"])
        report = try_report(read["rows"], run, path, params, assumptions, absent)
        lacking = [
            *absent,
            *([] if run["result"].get("summary") else [wi.text("build.build_model.13")]),
            *(
                spec.Problem(
                    wi.text("build.build_model.14", sid=sid),
                    wi.text("build.build_model.said14", no=spec.step_no(path, sid), label=_label(path, sid)),
                )
                for sid in spec.steps_missing(path, run["result"].get("steps"))
            ),
            *spec.kind_problems(path, run["result"]),
            *adjust_problems(params, run["result"], path),
            *([] if assumptions else [no_assumptions()]),
        ]
        if lacking:
            state.draft = candidate.with_checks(lacking)
            return report
        # Before it is kept: every way of changing it moves a figure, and the defaults leave each step a figure.
        # Out of time during the checks, it is kept as it is, said to be unchecked.
        state.draft = candidate
        say(phase="checking", round=state.sent_back + 1)
        found = await check_problems(
            params,
            path,
            run,
            lambda values: run_script(stage.caller, code, read["data"], values),
            told=state.told,
            actual=args.get("actual"),
        )
        # Passed, a model for objects is tried for other objects of the type: what fails goes back
        # as the checks' findings do; what comes to nothing for them is only said with the model.
        notes: list[str] = []
        if not found and holder is not None:
            found, notes = await swap_problems(
                params,
                sent,
                lambda query, parameters: cypher(stage.caller, kn["id"], query, parameters),
                lambda data, values: run_script(stage.caller, code, data, values),
            )
        note_step("check", not found, found[0] if found else wi.text("build.build_model.15"))
        if found and state.sent_back < CHECK_ROUNDS:
            state.sent_back += 1
            state.told.update(found)
            state.draft = candidate.with_checks(found)
            return spec.dumps(
                {
                    **json.loads(report),
                    "checks": wi.text("build.build_model.16") + "\n".join(f"- {p}" for p in found),
                }
            )
        state.built = candidate.with_checks([*found, *notes])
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
                "type": {"type": "string", "enum": list(types)},
                "default": {},
                "at": {"type": "string", "enum": ids, "description": wi.text("build.build_model.17")},
                "min": {"type": "number"},
                "max": {"type": "number"},
                "step": {"type": "number"},
                "unit": {"type": "string"},
                "options": {"type": "array", "items": {"type": "string"}},
                "hint": {"type": "string"},
                **(
                    {
                        "object_type": {"type": "string", "description": wi.text("build.TRY_SCHEMA.object_type")},
                        "key": {"type": "string", "description": wi.text("build.TRY_SCHEMA.key")},
                    }
                    if objects_on
                    else {}
                ),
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
                                **(
                                    {
                                        "objects": {
                                            "type": "array",
                                            "items": {"type": "string"},
                                            "maxItems": spec.OBJECTS_MAX,
                                            "description": wi.text("build.READ_SCHEMA.objects"),
                                        }
                                    }
                                    if objects_on
                                    else {}
                                ),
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
                    "actual": {
                        "type": "object",
                        "description": wi.text("build.TRY_SCHEMA.actual"),
                        "properties": {
                            "values": {"type": "object", "description": wi.text("build.TRY_SCHEMA.actual_values")},
                            "value": {"type": ["number", "boolean"], "description": wi.text("build.TRY_SCHEMA.actual_value")},
                            "source": {"type": "string", "description": wi.text("build.TRY_SCHEMA.actual_source")},
                        },
                        "required": ["values", "value", "source"],
                    },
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
        # Kept with the model, not shown as it goes: the AI says it in whatever language it picks.
        nonlocal text
        text += delta

    stalled = None
    user = (
        wi.text("build.build_model.23", describe_kn=spec.describe_kn(kn), describe_path=spec.describe_path(path, kn), question=question)
        + (f"\n\n{objects_section(kn, objects, base_model)}" if objects_on else "")
        + (f"\n\n{base_section(base_model)}" if base_model else "")
    )
    async def _loop() -> None:
        await run_loop(
            model_name=stage.model_name,
            system=stage.system,
            user=user,
            tools=tools,
            max_steps=stage.max_steps,
            max_output_tokens=stage.max_output_tokens,
            done=lambda: state.built is not None,
            hooks=Hooks(on_tokens=lambda total: progress.set(tokens=total), on_text=on_text, on_thought=progress.think),
        )

    try:
        async with asyncio.timeout(max(stage.timeout_s - KEEP_MARGIN_S, stage.timeout_s / 2) if stage.timeout_s else None):
            await _loop()
    except TimeoutError:
        minutes = int(stage.timeout_s // 60) or 1
        # With a model tried, it is kept and said to be unfinished; with none, the run failed for the time.
        stalled = wi.text("build.build_model.26", v=minutes) if state.draft else wi.text("run.execute.1", v=minutes)
    except LoopStopped as error:
        stalled = str(error)
    # A model gone silent, or out of time, after a run keeps that run, with what it still lacked.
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
