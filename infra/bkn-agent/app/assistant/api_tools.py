# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What no tool of its own does: any platform API of the catalogue in app.assistant.apis.

A read runs at once. A write stops for the user first, on a card made here from the
document and from what there is now, not from what the model says of it. The services
answer on their public routes with the user's own credential, so they check their rights.
"""

import asyncio
import hashlib
import json
import re
from collections import Counter
from dataclasses import dataclass
from typing import Any
from urllib.parse import parse_qsl

from langchain_core.tools import StructuredTool, ToolException
from pydantic import BaseModel, Field, field_validator

from app.assistant import apis, network_tools, registry, schedules, tasks
from app.assistant.common import account_of, came_across, rests_on, text, tool
from app.assistant.i18n import tr
from app.assistant.i18n.zh_cn import SEARCH_EXAMPLE
from app.assistant.pages import link_to
from app.core import builtin_tools
from app.core.autonomy import ApprovalCard, Level, ResourceKey, ToolPolicy

# About 2,500 tokens of an answer.
_ANSWER_CHARS = 9000
_LINES = 40
_VALUE_CHARS = 200
# How many names are looked up for a card.
_LOOKUPS = 12
# To how many things of a list one confirmation reaches, and to how many of them at once.
_EVERY = 1000
_AT_ONCE = 5
_NETWORK = "/api/bkn-backend/v1/knowledge-networks/{kn_id}"
_SECRET = re.compile(r"(?i)(^|_|-)(password|passwd|secret|api_?key|app_?key|private_?key|access_?key|(access|refresh|auth|bearer)_?token)$|^(token|authorization)$")
_STAMPS = ("revision", "update_time", "updated_at", "version")
# Fields that name something else by its id, and the GET that has its name. An operation of
# the catalogue adds its own under `names`, in the same writing: one without {id} is a list.
_REFERS = {
    **{f"{part}object_type_id": f"{_NETWORK}/object-types/{{id}}" for part in ("", "source_", "target_", "owner_")},
    "kn_id": "/api/bkn-backend/v1/knowledge-networks/{id}", "network_id": "/api/bkn-backend/v1/knowledge-networks/{id}",
    "action_type_id": f"{_NETWORK}/action-types/{{id}}", "metric_id": f"{_NETWORK}/object-metrics/{{id}}",
    "relation_type_id": f"{_NETWORK}/relation-types/{{id}}",
    **dict.fromkeys(("resource_id", "resource_ids"), "/api/vega-backend/v1/resources/{id}"),
    "catalog_id": "/api/vega-backend/v1/catalogs/{id}",
}
# What pages call the things of a path, to load them again.
_KINDS = {
    "knowledge-networks": "knowledge_network", "object-types": "object_type", "relation-types": "relation_type",
    "concept-groups": "concept_group", "action-types": "action_type", "object-metrics": "metric", "catalogs": "catalog",
    "resources": "resource", "build-tasks": "build_task", "discover-tasks": "discover_task", "build-schedules": "schedule",
    "discover-schedules": "schedule", "llm": "model", "small-model": "model", "model-quota": "model", "user-quota": "model",
    "projects": "project", "cases": "eval_case", "runs": "eval_run", "apps": "app", "assistant": "assistant_settings", "tool-box": "toolbox", "skills": "skill",
}
# The page of one of them, and what that page calls its id.
_PAGES = {
    "knowledge_network": ("kn.overview", "kn_id"), "object_type": ("kn.object-type", "object_type_id"),
    "relation_type": ("kn.relation-type", "relation_type_id"), "metric": ("kn.metric", "metric_id"),
    "catalog": ("data-catalog.catalog", "catalog_id"), "resource": ("data-catalog.resource", "resource_id"),
    "project": ("bkn-project.construction", "construction_id"), "app": ("workshop.app", "app_id"),
    "toolbox": ("execution-factory.toolbox", "box_id"), "skill": ("execution-factory.skill", "skill_id"),
}
# Things a body names by kind and id.
_BY_KIND = {
    **{kind: f"{_NETWORK}/{part}/{{id}}" for kind, part in (
        ("object_type", "object-types"), ("relation_type", "relation-types"), ("action_type", "action-types"), ("metric", "object-metrics"),
    )},
    "resource": _REFERS["resource_id"],
}
_CRONS = ("cron", "cron_expr", "cron_expression")
_STAYS = re.compile(r"leaves? (it|the field) out (to )?keep", re.IGNORECASE)
# What versions keep of the network itself; its name and the like are the same in all of them.
_KEPT = "skill_content"


class _Find(BaseModel):
    words: str = Field(
        "", max_length=200,
        description="What you want to do and to what, in English and in Chinese: " + SEARCH_EXAMPLE,
    )
    operations: list[str] = Field(
        [], max_length=3, description='Or these in full, as the search names them: ["PUT /api/...{id}"].'
    )

    @field_validator("operations", mode="before")
    @classmethod
    def _one(cls, value: Any) -> Any:
        return [value] if isinstance(value, str) else value


def _object(value: Any) -> Any:
    """Models write an object as a text at times."""
    if isinstance(value, str) and value.lstrip()[:1] in ("{", "["):
        try:
            return json.loads(value)
        except ValueError:
            return value
    return value


class _Every(BaseModel):
    operation: str = Field(description="The GET that lists them.")
    params: dict[str, Any] = Field({}, description="Its parameters, to list only those meant.")

    _read = field_validator("params", mode="before")(_object)


class _Call(BaseModel):
    operation: str = Field(description="As find_api names it, with the braces: GET /api/.../things/{id}.")
    params: dict[str, Any] = Field({}, description="The documented parameters by name, those in braces too.")
    body: dict[str, Any] | list[Any] | None = Field(None, description="The documented body.")
    fields: list[str] = Field([], description="For a read: only these fields of each entry, when the answer would be long.")
    every: _Every | None = Field(
        None, description="For a change of more than a few things: made to each entry of this list, all pages of it, with one "
        "confirmation. Leave the id out of params; never copy long lists of ids."
    )

    _read = field_validator("params", "body", "every", mode="before")(_object)


@dataclass
class _Ready:
    request: apis.Request
    params: dict[str, Any]
    # The network keeps versions: the change goes into its draft. None when it is not about one.
    draft: bool | None
    # It changes the network itself, of which only _KEPT goes into the draft.
    itself: bool = False


def _known(key: str) -> apis.Operation:
    if operation := apis.get(key):
        return operation
    near = ", ".join(one.key for one in apis.look_for(key, 5) if isinstance(one, apis.Operation))
    raise ToolException(f"There is no {key} for you to call. Like it: {near or 'none'}. find_api looks for others.")


async def _ready(run: builtin_tools.Run, args: dict) -> _Ready:
    asked = _Call.model_validate(args)
    operation = _known(asked.operation)
    params = dict(asked.params)
    if operation.param("kn_id") and not params.get("kn_id") and run.context.kn_id:
        params["kn_id"] = run.context.kn_id
    draft = None
    if operation.writes and params.get("kn_id") and operation.param("branch"):
        # Read from the network, not asked of the model: the published version takes no change.
        there = await network_tools.draft_of(run, str(params["kn_id"]))
        if draft := there is not None:
            params["branch"] = "draft"
    try:
        request = operation.request(params, asked.body)
    except apis.Refused as exc:
        raise ToolException(str(exc)) from None
    itself = operation.route.endswith("/knowledge-networks/{kn_id}")
    kept = itself and isinstance(asked.body, dict) and _KEPT in asked.body
    if draft and (kept or operation.method == "DELETE"):
        request.query.append(("expected_draft_revision", str(there.get("revision", 0))))
    return _Ready(request, params, draft and (kept or not itself), itself)


async def _send(run: builtin_tools.Run, request: apis.Request) -> Any:
    return await registry.TaskContext.of_request(account_of(run), request.operation.entry.get("seconds", 30.0)).call(
        request.operation.method, request.url, params=request.query, json=request.body, extra=request.headers
    )


async def _made(run: builtin_tools.Run, args: dict) -> tuple[_Ready, Any]:
    """The one call, made, and its answer."""
    ready = await _ready(run, args)
    if ready.draft and ready.request.operation.method in ("PUT", "PATCH"):
        # A draft takes an update only of what it holds now; the card has just been made of the same.
        way = reversed(await _on_the_way(run, ready))
        if revision := next((thing["revision"] for _, thing in way if thing.get("revision")), None):
            ready.request.headers["If-Match"] = f'"{revision}"'
    if ready.params.get("kn_id"):
        rests_on(run, str(ready.params["kn_id"]))
    try:
        return ready, _without_secrets(await _send(run, ready.request))
    except registry.CallFailed as exc:
        raise ToolException(f"{tasks.refusal(exc)} {exc.more}".strip()) from None
    except registry.CallTimeout as exc:
        if ready.request.operation.writes:
            raise  # Whether it went through is not known; the record says so.
        raise ToolException(tasks.refusal(exc)) from None


async def _each(run: builtin_tools.Run, asked: _Call) -> dict[str, tuple[str, dict]]:
    """For every entry of the list, by its id: its name and the arguments of the call for it."""
    operation, listing = _known(asked.operation), _known(asked.every.operation)
    held = [name for name in re.findall(r"{([^}]*)}", operation.route) if name != "kn_id"]
    if not operation.writes or listing.writes or not held:
        raise ToolException("every is for a change of one thing named in the path, made to each entry of what a GET lists.")
    if operation.entry.get("whole") or operation.entry.get("tells"):
        raise ToolException("This runs something the user has to read first: call it for one thing at a time.")
    params, entries, size = dict(asked.every.params), [], 0
    if listing.param("offset") and (limit := listing.param("limit")):
        size = limit["schema"].get("maximum", 100)
    elif listing.param("limit") or listing.param("page"):
        raise ToolException(f"{listing.key} cannot be read whole.")
    while True:
        page = {"offset": len(entries), "limit": size} if size else {}
        _, answer = await _made(run, {"operation": listing.key, "params": params | page})
        found = _entries(answer)[0] or []
        entries += found
        told = answer if isinstance(answer, dict) else {}
        total = next((told[key] for key in ("total_count", "total") if isinstance(told.get(key), int)), None)
        if not size or not found or len(entries) > _EVERY or total is not None and len(entries) >= total:
            break
    total = max(total or 0, len(entries))
    if total > min(len(entries), _EVERY):
        raise ToolException(f"The list has {total} entries and cannot be taken whole. Narrow it with its parameters.")
    made = {}
    for one in entries:
        ident = (one.get(held[-1]) or one.get("id")) if isinstance(one, dict) else None
        if not ident:
            raise ToolException(f"The entries of {listing.key} have no id for {held[-1]}.")
        call = {"operation": operation.key, "params": {**asked.params, held[-1]: str(ident)}, "body": asked.body}
        # What has no name of its own goes by what it belongs to: a scan by its connection.
        of = next((said for key, said in one.items() if said and re.fullmatch(r"(?!creat|updat).*_name", key)), "")
        made[str(ident)] = (_name(one) or str(of), call)
    if not made:
        raise ToolException("The list is empty; there is nothing to change.")
    return made


async def _made_to_each(run: builtin_tools.Run, asked: _Call) -> str:
    each = await _each(run, asked)
    # Each change of a draft builds on the one before.
    gate, failed, last = asyncio.Semaphore(1 if "{kn_id}" in asked.operation else _AT_ONCE), {}, None

    async def one(ident: str, name: str, call: dict) -> None:
        nonlocal last
        async with gate:
            try:
                last = await _made(run, call)
            except ToolException as exc:
                failed[ident] = f"{name} ({ident}): {exc}"
            except registry.CallTimeout:
                failed[ident] = f"{name} ({ident}): no answer; whether it went through is not known."

    await asyncio.gather(*(one(ident, *what) for ident, what in each.items()))
    if last is None:
        raise ToolException(f"All {len(each)} failed. " + " ".join(list(failed.values())[:3]))
    kn_id, changed = _changed(*last)
    return json.dumps({
        "done": last[0].request.operation.key, "kn_id": kn_id, "changed": [(kind, "") for kind, _ in changed],
        "succeeded": len(each) - len(failed), "failed": len(failed), **({"why": list(failed.values())[:10]} if failed else {}),
    }, ensure_ascii=False)


def _told(operation: apis.Operation) -> dict:
    told = operation.spec()
    if operation.writes and operation.param("branch"):
        told["note"] = "A network that keeps versions is changed in its draft, whatever branch you name: read it with branch=draft first."
    return told


def build(run: builtin_tools.Run) -> list[StructuredTool]:
    async def find_api(words: str = "", operations: list[str] | None = None) -> str:
        if operations:
            told: Any = [_told(_known(key)) for key in operations]
        else:
            told = [
                f"Not for you; the user does it on the page {found.page}, where navigate takes them: {found.title}"
                if isinstance(found, apis.Theirs) else [f"{one.key}: {one.title}" for one in found]
                for found in apis.by_thing(words)
            ]
            if not told:
                raise ToolException("Nothing fits these words. Try others, in English and in Chinese.")
        return json.dumps(told, ensure_ascii=False)

    async def call_api(operation: str, params: dict | None = None, body: Any = None, fields: list[str] | None = None, every: Any = None) -> str:
        args = {"operation": operation, "params": params or {}, "body": body}
        if every:
            return await _made_to_each(run, _Call(**args, every=every))
        ready, answer = await _made(run, args)
        if not ready.request.operation.writes:
            return _fitting(answer, fields or [])
        kn_id, changed = _changed(ready, answer)
        name = _name(_thing(ready.request.body)) or _name(_thing(answer))
        if name and len(changed) == 1 and ready.request.operation.method != "DELETE":
            came_across(run, name, _link(kn_id, *changed[0]))
        return json.dumps({
            "done": ready.request.operation.key, "kn_id": kn_id, "changed": changed,
            **({"note": network_tools.in_use(True, ready.itself)} if ready.draft else {}),
            "answer": json.loads(_fitting(answer, [])),
        }, ensure_ascii=False)

    return [
        tool(
            find_api, "find_api",
            "Look for a platform API for what no other tool does: to find, see or change settings, definitions, schedules, "
            "models, projects and more. First by words: you get the things that fit best, each with what reads and changes it. "
            "Then those you need in full. If a second search in other words brings nothing either, the platform cannot do it: "
            "say so.", _Find,
        ),
        tool(
            call_api, "call_api",
            "Call one of these APIs as the user. Read what it takes with find_api first. A change is shown to the user, who "
            "confirms it before it is made. To change a thing, read it first and send all of it back with your change.", _Call,
        ),
    ]


# ---- The answer ----


def _without_secrets(value: Any) -> Any:
    if isinstance(value, list):
        return [_without_secrets(one) for one in value]
    if isinstance(value, dict):
        return {
            key: "***" if isinstance(one, str) and one and _SECRET.search(key) else _without_secrets(one)
            for key, one in value.items()
        }
    return value


def _entries(answer: Any) -> tuple[list | None, str]:
    """The list an answer is about, and what holds it."""
    if isinstance(answer, list):
        return answer, ""
    if isinstance(answer, dict):
        lists = [(key, one) for key, one in answer.items() if isinstance(one, list)]
        if lists:
            key, one = max(lists, key=lambda pair: len(json.dumps(pair[1], ensure_ascii=False)))
            return one, key
    return None, ""


def _fitting(answer: Any, fields: list[str]) -> str:
    """The answer, with as many entries as the model has room for."""
    entries, held_by = _entries(answer)
    if fields and entries:
        entries = [{key: one[key] for key in fields if key in one} if isinstance(one, dict) else one for one in entries]
        answer = {**answer, held_by: entries} if held_by else entries
    whole = json.dumps(answer, ensure_ascii=False)
    if len(whole) <= _ANSWER_CHARS:
        return whole
    kept, room = [], _ANSWER_CHARS
    if entries and held_by:
        room -= len(json.dumps({**answer, held_by: []}, ensure_ascii=False))
    for one in entries or []:
        if (room := room - len(json.dumps(one, ensure_ascii=False)) - 2) < 0:
            break
        kept.append(one)
    if not kept:
        return json.dumps({
            "cut_off": whole[:_ANSWER_CHARS], "note": "Too long to show whole; ask for less, or name fields."
        }, ensure_ascii=False)
    note = f"Only the first {len(kept)} of the {len(entries)} here; name fields or use the paging parameters for the rest."
    return json.dumps({**answer, held_by: kept, "note": note} if held_by else {"entries": kept, "note": note}, ensure_ascii=False)


def _thing(answer: Any) -> dict:
    """The one thing an answer or a body is about, out of what it comes wrapped in."""
    for _ in range(3):
        if isinstance(answer, list):
            answer = answer[0] if len(answer) == 1 else None
        if not isinstance(answer, dict) or _name(answer):
            break
        inner = [answer[key] for key in ("entries", "data", "item", "res", "base_info", "setting") if isinstance(answer.get(key), (dict, list))]
        if not inner:
            break
        answer = inner[0]
    if isinstance(answer, dict) and isinstance(inside := answer.get("definition"), dict):
        return {**inside, **{key: one for key, one in answer.items() if key != "definition"}}
    return answer if isinstance(answer, dict) else {}


def _several(answer: Any) -> dict:
    """Things named in one path, as one."""
    names = [_name(one) for one in _entries(answer)[0] or [] if isinstance(one, dict)]
    return {"name": text(*tr(", ")).join(names)} if names and all(names) else {}


def _name(thing: dict) -> str:
    unnamed = text(*tr("default")) if thing.get("is_default") else ""
    return next((str(thing[key]) for key in apis.NAMES if thing.get(key) and isinstance(thing[key], (str, int))), unnamed)


# ---- What the user confirms ----


async def _got(run: builtin_tools.Run, route: str, params: dict, query: dict | None = None) -> Any:
    """What there is now at a path, or nothing when no document has a GET for it. Raises
    ToolException when there is no such thing or the user may not see it."""
    if (found := apis.reading(route)) is None:
        # Some things have no GET of their own, only one of all of their kind.
        of, _, last = route.rpartition("/")
        if not re.fullmatch(r"{[^}]*}", last) or (found := apis.reading(of)) is None:
            return None
        limit = found.param("limit")
        them = _entries(await _got(run, of, params, {"limit": limit["schema"].get("maximum", 100)} if limit else {}))[0]
        return next((one for one in them or [] if isinstance(one, dict) and str(one.get("id")) == str(params.get(last[1:-1]))), None)
    given = iter(params.get(name) for name in re.findall(r"{([^}]*)}", route))
    named = {**(query or {}), **{one["name"]: next(given) for one in found.params if one["in"] == "path"}}
    if params.get("branch") and found.param("branch"):
        named["branch"] = params["branch"]
    try:
        return await _send(run, found.request(named, None))
    except registry.CallFailed as exc:
        if exc.status in (403, 404):
            raise ToolException(f"{tasks.refusal(exc)} {exc.more}".strip()) from None
        return None
    except (registry.CallTimeout, apis.Refused):
        return None


async def _on_the_way(run: builtin_tools.Run, ready: _Ready) -> list[tuple[str, dict]]:
    """What the path of the call names, from the outermost, and what an update is of: the
    route of each and what there is now."""
    route = ready.request.operation.route
    routes = [route[: match.end()] for match in re.finditer(r"{[^}]*}", route)]
    if of := ready.request.operation.entry.get("of"):
        routes[-1] = of
    if ready.request.operation.method in ("PUT", "PATCH") and route not in routes:
        routes.append(route)
    answers = await asyncio.gather(*(_got(run, one, ready.params) for one in routes))
    return [(one, _thing(answer) or _several(answer)) for one, answer in zip(routes, answers)]


async def _names_of(run: builtin_tools.Run, ready: _Ready, *said: Any) -> dict[str, str]:
    """What the ids in these stand for."""
    refers = {**_REFERS, **ready.request.operation.entry.get("names", {})}
    asked: dict[str, str] = {}

    def walk(value: Any, key: Any = None) -> None:
        for name, one in value.items() if isinstance(value, dict) else ((key, one) for one in value) if isinstance(value, list) else ():
            walk(one, name)
        if isinstance(value, dict) and value.get("id") and (where := _BY_KIND.get(str(value.get("kind") or value.get("type")))):
            asked.setdefault(str(value["id"]), where)
        elif isinstance(value, (str, int)) and value and key in refers:
            asked.setdefault(str(value), refers[key])

    for one in said:
        walk(one)

    async def names(where: str, ident: str) -> dict[str, str]:
        route, _, query = where.partition("?")
        try:
            answer = await _got(run, route, {**ready.params, "id": ident}, {
                key: ident if one == "{id}" else int(one) if one.isdigit() else one for key, one in parse_qsl(query)
            })
        except ToolException:
            return {}  # The service says so itself, if it matters to it.
        if "{id}" in where:
            return {ident: _name(_thing(answer))}
        return {str(one["id"]): _name(one) for one in _entries(answer)[0] or [] if isinstance(one, dict) and one.get("id")}

    wanted = list(dict.fromkeys((where, ident if "{id}" in where else "") for ident, where in asked.items()))[:_LOOKUPS]
    found = await asyncio.gather(*(names(*one) for one in wanted))
    return {ident: name for one in found for ident, name in one.items() if name and ident in asked}


@dataclass
class _Words:
    """Puts what is sent in the user's words."""

    operation: apis.Operation
    names: dict[str, str]
    zone: str

    def line(self, key: str, said: str) -> str:
        return f"{self.operation.word(key) or key}{text(*tr(": "))}{said}"

    def shown(self, thing: dict) -> dict:
        """Without what is empty and what only says what the change is based on."""
        return {key: one for key, one in thing.items() if one not in (None, "", [], {}) and self.operation.word(key)}

    def said(self, value: Any, key: str = "", deep: int = 0) -> str:
        """A value in a line."""
        if value in (None, "", [], {}):
            return text(*tr("(nothing)"))
        if isinstance(value, bool):
            return text(*tr("yes")) if value else text(*tr("no"))
        if isinstance(value, list):
            shown = [self.said(one, key, deep + 1) for one in value[:20]]
            more = text(*tr(" and more, {value} in all", value=len(value))) if len(value) > 20 else ""
            said = text(*tr(", ")).join(shown) + more
        elif isinstance(value, dict):
            said = self._thing(value, deep) or text(*tr("; ")).join(
                f"{self.operation.word(name)} {self.said(one, name, deep + 1)}" for name, one in self.shown(value).items()
            )
        elif str(value) in self.names:
            said = self.names[str(value)]
        elif isinstance(value, str):
            said = _at_times(value) if key in _CRONS else self.operation.word(key, value)
        else:
            at = isinstance(value, int) and value > 10**11 and key.endswith(("_time", "_at", "_date"))
            said = schedules.when(value, self.zone) if at else str(value)
        return said if len(said) <= _VALUE_CHARS else said[: _VALUE_CHARS - 1] + "…"

    def _thing(self, value: dict, deep: int) -> str:
        """One that goes by a name goes by it alone."""
        kind = str(value.get("kind") or value.get("type"))
        if kind in _BY_KIND and value.get("id"):
            return f"{self.operation.word('kind', kind).replace('_', ' ')} {self.names.get(str(value['id']), value['id'])}"
        if {"field", "operation"} <= set(value):
            compared = [self.said(value["value"])] if "value" in value else []
            return " ".join([str(value["field"]), self.said(value["operation"], "operation"), *compared])
        if not deep:
            return ""
        if name := _name(value):
            if "value" in value:
                return f"{name} = {self.said(value['value'])}"
            return name if value.get("name") in (None, name) else f"{name} ({value['name']})"
        name, ident = value.get("display") or value.get("text"), value.get("value")
        return f"{name} ({ident})" if name and ident not in (None, name) else str(name or ("" if ident is None else ident))

    def changes(self, old: dict, new: dict) -> list[str]:
        """What an update would make different."""
        lines = []
        for key, value in new.items():
            before = old.get(key)
            if not self.operation.word(key) or not _differs(before, value):
                continue
            was, are = _by_name(before), _by_name(value)
            if was is None or are is None:
                lines.append(self.line(key, f"{self.said(before, key)} → {self.said(value, key)}"))
                continue
            parts = [
                (text(*tr("adds")), [are[one] for one in are if one not in was]),
                (text(*tr("drops")), [was[one] for one in was if one not in are]),
                (text(*tr("changes")), [are[one] for one in are if one in was and _differs(was[one], are[one])]),
            ]
            told = text(*tr("; ")).join(f"{what} {self.said(some, key)}" for what, some in parts if some)
            lines.append(self.line(key, told or text(*tr("another order"))))
        return lines

    def listed(self, body: Any) -> list[str]:
        """What is sent, a line for each field, those of the only entry of a list too."""
        if isinstance(body, dict) and len(body) == 1 and isinstance(only := next(iter(body.values())), list):
            body = only[0] if len(only) == 1 and isinstance(only[0], dict) else body
        if not isinstance(body, dict):
            return [self.said(body)] if body is not None else []
        return [self.line(key, self.said(one, key)) for key, one in self.shown(body).items()]


def _at_times(cron: str) -> str:
    zone, five = re.fullmatch(r"(?:(?:CRON_)?TZ=(\S+) +)?(.*)", cron.strip(), re.S).groups()
    try:
        return schedules.in_words(five) + (f" ({zone})" if zone else "")
    except (ValueError, IndexError):
        return cron


def _by_name(value: Any) -> dict[str, dict] | None:
    """A list of things told apart by name, as definitions have them."""
    if not isinstance(value, list) or not value or not all(isinstance(one, dict) for one in value):
        return None
    told = {str(one.get("name") or one.get("id") or one.get("value") or one.get("text") or ""): one for one in value}
    return told if len(told) == len(value) and "" not in told else None


def _differs(old: Any, new: Any) -> bool:
    """Whether what is sent changes what there is; what is only read along does not count."""
    if isinstance(old, dict) and isinstance(new, dict):
        return any(_differs(old.get(key), one) for key, one in new.items())
    if isinstance(old, list) and isinstance(new, list):
        return len(old) != len(new) or any(_differs(*pair) for pair in zip(old, new))
    return (old or None) != (new or None)


async def _describe_each(run: builtin_tools.Run, asked: _Call) -> ApprovalCard:
    each = await _each(run, asked)
    ready = await _ready(run, next(iter(each.values()))[1])
    operation, body = ready.request.operation, ready.request.body
    placed = [_name(thing) for part, thing in await _on_the_way(run, ready) if part.endswith("}")][:-1]
    words = _Words(operation, await _names_of(run, ready, body), run.context.timezone)
    impact = [text(*tr("In: ")) + " / ".join(filter(None, placed))] if any(placed) else []
    # The effects before the names: a card folds what is long.
    impact += words.listed(body) + _effects(ready)
    named = Counter(name for name, _ in each.values() if name).most_common(_LINES)
    impact += [f"{name} × {count}" if count > 1 else name for name, count in named]
    if more := len(each) - sum(count for _, count in named):
        impact.append(text(*tr("{more} more.", more=more)))
    return ApprovalCard(
        title=operation.title[:200], target=text(*tr("{each} in all", each=len(each))), impact=impact,
        state={"seen": hashlib.sha256("\n".join(sorted(each)).encode()).hexdigest()},
    )


def _effects(ready: _Ready, differs: set[str] = frozenset()) -> list[str]:
    """What comes of the change beside what it says."""
    operation, lines = ready.request.operation, []
    if ready.draft is not None:
        lines.append(network_tools.effect(ready.draft and not (ready.itself and _KEPT not in differs), bool(differs - {_KEPT})))
    if warns := operation.entry.get("warns"):
        lines.append(text(*warns))
    if operation.method == "DELETE":
        lines.append(text(*tr("The assistant cannot bring it back.")))
    return lines


async def _describe(run: builtin_tools.Run, args: dict) -> ApprovalCard:
    if (asked := _Call.model_validate(args)).every:
        return await _describe_each(run, asked)
    ready = await _ready(run, args)
    operation, body = ready.request.operation, ready.request.body
    way = await _on_the_way(run, ready)
    route = operation.route
    about_last = route.rsplit("/", 1)[-1]
    # .../status and .../workspace set just that field of what they are under.
    sets_one = isinstance(body, dict) and set(body) <= {about_last, f"{about_last}_id"}
    now = next((thing for part, thing in reversed(way) if thing and (part == route or sets_one)), {})
    ids = {
        name: one.split(",") if isinstance(one, str) and name.endswith("ids") else one
        for name, one in ready.params.items() if f"{{{name}}}" not in route
    }
    there = {key: now.get(key) for key in body} if isinstance(body, dict) else {}
    # What is run does not change; the user is told what it does.
    tells = operation.entry.get("tells", ())
    does = {key: way[-1][1][key] for key in tells if way[-1][1].get(key)} if tells else {}
    words = _Words(operation, await _names_of(run, ready, body, ids, there, does), run.context.timezone)
    called = [(re.findall(r"{([^}]*)}", part)[-1], _name(thing)) for part, thing in way if part.endswith("}")]
    placed = [name for _, name in called if name]
    # What no name was found for is shown as it was given.
    unnamed = [param for param, name in called if not name]
    # A new thing is what the body calls it; else it is what the path ends on.
    made = _name(_thing(body)) if operation.method == "POST" and not route.endswith("}") else ""
    # Several may be named beside the path, as term_ids.
    chosen = [one for key, one in {**(body if isinstance(body, dict) else {}), **ids}.items() if key.endswith("ids") and isinstance(one, list)]
    acted = [words.names[str(ident)] for one in chosen for ident in one if str(ident) in words.names]
    about = made or text(*tr(", ")).join(acted) or (placed.pop() if placed and not unnamed else _name(_thing(body)))
    shown = operation.entry.get("whole", {})
    rest = _besides(body, shown)
    impact = [text(*tr("In: ")) + " / ".join(placed)] if placed else []
    impact += words.listed(does)
    if isinstance(body, dict) and set(now) & set(body):
        changed = words.changes(now, rest)
        if not changed and rest == body:
            raise ToolException("It is like this already; there is nothing to change.")
        impact += changed
        if operation.method == "PUT" and not operation.entry.get("partial"):
            # The document may say of a field that it is kept when it is left out.
            cleared = {key for key, one in operation.fields().items() if not _STAYS.search(one.get("description") or "")}
            if left := [key for key in words.shown(now) if key in cleared and key not in body and key not in ("id", *ready.params)]:
                impact.append(text(*tr("Not sent, so it may be cleared: ")) + text(*tr(
                    ", ",
                )).join(map(operation.word, left)))
    else:
        impact += words.listed(rest)
    impact += [words.line(name, words.said(ready.params[name], name)) for name in unnamed]
    impact += [words.line(name, words.said(one, name)) for name, one in words.shown(ids).items()]
    if len(impact) > _LINES:
        impact = [*impact[:_LINES], text(*tr("{value} more, see the parameters.", value=len(impact) - _LINES))]
    impact += _effects(ready, {key for key, one in body.items() if one != now.get(key)} if ready.itself and body else set())
    whole = [
        (text(*label), said if isinstance(said, str) else json.dumps(said, ensure_ascii=False, indent=2))
        for key, label in shown.items() if (said := _inside(body, key))
    ]
    return ApprovalCard(title=operation.title[:200], target=about or None, impact=impact, whole=whole, state=_state(now or (way[-1][1] if tells else {})))


def _inside(body: Any, key: str) -> Any:
    """What a field holds; a.b is the field b of a, and "" the whole body."""
    for one in key.split(".") if key else ():
        body = body.get(one) if isinstance(body, dict) else None
    return body


def _besides(body: Any, shown: Any) -> Any:
    """The body without the fields that are shown whole."""
    if "" in shown:
        return None
    if not shown or not isinstance(body, dict):
        return body
    inner = {key: [one.partition(".")[2] for one in shown if one.startswith(f"{key}.")] for key in body}
    return {key: _besides(one, inner[key]) for key, one in body.items() if key not in shown}


def _state(now: dict) -> dict:
    """What tells that a thing was changed since."""
    if not now:
        return {}
    if stamps := {key: now[key] for key in _STAMPS if now.get(key) is not None}:
        return stamps
    return {"seen": hashlib.sha256(json.dumps(now, sort_keys=True, ensure_ascii=False, default=str).encode()).hexdigest()}


# ---- What it changed ----


def _changed(ready: _Ready, answer: Any) -> tuple[str | None, list[tuple[str, str]]]:
    """In which network, and of which kind and id: the innermost of the path that pages know of."""
    parts = ready.request.operation.route.split("/")
    at = max((i for i, one in enumerate(parts) if one in _KINDS), default=None)
    if at is None:
        return None, []
    kind, ids = _KINDS[parts[at]], []
    if named := re.match(r"{([^}]*)}", "".join(parts[at + 1 : at + 2])):
        ids = str(ready.params[named[1]]).split(",")
    else:
        made = answer if isinstance(answer, list) else answer.get("entries", [answer]) if isinstance(answer, dict) else []
        ids = [str(one["id"]) for one in made if isinstance(one, dict) and one.get("id")]
    kn_id = str(ready.params.get("kn_id") or "") or (ids[0] if kind == "knowledge_network" and ids else None)
    # Without an id it is any of that kind.
    return kn_id, [(kind, one) for one in ids[:20] or [""]]


def _link(kn_id: str | None, kind: str, ident: str) -> str | None:
    page, name = _PAGES.get(kind, ("", ""))
    return link_to(page, **{**({"kn_id": kn_id} if page.startswith("kn.") else {}), name: ident}) if page and ident else None


def _resources(_: dict, result: str) -> list[ResourceKey]:
    done = json.loads(result)
    if not isinstance(done, dict) or "changed" not in done or "done" not in done:
        return []  # What a read brought.
    return [ResourceKey(type=kind, kn_id=done["kn_id"], id=ident) for kind, ident in done["changed"]]


def _level(args: dict) -> Level:
    """A call of nothing we know is refused before anything is sent."""
    operation = apis.get(str(args.get("operation") or ""))
    return "L3" if operation and operation.writes else "L0"


POLICIES = {
    "find_api": ToolPolicy("L0"),
    "call_api": ToolPolicy(_level, describe=_describe, resources=_resources),
}
