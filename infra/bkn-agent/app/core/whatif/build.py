"""Building a what-if model along the path the person confirmed.

The AI writes the model's queries, one for each step that reads data, all
handed in at once to read_data (with a few to look at the data by), then the
parameters, the assumptions and the script, which works a figure out for each
step of the path, and tries it with try_model. The first try whose result is
whole and passes the checks is kept and the run ends: polishing on costs minutes.
A model for objects whose queries pick them out by a value only they have goes back
before it is run, once, with those queries read once more; so does one that writes
the codes of the objects of the model built on, and one whose queries or script write in
a value those objects decide (their team, say), once for each place and value. A try
whose result is whole is checked all at once: the checks, and for a model
for objects its trials for other objects and for objects with no data, and the
reading back of its question for any objects; what they find goes back together.
Once its trial for other objects has run, the words the page shows for any objects (its
path, parameters and definitions) and those its script wrote in the trial are read back for
a number of objects they were not written for (readback.read_lines): what does not fit that
number goes back with where it is, each line once.
A model built on another in other words than its question (沿用 #2…) has its generic read on its own
as well, as the card shows it: one that is no question without the what-if built on (the
instruction kept as the generic) goes back. What the reader finds in a generic goes back once for
each generic (readback.told_of): handed in again as it was, it is kept.
Doubts about how its words leave its values open go back once at most, the model
kept meanwhile, and are never said with it; so do the lines read wrong.
"""

from __future__ import annotations

import asyncio
import json
import re
import time
from dataclasses import dataclass, field
from typing import Any

from app.core.whatif import chain, spec
from app.core.whatif.check import (
    PLACES_TOLD,
    ObjectRows,
    check_problems,
    missing_objects,
    objects_rows,
    other_objects,
    picked_problems,
    swap_problems,
    tied_problem,
    tied_values,
    unmatched_codes,
)
from app.core.whatif.compute import CONCURRENCY, SandboxError, cypher, read_data, run_script
from app.core.whatif.loop import Hooks, LoopStopped, Refused, Tool, run_loop
from app.core.whatif.readback import (
    Heard,
    Line,
    told_of,
    chosen_runs,
    examples,
    fixed_lines,
    miscounted,
    read_back,
    read_lines,
    result_lines,
    settle,
)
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
    rows: dict,
    run: dict,
    path: dict,
    params: list[dict],
    assumptions: list[str],
    absent: list[str] | None = None,
    texts: list[str] | None = None,
) -> str:
    """What the model reads of a try: the rows read, the output and the figures,
    which steps of the path it has no figure for, the columns it read that
    are not there, and what of its words for any objects was not taken or does not hold."""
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
    if texts:
        report["texts"] = "\n".join(texts)
    return spec.dumps(report)


@dataclass
class _Read:
    query: str
    runs: int
    ok: bool
    probe: dict
    # What it read, for a query naming its values (chain) to be read with them.
    rows: list[dict] | None = None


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
    # The path with the steps the AI wrote again for any objects so far (spec.path_with_text),
    # and the last generic that held: a try that gives none has it checked again for itself.
    path: dict | None = None
    generic: str | None = None
    # Why the change is to facts already settled, as the last try that said it said it (spec.
    # settled_said): a try that leaves it out keeps it, one that says it is not takes it away.
    settled: str | None = None
    # What reading a generic back found, by the generic: each is read once, and one that could
    # not be read (None) is not read again.
    heard: dict[str, Heard | None] = field(default_factory=dict)
    # The objects of an objects parameter's default its key does not find, by where they were
    # looked for (object type, key and codes): looked for once (check.missing_objects).
    missing: dict[tuple, list | None] = field(default_factory=dict)
    # The question with its values left open that last held (question_template), and the fields
    # of the steps the AI wrote again as written, values open ({step id: {field: text}}).
    template: str | None = None
    step_texts: dict[str, dict[str, str]] = field(default_factory=dict)
    # A model that passed and went back only for doubts about its words: kept when no try after
    # it passes. Doubts go back on their own once a build at most (soft_sent).
    passed: _Built | None = None
    soft_sent: bool = False
    sent_back: int = 0
    # What the checks sent back, so a switch's emptied steps go back only once.
    told: set[str] = field(default_factory=set)
    # The queries that pick the objects out by a value only they have, their names and the values
    # they write, by where they were looked for (object type, key, codes and queries); and the
    # queries sent back for that, or for a value the objects decide, each read once more, the
    # round not counted.
    picked: dict[tuple, tuple[list, list, list]] = field(default_factory=dict)
    rereads: set[str] = field(default_factory=set)
    # The rows of the queries for objects, for those built for and every other (check.
    # objects_rows), by those queries and objects: read once, None when too slow to wait for; and
    # the places and values the objects decide that went back (check.tied_values), each once.
    rows: dict[tuple, list[ObjectRows] | None] = field(default_factory=dict)
    tied_told: set[tuple[str, str]] = field(default_factory=set)
    # The lines read back for another count (readback.Line.key) that need no reading again: read
    # well, gone back to the AI, or in a reading that could not be had.
    lines_done: set[tuple] = field(default_factory=set)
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


def base_section(base_model: dict, objects_on: bool = False, values_on: bool = False) -> str:
    """The model built before that this one starts from, as the AI reads it: its queries,
    parameters, definitions and script; and, for a model for objects, its question with the
    objects left open, for this one's to start from. Unless the page fills in values
    (`values_on`), that question has its values written out as their defaults. Without one, a
    question that only asks it again for other objects has its generic written from its question,
    not from the words asking again (沿用 #27…)."""
    question = base_model.get("question")
    generic = base_model.get("generic") if objects_on else None
    if generic and not values_on:
        generic = spec.fill_values(generic, base_model.get("params"))
    if generic:
        start = wi.text(
            "build.base_model.generic",
            generic=generic,
            values=wi.text("build.base_model.generic_values") if values_on else "",
        )
    elif objects_on and question:
        start = wi.text("build.base_model.from_question") + (wi.text("build.base_model.question_values") if values_on else "")
    else:
        start = ""
    if start:
        # The card shows the generic on its own, without the what-if built on.
        start += wi.text("build.base_model.alone")
    assumptions = "\n".join(f"- {a}" for a in base_model["assumptions"]) or wi.text("build.base_model.none")
    return wi.text(
        "build.base_model.1",
        question=wi.text("build.base_model.question", question=question) if question else "",
        generic=start,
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
    message asks for one: the objects bound are its default, read and run with. A model with
    one also has its question with the objects left open (generic, when it holds), and its
    path in words for any objects (path_text). With "values" in `capabilities` (the page
    fills in the values of the scenario shown), the question and steps that write a value of
    a number, choice or text parameter have it left open as its {name} (templates; generic
    as well). With "settled" in `capabilities` (the page tells a change to facts already
    settled apart), the builder is asked whether it is one, and says why in the model's
    settled (spec.settled_of). With `base_model` (spec.base_model_of), the model starts from
    that one."""
    state = _State(path=path)
    ids = [step["id"] for step in path["steps"]]
    progress = stage.progress
    objects_on = objects is not None or "objects" in (capabilities or [])
    values_on = "values" in (capabilities or [])
    settled_on = "settled" in (capabilities or [])
    types = spec.PARAM_TYPES if objects_on else spec.BUILD_PARAM_TYPES
    base = base_model or {}
    base_holder = spec.objects_param(base.get("params")) or {}
    # The question built on as its card asks it: its generic with its objects and values put in,
    # else its question. Asked again for other objects (沿用 #27…), the person's words are not the
    # question: the generic is written from that one, which is also what it is read back against.
    base_said = (
        spec.fill(spec.fill_values(base["generic"], base.get("params")), spec.objects_phrase(base_holder["default"], {}))
        if base.get("generic") and base_holder.get("default")
        else base.get("question") or ""
    )
    asked_again = bool(base_said) and not spec.same_text(base_said, question)
    # Built on another, the generic writes no card number that question does not: none at all
    # when it has none to write from.
    cards = [base_said] if base_model else None
    heard_of = wi.text("build.readback.again", question=base_said, request=question) if asked_again else question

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

    def name_of(item: Any) -> str:
        return item["name"].strip() if isinstance(item, dict) and isinstance(item.get("name"), str) else ""

    async def read_one(item: Any, again: set[str], known: set[str]) -> dict:
        item = item if isinstance(item, dict) else {}
        name = name_of(item)
        query = item.get("query") if isinstance(item.get("query"), str) else ""
        before = state.reads.get(name)
        # A query may name the values another read, of those read before or handed in with it.
        problems = spec.query_problems({name: query}) or chain.problems({name: query}, known)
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
        # Fixing without end never gets to a model: past the fixes it is written with what read,
        # but for a query sent back for what picks its objects out (`again`).
        if before is not None and before.runs > QUERY_FIXES and name not in again:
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
        # The values of others it names, as they last read.
        earlier = {n: r.rows for n, r in state.reads.items() if n != name and r.ok and r.rows is not None}

        async def run(text: str, given: dict | None) -> tuple[list[dict], bool]:
            return await cypher(stage.caller, kn["id"], text, given)

        try:
            try:
                rows, full = await chain.read_query(run, name, query, {"objects": named} if named else None, earlier)
            except chain.Unbound as error:
                raise _Unread(str(error)) from None
            except Exception as error:  # the platform's reason is what the AI fixes the query by
                raise _Unread(str(error), getattr(error, "reason", None)) from None
            if full:
                raise _Unread(
                    wi.text("build.build_model.4", len=len(rows))
                )
            read.ok = True
            read.rows = rows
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
        listed = args.get("queries") if isinstance(args.get("queries"), list) else []
        # Queries sent back for what picks their objects out are read once more, the round not
        # counted when they are all the call reads.
        names = {name_of(item) for item in listed}
        again = names & state.rereads
        if not (names and names <= again):
            state.read_rounds += 1
            if state.read_rounds > READ_ROUNDS:
                note_step("read_data", False, wi.text("build.build_model.7", READ_ROUNDS=READ_ROUNDS))
                say(phase="writing")
                return spec.dumps(
                    {
                        "refused": wi.text("build.build_model.8", READ_ROUNDS=READ_ROUNDS)
                    }
                )
        state.rereads -= again
        # Those naming the values of others handed in with them are read after them (chain).
        handed = {name_of(item): item.get("query") if isinstance(item, dict) and isinstance(item.get("query"), str) else "" for item in listed}
        known = set(state.reads) | set(handed)
        order = {name: at for at, wave in enumerate(chain.waves(handed)) for name in wave}
        answers: list[dict] = [{} for _ in listed]
        for at in sorted(set(order.values())):
            wave = [index for index, item in enumerate(listed) if order.get(name_of(item)) == at]
            for start in range(0, len(wave), CONCURRENCY):
                part = wave[start:start + CONCURRENCY]
                for index, answer in zip(part, await asyncio.gather(*(read_one(listed[i], again, known) for i in part))):
                    answers[index] = answer
        circle = [name for name in handed if name not in order]
        for index, item in enumerate(listed):
            if name_of(item) in circle:
                answers[index] = {
                    "name": name_of(item),
                    "error": wi.text("chain.circle", names=wi.text("spec.describe_path.5").join(circle)),
                }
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
        params = spec.params_of(args.get("params"))
        if settled_on and "settled" in args:
            state.settled = spec.settled_said(args.get("settled"))
        # Bound to objects, the model is for them: they are its objects parameter's default.
        if objects is not None and isinstance(params, list):
            params = [
                {**p, "default": list(objects)} if spec.is_record(p) and p.get("type") == "objects" else p for p in params
            ]
        named = named_in(code)
        # The queries the script names, or every one read when it names none by name, with those
        # whose values they name (chain): the model reads them too.
        chosen = {name for name, r in state.reads.items() if (name in named if named else r.ok)}
        chosen = chain.closure(chosen, {name: r.query for name, r in state.reads.items() if r.ok})
        used = [(name, r) for name, r in state.reads.items() if name in chosen]
        sent = {name: r.query for name, r in used}
        wrong_params = spec.param_problems(params, types)
        # A model for objects reads them as the page runs it with none bound: its default.
        holder = None if wrong_params else spec.objects_param(params)
        # What it is built for: its objects, and those of the model built on of the same type and key.
        built_for = list(holder.get("default") or []) if holder else []
        if holder and (base_holder.get("object_type"), base_holder.get("key")) == (holder.get("object_type"), holder.get("key")):
            built_for += [code for code in base_holder.get("default") or [] if code not in built_for]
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

        def on_kn(query: str, parameters: dict) -> Any:
            return cypher(stage.caller, kn["id"], query, parameters)

        assumptions = [a for a in args.get("assumptions") or [] if isinstance(a, str)]
        picked_back, picked_notes, rows = (
            await picked_said(holder, built_for, sent, code, assumptions, on_kn) if holder is not None else ([], [], None)
        )
        # The codes of the objects of the model built on written in go back once, as those values do:
        # the question may ask to compare with them.
        earlier = spec.hardcoded_problems({"default": built_for[len(holder.get("default") or []) :]}, sent, code, True) if holder else []
        earlier_back = [problem for problem in earlier if problem not in state.told]
        state.told.update(earlier_back)
        # Values another query read written into one hold only for these objects: it names them
        # instead (chain). Told once, as those above.
        copied = chain.copied(sent, {name: r.rows for name, r in state.reads.items() if r.ok and r.rows})
        copied_back = [problem for problem in copied if problem not in state.told]
        state.told.update(copied_back)
        if picked_back or earlier_back or copied_back:
            state.last_problem = "\n".join([*picked_back, *earlier_back, *copied_back])
            note_step("try_model", False, [*picked_back, *earlier_back, *copied_back][0])
            raise Refused(state.last_problem)

        # Objects its key finds none of are read as nothing: looked for before the model is read.
        missing_back, missing_notes = await missing_said(holder, on_kn) if holder is not None else ([], [])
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
            # Objects its key does not find often make it fail (their queries read nothing): that
            # goes back first, not taken as told, as with a try still lacking.
            raise Refused("\n".join([*missing_back, state.last_problem])) from None
        # The values the page fills in, only when it does: else a placeholder is one it shows as is.
        open_params = params if values_on else None
        sources = [question, *(spec.fill_values(base.get(key) or "", base.get("params")) for key in ("generic", "question"))]
        # A model for objects is run for others: its question with them left open (generic), and its
        # path, parameters and definitions, are to name none of those it is built for.
        texted, rejected, texts, old, step_templates, counts = path, [], spec.Texts(), [], {}, []
        if holder is not None:
            codes = [*(holder.get("default") or []), *(base_holder.get("default") or [])]
            # How many objects the question (or the one built on) may count, in a generic as well.
            counts = [len(p.get("default") or []) for p in (holder, base_holder) if p.get("default")]
            object_type = holder.get("object_type")
            type_name = kn["objectTypes"].get(object_type, {}).get("name") if isinstance(object_type, str) else None
            given = args.get("generic")
            generic = given if isinstance(given, str) and given.strip() else state.generic
            # What the question calls them by ("梅西" where the run names him Lionel Messi) is
            # looked for as their names are; the generic is read with its values as they stand,
            # and so is the generic of the model built on.
            generics = [
                text
                for text in (
                    spec.fill_values(generic, open_params) if isinstance(generic, str) else None,
                    spec.fill_values(base["generic"], base.get("params")) if base.get("generic") else None,
                )
                if text
            ]
            called = [spec.called_in(question, text) for text in generics]
            # So is what the question built on called its objects (原油 where this is for 铜), and what
            # its queries picked them out by that it writes and these no longer do; not where the
            # type's name says it, which words for any of its objects cannot leave out. One built on
            # without objects may have asked of the whole type, calling them by its name (suppliers,
            # 所有供应商): what it called them then says the type as well.
            asked = [text for text in dict.fromkeys((base.get("question") or "", base_said)) if text]
            kinds = [kind.casefold() for kind in (type_name, object_type) if isinstance(kind, str) and kind]
            whole = re.compile("|".join(rf"(?<![a-z0-9]){re.escape(kind)}" for kind in kinds)) if kinds and not base_holder else None

            def says_type(word: str, called: bool) -> bool:
                folded = word.casefold()
                return any(folded in kind for kind in kinds) or (called and whole is not None and bool(whole.search(folded)))

            before = [
                *(word for text in asked for written in generics if (word := spec.called_in(text, written)) and not says_type(word, True)),
                *(
                    word
                    for word in spec.literals_dropped(
                        (base.get("queries") or {}).values(),
                        [*sent.values(), code],
                        base.get("question") or "",
                        object_type,
                        [p.get("default") for p in spec.value_params(params).values()],
                    )
                    if not says_type(word, False)
                ),
            ]
            old = spec.old_words(
                codes,
                [*spec.object_names(run["result"], codes), *(word for word in called if word), *before],
                [holder.get("label"), base_holder.get("label"), object_type, type_name],
            )
        if holder is not None or values_on:
            # Without objects, a step is written again only to leave its values open: the rest of
            # its words stay as laid out, whatever was written for objects in a try before.
            exact = holder is None
            moved, rejected, taken = spec.path_with_text(
                path if exact else state.path, path, args.get("path_text"), old, open_params, exact
            )
            for sid, fields in taken.items():
                state.step_texts.setdefault(sid, {}).update(fields)
            texted, step_templates = spec.path_templates(moved, path, state.step_texts, open_params, exact)
            if not exact:
                state.path = texted
        template, template_doubts = question_template(args.get("question_template"), params) if values_on else (None, [])
        if holder is not None:
            texts = spec.texts_problems(generic, texted, params, assumptions, sources, old, values=values_on, cards=cards)
            state.generic = texts.generic or state.generic
        elif values_on:
            texts = spec.texts_problems(None, texted, params, assumptions, sources, old, objects=False, values=True)
        doubts, ride = (
            spec.value_doubts(question, template, texted, step_templates, texts.generic, params, reused=asked_again)
            if values_on
            else ([], [])
        )
        # What goes back as the checks' findings do (hard), and what is only to be looked at (soft).
        hard_texts = [*texts.problems, *missing_back]
        soft = [*template_doubts, *doubts]
        templates = {
            **({"question": template} if template else {}),
            **({"steps": step_templates} if step_templates else {}),
        }
        candidate = _Built(
            model={
                "question": question,
                **({"generic": texts.generic} if texts.generic else {}),
                **({"templates": templates} if templates else {}),
                "queries": queries,
                "code": code,
                "params": params,
                "assumptions": assumptions,
                "path": texted,
                **({"settled": state.settled} if settled_on and state.settled else {}),
                "builtAt": int(time.time() * 1000),
            },
            run=run,
            rows=read["rows"],
        )
        headline = run["result"]["headline"]
        note_step("try_model", True, f"{headline['label']} {spec.value_text(headline['value'], headline.get('unit'))}")
        progress.set(tried=run)
        absent = absent_problems(run, read["data"])
        lacking = [
            *absent,
            *([] if run["result"].get("summary") else [wi.text("build.build_model.13")]),
            *(
                spec.Problem(
                    wi.text("build.build_model.14", sid=sid),
                    wi.text("build.build_model.said14", no=spec.step_no(texted, sid), label=_label(texted, sid)),
                )
                for sid in spec.steps_missing(texted, run["result"].get("steps"))
            ),
            *spec.kind_problems(texted, run["result"]),
            *adjust_problems(params, run["result"], texted),
            *([] if assumptions else [no_assumptions()]),
        ]
        if lacking:
            # Whole first; what its words lack goes back with it, and to the checks once it is. Doubts
            # said now are not taken as told: once it is whole they are said again.
            state.draft = candidate.with_checks([*lacking, *hard_texts])
            return try_report(
                read["rows"], run, texted, params, assumptions, absent, [*rejected, *hard_texts, *soft[: spec.DOUBTS_MAX], *ride]
            )
        answer = json.loads(try_report(read["rows"], run, texted, params, assumptions, absent, rejected))
        # Out of time during the checks, it is kept as it is, said to be unchecked.
        state.draft = candidate.with_checks(hard_texts)
        say(phase="checking", round=state.sent_back + 1)
        others: asyncio.Future | None = None

        def others_now() -> asyncio.Future:
            """Other objects of the type to try the model for, found once a try for both the
            trials and the reading back: those the rows read before it was run are of, its queries
            not read again unless that read was too slow to wait for."""
            nonlocal others
            if others is None:
                others = asyncio.ensure_future(other_objects(holder, sent, on_kn, rows=rows))
            return others

        # The runs of the trials for other objects and for none, with the objects each was for.
        tried_runs: list[tuple[list, dict]] = []

        async def run_on(data: dict, values: dict) -> dict:
            tried = await run_script(stage.caller, code, data, values)
            tried_runs.append((list(values.get(holder["name"]) or []), tried["result"]))
            return tried

        async def swapped() -> tuple[list[str], list[str]]:
            if holder is None:
                return [], []
            return await swap_problems(params, sent, on_kn, run_on, old=old, others=await others_now(), path=texted, code=code)

        async def lines_read() -> tuple[list[str], list[Line]]:
            """The words shown for any objects, and those the trials' script wrote, read back for a
            count they were not written for (readback.chosen_runs), each line once: what goes back
            of them, and the lines it covers. A reading that cannot be had is not tried again."""
            if holder is None:
                return [], []
            none = unmatched_codes(holder)
            runs = chosen_runs(sorted(tried_runs, key=lambda run: run[0] == none), counts)
            lines = [
                *fixed_lines(texted, params, assumptions, counts),
                *(line for count, (_, result) in runs.items() for line in result_lines(result, count, texted)),
            ]
            lines = [line for line in lines if line.key not in state.lines_done]
            if not lines:
                return [], []
            label = holder.get("label") or type_name or object_type or ""
            verdicts = await read_lines(stage.model_name, heard_of, label, lines)
            if verdicts is None:
                state.lines_done.update(line.key for line in lines)
                return [], []
            state.lines_done.update(line.key for line, verdict in zip(lines, verdicts) if verdict is None)
            sep = wi.text("spec.describe_path.5")
            return miscounted(lines, verdicts, {count: sep.join(str(c) for c in codes) for count, (codes, _) in runs.items()})

        async def swapped_then_read() -> tuple[tuple[list[str], list[str]], tuple[list[str], list[Line]]]:
            """The trials for other objects, then the reading of the words they wrote."""
            swap = await swapped()
            return swap, await lines_read()

        async def hear(generic: str | None) -> Heard | None:
            """The generic read back with other numbers of objects put in, once each: against the
            question it is written from (`heard_of`)."""
            if holder is None or not generic:
                return None
            if generic in state.heard:
                return state.heard[generic]
            codes = list(holder.get("default") or [])
            # Built on another in other words (沿用 #2…), it is read on its own as well, as the card
            # shows it, though no other count is left to show.
            shown = examples(
                generic, params, codes, await others_now(), spec.object_name_map(run["result"], codes), whole=asked_again
            )
            if not shown:
                return None
            state.heard[generic] = await read_back(stage.model_name, heard_of, generic, shown, again=asked_again)
            return state.heard[generic]

        # Every way of changing it moves a figure and the defaults leave each step a figure; a model
        # for objects holds for other objects and for objects with no data, and its generic reads
        # well with any number of them: all at once, so what is found goes back in one round.
        found, ((swap_found, notes), (counted, counted_lines)), heard = await asyncio.gather(
            check_problems(
                params,
                texted,
                run,
                lambda values: run_script(stage.caller, code, read["data"], values),
                told=state.told,
                actual=args.get("actual"),
            ),
            swapped_then_read(),
            hear(texts.generic),
        )
        if heard and (heard.alone or not heard.reads_well) and told_of(heard) in state.told:
            # Read wrong, told once, and handed in again as it was: kept, with no line. The reader
            # may be wrong, and a generic not kept leaves the card the question of other objects.
            heard = Heard(True)
        generic, heard_back, fixed = settle(
            texts.generic,
            heard,
            lambda text: spec.generic_problems(text, params, sources, old, values_on, cards=cards),
            texts.asked,
            params,
            counts,
        )
        if fixed:
            # The reader's correction holds: it is the generic now, and needs no reading again.
            candidate.model["generic"] = state.generic = generic
            state.heard[generic] = Heard(True)
            answer["generic"] = fixed
        elif generic is None:
            candidate.model.pop("generic", None)
        hard = [*found, *swap_found, *hard_texts, *heard_back]
        # Lines read wrong for another count go back as doubts do, after them: the reader may be wrong.
        fresh = [doubt for doubt in soft if doubt not in state.told][: spec.DOUBTS_MAX]
        fresh += [text for text in counted if text not in state.told]
        extra = [line for line in ride if line not in state.told]
        notes = [*notes, *missing_notes, *picked_notes, *map(spec.said_of, earlier)]
        note_step("check", not hard, hard[0] if hard else wi.text("build.build_model.15"))
        if hard and state.sent_back < CHECK_ROUNDS:
            state.sent_back += 1
            state.told.update([*hard, *fresh, *extra])
            state.lines_done.update(line.key for line in counted_lines)
            state.draft = candidate.with_checks(hard)
            answer["checks"] = wi.text("build.build_model.16") + "\n".join(f"- {p}" for p in [*hard, *fresh, *extra])
        elif fresh and not hard and not state.soft_sent:
            # Passed, it is kept while the doubts go back: once a build, taking no round.
            state.soft_sent = True
            state.told.update([*fresh, *extra])
            state.lines_done.update(line.key for line in counted_lines)
            state.passed = candidate.with_checks(notes)
            answer["checks"] = wi.text("build.values.soft_head") + "\n".join(f"- {p}" for p in [*fresh, *extra])
        elif hard and state.passed is not None:
            # Past the rounds, the model that passed before is kept rather than this one.
            state.built = state.passed
        else:
            # Past the rounds, an unheld generic is not kept (the model is) and that is said with it;
            # doubts are never said with a model.
            state.built = candidate.with_checks([*hard, *notes])
        return spec.dumps(answer)

    async def picked_said(
        param: dict, codes: list, sent: dict[str, str], code: str, assumptions: list[str], on_kn: Any
    ) -> tuple[list[str], list[str], list[ObjectRows] | None]:
        """What goes back to the AI, and what is said with the model, of the queries that pick the
        objects built for (`codes`) out by a value only they have (check.picked_problems), looked
        for once for the same queries; and of the values those objects decide its queries and
        script (`code`) write in (check.tied_values), worked out each try from the rows of its
        queries for objects, read once for those queries (check.objects_rows; given back for the
        others to try it for). Either goes back once, before the model is run, its queries given
        one more read; a value the objects decide, once for each place and value told (as many as
        PLACES_TOLD a try: those past it go back the next). After that it is only said: the value
        may be a condition the question sets; one the definitions (`assumptions`) write is not, for
        they say it with the model."""
        where = (param.get("object_type"), param.get("key"), tuple(codes), tuple(sorted(sent.items())))
        at = (tuple((name, text) for name, text in sent.items() if _NAMES_OBJECTS.search(text)), tuple(codes))

        async def picked_now() -> None:
            if where not in state.picked:
                properties = spec.text_properties(kn, param.get("object_type"), param.get("key"))
                state.picked[where] = await picked_problems(param, properties, codes, sent, on_kn)

        async def rows_now() -> None:
            if at not in state.rows:
                state.rows[at] = await objects_rows(sent, codes, on_kn)

        await asyncio.gather(picked_now(), rows_now())
        found, names, pairs = state.picked[where]
        rows = state.rows[at]
        tied = tied_values(rows, sent, code, codes, pairs)
        back = [problem for problem in found if problem not in state.told]
        # The places not told yet, those past PLACES_TOLD left for the next try.
        told = [hit for hit in tied if (hit.where, hit.value.casefold()) not in state.tied_told][:PLACES_TOLD]
        if told:
            back.append(tied_problem(told, param.get("key") or ""))
        if back:
            state.told.update(back)
            state.tied_told.update((hit.where, hit.value.casefold()) for hit in told)
            state.rereads.update([*names, *(hit.query for hit in told if hit.query)])
        kept = [hit for hit in tied if not spec.mentioned("\n".join(assumptions), [hit.value])]
        notes = [spec.said_of(problem) for problem in found]
        if kept:
            notes.append(spec.said_of(tied_problem(kept, param.get("key") or "")))
        return back, notes, rows

    async def missing_said(param: dict, on_kn: Any) -> tuple[list[str], list[str]]:
        """What goes back to the AI, and what is said with the model, of the objects of the
        objects parameter's default its key does not find; looked for once each. Those given
        with the question go back once: the network may really have none of them."""
        codes = list(param.get("default") or [])
        where = (param.get("object_type"), param.get("key"), tuple(codes))
        if where not in state.missing:
            state.missing[where] = await missing_objects(param, on_kn)
        missing = state.missing[where]
        if not missing:
            return [], []
        object_type = param.get("object_type")
        type_name = kn["objectTypes"].get(object_type, {}).get("name") if isinstance(object_type, str) else None
        back, notes = spec.missing_problems(param, missing, type_name, objects is not None)
        if objects is not None:
            back = [problem for problem in back if problem not in state.told]
        return back, notes

    def question_template(given: Any, params: Any) -> tuple[str | None, list[str]]:
        """The question with its values left open as this try has it, and the doubts about the one
        given: one given that holds is kept for later tries; one left out is the one kept, while
        it still holds. One that no longer does (a parameter renamed, dropped or its default
        changed) is dropped without a word: what it left open is said again as unmarked."""
        if isinstance(given, str) and given.strip():
            template, doubts = spec.question_template_of(given, question, params)
            if not doubts:
                state.template = template
            return template, doubts
        if state.template is not None and spec.question_template_of(state.template, question, params)[0] is None:
            state.template = None
        return state.template, []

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
    # What try_model's generic and path_text are, for a model for objects and where the page
    # fills in values: path_text is offered for either.
    generic_said = [wi.text("build.TRY_SCHEMA.generic"), *([wi.text("build.TRY_SCHEMA.generic_values")] if values_on else [])]
    path_text_said = [
        *([wi.text("build.TRY_SCHEMA.path_text")] if objects_on else []),
        *([wi.text("build.TRY_SCHEMA.path_text_values")] if values_on else []),
    ]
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
                    **(
                        {"generic": {"type": "string", "description": wi.text("spec.describe_kn.1").join(generic_said)}}
                        if objects_on
                        else {}
                    ),
                    **(
                        {
                            "path_text": {
                                "type": "object",
                                "description": wi.text("spec.describe_kn.1").join(path_text_said),
                                "properties": {
                                    sid: {
                                        "type": "object",
                                        "properties": {"label": {"type": "string"}, "does": {"type": "string"}},
                                    }
                                    for sid in ids
                                },
                                "additionalProperties": False,
                            },
                        }
                        if path_text_said
                        else {}
                    ),
                    **(
                        {
                            "question_template": {
                                "type": "string",
                                "description": wi.text("build.TRY_SCHEMA.question_template"),
                            }
                        }
                        if values_on
                        else {}
                    ),
                    **(
                        {"settled": spec.settled_schema(wi.text("build.TRY_SCHEMA.settled"))}
                        if settled_on
                        else {}
                    ),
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
                "required": ["params", "assumptions", "code", *(["settled"] if settled_on else [])],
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
    # A model for objects is told what of it is to hold for any (build.objects.texts); where the
    # page fills in values, what of its words is to leave them open (build.values.texts).
    texts_section = wi.text("build.objects.texts") if objects_on else ""
    values_section = wi.text("build.values.texts") if values_on else ""
    user = (
        wi.text("build.build_model.23", describe_kn=spec.describe_kn(kn), describe_path=spec.describe_path(path, kn), question=question)
        + (f"\n\n{objects_section(kn, objects, base_model)}\n\n{texts_section}" if objects_on else "")
        + (f"\n\n{values_section}" if values_on else "")
        + (f"\n\n{wi.text('build.settled.texts')}" if settled_on else "")
        + (f"\n\n{base_section(base_model, objects_on, values_on)}" if base_model else "")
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
            # A model tried is kept, so only one that tried none is told to.
            remind=lambda: None if state.draft else wi.text("build.build_model.27"),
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
    # A model gone silent, or out of time, after a run keeps that run, with what it still lacked;
    # one that passed and went back only for doubts about its words is kept as it passed.
    done = state.built or state.passed or (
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
