"""The check a what-if model passes before it is kept.

Every way of changing it is tried in the sandbox: each switch the other way,
and each way of a per-object parameter but the one the defaults set, on the object
it matters most for (unchanged as the page sets it: the object left out). A way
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

A model for objects (an objects parameter) is also tried for a few other objects of
the same type (swap_problems): one that fails or reads more than a query may goes
back to the AI, as it would for whoever runs it for those; so does one whose result
still names the objects it was built for, its script having written them in, said
with where and the lines of the script that write them; one that comes to 0 in every
figure is only said with the model, for those objects may really have nothing. It is
tried as well for a code no object has, as for objects the data has nothing for: one
that fails then goes back, for any query may read nothing for objects that are there.
Before it is run, its queries are looked at for a value only the objects it is built for
have (picked_problems): a query that picks them out by their name, say, reads them
whatever objects the model is run for. So is what its queries and script write in that
those objects decide (tied_values): its queries for them, read for them and for every
other object in turn until one reads data of theirs, not only the objects themselves
(objects_rows), show a column each object has one value of, theirs alone
among the others' (a player's team); another query or the script that writes that value
in (the team's code; in a query, a number as a number and text quoted) reads or works out by it
whatever objects the model is run for. The others the model is tried for are of those rows
as well, first of a query that reads more than the objects themselves: objects with data.
"""

from __future__ import annotations

import asyncio
import logging
import math
import re
from collections import Counter
from collections.abc import Collection
from dataclasses import dataclass, field
from typing import Any, Awaitable, Callable, Iterator, NamedTuple

from app.core.whatif import chain, spec
from app.commons.i18n import whatif as wi

logger = logging.getLogger(__name__)

RunScript = Callable[[dict], Awaitable[dict]]
# A query with its Cypher parameters -> its rows, and whether the platform cut them.
Cypher = Callable[[str, dict], Awaitable[tuple[list[dict], bool]]]
# The script run on the data and the values given -> the run.
RunOn = Callable[[dict, dict], Awaitable[dict]]

# Other objects of the type a model for objects is tried for.
SWAP_OBJECTS = 3
# The code a model for objects is tried for as objects the data has nothing for, when they are
# given as text: no object has it (see unmatched_codes).
NO_OBJECT_CODE = "__no_object__"
# Places of a result for other objects said to still name the objects built for: to the AI, and
# to the person reading the model.
PLACES_TOLD = 5
PLACES_SAID = 3
# The column a query for objects is given for the object each row is of, when its RETURN does not
# give the expression it filters on.
OBJECT_COLUMN = "__object"
# How long the rows of a model's query for objects may take to read before it is run without them.
OBJECT_ROWS_TIMEOUT_S = 15
# A column goes with the object, not the row, when this share at least of the other objects with
# two rows or more has one value of it; looked at only with APART_MIN such objects at least.
AGREE = 0.9
# Other objects with two rows or more, at least, for a column to be told to go with the row (AGREE).
APART_MIN = 3
_NAMES_OBJECTS = re.compile(r"\$objects\b")
_IN_OBJECTS = re.compile(r"(?<![\w.`])([A-Za-z_]\w*\.(?:[A-Za-z_]\w*|`[^`]+`))\s+IN\s+\$objects\b", re.IGNORECASE)
_NOT_BEFORE = re.compile(r"\bNOT\s*$", re.IGNORECASE)
_RETURN_START = re.compile(r"\bRETURN\b(?:\s+DISTINCT\b)?", re.IGNORECASE)
_WITH = re.compile(r"\bWITH\b(?:\s+DISTINCT\b)?", re.IGNORECASE)
_OPERATOR_BEFORE = re.compile(r"\b(?:STARTS|ENDS)\s*$", re.IGNORECASE)
_QUOTED = re.compile(r"'(?:[^'\\]|\\.)*'|\"(?:[^\"\\]|\\.)*\"")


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


# Objects of its step a per-object way is tried on, in the order the step lists them, before it is
# said to change nothing: the first may be one another parameter changes already, or one the data
# has nothing to tell apart for (a product with nothing scheduled, for "only what is not scheduled").
TRY_OBJECTS = 3


@dataclass
class _Trial:
    values: dict
    said: str
    at: str | None
    switch: bool = False
    # An object set back to unchanged: what a step comes to then is no sign the defaults sift it
    # out, for the change itself may bring it to 0.
    undone: bool = False
    # The same way on the next objects the step lists, tried in turn when this one changes nothing.
    then: list["_Trial"] = field(default_factory=list)


def _trials(params: list[dict], base: dict) -> list[_Trial]:
    """The ways of changing the model tried: each switch the other way, and each way on the top
    object but the one the defaults set it to (unchanged when they do not), which is the run as
    set, with the same way on the next TRY_OBJECTS - 1 objects of its step to try in turn when it
    changes nothing (`then`). Unchanged is tried as the page sets it, with the object left out of
    the default."""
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
        # The object it matters most for: the first its step lists; then the next ones.
        items = ((base["result"].get("steps") or {}).get(param["at"]) or {}).get("items") or []
        picked = [entry for entry in items if entry.get("key")][:TRY_OBJECTS]
        if not picked:
            continue
        chosen = param.get("default") if isinstance(param.get("default"), dict) else {}
        options = param.get("options") or []

        def way_on(item: dict, index: int, way: str) -> _Trial | None:
            # The object's own entry of the default, by code in any case as the page reads it.
            code = spec.code_key(item["key"]).casefold()
            key = next((k for k in chosen if spec.code_key(k).casefold() == code), item["key"])
            now = spec.code_key(chosen[key]) if key in chosen else spec.code_key(options[0]) if options else None
            if spec.code_key(way) == now:
                return None
            ways = {k: v for k, v in chosen.items() if k != key} if index == 0 else {**chosen, key: way}
            return _Trial(
                {param["name"]: ways},
                wi.text("check.trials.4", label=param['label'], name=item['name'], way=way),
                param.get("at"),
                undone=index == 0,
            )

        for index, way in enumerate(options):
            trial = way_on(picked[0], index, way)
            if trial is None:
                continue
            trial.then = [other for other in (way_on(item, index, way) for item in picked[1:]) if other is not None]
            trials.append(trial)
    return trials


def _figure(value: float | bool) -> str:
    """A number as the AI reads it: six significant digits, no trailing zeros; yes or no as said."""
    if isinstance(value, bool):
        return spec.value_text(value)
    if value == 0:
        return "0"
    rounded = round(value, -int(math.floor(math.log10(abs(value)))) + 5)
    return str(int(rounded)) if float(rounded).is_integer() else repr(rounded)


def _why(error: Exception) -> str:
    """Why a run failed, in the last lines of the error itself: not the output the script printed
    before it, which its message ends with."""
    lines = [line for line in (getattr(error, "reason", None) or str(error)).splitlines() if line.strip()]
    return " ".join(lines[-3:])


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
            if other is None or not _counted(other.get("value")) or (trial.at and trial.at in optional) or trial.undone:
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
        last = _why(error)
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
            last = _why(error)
            problem = spec.Problem(
                wi.text("check.check_problems.1", said=trial.said, last=last), wi.text("check.said.failed", said=trial.said)
            )
            return trial, None, problem

    async def moves_elsewhere(trial: _Trial) -> bool:
        """Whether the way, on one of the next objects its step lists, changes a figure."""
        for other in trial.then:
            _, result, problem = await try_one(other)
            if problem is None and result is not None and _moved(result, base):
                return True
        return False

    outcomes = await asyncio.gather(*(try_one(trial) for trial in trials))
    still = [trial for trial, result, problem in outcomes if not problem and result is not None and not _moved(result, base)]
    elsewhere = await asyncio.gather(*(moves_elsewhere(trial) for trial in still))
    moved_elsewhere = {id(trial) for trial, moved in zip(still, elsewhere) if moved}
    inert = []
    for trial, result, problem in outcomes:
        if problem:
            inert.append(problem)
        elif result is not None and not _moved(result, base) and id(trial) not in moved_elsewhere:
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


def _keyed(query: str) -> tuple[str, str, int] | None:
    """A query that names $objects as `<expr> IN $objects`, not NOT, with the column its last RETURN
    gives that expression as: when it gives none, given first here as OBJECT_COLUMN, and first in
    each WITH between the filter and that RETURN that does not pass everything on (WITH *), as the
    expression in the first and OBJECT_COLUMN after (a WITH that sums by something else drops the
    variable it filters on). With where the filter starts in it, to turn it round. None when it is
    not written so, or returns everything (RETURN *), which takes no column before it."""
    match = _IN_OBJECTS.search(query)
    if match is None or _NOT_BEFORE.search(query[: match.start()]):
        return None
    returns = list(_RETURN_START.finditer(query))
    if not returns:
        return None
    last = returns[-1]
    # Bounded on the left as the filter is: `cp.code` is not `p.code`.
    column = re.search(
        r"(?<![\w.`])" + re.escape(match.group(1)) + r"\s+AS\s+(`[^`]+`|[A-Za-z_]\w*)", query[last.end():], re.IGNORECASE
    )
    if column is not None:
        return query, column.group(1).strip("`"), match.start()
    if match.start() >= last.end() or query[last.end():].lstrip().startswith("*"):
        return None
    # Read with the literals blanked out, so that nothing quoted is taken for a WITH; not the
    # operators STARTS WITH and ENDS WITH.
    blank = _QUOTED.sub(lambda quoted: " " * len(quoted.group(0)), query)
    parts, at, carried = [], 0, match.group(1)
    for clause in _WITH.finditer(blank, match.end(), last.start()):
        if _OPERATOR_BEFORE.search(blank[: clause.start()]) or blank[clause.end():].lstrip().startswith("*"):
            continue
        parts.append(f"{query[at: clause.end()]} {carried} AS {OBJECT_COLUMN},")
        at, carried = clause.end(), OBJECT_COLUMN
    returned = OBJECT_COLUMN if carried == OBJECT_COLUMN else f"{carried} AS {OBJECT_COLUMN}"
    return f"{''.join(parts)}{query[at: last.end()]} {returned},{query[last.end():]}", OBJECT_COLUMN, match.start()


def _turned(queries: dict[str, str]) -> list[tuple[str, str, str, str]]:
    """The model's queries that name $objects as _keyed reads them, in order: each one's name, the
    query as _keyed gives it, that query with its `<expr> IN $objects` turned into
    `NOT <expr> IN $objects` (the objects it then reads are others of the same kind), and the
    column of the object each row is of. Not one that is not written so."""
    turned = []
    for name, text in queries.items():
        keyed = _keyed(text) if _NAMES_OBJECTS.search(text) else None
        if keyed is not None:
            query, column, start = keyed
            turned.append((name, query, query[:start] + "NOT " + query[start:], column))
    return turned


@dataclass(frozen=True)
class ObjectRows:
    """The rows of a model's query for objects (`name`), read for the objects built for (`mine`)
    and for every other object (`theirs`), with the column of the object each is of."""

    name: str
    column: str
    mine: list[dict]
    theirs: list[dict]


async def objects_rows(queries: dict[str, str], codes: list, cypher: Cypher) -> list[ObjectRows] | None:
    """The rows of the model's queries for objects (see _turned) for the objects built for (`codes`)
    and turned round for every other, each with the column of its object: a query at a time, in
    the order of `queries`, until one reads data of theirs (_apart). One that reads only the objects
    themselves (a node read by its key) gives what they decide of their own, but not through what
    they relate to (a player's team); reading every query for every other object may take long.
    One whose reads fail (as when it filters in a way _keyed cannot carry) is left out; none is read
    once OBJECT_ROWS_TIMEOUT_S has passed. None when none could be read in that time: too slow to
    wait for before the model is run, not known to fail."""
    turned = _turned(queries)
    if not turned or not codes:
        return []
    parameters = {"objects": list(codes)}
    found: list[ObjectRows] = []
    try:
        async with asyncio.timeout(OBJECT_ROWS_TIMEOUT_S):
            for name, keyed, other, column in turned:
                try:
                    (mine, _), (theirs, _) = await asyncio.gather(
                        cypher(spec.limited(keyed)[0], parameters), cypher(spec.limited(other)[0], parameters)
                    )
                except Exception as error:  # not knowing is not a fault of the model
                    logger.info("[BknAgent] what-if: the rows of a model's query for objects could not be read for others: %r", error)
                    continue
                found.append(
                    ObjectRows(name, column, [r for r in mine if isinstance(r, dict)], [r for r in theirs if isinstance(r, dict)])
                )
                if _apart(found[-1], codes):
                    break
    except TimeoutError:
        logger.info("[BknAgent] what-if: the rows of a model's queries for objects took too long to read for others")
        return found or None
    return found


def _apart(rows: ObjectRows, codes: Collection) -> bool:
    """Whether a query for objects reads two rows or more for APART_MIN other objects at least: what
    it reads for each is data of theirs, not only the object itself (a node read by its key)."""
    built = {spec.code_key(code) for code in codes}
    counts = Counter(
        spec.code_key(row[rows.column]) for row in rows.theirs if row.get(rows.column) is not None
    )
    return sum(count >= 2 for key, count in counts.items() if key not in built) >= APART_MIN


async def other_objects(
    param: dict, queries: dict[str, str], cypher: Cypher, rows: list[ObjectRows] | None = None
) -> list:
    """Up to SWAP_OBJECTS other objects to try the model for: those its queries that name $objects
    read turned round (`rows`, as objects_rows read them), first those of a query that reads two
    rows or more for some (_apart), objects with data, then those of any; when they were not read
    (None), those the first of them reads turned round, read here; else from the object type
    itself; none when neither finds any."""
    objects = list(param.get("default") or [])
    texts = all(isinstance(code, str) for code in objects)

    def found_in(read: list[dict], column: str) -> list:
        found: list = []
        for row in read:
            value = row.get(column) if isinstance(row, dict) else None
            fits = (isinstance(value, str) and value.strip()) if texts else spec.is_number(value)
            if fits and value not in objects and value not in found:
                found.append(value)
                if len(found) == SWAP_OBJECTS:
                    break
        return found

    for source in sorted(rows or [], key=lambda source: not _apart(source, objects)):
        if found := found_in(source.theirs, source.column):
            return found
    finds: list[tuple[str, str]] = []
    if rows is None and (turned := _turned(queries)):
        finds.append(turned[0][2:])
    object_type, key = param.get("object_type"), param.get("key")
    if isinstance(object_type, str) and isinstance(key, str) and "`" not in object_type + key:
        finds.append(
            (f"MATCH (n:`{object_type}`) WHERE NOT n.`{key}` IN $objects RETURN n.`{key}` AS k LIMIT {SWAP_OBJECTS}", "k")
        )
    for query, column in finds:
        try:
            read, _ = await cypher(spec.limited(query)[0], {"objects": objects})
        except Exception as error:  # finding no others leaves the model untried, not wrong
            logger.info("[BknAgent] what-if: no other objects found to try the model for: %s", error)
            continue
        if found := found_in(read, column):
            return found
    return []


def unmatched_codes(param: dict) -> list:
    """The objects a model for objects is tried for as objects the data has nothing for: a code
    of the kind of its default that no object has. Below every default and 0 for numbers;
    NO_OBJECT_CODE for text, made longer while it is one of the default."""
    default = list(param.get("default") or [])
    if default and all(spec.is_number(code) for code in default):
        return [min(min(default), 0) - 1]
    code = NO_OBJECT_CODE
    while code in default:
        code += "_"
    return [code]


async def missing_objects(param: dict, cypher: Cypher) -> list | None:
    """The objects of the objects parameter's default its object type has none of by its key, as
    the default writes them: the queries read nothing for those. Compared by spec.code_key, so a
    code the network gives as a number is the default's as text. None when it cannot be told:
    no type or key to look in, one with a backtick, or the query fails."""
    object_type, key = param.get("object_type"), param.get("key")
    codes = list(param.get("default") or [])
    if not (isinstance(object_type, str) and object_type and isinstance(key, str) and key) or "`" in object_type + key or not codes:
        return None
    query = f"MATCH (n:`{object_type}`) WHERE n.`{key}` IN $objects RETURN DISTINCT n.`{key}` AS k"
    try:
        rows, _ = await cypher(spec.limited(query)[0], {"objects": codes})
    except Exception as error:  # not knowing is not a fault of the model
        logger.info("[BknAgent] what-if: the objects of a model could not be looked for: %s", error)
        return None
    found = {spec.code_key(row.get("k")) for row in rows if isinstance(row, dict) and row.get("k") is not None}
    return [code for code in codes if spec.code_key(code) not in found]


async def picked_problems(
    param: dict, properties: list[str], codes: list, queries: dict[str, str], cypher: Cypher
) -> tuple[list[str], list[str], list[tuple[str, str]]]:
    """Where the queries of a model for objects pick them out by what only they have, so read them
    whatever objects it is run for (as a spec.Problem), with the names of those queries and each
    query with the value it writes (for tied_values to leave out): a quoted
    literal, in any case, that is the value of one of `properties` (text properties of their type,
    see spec.text_properties) some of `codes` (the objects built for) have and no other object of
    the type has. One of ASCII alone counts from HARDCODED_MIN characters, as a code does; another
    is a condition, not what picks them out. A query that reads its objects as $objects picks them
    out by it only where it reads that property: else it is a condition on other nodes (a key
    part's '是', a stage's 'Final'). Nothing when it cannot be told: no type, key, property or code
    to read by, a type or key with a backtick, or a query that fails."""
    object_type, key = param.get("object_type"), param.get("key")
    if not (isinstance(object_type, str) and object_type and isinstance(key, str) and key) or "`" in object_type + key:
        return [], [], []
    if not codes or not properties:
        return [], [], []
    columns = ", ".join(f"n.`{name}` AS v{i}" for i, name in enumerate(properties))
    query = f"MATCH (n:`{object_type}`) WHERE n.`{key}` IN $objects RETURN n.`{key}` AS k, {columns}"
    folded = {name: text.casefold() for name, text in queries.items()}
    # (property, value) -> the object that has it and the queries that write it in.
    found: dict[tuple[str, str], tuple[str, list[str]]] = {}
    try:
        rows, _ = await cypher(spec.limited(query)[0], {"objects": list(codes)})
    except Exception as error:  # not knowing is not a fault of the model
        logger.info("[BknAgent] what-if: the values of the objects of a model could not be read: %s", error)
        return [], [], []
    for row in rows:
        for i, name in enumerate(properties):
            value = row.get(f"v{i}") if isinstance(row, dict) else None
            mark = value.strip().casefold() if isinstance(value, str) else ""
            if not mark or (mark.isascii() and len(mark) < spec.HARDCODED_MIN) or (name, value) in found:
                continue
            reads = re.compile(rf"\.\s*`?{re.escape(name.casefold())}`?(?![\w`])")
            hits = [
                q
                for q, text in folded.items()
                if (f"'{mark}'" in text or f'"{mark}"' in text) and (not _NAMES_OBJECTS.search(text) or reads.search(text))
            ]
            if hits:
                found[(name, value)] = (spec.code_key(row.get("k")), hits)
    if not found:
        return [], [], []
    wanted: dict[str, list[str]] = {}
    for name, value in found:
        wanted.setdefault(name, []).append(value)

    async def shared(name: str, values: list[str]) -> set[tuple[str, str]]:
        """The values of a property other objects of the type have as well."""
        text = f"MATCH (n:`{object_type}`) WHERE NOT n.`{key}` IN $objects AND n.`{name}` IN $values RETURN DISTINCT n.`{name}` AS v"
        rows, _ = await cypher(spec.limited(text)[0], {"objects": list(codes), "values": values})
        return {(name, row.get("v")) for row in rows if isinstance(row, dict)}

    try:
        others = set().union(*await asyncio.gather(*(shared(name, values) for name, values in wanted.items())))
    except Exception as error:
        logger.info("[BknAgent] what-if: whether other objects have the values of a model's objects could not be read: %s", error)
        return [], [], []
    tied = [(name, value, code, hits) for (name, value), (code, hits) in found.items() if (name, value) not in others]
    if not tied:
        return [], [], []
    sep = wi.text("spec.describe_path.5")
    places = [
        wi.text("check.objects.place", name=q, value=value, code=code, property=name)
        for name, value, code, hits in tied
        for q in hits
    ]
    names = list(dict.fromkeys(q for *_, hits in tied for q in hits))
    values = list(dict.fromkeys(value for _, value, _, _ in tied))
    problem = spec.Problem(
        wi.text("check.objects.picked", places="\n".join(places[:PLACES_TOLD])),
        wi.text("check.said.objects_picked", names=sep.join(names), values=sep.join(values[:PLACES_SAID])),
    )
    return [problem], names, [(q, value) for _, value, _, hits in tied for q in hits]


def _by_object(read: list[dict], column: str) -> tuple[dict[str, dict[str, set[str]]], dict[str, Counter]]:
    """Rows by the object each is of (its `column`, by spec.code_key): for every other column, each
    object's values (by spec.code_key, in any case), and how many of its rows have one. A value of
    no words, a map or a list is none."""
    values: dict[str, dict[str, set[str]]] = {}
    filled: dict[str, Counter] = {}
    for row in read:
        of = row.get(column)
        if of is None or isinstance(of, (dict, list)):
            continue
        key = spec.code_key(of)
        for name, value in row.items():
            text = "" if name == column or value is None or isinstance(value, (dict, list)) else spec.code_key(value).strip()
            if text:
                values.setdefault(name, {}).setdefault(key, set()).add(text.casefold())
                filled.setdefault(name, Counter())[key] += 1
    return values, filled


def _decided(rows: ObjectRows, codes: Collection) -> dict[tuple[str, bool], tuple[str, str]]:
    """The values the objects built for (`codes`) decide through a column of their query (`rows`),
    in any case and with whether they are numbers, each with the column and the object it is of:
    the one value that object has in every row of its with one, in a column that goes with the
    object, not the row (of the other objects with two rows or more, AGREE of them have one value,
    when there are APART_MIN such) and tells objects apart (no value in it is had by half or more of
    the other objects with one, so three of them at least have one). Not a code of theirs, which is
    told as one (spec.hardcoded_problems); a value too short to be a code is not written in
    (spec.written_values)."""
    built = {spec.code_key(code) for code in codes}
    codes_seen = {code.casefold() for code in built}
    mine, _ = _by_object(rows.mine, rows.column)
    theirs, filled = _by_object(rows.theirs, rows.column)
    numbers = {
        (name, spec.code_key(row.get(rows.column))) for row in rows.mine for name, value in row.items() if spec.is_number(value)
    }
    decided: dict[tuple[str, bool], tuple[str, str]] = {}
    for column, objects in mine.items():
        others = {key: values for key, values in (theirs.get(column) or {}).items() if key not in built}
        if not others:
            continue
        many = [key for key in others if filled[column][key] >= 2]
        if len(many) >= APART_MIN and sum(len(others[key]) == 1 for key in many) < AGREE * len(many):
            continue
        held = Counter(value for values in others.values() for value in values)
        if max(held.values()) * 2 >= len(others):
            continue
        for key, values in objects.items():
            if key not in built or len(values) != 1:
                continue
            (value,) = values
            if value not in codes_seen:
                decided.setdefault((value, (column, key) in numbers), (column, key))
    return decided


class Tied(NamedTuple):
    """A value the objects built for decide written in as fixed: where (a query by `query` name, or
    the script with None), as written, and the column of their query `source` and the object it is
    of."""

    where: str
    query: str | None
    value: str
    column: str
    code: str
    source: str


def tied_values(
    rows: list[ObjectRows] | None,
    queries: dict[str, str],
    code: str,
    codes: Collection,
    skip: Collection[tuple[str, str]] = (),
) -> list[Tied]:
    """Where the model's queries and its script (`code`) write in a value the objects built for
    (`codes`) decide (see _decided), read from each query for objects in `rows` (objects_rows) and
    worked out again for each try: a quoted literal (in a query, of text), or a number a query
    compares with or lists (spec.written_values) of a number, in any case, each place and value once, in the order
    of `queries`, the script last. Not one a query read for `rows` writes itself, which is a
    condition of what it reads, nor one a query writes as picked_problems found (`skip`, its query
    and value). Nor one of a column where the same place writes as well half at least of the values
    of that column other objects have and these do not: there it writes the column's values out,
    for any object (a table of rates by category)."""
    built = {spec.code_key(c) for c in codes}
    sources = []
    for source in rows or []:
        decided = _decided(source, codes)
        if not decided:
            continue
        own = {value.casefold() for value in spec.written_values(queries.get(source.name, ""), True)}
        mine, _ = _by_object(source.mine, source.column)
        theirs, _ = _by_object(source.theirs, source.column)
        theirs_only = {
            column: {value for key, values in objects.items() if key not in built for value in values}
            - {value for values in (mine.get(column) or {}).values() for value in values}
            for column, objects in theirs.items()
        }
        sources.append((source.name, decided, own, theirs_only))
    if not sources:
        return []
    skipped = {(query, value.casefold()) for query, value in skip}
    places = [(wi.text("spec.hardcoded.query", name=name), name, text) for name, text in queries.items()]
    places.append((wi.text("spec.hardcoded.script"), None, code))
    found: list[Tied] = []
    seen: set[tuple[str, str]] = set()
    for where, name, text in places:
        written = spec.written_values(text or "", name is not None)
        folded = {value.casefold() for value in written}
        # In a query, quoted, a value stands for text, else for a number: Cypher compares a value of
        # the other kind with neither. A script may turn one into the other (str(code)).
        quoted = Counter(value.casefold() for value in spec.written_values(text or ""))
        bare = Counter(value.casefold() for value in written) - quoted
        for value in written:
            mark = value.casefold()
            if (where, mark) in seen or (name, mark) in skipped:
                continue
            kinds = [number for number, had in ((False, quoted), (True, bare)) if had[mark]] if name is not None else [False, True]
            for source, decided, own, theirs_only in sources:
                hit = next((decided[(mark, number)] for number in kinds if (mark, number) in decided), None)
                if name == source or mark in own or hit is None:
                    continue
                column, of = hit
                others = theirs_only.get(column, set())
                if others and 2 * len(folded & others) >= len(others):
                    continue
                seen.add((where, mark))
                found.append(Tied(where, name, value, column, of, source))
                break
    return found


def tied_problem(tied: list[Tied], key: str) -> spec.Problem:
    """What goes back to the AI, and what is said with the model, of the values the objects built
    for decide written in (tied_values), each read through its query by their `key`."""
    sep = wi.text("spec.describe_path.5")
    places = "\n".join(
        wi.text("check.objects.tied_place", where=hit.where, value=hit.value, source=hit.source, column=hit.column, code=hit.code)
        for hit in tied[:PLACES_TOLD]
    )
    values = list({hit.value.casefold(): hit.value for hit in tied}.values())
    return spec.Problem(
        wi.text("check.objects.tied", places=places, key=key),
        wi.text(
            "check.said.objects_tied",
            where=sep.join(dict.fromkeys(hit.where for hit in tied)),
            values=sep.join(values[:PLACES_SAID]),
        ),
    )


def _written(value: Any) -> Iterator[str]:
    """The words and numbers a value read from the data writes, however deep in it they are."""
    if isinstance(value, dict):
        for item in value.values():
            yield from _written(item)
    elif isinstance(value, list):
        for item in value:
            yield from _written(item)
    elif isinstance(value, str) or spec.is_number(value):
        yield str(value)


def _step_of(path: dict | None, sid: str) -> tuple[str, str] | None:
    """A step's number as the page shows it and its label; None off the path."""
    step = next((step for step in (path or {}).get("steps") or [] if step["id"] == sid), None)
    return (spec.step_no(path, sid), step["label"]) if step else None


def field_name(text: spec.ResultText, path: dict | None) -> str:
    """Which words of a result a text is, as the person reading the model calls them."""
    no, label = (_step_of(path, text.step) or (text.step, text.step)) if text.step else ("", "")
    names = {
        "summary": lambda: wi.text("check.field.summary"),
        "headline": lambda: wi.text("check.field.headline"),
        "figure": lambda: wi.text("check.field.figure"),
        "factors": lambda: wi.text("check.field.factors"),
        "note": lambda: wi.text("check.field.note", no=no, label=label),
        "calc": lambda: wi.text("check.field.calc", no=no, label=label),
        "item": lambda: wi.text("check.field.item", no=no, label=label),
    }
    return names[text.field]() if text.field in names else text.where


def _left_named(
    result: dict, others: list, old: Collection[str], codes: str, read: Any = (), path: dict | None = None, code: str = ""
) -> list[str]:
    """The result of a run for other objects that still names the objects the model was built for
    (`old`, see spec.old_words), as a spec.Problem: its script writes them in. Said with each
    place, its step on `path` and the words there, and the lines of the script (`code`) that
    write them. A word that is one of the others' codes, or a name its items give them, is
    theirs as well and not looked for; so is one the data `read` for them writes (an object of
    the same name, one they share parts with, an order named after a product): the script took
    it from there."""
    theirs = {str(code).casefold() for code in others}
    theirs.update(name.casefold() for name in spec.object_names(result, others))
    texts = spec.result_texts(result)
    words = spec.mentioned("\n".join(text.text for text in texts), [word for word in old if word.casefold() not in theirs])
    if words:
        data = set(spec.mentioned("\n".join(_written(read)), words))
        words = [word for word in words if word not in data]
    hits = [(text, found) for text in texts if words and (found := spec.mentioned(text.text, words))]
    if not hits:
        return []
    sep = wi.text("spec.describe_path.5")
    named: list[str] = []
    for _, found in hits:
        named.extend(word for word in found if word not in named)
    shown = sep.join(named[:5])

    def place(text: spec.ResultText, found: list[str]) -> str:
        step = _step_of(path, text.step) if text.step else None
        at = wi.text("check.swap.at", no=step[0], label=step[1]) if step else ""
        return wi.text("check.swap.place", where=text.where, at=at, text=spec.excerpt(text.text, found[0]))

    places = "\n".join(place(text, found) for text, found in hits[:PLACES_TOLD])
    lines = spec.lines_naming(code, named) if code else []
    written = wi.text("check.swap.lines", lines=sep.join(str(no) for no in lines)) if lines else ""
    fields = list(dict.fromkeys(field_name(text, path) for text, _ in hits))
    return [
        spec.Problem(
            wi.text("check.swap.named", codes=codes, named=shown, places=places, lines=written),
            wi.text("check.said.swap_named", codes=codes, where=sep.join(fields[:PLACES_SAID]), named=shown),
        )
    ]


async def swap_problems(
    params: list[dict],
    queries: dict[str, str],
    cypher: Cypher,
    run: RunOn,
    old: Collection[str] = (),
    *,
    others: list | None = None,
    path: dict | None = None,
    code: str = "",
) -> tuple[list[str], list[str]]:
    """A model for objects tried for up to SWAP_OBJECTS other objects of the same type (`others`,
    found here when None; none tried for [] or when none are found), and for a code no object has
    (unmatched_codes), at once: its queries read again for them and its script run on what they
    read, with what is set on other objects left out (spec.trial_values). What goes back to the
    AI (each a spec.Problem): for the others, a read or run that fails, a query that reads more
    than it may, or words of its result that still name the objects it was built for (`old`,
    said with where on `path` and the lines of its script, `code`); for no object, a read or run
    that fails. What is only said with the model: every figure 0 for the others. Nothing for a
    model without an objects parameter."""
    from app.core.whatif.compute import CONCURRENCY, SandboxError

    param = spec.objects_param(params)
    if param is None:
        return [], []
    if others is None:
        others = await other_objects(param, queries, cypher)
    gate = asyncio.Semaphore(CONCURRENCY)
    sep = wi.text("spec.describe_path.5")

    async def read_one(
        name: str, query: str, parameters: dict, earlier: dict[str, list[dict]]
    ) -> tuple[str, list[dict], bool]:
        async with gate:
            try:
                rows, cut = await chain.read_query(cypher, name, query, parameters, earlier)
            except chain.Unbound as error:  # worded for the AI already
                raise RuntimeError(str(error)) from None
            except Exception as error:  # said with the query's name, as read_data says it
                raise RuntimeError(wi.text("compute.read_data.1", name=name, error=error)) from None
        return name, rows, cut

    async def read_for(codes: list) -> tuple[list[tuple[str, list[dict], bool]], str | None]:
        """Every query read for `codes`, one that names the values another read (chain) once that
        one has, with them: what each read, and why the first that failed did."""
        parameters = {"objects": list(codes)}
        earlier: dict[str, list[dict]] = {}
        read: list[tuple[str, list[dict], bool]] = []
        for wave in chain.waves(queries):
            outcomes = await asyncio.gather(
                *(read_one(name, queries[name], parameters, earlier) for name in wave), return_exceptions=True
            )
            for outcome in outcomes:
                if isinstance(outcome, BaseException) and not isinstance(outcome, Exception):
                    raise outcome
            read += [outcome for outcome in outcomes if not isinstance(outcome, BaseException)]
            failed = next((outcome for outcome in outcomes if isinstance(outcome, BaseException)), None)
            if failed is not None:
                return read, str(failed)[:600]
            earlier.update((name, rows) for name, rows, _ in read)
        return read, None

    async def run_for(codes: list, read: list[tuple[str, list[dict], bool]]) -> dict:
        return await run({name: rows for name, rows, _ in read}, spec.trial_values(params, codes))

    async def for_others() -> tuple[list[str], list[str]]:
        if not others:
            return [], []
        codes = sep.join(str(code) for code in others)

        def failed(last: str) -> tuple[list[str], list[str]]:
            told = wi.text("check.swap.failed", codes=codes, last=last)
            return [spec.Problem(told, wi.text("check.said.swap_failed", codes=codes))], []

        read, error = await read_for(others)
        if error is not None:  # what the platform said is what the AI fixes the query by
            return failed(error)
        cut = next(((name, len(rows)) for name, rows, capped in read if capped), None)
        if cut:
            told = wi.text("check.swap.cut", codes=codes, name=cut[0], len=cut[1])
            return [spec.Problem(told, wi.text("check.said.swap_cut", codes=codes, name=cut[0]))], []
        try:
            tried = await run_for(others, read)
        except SandboxError as error:
            return failed(_why(error))
        result = tried["result"]
        named = _left_named(result, others, old, codes, [rows for _, rows, _ in read], path, code)
        figures = [result["headline"].get("value"), *((step or {}).get("value") for step in (result.get("steps") or {}).values())]
        counted = [value for value in figures if _counted(value)]
        if counted and all(_same(value, 0) for value in counted):
            return named, [wi.text("check.swap.zero", codes=codes)]
        return named, []

    async def for_none() -> list[str]:
        """Objects the data has nothing for: what it reads for them, a cut among it, comes to,
        all 0 or no figure, is theirs; only a read or run that fails is the model's."""
        codes = unmatched_codes(param)
        shown = sep.join(str(code) for code in codes)
        read, error = await read_for(codes)
        empty = sep.join(name for name, rows, _ in read if not rows) or wi.text("build.base_model.none")
        last = error
        if last is None:
            try:
                await run_for(codes, read)
            except SandboxError as failure:
                # Access and sandbox failures are the platform's, not the model's to fix.
                if failure.kind in ("access", "sandbox"):
                    logger.warning("[BknAgent] what-if: the model could not be tried for no objects: %s", failure)
                    return []
                last = _why(failure)
        if last is None:
            return []
        return [
            spec.Problem(
                wi.text("check.swap.empty_failed", code=shown, empty=empty, last=last),
                wi.text("check.said.swap_empty_failed"),
            )
        ]

    (named, notes), emptied = await asyncio.gather(for_others(), for_none())
    return [*named, *emptied], notes
