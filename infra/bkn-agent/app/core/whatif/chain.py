"""Queries that read on from what another query read.

A query names the values one column of another of the model's queries read as
``$<query>__<column>``: the other query's name, two underscores, and the column as its RETURN
names it, as in ``WHERE s.segment_id IN $links__sid``. The query it names is read first, and
the values that column read (each once, empty ones left out) go to this one as a list. A step
goes on so from the objects an earlier step found, whatever objects the model is run for:
those values written into the query would hold only for the objects it was built for.

A list goes to the platform as a list parameter does, so with at most LIST_MAX values a read;
a longer one is read in parts and the rows put together, which a query that sums or counts
cannot be (its figures would be of each part), nor one that sorts or keeps some of its rows
(ORDER BY, SKIP, LIMIT: each part would). An empty one reads no rows where the query only takes
rows in it (``x IN $q__c``, with no OPTIONAL MATCH or OR); otherwise a value no row has goes
instead, so that one leaving them out (``NOT x IN``) leaves nothing out: the platform takes no
empty list.
"""

from __future__ import annotations

import json
import re
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
from typing import Any

from app.commons.i18n import whatif as wi
from app.core.whatif import spec

SEP = "__"
# Values a list parameter takes, as $objects does.
LIST_MAX = spec.OBJECTS_MAX
# What an empty list leaving rows out goes as: no row has it.
NONE = "__none__"
# Values of a list told to the AI when it is too long.
TOLD_VALUES = 3

_QUOTED = re.compile(r"'(?:\\.|[^'\\])*'|\"(?:\\.|[^\"\\])*\"|`[^`]*`")
_PARAM = re.compile(r"\$([A-Za-z_][A-Za-z0-9_]*)")
_AGGREGATE = re.compile(
    r"\b(count|sum|avg|min|max|collect|stdev|stdevp|percentilecont|percentiledisc)\s*\(", re.IGNORECASE
)
_DISTINCT = re.compile(r"\bRETURN\s+DISTINCT\b", re.IGNORECASE)
# What keeps a query that takes the rows in a list from reading none for an empty one.
_OPEN = re.compile(r"\bOPTIONAL\s+MATCH\b|\bOR\b", re.IGNORECASE)
# What a query's rows read in parts would not keep.
_ORDERED = re.compile(r"\bORDER\s+BY\b|\bSKIP\b|\bLIMIT\b", re.IGNORECASE)

# Runs one query with its parameters: its rows, and whether the platform cut them.
Run = Callable[[str, dict | None], Awaitable[tuple[list[dict], bool]]]


class Unbound(Exception):
    """A query whose values from another cannot be had: worded for the AI to fix it by."""


@dataclass(frozen=True)
class Ref:
    """A $parameter of a query that names the values of `column` that query `query` read."""

    param: str
    query: str
    column: str


def _code(query: str) -> str:
    """The query with what is quoted blanked out, so that `'$x'` is no parameter."""
    return _QUOTED.sub(lambda quoted: " " * len(quoted.group(0)), query)


def params_in(query: str) -> list[str]:
    """The $parameters a query names, each once, in order."""
    return list(dict.fromkeys(_PARAM.findall(_code(query))))


def ref_of(param: str, names: set[str] | dict) -> Ref | None:
    """The values `param` names, when it names a column of one of `names` (the longest name that
    fits, should two)."""
    found = None
    at = param.find(SEP)
    while at > 0:
        query, column = param[:at], param[at + len(SEP):]
        if query in names and column:
            found = Ref(param, query, column)
        at = param.find(SEP, at + 1)
    return found


def refs(query: str, names: set[str] | dict) -> list[Ref]:
    """The values of other queries `query` names, of those in `names`."""
    return [ref for param in params_in(query) if (ref := ref_of(param, names)) is not None]


def problems(queries: dict[str, str], known: set[str] | None = None) -> list[str]:
    """What is wrong in how `queries` name the values of others: a $parameter that is neither
    $objects nor the values of a query (of `queries`, or of `known` as well, the queries read
    already), a query that names its own values, or queries that each wait on the other."""
    names = set(queries) | (known or set())
    found: list[str] = []
    for name, query in queries.items():
        if not isinstance(query, str):
            continue
        for param in params_in(query):
            if param == "objects":
                continue
            ref = ref_of(param, names)
            if ref is None:
                found.append(wi.text("chain.unknown", name=name, param=param))
            elif ref.query == name:
                found.append(wi.text("chain.own", name=name, param=param))
    if not found:
        waiting = _waiting(queries)
        if waiting:
            found.append(wi.text("chain.circle", names=wi.text("spec.describe_path.5").join(waiting)))
    return found


def _waiting(queries: dict[str, str]) -> list[str]:
    """The queries that can never be read, each waiting on another that waits in turn."""
    return [name for name in queries if name not in {n for wave in waves(queries) for n in wave}]


def waves(queries: dict[str, str]) -> list[list[str]]:
    """The queries in the order they can be read: each wave once those before it are; one that
    names the values of no other of `queries` is in the first. A query in a circle is in none."""
    after = {
        name: {ref.query for ref in refs(query, queries) if ref.query != name} if isinstance(query, str) else set()
        for name, query in queries.items()
    }
    done: set[str] = set()
    found: list[list[str]] = []
    while True:
        wave = [name for name, before in after.items() if name not in done and before <= done]
        if not wave:
            return found
        found.append(wave)
        done.update(wave)


def values(rows: list[dict], column: str) -> list:
    """The values a column read, each once in the order first read, empty ones left out."""
    seen: dict[str, Any] = {}
    for row in rows:
        value = row.get(column) if isinstance(row, dict) else None
        if value is None or value == "" or isinstance(value, (dict, list)):
            continue
        seen.setdefault(json.dumps(value, ensure_ascii=False, sort_keys=True), value)
    return list(seen.values())


def negated(query: str, param: str) -> bool:
    """Whether a query leaves out the rows in `param` (`NOT x IN $param`, `NOT (x IN $param)`) rather
    than takes them."""
    pattern = rf"\bNOT\s*\(?\s*[\w.`]+\s+IN\s+\${re.escape(param)}\b"
    return re.search(pattern, _code(query), re.IGNORECASE) is not None


def bound(name: str, query: str, earlier: dict[str, list[dict]]) -> dict[str, list]:
    """The values of others a query names, by its parameter, from the rows `earlier` read; raises
    Unbound when the query named has not read or returns no such column."""
    found: dict[str, list] = {}
    for ref in refs(query, earlier.keys() | _named(query)):
        rows = earlier.get(ref.query)
        if rows is None:
            raise Unbound(wi.text("chain.unread", name=name, param=ref.param, query=ref.query))
        if rows and not any(isinstance(row, dict) and ref.column in row for row in rows):
            columns = list(dict.fromkeys(key for row in rows if isinstance(row, dict) for key in row))
            raise Unbound(
                wi.text("chain.column", name=name, param=ref.param, query=ref.query, column=ref.column, columns=", ".join(columns))
            )
        found[ref.param] = values(rows, ref.column)
    return found


def _named(query: str) -> set[str]:
    """The names of queries a query's $parameters may be of, whether read yet or not."""
    return {param[: param.find(SEP)] for param in params_in(query) if param.find(SEP) > 0}


async def read_query(
    run: Run, name: str, query: str, parameters: dict | None, earlier: dict[str, list[dict]]
) -> tuple[list[dict], bool]:
    """One query's rows, read with `parameters` and the values of others it names (from the rows
    `earlier` read), and whether they may be cut: the platform cut them, or a read given its LIMIT
    here came to ROW_CAP. Raises Unbound as `bound` does, and when a list is too long to read in
    parts."""
    lists = bound(name, query, earlier)
    text, capped = spec.limited(query)
    if not lists:
        rows, cut = await run(text, parameters)
        return rows, cut or (capped and len(rows) >= spec.ROW_CAP)
    code = _code(query)
    if not _OPEN.search(code) and any(not found and not negated(query, param) for param, found in lists.items()):
        # It only takes rows in a list with none in it: it reads none.
        return [], False
    long = [param for param, found in lists.items() if len(found) > LIST_MAX]
    if len(long) > 1:
        raise Unbound(wi.text("chain.longs", name=name, params=", ".join(f"${p}" for p in long), LIST_MAX=LIST_MAX))
    if long and _AGGREGATE.search(code):
        raise Unbound(wi.text("chain.long", name=name, param=long[0], count=len(lists[long[0]]), LIST_MAX=LIST_MAX))
    if long and _ORDERED.search(code):
        raise Unbound(wi.text("chain.long_ordered", name=name, param=long[0], count=len(lists[long[0]]), LIST_MAX=LIST_MAX))
    given = {**(parameters or {}), **{param: found or [NONE] for param, found in lists.items()}}
    if not long:
        rows, cut = await run(text, given)
        return rows, cut or (capped and len(rows) >= spec.ROW_CAP)
    param = long[0]
    parts = [lists[param][at: at + LIST_MAX] for at in range(0, len(lists[param]), LIST_MAX)]
    rows: list[dict] = []
    for part in parts:
        got, cut = await run(text, {**given, param: part})
        if cut or (capped and len(got) >= spec.ROW_CAP):
            return rows + got, True
        rows.extend(got)
    if _DISTINCT.search(_code(query)):
        rows = list({json.dumps(row, ensure_ascii=False, sort_keys=True, default=str): row for row in rows}.values())
    return rows, len(rows) > spec.ROW_CAP


def closure(names: set[str], queries: dict[str, str]) -> set[str]:
    """`names` with the queries of `queries` whose values they name, and those theirs name, on."""
    found = set(names)
    queue = list(names)
    while queue:
        query = queries.get(queue.pop())
        if not isinstance(query, str):
            continue
        for ref in refs(query, queries):
            if ref.query not in found:
                found.add(ref.query)
                queue.append(ref.query)
    return found



# A list written into a query is looked for among the values another read from this many on, and
# in a column that read this many different values at least: fewer are conditions (statuses, kinds)
# more likely than objects found on the way.
COPIED_MIN = 3
SOURCE_VALUES_MIN = 10
_LIST = re.compile(r"\bIN\s*\[([^\]]*)\]", re.IGNORECASE)
_ITEM = re.compile(r"'((?:\\.|[^'\\])*)'|\"((?:\\.|[^\"\\])*)\"|(?<![\w.])(-?\d+(?:\.\d+)?)(?![\w.])")


def copied(queries: dict[str, str], earlier: dict[str, list[dict]]) -> list[str]:
    """Where a query writes in a list (`IN [...]`) of COPIED_MIN values or more that are all values
    of one column another query read (of `earlier`, the rows read), in a column that read
    SOURCE_VALUES_MIN different values at least: values the model found, written in, which hold
    only for the objects it was built for. One problem a query, for the AI, saying which to name."""
    columns: dict[tuple[str, str], set[str]] = {}
    for source, rows in earlier.items():
        for column in dict.fromkeys(key for row in rows if isinstance(row, dict) for key in row):
            read = {str(value) for value in values(rows, column)}
            if len(read) >= SOURCE_VALUES_MIN:
                columns[(source, column)] = read
    found: list[str] = []
    for name, query in queries.items():
        if not isinstance(query, str):
            continue
        for written in _LIST.finditer(query):
            items = [a or b or c for a, b, c in _ITEM.findall(written.group(1))]
            if len(items) < COPIED_MIN:
                continue
            source = next(
                ((q, c) for (q, c), read in columns.items() if q != name and all(item in read for item in items)), None
            )
            if source is not None:
                sample = wi.text("spec.describe_path.5").join(items[:TOLD_VALUES])
                found.append(wi.text("chain.copied", name=name, count=len(items), sample=sample, query=source[0], column=source[1]))
                break
    return found
