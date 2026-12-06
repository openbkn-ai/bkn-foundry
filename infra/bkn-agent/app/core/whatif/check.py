"""The check a what-if model passes before it is kept.

Every way of changing it is tried in the sandbox: each switch the other way,
and each way of a per-object parameter on the object it matters most for. A way
that moves no figure is one the script left out, which the person would only
find out by setting it. A step of the path that comes to 0 as set but to a
figure some other way has had all its rows sifted out by a default, so the
first result shown answers less than was asked. A switch that, turned, brings
steps with a figure to 0 has sifted out all their rows: most often its filter
names values the data does not have, guessed rather than read. What is found
goes back to the AI that built the model, to fix; that last only once, for the
data may really have none, and so does a switch that moves nothing, for the data
may give it nothing to tell apart. Each problem says what to change for the AI, and
only what is wrong for the person reading the model (see spec.Problem). A step whose
figure is a yes or no is left out of what comes to 0: no is not a step emptied.

A model for objects (an objects parameter) is then tried for a few other objects of
the same type (swap_problems): one that fails or reads more than a query may goes
back to the AI, as it would for whoever runs it for those; one that comes to 0 in
every figure is only said with the model, for those objects may really have nothing.
"""

from __future__ import annotations

import asyncio
import logging
import math
import re
from collections.abc import Collection
from dataclasses import dataclass
from typing import Awaitable, Callable

from app.core.whatif import spec
from app.commons.i18n import whatif as wi

logger = logging.getLogger(__name__)

RunScript = Callable[[dict], Awaitable[dict]]
# A query with its Cypher parameters -> its rows, and whether the platform cut them.
Cypher = Callable[[str, dict], Awaitable[tuple[list[dict], bool]]]
# The script run on the data and the values given -> the run.
RunOn = Callable[[dict, dict], Awaitable[dict]]

# Other objects of the type a model for objects is tried for.
SWAP_OBJECTS = 3
_NAMES_OBJECTS = re.compile(r"\$objects\b")
_IN_OBJECTS = re.compile(r"(?<![\w.`])([A-Za-z_]\w*\.(?:[A-Za-z_]\w*|`[^`]+`))\s+IN\s+\$objects\b", re.IGNORECASE)
_NOT_BEFORE = re.compile(r"\bNOT\s*$", re.IGNORECASE)
_RETURN = re.compile(r"\bRETURN\b", re.IGNORECASE)


def _same(a: float | bool | None, b: float | bool | None) -> bool:
    if isinstance(a, bool) or isinstance(b, bool):
        return a is b
    a, b = a or 0, b or 0
    return abs(a - b) <= 1e-9 * max(1, abs(a), abs(b))


def _moved(a: dict, b: dict) -> bool:
    """Whether any figure of one run differs from another's: the headline's or a step's."""
    if not _same(a["result"]["headline"]["value"], b["result"]["headline"]["value"]):
        return True
    a_steps, b_steps = a["result"].get("steps") or {}, b["result"].get("steps") or {}
    return any(
        not _same((a_steps.get(sid) or {}).get("value"), (b_steps.get(sid) or {}).get("value"))
        for sid in {*a_steps, *b_steps}
    )


@dataclass
class _Trial:
    values: dict
    said: str
    at: str | None
    switch: bool = False


def _trials(params: list[dict], base: dict) -> list[_Trial]:
    """The ways of changing the model tried: each switch the other way, each way on the top object."""
    trials: list[_Trial] = []
    for param in params:
        if param.get("type") == "boolean":
            on = param.get("default") is True
            trials.append(
                _Trial(
                    {param["name"]: not on},
                    wi.text("check.trials.3", label=param['label'], value=wi.text("check.trials.1") if on else wi.text("check.trials.2")),
                    param.get("at"),
                    switch=True,
                )
            )
        if param.get("type") != "per_object" or not param.get("at"):
            continue
        # The object it matters most for: the first its step lists.
        items = ((base["result"].get("steps") or {}).get(param["at"]) or {}).get("items") or []
        item = next((entry for entry in items if entry.get("key")), None)
        if item is None:
            continue
        chosen = param.get("default") if isinstance(param.get("default"), dict) else {}
        for way in (param.get("options") or [])[1:]:
            trials.append(
                _Trial(
                    {param["name"]: {**chosen, item["key"]: way}},
                    wi.text("check.trials.4", label=param['label'], name=item['name'], way=way),
                    param.get("at"),
                )
            )
    return trials


def _figure(value: float | bool) -> str:
    """A number as the AI reads it: six significant digits, no trailing zeros; yes or no as said."""
    if isinstance(value, bool):
        return spec.value_text(value)
    if value == 0:
        return "0"
    rounded = round(value, -int(math.floor(math.log10(abs(value)))) + 5)
    return str(int(rounded)) if float(rounded).is_integer() else repr(rounded)


def _counted(value: object) -> bool:
    """A figure that can come to 0 by having its rows sifted out: a number, not a yes or no."""
    return value is not None and not isinstance(value, bool)


def _zero_problems(path: dict, base: dict, tried: list[tuple[_Trial, dict | None]]) -> list[str]:
    """The steps that come to 0 as set and to a figure some other way. A step for a
    way of counting the question did not ask for is off as set, and so is left
    out, and so are its switches."""
    optional = {step["id"] for step in path["steps"] if step.get("optional")}
    problems = []
    for step in path["steps"]:
        value = ((base["result"].get("steps") or {}).get(step["id"]) or {}).get("value")
        if step.get("optional") or not _counted(value) or not _same(value, 0):
            continue
        lit = []
        for trial, run in tried:
            other = ((run or {}).get("result", {}).get("steps") or {}).get(step["id"]) if run else None
            if other is None or not _counted(other.get("value")) or (trial.at and trial.at in optional):
                continue
            if not _same(other["value"], 0):
                lit.append(wi.text("check.zero_problems.1", said=trial.said, _figure=_figure(other['value']), v=other.get('unit') or ''))
        if lit:
            joined = wi.text("spec.describe_kn.4").join(lit[:2])
            problems.append(
                spec.Problem(
                    wi.text("check.zero_problems.2", id=step['id'], label=step['label'], joined=joined),
                    wi.text("check.said.zero", no=spec.step_no(path, step["id"]), label=step["label"], joined=joined),
                )
            )
    return problems


def _emptied_problems(path: dict, base: dict, tried: list[tuple[_Trial, dict | None]]) -> list[str]:
    """The switches that, turned, bring steps with a figure as set to 0. An optional
    step's own figure is left out: switched off, it is 0 by design."""
    optional = {step["id"] for step in path["steps"] if step.get("optional")}
    steps_set = base["result"].get("steps") or {}
    problems = []
    for trial, run in tried:
        if not trial.switch or run is None:
            continue
        steps_then = run["result"].get("steps") or {}
        emptied, shown = [], []
        for step in path["steps"]:
            before = steps_set.get(step["id"]) or {}
            after = (steps_then.get(step["id"]) or {}).get("value")
            if step["id"] in optional or not _counted(before.get("value")) or not _counted(after):
                continue
            if _same(before["value"], 0) or not _same(after, 0):
                continue
            figure, unit = _figure(before["value"]), before.get("unit") or ""
            emptied.append(wi.text("check.emptied_problems.1", id=step["id"], label=step["label"], _figure=figure, v=unit))
            shown.append(wi.text("check.said.step", no=spec.step_no(path, step["id"]), label=step["label"], _figure=figure, v=unit))
        if emptied:
            sep = wi.text("spec.describe_kn.4")
            problems.append(
                spec.Problem(
                    wi.text("check.emptied_problems.2", said=trial.said, joined=sep.join(emptied[:3])),
                    wi.text("check.said.emptied", said=trial.said, joined=sep.join(shown[:3])),
                )
            )
    return problems


def _agrees(got: float | bool | None, want: float | bool) -> bool:
    """Whether the model's conclusion comes to what the data records: a yes or no the same, a
    number within 1% (a recorded figure may be rounded)."""
    if isinstance(got, bool) or isinstance(want, bool):
        return got is want
    if got is None:
        return False
    return abs(got - want) <= 0.01 * max(abs(got), abs(want)) + 1e-9


async def _actual_problems(params: list[dict], actual: dict | None, run: RunScript) -> list[str]:
    """The conclusion with nothing changed, against what the data records it actually was."""
    from app.core.whatif.compute import SandboxError

    if not actual:
        return []
    want = actual["value"]
    try:
        # The objects the data was read for, not any the AI sets: the script works out from that data.
        result = await run(spec.bound_values(params, actual["values"]))
    except SandboxError as error:
        last = " ".join(str(error).split("\n")[-3:])
        return [spec.Problem(wi.text("check.actual.failed", last=last), wi.text("check.said.actual_failed"))]
    headline = result["result"]["headline"]
    got = headline.get("value")
    if _agrees(got, want):
        return []
    unit = headline.get("unit")
    got_text, want_text, source = spec.value_text(got, unit), spec.value_text(want, unit), actual.get("source", "")
    return [
        spec.Problem(
            wi.text("check.actual.differs", got=got_text, want=want_text, source=source),
            wi.text("check.said.actual", got=got_text, want=want_text, source=source),
        )
    ]


async def check_problems(
    params: list[dict], path: dict, base: dict, run: RunScript, told: Collection[str] = (), actual: dict | None = None
) -> list[str]:
    """What is wrong with the model as tried, worded for the AI that wrote it (each a
    spec.Problem, with how the person reads it): the
    ways of changing it that change nothing or fail, the steps the defaults sift
    everything out of, and the switches that sift everything out of steps or move
    nothing, unless the AI was already told that (`told`, what went back before); empty when it
    passes. `base` is the run with the defaults; `run` runs the script with the
    values given (all of them). With `actual` (what the data records the conclusion
    was, and the values under which nothing changes), the model must come to it."""
    from app.core.whatif.compute import SandboxError

    trials = _trials(params, base)

    async def try_one(trial: _Trial) -> tuple[_Trial, dict | None, str | None]:
        try:
            return trial, await run(spec.values_for(params, trial.values)), None
        except SandboxError as error:
            last = " ".join(str(error).split("\n")[-3:])
            problem = spec.Problem(
                wi.text("check.check_problems.1", said=trial.said, last=last), wi.text("check.said.failed", said=trial.said)
            )
            return trial, None, problem

    outcomes = await asyncio.gather(*(try_one(trial) for trial in trials))
    inert = []
    for trial, result, problem in outcomes:
        if problem:
            inert.append(problem)
        elif result is not None and not _moved(result, base):
            # A switch may change nothing because the data gives it nothing to tell apart: said once.
            said = (
                spec.Problem(wi.text("check.check_problems.3", said=trial.said), wi.text("check.said.switch_same", said=trial.said))
                if trial.switch
                else spec.Problem(wi.text("check.check_problems.2", said=trial.said), wi.text("check.said.param_same", said=trial.said))
            )
            if not (trial.switch and said in told):
                inert.append(said)
    tried = [(trial, result) for trial, result, _ in outcomes]
    emptied = [problem for problem in _emptied_problems(path, base, tried) if problem not in told]
    return await _actual_problems(params, actual, run) + inert + _zero_problems(path, base, tried) + emptied


def _turned(queries: dict[str, str]) -> tuple[str, str] | None:
    """The model's first query that names $objects, with its `<expr> IN $objects` turned into
    `NOT <expr> IN $objects`, and the column its RETURN gives that expression as: the objects
    it then reads are others of the same kind. None when it is not written so."""
    query = next((text for text in queries.values() if _NAMES_OBJECTS.search(text)), None)
    match = _IN_OBJECTS.search(query) if query else None
    if query is None or match is None or _NOT_BEFORE.search(query[: match.start()]):
        return None
    returns = list(_RETURN.finditer(query))
    if not returns:
        return None
    # Bounded on the left as the filter is: `cp.code` is not `p.code`.
    column = re.search(
        r"(?<![\w.`])" + re.escape(match.group(1)) + r"\s+AS\s+(`[^`]+`|[A-Za-z_]\w*)",
        query[returns[-1].end():],
        re.IGNORECASE,
    )
    if column is None:
        return None
    return query[: match.start()] + "NOT " + query[match.start():], column.group(1).strip("`")


async def _others(param: dict, queries: dict[str, str], cypher: Cypher) -> list:
    """Up to SWAP_OBJECTS other objects to try the model for: from its first query that names
    $objects turned round, else from the object type itself; none when neither finds any."""
    objects = list(param.get("default") or [])
    texts = all(isinstance(code, str) for code in objects)
    finds = [turned] if (turned := _turned(queries)) else []
    object_type, key = param.get("object_type"), param.get("key")
    if isinstance(object_type, str) and isinstance(key, str) and "`" not in object_type + key:
        finds.append(
            (f"MATCH (n:`{object_type}`) WHERE NOT n.`{key}` IN $objects RETURN n.`{key}` AS k LIMIT {SWAP_OBJECTS}", "k")
        )
    for query, column in finds:
        try:
            rows, _ = await cypher(spec.limited(query)[0], {"objects": objects})
        except Exception as error:  # finding no others leaves the model untried, not wrong
            logger.info("[BknAgent] what-if: no other objects found to try the model for: %s", error)
            continue
        found: list = []
        for row in rows:
            value = row.get(column) if isinstance(row, dict) else None
            fits = (isinstance(value, str) and value.strip()) if texts else spec.is_number(value)
            if fits and value not in objects and value not in found:
                found.append(value)
                if len(found) == SWAP_OBJECTS:
                    break
        if found:
            return found
    return []


async def swap_problems(
    params: list[dict], queries: dict[str, str], cypher: Cypher, run: RunOn
) -> tuple[list[str], list[str]]:
    """A model for objects tried for up to SWAP_OBJECTS other objects of the same type, its
    queries read again for them and its script run on what they read: what goes back to the AI
    (each a spec.Problem: a read or run that fails, a query that reads more than it may), and
    what is only said with the model (every figure 0 for them). Nothing for a model without an
    objects parameter, or when no other objects are found."""
    from app.core.whatif.compute import CONCURRENCY, SandboxError

    param = spec.objects_param(params)
    if param is None:
        return [], []
    others = await _others(param, queries, cypher)
    if not others:
        return [], []
    codes = wi.text("spec.describe_path.5").join(str(code) for code in others)
    parameters = {"objects": others}
    gate = asyncio.Semaphore(CONCURRENCY)

    async def read_one(name: str, query: str) -> tuple[str, list[dict], bool]:
        text, capped = spec.limited(query)
        async with gate:
            try:
                rows, cut = await cypher(text, parameters)
            except Exception as error:  # said with the query's name, as read_data says it
                raise RuntimeError(wi.text("compute.read_data.1", name=name, error=error)) from None
        return name, rows, bool(cut or (capped and len(rows) >= spec.ROW_CAP))

    def failed(last: str) -> tuple[list[str], list[str]]:
        told = wi.text("check.swap.failed", codes=codes, last=last)
        return [spec.Problem(told, wi.text("check.said.swap_failed", codes=codes))], []

    try:
        read = await asyncio.gather(*(read_one(name, query) for name, query in queries.items()))
    except Exception as error:  # what the platform said is what the AI fixes the query by
        return failed(str(error)[:600])
    cut = next(((name, len(rows)) for name, rows, capped in read if capped), None)
    if cut:
        told = wi.text("check.swap.cut", codes=codes, name=cut[0], len=cut[1])
        return [spec.Problem(told, wi.text("check.said.swap_cut", codes=codes, name=cut[0]))], []
    try:
        tried = await run({name: rows for name, rows, _ in read}, spec.bound_values(params, None, others))
    except SandboxError as error:
        return failed(" ".join(str(error).split("\n")[-3:]))
    result = tried["result"]
    figures = [result["headline"].get("value"), *((step or {}).get("value") for step in (result.get("steps") or {}).values())]
    counted = [value for value in figures if _counted(value)]
    if counted and all(_same(value, 0) for value in counted):
        return [], [wi.text("check.swap.zero", codes=codes)]
    return [], []
