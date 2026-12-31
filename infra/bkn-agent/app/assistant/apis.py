# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The platform APIs the assistant can call, as their OpenAPI documents describe them.

scripts/build_api_catalog.py makes a catalogue from the documents and a selection; the
paid distribution adds its own through app.extension.Registry. Here one is looked
through, and a call is checked against what its document says before anything is sent.
"""

import json
import math
import re
from collections import Counter, defaultdict
from dataclasses import dataclass, field
from functools import cached_property
from pathlib import Path
from typing import Any, Callable, Iterable, Mapping
from urllib.parse import quote, urlsplit

from jsonschema import Draft202012Validator
from jsonschema.exceptions import best_match

from app.assistant import registry
from app.assistant.common import text
from app.assistant.i18n.zh_cn import VERBS
from app.assistant.pages import DESTINATIONS
from app.config import config

# What the model gets to read of one operation, about 4,000 tokens.
_SPEC_CHARS = 14000
_CJK = r"\u4e00-\u9fff"
# Words a document may not have, and what its method does.
_DOES = {
    "GET": "get list read query", "POST": "create add new", "PUT": "change update edit", "PATCH": "change update edit",
    "DELETE": "delete remove",
}
_DOES = {method: f"{said} {VERBS[method]}" for method, said in _DOES.items()}
_RENAMES = f"rename {VERBS['rename']}"
# What a thing goes by, in the order it is asked for.
NAMES = ("display_name", "name", "title", "box_name", "model_name", "term", "account", "fallback_title")
# How many operations a search shows of each of the things that fit best.
_SHOWN = (8, 8, 4, 4, 4)


class Refused(Exception):
    """The call does not fit its document: what is wrong, for whoever wrote it."""


@dataclass(frozen=True)
class Theirs:
    """What the assistant leaves to the user, and the page they do it on."""

    said: Mapping[str, str]
    page: str

    @property
    def title(self) -> str:
        return text(**self.said)

    @cached_property
    def words(self) -> Counter:
        return Counter({word: 3 for word in _words(" ".join(self.said.values()))})


@dataclass(frozen=True)
class Operation:
    # As the documents name it: "GET /api/bkn-backend/v1/knowledge-networks/{kn_id}".
    key: str
    entry: Mapping[str, Any]
    # The schemas of its catalogue, by name.
    schemas: Mapping[str, Any]
    # Where its service answers, without a path.
    origin: Callable[[], str]
    # The part of its path that says what it is about, which others share.
    thing: str
    # What its catalogue calls fields and their values in Chinese.
    names: Mapping[str, Mapping] = field(default_factory=dict)

    @property
    def method(self) -> str:
        return self.key.split(" ", 1)[0]

    @property
    def route(self) -> str:
        return self.key.split(" ", 1)[1]

    @property
    def writes(self) -> bool:
        return "title" in self.entry

    @property
    def title(self) -> str:
        """What it does, in the user's language."""
        return text(**(self.entry["title"] if self.writes else {"zh": self.entry["name"], "en": self.entry["summary"]}))

    @property
    def params(self) -> list[dict]:
        return self.entry.get("params") or []

    def param(self, name: str) -> dict | None:
        return next((one for one in self.params if one["name"] == name), None)

    def word(self, name: str, value: str | None = None) -> str | None:
        """What a field, or a fixed value of it, is called in the user's language; None for a
        field that only says what a change is based on."""
        own, shared = (one.get("fields" if value is None else "values", {}) for one in (self.names, CORE.words))
        if value is not None:
            return text(own.get(name, {}).get(value) or shared.get(name, {}).get(value) or value, value)
        said = own.get(name, shared.get(name, name))
        return said and text(said, re.sub(r"_ids?$", "", name).replace("_", " "))

    @cached_property
    def words(self) -> Counter:
        """What it can be found by; what names it counts for more than what describes it."""
        title = " ".join(self.entry["title"].values()) if self.writes else self.entry["name"]
        named = f"{re.sub(r'{[^}]*}', ' ', self.route)} {title} {self.entry['summary']}"
        does = [_DOES[self.method], *self.entry["also"]]
        if self.writes and self.method != "DELETE" and self.route.endswith("}") and not self.fields().keys().isdisjoint(NAMES):
            does.append(_RENAMES)
        told = Counter()
        for weight, said in ((1, self.entry.get("about", "")), (2, " ".join(does)), (3, named)):
            told.update({word: weight - told[word] for word in _words(said)})
        return told

    def fields(self) -> dict[str, dict]:
        """The documented fields of the body."""
        found: dict[str, dict] = {}
        waiting = [self.entry.get("body") or {}]
        while waiting:
            schema = waiting.pop()
            if "$ref" in schema:
                waiting.append(self.schemas[schema["$ref"].removeprefix("#/$defs/")])
            waiting += schema.get("allOf") or []
            found |= schema.get("properties") or {}
        return found

    def defs(self, *nodes: Any) -> dict[str, Any]:
        """The shared schemas these refer to, and those refer to."""
        found: dict[str, Any] = {}
        waiting = list(nodes)
        while waiting:
            for name in re.findall(r'"#/\$defs/([^"]+)"', json.dumps(waiting.pop(), ensure_ascii=False)):
                if name not in found:
                    found[name] = self.schemas[name]
                    waiting.append(found[name])
        return found

    def spec(self) -> dict:
        """All the model needs to write a call."""
        told: dict[str, Any] = {"operation": self.key, "what": self.entry["summary"]}
        if about := self.entry.get("about"):
            told["about"] = about
        if self.params:
            told["params"] = {
                one["name"]: {**one["schema"], **({"required": True} if one.get("required") else {})} for one in self.params
            }
        if "body" in self.entry:
            told["body"] = self.entry["body"]
            if "example" in self.entry:
                told["example"] = self.entry["example"]
            shared = self.defs(self.entry["body"])
            left = _SPEC_CHARS - len(json.dumps(told, ensure_ascii=False))
            # The nearest ones first; of the others the names, for a wrong call says more.
            fits = {}
            for name, schema in shared.items():
                if (left := left - len(json.dumps(schema, ensure_ascii=False))) < 0:
                    told["not_shown"] = [one for one in shared if one not in fits]
                    break
                fits[name] = schema
            if fits:
                told["$defs"] = fits
        return told

    def request(self, params: Mapping[str, Any], body: Any) -> "Request":
        """The call as it is to be sent. Raises Refused."""
        known = {one["name"] for one in self.params}
        if strange := sorted(set(params) - known):
            raise Refused(f"{self.key} has no parameter {', '.join(strange)}. It has: {', '.join(sorted(known)) or 'none'}.")
        if missing := [one["name"] for one in self.params if one.get("required") and params.get(one["name"]) in (None, "", [])]:
            raise Refused(f"{self.key} needs {', '.join(missing)}.")
        route, query, headers = self.route, [], dict(self.entry.get("headers") or {})
        for one in self.params:
            name, value = one["name"], params.get(one["name"])
            if value is None:
                continue
            if one["schema"].get("type") in ("integer", "boolean") and isinstance(value, str) and re.fullmatch(r"-?(0|[1-9]\d*)|true|false", value):
                value = json.loads(value)
            elif one["schema"].get("type") == "array" and isinstance(value, str):
                value = value.split(",")
            _check(value, one["schema"], self.defs(one["schema"]), name)
            if one["in"] == "path":
                route = route.replace(f"{{{name}}}", _segment(name, value))
            elif one["in"] == "header":
                headers[name] = _text(value)
            else:
                query += [(name, _text(each)) for each in (value if isinstance(value, list) else [value])]
        if body is not None and "body" not in self.entry:
            raise Refused(f"{self.key} takes no body.")
        if body is None and self.entry.get("body_required"):
            raise Refused(f"{self.key} needs a body; find_api shows it.")
        if body is not None:
            _check(body, self.entry["body"], self.defs(self.entry["body"]), "body")
            if strange := list(_undocumented(body, self.entry["body"], self.schemas)):
                raise Refused(f"{self.key} documents no {', '.join(strange[:8])}; nothing would come of it.")
        if isinstance(body, dict):
            body = {**body, **self.entry.get("set", {})}
        return Request(self, self.origin() + route, query, headers, body)


@dataclass(frozen=True)
class Request:
    operation: Operation
    url: str
    query: list[tuple[str, str]]
    headers: dict[str, str]
    body: Any


@dataclass(frozen=True)
class Catalog:
    operations: dict[str, Operation]
    theirs: list[Theirs]
    words: Mapping[str, Mapping]
    # The edition its services belong to.
    edition: registry.Edition
    # In how many of them a word is found.
    known: Counter


def load(path: Path, bases: Mapping[str, Callable[[], str]], edition: registry.Edition = "community") -> Catalog:
    """`bases` gives for the start of a path, "/api/safe", an address of the service that has it."""
    read = json.loads(path.read_text(encoding="utf-8"))
    made: dict[str, Operation] = {}
    things = _things({key.split(" ", 1)[1] for key in read["operations"]})
    for key, entry in read["operations"].items():
        prefix = next((one for one in bases if key.split(" ", 1)[1].startswith(one + "/")), None)
        if prefix is None:
            raise ValueError(f"No address for {key}")
        made[key] = Operation(
            key, entry, read["schemas"], lambda base=bases[prefix]: _origin(base()),
            things[key.split(" ", 1)[1]], read["words"],
        )
    theirs = [Theirs({"zh": zh, "en": en}, page) for zh, en, page in read["theirs"]]
    return Catalog(made, theirs, read["words"], edition, Counter(word for one in (*made.values(), *theirs) for word in one.words))


def _things(routes: Iterable[str]) -> dict[str, str]:
    """What each path is about: its innermost part that an id or several others follow."""
    paths: dict[str, tuple[str, ...]] = {}
    follow = defaultdict(set)
    for route in routes:
        path: tuple[str, ...] = ()
        for part in re.sub(r":[^/{}]*$", "", route).strip("/").split("/"):
            follow[path].add("{}" if part[0] == "{" else part)
            path += () if part[0] == "{" else (part,)
        paths[route] = path
    # The first three are the service: /api/safe/v1.
    return {
        route: "/".join(next((path[:n] for n in range(len(path), 3, -1) if "{}" in (after := follow[path[:n]]) or len(after) > 1), path))
        for route, path in paths.items()
    }


def _origin(base: str) -> str:
    parts = urlsplit(base)
    if not parts.netloc:
        raise Refused("This deployment has no such service.")
    return f"{parts.scheme}://{parts.netloc}"


def _served() -> list[Catalog]:
    return [CORE, *(one for one in registry.api_catalogs().values() if registry.served(one.edition))]


def get(key: str) -> Operation | None:
    key = " ".join(key.split())
    return next((one.operations[key] for one in _served() if key in one.operations), None)


def reading(route: str) -> Operation | None:
    """The GET of this path, whatever its document calls what is in braces."""
    there = {_shape(one.route): one for catalog in _served() for one in catalog.operations.values() if one.method == "GET"}
    # What runs on a network and what defines it go by the same path below their service.
    return there.get(_shape(route)) or there.get(_shape(route.replace("/ontology-query/", "/bkn-backend/")))


def _shape(route: str) -> str:
    return re.sub(r"{[^}]*}", "{}", route)


def _ranked(said: str) -> list[tuple[float, Operation | Theirs]]:
    """All there is, what fits these words best first."""
    catalogs = _served()
    count = sum(len(one.operations) for one in catalogs)
    wanted = {word: math.log(1 + count / sum((one.known[word] for one in catalogs), 1)) for word in _words(said)}
    ranked = [
        (sum(weight * one.words[word] for word, weight in wanted.items()), one)
        for catalog in catalogs
        for one in (*catalog.operations.values(), *(theirs for theirs in catalog.theirs if DESTINATIONS[theirs.page].served()))
    ]
    return sorted(ranked, key=lambda one: (-one[0], len(getattr(one[1], "route", ""))))


def look_for(said: str, limit: int = 12) -> list[Operation | Theirs]:
    """What fits these words best."""
    return [one for score, one in _ranked(said)[:limit] if score]


def by_thing(said: str) -> list[list[Operation] | Theirs]:
    """What fits these words best, with the others about the same thing: a change needs what
    reads the thing, and the words are often those of only one of them."""
    ranked = _ranked(said)
    things: dict[str, list[Operation]] = defaultdict(list)
    for _, one in ranked:
        if isinstance(one, Operation):
            things[one.thing].append(one)
    found: list[list[Operation] | Theirs] = []
    room = iter(_SHOWN)
    for at, (score, one) in enumerate(ranked):
        if not score:
            break
        if isinstance(one, Theirs):
            if at < 12:
                found.append(one)
        elif one is things[one.thing][0] and (most := next(room, 0)):
            found.append(_some(things[one.thing], most))
    return found


def _some(them: list[Operation], most: int) -> list[Operation]:
    """The first of them, and the GET that has them all."""
    kept = them[:most]
    whole = min((one for one in them if one.method == "GET"), key=lambda one: (one.route.count("/"), len(one.route)), default=None)
    return kept if whole is None or whole in kept else [*kept[:-1], whole]


def _words(said: str) -> set[str]:
    """English words without their plural, and pairs of Chinese characters."""
    found = set()
    for word in re.findall(rf"[a-z0-9]+|[{_CJK}]+", re.sub(r"([a-z])([A-Z])", r"\1 \2", said).lower()):
        if re.match(rf"[{_CJK}]", word):
            found |= {word[at : at + 2] for at in range(max(1, len(word) - 1))}
        else:
            found.add(word[:-1] if len(word) > 3 and word.endswith("s") and not word.endswith("ss") else word)
    return found


def _text(value: Any) -> str:
    return json.dumps(value) if isinstance(value, bool) else str(value)


def _segment(name: str, value: Any) -> str:
    said = ",".join(map(str, value)) if isinstance(value, list) else _text(value)
    # A path of dots or with an empty part would be the address of something else.
    if any(part.strip() in ("", ".", "..") for part in said.split(",")):
        raise Refused(f"{name} is no id: {said!r}.")
    return quote(said, safe=",")


def _check(value: Any, schema: Any, defs: dict, called: str) -> None:
    checker = Draft202012Validator({**({"allOf": [schema]} if "$ref" in schema else schema), "$defs": defs})
    wrong = []
    for error in checker.iter_errors(value):
        error = best_match([error]) or error
        where = ".".join([called, *map(str, error.absolute_path)])
        wrong.append(f"{where}: {error.message if len(error.message) <= 300 else error.message[:300] + '…'}")
        if len(wrong) == 5:
            break
    if wrong:
        raise Refused("It does not fit the document. " + "; ".join(wrong))


def _undocumented(value: Any, schema: Any, schemas: Mapping[str, Any], at: str = "") -> Iterable[str]:
    """Fields no document names: a service passes over them, and the user would be told they were set."""
    while isinstance(schema, dict) and "$ref" in schema:
        schema = schemas[schema["$ref"].removeprefix("#/$defs/")]
    if not isinstance(schema, dict):
        return
    if isinstance(value, list):
        for number, one in enumerate(value):
            yield from _undocumented(one, schema.get("items"), schemas, f"{at}[{number}]")
    elif isinstance(value, dict) and (known := schema.get("properties")) and not (
        schema.get("additionalProperties") or any(key in schema for key in ("allOf", "anyOf", "oneOf", "patternProperties"))
    ):
        for name, one in value.items():
            where = f"{at}.{name}".lstrip(".")
            if name not in known:
                yield where
            else:
                yield from _undocumented(one, known[name], schemas, where)


CORE = load(
    Path(__file__).with_name("api_catalog.json"),
    {
        "/api/bkn-backend": lambda: config.BKN_BACKEND_BASE, "/api/vega-backend": lambda: config.VEGA_BACKEND_BASE,
        "/api/mf-model-manager": lambda: config.MF_MODEL_MANAGER_PUBLIC_BASE, "/api/notify": lambda: config.BKN_NOTIFY_URL,
        "/api/safe": lambda: config.BKN_SAFE_BASE, "/api/bkn-agent": lambda: f"http://127.0.0.1:{config.PORT}",
    },
)
