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

import json
import math
import re
from typing import Any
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
FIGURES_KEPT = 8
FACTOR_ROWS_KEPT = 50
SOURCE_VALUES_MAX = 50

_STEP_ID = re.compile(r"^[A-Za-z_][A-Za-z0-9_]{0,19}$")
_NAME = re.compile(r"^[A-Za-z_][A-Za-z0-9_]{0,39}$")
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
    for raw in params:
        raw = raw if is_record(raw) else {}
        name = raw.get("name") if isinstance(raw.get("name"), str) else ""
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


def hardcoded_problems(param: dict, queries: dict[str, str], code: str) -> list[str]:
    """Where the codes of the objects parameter's default are written into a query or the
    script as a quoted literal, instead of read as $objects and params["objects"]: a model so
    written works out the same objects whatever it is run for."""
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
    return [wi.text("spec.hardcoded.1", where=sep.join(where), codes=sep.join(named[:5]))]


def base_model_of(value: Any) -> dict | None:
    """A model built before that a new one may build on, as the page sends its card's model: its
    queries, script and parameters within the limits a model keeps, with its definitions and
    question. None when it is not one."""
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
    question = value.get("question") if isinstance(value.get("question"), str) else ""
    return {
        **({"question": question.strip()} if question.strip() else {}),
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
