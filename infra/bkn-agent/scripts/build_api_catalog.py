#!/usr/bin/env python
"""Build the catalogue of platform APIs the assistant can call, from the OpenAPI documents.

Run from infra/bkn-agent with ``python scripts/build_api_catalog.py``. The selection,
app/assistant/api_operations.yaml, names the documents and every operation that writes; a
GET of these documents comes along on its own. After a change of the documents or the
selection run it again and commit app/assistant/api_catalog.json, or
test_assistant_api.py fails. The paid distribution builds its own the same way.
"""
import argparse
import json
import re
from pathlib import Path
from typing import Any

import yaml

HERE = Path(__file__).resolve()
SELECTION = HERE.parents[1] / "app" / "assistant" / "api_operations.yaml"
CATALOG = HERE.parents[1] / "app" / "assistant" / "api_catalog.json"
DOCS = HERE.parents[3]

_METHODS = ("get", "post", "put", "patch", "delete")
_OVERRIDE = "x-http-method-override"
# What the assistant never sets itself: who is calling, in which language, and what a change
# is based on, which app.assistant.api_tools reads.
_SET_ELSEWHERE = {
    "accept-language", "authorization", "x-account-id", "x-account-type", "x-time-zone", "if-match", "idempotency-key",
    "expected_draft_revision", _OVERRIDE,
}
# In-cluster routes: they trust their caller, so no user's request goes there.
_INTERNAL = re.compile(r"/in/v\d|/internal")
# Says nothing about which values are right.
_NOISE = {"example", "examples", "xml", "discriminator", "externalDocs", "deprecated", "readOnly", "writeOnly", "title"}
_ABOUT_CHARS = 700
_FIELD_CHARS = 240
_EXAMPLE_CHARS = 1800
# How many ways an operation is spoken of, besides its name.
_PHRASES = 3


class Wrong(Exception):
    pass


def _short(said: Any, limit: int) -> str:
    said = " ".join(str(said or "").split())
    return said if len(said) <= limit else said[: limit - 1] + "…"


class _Documents:
    """The documents, read once, and the schemas they share."""

    def __init__(self) -> None:
        self._read: dict[Path, dict] = {}
        self.schemas: dict[str, Any] = {}

    def load(self, path: Path) -> dict:
        path = path.resolve()
        if path not in self._read:
            self._read[path] = yaml.safe_load(path.read_text(encoding="utf-8"))
        return self._read[path]

    def follow(self, node: Any, path: Path) -> tuple[Any, Path]:
        while isinstance(node, dict) and "$ref" in node:
            node, path, _ = self._target(node["$ref"], path)
        return node, path

    def _target(self, ref: str, path: Path) -> tuple[Any, Path, str]:
        file, _, pointer = ref.partition("#")
        path = (path.parent / file).resolve() if file else path
        node: Any = self.load(path)
        for key in pointer.strip("/").split("/"):
            key = key.replace("~1", "/").replace("~0", "~")
            node = node[int(key)] if isinstance(node, list) else node[key]
        return node, path, f"{path.stem.removesuffix('.openapi')}.{pointer.rsplit('/', 1)[-1]}"

    def schema(self, node: Any, path: Path) -> Any:
        """A schema as JSON Schema, with what it refers to under self.schemas."""
        if isinstance(node, list):
            return [self.schema(one, path) for one in node]
        if not isinstance(node, dict):
            return node
        if "$ref" in node:
            target, where, name = self._target(node["$ref"], path)
            if name not in self.schemas:
                self.schemas[name] = {}  # It may refer to itself.
                self.schemas[name] = self.schema(target, where)
            return {"$ref": f"#/$defs/{name}"}
        made: dict[str, Any] = {}
        for key, value in node.items():
            if key in _NOISE or key.startswith("x-"):
                continue
            if key == "description":
                made[key] = _short(value, _FIELD_CHARS)
            elif key == "properties":
                # What a service only gives back is not to be sent.
                made[key] = {
                    name: self.schema(one, path) for name, one in value.items()
                    if not self.follow(one, path)[0].get("readOnly")
                }
            elif key in ("enum", "required", "default", "const"):
                made[key] = value
            elif key == "pattern":
                try:
                    re.compile(value)
                    made[key] = value
                except re.error:
                    pass
            else:
                made[key] = self.schema(value, path)
        # OpenAPI 3.0 writes these its own way.
        if made.pop("nullable", False):
            if isinstance(made.get("type"), str):
                made["type"] = [made["type"], "null"]
                if "enum" in made and None not in made["enum"]:
                    made["enum"] = [*made["enum"], None]
            elif made:
                made = {"anyOf": [made, {"type": "null"}]}
        for exclusive, bound in (("exclusiveMinimum", "minimum"), ("exclusiveMaximum", "maximum")):
            if made.get(exclusive) is True:
                made[exclusive] = made.pop(bound)
            elif made.get(exclusive) is False:
                del made[exclusive]
        if "required" in made and "properties" in made:
            made["required"] = [name for name in made["required"] if name in made["properties"] or name not in node["properties"]]
        return made


def _base(document: dict) -> str:
    url = ((document.get("servers") or [{}])[0].get("url") or "").rstrip("/")
    return re.sub(r"^https?://[^/]+", "", url)


def _example(media: dict, documents: _Documents, path: Path, pick: str | None) -> Any:
    named = {name: documents.follow(one, path)[0].get("value") for name, one in (media.get("examples") or {}).items()}
    schema = documents.follow(media.get("schema"), path)[0] or {}
    tried = [named.get(pick)] if pick else [media.get("example"), *named.values(), schema.get("example")]
    for one in tried:
        if one is not None and len(json.dumps(one, ensure_ascii=False)) <= _EXAMPLE_CHARS:
            return one
    return None


def _operation(documents: _Documents, path: Path, route: str, method: str, item: dict, chosen: dict) -> dict | None:
    """One entry of the catalogue; None for a GET whose answer is no JSON."""
    said = item[method]
    writes = "title" in chosen
    params = {}
    for one in [*(item.get("parameters") or []), *(said.get("parameters") or [])]:
        one, where = documents.follow(one, path)
        params[(one["in"], one["name"])] = (one, where)
    kept, headers = [], {}
    for (where_, name), (one, where) in params.items():
        if where_ == "header" and name.lower() == _OVERRIDE:
            headers[name] = method.upper() if writes else "GET"
        if where_ == "cookie" or where_ != "path" and name.lower() in _SET_ELSEWHERE or name in chosen.get("without", ()):
            continue
        schema = documents.schema(one.get("schema") or {}, where)
        if about := _short(one.get("description"), _FIELD_CHARS):
            schema = {**({"allOf": [schema]} if "$ref" in schema else schema), "description": about}
        kept.append({"name": name, "in": where_, **({"required": True} if one.get("required") else {}), "schema": schema})
    entry: dict[str, Any] = {
        "summary": _short(said.get("summary") or said.get("description") or said.get("operationId"), 160),
        **({"about": _short(said["description"], _ABOUT_CHARS)} if said.get("summary") and said.get("description") else {}),
        **({"title": chosen["title"]} if writes else {}),
        **({"params": kept} if kept else {}), **({"headers": headers} if headers else {}),
        **{key: chosen[key] for key in ("names", "partial", "set", "whole", "seconds", "of", "tells", "warns") if key in chosen},
    }
    if note := chosen.get("note"):
        entry["about"] = f"{entry.get('about', '')} {note}".strip()
    body, where = documents.follow(said.get("requestBody"), path)
    if body and chosen.get("takes") != []:
        media = (body.get("content") or {}).get("application/json")
        if media is None:
            raise Wrong(f"{method.upper()} {route} takes no JSON")
        schema = chosen.get("body") and {"$ref": f"#/components/schemas/{chosen['body']}"} or media.get("schema") or {}
        entry["body"] = documents.schema(schema, where)
        if takes := chosen.get("takes"):
            whole = documents.schemas[entry["body"]["$ref"].removeprefix("#/$defs/")] if "$ref" in entry["body"] else entry["body"]
            if set(whole.get("required", [])) - set(takes):
                raise Wrong(f"{method.upper()} {route} needs more than it takes")
            entry["body"] = {**whole, "properties": {name: whole["properties"][name] for name in takes}}
        if body.get("required"):
            entry["body_required"] = True
        if (example := _example(media, documents, where, chosen.get("example"))) is not None:
            entry["example"] = example
    answers = said.get("responses") or {}
    good, _ = documents.follow(next((answers[code] for code in answers if str(code).startswith("2")), {}), path)
    if method == "get" and good.get("content") and "application/json" not in good["content"]:
        return None
    return entry


def build(selection: dict, root: Path) -> dict:
    """{"operations": {"GET /api/...": entry}, "schemas": {...}} in a fixed order, and what the
    selection leaves to the user and calls fields."""
    documents = _Documents()
    chosen = {
        **{name: {"title": {"zh": one[0], "en": one[1]}, **(one[2] if len(one) > 2 else {})} for name, one in selection["writes"].items()},
        **{(name if isinstance(name, str) else next(iter(name))): ({} if isinstance(name, str) else next(iter(name.values()))) for name in selection.get("reads") or []},
    }
    left_out = [re.compile(one) for one in selection.get("left_out") or []]
    operations: dict[str, dict] = {}
    for name in selection["documents"]:
        path = (root / name).resolve()
        document = documents.load(path)
        base = _base(document)
        for route, item in document["paths"].items():
            item, where = documents.follow(item, path)
            route = route if route.startswith("/api/") else base + route
            if _INTERNAL.search(route):
                continue
            for method in _METHODS:
                key = f"{method.upper()} {route}"
                if method not in item or key not in chosen and (method != "get" or any(one.search(route) for one in left_out)):
                    continue
                if entry := _operation(documents, where, route, method, item, chosen.get(key, {})):
                    operations[key] = entry
    if missing := {*chosen, *selection["called"]} - set(operations):
        raise Wrong("Not in the documents: " + ", ".join(sorted(missing)))
    called = selection["called"]
    if missing := [key for key, entry in operations.items() if len(called.get(key, [])) < _PHRASES + ("title" not in entry)]:
        raise Wrong("Say under `called` of the selection how users speak of: " + ", ".join(missing))
    for key, entry in operations.items():
        entry["also"] = called[key] if "title" in entry else called[key][1:]
        if "title" not in entry:
            entry["name"] = called[key][0]
    looked_up = {
        f"GET {where.split('?')[0]}" for one in operations.values()
        for where in (*one.get("names", {}).values(), *([one["of"]] if "of" in one else []))
    }
    if missing := {_unnamed(one) for one in looked_up} - {_unnamed(one) for one in operations}:
        raise Wrong("Nothing to look names up with: " + ", ".join(sorted(missing)))
    return {
        "operations": dict(sorted(operations.items())), "schemas": _used(operations, documents.schemas),
        "theirs": selection["theirs"], "words": selection["words"],
    }


def _unnamed(key: str) -> str:
    return re.sub(r"{[^}]*}", "{}", key)


def _used(operations: dict, schemas: dict) -> dict:
    found: dict[str, Any] = {}
    waiting = list(operations.values())
    while waiting:
        for name in re.findall(r'"#/\$defs/([^"]+)"', json.dumps(waiting.pop(), ensure_ascii=False)):
            if name not in found:
                found[name] = schemas[name]
                waiting.append(schemas[name])
    return dict(sorted(found.items()))


def written(catalog: dict) -> str:
    """One operation or schema a line, so that a change of one shows as one."""
    parts = [
        f'"{part}": {{\n' + ",\n".join(
            f"{json.dumps(name)}: {json.dumps(one, ensure_ascii=False, separators=(',', ':'))}" for name, one in catalog[part].items()
        ) + "\n}"
        for part in ("operations", "schemas", "words")
    ]
    theirs = ",\n".join(json.dumps(one, ensure_ascii=False) for one in catalog["theirs"])
    return "{\n" + ",\n".join([*parts, f'"theirs": [\n{theirs}\n]']) + "\n}\n"


def wordless(catalog: dict, words: dict) -> list[str]:
    """The fields of the first two levels of what is written that have no Chinese name: a card
    shows them by their own."""
    missing: set[str] = set()

    def walk(schema: Any, deep: int) -> None:
        if not isinstance(schema, dict):
            return
        if "$ref" in schema:
            return walk(catalog["schemas"][schema["$ref"].removeprefix("#/$defs/")], deep)
        for one in [schema.get("items"), *(one for key in ("allOf", "anyOf", "oneOf") for one in schema.get(key, []))]:
            walk(one, deep)
        for name, one in (schema.get("properties") or {}).items():
            field(name, one, deep)

    def field(name: str, schema: dict, deep: int) -> None:
        if name not in words["fields"]:
            missing.add(name)
        if deep < 2:
            walk(schema, deep + 1)

    for one in catalog["operations"].values():
        if "title" in one:
            walk(one.get("body"), 0 if len((one.get("body") or {}).get("properties", {})) == 1 else 1)
            for param in one.get("params", []):
                if param["in"] != "path":
                    field(param["name"], param["schema"], 2)
    return sorted(missing)


def main() -> None:
    args = argparse.ArgumentParser(description=__doc__)
    args.add_argument("--selection", type=Path, default=SELECTION)
    args.add_argument("--catalog", type=Path, default=CATALOG)
    args.add_argument("--root", type=Path, default=DOCS, help="what the documents of the selection are named from")
    asked = args.parse_args()
    catalog = build(yaml.safe_load(asked.selection.read_text(encoding="utf-8")), asked.root)
    asked.catalog.write_text(written(catalog), encoding="utf-8")
    print(f"wrote {asked.catalog}: {len(catalog['operations'])} operations, {len(catalog['schemas'])} schemas")
    shared = yaml.safe_load(SELECTION.read_text(encoding="utf-8"))["words"]
    if left := wordless(catalog, {"fields": shared["fields"] | catalog["words"]["fields"]}):
        print("no name in words.fields of the selection:", ", ".join(left))


if __name__ == "__main__":
    main()
