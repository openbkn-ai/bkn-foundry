"""The shapes a what-if's generation hands in, and the checks on them.

A what-if (the sandbox of the analysis canvas) is generated in three stages:
the AI lays out a path from the change to the conclusion, builds a model along
it (queries, parameters, assumptions and a script), and plays how each side
answers a scenario. What it hands in is plain JSON; this module reads it into
the shapes the page shows, and words what does not hold for the AI to fix.
The wording is the AI's to read, so it stays in the language of the prompts.

Everything here is pure: no I/O, so the rules are tested on their own.
"""

from __future__ import annotations

import functools
import json
import math
import re
import unicodedata
from collections import Counter
from dataclasses import dataclass, field
from decimal import Decimal
from typing import Any, Iterable, Iterator, NamedTuple
from app.commons.i18n import whatif as wi
from app.commons.i18n.whatif import UNCHANGED

# ---- limits -----------------------------------------------------------------

PATH_STEPS_MAX = 8
STEP_ITEMS_MAX = 12
QUERIES_MAX = 6
TOTAL_ROWS_MAX = 50_000
# The objects parameter counts among them.
PARAMS_MAX = 6
SCENARIOS_MAX = 5
# Codes a run may be bound to: the most a list parameter of a Cypher query takes.
OBJECTS_MAX = 500
# Characters of a step's or an object's calculation kept.
CALC_CHARS = 300
ROW_CAP = 10_000
EVIDENCE_MAX = 30
QUERY_CHARS = 4000
# Characters of the script of a model built on.
CODE_CHARS = 30_000
# A code shorter than this is not looked for as written into a query or the script: it matches too much.
HARDCODED_MIN = 3
# Text properties of the objects' type whose values are looked for in a model's queries (check.picked_problems).
VALUE_PROPERTIES = 40
FIGURES_KEPT = 8
FACTOR_ROWS_KEPT = 50
SOURCE_VALUES_MAX = 50
# Where a model's question with its objects left open (generic) holds the objects it is shown for.
GENERIC_TOKEN = "{objects}"
GENERIC_CHARS = 400
# Characters a step's label and does may have when rewritten for any objects (path_text).
PATH_LABEL_CHARS = 80
PATH_DOES_CHARS = 600
# What a question calls its objects by, read against its generic (called_in): looked for again in
# the words the model keeps, as their names are. Where the generic's words after GENERIC_TOKEN
# start again is found by this many of their first characters; longer than CALLED_CHARS, it is
# more than a name.
CALLED_ANCHOR = 4
CALLED_CHARS = 40
# Objects named in a question with its objects put in; the rest are counted. The same as
# QUESTION_OBJECTS of the page's whatif/question.ts, so a question reads as the page shows it.
QUESTION_OBJECTS = 3
# The kinds of parameter a value placeholder ({name}) may stand for: the page puts in the value
# of the scenario shown. The objects parameter is never one, and {objects} is the generic's own.
VALUE_TYPES = ("number", "choice", "text")
# Doubts about a model's words that go back with a try at most.
DOUBTS_MAX = 5
# Lines of a script said to write what names the objects built for.
LINES_NAMED = 5
# Characters on either side of a word quoted from a text where it is found.
EXCERPT_CHARS = 60
# Characters kept of why a change is to facts already settled (settled_of).
SETTLED_CHARS = 200

_STEP_ID = re.compile(r"^[A-Za-z_][A-Za-z0-9_]{0,19}$")
_NAME = re.compile(r"^[A-Za-z_][A-Za-z0-9_]{0,39}$")
# A placeholder in a text: a name in braces, as a parameter's name is written.
_SLOT = re.compile(r"\{([A-Za-z_][A-Za-z0-9_]{0,39})\}")
_TRAILING_LIMIT = re.compile(r"\bLIMIT\s+\d+\s*;?\s*$", re.IGNORECASE)
_RETURN = re.compile(r"\bRETURN\b", re.IGNORECASE)

def path_shape() -> str:
    return wi.text("spec.PATH_SHAPE.1")


def steps_shape() -> str:
    return wi.text("spec.STEPS_SHAPE.1")

# objects: the codes of the objects the change is about, read by the queries as $objects. A run
# is bound to them (the default when none are given); a scenario does not set them.
PARAM_TYPES = ("number", "boolean", "choice", "text", "per_object", "objects")
# What the model builder may write: the objects parameter comes with the prompt that asks for it.
BUILD_PARAM_TYPES = tuple(kind for kind in PARAM_TYPES if kind != "objects")
# What a step's figure is: a yes or no, or a number that is an amount of money, a count, a ratio
# or a length of time. The path says it for each step; the last step's is the conclusion's.
RESULT_KINDS = ("boolean", "amount", "count", "ratio", "duration")


# ---- small readers ------------------------------------------------------------


def is_record(value: Any) -> bool:
    return isinstance(value, dict)


def _texts(value: Any) -> bool:
    return isinstance(value, list) and all(isinstance(item, str) for item in value)


def is_number(value: Any) -> bool:
    """A finite number; booleans are not numbers here, as in the JSON the page reads."""
    return isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)


def _optional_text(value: Any) -> bool:
    return value is None or isinstance(value, str)


def _optional_number(value: Any) -> bool:
    return value is None or is_number(value)


def _scalar(value: Any) -> bool:
    return isinstance(value, (str, bool)) or is_number(value)


def _unique(items: list[str]) -> list[str]:
    return list(dict.fromkeys(items))


# ---- the network ----------------------------------------------------------------


def kn_of(value: Any) -> dict | None:
    """The network as the page sends it: object types with their properties, and
    relations. None when it is not one."""
    if not is_record(value) or not isinstance(value.get("id"), str) or not value["id"]:
        return None
    types_in = value.get("objectTypes")
    relations_in = value.get("relations")
    if not is_record(types_in) or not isinstance(relations_in, list):
        return None
    object_types: dict[str, dict] = {}
    for type_id, raw in types_in.items():
        if not is_record(raw):
            continue
        properties = [
            {
                "name": p["name"],
                "type": p.get("type") if isinstance(p.get("type"), str) else "",
                "label": p.get("label") if isinstance(p.get("label"), str) and p.get("label") else p["name"],
                **({"comment": p["comment"]} if isinstance(p.get("comment"), str) and p["comment"] else {}),
            }
            for p in raw.get("properties") or []
            if is_record(p) and isinstance(p.get("name"), str)
        ]
        object_types[str(type_id)] = {
            "id": str(type_id),
            "name": raw.get("name") if isinstance(raw.get("name"), str) and raw.get("name") else str(type_id),
            **({"comment": raw["comment"]} if isinstance(raw.get("comment"), str) and raw["comment"] else {}),
            "properties": properties,
        }
    relations = [
        {
            "id": r["id"],
            "name": r.get("name") if isinstance(r.get("name"), str) and r.get("name") else r["id"],
            "source": r["source"],
            "target": r["target"],
        }
        for r in relations_in
        if is_record(r) and all(isinstance(r.get(k), str) for k in ("id", "source", "target"))
    ]
    name = value.get("name") if isinstance(value.get("name"), str) and value.get("name").strip() else value["id"]
    return {"id": value["id"], "name": name.strip(), "objectTypes": object_types, "relations": relations}


def describe_kn(kn: dict) -> str:
    """The network for the AI: object types with their properties, then relations."""

    def prop(p: dict) -> str:
        return wi.text("spec.describe_kn.2", name=p['name'], type=p['type'], label=p['label'], value=wi.text("spec.describe_kn.1") + p['comment'] if p.get('comment') else '')

    types = "\n".join(
        wi.text("spec.describe_kn.3", id=t['id'], name=t['name'], value=wi.text("spec.describe_kn.1") + t['comment'] if t.get('comment') else '')
        + wi.text("spec.describe_kn.4").join(prop(p) for p in t["properties"])
        for t in kn["objectTypes"].values()
    )
    relations = "\n".join(wi.text("spec.describe_kn.5", id=r['id'], name=r['name'], source=r['source'], target=r['target']) for r in kn["relations"])
    return (
        wi.text("spec.describe_kn.6", name=kn['name'], id=kn['id'], types=types, relations=relations)
    )


# ---- the path -------------------------------------------------------------------


def _adjust_of(value: list[str] | None) -> dict:
    """How a step's objects can be handled, "unchanged" first; nothing when there is no other way."""
    ways = _unique([w.strip() for w in value or [] if w.strip() and w.strip() != UNCHANGED])
    return {"adjust": [UNCHANGED, *ways]} if ways else {}


def path_of(value: Any) -> dict | str | None:
    """The path a value carries, why its shape is wrong, or None when there is none."""
    if value is None:
        return None
    if not is_record(value) or not isinstance(value.get("steps"), list):
        return path_shape()

    def step_ok(item: Any) -> bool:
        return (
            is_record(item)
            and isinstance(item.get("id"), str)
            and isinstance(item.get("label"), str)
            and isinstance(item.get("does"), str)
            and _texts(item.get("types") or [])
            and _texts(item.get("relations") or [])
            and _texts(item.get("after") or [])
            and (item.get("optional") is None or isinstance(item.get("optional"), bool))
            and (item.get("adjust") is None or _texts(item.get("adjust")))
            and (item.get("kind") is None or item.get("kind") in RESULT_KINDS)
        )

    steps = value["steps"]
    if not all(step_ok(item) for item in steps):
        return path_shape()
    return {
        "steps": [
            {
                "id": item["id"],
                "label": item["label"].strip(),
                "does": item["does"].strip(),
                "types": _unique(item.get("types") or []),
                "relations": _unique(item.get("relations") or []),
                "after": _unique(item.get("after") or []),
                **({"kind": item["kind"]} if item.get("kind") else {}),
                **({"optional": True} if item.get("optional") is True else {}),
                **_adjust_of(item.get("adjust")),
            }
            for item in steps
        ]
    }


def path_problems(path: dict, kn: dict) -> list[str]:
    """What in the path does not hold; empty when it holds."""
    problems: list[str] = []
    steps = path["steps"]
    if len(steps) < 2 or len(steps) > PATH_STEPS_MAX:
        problems.append(wi.text("spec.path_problems.1", PATH_STEPS_MAX=PATH_STEPS_MAX, len=len(steps)))
    seen: dict[str, dict] = {}
    for index, step in enumerate(steps):
        sid = step["id"]
        if not _STEP_ID.match(sid):
            problems.append(wi.text("spec.path_problems.2", sid=sid))
        if sid in seen:
            problems.append(wi.text("spec.path_problems.3", sid=sid))
        if not step["label"]:
            problems.append(wi.text("spec.path_problems.4", sid=sid))
        if not step["does"]:
            problems.append(wi.text("spec.path_problems.5", sid=sid))
        if not step.get("kind"):
            problems.append(wi.text("spec.path_problems.13", sid=sid))
        if index == 0 and step["after"]:
            problems.append(wi.text("spec.path_problems.6", sid=sid))
        if step.get("optional") and (index == 0 or index == len(steps) - 1):
            problems.append(wi.text("spec.path_problems.7", sid=sid))
        if index > 0 and not step["after"]:
            problems.append(wi.text("spec.path_problems.8", sid=sid))
        for before in step["after"]:
            if before not in seen:
                problems.append(wi.text("spec.path_problems.9", sid=sid, before=before))
        for type_id in step["types"]:
            if type_id not in kn["objectTypes"]:
                problems.append(wi.text("spec.path_problems.10", sid=sid, type_id=type_id))
        # A relation goes from what the steps before had to what this step reads.
        near = set(step["types"])
        for before in step["after"]:
            near.update(seen.get(before, {}).get("types", []))
        for rid in step["relations"]:
            relation = next((r for r in kn["relations"] if r["id"] == rid), None)
            if relation is None:
                problems.append(wi.text("spec.path_problems.11", sid=sid, rid=rid))
            elif relation["source"] not in near or relation["target"] not in near:
                problems.append(
                    wi.text("spec.path_problems.12", sid=sid, rid=rid, source=relation['source'], target=relation['target'])
                )
        seen[sid] = step
    return problems[:10]


def describe_path(path: dict, kn: dict) -> str:
    """The path as the AI reads it: each step with what it rests on, by name and id."""

    def type_name(type_id: str) -> str:
        return wi.text("spec.describe_path.1", name=kn['objectTypes'].get(type_id, {}).get('name', type_id), type_id=type_id)

    def relation_name(rid: str) -> str:
        relation = next((r for r in kn["relations"] if r["id"] == rid), None)
        return wi.text("spec.describe_path.2", value=relation['name'] if relation else rid, rid=rid)

    lines = []
    for step in path["steps"]:
        line = wi.text("spec.describe_path.3", id=step['id'], label=step['label'])
        if step.get("kind"):
            line += wi.text("spec.describe_path.11", kind=kind_name(step["kind"]))
        if step.get("optional"):
            line += wi.text("spec.describe_path.4")
        if step.get("adjust"):
            line += wi.text("spec.describe_path.6", joined=wi.text("spec.describe_path.5").join(step['adjust']))
        line += wi.text("spec.describe_path.7", does=step['does'])
        if step["after"]:
            line += wi.text("spec.describe_path.8", joined=wi.text("spec.describe_path.5").join(step['after']))
        if step["types"]:
            line += wi.text("spec.describe_path.9", joined=wi.text("spec.describe_path.5").join(type_name(t) for t in step['types']))
        if step["relations"]:
            line += wi.text("spec.describe_path.10", joined=wi.text("spec.describe_path.5").join(relation_name(r) for r in step['relations']))
        lines.append(line)
    return "\n".join(lines)


# ---- evidence and findings ----------------------------------------------------------


def evidence_of(value: Any) -> list[dict]:
    """The evidence kept with a model; what is not one is left out."""
    if not isinstance(value, list):
        return []
    out = []
    for item in value:
        if not (
            is_record(item)
            and isinstance(item.get("step"), str)
            and isinstance(item.get("purpose"), str)
            and _optional_number(item.get("rows"))
            and _optional_text(item.get("error"))
            and _optional_text(item.get("name"))
            and _optional_text(item.get("query"))
        ):
            continue
        out.append(
            {
                "step": item["step"],
                "purpose": item["purpose"],
                **({"rows": item["rows"]} if is_number(item.get("rows")) else {}),
                **({"error": item["error"]} if item.get("error") else {}),
                **({"name": item["name"]} if item.get("name") else {}),
                **({"query": item["query"][:QUERY_CHARS]} if item.get("query") else {}),
            }
        )
        if len(out) >= EVIDENCE_MAX:
            break
    return out


def findings_of(value: Any) -> list[dict]:
    """The findings kept with a model; what is not one is left out."""
    if not isinstance(value, list):
        return []
    return [
        {"step": item["step"], "text": item["text"].strip()}
        for item in value
        if is_record(item) and isinstance(item.get("step"), str) and isinstance(item.get("text"), str)
        and item["text"].strip()
    ][:EVIDENCE_MAX]


# ---- queries --------------------------------------------------------------------


def limited(query: str) -> tuple[str, bool]:
    """The query to send, and whether it was given its LIMIT here."""
    text = re.sub(r";\s*$", "", query.strip()).rstrip()
    if _TRAILING_LIMIT.search(text):
        return text, False
    return f"{text} LIMIT {ROW_CAP}", True


def query_problems(queries: dict[str, Any]) -> list[str]:
    """Problems in the queries before any runs, or an empty list."""
    problems: list[str] = []
    if not queries:
        problems.append(wi.text("spec.query_problems.1"))
    if len(queries) > QUERIES_MAX:
        problems.append(wi.text("spec.query_problems.2", QUERIES_MAX=QUERIES_MAX))
    for name, text in queries.items():
        if not _NAME.match(name):
            problems.append(wi.text("spec.query_problems.3", name=name))
        if not isinstance(text, str) or not _RETURN.search(text):
            problems.append(wi.text("spec.query_problems.4", name=name))
    return problems


# ---- parameters -------------------------------------------------------------------


def actual_problems(params: Any, actual: Any) -> list[str]:
    """Problems in what the AI gives as how the conclusion actually turned out: the settings under
    which nothing changes, the conclusion the data records, and where it records it."""
    if actual is None:
        return []
    names = {p.get("name") for p in params if is_record(p)} if isinstance(params, list) else set()
    if not is_record(actual) or not is_record(actual.get("values")) or not is_value(actual.get("value")):
        return [wi.text("spec.actual_problems.1")]
    problems = [wi.text("spec.actual_problems.2", name=name) for name in actual["values"] if name not in names]
    if not isinstance(actual.get("source"), str) or not actual["source"].strip():
        problems.append(wi.text("spec.actual_problems.3"))
    return problems


def _parsed(value: Any) -> Any:
    """`value`, or what it holds when it is JSON text of a list or an object."""
    if isinstance(value, str) and value.strip()[:1] in ("[", "{"):
        try:
            return json.loads(value)
        except ValueError:
            return value
    return value


def params_of(value: Any) -> Any:
    """The parameters as the AI sent them, with a list, or a parameter, sent as JSON text read
    back: some models write an array argument as text. Anything else is left as it is, for
    param_problems to say what is wrong in it."""
    value = _parsed(value)
    return [_parsed(raw) for raw in value] if isinstance(value, list) else value


def settled_of(value: Any) -> str | None:
    """Why the change a model works out is to facts already settled, so no side can answer it
    (a game that has ended, prices of a time gone by), as the model keeps it; None when it is not
    said, and the sides can answer the change."""
    if not isinstance(value, str) or not value.strip():
        return None
    return value.strip()[:SETTLED_CHARS]


def settled_said(value: Any) -> str | None:
    """Why the change is to facts already settled, as a tool call said it (settled_schema): only
    when it says it is, outright, with a reason. A reason alone is not taken for it, since an AI
    may write why the change is not settled as well."""
    value = _parsed(value)
    if not isinstance(value, dict) or value.get("is_settled") is not True:
        return None
    return settled_of(value.get("reason"))


def settled_schema(description: str) -> dict:
    """The argument a tool takes for whether the change is to facts already settled
    (settled_said): a yes or no, said every time, and why."""
    return {
        "type": "object",
        "description": description,
        "properties": {
            "is_settled": {"type": "boolean", "description": wi.text("spec.settled_schema.is_settled")},
            "reason": {"type": "string", "description": wi.text("spec.settled_schema.reason")},
        },
        "required": ["is_settled", "reason"],
    }


def param_problems(params: Any, types: tuple[str, ...] = PARAM_TYPES) -> list[str]:
    """Problems in the parameters, or an empty list; `types` are the types they may have."""
    if not isinstance(params, list):
        return [wi.text("spec.param_problems.1")]
    problems: list[str] = []
    if len(params) > PARAMS_MAX:
        problems.append(wi.text("spec.param_problems.2", PARAMS_MAX=PARAMS_MAX))
    if sum(1 for raw in params if is_record(raw) and raw.get("type") == "objects") > 1:
        problems.append(wi.text("spec.param_problems.16"))
    seen: set[str] = set()
    for index, raw in enumerate(params, 1):
        # One that is no object, or names none, is said by where it is: it has no name to say.
        if not is_record(raw):
            problems.append(wi.text("spec.param_problems.20", index=index))
            continue
        if raw.get("name") in (None, ""):
            problems.append(wi.text("spec.param_problems.21", index=index))
            continue
        name = raw.get("name") if isinstance(raw.get("name"), str) else str(raw.get("name"))
        if not _NAME.match(name):
            problems.append(wi.text("spec.param_problems.3", name=name))
        if name in seen:
            problems.append(wi.text("spec.param_problems.4", name=name))
        seen.add(name)
        if not isinstance(raw.get("label"), str) or not raw.get("label"):
            problems.append(wi.text("spec.param_problems.5", name=name))
        kind = raw.get("type")
        default = raw.get("default")
        options = raw.get("options")
        if kind == "number" and not is_number(default):
            problems.append(wi.text("spec.param_problems.6", name=name))
        elif kind == "boolean" and not isinstance(default, bool):
            problems.append(wi.text("spec.param_problems.7", name=name))
        elif kind == "choice":
            if not isinstance(options, list) or len(options) < 2:
                problems.append(wi.text("spec.param_problems.8", name=name))
            elif _text_of(default) not in [str(o) for o in options]:
                problems.append(wi.text("spec.param_problems.9", name=name))
        elif kind == "per_object":
            if not isinstance(options, list) or len(options) < 2:
                problems.append(wi.text("spec.param_problems.10", name=name))
            elif not is_record(default) or not all(_text_of(c) in [str(o) for o in options] for c in default.values()):
                problems.append(wi.text("spec.param_problems.11", name=name))
            if not isinstance(raw.get("at"), str) or not raw.get("at"):
                problems.append(wi.text("spec.param_problems.12", name=name))
        elif kind == "text" and not isinstance(default, str):
            problems.append(wi.text("spec.param_problems.13", name=name))
        elif kind == "objects" and kind in types:
            if name != "objects":
                problems.append(wi.text("spec.param_problems.17", name=name))
            if not all(isinstance(raw.get(field), str) and raw[field].strip() for field in ("object_type", "key")):
                problems.append(wi.text("spec.param_problems.18", name=name))
            if objects_binding(default) is None or len(set(default)) != len(default):
                problems.append(wi.text("spec.param_problems.19", name=name, OBJECTS_MAX=OBJECTS_MAX))
        if kind not in types:
            problems.append(wi.text("spec.param_problems.14", name=name, types=wi.text("spec.describe_path.5").join(types)))
        if raw.get("at") is not None and not isinstance(raw.get("at"), str):
            problems.append(wi.text("spec.param_problems.15", name=name))
    return problems


def objects_binding(value: Any) -> list | None:
    """The codes a run is bound to, each once in the order given: 1 to OBJECTS_MAX of them, all
    text or all numbers. None when the value is not that."""
    if not isinstance(value, list) or not value or len(value) > OBJECTS_MAX:
        return None
    texts = all(isinstance(code, str) and code.strip() for code in value)
    if not texts and not all(is_number(code) for code in value):
        return None
    return list(dict.fromkeys(value))


def objects_param(params: Any) -> dict | None:
    """The parameter that holds the objects a model is run for, or None."""
    listed = params if isinstance(params, list) else []
    return next((p for p in listed if is_record(p) and p.get("type") == "objects"), None)


_TEXT_TYPE = re.compile(r"string|text|char|keyword", re.IGNORECASE)


def objects_kn_problems(param: dict, kn: dict) -> list[str]:
    """What does not hold of where the objects parameter finds its objects in the network: its
    object type is one of the network's, its key a property of that type, and a text one (the
    objects are given as codes). What the network as sent does not say is not checked."""
    object_type, key = param.get("object_type"), param.get("key")
    found = kn["objectTypes"].get(object_type) if isinstance(object_type, str) else None
    if found is None:
        return [wi.text("spec.objects_kn.type", object_type=object_type)]
    properties = found.get("properties") or []
    if not properties:
        return []
    prop = next((p for p in properties if p["name"] == key), None)
    if prop is None:
        return [wi.text("spec.objects_kn.key", key=key, object_type=object_type)]
    if prop["type"] and not _TEXT_TYPE.search(prop["type"]):
        return [wi.text("spec.objects_kn.text", key=key, type=prop["type"])]
    return []


def missing_problems(param: dict, missing: list, type_name: str | None, bound: bool) -> tuple[list[str], list[str]]:
    """What is said of the objects of the objects parameter's default its key does not find
    (`missing`, see check.missing_objects): what goes back to the AI (each a Problem), and what
    is said with the model. None found, it goes back: they may be names, not codes; to find
    where they are when they were given with the question (`bound`), else to look their codes
    up. Some found, it goes back only when the AI chose them; those given are only said."""
    if not missing:
        return [], []
    sep = wi.text("spec.describe_path.5")
    codes = sep.join(_text_of(code) for code in missing[:5]) + ("…" if len(missing) > 5 else "")
    object_type, key = param.get("object_type"), param.get("key")
    shown_type = type_name or object_type
    said = wi.text("spec.objects_missing.said", codes=codes, type=shown_type)
    if len(missing) >= len(param.get("default") or []):
        fix = wi.text("spec.objects_missing.fix_bound") if bound else wi.text("spec.objects_missing.fix_default", key=key)
        told = wi.text("spec.objects_missing.none", codes=codes, type=shown_type, object_type=object_type, key=key, fix=fix)
        return [Problem(told, said)], [said]
    if bound:
        return [], [said]
    fix = wi.text("spec.objects_missing.fix_default", key=key)
    told = wi.text("spec.objects_missing.some", codes=codes, type=shown_type, object_type=object_type, key=key, fix=fix)
    return [Problem(told, said)], [said]


def text_properties(kn: dict, object_type: Any, key: Any) -> list[str]:
    """The text properties of an object type as the network sent them (a type not given is taken as
    text), by name: not its key, nor one with a backtick; the first VALUE_PROPERTIES."""
    found = kn["objectTypes"].get(object_type) if isinstance(object_type, str) else None
    names = [
        p["name"]
        for p in (found or {}).get("properties") or []
        if is_record(p) and isinstance(p.get("name"), str) and p["name"] != key and "`" not in p["name"]
        and (not p.get("type") or _TEXT_TYPE.search(str(p["type"])))
    ]
    return names[:VALUE_PROPERTIES]


def hardcoded_problems(param: dict, queries: dict[str, str], code: str, earlier: bool = False) -> list[str]:
    """Where the codes of the objects parameter's default are written into a query or the
    script as a quoted literal, instead of read as $objects and params["objects"]: a model so
    written works out the same objects whatever it is run for. With `earlier`, the codes are
    those of the objects a model built on was for, which the question may ask to compare with:
    a Problem saying so."""
    codes = [str(c) for c in param.get("default") or [] if len(str(c)) >= HARDCODED_MIN]
    texts = [(wi.text("spec.hardcoded.query", name=name), text) for name, text in queries.items()]
    texts.append((wi.text("spec.hardcoded.script"), code))
    where: list[str] = []
    named: list[str] = []
    for place, text in texts:
        found = [c for c in codes if f"'{c}'" in text or f'"{c}"' in text]
        if found:
            where.append(place)
            named.extend(c for c in found if c not in named)
    if not where:
        return []
    sep = wi.text("spec.describe_path.5")
    where_said, codes_said = sep.join(where), sep.join(named[:5])
    if earlier:
        return [
            Problem(
                wi.text("spec.hardcoded.earlier", where=where_said, codes=codes_said),
                wi.text("spec.hardcoded.said_earlier", where=where_said, codes=codes_said),
            )
        ]
    return [wi.text("spec.hardcoded.1", where=where_said, codes=codes_said)]


# ---- words that hold for any objects ---------------------------------------------------
#
# A model for objects is run for other objects than those it was built for, so what it says
# is written once for any of them: its question with what names the objects left open as one
# GENERIC_TOKEN (generic), which the page fills with the objects a card is bound to, and the
# path, parameters and definitions in words for the set. Whether they still name the objects
# built for is read from those objects alone: their codes, and the names a run gives them. No
# format of a code, field of a type or language is assumed, and nothing is replaced in a text.

_CARD_NO = re.compile(r"#\s*\d+")
_NUMBER = re.compile(r"\d{1,3}(?:,\d{3})+(?:\.\d+)?|\d+(?:\.\d+)?")


def _alnum(char: str) -> bool:
    return char.isascii() and char.isalnum()


class Code(str):
    """A code of the objects a model was built for, as old_words gives it. One of letters alone is
    found as it is written or in capitals only: CAN, PER or AND is not the word can, per or and."""


@functools.lru_cache(maxsize=4 * OBJECTS_MAX)
def _mention(word: str, cased: bool = False) -> re.Pattern:
    """A word as found in a text, in any case unless `cased` (then as written or in capitals):
    where it starts or ends with an ASCII letter or digit, not next to another (a code is not part
    of a longer one); its other ends, as those of a name in a language written without spaces,
    are found wherever they are. A word of digits alone is not part of a number written with a
    separator either: 200 is not in 1,200 or 3.200."""
    before = r"(?<![A-Za-z0-9])" if _alnum(word[0]) else ""
    after = r"(?![A-Za-z0-9])" if _alnum(word[-1]) else ""
    if word.isascii() and word.isdigit():
        before, after = before + r"(?<!\d[.,])", after + r"(?![.,]\d)"
    if cased:
        forms = "|".join(re.escape(form) for form in dict.fromkeys((word, word.upper())))
        return re.compile(f"{before}(?:{forms}){after}")
    return re.compile(before + re.escape(word) + after, re.IGNORECASE)


def _found(text: str, word: str) -> re.Match | None:
    return _mention(str(word), isinstance(word, Code) and word.isalpha()).search(text)


def mentioned(text: str, words: Iterable[str]) -> list[str]:
    """The words a text names (see _mention); a Code of letters alone is found in its own case."""
    return [word for word in words if _found(text, word)]


def excerpt(text: str, word: str) -> str:
    """A text quoted where it names a word (see mentioned): EXCERPT_CHARS characters on either
    side, the rest cut off as …; all of it when it is short."""
    found = _found(text, word)
    if found is None or len(text) <= 2 * EXCERPT_CHARS + len(word):
        return text
    start, end = max(0, found.start() - EXCERPT_CHARS), min(len(text), found.end() + EXCERPT_CHARS)
    return f"{'…' if start else ''}{text[start:end]}{'…' if end < len(text) else ''}"


def lines_naming(code: str, words: Iterable[str]) -> list[int]:
    """The lines of a script that name any of the words, by number from 1: the first LINES_NAMED."""
    words = list(words)
    return [no for no, line in enumerate(code.splitlines(), 1) if mentioned(line, words)][:LINES_NAMED]


def _named_items(result: dict, codes: Iterable[Any]) -> Iterator[tuple[str, str]]:
    """Each code of `codes` (as String() writes it) with a name a run's item gives its object, in
    the order of the steps and their items: an item names its object by key, in any case."""
    keys = {_text_of(code).casefold(): _text_of(code) for code in codes}
    for step in (result.get("steps") or {}).values():
        for item in (step or {}).get("items") or []:
            key, name = item.get("key"), item.get("name")
            if isinstance(key, str) and key.casefold() in keys and isinstance(name, str) and name.strip():
                yield keys[key.casefold()], name.strip()


def object_name_map(result: dict, codes: Iterable[Any]) -> dict[str, str]:
    """The name a run's items first give each object of `codes`, by its code as String() writes
    it: the names the page puts in a question with its objects (see objects_phrase)."""
    names: dict[str, str] = {}
    for code, name in _named_items(result, codes):
        names.setdefault(code, name)
    return names


def object_names(result: dict, codes: Iterable[Any]) -> list[str]:
    """Every name a run's items give the objects of `codes` (see object_name_map), each once."""
    return _unique([name for _, name in _named_items(result, codes)])


def _has_word(text: str, word: str) -> bool:
    """Whether a text has a word, not as part of a longer word or number (1 is not in MACH-01)."""
    at = text.find(word)
    while at >= 0:
        before, after = text[at - 1 : at], text[at + len(word) : at + len(word) + 1]
        if not before.isalnum() and not after.isalnum():
            return True
        at = text.find(word, at + 1)
    return False


def objects_phrase(codes: Iterable[Any], names: dict[str, str]) -> str:
    """Objects as the page names them in a question (objectsPhrase of whatif/question.ts): each by
    its code, with the name `names` gives it (the code once, where the name starts with it or has
    it as a word of its own); past the first QUESTION_OBJECTS, how many there are."""
    codes = list(codes)

    def one(code: Any) -> str:
        text = _text_of(code)
        given = str(names.get(text) or "").strip()
        name = given[len(text) :].strip() if given.startswith(f"{text} ") else given
        if not name or name == text:
            return text
        return name if _has_word(name, text) else wi.text("spec.objects.object", code=text, name=name)

    listed = wi.text("spec.describe_path.5").join(one(code) for code in codes[:QUESTION_OBJECTS])
    if len(codes) <= QUESTION_OBJECTS:
        return listed
    # A language counts all of them (等 4 个) or those left (and 1 more).
    count = len(codes) if wi.text("spec.objects.more_of") == "total" else len(codes) - QUESTION_OBJECTS
    return wi.text("spec.objects.more", list=listed, count=count)


def fill(generic: str, phrase: str) -> str:
    """A generic with the objects put in for its GENERIC_TOKEN, as the page fills it."""
    return generic.replace(GENERIC_TOKEN, phrase, 1).strip()


def old_words(codes: Iterable[Any], names: Iterable[str], exclude: Iterable[Any] = ()) -> list[str]:
    """What names the objects a model was built for: their codes of HARDCODED_MIN or more (each a
    Code), and their names of 2 characters or more (HARDCODED_MIN when all ASCII), each once in
    any case. Words in `exclude` (the type's name, the objects parameter's label) say the set,
    not them."""
    left = {str(word).strip().casefold() for word in exclude if isinstance(word, str) and word.strip()}
    seen: set[str] = set()
    words: list[str] = []
    for word, least in [
        *((Code(str(code).strip()), HARDCODED_MIN) for code in codes),
        *((name.strip(), HARDCODED_MIN if name.strip().isascii() else 2) for name in names),
    ]:
        folded = word.casefold()
        if len(word) >= least and folded not in seen and folded not in left:
            seen.add(folded)
            words.append(word)
    return words


_LITERAL = re.compile(r"'((?:[^'\\]|\\.)*)'|\"((?:[^\"\\]|\\.)*)\"")
# A number a query compares with by = or <> (not a bound: <=, >=), and a list it reads IN.
_COMPARED_NUMBER = re.compile(r"(?:(?<![<>!=])=|<>)\s*(-?\d+(?:\.\d+)?)(?![\w.])")
_LISTED = re.compile(r"\bIN\s*\[([^\]]*)\]", re.IGNORECASE)
_LISTED_NUMBER = re.compile(r"(?<![\w.])-?\d+(?:\.\d+)?(?![\w.])")


def written_values(text: str, numbers: bool = False) -> list[str]:
    """The values a query or a script writes in as fixed, each stripped, in the order written: its
    quoted literals and, with `numbers` (a query), the numbers it compares with by = or <> or lists
    in IN [...]; not a bound (>, <), a LIMIT or a SKIP. One of ASCII alone shorter than
    HARDCODED_MIN is left out, as a code that short is."""
    found = [(m.start(), m.group(1) if m.group(1) is not None else m.group(2)) for m in _LITERAL.finditer(text)]
    if numbers:
        # Read with the literals blanked out, so that nothing quoted is taken for a number.
        blank = _LITERAL.sub(lambda m: "'" + " " * (len(m.group(0)) - 2) + "'", text)
        found += [(m.start(1), m.group(1)) for m in _COMPARED_NUMBER.finditer(blank)]
        for listed in _LISTED.finditer(blank):
            found += [(listed.start(1) + m.start(), m.group(0)) for m in _LISTED_NUMBER.finditer(listed.group(1))]
    values = [value.strip() for _, value in sorted(found)]
    return [value for value in values if value and not (value.isascii() and len(value) < HARDCODED_MIN)]
# Where a condition of a query ends: what a literal is compared with is read up to these.
_CLAUSE = re.compile(r"\b(?:AND|OR|XOR|WHERE|RETURN|WITH|MATCH|UNWIND|WHEN|THEN|ELSE|END|ORDER|LIMIT|SKIP|SET|UNION)\b", re.IGNORECASE)


def _of_type(query: str, object_type: str) -> list[re.Match]:
    """The quoted literals of a query that it compares with a property of a node of `object_type`:
    in the properties the node is matched with ((c:commodity {name: '原油'})), or in a condition
    that reads a property of a variable bound to the type (c.name CONTAINS '原油', p.code IN
    ['382-000005']); not those of a condition on other nodes (o.status = '未交付')."""
    # Read with the literals blanked out, so that nothing quoted is taken for a clause or a node.
    blank = _LITERAL.sub(lambda m: "'" + " " * (len(m.group(0)) - 2) + "'", query)
    label = rf":\s*`?{re.escape(object_type)}`?(?![\w`])"
    bound = {m.group(1) for m in re.finditer(rf"\(\s*([A-Za-z_]\w*)\s*{label}", blank)}
    reads = re.compile(rf"(?<![\w.`])(?:{'|'.join(map(re.escape, bound))})\s*\.") if bound else None
    maps = [m.span(1) for m in re.finditer(rf"\(\s*\w*\s*{label}[^(){{}}]*(\{{[^{{}}]*\}})", blank)]
    found: list[re.Match] = []
    for match in _LITERAL.finditer(query):
        if any(start <= match.start() < end for start, end in maps):
            found.append(match)
        elif reads is not None:
            start = max((m.end() for m in _CLAUSE.finditer(blank, 0, match.start())), default=0)
            end = next((m.start() for m in _CLAUSE.finditer(blank, match.end())), len(blank))
            if reads.search(blank[start:end]):
                found.append(match)
    return found


def literals_dropped(
    before: Iterable[str], now: Iterable[str], question: str, object_type: Any, values: Iterable[Any] = ()
) -> list[str]:
    """What the queries of a model built on (`before`) picked its objects out by that a model built
    on it for other objects no longer does: their quoted literals compared with a property of a
    node of the objects' type (`object_type`, see _of_type) that its question writes (see
    mentioned) and that none of the new model's texts (`now`, its queries and script) has, in any
    case; sorted, each once. A condition on other nodes the question sets (未交付 orders) is not
    one, however the new model writes it. One that is the value of a parameter of the new model
    (`values`, as slot_text writes it, in any case) has moved into the parameter, and is not one."""
    if not isinstance(object_type, str) or not object_type:
        return []
    texts = "\n".join(now).casefold()
    moved = {slot_text(value).casefold() for value in values}
    found: list[str] = []
    for query in before:
        for match in _of_type(query, object_type):
            literal = (match.group(1) if match.group(1) is not None else match.group(2)).strip()
            folded = literal.casefold()
            if literal and literal not in found and folded not in texts and folded not in moved and _found(question, literal):
                found.append(literal)
    return sorted(found)


def _cards(text: str) -> set[str]:
    """The card numbers a text writes, as #27 (＃２７ and # 27 alike)."""
    return set(_CARD_NO.findall(_SPACES.sub("", unicodedata.normalize("NFKC", text))))


def _number_key(number: str) -> str:
    """A number as written, compared: no thousands separators or trailing zeros of its decimals
    (1,200 is 1200, 3.70 is 3.7 and 20.0 is 20)."""
    whole, dot, decimals = number.replace(",", "").partition(".")
    decimals = decimals.rstrip("0")
    return f"{whole}.{decimals}" if dot and decimals else whole


def numbers_of(text: str) -> Counter:
    """The numbers a text writes, each as often as it does (see _number_key); a card's number
    (#27) is not one."""
    plain = _CARD_NO.sub(" ", unicodedata.normalize("NFKC", text))
    return Counter(_number_key(number) for number in _NUMBER.findall(plain))


_NOT_BEFORE_NUMBER = re.compile(r"[A-Za-z0-9_\-./#]")
_NOT_AFTER_NUMBER = re.compile(r"[A-Za-z0-9_\-]")


def standalone_numbers(text: str) -> Counter:
    """The numbers a text writes as numbers of their own (see numbers_of), each as often as it
    does: not those of a code (SO-1, P-64077, 382-000005, Q3) or a card's number (#27)."""
    plain = _CARD_NO.sub(" ", unicodedata.normalize("NFKC", text))
    numbers: Counter = Counter()
    for match in _NUMBER.finditer(plain):
        before, after = plain[match.start() - 1 : match.start()], plain[match.end() : match.end() + 1]
        if not _NOT_BEFORE_NUMBER.fullmatch(before or " ") and not _NOT_AFTER_NUMBER.fullmatch(after or " "):
            numbers[_number_key(match.group(0))] += 1
    return numbers


def numbers_added(text: str, sources: Iterable[str]) -> list[str]:
    """The numbers a text writes that its sources do not, or more often: words for other objects
    may drop numbers that named them (a count, a year that picked them), never add or change one."""
    extra = numbers_of(text) - numbers_of("\n".join(sources))
    return sorted(extra.elements())


def _trimmed(text: str) -> str:
    """A text without the spaces and punctuation it starts or ends with, in any language."""
    def edge(char: str) -> bool:
        return char.isspace() or unicodedata.category(char).startswith("P")

    start, end = 0, len(text)
    while start < end and edge(text[start]):
        start += 1
    while end > start and edge(text[end - 1]):
        end -= 1
    return text[start:end]


def called_in(question: str, generic: Any) -> str | None:
    """What a question calls the objects by, where its generic leaves them open: the question from
    the end of the generic's words before GENERIC_TOKEN to where its words after it start again
    ("梅西" of 如果梅西少进 2 个球… and 如果{objects}少进 2 个球…). None when the question does not
    start as the generic does, or that comes to nothing or to more than a name may be."""
    if not isinstance(generic, str) or generic.count(GENERIC_TOKEN) != 1:
        return None
    before, _, after = generic.partition(GENERIC_TOKEN)
    before, text = before.strip(), question.strip()
    if not text.startswith(before):
        return None
    rest = text[len(before) :].lstrip()
    anchor = after.lstrip()[:CALLED_ANCHOR]
    end = rest.find(anchor, 1) if anchor else len(rest)
    called = _trimmed(rest[: end if end > 0 else 0])
    return called if 0 < len(called) <= CALLED_CHARS else None


def generic_of(value: Any) -> str | None:
    """A question with its objects left open as it is kept: text with GENERIC_TOKEN exactly once,
    of at most GENERIC_CHARS characters. None when it is not one."""
    if not isinstance(value, str):
        return None
    text = value.strip()
    return text if text.count(GENERIC_TOKEN) == 1 and len(text) <= GENERIC_CHARS else None


# ---- values that change with the scenario -----------------------------------------------
#
# A question and its path write the values the settings start at ("如果原油价格上涨 20%"). The
# page shows them for the scenario shown: where a value is written as its parameter's {name} (a
# value placeholder) in a model's templates or generic, it puts in that scenario's value, and
# where every value is its default it shows the words as they were. Whether a text with its
# defaults put in is the text it stands for is read with same_text; no language is assumed.


def value_params(params: Any) -> dict[str, dict]:
    """The parameters a value placeholder may stand for (VALUE_TYPES, not the objects parameter),
    by name."""
    listed = params if isinstance(params, list) else []
    return {
        p["name"]: p
        for p in listed
        if is_record(p) and p.get("type") in VALUE_TYPES and isinstance(p.get("name"), str) and p["name"] != "objects"
    }


def slot_text(value: Any) -> str:
    """A value as the page puts it in for its placeholder, with no unit or thousands separator: a
    whole number as it is (1234567890123), another to 12 significant digits and never in
    exponent form (0.1 + 0.2 is 0.3, 0.00005 is 0.00005); anything else as String() writes it."""
    if is_number(value) and not float(value).is_integer():
        return format(Decimal(f"{value:.12g}"), "f")
    return _text_of(value)


def fill_values(text: str, params: Any, values: dict | None = None) -> str:
    """A text with each value placeholder put in with the scenario's value (`values`), else the
    parameter's default, in one pass: a value put in is not read again, and a name that is not a
    value parameter's, {objects} among them, is left as it is."""
    known = value_params(params)

    def put(match: re.Match) -> str:
        param = known.get(match.group(1))
        if param is None:
            return match.group(0)
        given = (values or {}).get(param["name"])
        return slot_text(given if given is not None else param.get("default"))

    return _SLOT.sub(put, text)


def blanked(text: str, params: Any) -> str:
    """A text with each value placeholder a space: what it says, whatever the values."""
    known = value_params(params)
    return _SLOT.sub(lambda match: " " if match.group(1) in known else match.group(0), text)


def slots_of(text: str, params: Any) -> list[str]:
    """The value placeholders a text writes, by name, each as often as it does."""
    known = value_params(params)
    return [name for name in _SLOT.findall(text) if name in known]


def bad_slots(text: str, params: Any, objects_ok: bool) -> list[str]:
    """The placeholders a text writes that the page does not fill in with a value, each once: a
    name of no value parameter, and {objects} unless `objects_ok` (the generic's own)."""
    known = value_params(params)
    return _unique([name for name in _SLOT.findall(text) if name not in known and not (objects_ok and name == "objects")])


# The page's sameText rules, read as JavaScript reads them: \d is an ASCII digit, and \s its
# white space and line ends.
_SPACES = re.compile("[\t\n\v\f\r \u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000\ufeff]+")
_THOUSANDS = re.compile(r"(?<=\d),(?=\d{3})", re.ASCII)
_DECIMAL = re.compile(r"(\d+)\.(\d+)", re.ASCII)


def _plain(text: str) -> str:
    text = _SPACES.sub("", unicodedata.normalize("NFKC", text))
    text = _THOUSANDS.sub("", text)
    return _DECIMAL.sub(lambda match: _number_key(match.group(0)), text)


def same_text(a: str, b: str) -> bool:
    """Whether two texts say the same, as the page compares them (sameText): whatever their
    spaces, their thousands separators and the trailing zeros of their decimals (3.70% is
    3.7%); every other character as it is."""
    return _plain(a) == _plain(b)


_SLOT_BEFORE = re.compile(r"(?:\d[.,]?|\{([A-Za-z_][A-Za-z0-9_]{0,39})\})$")
_SLOT_AFTER = re.compile(r"(?:[.,]?\d|\{([A-Za-z_][A-Za-z0-9_]{0,39})\})")


def _glued(text: str, params: Any) -> list[str]:
    """The number placeholders a text writes right next to a digit (or a digit and its . or ,) or
    another number placeholder, each once: a value put in there runs into another number."""
    numbers = {name for name, p in value_params(params).items() if p.get("type") == "number"}

    def next_to(found: re.Match | None) -> bool:
        return found is not None and (found.group(1) is None or found.group(1) in numbers)

    glued = [
        match.group(1)
        for match in _SLOT.finditer(text)
        if match.group(1) in numbers
        and (next_to(_SLOT_BEFORE.search(text, 0, match.start())) or next_to(_SLOT_AFTER.match(text, match.end())))
    ]
    return _unique(glued)


def question_template_of(value: Any, question: str, params: Any) -> tuple[str | None, list[str]]:
    """The question with its values left open (question_template) as it is kept: the question
    with only the values its parameters decide written as their placeholders, which with the
    defaults put in is the question (same_text). None, with why, when it is not one; None and
    nothing when none is given, or one with no placeholder."""
    if not isinstance(value, str) or not value.strip() or not _SLOT.search(value):
        return None, []
    text = value.strip()
    where = "question_template"
    if bad := bad_slots(text, params, False):
        return None, [wi.text("spec.values.slot", where=where, name=bad[0])]
    if glued := _glued(text, params):
        return None, [wi.text("spec.values.digits", where=where, name=glued[0])]
    filled = fill_values(text, params)
    if not same_text(filled, question):
        return None, [wi.text("spec.values.differs", filled=filled)]
    return text, []


def path_with_text(
    path: dict, first: dict, value: Any, words: Iterable[str] = (), params: Any = None, exact: bool = False
) -> tuple[dict, list[str], dict[str, dict[str, str]]]:
    """The path with the steps the AI wrote again (value: {step id: {label?, does?}}), why each it
    wrote that is not taken was not, and what was taken as written ({step id: {field: text}}).
    Only a step's label and does change, against the step as the path was first (`first`): a
    number it does not write is not added, and what names the objects built for (`words`) is not
    kept. A field may write the values of `params` as their placeholders; the path has it with
    the defaults put in. Without `params` (the page fills in no value), it writes no placeholder.
    `exact` (a model without objects) takes only fields with placeholders, which with the
    defaults put in are the step's words as they were; the path keeps those. A step not taken
    stays as it was."""
    if not is_record(value):
        return path, [], {}
    steps = {step["id"]: dict(step) for step in path["steps"]}
    origin = {step["id"]: step for step in first["steps"]}
    words = list(words)
    rejected: list[str] = []
    taken: dict[str, dict[str, str]] = {}
    sep = wi.text("spec.describe_path.5")

    def reject(sid: str, why: str) -> None:
        rejected.append(wi.text("spec.path_text.kept", sid=sid, why=why))

    for sid, change in value.items():
        if sid not in steps or sid not in origin:
            reject(sid, wi.text("spec.path_text.unknown"))
            continue
        fields = {name: change.get(name) for name in ("label", "does") if name in change} if is_record(change) else {}
        if not fields or not all(isinstance(text, str) and text.strip() for text in fields.values()):
            reject(sid, wi.text("spec.path_text.shape"))
            continue
        fields = {name: text.strip() for name, text in fields.items()}
        if exact:
            # Without objects, only what leaves values open is written again.
            fields = {name: text for name, text in fields.items() if _SLOT.search(text)}
            if not fields:
                continue
        limits = {"label": PATH_LABEL_CHARS, "does": PATH_DOES_CHARS}
        long = [name for name, text in fields.items() if len(text) > limits[name]]
        if long:
            reject(sid, wi.text("spec.path_text.long", field=long[0], limit=limits[long[0]]))
            continue
        if any(GENERIC_TOKEN in text for text in fields.values()):
            reject(sid, wi.text("spec.path_text.token"))
            continue
        if bad := next((names for text in fields.values() if (names := bad_slots(text, params, False))), None):
            # Without values the page fills in none: a value is written out, not a parameter's name.
            if params is None:
                reject(sid, wi.text("spec.path_text.slot", name=bad[0]))
            else:
                reject(sid, wi.text("spec.values.slot", where="path_text", name=bad[0]))
            continue
        if glued := next((names for text in fields.values() if (names := _glued(text, params))), None):
            reject(sid, wi.text("spec.values.digits", where="path_text", name=glued[0]))
            continue
        filled = {name: fill_values(text, params) for name, text in fields.items()}
        if exact and not all(same_text(text, origin[sid][name]) for name, text in filled.items()):
            reject(sid, wi.text("spec.path_text.differs"))
            continue
        step = {**steps[sid], **({name: origin[sid][name] for name in fields} if exact else filled)}
        added = numbers_added(f"{step['label']}\n{step['does']}", [origin[sid]["label"], origin[sid]["does"]])
        if added:
            reject(sid, wi.text("spec.path_text.numbers", numbers=sep.join(added)))
            continue
        named = mentioned("\n".join(blanked(text, params) for text in fields.values()), words)
        if named:
            reject(sid, wi.text("spec.path_text.named", named=sep.join(named[:5])))
            continue
        steps[sid] = step
        taken[sid] = fields
    return {**path, "steps": [steps[step["id"]] for step in path["steps"]]}, rejected, taken


def path_templates(
    path: dict, first: dict, written: dict[str, dict[str, str]], params: Any, exact: bool
) -> tuple[dict, dict[str, dict[str, str]]]:
    """The path as the page shows it with the defaults, and the fields of its steps that leave
    values open ({step id: {field: template}}), from the path_text taken so far as written
    (`written`, see path_with_text). A field whose placeholders the parameters no longer have
    goes back to the step as it was first, and so does one that with the defaults put in is not
    the step as it was (`exact`) or, else, writes a number the step did not (a default changed
    since it was taken): those are taken out of `written`."""
    origin = {step["id"]: step for step in first["steps"]}
    steps = {step["id"]: dict(step) for step in path["steps"]}
    templates: dict[str, dict[str, str]] = {}
    for sid in list(written):
        fields = written[sid]
        for name in list(fields):
            text = fields[name]
            if sid not in steps or sid not in origin or not _SLOT.search(text):
                continue
            filled = fill_values(text, params)
            held = (
                same_text(filled, origin[sid][name])
                if exact
                else not numbers_added(filled, [origin[sid]["label"], origin[sid]["does"]])
            )
            if bad_slots(text, params, False) or not held:
                steps[sid][name] = origin[sid][name]
                del fields[name]
                continue
            steps[sid][name] = origin[sid][name] if exact else filled
            templates.setdefault(sid, {})[name] = text
        if not fields:
            del written[sid]
    return {**path, "steps": [steps[step["id"]] for step in path["steps"]]}, templates


@dataclass
class Texts:
    """What a model says checked: its generic when it holds, and what goes back."""

    generic: str | None = None
    problems: list[str] = field(default_factory=list)
    # Whether the question (and any built on) is short enough for a generic to be asked for.
    asked: bool = True


def generic_problems(
    text: Any,
    params: Any,
    sources: Iterable[str],
    words: Iterable[str],
    values: bool = False,
    *,
    cards: Iterable[str] | None = None,
) -> list[str]:
    """What does not hold of a generic, as the AI is told it: there is one, with GENERIC_TOKEN
    once, of at most GENERIC_CHARS characters; no placeholder the page does not fill in (with
    `values`, those of the value parameters of `params` it does; else none but GENERIC_TOKEN);
    none of `words` (what names the objects built for); no number its `sources` do not write,
    with its values put in as their defaults; and no card's number (#27) but those the questions
    it is written from write (`cards`, else `sources`): a question asking an earlier what-if
    again (沿用 #27) is not the question."""
    if not isinstance(text, str) or not text.strip():
        return [wi.text("spec.texts.generic_missing")]
    text, sources = text.strip(), list(sources)
    filled_by = params if values else []
    sep = wi.text("spec.describe_path.5")
    told: list[str] = []
    if text.count(GENERIC_TOKEN) != 1:
        told.append(wi.text("spec.texts.generic_token", count=text.count(GENERIC_TOKEN)))
    if len(text) > GENERIC_CHARS:
        told.append(wi.text("spec.texts.generic_long", GENERIC_CHARS=GENERIC_CHARS))
    if bad := bad_slots(text, filled_by, True):
        told.append(wi.text("spec.values.slot", where="generic", name=bad[0]) if values else wi.text("spec.texts.generic_slot", name=bad[0]))
    if named := mentioned(blanked(text, filled_by), words):
        told.append(wi.text("spec.texts.generic_named", named=sep.join(named[:5])))
    # A placeholder not filled in says no number: the digits of its name are not one.
    if added := numbers_added(_SLOT.sub(" ", fill_values(text, filled_by)), sources):
        told.append(wi.text("spec.texts.generic_numbers", numbers=sep.join(added)))
    allowed = set().union(*(_cards(source) for source in (sources if cards is None else cards)))
    if extra := sorted(_cards(text) - allowed):
        told.append(wi.text("spec.texts.generic_card", cards=sep.join(extra)))
    return told


def texts_problems(
    generic: Any,
    path: dict,
    params: list[dict],
    assumptions: list[str],
    sources: Iterable[str],
    words: Iterable[str],
    *,
    objects: bool = True,
    values: bool = False,
    cards: Iterable[str] | None = None,
) -> Texts:
    """The generic of a model for objects, kept when it holds (see generic_problems; `sources` are
    the question, and the question and generic of the model built on). With where the path, the
    parameters' label and hint and the definitions still name the objects built for (`words`),
    write GENERIC_TOKEN, or, with `values`, write a value placeholder: the page fills in neither
    there. Each problem is a Problem: an unheld generic is said with the model as not kept, those
    words as not changing with the objects. A question longer than a generic may be (or one built
    on such) is not asked for one: a generic that holds is kept all the same, one that does not
    is left out and does not go back. Without `objects` (a model without an objects parameter),
    the generic is not read and none is kept. `cards`: see generic_problems."""
    words, sources = list(words), list(sources)
    sep = wi.text("spec.describe_path.5")
    said = wi.text("spec.texts.generic_said")
    told = generic_problems(generic, params, sources, words, values, cards=cards) if objects else []
    asked = all(len(source.strip()) <= GENERIC_CHARS for source in sources)
    problems: list[str] = [Problem(line, said) for line in told] if asked else []
    places: list[tuple[str, str]] = [
        (wi.text("spec.texts.step", no=step_no(path, step["id"]), label=step["label"]), f"{step['label']}\n{step['does']}")
        for step in path["steps"]
    ]
    places += [
        (wi.text("spec.texts.param", name=p.get("name")), "\n".join(t for t in (p.get("label"), p.get("hint")) if isinstance(t, str)))
        for p in params
        if is_record(p)
    ]
    places += [(wi.text("spec.texts.assumption", no=no), text) for no, text in enumerate(assumptions, 1)]
    where: list[str] = []
    named: list[str] = []
    filled: list[str] = []
    slotted: list[str] = []
    slots: list[str] = []
    for place, text in places:
        found = mentioned(text, words)
        if found:
            where.append(place)
            named.extend(word for word in found if word not in named)
        if GENERIC_TOKEN in text:
            filled.append(place)
        if values and (written := slots_of(text, params)):
            slotted.append(place)
            slots.extend(name for name in written if name not in slots)
    if filled:
        problems.append(
            Problem(
                wi.text("spec.texts.token", where=sep.join(filled[:5])),
                wi.text("spec.texts.said_token", where=sep.join(filled[:5])),
            )
        )
    if slotted:
        problems.append(
            Problem(
                wi.text("spec.texts.slot", where=sep.join(slotted[:5]), names=sep.join(f"{{{name}}}" for name in slots[:5])),
                wi.text("spec.texts.said_slot", where=sep.join(slotted[:5])),
            )
        )
    if where:
        shown = sep.join(named[:5])
        problems.append(
            Problem(
                wi.text("spec.texts.named", where=sep.join(where[:5]), named=shown),
                wi.text("spec.texts.said_named", named=shown),
            )
        )
    kept = generic.strip() if objects and not told else None
    return Texts(generic=kept, problems=problems, asked=asked)


def value_doubts(
    question: str,
    template: str | None,
    path: dict,
    step_templates: dict[str, dict[str, str]],
    generic: str | None,
    params: Any,
    *,
    reused: bool = False,
) -> tuple[list[str], list[str]]:
    """What may be wrong with how a model's words leave its values open, to be looked at once, not
    held against it; and what only goes with a try that goes back anyway. The first: a number
    parameter's default the question, or a step's label or does (as the path shows them),
    writes as a number of its own (see standalone_numbers) where its template (question_template,
    or the step's in path_text) does not write the placeholder; and a generic whose placeholders
    are not those of question_template. The second: a default question_template does write as a
    placeholder that the question writes more than once, or that is the default of more than one
    parameter it writes, for one may be put in where the other was meant. With `reused` (the
    question asks an earlier what-if again, so no template is had from its words), a generic kept
    without a template is held to the first as the question is."""
    numbers = {name: p for name, p in value_params(params).items() if p.get("type") == "number"}
    marked = set(slots_of(template or "", params))
    asked = standalone_numbers(question)
    sep = wi.text("spec.describe_path.5")
    doubts: list[str] = []

    def unmarked(where: str, written: Counter, open_names: set[str], field: str) -> None:
        for name, p in numbers.items():
            value = slot_text(p.get("default"))
            if written[_number_key(value)] and name not in open_names:
                doubts.append(wi.text("spec.values.unmarked", where=where, value=value, label=p.get("label") or name, name=name, field=field))

    unmarked(wi.text("spec.values.question"), asked, marked, "question_template")
    if reused and generic and not template:
        unmarked(wi.text("spec.values.generic"), standalone_numbers(_SLOT.sub(" ", generic)), set(slots_of(generic, params)), "generic")
    for step in path["steps"]:
        place = wi.text("spec.texts.step", no=step_no(path, step["id"]), label=step["label"])
        for field in ("label", "does"):
            opened = set(slots_of((step_templates.get(step["id"]) or {}).get(field) or "", params))
            unmarked(place, standalone_numbers(step[field]), opened, "path_text")
    if generic and template:
        have, want = set(slots_of(generic, params)), set(slots_of(template, params))
        if have != want:
            none = wi.text("build.base_model.none")
            doubts.append(
                wi.text(
                    "spec.values.generic_slots",
                    have=sep.join(f"{{{name}}}" for name in sorted(have)) or none,
                    want=sep.join(f"{{{name}}}" for name in sorted(want)) or none,
                )
            )
    by_value: dict[str, list[str]] = {}
    for name in numbers:
        if name in marked:
            by_value.setdefault(slot_text(numbers[name].get("default")), []).append(name)
    ride = [
        wi.text("spec.values.twice", value=value, names=sep.join(names))
        for value, names in by_value.items()
        if len(names) > 1 or asked[_number_key(value)] > 1
    ]
    return _unique(doubts), ride


class ResultText(NamedTuple):
    """A word of a run's result: where it is (steps.s1.calc), which field of the result that is
    (summary, headline, figure, factors, note, calc or item), the step it is of, and the words."""

    where: str
    field: str
    step: str | None
    text: str


def result_texts(result: dict) -> list[ResultText]:
    """The words of a run's result, each with where it is: what a script writes, not its figures."""
    texts = [
        ResultText("summary", "summary", None, result.get("summary") or ""),
        ResultText("headline.label", "headline", None, result["headline"]["label"]),
    ]
    texts += [ResultText(f"figures[{i}].label", "figure", None, f["label"]) for i, f in enumerate(result.get("figures") or [])]
    factors = result.get("factors") or {}
    texts.append(ResultText("factors.label", "factors", None, factors.get("label") or ""))
    for i, row in enumerate(factors.get("rows") or []):
        texts += [
            ResultText(f"factors.rows[{i}].{name}", "factors", None, row[name])
            for name in ("name", "detail")
            if isinstance(row.get(name), str)
        ]
    for sid, step in (result.get("steps") or {}).items():
        texts += [ResultText(f"steps.{sid}.{name}", name, sid, step[name]) for name in ("note", "calc") if isinstance(step.get(name), str)]
        for i, item in enumerate(step.get("items") or []):
            texts += [
                ResultText(f"steps.{sid}.items[{i}].{name}", "item", sid, item[name])
                for name in ("name", "note", "calc")
                if isinstance(item.get(name), str)
            ]
    return [text for text in texts if text.text]


def base_model_of(value: Any) -> dict | None:
    """A model built before that a new one may build on, as the page sends its card's model: its
    queries, script and parameters within the limits a model keeps, with its definitions,
    question and generic (when it holds, see generic_of). A question or generic that writes a
    card's number only asks an earlier what-if again (沿用 #27…, as one built on another keeps,
    or kept its generic before that was checked): neither is a question to write one from. None
    when it is not one."""
    if not is_record(value):
        return None
    queries, code, params = value.get("queries"), value.get("code"), value.get("params")
    if not is_record(queries) or not queries or len(queries) > QUERIES_MAX:
        return None
    if not all(isinstance(name, str) and isinstance(text, str) and len(text) <= QUERY_CHARS for name, text in queries.items()):
        return None
    if not isinstance(code, str) or not code.strip() or len(code) > CODE_CHARS:
        return None
    if param_problems(params):
        return None
    assumptions = value.get("assumptions") if isinstance(value.get("assumptions"), list) else []
    question = value.get("question") if isinstance(value.get("question"), str) and not _cards(value["question"]) else ""
    generic = generic_of(value.get("generic"))
    generic = generic if generic and not _cards(generic) else None
    return {
        **({"question": question.strip()} if question.strip() else {}),
        **({"generic": generic} if generic else {}),
        "queries": dict(queries),
        "params": params,
        "assumptions": [a for a in assumptions if isinstance(a, str) and a.strip()],
        "code": code,
    }


def _text_of(value: Any) -> str:
    """A value as JavaScript's String() writes it, so a choice compares as the page did."""
    if isinstance(value, bool):
        return "true" if value else "false"
    if is_number(value) and float(value).is_integer():
        return str(int(value))
    return str(value)


def code_key(value: Any) -> str:
    """A code as two are compared: as String() writes it, so "7" and 7 are one; text is not read
    as a number, so "1,200" is not 1200."""
    return _text_of(value)


def values_for(params: list[dict], values: dict | None) -> dict:
    """Values for every parameter: the scenario's, else the default."""
    return {
        p["name"]: (values[p["name"]] if values and values.get(p["name"]) is not None else p.get("default"))
        for p in params
    }


def bound_values(params: list[dict], values: dict | None, objects: list | None = None) -> dict:
    """Values for every parameter as values_for gives them, except the objects parameter's: the
    objects the run is bound to, else its default. What a scenario sets for it is not taken."""
    out = values_for(params, values)
    param = objects_param(params)
    if param is not None:
        out[param["name"]] = list(objects) if objects is not None else param.get("default")
    return out


def carried(param: dict, value: Any, built_for: list | None, codes: list) -> dict:
    """What a per-object value sets on objects `codes`, set as it is on the objects `built_for`: when
    it sets every one of them, and nothing else, to one way other than unchanged, that way is the
    change the question asks of its objects (all orders of each product cancelled) and is set on
    each of `codes`; else what it sets on those of `codes` it names (by code, in any case). As the
    page carries it (carriedChoices of whatif/settings.ts)."""
    if not is_record(value):
        return {}
    options = param.get("options") or []
    unchanged = {UNCHANGED, _text_of(options[0])} if options else {UNCHANGED}
    changed = {str(code).casefold(): _text_of(way) for code, way in value.items() if _text_of(way) not in unchanged}
    ways = set(changed.values())
    if built_for and len(ways) == 1 and set(changed) == {_text_of(code).casefold() for code in built_for}:
        way = next(way for code, way in value.items() if _text_of(way) in ways)
        return {code: way for code in codes}
    keys = {_text_of(code).casefold() for code in codes}
    return {code: way for code, way in value.items() if str(code).casefold() in keys}


def trial_values(params: list[dict], codes: list) -> dict:
    """The values a model is tried with for other objects (`codes`), as the page starts a card
    bound to them (shownDefault of whatif/question.ts): the defaults, those objects, and what a
    per-object parameter sets on them as `carried` carries it from the objects built for."""
    out = bound_values(params, None, codes)
    built_for = (objects_param(params) or {}).get("default")
    for param in params:
        if param.get("type") == "per_object" and is_record(param.get("default")):
            out[param["name"]] = carried(param, param["default"], built_for if isinstance(built_for, list) else None, codes)
    return out


# ---- results ------------------------------------------------------------------


def _is_figure(value: Any) -> bool:
    return is_record(value) and isinstance(value.get("label"), str) and is_number(value.get("value"))


def is_value(value: Any) -> bool:
    """What a step or the conclusion may come to: a number, or a yes or no."""
    return isinstance(value, bool) or is_number(value)


def kind_name(kind: str) -> str:
    """A kind of figure as the reader calls it."""
    names = {
        "boolean": lambda: wi.text("spec.kind.boolean"),
        "amount": lambda: wi.text("spec.kind.amount"),
        "count": lambda: wi.text("spec.kind.count"),
        "ratio": lambda: wi.text("spec.kind.ratio"),
        "duration": lambda: wi.text("spec.kind.duration"),
    }
    return names[kind]() if kind in names else kind


def value_text(value: Any, unit: str | None = None) -> str:
    """A figure as it reads in a sentence: yes or no, or the number with its unit."""
    if isinstance(value, bool):
        return wi.text("spec.value_text.yes") if value else wi.text("spec.value_text.no")
    if value is None:
        return ""
    text = f"{value:,.2f}".rstrip("0").rstrip(".") if isinstance(value, float) else f"{value:,}"
    return f"{text} {unit}" if unit else text


class Problem(str):
    """A problem as the AI that wrote the model is told it, which says what to change; `said` is
    how the person reading the model sees it, which says only what is wrong, in their words."""

    said: str

    def __new__(cls, told: str, said: str) -> "Problem":
        problem = super().__new__(cls, told)
        problem.said = said
        return problem


def said_of(problem: str) -> str:
    """How the person reads a problem: its own words when it has them, else as the AI is told."""
    return getattr(problem, "said", problem)


def step_no(path: dict, sid: str) -> str:
    """A step's number as the page shows it, 01 for the first; the id when it is not on the path."""
    ids = [step["id"] for step in path["steps"]]
    return f"{ids.index(sid) + 1:02d}" if sid in ids else sid


def kind_problems(path: dict, result: dict) -> list[str]:
    """Where a figure is not of the kind the path says: a yes or no for a number, or the other way;
    a yes-or-no step whose objects carry numbers; the conclusion not of its last step's kind."""
    problems: list[str] = []
    steps = result.get("steps") or {}
    for index, step in enumerate(path["steps"]):
        kind = step.get("kind")
        if not kind:
            continue
        sid, label, name = step["id"], step["label"], kind_name(kind)
        said = wi.text("spec.kind_problems.said", no=step_no(path, sid), label=label, kind=name)
        value = (steps.get(sid) or {}).get("value")
        if kind == "boolean" and value is not None and not isinstance(value, bool):
            problems.append(Problem(wi.text("spec.kind_problems.1", sid=sid, label=label), said))
        elif kind != "boolean" and isinstance(value, bool):
            problems.append(Problem(wi.text("spec.kind_problems.2", sid=sid, label=label, kind=name), said))
        if kind == "boolean" and any("value" in item for item in (steps.get(sid) or {}).get("items") or []):
            problems.append(Problem(wi.text("spec.kind_problems.3", sid=sid), said))
        if index == len(path["steps"]) - 1 and isinstance(result["headline"]["value"], bool) != (kind == "boolean"):
            problems.append(Problem(wi.text("spec.kind_problems.4", sid=sid, kind=name), said))
    return problems


def source_of(value: Any) -> dict | None:
    """The rows an object says it comes from, what is not a query and columns
    with values left out: a wrong one shows no rows, and does not stop the
    figures being shown."""
    if not is_record(value):
        return None
    out: dict[str, dict] = {}
    for name, where in value.items():
        if not is_record(where):
            continue
        kept: dict[str, Any] = {}
        for column, wanted in where.items():
            if _scalar(wanted):
                kept[column] = wanted
            elif isinstance(wanted, list):
                listed = [one for one in wanted if _scalar(one)][:SOURCE_VALUES_MAX]
                if listed:
                    kept[column] = listed
        if kept:
            out[name] = kept
    return out or None


def calc_of(value: Any) -> dict:
    """A step's or an object's calculation in business words, cut to its length; what is not text
    is left out, as a wrong source is, and does not stop the figures being shown."""
    text = value.strip()[:CALC_CHARS] if isinstance(value, str) else ""
    return {"calc": text} if text else {}


def step_results_of(value: Any) -> dict | str | None:
    """The figures a script's result has for the steps, why their shape is wrong, or None."""
    if value is None:
        return None
    if not is_record(value):
        return steps_shape()
    results: dict[str, dict] = {}
    for sid, raw in value.items():
        if not is_record(raw) or not (raw.get("value") is None or is_value(raw.get("value"))) \
                or not _optional_text(raw.get("unit")) \
                or not _optional_text(raw.get("note")):
            return steps_shape()
        items = raw.get("items") if raw.get("items") is not None else []
        if not isinstance(items, list) or not all(
            is_record(item)
            and isinstance(item.get("name"), str)
            and _optional_text(item.get("key"))
            and _optional_number(item.get("value"))
            and _optional_text(item.get("unit"))
            and _optional_text(item.get("note"))
            for item in items
        ):
            return steps_shape()
        result: dict[str, Any] = {}
        if is_value(raw.get("value")):
            result["value"] = raw["value"]
        if isinstance(raw.get("unit"), str) and raw["unit"]:
            result["unit"] = raw["unit"]
        if isinstance(raw.get("note"), str) and raw["note"].strip():
            result["note"] = raw["note"].strip()
        result.update(calc_of(raw.get("calc")))
        if items:
            kept_items = []
            for item in items[:STEP_ITEMS_MAX]:
                src = source_of(item.get("src"))
                kept_items.append(
                    {
                        "name": item["name"],
                        **({"key": item["key"]} if isinstance(item.get("key"), str) and item["key"] else {}),
                        **({"value": item["value"]} if is_number(item.get("value")) else {}),
                        **({"unit": item["unit"]} if isinstance(item.get("unit"), str) and item["unit"] else {}),
                        **({"note": item["note"]} if isinstance(item.get("note"), str) and item["note"] else {}),
                        **calc_of(item.get("calc")),
                        **({"src": src} if src else {}),
                    }
                )
            result["items"] = kept_items
        results[sid] = result
    return results


def result_of(value: Any) -> dict | str:
    """The script's `result` checked; a string says what is wrong."""
    if not is_record(value):
        return wi.text("spec.result_of.1")
    head = value.get("headline")
    if not (is_record(head) and isinstance(head.get("label"), str) and is_value(head.get("value"))):
        return wi.text("spec.result_of.2")
    figures = value.get("figures") if isinstance(value.get("figures"), list) else []
    if not all(_is_figure(f) for f in figures):
        return wi.text("spec.result_of.3")
    factors = value.get("factors")
    if not is_record(factors) or not isinstance(factors.get("label"), str) or not isinstance(factors.get("rows"), list):
        return wi.text("spec.result_of.4")
    rows = factors["rows"]
    if any(not is_record(r) or not isinstance(r.get("name"), str) or not is_number(r.get("value")) for r in rows):
        return wi.text("spec.result_of.5")
    summary = value.get("summary")
    if summary is not None and not isinstance(summary, str):
        return wi.text("spec.result_of.6")
    steps = step_results_of(value.get("steps"))
    if isinstance(steps, str):
        return steps

    def figure(f: dict) -> dict:
        return {"label": f["label"], "value": f["value"], **({"unit": f["unit"]} if isinstance(f.get("unit"), str) else {})}

    return {
        **({"summary": summary.strip()} if isinstance(summary, str) and summary.strip() else {}),
        "headline": figure(value["headline"]),
        "figures": [figure(f) for f in figures[:FIGURES_KEPT]],
        "factors": {
            "label": factors["label"],
            **({"unit": factors["unit"]} if isinstance(factors.get("unit"), str) else {}),
            "rows": [
                {"name": r["name"], "value": r["value"], **({"detail": r["detail"]} if isinstance(r.get("detail"), str) else {})}
                for r in rows[:FACTOR_ROWS_KEPT]
            ],
        },
        **({"steps": steps} if steps else {}),
    }


def steps_missing(path: dict, results: dict | None) -> list[str]:
    """The path's steps the results have no figure or note for."""
    missing = []
    for step in path["steps"]:
        result = (results or {}).get(step["id"])
        if not result or (result.get("value") is None and not result.get("note")):
            missing.append(step["id"])
    return missing


def dumps(value: Any) -> str:
    """JSON as the AI reads a tool's answer: compact, with the text as written."""
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"))
