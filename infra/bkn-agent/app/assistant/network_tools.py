# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Tools on a knowledge network and the tables behind it, without sending an Agent out:
what it holds, one read-only query, a table's columns and first rows, new properties and
relations, and changes to what there is. The services answer on their public routes with the user's own credential,
so they check their rights."""

import asyncio
import json
import re
from dataclasses import dataclass
from typing import Any, Literal
from urllib.parse import quote

from langchain_core.tools import StructuredTool, ToolException
from pydantic import BaseModel, Field

from app.assistant import memory, registry, tasks
from app.assistant.common import account_of, came_across, rests_on, text, tool
from app.assistant.i18n import tr
from app.assistant.pages import link_to
from app.config import config
from app.core import builtin_tools
from app.core.autonomy import ApprovalCard, ResourceKey, ToolPolicy

# About 3,000 and 1,300 tokens.
_MODEL_CHARS = 8000
_ROWS_CHARS = 4000
# Of a property, as bkn-backend takes it.
_NAME = r"^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$"


class _Read(BaseModel):
    kn_id: str | None = Field(None, description="The network on screen when left out.")
    object_types: list[str] = Field(
        default_factory=list, max_length=20,
        description="Only these, by name, in full: for a network too large to read at once.",
    )
    check: bool = Field(False, description="Also look for parameters of actions and logic properties that would not work.")
    draft: bool = Field(
        False, description="The draft of a network that keeps versions, with what is not published yet. Its pages show the draft."
    )


class _Query(BaseModel):
    cypher: str = Field(
        max_length=4000,
        description="Read-only Cypher. Labels are object types, relationship types are relations, all named as "
        "read_network shows them, in backticks when not a plain word: "
        "MATCH (o:Order)-[:placed_by]->(c:Customer) RETURN c.name, count(o) AS n ORDER BY n DESC LIMIT 10. "
        "MATCH leaves out what has none of the other side; OPTIONAL MATCH with exactly one relation keeps it: "
        "MATCH (c:Customer) OPTIONAL MATCH (o:Order)-[:placed_by]->(c) RETURN c.name, count(o) AS n. "
        "No function cuts a date: for months read its min and max first, then group by a CASE with both ends of each: "
        "CASE WHEN o.day >= '2026-01-01' AND o.day < '2026-02-01' THEN '2026-01' ELSE 'other' END AS month.",
    )
    kn_id: str | None = Field(None, description="The network on screen when left out.")


class _Table(BaseModel):
    object_type: str | None = Field(
        None, description="An object type, by name: the table behind it, and which columns it has no property for."
    )
    resource_id: str | None = Field(None, description="Or a table, from find_task_targets.")
    kn_id: str | None = Field(None, description="The network on screen when left out.")


class _Property(BaseModel):
    column: str = Field(description="The column it reads, as read_table names it.")
    name: str = Field(pattern=_NAME, description="In English, at most 40 characters.")
    display_name: str = Field(min_length=1, max_length=40, description="What users call it, in their language.")
    comment: str = Field("", max_length=1000, description="What it means, when the name does not say it all.")


class _Pair(BaseModel):
    source: str = Field(description="A property of the source object type.")
    target: str = Field(description="The property of the target object type with the same value.")


class _Relation(BaseModel):
    name: str = Field(
        min_length=1, max_length=128,
        description="That of a relation there is changes what it joins on.",
    )
    source: str = Field(description="The object type it goes from, by name.")
    target: str = Field(description="The object type it goes to, by name.")
    matched_by: list[_Pair] = Field(
        min_length=1, max_length=5, description="Which properties hold the same value on both sides."
    )
    comment: str = Field("", max_length=1000, description="What it means, when the name does not say it all.")
    kn_id: str | None = Field(None, description="The network on screen when left out.")


class _AddProperties(BaseModel):
    object_type: str = Field(description="By name.")
    properties: list[_Property] = Field(min_length=1, max_length=50)
    kn_id: str | None = Field(None, description="The network on screen when left out.")


class _Edit(BaseModel):
    action: Literal["change", "delete", "create"] = Field(description="create is for a concept_group only.")
    kind: Literal["network", "object_type", "property", "relation", "concept_group"]
    name: str = Field(description="What it is called now.")
    object_type: str = Field("", description="Which one the property is of, or the relation starts at.")
    new_name: str = Field("", description="Of a property, the display name.")
    comment: str | None = None
    add: list[str] = Field([], description="Object types to put into the group.")
    remove: list[str] = []


class _ChangeNetwork(BaseModel):
    edits: list[_Edit] = Field(min_length=1, max_length=50, description="All of them, for one confirmation.")
    kn_id: str | None = Field(None, description="The network on screen when left out.")


def _network(run: builtin_tools.Run, kn_id: str | None) -> str:
    if not (kn_id := kn_id or run.context.kn_id):
        raise ToolException("Say which knowledge network; find_task_targets finds one by name.")
    rests_on(run, kn_id)
    return kn_id


async def _call(run: builtin_tools.Run, method: str, url: str, **options: Any) -> Any:
    try:
        return await registry.TaskContext.of_request(account_of(run)).call(method, url, **options)
    except registry.CallFailed as exc:
        # What is wrong with a query is said in the details: enough to write it again.
        raise ToolException(f"{tasks.refusal(exc)} {exc.more}".strip()) from None
    except registry.CallTimeout as exc:
        raise ToolException(tasks.refusal(exc)) from None


async def _ask(run: builtin_tools.Run, path: str, kn_id: str | None, **body) -> dict:
    base = re.sub(r"/mcp(-compact)?/?$", "", config.CONTEXT_LOADER_MCP_URL)
    return await _call(
        run, "POST", f"{base}/kn/{path}", params={"response_format": "json"}, json={"kn_id": _network(run, kn_id), **body}
    )


def _networks(kn_id: str, path: str = "") -> str:
    return f"{config.BKN_BACKEND_BASE}/knowledge-networks/{quote(kn_id, safe='')}/{path}".rstrip("/")


async def _object_type(run: builtin_tools.Run, kn_id: str, name: str, branch: dict) -> dict:
    found = await _call(
        run, "GET", _networks(kn_id, "object-types"), params={"name_pattern": name, "limit": 50, **branch}
    )
    same = [one for one in found["entries"] if name in (one["name"], one["id"])]
    if len(same) != 1:
        near = ", ".join(one["name"] for one in found["entries"][:10]) or "none"
        raise ToolException(f"There is no object type of exactly the name {name}. Like it: {near}.")
    path = f"object-types/{quote(same[0]['id'], safe='')}"
    return (await _call(run, "GET", _networks(kn_id, path), params=branch))["entries"][0]


async def draft_of(run: builtin_tools.Run, kn_id: str) -> dict | None:
    """The draft of a network that keeps versions: a change goes there."""
    found = await _call(run, "GET", _networks(kn_id, "versioning"))
    return (found.get("draft") or {}) if found.get("enabled") else None


async def versioned(run: builtin_tools.Run, kn_id: str) -> bool:
    return await draft_of(run, kn_id) is not None


async def _table(run: builtin_tools.Run, resource_id: str) -> dict:
    return (await _call(run, "GET", f"{config.VEGA_BACKEND_BASE}/resources/{quote(resource_id, safe='')}"))["entries"][0]


async def _version(run: builtin_tools.Run, kn_id: str) -> dict:
    """Which version the answers come from, for a network whose page may show a draft with more in it."""
    try:
        found = await _call(run, "GET", _networks(kn_id, "versioning"))
    except ToolException:
        return {}
    if not found.get("enabled") or not (number := found.get("running_version")):
        return {}
    said = f"v{number}, the published one"
    if (found.get("draft") or {}).get("has_changes"):
        said += (
            "; the draft has changes that are not in here, and a page may show the draft: read it with draft=true. To list "
            "the changes, open kn.versions and run its page action show_draft_changes"
        )
    return {"version": said}


async def _draft_detail(run: builtin_tools.Run, kn_id: str, object_types: list[str]) -> dict:
    """The draft in the form of get_kn_detail, which reads only what is published."""
    whole = await _call(run, "GET", _networks(kn_id), params={"branch": "draft", "mode": "export", "detail_level": "full"})
    kinds = [one for one in whole.get("object_types") or [] if not object_types or one["name"] in object_types]
    names = {one["name"] for one in kinds}
    ends = [
        (one["name"], one["source_object_type"]["name"], one["target_object_type"]["name"])
        for one in whole.get("relation_types") or []
    ]
    return {
        **{key: whole.get(key) for key in ("name", "comment", "concept_groups")},
        "not_found": [name for name in object_types if name not in names],
        "object_types": [
            {
                "id": one["id"], "name": one["name"],
                "properties": ", ".join(
                    f"{own['name']}{'*' if own['name'] in (one.get('primary_keys') or []) else ''}"
                    f":{own.get('type')} {own.get('display_name') or ''}".rstrip()
                    for own in one.get("data_properties") or []
                ),
                "logic_property_names": [own["name"] for own in one.get("logic_properties") or []],
            }
            for one in kinds
        ],
        "relation_types": [f"{source}-[{name}]->{target}" for name, source, target in ends if {source, target} & names],
    }


def _resource_of(object_type: dict) -> str:
    source = object_type.get("data_source") or {}
    if source.get("type") != "resource" or not source.get("id"):
        raise ToolException(f"{object_type['name']} has no table behind it.")
    return source["id"]


@dataclass
class _Addition:
    """New properties, checked against the object type and its table."""

    kn_id: str
    object_type: dict
    entries: list[dict]
    # The network keeps versions: the change goes into its draft.
    draft: bool


async def _addition(run: builtin_tools.Run, args: dict) -> _Addition:
    asked = _AddProperties.model_validate(args)
    kn_id = _network(run, asked.kn_id)
    draft = await versioned(run, kn_id)
    object_type = await _object_type(run, kn_id, asked.object_type, {"branch": "draft"} if draft else {})
    table = await _table(run, _resource_of(object_type))
    columns = {one["name"]: one for one in table.get("schema_definition") or []}
    taken = {one["name"] for one in object_type.get("data_properties") or []}
    names = [one.name for one in asked.properties]
    if missing := [one.column for one in asked.properties if one.column not in columns]:
        raise ToolException(f"The table {table['name']} has no column {', '.join(missing)}; read_table shows them.")
    if twice := [name for name in names if name in taken or names.count(name) > 1]:
        raise ToolException(f"{object_type['name']} would have these names twice: {', '.join(sorted(set(twice)))}.")
    return _Addition(kn_id, object_type, [
        {
            "name": one.name, "display_name": one.display_name, "comment": one.comment,
            "type": columns[one.column]["type"], "mapped_field": {"name": one.column},
        }
        for one in asked.properties
    ], draft)


@dataclass
class _Link:
    """A relation as it is to be, checked against the object types on both sides."""

    kn_id: str
    # The relation of this name, which is changed; None makes a new one.
    old: dict | None
    entry: dict
    ends: tuple[dict, dict]
    draft: bool


async def _link(run: builtin_tools.Run, args: dict) -> _Link:
    asked = _Relation.model_validate(args)
    kn_id = _network(run, asked.kn_id)
    draft = await versioned(run, kn_id)
    branch = {"branch": "draft"} if draft else {}
    found = await _call(
        run, "GET", _networks(kn_id, "relation-types"), params={"name_pattern": asked.name, "limit": 50, **branch}
    )
    source, target = [await _object_type(run, kn_id, name, branch) for name in (asked.source, asked.target)]
    for end, names in ((source, [p.source for p in asked.matched_by]), (target, [p.target for p in asked.matched_by])):
        known = {one["name"] for one in end.get("data_properties") or []}
        if missing := [name for name in names if name not in known]:
            raise ToolException(f"{end['name']} has no property {', '.join(missing)}; read_network shows them.")
    # Relations between other object types can have the same name.
    same = [
        one for one in found["entries"]
        if (one["name"], one["source_object_type_id"], one["target_object_type_id"]) == (asked.name, source["id"], target["id"])
    ]
    if len(same) > 1:
        raise ToolException("Several relations have this name; the user changes the one they mean on its page.")
    old = None
    if same:
        path = f"relation-types/{quote(same[0]['id'], safe='')}"
        old = (await _call(run, "GET", _networks(kn_id, path), params=branch))["entries"][0]
        if old["type"] != "direct":
            raise ToolException("This relation goes through another table; the user changes it on its page, kn.relation-type.")
    kept = {key: old[key] for key in ("tags", "comment", "icon", "color") if old.get(key)} if old else {}
    entry = {
        **kept, "name": asked.name, "type": "direct",
        "source_object_type_id": source["id"], "target_object_type_id": target["id"],
        "mapping_rules": [
            {"source_property": {"name": pair.source}, "target_property": {"name": pair.target}} for pair in asked.matched_by
        ],
        **({"comment": asked.comment} if asked.comment else {}),
    }
    return _Link(kn_id, old, entry, (source, target), draft)


@dataclass
class _Write:
    """One call of a change: on which definition, and what the card and the answer say of it."""

    said: str
    method: str
    type: str
    # The definition; a group that is still to be made has no id yet.
    thing: dict
    body: dict | None = None
    # Below the definition: the members of a concept group.
    below: str = ""

    def path(self) -> str:
        if self.type == "knowledge_network":
            return ""
        return f"{_PATHS[self.type]}/{quote(self.thing['id'], safe='')}".rstrip("/")


_PATHS = {"object_type": "object-types", "relation_type": "relation-types", "concept_group": "concept-groups"}
_COMMON = ("name", "comment", "tags", "icon", "color")
# What an update takes; the rest of what is read is worked out while reading.
_KEPT = {
    "knowledge_network": _COMMON,
    "concept_group": _COMMON,
    "relation_type": (*_COMMON, "type", "source_object_type_id", "target_object_type_id", "mapping_rules"),
    "object_type": (
        *_COMMON, "concept_groups", "data_source", "data_properties", "logic_properties", "primary_keys", "display_key",
        "incremental_key",
    ),
}
_WORKED_OUT = ("condition_operations", "index_features", "filterable", "mapped_field_missing")


def _body(type: str, thing: dict) -> dict:
    body = {key: thing[key] for key in _KEPT[type] if thing.get(key) is not None}
    if type == "object_type":
        body["data_properties"] = [
            {key: value for key, value in one.items() if key not in _WORKED_OUT} for one in thing.get("data_properties") or []
        ]
        body["concept_groups"] = [{"id": one["id"], "name": one["name"]} for one in thing.get("concept_groups") or []]
    return body


def _joins_on(relation: dict, kind_id: str, name: str) -> bool:
    """Whether a relation joins on this property of this object type."""
    rules = relation.get("mapping_rules") or []
    first, last = (rules, rules) if isinstance(rules, list) else (
        rules.get("source_mapping_rules") or [], rules.get("target_mapping_rules") or []
    )
    return any(
        relation[f"{end}_object_type_id"] == kind_id and any(one[f"{end}_property"]["name"] == name for one in pairs)
        for end, pairs in (("source", first), ("target", last))
    )


def _in_one_line(value: str, most: int | None = None) -> str:
    """Every line of a card is one change, so the text in it has no line breaks."""
    value = " ".join(value.split())
    return value if most is None or len(value) <= most else value[:most - 1] + "…"


def _renamed(thing: dict, edit: _Edit, called: str, key: str = "name") -> list[str]:
    """Put the new name and description into the definition; what that is, for the card."""
    said = []
    if edit.new_name:
        said.append(text(*tr("Rename {called} to {new_name}", called=called, new_name=edit.new_name)))
        thing[key] = edit.new_name
    if edit.comment is not None:
        old, new = _in_one_line(thing.get("comment") or "", 200), _in_one_line(edit.comment)
        said.append(text(*tr("Describe {called} as: {new}", called=called, new=new or tr("(nothing)"))))
        if old:
            said[-1] += text(*tr(" (now: {old})", old=old))
        thing["comment"] = edit.comment
    return said


class _Changes:
    """What a user asked to change, checked against the network and put into the order of the calls."""

    def __init__(self, run: builtin_tools.Run, kn_id: str, draft: bool):
        self.kn_id, self.draft, self.at_once = kn_id, draft, False
        self.branch = {"branch": "draft"} if draft else {}
        self.writes: list[_Write] = []
        # What the card says besides, and what the network looked like for it.
        self.notes: list[str] = []
        self.state: dict[str, Any] = {}
        self._run = run
        self._lists: dict[tuple, list[dict]] = {}
        self._kinds: dict[str, dict] = {}
        # By type and id: each definition with its changes in it, what they are, and what goes.
        self._changed: dict[tuple[str, str], tuple[dict, list[str]]] = {}
        self._gone: dict[tuple[str, str], _Write] = {}
        self._grouped: list[_Write] = []

    @classmethod
    async def of(cls, run: builtin_tools.Run, args: dict) -> "_Changes":
        asked = _ChangeNetwork.model_validate(args)
        kn_id = _network(run, asked.kn_id)
        new = cls(run, kn_id, await versioned(run, kn_id))
        for edit in asked.edits:
            if (edit.action == "create" or edit.add or edit.remove) and edit.kind != "concept_group":
                raise ToolException("Only a concept group is made or gets object types with this tool.")
            if edit.action == "change" and not (edit.new_name or edit.comment is not None or edit.add or edit.remove):
                raise ToolException(f"Say what to change about {edit.name}.")
            if edit.kind == "network" and edit.action == "delete" and len(asked.edits) > 1:
                raise ToolException("Deleting the network leaves nothing else to change; ask for that alone.")
            await getattr(new, f"_{edit.kind}")(edit)
        new._put_in_order(asked.edits)
        return new

    async def _rows(self, path: str, **where: Any) -> list[dict]:
        key = (path, *where.items())
        if key not in self._lists:
            found = await _call(
                self._run, "GET", _networks(self.kn_id, path), params={"limit": -1, **self.branch, **where}
            )
            self._lists[key] = found.get("entries") or []
        return self._lists[key]

    async def _kind(self, name: str) -> dict:
        if not name:
            raise ToolException("Say in object_type which one the property is of.")
        if name not in self._kinds:
            kind = await _object_type(self._run, self.kn_id, name, self.branch)
            self._kinds[name] = self._kinds.setdefault(kind["id"], kind)
        return self._kinds[name]

    async def _named(self, type: str, name: str, start: str = "") -> dict:
        same = [
            one for one in await self._rows(_PATHS[type], name_pattern=name)
            if name in (one["name"], one["id"])
            and (not start or start in (one["source_object_type_id"], one["source_object_type"]["name"]))
        ]
        if len(same) > 1:
            starts = ", ".join(one["source_object_type"]["name"] for one in same)
            raise ToolException(f"{len(same)} relations have the name {name}; say in object_type where it starts: {starts}.")
        if not same:
            raise ToolException(f"There is nothing of exactly the name {name}; read_network shows the names.")
        return self._changed.get((type, same[0]["id"]), same)[0]

    def _seen(self, thing: dict) -> None:
        self.state[thing["id"]] = thing.get("revision") or thing.get("update_time")

    def _change(self, type: str, thing: dict, said: list[str]) -> None:
        self._seen(thing)
        self._changed.setdefault((type, thing["id"]), (thing, []))[1].extend(said)

    def _delete(self, type: str, thing: dict, called: tuple[str, str]) -> None:
        self._seen(thing)
        self._gone.setdefault(
            (type, thing["id"]), _Write(text(*tr("Delete {called}", called=called)), "DELETE", type, thing)
        )

    async def _network(self, edit: _Edit) -> None:
        if ("knowledge_network", self.kn_id) in self._changed:
            network = self._changed["knowledge_network", self.kn_id][0]
        else:
            network = await _call(
                self._run, "GET", _networks(self.kn_id), params={"include_statistics": "true", **self.branch}
            )
        called = tr("the knowledge network {name}", name=network["name"])
        if edit.action == "change":
            self._change("knowledge_network", network, _renamed(network, edit, text(*called)))
            return
        self._delete("knowledge_network", network, called)
        holds = network.get("statistics") or {}
        kinds, links = holds.get("object_types_total", 0), holds.get("relation_types_total", 0)
        self.notes += [
            text(*tr(
                "Its {kinds} object types, its {links} relations, its draft and its versions go with it.",
                kinds=kinds, links=links,
            )),
            text(*tr("This cannot be undone.")),
        ]

    async def _object_type(self, edit: _Edit) -> None:
        kind = await self._kind(edit.name)
        called = tr("the object type {name}", name=edit.name)
        if edit.action == "change":
            self._change("object_type", kind, _renamed(kind, edit, text(*called)))
            return
        self._delete("object_type", kind, called)
        for link in await self._rows("relation-types", bound_object_type_id=kind["id"]):
            self._delete("relation_type", link, tr("the relation {name} on it", name=link["name"]))
        try:
            used = [one["name"] for one in await self._rows("action-types", object_type_id=kind["id"])]
        except ToolException:
            return  # The community edition has none.
        if used:
            self.notes.append(text(*tr("These action types are on {name}: {used}.", name=edit.name, used=used[:10])))

    async def _property(self, edit: _Edit) -> None:
        kind = await self._kind(edit.object_type)
        found = [
            (part, one) for part in ("data_properties", "logic_properties") for one in kind.get(part) or []
            if edit.name in (one["name"], one.get("display_name"))
        ]
        if len(found) != 1:
            raise ToolException(f"{edit.object_type} has no property of exactly the name {edit.name}; read_network shows them.")
        [(part, one)] = found
        called = text(*tr("the property {name} of {object_type}", name=edit.name, object_type=edit.object_type))
        if edit.action == "change":
            self._change("object_type", kind, _renamed(one, edit, called, "display_name"))
            return
        if one["name"] in (*(kind.get("primary_keys") or []), kind.get("display_key"), kind.get("incremental_key")):
            raise ToolException(
                f"{edit.name} is a key of {edit.object_type}: another has to take its place first, on kn.object-type."
            )
        for link in await self._rows("relation-types", bound_object_type_id=kind["id"]):
            if _joins_on(link, kind["id"], one["name"]):
                raise ToolException(f"The relation {link['name']} joins on {edit.name}; change or delete that first.")
        kind[part] = [other for other in kind[part] if other is not one]
        self._change("object_type", kind, [text(*tr("Delete {called}", called=called))])

    async def _relation(self, edit: _Edit) -> None:
        link = await self._named("relation_type", edit.name, edit.object_type)
        called = tr("the relation {name}", name=edit.name)
        if edit.action == "change":
            self._change("relation_type", link, _renamed(link, edit, text(*called)))
        else:
            self._delete("relation_type", link, called)

    async def _concept_group(self, edit: _Edit) -> None:
        called = tr("the concept group {name}", name=edit.name)
        if edit.action == "create":
            group = {
                "id": "", "name": edit.name, "comment": edit.comment or "", "tags": [], "icon": "icon-dip-fenzu",
                "color": "#0e5fc5",
            }
            self._grouped.append(_Write(
                text(*tr("Create {called}", called=called)), "POST", "concept_group", group, _body("concept_group", group)
            ))
        else:
            group = await self._named("concept_group", edit.name)
        if edit.action == "delete":
            self._delete("concept_group", group, tr("{called}; its object types stay", called=called))
            return
        if edit.action == "change":
            self._change("concept_group", group, _renamed(group, edit, text(*called)))
        ids = {one["name"]: one["id"] for one in (await self._rows("object-types") if edit.add or edit.remove else [])}
        if missing := [name for name in (*edit.add, *edit.remove) if name not in ids]:
            raise ToolException(f"There is no object type of the name {', '.join(missing)}; read_network shows them.")
        if edit.add:
            self._grouped.append(_Write(
                text(*tr("Put into {called}: {names}", called=called, names=edit.add)), "POST", "concept_group", group,
                {"entries": [{"id": ids[name]} for name in edit.add]}, "/object-types",
            ))
        if edit.remove:
            self._grouped.append(_Write(
                text(*tr("Take out of {called}: {names}", called=called, names=edit.remove)), "DELETE",
                "concept_group", group, None, "/object-types/" + ",".join(quote(ids[name], safe="") for name in edit.remove),
            ))

    def _put_in_order(self, edits: list[_Edit]) -> None:
        """An object type goes only after the relations on it."""
        self.at_once = any(edit.kind == "network" for edit in edits)
        self.draft = self.draft and any(edit.kind != "network" for edit in edits)
        gone = list(self._gone.values())
        self.writes = [
            *(one for one in gone if one.type == "relation_type"),
            *(
                _Write("\n".join(said), "PUT", type, thing, _body(type, thing))
                for (type, ident), (thing, said) in self._changed.items() if said and (type, ident) not in self._gone
            ),
            *(one for one in gone if one.type != "relation_type"),
            *self._grouped,
        ]
        if any(one.type == "knowledge_network" for one in gone):
            return
        if any(
            edit.action == "delete" and edit.kind != "concept_group"
            or edit.new_name and edit.kind in ("object_type", "relation") for edit in edits
        ):
            self.notes.append(text(*tr(
                "Queries, metrics and rules that use an old name or what is deleted have to be changed as well.",
            )))
        if gone:
            self.notes.append(text(*tr("Only definitions are deleted; the data they read stays.")))
        self.notes.append(effect(self.draft, self.at_once))

    async def make(self) -> dict:
        """Make them one after the other, up to the first that fails."""
        done: list[_Write] = []
        left: dict[str, Any] = {}
        for write in self.writes:
            try:
                made = await self._send(write)
            except ToolException as exc:
                if not done:
                    raise
                failed, *rest = [one.said for one in self.writes[len(done):]]
                left = {"failed": failed, "why": str(exc), "not_done": rest}
                break
            if not write.thing["id"]:
                write.thing["id"] = made["id"]
            done.append(write)
        return {
            "done": [one.said for one in done], **left,
            "changed": list(dict.fromkeys((one.type, one.thing["id"]) for one in done)),
        }

    async def _send(self, write: _Write) -> Any:
        whole = write.type == "knowledge_network"
        headers = {}
        if self.draft and write.thing["id"] and not whole:
            # The one before may have given the definition another revision.
            now = await _call(self._run, "GET", _networks(self.kn_id, write.path()), params=self.branch)
            headers = {"extra": {"If-Match": f'"{(now.get("entries") or [now])[0]["revision"]}"'}}
        return await _call(
            self._run, write.method, _networks(self.kn_id, write.path() + write.below), json=write.body,
            params={} if whole and write.method == "DELETE" else self.branch, **headers,
        )


def _first(rows: list, chars: int) -> list:
    """The rows that fit."""
    kept, used = [], 0
    for row in rows:
        used += len(json.dumps(row, ensure_ascii=False))
        if used > chars:
            break
        kept.append(row)
    return kept


def build(run: builtin_tools.Run) -> list[StructuredTool]:
    async def read_network(
        kn_id: str | None = None, object_types: list[str] | None = None, check: bool = False, draft: bool = False
    ) -> str:
        kn_id = _network(run, kn_id)
        if draft and await versioned(run, kn_id):
            found = await _draft_detail(run, kn_id, object_types or [])
            version = {"version": "the draft; query_network reads the published one and knows nothing of what is only in here"}
        else:
            found, version = await asyncio.gather(
                _ask(
                    run, "get_kn_detail", kn_id, detail_level="compact",
                    **({"object_types": object_types} if object_types else {}),
                ),
                _version(run, kn_id),
            )
        answer = {key: found[key] for key in ("name", "comment", "not_found") if found.get(key)} | version
        if decided := await memory.decisions(account_of(run), kn_id):
            answer["decided_by_user"] = decided
            answer["note_on_decisions"] = "Suggest none of what they took back, unless they ask for it."
        if check:
            url = f"{config.BKN_BACKEND_BASE}/bkns/{quote(kn_id, safe='')}/check"
            problems = await _call(run, "GET", url)
            answer["problems"] = _first(
                [*(problems.get("misplaced_parameters") or []), *(problems.get("invalid_parameters") or [])], _ROWS_CHARS
            )
        if found.get("object_types") is not None:
            whole = answer | {
                "object_types": [
                    {key: one[key] for key in ("id", "name", "properties", "logic_property_names") if one.get(key)}
                    for one in found["object_types"]
                ],
                "relations": found.get("relation_types") or [],
            }
            if len(told := json.dumps(whole, ensure_ascii=False)) <= _MODEL_CHARS:
                for one in found["object_types"]:
                    came_across(run, one["name"], link_to("kn.object-type", kn_id=kn_id, object_type_id=one["id"]))
                return told
            names = [one["name"] for one in found["object_types"]]
        else:
            names = found.get("object_type_names") or []
        answer |= {
            "object_type_count": found.get("object_type_count") or len(names),
            "relation_count": found.get("relation_type_count") or len(found.get("relation_types") or []),
            "groups": [one["name"] for one in found.get("concept_groups") or []][:50],
            "object_type_names": [],
            "note": "Too large to show whole. Call again with the object_types that matter to see their properties and relations.",
        }
        room = _MODEL_CHARS - len(json.dumps(answer, ensure_ascii=False))
        for name in names:
            if (room := room - len(name) - 4) < 0:
                answer["note"] += " Not every name is listed."
                break
            answer["object_type_names"].append(name)
        return json.dumps(answer, ensure_ascii=False)

    async def query_network(cypher: str, kn_id: str | None = None) -> str:
        found = await _ask(run, "run_cypher", kn_id, query=cypher)
        entries = found.get("entries") or []
        answer = {"rows": _first(entries, _ROWS_CHARS)} | ({} if found.get("limited") else {"row_count": len(entries)})
        if len(answer["rows"]) < len(entries) or found.get("limited"):
            answer["note"] = "These are only the first rows. Do not count or add them up: let the query do that."
        return json.dumps(answer, ensure_ascii=False)

    async def read_table(
        object_type: str | None = None, resource_id: str | None = None, kn_id: str | None = None
    ) -> str:
        if bool(object_type) == bool(resource_id):
            raise ToolException("Give object_type or resource_id.")
        had: dict[str, str] = {}
        if object_type:
            kind = await _object_type(run, _network(run, kn_id), object_type, {})
            resource_id = _resource_of(kind)
            had = {(one.get("mapped_field") or {}).get("name"): one["name"] for one in kind.get("data_properties") or []}
        table = await _table(run, resource_id)
        columns = [
            {
                key: value for key, value in {
                    "name": one["name"], "type": one.get("type"), "comment": (one.get("description") or "")[:100],
                    "property": had.get(one["name"]),
                }.items() if value
            }
            for one in table.get("schema_definition") or []
        ]
        found = await _call(
            run, "POST", f"{config.VEGA_BACKEND_BASE}/resources/{quote(resource_id, safe='')}/data",
            json={"paging": {"limit": 5}}, extra={"x-http-method-override": "GET"},
        )
        answer = {"table": table["name"], "columns": _first(columns, _MODEL_CHARS)}
        if object_type:
            answer["columns_without_property"] = [one["name"] for one in columns if "property" not in one]
        answer["first_rows"] = _first(found.get("entries") or [], _ROWS_CHARS)
        return json.dumps(answer, ensure_ascii=False)

    async def add_properties(object_type: str, properties: list, kn_id: str | None = None) -> str:
        new = await _addition(run, {"object_type": object_type, "properties": properties, "kn_id": kn_id})
        kind = new.object_type
        path = f"object-types/{quote(kind['id'], safe='')}/data_properties/" + ",".join(one["name"] for one in new.entries)
        await _call(
            run, "PUT", _networks(new.kn_id, path), json={"entries": new.entries},
            **({"params": {"branch": "draft"}, "extra": {"If-Match": f'"{kind["revision"]}"'}} if new.draft else {}),
        )
        return json.dumps({
            "added": [one["name"] for one in new.entries], "kn_id": new.kn_id, "object_type_id": kind["id"],
            "note": "They are in the draft; the user publishes it." if new.draft else "They are in use now.",
        }, ensure_ascii=False)

    async def set_relation(
        name: str, source: str, target: str, matched_by: list, comment: str = "", kn_id: str | None = None
    ) -> str:
        new = await _link(run, {
            "name": name, "source": source, "target": target, "matched_by": matched_by, "comment": comment, "kn_id": kn_id,
        })
        branch = {"params": {"branch": "draft"}} if new.draft else {}
        if new.old:
            relation_id = new.old["id"]
            await _call(
                run, "PUT", _networks(new.kn_id, f"relation-types/{quote(relation_id, safe='')}"), json=new.entry, **branch,
                **({"extra": {"If-Match": f'"{new.old["revision"]}"'}} if new.draft else {}),
            )
        else:
            made = await _call(run, "POST", _networks(new.kn_id, "relation-types"), json={"entries": [new.entry]}, **branch)
            relation_id = made[0]["id"]
        return json.dumps({
            "done": "changed" if new.old else "created", "kn_id": new.kn_id, "relation_type_id": relation_id,
            "note": "It is in the draft; the user publishes it." if new.draft else "It is in use now.",
        }, ensure_ascii=False)

    async def change_network(edits: list, kn_id: str | None = None) -> str:
        new = await _Changes.of(run, {"edits": edits, "kn_id": kn_id})
        return json.dumps({
            "kn_id": new.kn_id, **await new.make(),
            "note": in_use(new.draft, new.at_once),
        }, ensure_ascii=False)

    return [
        tool(
            read_network, "read_network",
            "What a knowledge network is about: its object types with their properties (* marks the key), and its relations.", _Read,
        ),
        tool(query_network, "query_network", "Read the data of a knowledge network with one query.", _Query),
        tool(read_table, "read_table", "The columns and the first rows of a table, or of the one behind an object type.", _Table),
        tool(
            add_properties, "add_properties",
            "Give an object type new properties, each reading a column of its table. The user confirms them first.",
            _AddProperties,
        ),
        tool(
            set_relation, "set_relation",
            "Make a relation between two object types, or change what an existing one joins on. The user confirms it first.",
            _Relation,
        ),
        tool(
            change_network, "change_network",
            "Rename, describe or delete what is in a network, or the network itself; arrange its concept groups. "
            "The user confirms it first.",
            _ChangeNetwork,
        ),
    ]


def effect(draft: bool, at_once: bool = False) -> str:
    """When a change counts. `at_once`: part of it is the network's own name or description, which all versions share."""
    if draft and at_once:
        return text(*tr(
            "The name and description of the network itself change at once; the rest goes into the draft and "
            "takes effect once published.",
        ))
    return text(*tr("Goes into the draft and takes effect once published.")) if draft else text(*tr(
        "Takes effect at once.",
    ))


def in_use(draft: bool, at_once: bool = False) -> str:
    """The same for the model, once it is done."""
    if not draft:
        return "It is in use now."
    return "It is in the draft; the user publishes it." + (
        " Only the network's own name and description are in use already." if at_once else ""
    )


def _joined(rules: list[dict]) -> str:
    return ", ".join(f"{one['source_property']['name']} = {one['target_property']['name']}" for one in rules)


async def _describe_relation(run: builtin_tools.Run, args: dict) -> ApprovalCard:
    new = await _link(run, args)
    source, target = (end["name"] for end in new.ends)
    was = [text(*tr("Now: {mapping_rules}", mapping_rules=_joined(new.old['mapping_rules'])))] if new.old else []
    return ApprovalCard(
        title=text(*tr("Change a relation")) if new.old else text(*tr("Create a relation")),
        target=new.entry["name"],
        impact=[f"{source} → {target}", *was, _joined(new.entry["mapping_rules"]), effect(new.draft)],
        state={"revision": new.old.get("revision") or new.old.get("update_time")} if new.old else {},
    )


def _related(_: dict, result: str) -> list[ResourceKey]:
    done = json.loads(result)
    return [ResourceKey(type="relation_type", kn_id=done["kn_id"], id=done["relation_type_id"])]


async def _describe_add(run: builtin_tools.Run, args: dict) -> ApprovalCard:
    new = await _addition(run, args)
    count = len(new.entries)
    return ApprovalCard(
        title=text(*tr("Add {count} properties to {name}", count=count, name=new.object_type['name'])),
        target=new.object_type["name"],
        impact=[
            *(f"{one['display_name']} ({one['name']}, {one['type']}) ← {one['mapped_field']['name']}" for one in new.entries),
            effect(new.draft),
        ],
        state={"revision": new.object_type.get("revision") or new.object_type.get("update_time")},
    )


async def _describe_change(run: builtin_tools.Run, args: dict) -> ApprovalCard:
    new = await _Changes.of(run, args)
    said = [line for write in new.writes for line in write.said.split("\n")]
    title = said[0]
    if len(said) > 1:
        title = text(*tr("Change the knowledge network in {said} places", said=len(said)))
    elif len(title) > 80:
        title = text(*tr("Change the knowledge network"))
    return ApprovalCard(title=title, impact=[*([] if title == said[0] else said), *new.notes], state=new.state)


def _changed(_: dict, result: str) -> list[ResourceKey]:
    done = json.loads(result)
    return [ResourceKey(type=type, kn_id=done["kn_id"], id=ident) for type, ident in done["changed"]]


def _added(_: dict, result: str) -> list[ResourceKey]:
    done = json.loads(result)
    return [ResourceKey(type="object_type", kn_id=done["kn_id"], id=done["object_type_id"])]


POLICIES = {
    "read_network": ToolPolicy("L0"),
    "query_network": ToolPolicy("L0"),
    "read_table": ToolPolicy("L0"),
    "add_properties": ToolPolicy("L3", describe=_describe_add, resources=_added),
    "set_relation": ToolPolicy("L3", describe=_describe_relation, resources=_related),
    "change_network": ToolPolicy("L3", describe=_describe_change, resources=_changed),
}
