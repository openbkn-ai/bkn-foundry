# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The graph explorer's built-in tools (provider "graph_explorer").

The Web sends the canvas it shows as context.canvas. The tools read that
snapshot, plus whatever this run has already planned, and record canvas
changes as actions; the Web applies the actions after the run succeeds. The
run never waits for the browser.

Query tools call Context Loader as the run's user through the run's session
(the Agent also mounts context_loader with an empty allow-list, so the session
opens but none of its tools reach the model). Found instances stay candidates;
show_instances and run_cypher plan nodes and edges as merge_subgraph actions.

The network's published metrics are listed in the instructions and read with
query_metric and show_metric_participants (graph_explorer_metrics), so that a
figure the network defines is not worked out again with Cypher.
"""

import asyncio
import dataclasses
import inspect
import json
import logging
import re
import uuid
from typing import Annotated, Any, Literal, Optional

from typing_extensions import Required, TypedDict

from langchain_core.tools import StructuredTool, ToolException
from pydantic import BaseModel, Field, ValidationError, model_validator

from app.core import builtin_tools, context_loader
from app.core import graph_explorer_data as data
from app.core import graph_explorer_metrics as gm
from app.core.graph_explorer_data import text
from app.core.whatif.spec import OBJECTS_MAX as WHATIF_OBJECTS_MAX
from app.commons.i18n import whatif as wi

PROVIDER_NAME = "graph_explorer"
logger = logging.getLogger("bkn-agent.graph-explorer")
MAX_NODES = 5000
MAX_EDGES = 20000
PAGE_LIMIT = 100
DEFAULT_PAGE = 50
SAMPLE = 50
# The canvas size guard of the EE explorer (NODE_LIMIT).
NODE_LIMIT = 500
# Items the model reads per result, and properties / characters per item.
ITEM_LIMIT = 20
# Rows of a query's table the model reads: whole up to this size, so that it does not
# query again in slices to see the rest.
TABLE_ROWS = 200
TABLE_CHARS = 12_000
PROPERTY_CAP = 8
VALUE_CAP = 120
# A card title as the model reads it, as long as one it gives (CardRename, show_html).
CARD_TITLE_CAP = 60
# Cards the instructions list, the latest ones; edit_analysis_cards takes any card.
CARD_LIST = 100
# What-ifs whose summaries the instructions carry (the one open first, then the latest), and
# characters of each.
WHATIF_SUMMARIES = 3
WHATIF_SUMMARY_CHARS = 4000
# The one the user has open, whose scenarios may each carry how the sides answered them, more.
WHATIF_OPEN_SUMMARY_CHARS = 12_000
# A what-if's question, or what to change in its path, as the model gives it.
WHATIF_TEXT_MAX = 2000
# view_state's answer in characters; past it its lists and maps keep their first SAMPLE entries.
VIEW_CHARS = 20_000
# Identities per query_object_instance request, paths per query_instance_subgraph.
ID_BATCH = 50
PATH_BATCH = 5
# ontology-query's largest limit (interfaces.MAX_LIMIT).
PATH_LIMIT = 10000
# get_object_types paging when get_kn_detail cannot list object types.
OBJECT_TYPE_PAGE = 200
MAX_OBJECT_TYPES = 2000
# Seeds one expansion takes, and Cypher queries it runs at once.
EXPAND_SEEDS = 50
EXPAND_CONCURRENCY = 4
EXPAND_THRESHOLD = 20
# Object types whose published metrics the instructions list at most.
METRIC_TYPES = 100
# Properties listed per object type in the schema the prompt carries.
SCHEMA_PROPERTIES = 40
# Networks up to this many object types get their properties in that schema; larger
# ones list names only, as the properties of every type would crowd the prompt.
SCHEMA_PROPERTY_TYPES = 100
# All the properties that schema lists, in characters: every type keeps the same number
# of its first ones, so a network of wide types leaves room for the conversation.
SCHEMA_PROPERTY_CHARS = 30_000

# The Web's canvas choices, as explore-agent.ts offers them to the model.
Layout = Literal["force", "chain", "dagre", "tree", "radial", "circular", "grid"]
Grouping = Literal["none", "concept", "type", "manual", "relation"]
_HEX_COLOR = re.compile(r"^#[0-9a-fA-F]{6}$")

# Ids are matched, never shortened, so they have no length bound; texts are kept
# whole and shortened only where the model reads them (_brief).
_Id = Field(min_length=1)

# Object types a canvas lists, and cards an analysis lists; past these the first are kept.
MAX_CANVAS_OBJECT_TYPES = 1000
MAX_CARDS = 1000


class CanvasNode(BaseModel):
    model_config = {"extra": "ignore"}
    id: str = _Id
    # An object type id, or `@value:<name>` for a value a derived edge ends at.
    object_type_id: str = _Id
    label: Optional[str] = None
    # Primary key values; needed to name an instance with a composite key.
    identity: Optional[dict[str, Any]] = None


class CanvasEdge(BaseModel):
    model_config = {"extra": "ignore"}
    id: str = _Id
    relation_type_id: str = _Id
    source: str = _Id
    target: str = _Id


class CanvasAggregate(BaseModel):
    """The neighbours one seed has through one relation type, when there are
    too many to draw: `total` exist, `on_canvas` of them are drawn as nodes."""

    model_config = {"extra": "ignore"}
    id: str = _Id
    seed_id: str = _Id
    relation_type_id: str = _Id
    total: int = Field(ge=0)
    on_canvas: int = Field(default=0, ge=0)


class ObjectTypeRef(BaseModel):
    model_config = {"extra": "ignore"}
    id: str = _Id
    name: Optional[str] = None


class CanvasLimits(BaseModel):
    """The Web's canvas settings the tools plan within."""

    model_config = {"extra": "ignore"}
    # Nodes the canvas holds, aggregates counted as one each.
    max_nodes: int = Field(default=NODE_LIMIT, ge=1, le=MAX_NODES)
    # Neighbours of one seed through one relation type drawn before they fold
    # into an aggregate.
    expand_threshold: int = Field(default=EXPAND_THRESHOLD, ge=0, le=MAX_NODES)

    @model_validator(mode="before")
    @classmethod
    def _within_range(cls, value: Any) -> Any:
        """A setting out of range is taken to the nearest bound, one that is not a
        number falls back to the default."""
        if not isinstance(value, dict):
            return {}
        value = dict(value)
        for name, low in (("max_nodes", 1), ("expand_threshold", 0)):
            setting = value.pop(name, None)
            if isinstance(setting, bool) or not isinstance(setting, (int, float)):
                continue
            try:
                value[name] = min(max(int(setting), low), MAX_NODES)
            except (OverflowError, ValueError):
                # Infinity or NaN, which Python's JSON reads: the default.
                pass
        return value


class AnalysisCard(BaseModel):
    """A card of the analysis the question is asked in, as the user sees it."""

    model_config = {"extra": "ignore"}
    # The number the user names the card by, shown as `#<no>`.
    no: int = Field(ge=1)
    title: str = ""
    kind: str = ""
    # What a metric card reads, as a metric step's progress gives it, with the metric's
    # time_grain when it is read by period: a later question goes on from it. One that is
    # not valid is left out, not the card.
    metric: Optional[dict[str, Any]] = None
    # What a what-if card holds, as the page writes it: its question, its analysis path and,
    # once its model is built, how each scenario is set and what it comes to.
    summary: str = ""

    @model_validator(mode="before")
    @classmethod
    def _keep_a_valid_metric(cls, value: Any) -> Any:
        if isinstance(value, dict) and value.get("metric") is not None:
            try:
                value = {**value, "metric": CardMetric.model_validate(value["metric"]).model_dump()}
            except ValidationError:
                value = {**value, "metric": None}
        return value


class CardMetric(BaseModel):
    """A metric card's query; gm.card_query checks that its drill holds together."""

    model_config = {"extra": "ignore"}
    metric_id: str = Field(min_length=1)
    version: int = Field(ge=1)
    owner_object_type_id: str = ""
    group_by: list[Any] = Field(default_factory=list)
    drill: list[Any] = Field(default_factory=list)
    time: Optional[dict[str, Any]] = None
    time_grain: str = ""


def _valid(model: type[BaseModel], items: Any, bound: int) -> tuple[list, list]:
    """The items of a list that are valid, up to bound, and the ones that are not."""
    kept, bad = [], []
    for item in items if isinstance(items, list) else []:
        try:
            kept.append(model.model_validate(item))
        except ValidationError:
            bad.append(item)
    return kept[:bound], bad


class CanvasContext(BaseModel):
    """context.canvas of a graph explorer execution.

    Nothing the Web sends is refused: an absent canvas is an empty one, fields
    this version does not know are ignored, an item that is not valid is left out
    (with the edges ending at a node left out), a list past its bound keeps its
    first items, and long texts are kept whole."""

    model_config = {"extra": "ignore"}
    # Handed back with the result, for the Web to match it to the canvas it sent.
    canvas_id: str = ""
    revision: int = Field(default=0, ge=0)
    nodes: list[CanvasNode] = Field(default_factory=list)
    edges: list[CanvasEdge] = Field(default_factory=list)
    aggregates: list[CanvasAggregate] = Field(default_factory=list)
    selected_ids: list[str] = Field(default_factory=list)
    # Layout, grouping, labels, analysis panel and the like, as the Web holds
    # them; the view tools read and update it.
    view: dict[str, Any] = Field(default_factory=dict)
    # The network's object types the view tools may name.
    object_types: list[ObjectTypeRef] = Field(default_factory=list)
    limits: CanvasLimits = Field(default_factory=CanvasLimits)
    # The cards of the analysis the question is asked in; absent outside an
    # analysis, where the card tool is not offered.
    analysis_cards: Optional[list[AnalysisCard]] = None
    # The card the user asks this question from, when they asked from one.
    analysis_from: Optional[int] = None
    # The what-if the user has open as they ask, when they have one open: a question follows
    # no what-if, so this says which one "the path" or "step 3" is about.
    analysis_open: Optional[int] = None

    @model_validator(mode="before")
    @classmethod
    def _keep_what_is_valid(cls, value: Any) -> Any:
        value = dict(value) if isinstance(value, dict) else {}
        canvas_id = value.get("canvas_id")
        value["canvas_id"] = "" if canvas_id is None else text(canvas_id)
        revision = value.get("revision")
        value["revision"] = max(0, revision) if isinstance(revision, int) and not isinstance(revision, bool) else 0
        value["nodes"], bad_nodes = _valid(CanvasNode, value.get("nodes"), MAX_NODES)
        left_out = {item.get("id") for item in bad_nodes if isinstance(item, dict)}
        edges, _ = _valid(CanvasEdge, value.get("edges"), MAX_EDGES)
        value["edges"] = [e for e in edges if e.source not in left_out and e.target not in left_out]
        aggregates, _ = _valid(CanvasAggregate, value.get("aggregates"), MAX_NODES)
        # An aggregate stands for a seed's neighbours; without its seed it would count for nothing drawn.
        value["aggregates"] = [a for a in aggregates if a.seed_id not in left_out]
        selected = value.get("selected_ids")
        value["selected_ids"] = (
            [i for i in selected if isinstance(i, str) and i and i not in left_out][:MAX_NODES]
            if isinstance(selected, list)
            else []
        )
        if not isinstance(value.get("view"), dict):
            value["view"] = {}
        value["object_types"], _ = _valid(ObjectTypeRef, value.get("object_types"), MAX_CANVAS_OBJECT_TYPES)
        # Absent means the question is not asked in an analysis; an analysis stays one.
        if value.get("analysis_cards") is not None:
            value["analysis_cards"], _ = _valid(AnalysisCard, value["analysis_cards"], MAX_CARDS)
        cards = value.get("analysis_cards") or []
        for name in ("analysis_from", "analysis_open"):
            no = value.get(name)
            value[name] = no if isinstance(no, int) and any(card.no == no for card in cards) else None
        return value


# Largest HTML a card of an analysis keeps (the Web's limit too).
HTML_MAX_LENGTH = 256 * 1024

# What in an HTML card would reach outside: addresses of other sites and ways to
# leave the page. The card's frame loads and connects to nothing; leaving the page
# by navigation it cannot block, so the HTML must not try.
_EXTERNAL = (
    re.compile(r"(?:\bhttps?:)?//[a-z0-9][\w.-]*\.[a-z]{2,}[^\s\"'<>)]*", re.IGNORECASE),
    re.compile(r"\blocation(?:\.href)?\s*="),
    re.compile(r"\blocation\.(?:assign|replace)\s*\("),
    re.compile(r"\bwindow\.open\s*\("),
    re.compile(r"<meta[^>]+http-equiv\s*=\s*[\"']?refresh", re.IGNORECASE),
)
# A namespace URI names a vocabulary; nothing is fetched from it.
_NAMESPACE = re.compile(r"^(?:https?:)?//www\.w3\.org/", re.IGNORECASE)


def _external_refs(html: str) -> list[str]:
    found: dict[str, None] = {}
    for pattern in _EXTERNAL:
        for match in pattern.finditer(html):
            ref = match.group(0)[:120]
            if not _NAMESPACE.match(ref):
                found[ref] = None
    return list(found)


def _canvas(run: builtin_tools.Run) -> CanvasContext:
    return run.context  # type: ignore[return-value]


def _actions(run: builtin_tools.Run) -> list[dict]:
    return run.state.setdefault("actions", [])


def _planned_nodes(run: builtin_tools.Run) -> dict[str, dict]:
    return run.state.setdefault("nodes", {})


def _planned_edges(run: builtin_tools.Run) -> dict[str, dict]:
    return run.state.setdefault("edges", {})


def _candidates(run: builtin_tools.Run) -> dict[str, dict]:
    """Instances this run found but has not planned for the canvas."""
    return run.state.setdefault("candidates", {})


def _warn(run: builtin_tools.Run, message: str) -> None:
    warnings = run.state.setdefault("warnings", [])
    if message not in warnings:
        warnings.append(message)


def _dump(value: Any) -> str:
    return json.dumps(value, ensure_ascii=False, default=str)


def _brief(value: Any, cap: int = VALUE_CAP) -> str:
    """A text as the model reads it: whitespace collapsed and, when longer than cap,
    its first line cut to cap with an ellipsis. Only the model's copy is shortened;
    the Web gets the text back whole."""
    whole = " ".join(text(value).split())
    if len(whole) <= cap:
        return whole
    first = next((line for line in text(value).splitlines() if line.strip()), "")
    short = " ".join(first.split())
    return short if len(short) <= cap else short[: cap - 1] + "…"


def _condensed(value: Any) -> Any:
    """A value too long to read whole: each list and map keeps its first SAMPLE
    entries and says how many more there are. Texts, ids among them, stay whole."""
    if isinstance(value, list):
        out = [_condensed(v) for v in value[:SAMPLE]]
        if len(value) > SAMPLE:
            out.append(f"({len(value) - SAMPLE} more)")
        return out
    if isinstance(value, dict):
        items = list(value.items())
        out = {k: _condensed(v) for k, v in items[:SAMPLE]}
        if len(items) > SAMPLE:
            out["…"] = f"({len(items) - SAMPLE} more)"
        return out
    return value


def _table(columns: list[Any], rows: list[Any]) -> dict[str, Any]:
    """A query's rows as the model reads them: all of them up to TABLE_ROWS and
    TABLE_CHARS, and, when they are cut, how to get an answer instead of the rest."""
    shown: list[Any] = []
    size = 0
    for row in rows[:TABLE_ROWS]:
        size += len(_dump(row))
        if shown and size > TABLE_CHARS:
            break
        shown.append(row)
    table: dict[str, Any] = {"columns": columns, "rows": shown, "total": len(rows)}
    if len(shown) < len(rows):
        table["cut"] = (
            f"Only the first {len(shown)} of {len(rows)} rows are shown. Aggregate (count, sum,"
            " collect) or narrow with WHERE for the answer; do not run the query again in"
            " slices to read the rest."
        )
    return table


# ---- Context Loader ----


def _text_of(content: Any) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "".join(
            block.get("text", "") if isinstance(block, dict) else str(block) for block in content
        )
    return str(content)


async def _call(run: builtin_tools.Run, name: str, **arguments) -> dict:
    """Call one Context Loader tool of this run's session, as the run's user, and
    return its JSON answer. Raises ToolException with the upstream message."""
    tools = run.state.get("context_loader")
    tool = tools.get(name) if tools else None
    if tool is None:
        raise ToolException(f"Context Loader is unavailable, so {name} cannot run")
    try:
        raw = await tool.coroutine(kn_id=run.kn_id, response_format="json", **arguments)
    except ToolException:
        raise
    except Exception as exc:
        # A timeout or a dropped connection is this call's failure, not the
        # run's: the model hears about it and can work around it.
        raise ToolException(f"{name} could not reach Context Loader: {type(exc).__name__}: {exc}"[:1000]) from exc
    content = raw[0] if isinstance(raw, tuple) else raw
    body = _text_of(content).strip()
    try:
        value = json.loads(body) if body else {}
    except ValueError:
        raise ToolException(body[:1000] or f"{name} returned nothing")
    if isinstance(value, dict) and value.get("error") and len(value) <= 3:
        raise ToolException(text(value.get("error"))[:1000])
    return value if isinstance(value, dict) else {"value": value}


async def _network(run: builtin_tools.Run) -> dict:
    """Object type ids and names, and relation types with their ends, read once."""
    cached = run.state.get("network")
    if cached is None:
        detail = await _call(run, "get_kn_detail")
        listed = detail.get("object_types")
        if listed is None:
            # Past 200 object types or 600 relation types get_kn_detail leaves
            # both out; object types can still be listed page by page.
            listed = []
            offset: Any = 0
            # Follow next_offset: a page may hold fewer entries than it scanned.
            while offset is not None and len(listed) < MAX_OBJECT_TYPES:
                page = await _call(run, "get_object_types", offset=offset, limit=OBJECT_TYPE_PAGE)
                listed.extend(t for t in page.get("object_types") or [] if isinstance(t, dict))
                following = page.get("next_offset")
                offset = following if isinstance(following, int) and following > offset else None
            detail = {**detail, "object_types": listed}
        types = [t for t in detail.get("object_types") or [] if isinstance(t, dict) and isinstance(t.get("id"), str)]
        # Both listings name object types without their properties; without them the
        # model looks each type's properties up by querying instances, a tool call
        # per type. Their definitions fill them in, in one call.
        bare = [t["id"] for t in types if not (t.get("data_properties") or t.get("properties"))]
        metas: dict[str, data.ObjectTypeMeta] = {}
        if bare and len(types) <= SCHEMA_PROPERTY_TYPES:
            try:
                metas = await _metas(run, bare)
            except ToolException as exc:
                # The names still help; the model can look the properties up itself.
                logger.warning("graph explorer schema properties unavailable: %s", exc)
        object_types = {
            t["id"]: {
                "name": t.get("name") or t["id"],
                "properties": (
                    [
                        f"{p['name']}:{p['type']}" if p.get("type") else p["name"]
                        for p in (t.get("data_properties") or t.get("properties") or [])
                        if isinstance(p, dict) and isinstance(p.get("name"), str)
                    ]
                    or _meta_properties(metas.get(t["id"]))
                )[:SCHEMA_PROPERTIES],
                # The properties that name an instance: codes and numbers in a question are these.
                "keys": [k for k in t.get("primary_keys") or [] if isinstance(k, str)],
            }
            for t in types
        }
        relation_types = {
            r["id"]: {
                "name": r.get("name") or r["id"],
                "source": r.get("source_object_type_id"),
                "target": r.get("target_object_type_id"),
            }
            for r in detail.get("relation_types") or []
            if isinstance(r, dict) and isinstance(r.get("id"), str)
        }
        shown = _fit_properties(object_types)
        cached = run.state["network"] = {
            "object_types": object_types,
            "relation_types": relation_types,
            # get_kn_detail counts each type's published metrics; get_object_types lists them.
            "metric_types": [
                t["id"] for t in types if isinstance(t.get("related_metric_count"), int) and t["related_metric_count"] > 0
            ],
            # get_kn_detail could not list them: the network is too large.
            "relations_unlisted": detail.get("relation_types") is None,
            **({"properties_shown": shown} if shown is not None else {}),
        }
    return cached


def _fit_properties(object_types: dict) -> int | None:
    """Cuts every type's properties to the same count until all of them fit in
    SCHEMA_PROPERTY_CHARS. The count kept, or None when nothing was cut."""
    lists = [t["properties"] for t in object_types.values()]
    longest = max((len(p) for p in lists), default=0)
    count = longest
    while count > 0 and sum(len(", ".join(p[:count])) for p in lists) > SCHEMA_PROPERTY_CHARS:
        count -= 1
    if count == longest:
        return None
    for t in object_types.values():
        t["properties"] = t["properties"][:count]
    return count


def _meta_properties(meta: data.ObjectTypeMeta | None) -> list[str]:
    """An object type's properties as the schema lists them, only those the caller may
    read: naming another in a Cypher RETURN makes bkn-backend refuse the query."""
    if meta is None:
        return []
    return [
        f"{name}:{kind}" if kind else name
        for name, kind in meta.property_types.items()
        if meta.readable is None or name in meta.readable
    ]


async def _metas(run: builtin_tools.Run, ot_ids) -> dict[str, data.ObjectTypeMeta]:
    cache: dict = run.state.setdefault("metas", {})
    # A value node's type is not an object type; asking for it fails the whole lookup.
    missing = [
        i for i in dict.fromkeys(ot_ids) if i and i not in cache and not i.startswith(data.VALUE_TYPE_PREFIX)
    ]
    if missing:
        payload = await _call(run, "get_object_types", ids=missing)
        for raw in payload.get("object_types") or []:
            meta = data.meta_from(raw)
            if meta:
                cache[meta.id] = meta
                # A definition read by id carries the type's published metrics: kept for
                # _metric_catalog, which then costs no call of its own.
                run.state.setdefault("type_metrics", {})[meta.id] = raw.get("related_metrics") or []
    return {i: cache[i] for i in dict.fromkeys(ot_ids) if i in cache}


async def _metric_catalog(run: builtin_tools.Run) -> dict[str, gm.Metric]:
    """The published metrics the caller can read, by id, in the order of their object
    types; read once per run."""
    cached = run.state.get("metric_catalog")
    if cached is None:
        owners = (await _network(run)).get("metric_types") or []
        await _metas(run, owners[:METRIC_TYPES])
        listed = run.state.get("type_metrics", {})
        cached = {}
        for ot_id in owners[:METRIC_TYPES]:
            for raw in listed.get(ot_id) or []:
                metric = gm.metric_from(raw)
                if metric and metric.id not in cached:
                    cached[metric.id] = metric
        run.state["metric_catalog"] = cached
    return cached


# ---- working state ----


def _known_node(run: builtin_tools.Run, node_id: str) -> dict | None:
    """A node this run can refer to: planned, found, or on the submitted canvas."""
    planned = _planned_nodes(run).get(node_id) or _candidates(run).get(node_id)
    if planned:
        return planned
    for node in _canvas(run).nodes:
        if node.id == node_id:
            return {"id": node.id, "object_type_id": node.object_type_id, "identity": node.identity or {}}
    return None


def _planned_aggregates(run: builtin_tools.Run) -> dict[str, dict]:
    return run.state.setdefault("aggregates", {})


def _room(run: builtin_tools.Run) -> int:
    canvas = _canvas(run)
    used = len(_present_nodes(run)) + len(_present_aggregates(run))
    return canvas.limits.max_nodes - used


def _removed(run: builtin_tools.Run) -> set[str]:
    """Nodes and aggregates this run has planned to take off the canvas."""
    return run.state.setdefault("removed", set())


def _selected(run: builtin_tools.Run) -> list[str]:
    if "selected" not in run.state:
        run.state["selected"] = list(_canvas(run).selected_ids)
    return run.state["selected"]


def _present_nodes(run: builtin_tools.Run) -> set[str]:
    """Node ids on the canvas once this run's plan is applied."""
    ids = {n.id for n in _canvas(run).nodes} | set(_planned_nodes(run))
    return ids - _removed(run)


def _present_aggregates(run: builtin_tools.Run) -> set[str]:
    ids = {a.id for a in _canvas(run).aggregates} | set(_planned_aggregates(run))
    return ids - _removed(run)


def _record(run: builtin_tools.Run, action_type: str, **fields: Any) -> dict:
    """Record a view action. What it changes in the working state can be undone
    by canvas_control undo, so the removal set and selection before it are kept."""
    action = {"action_id": f"{len(_actions(run)) + 1}", "type": action_type, **fields}
    run.state.setdefault("undo", {})[action["action_id"]] = (set(_removed(run)), list(_selected(run)))
    _actions(run).append(action)
    return action


def _check_nodes(run: builtin_tools.Run, ids: list[str]) -> list[str]:
    ids = list(dict.fromkeys(ids))
    missing = [i for i in ids if i not in _present_nodes(run)]
    if missing:
        raise ToolException(f"Not on the canvas: {', '.join(missing[:10])}. Use ids from canvas_state.")
    return ids


def _refuse_value_ends(run: builtin_tools.Run, ids: list[str]) -> None:
    """A path runs through the network between instances; a value node is not one."""
    values = [
        i for i in ids if str((_known_node(run, i) or {}).get("object_type_id") or "").startswith(data.VALUE_TYPE_PREFIX)
    ]
    if values:
        raise ToolException(
            f"Value nodes cannot start or end a path: {', '.join(values[:5])}. Use the instances linked to them."
        )


def _take_off(run: builtin_tools.Run, ids: list[str]) -> None:
    _removed(run).update(ids)
    run.state["selected"] = [i for i in _selected(run) if i not in ids]


def _merge(
    run: builtin_tools.Run,
    nodes: list[dict],
    edges: list[dict],
    anchor: str | None = None,
    aggregates: list[dict] = (),
) -> dict:
    """Plan nodes, edges and aggregates for the canvas as one merge_subgraph
    action. Nodes past the canvas limit are left out with a warning, and so are
    their edges."""
    canvas = _canvas(run)
    on_canvas = {n.id for n in canvas.nodes}
    canvas_edges = {e.id for e in canvas.edges}
    planned_nodes, planned_edges = _planned_nodes(run), _planned_edges(run)
    room = _room(run)
    removed = _removed(run)
    added_nodes, kept, cut = [], (set(on_canvas) | set(planned_nodes)) - removed, 0
    for node in nodes:
        if node["id"] in removed:
            # Shown again after this run took it off: back on, with its data, taking room like a
            # new node. The Web completes its relations to the canvas when it adds it.
            if room <= 0:
                cut += 1
                continue
            removed.discard(node["id"])
            planned_nodes.setdefault(node["id"], node)
            kept.add(node["id"])
            added_nodes.append(node["id"])
            room -= 1
            continue
        if node["id"] in kept:
            existing = planned_nodes.get(node["id"])
            if existing is not None:
                existing["properties"] = {**existing["properties"], **node["properties"]}
                if node.get("computed"):
                    existing["computed"] = {**existing.get("computed", {}), **node["computed"]}
            continue
        if room <= 0:
            cut += 1
            continue
        planned_nodes[node["id"]] = node
        _candidates(run).pop(node["id"], None)
        kept.add(node["id"])
        added_nodes.append(node["id"])
        room -= 1
    if cut:
        _warn(run, f"The canvas holds at most {canvas.limits.max_nodes} nodes; {cut} were not planned.")
    added_edges = []
    for edge in edges:
        if edge["id"] in canvas_edges or edge["source"] not in kept or edge["target"] not in kept:
            continue
        if edge["id"] not in planned_edges:
            planned_edges[edge["id"]] = edge
            added_edges.append(edge["id"])
    node_ids = [n["id"] for n in nodes if n["id"] in kept]
    edge_ids = [e["id"] for e in edges if e["id"] in planned_edges]
    for aggregate in aggregates:
        _planned_aggregates(run)[aggregate["id"]] = aggregate
    aggregate_ids = [a["id"] for a in aggregates]
    if node_ids or edge_ids or aggregate_ids:
        action = {
            "action_id": f"{len(_actions(run)) + 1}",
            "type": "merge_subgraph",
            "node_ids": list(dict.fromkeys(node_ids)),
            "edge_ids": list(dict.fromkeys(edge_ids)),
        }
        if aggregate_ids:
            action["aggregate_ids"] = aggregate_ids
        if anchor and anchor in kept:
            action["anchor_id"] = anchor
        _actions(run).append(action)
    return {
        "planned_added": {"nodes": len(added_nodes), "edges": len(added_edges)},
        **({"left_out": cut} if cut else {}),
    }


def _summary(nodes: list[dict], with_properties: bool = True) -> dict:
    """What the model reads about nodes: id, type, label, key, computed values and
    a few properties, for the first ITEM_LIMIT of them."""
    items = []
    for node in nodes[:ITEM_LIMIT]:
        label = node.get("label")
        item = {"id": node["id"], "type": node["object_type_id"], "label": None if label is None else _brief(label)}
        if node.get("identity"):
            item["key"] = node["identity"]
        if node.get("computed"):
            item["computed"] = node["computed"]
        if with_properties:
            props = {}
            for key, value in (node.get("properties") or {}).items():
                if key.startswith("_") or value in (None, ""):
                    continue
                props[key] = text(value)[:VALUE_CAP]
                if len(props) >= PROPERTY_CAP:
                    break
            item["props"] = props
        items.append(item)
    return {"count": len(nodes), "items": items}


def _edge_summary(edges: list[dict]) -> dict:
    return {
        "count": len(edges),
        "items": [f"{e['source']} -[{e['relation_type_id']}]-> {e['target']}" for e in edges[:ITEM_LIMIT]],
    }


# ---- tools ----


def _tool(fn) -> StructuredTool:
    # The docstring is what the model reads; drop the source indentation.
    return StructuredTool.from_function(
        coroutine=fn, name=fn.__name__, description=inspect.cleandoc(fn.__doc__ or "")
    )


class LabelSetting(TypedDict):
    object_type: Annotated[str, Field(min_length=1, description="Object type id.")]
    label: Optional[str]


class CardRename(TypedDict):
    no: Annotated[int, Field(ge=1, description="The card's number, without the #.")]
    title: Annotated[str, Field(min_length=1, max_length=60, description="The new title.")]


class MetricCondition(TypedDict):
    field: Annotated[str, Field(min_length=1, description="Property name.")]
    operator: Literal["==", "!=", ">", ">=", "<", "<=", "in", "like", "contains", "starts_with", "ends_with", "is_null", "not_null"]
    value: Annotated[str, Field(description="As text; a list for `in` is comma separated.")]


class MetricItem(TypedDict, total=False):
    label: Required[Annotated[str, Field(description="What the card shows, e.g. Available stock in the Suzhou warehouse.")]]
    otId: Required[Annotated[str, Field(min_length=1, description="Object type id whose canvas instances it measures.")]]
    measure: Required[Literal["count", "sum", "avg", "max", "min", "distinct"]]
    property: Annotated[str, Field(description="Property measured; a count needs none.")]
    when: Annotated[list[MetricCondition], Field(description="Only instances meeting every condition are measured.")]
    tone: Literal["neutral", "success", "warning", "danger", "info"]


class AnalysisConfig(TypedDict, total=False):
    kind: Literal["types", "relations", "category", "numeric", "time", "degree", "scatter", "metric", "chain"]
    otIds: Annotated[Optional[list[str]], Field(description="Types to analyse; null selects the default type. numeric takes one type.")]
    propertyByOt: Annotated[dict[str, str], Field(description="Object type id -> grouping, date or numeric property.")]
    degreeOt: Annotated[Optional[str], Field(description="Degree chart type filter; null for all types.")]
    grain: Literal["auto", "day", "week", "month", "year"]
    stacked: bool
    brushing: bool
    measure: Literal["count", "sum", "avg", "max", "min"]
    measureByOt: Annotated[dict[str, str], Field(description="Object type id -> numeric property for a non-count measure.")]
    withFolded: bool
    xByOt: dict[str, str]
    yByOt: dict[str, str]
    metrics: Annotated[list[MetricItem], Field(max_length=8, description="For kind metric: one number card each; replaces the current list.")]
    chainRelByOt: Annotated[
        dict[str, str],
        Field(description="For kind chain: object type id -> the relation type, from that type to itself, drawn upstream to downstream."),
    ]


class MetricDrill(TypedDict, total=False):
    bucket: Annotated[
        dict[str, str],
        Field(description="The bucket of the level above by its values, dimension -> value as the rows show them; values an earlier step picked may be left out."),
    ]
    period: Annotated[str, Field(description="For a metric read by period: the bucket's period as the rows name it, e.g. 2026-03.")]
    by: Required[Annotated[str, Field(min_length=1, description="The dimension to split that bucket by.")]]


class DayRange(TypedDict):
    start: Annotated[str, Field(description="First day, YYYY-MM-DD.")]
    end: Annotated[str, Field(description="Last day, YYYY-MM-DD, included.")]


class Filter(TypedDict, total=False):
    # A TypedDict, not a model: tool arguments must stay JSON for the trace hash.
    field: Required[Annotated[str, Field(min_length=1, description="Property name.")]]
    operation: Required[Literal["==", "!=", ">", ">=", "<", "<=", "in", "like"]]
    value: Any


def _condition(filters: list[Filter] | None) -> dict | None:
    leaves = [
        {"field": f["field"], "operation": f["operation"], "value": f.get("value")} for f in filters or []
    ]
    if not leaves:
        return None
    return leaves[0] if len(leaves) == 1 else {"operation": "and", "sub_conditions": leaves}


def _check_filter_fields(meta: data.ObjectTypeMeta, filters: list[Filter] | None) -> None:
    """Refuses a filter on a property the object type does not have, or may not be
    filtered on, by name: the platform answers both with a bare invalid parameter."""
    if not meta.property_types:
        return
    unknown = [f["field"] for f in filters or [] if f["field"] not in meta.property_types]
    if unknown:
        names = ", ".join(list(meta.property_types)[:60])
        raise ToolException(
            f"{meta.id} has no property {', '.join(unknown)}. Its properties are: {names}"
        )
    if meta.readable is not None:
        denied = [f["field"] for f in filters or [] if f["field"] not in meta.readable]
        if denied:
            raise ToolException(f"Properties {', '.join(denied)} of {meta.id} cannot be filtered on")


async def _fetch_by_identity(
    run: builtin_tools.Run, meta: data.ObjectTypeMeta, identities: list[dict]
) -> list[dict]:
    """Full instances of one object type for these identities, 50 per request; a
    composite key is grouped by its leading values so no request matches a
    combination nobody asked for."""
    keys = meta.primary_keys
    leading, last = keys[:-1], keys[-1]
    wanted: set[str] = set()
    groups: dict[str, list[dict]] = {}
    for identity in identities:
        key = data.identity_key(keys, identity)
        if key is None or key in wanted:
            continue
        wanted.add(key)
        groups.setdefault(data.identity_key(leading, identity) or "" if leading else "", []).append(identity)
    nodes = []
    for members in groups.values():
        fixed = [{"field": f, "operation": "==", "value": members[0][f]} for f in leading]
        for start in range(0, len(members), ID_BATCH):
            chunk = [i[last] for i in members[start : start + ID_BATCH]]
            within = {"field": last, "operation": "in", "value": chunk}
            condition = within if not fixed else {"operation": "and", "sub_conditions": [*fixed, within]}
            payload = await _call(
                run, "query_object_instance", ot_id=meta.id, condition=condition, limit=len(chunk)
            )
            for node in data.nodes_from_rows(meta, payload):
                if data.identity_key(keys, node["identity"]) in wanted:
                    nodes.append(node)
    return nodes


def _pairs(by_ot: dict[str, list], rel: dict) -> int:
    return len(by_ot[rel["source"]]) * len(by_ot[rel["target"]])


async def _edges_among(run: builtin_tools.Run, nodes: list[dict], metas) -> list[dict]:
    """Relations among the given nodes: one query_instance_subgraph path per
    relation type whose two ends are both in the set, five paths a request; a
    refused batch is retried path by path so one relation type costs only its own
    edges."""
    network = await _network(run)
    if network.get("relations_unlisted"):
        _warn(run, "This network is too large to list its relation types, so relations among shown instances are not drawn.")
        return []
    by_ot: dict[str, list[dict]] = {}
    for node in nodes:
        by_ot.setdefault(node["object_type_id"], []).append(node["identity"])
    ids = {n["id"] for n in nodes}
    paths = []
    for rel_id, rel in network["relation_types"].items():
        if rel["source"] in by_ot and rel["target"] in by_ot:
            source, target = metas.get(rel["source"]), metas.get(rel["target"])
            if not source or not target or not source.primary_keys or not target.primary_keys:
                continue
            paths.append(
                {
                    "object_types": [
                        {"id": rel["source"], "condition": data.identity_condition(source, by_ot[rel["source"]])},
                        {"id": rel["target"], "condition": data.identity_condition(target, by_ot[rel["target"]])},
                    ],
                    "relation_types": [
                        {
                            "relation_type_id": rel_id,
                            "source_object_type_id": rel["source"],
                            "target_object_type_id": rel["target"],
                        }
                    ],
                    # The path's limit caps the relations it returns in total,
                    # so it must cover every pair of the two ends.
                    "limit": min(PATH_LIMIT, _pairs(by_ot, rel)),
                }
            )
    edges: dict[str, dict] = {}

    async def collect(group: list[dict]) -> bool:
        try:
            payload = await _call(run, "query_instance_subgraph", relation_type_paths=group)
        except ToolException:
            return False
        returned: dict[str, int] = {}
        for entry in payload.get("entries") or []:
            for edge in data.edges_from_subgraph(entry):
                returned[edge["relation_type_id"]] = returned.get(edge["relation_type_id"], 0) + 1
                if edge["source"] in ids and edge["target"] in ids:
                    rel = network["relation_types"].get(edge["relation_type_id"])
                    if rel:
                        edge["relation_type_name"] = rel["name"]
                    edges.setdefault(edge["id"], edge)
        for path in group:
            rel_id = path["relation_types"][0]["relation_type_id"]
            # Only a limit cut below the number of pairs can drop relations;
            # one that covers every pair is reached when all of them exist.
            capped = path["limit"] < _pairs(by_ot, network["relation_types"][rel_id])
            if capped and returned.get(rel_id, 0) >= path["limit"]:
                _warn(run, f"Relations of type {rel_id} reached the {path['limit']} limit and may be incomplete.")
        return True

    for start in range(0, len(paths), PATH_BATCH):
        batch = paths[start : start + PATH_BATCH]
        if not await collect(batch):
            for single in batch:
                if not await collect([single]):
                    _warn(run, f"Relations of type {single['relation_types'][0]['relation_type_id']} could not be read.")
    return list(edges.values())


async def _enrich(run: builtin_tools.Run, nodes: list[dict], metas) -> None:
    """Fill in nodes that came back with their key only (Cypher rows), so labels
    and properties are the instance's own; computed values stay. A node whose
    instance is not found keeps what it has."""
    stubs: dict[str, list[dict]] = {}
    for node in nodes:
        meta = metas.get(node["object_type_id"])
        if not meta or not meta.primary_keys or set(node["properties"]) - set(node["identity"]):
            continue
        if data.identity_key(meta.primary_keys, node["identity"]) is not None:
            stubs.setdefault(meta.id, []).append(node)
    for ot_id, group in stubs.items():
        try:
            full = await _fetch_by_identity(run, metas[ot_id], [n["identity"] for n in group])
        except ToolException:
            continue
        by_id = {n["id"]: n for n in full}
        for node in group:
            found = by_id.get(node["id"])
            if found:
                node["properties"] = found["properties"]
                node["label"] = found["label"]


def _seed_identity(meta: data.ObjectTypeMeta, node: dict) -> dict | None:
    identity = node.get("identity") or {}
    if data.identity_key(meta.primary_keys, identity) is not None:
        return identity
    if len(meta.primary_keys) == 1:
        return {meta.primary_keys[0]: data.key_value_for(meta, node["id"][len(meta.id) + 1 :])}
    return None


async def _gather_limited(tasks, limit: int) -> None:
    gate = asyncio.Semaphore(limit)

    async def one(task):
        async with gate:
            await task()

    await asyncio.gather(*(one(t) for t in tasks))


async def _expand(run: builtin_tools.Run, ids: list[str], direction: str) -> dict:
    """The EE explorer's controlled expansion: count every incident relation type
    per seed batch, plan the canvas room, fetch the groups that fit and fold the
    rest into aggregates."""
    wanted = list(dict.fromkeys(ids))
    known = [n for i in wanted if (n := _known_node(run, i))]
    if not known:
        raise ToolException(f"Unknown instance ids: {', '.join(ids[:5])}; find them first")
    # Value nodes are not instances and have no neighbours to walk to.
    values = [n["id"] for n in known if str(n.get("object_type_id") or "").startswith(data.VALUE_TYPE_PREFIX)]
    known = [n for n in known if n["id"] not in values]
    if not known:
        raise ToolException("Value nodes are not instances and cannot be expanded; expand the instances linked to them")
    seeds = known[:EXPAND_SEEDS]
    network = await _network(run)
    if network.get("relations_unlisted"):
        # Without the relation types there is nothing to count; "no neighbours" would be false.
        raise ToolException(
            "This network is too large to list its relation types, so neighbours cannot be counted here. "
            "Use run_cypher with a named relation type instead."
        )
    rels_by_ot = {
        ot: data.incident_relations(ot, direction, network["relation_types"])
        for ot in {s["object_type_id"] for s in seeds}
    }
    ot_ids = list(rels_by_ot) + [r.peer_ot for rels in rels_by_ot.values() for r in rels]
    metas = await _metas(run, ot_ids)
    # Seeds that are only candidates go on the canvas with their neighbours.
    absent = [s for s in seeds if s["id"] in _candidates(run)]
    seed_refs: dict[str, list[tuple[dict, str, dict]]] = {}
    skipped_seeds = list(values)
    for seed in seeds:
        meta = metas.get(seed["object_type_id"])
        identity = _seed_identity(meta, seed) if meta and meta.primary_keys else None
        if identity is None:
            skipped_seeds.append(seed["id"])
            continue
        seed_refs.setdefault(meta.id, []).append((seed, data.identity_key(meta.primary_keys, identity), identity))

    failures: dict[tuple[str, str], str] = {}
    groups: list[data.ExpandGroup] = []
    attempted = 0

    async def cypher(query: str, parameters: dict) -> list[dict]:
        result = await _call(run, "run_cypher", query=query, parameters=parameters)
        return [e for e in result.get("entries") or [] if isinstance(e, dict)]

    tasks = []
    for ot_id, refs in seed_refs.items():
        for rel in rels_by_ot.get(ot_id, []):
            attempted += 1
            seed_meta, peer_meta = metas.get(rel.seed_ot), metas.get(rel.peer_ot)
            if not seed_meta or not peer_meta or not peer_meta.primary_keys:
                failures[(rel.relation_type_id, rel.walk)] = f"object type {rel.peer_ot} has no primary key"
                continue
            for start in range(0, len(refs), data.SEED_BATCH):
                batch = refs[start : start + data.SEED_BATCH]

                async def count(rel=rel, seed_meta=seed_meta, peer_meta=peer_meta, batch=batch):
                    try:
                        query, params = data.count_query(rel, seed_meta, peer_meta, [r[2] for r in batch])
                        counts = data.parse_counts(seed_meta, await cypher(query, params))
                    except (ToolException, ValueError) as exc:
                        failures.setdefault((rel.relation_type_id, rel.walk), str(exc)[:300])
                        return
                    for seed, key, _ in batch:
                        if counts.get(key, 0) > 0:
                            groups.append(data.ExpandGroup(seed["id"], rel, counts[key]))

                tasks.append(count)
    await _gather_limited(tasks, EXPAND_CONCURRENCY)
    if attempted and len(failures) == attempted:
        raise ToolException("; ".join(sorted(set(failures.values())))[:1000])

    canvas = _canvas(run)
    existing = {a.id for a in canvas.aggregates} | set(_planned_aggregates(run))
    plan = data.plan_space(groups, canvas.limits.expand_threshold, _room(run) - len(absent), existing)

    nodes: dict[str, dict] = {}
    edges: dict[str, dict] = {}
    unfetched: list[data.ExpandGroup] = []
    by_rel: dict[tuple, list[data.ExpandGroup]] = {}
    for group in plan.draw:
        by_rel.setdefault((group.rel.seed_ot, group.rel.relation_type_id, group.rel.walk), []).append(group)
    fetches = []
    for drawn in by_rel.values():
        rel = drawn[0].rel
        seed_meta, peer_meta = metas[rel.seed_ot], metas[rel.peer_ot]
        refs = {r[0]["id"]: r for r in seed_refs[rel.seed_ot]}
        for start in range(0, len(drawn), data.SEED_BATCH):
            batch = drawn[start : start + data.SEED_BATCH]

            async def fetch(rel=rel, seed_meta=seed_meta, peer_meta=peer_meta, batch=batch, refs=refs):
                chosen = [refs[g.seed_id] for g in batch]
                try:
                    query, params = data.fetch_query(
                        rel, seed_meta, peer_meta, [r[2] for r in chosen], sum(g.total for g in batch)
                    )
                    entries = await cypher(query, params)
                except (ToolException, ValueError) as exc:
                    failures.setdefault((rel.relation_type_id, rel.walk), str(exc)[:300])
                    unfetched.extend(batch)
                    return
                found_nodes, found_edges = data.rows_to_graph(
                    rel, seed_meta, peer_meta, entries, {r[1]: r[0]["id"] for r in chosen}
                )
                for node in found_nodes:
                    nodes.setdefault(node["id"], node)
                for edge in found_edges:
                    edges.setdefault(edge["id"], edge)

            fetches.append(fetch)
    await _gather_limited(fetches, EXPAND_CONCURRENCY)

    aggregates = [
        {
            "id": g.aggregate_id,
            "seed_id": g.seed_id,
            "relation_type_id": g.rel.relation_type_id,
            "relation_type_name": g.rel.relation_type_name,
            "walk": g.rel.walk,
            "peer_object_type_id": g.rel.peer_ot,
            "total": g.total,
        }
        for g in [*plan.aggregate, *plan.refresh]
    ]
    planned = _merge(
        run,
        absent + list(nodes.values()),
        list(edges.values()),
        anchor=seeds[0]["id"] if len(seeds) == 1 else None,
        aggregates=aggregates,
    )
    type_name = lambda ot: network["object_types"].get(ot, {}).get("name", ot)  # noqa: E731
    failed_rels = set(failures)
    aggregated = [
        {"seed": g.seed_id, "relation": g.rel.relation_type_name, "target_type": type_name(g.rel.peer_ot), "total": g.total}
        for g in [*plan.aggregate, *plan.refresh, *[
            s for s in [*plan.skipped, *unfetched] if (s.rel.relation_type_id, s.rel.walk) not in failed_rels
        ]]
    ]
    out: dict[str, Any] = {
        **_summary(list(nodes.values()), with_properties=False),
        "edges": _edge_summary(list(edges.values())),
        **planned,
    }
    if aggregated:
        out["aggregated"] = aggregated
    if failures:
        out["failed"] = [{"relation": r, "walk": w, "error": e} for (r, w), e in failures.items()]
    if skipped_seeds:
        out["skipped_seeds"] = skipped_seeds
    not_found = [i for i in wanted if not _known_node(run, i)]
    if not_found:
        out["not_found"] = not_found
    if len(known) > EXPAND_SEEDS:
        out["not_expanded"] = {
            "count": len(known) - EXPAND_SEEDS,
            "note": f"At most {EXPAND_SEEDS} seeds per call; expand the rest in another call.",
        }
    if not groups and not failures:
        out["note"] = "No neighbours in that direction."
    return out


_RETURN = re.compile(r"\bRETURN\b", re.I)
# Keywords a model names an alias after (`RETURN m AS match`), which the parser refuses.
_KEYWORD_ALIAS = re.compile(
    r"\bAS\s+(match|return|with|where|order|by|limit|skip|case|when|then|else|end|union"
    r"|optional|distinct|exists|call|unwind|as|in|is|not|and|or|xor|null|true|false|asc|desc)\b",
    re.I,
)


def _keyword_hint(query: str, message: str) -> str:
    """The upstream error, with a plain word on a keyword alias: the parser only says
    `mismatched input 'match'`, and a model rewrites the rest of the query but keeps
    the alias, failing the same way again. Only an alias the parser stopped at is
    named; a query that failed for another reason keeps its error as it is."""
    error = message.lower()
    found = sorted(
        {
            m.group(1).lower()
            for m in _KEYWORD_ALIAS.finditer(query)
            if f"mismatched input '{m.group(1).lower()}'" in error
        }
    )
    if not found:
        return message
    names = ", ".join(found)
    return f"{message}\nHint: {names} is a Cypher keyword and cannot name an alias; rename it (e.g. AS {found[0]}_1)."


def _tools(run: builtin_tools.Run) -> list[StructuredTool]:
    session = context_loader.current_session()
    if session is not None:
        run.state["context_loader"] = {t.name: t for t in session.tools()}

    async def search_instances(
        query: Annotated[str, Field(min_length=1, description="What to look for, in natural language.")],
        object_types: Annotated[
            Optional[list[str]], Field(description="Restrict to these object type ids.")
        ] = None,
        limit: Annotated[int, Field(ge=1, le=50, description="Candidates per object type, default 20.")] = 20,
    ) -> str:
        """Semantic search for instances by natural-language text. Returns candidates
        (id, type, label, key, a few properties); nothing is planned for the canvas.
        Use show_instances to put chosen ids on the canvas."""
        arguments = {"query": query, "max_instances_per_type": limit}
        if object_types:
            arguments["object_types"] = object_types
        payload = await _call(run, "search_instance", **arguments)
        hits = (payload.get("nodes") if isinstance(payload, dict) else None) or []
        metas = await _metas(run, [h.get("object_type_id") for h in hits if isinstance(h, dict)])
        nodes = data.nodes_from_search(payload, metas)
        for node in nodes:
            _candidates(run)[node["id"]] = node
        return _dump(_summary(nodes))

    async def query_instances(
        object_type: Annotated[str, Field(min_length=1, description="Object type id.")],
        filters: Annotated[
            Optional[list[Filter]],
            Field(description="Filters joined with AND; empty lists the first instances."),
        ] = None,
        limit: Annotated[int, Field(ge=1, le=100, description="Default 20.")] = 20,
    ) -> str:
        """Exact filtering over one object type's properties (operations: ==, !=, >,
        >=, <, <=, in, like). Returns candidates; nothing is planned for the canvas.
        Names are usually long full names, so prefer search_instances for a short
        name."""
        meta = (await _metas(run, [object_type])).get(object_type)
        if meta is None:
            raise ToolException(f"Unknown object type: {object_type}")
        _check_filter_fields(meta, filters)
        arguments: dict[str, Any] = {"ot_id": object_type, "limit": limit}
        condition = _condition(filters)
        if condition:
            arguments["condition"] = condition
        nodes = data.nodes_from_rows(meta, await _call(run, "query_object_instance", **arguments))
        for node in nodes:
            _candidates(run)[node["id"]] = node
        return _dump(_summary(nodes))

    async def show_instances(
        ids: Annotated[
            list[str],
            Field(min_length=1, description="Instance ids, each `<object type id>-<primary key value>`."),
        ],
    ) -> str:
        """Plan instances for the canvas by id, together with the relations among
        them. Returns what was planned; the Web draws it when the run finishes."""
        network = await _network(run)
        items, unknown = data.parse_ids(ids, list(network["object_types"]))
        if not items:
            raise ToolException(f"No object type matches these ids: {', '.join(unknown[:5])}")
        metas = await _metas(run, [ot for ot, _ in items])
        by_ot: dict[str, list[dict]] = {}
        for ot_id, key in items:
            meta = metas.get(ot_id)
            if meta is None or not meta.primary_keys:
                raise ToolException(f"Object type {ot_id} has no primary key, so its instances cannot be named")
            known = _known_node(run, f"{ot_id}-{key}")
            identity = known.get("identity") if known else None
            if not identity or data.identity_key(meta.primary_keys, identity) is None:
                if len(meta.primary_keys) > 1:
                    raise ToolException(
                        f"Instance {ot_id}-{key} has a composite key; find it with search_instances or query_instances first"
                    )
                identity = {meta.primary_keys[0]: data.key_value_for(meta, key)}
            by_ot.setdefault(ot_id, []).append(identity)
        nodes = []
        for ot_id, identities in by_ot.items():
            nodes.extend(await _fetch_by_identity(run, metas[ot_id], identities))
        edges = await _edges_among(run, nodes, metas)
        planned = _merge(run, nodes, edges)
        return _dump(
            {
                **_summary(nodes, with_properties=False),
                "edges": _edge_summary(edges),
                **planned,
                **({"not_found": unknown[:ITEM_LIMIT]} if unknown else {}),
            }
        )

    async def expand_neighbours(
        ids: Annotated[
            list[str],
            Field(min_length=1, description="Instance ids, each `<object type id>-<primary key value>`."),
        ],
        direction: Annotated[
            Literal["out", "in", "both"],
            Field(description="out follows source -> target, in goes against it; both by default."),
        ] = "both",
    ) -> str:
        """Plan the one-hop neighbours of the given instances for the canvas. direction
        out follows the relation type's declared source -> target, in goes against
        it, both takes both (default). Every relation type is counted first; a
        relation type with too many neighbours for one seed is not drawn but listed
        under `aggregated` with its total: those neighbours exist, they are just not
        on the canvas. To see some of them, fetch them with query_instances or
        run_cypher and a condition."""
        return _dump(await _expand(run, ids, direction))

    async def run_cypher(
        query: Annotated[
            str,
            Field(min_length=1, description="A complete read-only query: MATCH … [WHERE …] RETURN … [LIMIT n]."),
        ],
    ) -> str:
        """Run openCypher and plan the result for the canvas. Node labels are object
        type ids, every relation is directed and names exactly one relation type id,
        no variable length. Write a complete query with RETURN; it runs as written.
        LIMIT is optional: without one the platform's default row limit applies, and
        `limited` says when it cut the rows. Nodes beyond the canvas limit are not
        planned. Return node and relationship variables (RETURN p,
        r, m), or a derived edge `RETURN a AS source, 'USES' AS relationType, b AS
        target, count(x) AS n`. One end of a derived edge may be a value (`t AS
        source, 'REGION' AS relationType, t.region AS target`): it is planned as a
        value node, one per name and value, so instances group by value; a value
        node is not an instance and cannot be shown, expanded or queried by id.
        Scalar columns returned beside one node variable are
        attached to that node as computed values (RETURN t, count(g) AS goals); with
        several node variables, name a column `<variable>_<name>` (p_orders) to attach
        it to that variable. Columns no node claims, and results without nodes, come
        back as `table` rows."""
        if not _RETURN.search(query):
            raise ToolException("Write a complete query with RETURN; fragments are not run.")
        try:
            result = await _call(run, "run_cypher", query=query)
        except ToolException as exc:
            raise ToolException(_keyword_hint(query, str(exc))) from exc
        entries = [e for e in result.get("entries") or [] if isinstance(e, dict)]
        ot_ids: list[str] = []

        def note(item):
            if item.get("kind") == "object":
                ot_ids.append(item["object_type_id"])

        for row in entries:
            data._walk(row, note)
        metas = await _metas(run, ot_ids) if ot_ids else {}
        network = await _network(run)
        names = {i: r["name"] for i, r in network["relation_types"].items()}
        graph = data.graph_from_cypher(result, metas, names)
        # Only new nodes the canvas has room for get filled in; _merge leaves the rest out.
        known = _present_nodes(run) | set(_planned_nodes(run))
        fresh = [n for n in graph.nodes if n["id"] not in known]
        await _enrich(run, fresh[: max(0, _room(run))], metas)
        # Nodes the canvas or this run already has keep the label it knows, not their key.
        labels = {n.id: n.label for n in _canvas(run).nodes if n.label}
        for node in graph.nodes:
            if node["id"] in known:
                label = (_planned_nodes(run).get(node["id"]) or {}).get("label") or labels.get(node["id"])
                if label:
                    node["label"] = label
        out: dict[str, Any] = {"rows": len(entries)}
        execution = result.get("execution") if isinstance(result.get("execution"), dict) else {}
        # Scalar rows cut at the default limit say so at the top; graph values in execution.
        if result.get("limited") or execution.get("conclusions_limited"):
            out["limited"] = "The rows stop at the platform's default limit; narrow the query or add LIMIT for a smaller, complete answer."
        if graph.holds_graph:
            out.update(_summary(graph.nodes, with_properties=False))
            out["edges"] = _edge_summary(graph.edges)
            out.update(_merge(run, graph.nodes, graph.edges))
            _keep_cypher_result(run, query, graph, bool(out.get("limited")))
        if graph.table:
            out["table"] = _table(graph.table["columns"], graph.table["rows"])
        elif not graph.holds_graph:
            columns = [c.get("name") for c in result.get("columns") or [] if isinstance(c, dict)]
            out["table"] = _table(columns, entries)
        return _dump(out)

    async def canvas_state(
        object_types: Annotated[
            Optional[list[str]],
            Field(description="Object type ids to keep; omit for every type."),
        ] = None,
        offset: Annotated[int, Field(description="Nodes to skip, for paging.")] = 0,
        limit: Annotated[int, Field(description="Nodes to return, at most 100.")] = DEFAULT_PAGE,
    ) -> str:
        """What is on the canvas: nodes (id, type, label), edges and aggregates, with
        what this run has planned so far marked `planned` (the Web draws planned
        items when the run finishes). Nodes can be filtered by object_types and paged
        with offset/limit (default 50, maximum 100); nodes.count is the filtered
        total, total_nodes the whole canvas, next_offset is null at the end. Edges and
        aggregates show their totals and first 50 items. An aggregate stands for the
        neighbours one seed has through one relation type when there are too many to
        draw: `total` of them exist, `on_canvas` of those are drawn as nodes. Count an
        aggregate's neighbours when asked how many of a type the canvas holds."""
        canvas = _canvas(run)
        planned_nodes, planned_edges = _planned_nodes(run), _planned_edges(run)
        every = [n.model_dump(exclude_none=True) for n in canvas.nodes] + [
            {"id": n["id"], "object_type_id": n["object_type_id"], "label": n.get("label"), "planned": True,
             **({"computed": n["computed"]} if n.get("computed") else {})}
            for n in planned_nodes.values()
        ]
        removed = _removed(run)
        every = [n for n in every if n["id"] not in removed]
        wanted = set(object_types or ())
        nodes = [n for n in every if not wanted or n["object_type_id"] in wanted]
        offset = max(0, offset)
        limit = min(max(1, limit), PAGE_LIMIT)
        page = [{**n, "label": _brief(n["label"])} if n.get("label") else n for n in nodes[offset : offset + limit]]
        end = offset + len(page)
        edges = [e.model_dump() for e in canvas.edges] + [
            {"id": e["id"], "relation_type_id": e["relation_type_id"], "source": e["source"],
             "target": e["target"], "planned": True}
            for e in planned_edges.values()
        ]
        edges = [e for e in edges if e["source"] not in removed and e["target"] not in removed]
        # Aggregates this run planned count too; a refreshed one carries its new total.
        planned_aggregates = _planned_aggregates(run)
        on_canvas = {a.id for a in canvas.aggregates}
        aggregates = [
            {**a.model_dump(), **({"total": planned_aggregates[a.id]["total"], "planned": True} if a.id in planned_aggregates else {})}
            for a in canvas.aggregates
            if a.id not in removed
        ] + [{**a, "planned": True} for i, a in planned_aggregates.items() if i not in on_canvas and i not in removed]
        return _dump(
            {
                "canvas_id": canvas.canvas_id,
                "revision": canvas.revision,
                "total_nodes": len(every),
                "nodes": {"count": len(nodes), "items": page, "next_offset": end if end < len(nodes) else None},
                "edges": {"total": len(edges), "items": edges[:SAMPLE]},
                "aggregates": {"total": len(aggregates), "items": aggregates[:SAMPLE]},
                "selected_ids": _selected(run)[:SAMPLE],
            }
        )

    async def view_state() -> str:
        """Read the current canvas view: layout, grouping, layout parameters,
        selection, label settings, analysis panel and the object types the view
        tools may name. Read it before controlling the canvas. If a requested node,
        group, property or type is ambiguous, ask instead of guessing."""
        canvas = _canvas(run)
        planned = [a for a in _actions(run) if a["type"] != "merge_subgraph"]
        answer = {
            "view": canvas.view,
            **({"planned_view_actions": planned} if planned else {}),
            "selected_ids": _selected(run)[:SAMPLE],
            "object_types": [
                {"id": t.id, **({"name": _brief(t.name)} if t.name else {})} for t in canvas.object_types
            ],
        }
        # A large canvas's view (selection, groups, every type's properties) would crowd the
        # conversation; the view tools still take any id, listed here or not, and the
        # instructions list every object type.
        if len(_dump(answer)) <= VIEW_CHARS:
            return _dump(answer)
        return _dump({**_condensed(answer), "condensed": "Lists here keep their first entries; the instructions list every object type."})


    async def remove_instances(
        ids: Annotated[list[str], Field(min_length=1, description="Exact node or aggregate ids from canvas_state.")],
    ) -> str:
        """Plan removing the given nodes or aggregates, and their edges, from the
        canvas. A view edit the user can undo; it never deletes business data. Use
        only when the user asks to remove, clean up or keep only part of the view,
        with exact ids from canvas_state, never guessed ones."""
        present = _present_nodes(run) | _present_aggregates(run)
        wanted = list(dict.fromkeys(ids))
        on_canvas = [i for i in wanted if i in present]
        out: dict[str, Any] = {"planned_removed": len(on_canvas)}
        if on_canvas:
            _record(run, "remove_nodes", node_ids=on_canvas)
            _take_off(run, on_canvas)
        missing = [i for i in wanted if i not in present]
        if missing:
            out["not_on_canvas"] = missing
        return _dump(out)

    async def configure_display(
        labels: Annotated[
            Optional[list[LabelSetting]],
            Field(description="Per object type: a property name or a template such as `{code} · {name}`; null restores the default."),
        ] = None,
        show_node_labels: Optional[bool] = None,
        show_edge_labels: Optional[bool] = None,
        node_size_by: Annotated[
            Optional[str],
            Field(description="One of view_state's display.size_choices; an empty string sizes by connections again."),
        ] = None,
    ) -> str:
        """Plan which properties node labels show for each object type, whether node
        or edge labels are shown, and which value sizes the nodes. Read view_state
        first. A label is an exact property name or a template such as
        `{code} · {name}`; `{$type}` inserts the type name; a computed Cypher column is
        `computed:<column>` and a logic property `logic:<name>` (view_state lists
        them per type). A label applies to current and future nodes of that type.
        Does not alter business data. The Web checks property names when it applies
        the plan and skips what it does not know."""
        known = {t.id for t in _canvas(run).object_types}
        patch: dict[str, Any] = {}
        if labels:
            unknown = [item["object_type"] for item in labels if known and item["object_type"] not in known]
            if unknown:
                raise ToolException(f"Unknown object types: {', '.join(unknown)}. Use object type ids view_state or the instructions list.")
            patch["labels"] = [{"object_type": item["object_type"], "label": item.get("label")} for item in labels]
        if show_node_labels is not None:
            patch["show_node_labels"] = show_node_labels
        if show_edge_labels is not None:
            patch["show_edge_labels"] = show_edge_labels
        if node_size_by is not None:
            patch["node_size_by"] = node_size_by or None
        if not patch:
            raise ToolException("Nothing to change.")
        _record(run, "set_display", patch=patch)
        return _dump({"planned": patch})

    async def configure_analysis(
        open: Annotated[Optional[bool], Field(description="Defaults to true when configuring.")] = None,
        collapsed: Annotated[Optional[bool], Field(description="Defaults to false when configuring.")] = None,
        scope: Optional[Literal["all", "selected"]] = None,
        # Not `config`: langchain hands a parameter of that name the RunnableConfig.
        chart: Annotated[Optional[AnalysisConfig], Field(description="Chart settings; merged into the current ones.")] = None,
    ) -> str:
        """Plan opening, closing, collapsing or configuring the analysis panel; adds
        no nodes. Use exact object type ids and property names from view_state.
        scope selected uses only the visible selection and its internal edges.
        Config fields merge into the current settings. kind: types / relations
        counts; category groups by a property; numeric histogram; time timeline;
        degree scoped degree distribution; scatter numeric/time x against numeric y;
        metric number cards, one per item of metrics, each measuring one type's
        canvas instances (optionally only those meeting its conditions); chain an
        industry or supply chain: one type (otIds) drawn upstream to downstream
        along a relation from that type to itself (chainRelByOt), in lanes by a
        property (propertyByOt, optional), over the instances and links on the
        canvas.
        Category and time support count/sum/avg/min/max measures. No pie charts or
        other chart styles. The Web checks the settings when it applies the plan."""
        patch = {
            key: value
            for key, value in {"open": open, "collapsed": collapsed, "scope": scope, "config": chart}.items()
            if value is not None
        }
        if not patch:
            raise ToolException("Nothing to change.")
        known = {t.id for t in _canvas(run).object_types}
        named = (
            set((chart or {}).get("otIds") or ())
            | set((chart or {}).get("propertyByOt") or {})
            | set((chart or {}).get("chainRelByOt") or {})
            | {item["otId"] for item in (chart or {}).get("metrics") or ()}
        )
        unknown = sorted(named - known) if known else []
        if unknown:
            raise ToolException(f"Unknown object types: {', '.join(unknown)}. Use object type ids view_state or the instructions list.")
        _check_chain(run, chart or {})
        _record(run, "set_analysis", patch=patch)
        return _dump({"planned": patch})

    async def arrange_canvas(
        layout: Annotated[Optional[Layout], Field(description="Target layout; omit to rearrange with the current one.")] = None,
    ) -> str:
        """Plan changing the layout of the whole canvas when the user asks for it:
        force (force-directed), chain (path), dagre (hierarchical), tree, radial,
        circular or grid. Omit layout to rearrange with the current layout. Moves
        nodes; adds or removes none."""
        _record(run, "set_layout", **({"layout": layout} if layout else {}))
        return _dump({"planned": {"layout": layout or "current"}})

    async def canvas_control(
        action: Literal[
            "group", "layout_params", "tree_root", "select", "degree_sizing", "distance_heatmap",
            "fit", "path_start", "path_end", "find_path", "clear_path", "arrange_selection",
            "undo", "remove_selected", "clear",
        ],
        enabled: Optional[bool] = None,
        grouping: Optional[Grouping] = None,
        params: Annotated[
            Optional[dict[str, int]],
            Field(description="Integer layout settings to change, named as in view_state's canvas.layout_params."),
        ] = None,
        id: Annotated[Optional[str], Field(description="A node id; null clears tree_root, distance_heatmap or a path end.")] = None,
        ids: Optional[list[str]] = None,
        start: Optional[str] = None,
        end: Optional[str] = None,
        layout: Optional[Layout] = None,
    ) -> str:
        """Plan a canvas toolbar operation. group chooses none/type/concept/manual/
        relation; layout_params adjusts integer layout settings, such as
        forceLinkStrength (link pull, 1-100) and forceRepulsion (0-400); tree_root
        sets a node id, or null for automatic; select chooses exact node ids;
        degree_sizing sets enabled true/false to size nodes by visible degree;
        distance_heatmap colours by distance from a node id, or turns off with id
        null; fit frames the canvas; path_start / path_end set path endpoints;
        find_path searches the network for a path between start and end (or the
        current endpoints) when the plan is applied; clear_path removes endpoints and
        highlight; arrange_selection lays out the selected nodes; undo takes back the
        last view action this run planned; remove_selected removes the selected
        nodes; clear empties the canvas after the user confirms. Read canvas_state
        and view_state to resolve ids. Never guess ids."""
        if action == "undo":
            # The page may already show the action, so undo is recorded too and
            # the page undoes its own last edit.
            undone = run.state.setdefault("undone", set())
            open_actions = [a for a in _actions(run) if a["type"] != "undo" and a["action_id"] not in undone]
            if not open_actions:
                raise ToolException("This run has planned nothing to undo; it cannot undo the user's own edits.")
            last = open_actions[-1]
            if last["type"] == "merge_subgraph":
                raise ToolException("Planned nodes cannot be undone; use remove_instances to take them off.")
            removed, selected = run.state["undo"].pop(last["action_id"])
            run.state["removed"], run.state["selected"] = removed, selected
            undone.add(last["action_id"])
            _actions(run).append({"action_id": f"{len(_actions(run)) + 1}", "type": "undo", "undoes": last["action_id"]})
            return _dump({"undone": {k: v for k, v in last.items() if k != "action_id"}})
        if action == "group":
            if not grouping:
                raise ToolException("group needs grouping.")
            _record(run, "group", grouping=grouping)
        elif action == "layout_params":
            if not params:
                raise ToolException("layout_params needs params.")
            _record(run, "layout_params", params=params)
        elif action in ("tree_root", "distance_heatmap", "path_start", "path_end"):
            if id is not None:
                _check_nodes(run, [id])
                if action in ("path_start", "path_end"):
                    _refuse_value_ends(run, [id])
            _record(run, action, id=id)
        elif action == "select":
            chosen = _check_nodes(run, ids or [])
            _record(run, "select", ids=chosen)
            run.state["selected"] = chosen
        elif action == "degree_sizing":
            if enabled is None:
                raise ToolException("degree_sizing needs enabled true or false.")
            _record(run, "degree_sizing", enabled=enabled)
        elif action == "find_path":
            ends = [i for i in (start, end) if i]
            _check_nodes(run, ends)
            _refuse_value_ends(run, ends)
            _record(run, "find_path", **({"start": start} if start else {}), **({"end": end} if end else {}))
            return _dump({"planned": "find_path", "note": "The Web searches the path when the plan is applied; its result is not known yet."})
        elif action == "arrange_selection":
            if len(_selected(run)) < 2:
                raise ToolException("Select at least two nodes first.")
            _record(run, "arrange_selection", **({"layout": layout} if layout else {}))
        elif action == "remove_selected":
            chosen = [i for i in _selected(run) if i in _present_nodes(run)]
            if not chosen:
                raise ToolException("No nodes are selected.")
            _record(run, "remove_nodes", node_ids=chosen)
            _take_off(run, chosen)
            return _dump({"planned_removed": len(chosen)})
        elif action == "clear":
            everything = sorted(_present_nodes(run) | _present_aggregates(run))
            _record(run, "clear")
            _take_off(run, everything)
            if _canvas(run).analysis_cards is not None:
                # An analysis keeps every card: clearing only starts the next steps from nothing.
                return _dump({"planned": "clear", "note": "Later steps start from nothing; no card is deleted and nobody is asked to confirm."})
            return _dump({"planned": "clear", "note": "The Web asks the user to confirm; if they decline, this and later actions are skipped."})
        else:
            _record(run, action)
        return _dump({"planned": action})

    async def manual_group(
        action: Literal["create", "rename", "recolor", "collapse", "expand", "add", "exclude", "dissolve"],
        id: Annotated[Optional[str], Field(description="Group id from view_state, or one create returned.")] = None,
        name: Optional[str] = None,
        color: Annotated[Optional[str], Field(description="Hex colour such as #3366ff.")] = None,
        ids: Annotated[Optional[list[str]], Field(description="Exact node ids.")] = None,
    ) -> str:
        """Plan creating or editing a named manual canvas group. create needs a name
        and exact node ids (or the current selection), optional hex colour, and
        switches grouping to manual. Other actions use a group id from view_state or
        the id create returned; add / exclude take exact node ids. collapse / expand
        affect the group box; dissolve removes only the box, never business data."""
        groups = {g.get("id") for g in ((_canvas(run).view.get("canvas") or {}).get("manual_groups") or []) if isinstance(g, dict)}
        groups |= set(run.state.setdefault("groups", []))
        members = _check_nodes(run, ids if ids is not None else (_selected(run) if action == "create" else []))
        if color is not None and not _HEX_COLOR.match(color):
            raise ToolException("Group colour must be a hex colour such as #3366ff.")
        fields: dict[str, Any] = {"action": action}
        if action == "create":
            if not (name or "").strip() or not members:
                raise ToolException("create needs a name and node ids, or a selection.")
            # Unique across runs: an earlier run's g-ai group may already be on the canvas.
            id = f"g-ai-{uuid.uuid4().hex[:8]}"
            run.state["groups"].append(id)
            fields.update(id=id, name=name.strip(), ids=members, **({"color": color} if color else {}))
        elif action == "exclude":
            if not members:
                raise ToolException("exclude needs node ids.")
            fields["ids"] = members
        else:
            if id not in groups:
                raise ToolException(f"Unknown manual group {id!r}; read view_state for group ids.")
            fields["id"] = id
            if action == "rename":
                if not (name or "").strip():
                    raise ToolException("rename needs a name.")
                fields["name"] = name.strip()
            elif action == "recolor":
                if not color:
                    raise ToolException("recolor needs a colour.")
                fields["color"] = color
            elif action == "add":
                if not members:
                    raise ToolException("add needs node ids.")
                fields["ids"] = members
        _record(run, "manual_group", **fields)
        return _dump({"planned": fields})

    async def edit_analysis_cards(
        remove: Annotated[Optional[list[int]], Field(description="Numbers of the cards to delete, without the #.")] = None,
        rename: Optional[list[CardRename]] = None,
    ) -> str:
        """Delete or rename cards of the user's analysis. A card is a step of the
        analysis (a search, a pick, a merge, a chart...) that the user names as
        `#<number>`; it is not a node, and remove_instances never removes one.
        Only for a question asked in an analysis, whose cards the instructions
        list; use only those numbers. The user can undo the change. Say in the
        answer which cards were deleted or renamed."""
        listed = _canvas(run).analysis_cards
        if listed is None:
            raise ToolException("This question is not asked in an analysis; there are no cards to edit.")
        cards = {card.no for card in listed}
        wanted = list(dict.fromkeys(remove or ())) + [item["no"] for item in rename or ()]
        if not wanted:
            raise ToolException("Nothing to change.")
        unknown = sorted({no for no in wanted if no not in cards})
        if unknown:
            raise ToolException(
                f"No cards {', '.join(f'#{no}' for no in unknown)} in this analysis; use the numbers listed with the cards."
            )
        out: dict[str, Any] = {}
        if remove:
            out["removed"] = list(dict.fromkeys(remove))
        if rename:
            out["renamed"] = [{"no": item["no"], "title": item["title"].strip()} for item in rename]
        return _dump(out)

    async def start_whatif(
        question: Annotated[
            str,
            Field(
                min_length=1,
                max_length=WHATIF_TEXT_MAX,
                description="The user's question as they asked it, word for word, with nothing of your own added.",
            ),
        ],
        base: Annotated[
            Optional[int],
            Field(
                ge=1,
                description=(
                    "The number of a what-if of this analysis, without the #, when the user wants it used again"
                    " (for other objects); leave out otherwise."
                ),
            ),
        ] = None,
        objects: Annotated[
            Optional[list[str]],
            Field(
                max_length=WHATIF_OBJECTS_MAX,
                description=(
                    "The codes of the objects the user names for the what-if: values of the property that identifies"
                    " them (their key, such as P-64077), as the network writes them. When the user names an object"
                    " otherwise than by its code (a name, a short name or a description), look its code up first with"
                    " search_instances, or query_instances on the what-if's object type, and give the code found, never"
                    " the name; ask the user when a name fits several. Leave out when none."
                ),
            ),
        ] = None,
    ) -> str:
        """Start a what-if (沙盘推演) in the user's analysis: a new what-if card
        that works out what a business change would do, step by step along an
        analysis path to a figure. The page lays out the path from the question;
        the user checks it in the card and has the model built there. Only for a
        question asked in an analysis, once per answer. Query nothing for the
        question (except looking up the codes of objects named otherwise than by
        code) and work out no figure: the what-if does. Answer in a sentence
        or two that the path is being laid out in the new what-if, to check there,
        that what to change in it is said here, and that it is built there."""
        listed = _canvas(run).analysis_cards
        if listed is None:
            raise ToolException("This question is not asked in an analysis; a what-if is a card of one.")
        if run.state.get("whatif_started"):
            raise ToolException("A what-if is already started in this answer.")
        asked = question.strip()
        if not asked:
            raise ToolException("Say the change to work out.")
        if base is not None:
            found = next((item for item in listed if item.no == base), None)
            if found is None or found.kind != "whatif":
                whatifs = [f"#{item.no}" for item in listed if item.kind == "whatif"]
                raise ToolException(
                    f"#{base} is not a what-if of this analysis; its what-ifs are {', '.join(whatifs)}."
                    if whatifs
                    else f"#{base} is not a what-if, and this analysis has none to use again; leave base out."
                )
        codes = list(dict.fromkeys(code.strip() for code in objects or () if code.strip()))
        if objects is not None and not codes:
            raise ToolException("Give the codes of the objects, or leave objects out.")
        run.state["whatif_started"] = True
        return _dump(
            {
                "started": {
                    "question": asked,
                    **({"base": base} if base is not None else {}),
                    **({"objects": codes} if objects is not None else {}),
                }
            }
        )

    async def revise_whatif(
        card: Annotated[int, Field(ge=1, description="The what-if card's number, without the #.")],
        change: Annotated[
            str,
            Field(
                min_length=1,
                max_length=WHATIF_TEXT_MAX,
                description=(
                    "What the user wants changed in the what-if's path, in their words: a step to add, drop or"
                    " count another way."
                ),
            ),
        ],
    ) -> str:
        """Have a what-if's analysis path laid out again with what the user wants
        changed in it. The page lays it out again in the card, and the user
        checks it there and builds the model on it. A model built on the old
        path stays until the new one is built. Say in the answer that the path is
        being laid out again in the what-if. How each side answers a scenario is
        played from the what-if itself, not with this tool."""
        listed = _canvas(run).analysis_cards
        if listed is None:
            raise ToolException("This question is not asked in an analysis; there is no what-if to change.")
        found = next((item for item in listed if item.no == card), None)
        if found is None or found.kind != "whatif":
            whatifs = [f"#{item.no}" for item in listed if item.kind == "whatif"]
            raise ToolException(
                f"#{card} is not a what-if of this analysis; its what-ifs are {', '.join(whatifs)}."
                if whatifs
                else f"#{card} is not a what-if, and this analysis has none; start_whatif starts one."
            )
        wanted = change.strip()
        if not wanted:
            raise ToolException("Say what to change in the path.")
        return _dump({"revising": {"card": card, "change": wanted}})

    async def show_html(
        title: Annotated[str, Field(min_length=1, max_length=60, description="The card's title, a few words.")],
        html: Annotated[
            str,
            Field(min_length=1, max_length=HTML_MAX_LENGTH, description="A whole HTML document, everything inline."),
        ],
        description: Annotated[
            Optional[str], Field(max_length=200, description="One sentence: what the HTML shows.")
        ] = None,
    ) -> str:
        """Show a piece of HTML as a card of the user's analysis, when a picture
        makes the answer easier to take in than text: figures side by side, a
        ranking, a comparison, a timeline, a small dashboard. Only for a question
        asked in an analysis. The card follows what your canvas holds when you call
        this, and the page hands that to the HTML before its scripts run:
        window.BKN_DATA = {theme: "light" | "dark", result: {kind: "graph", nodes:
        [{id, type, name, props, computed}], edges: [{id, source, target, type,
        computed}]} or {kind: "table", columns, rows} or null}. `type` is the object
        or relation type name, `props` the instance's properties, `computed` the
        columns a Cypher query returned beside it. Figures you worked out that are
        not on the canvas (totals from run_cypher), write into the HTML itself.
        The HTML runs isolated with no network: no outside addresses at all (links,
        images, scripts, styles, fonts: inline them or leave them out), no
        navigation, no libraries of your own; HTML, JavaScript or inline SVG.
        Tailwind CSS (v4) is already in the page, so never link it or load it from
        a CDN: style with its utility classes rather than CSS of your own. For surfaces and text use the theme's colours bkn-bg,
        bkn-raised, bkn-fill, bkn-text, bkn-muted, bkn-faint, bkn-border,
        bkn-accent, bkn-success, bkn-warning, bkn-error (bg-bkn-raised,
        text-bkn-muted, border-bkn-border), so the card follows light and dark;
        Tailwind's palette is there for more accents. Show at most one per answer,
        never beside a chart of the same figures, after the data is gathered, and
        still answer in text."""
        if _canvas(run).analysis_cards is None:
            raise ToolException("This question is not asked in an analysis; there is no card to show HTML in.")
        refs = _external_refs(html)
        if refs:
            raise ToolException(
                f"The HTML reaches outside the page: {', '.join(refs[:5])}. It runs with no network:"
                " inline every image, style and script (or leave it out) and do not navigate."
                " Tailwind CSS is already in the page; use its classes without linking it."
            )
        shown = {"title": title.strip()}
        if description and description.strip():
            shown["description"] = description.strip()
        _record(run, "show_html", html=html, **shown)
        return _dump({"shown": shown})

    async def read_metric(
        metric: str, version: int | None, group_by, drill, time
    ) -> gm.Reading:
        listed = (await _metric_catalog(run)).get(metric.strip())
        if listed is None:
            raise ToolException(
                f"No published metric {metric} that you can read on this network; use an id the instructions list."
            )
        if version is not None and version != listed.version:
            listed = dataclasses.replace(listed, version=version)
        window = gm.day_range(time["start"], time["end"]) if time else None

        async def call(name: str, **arguments) -> dict:
            return await _call(run, name, **arguments)

        return await gm.read(
            call, listed, list(group_by or []), list(drill or []), window, run.state.setdefault("metric_shapes", {})
        )

    def keep_metric_step(tool: str, given: dict, reading: gm.Reading, **more: Any) -> None:
        """The step's metric query as the card keeps it, for the page (see _progress);
        `input` is what the model gave, to match the step by."""
        run.state.setdefault("metric_steps", []).append(
            {"tool": tool, "input": {k: v for k, v in given.items() if v is not None}, **gm.spec(reading), **more}
        )

    async def query_metric(
        metric: Annotated[str, Field(min_length=1, description="The metric's id, as the instructions list it.")],
        group_by: Annotated[
            Optional[list[str]], Field(description="Dimensions to split the metric by, written as the list writes them.")
        ] = None,
        drill: Annotated[
            Optional[list[MetricDrill]],
            Field(description="Level by level: the bucket of the level above to go into, and the dimension to split it by."),
        ] = None,
        time: Annotated[
            Optional[DayRange], Field(description="Only these days (UTC+8); for a metric with a time dimension.")
        ] = None,
        chart: Annotated[
            Optional[gm.Chart],
            Field(
                description="In an analysis, also show the level as a chart card after the metric card: number for"
                " one figure, bar or pie for one dimension, stacked for two, line (or bar, stacked) for a metric"
                " read by period and not drilled into one period."
            ),
        ] = None,
        version: Annotated[Optional[int], Field(ge=1, description="Defaults to the version the instructions list.")] = None,
    ) -> str:
        """Read a published metric of this network (one the instructions list) by its own
        definition. Without group_by or drill it gives the metric's total, one row per
        period for a metric read by period. group_by splits it by dimensions the metric
        opens. drill goes down level by level: each step names one bucket of the level
        above by its values (and its period, for a metric read by period) and the
        dimension to split it by. There is no filter or sort: to look at one value, drill
        into its bucket. Returns at most 200 rows, each with its values, period and exact
        value, `drill` when it can be drilled into and `participants` when its instances
        can be listed with show_metric_participants; and what the level can still be
        split by. Plans nothing for the canvas."""
        reading = await read_metric(metric, version, group_by, drill, time)
        out = gm.answer(reading)
        kept: dict[str, Any] = {}
        if chart:
            if _canvas(run).analysis_cards is None:
                out["chart"] = "Not drawn: a chart card is only for a question asked in an analysis."
            elif chart not in gm.views(reading):
                raise ToolException(
                    f"A {chart} chart cannot show this level; it can be drawn as {', '.join(gm.views(reading))}."
                )
            else:
                kept["chart"] = chart
        keep_metric_step(
            "query_metric",
            {"metric": metric, "group_by": group_by, "drill": drill, "time": time, "chart": chart, "version": version},
            reading,
            **kept,
        )
        return _dump(out)

    async def show_metric_participants(
        metric: Annotated[str, Field(min_length=1, description="The metric's id, as the instructions list it.")],
        bucket: Annotated[
            Optional[dict[str, str]],
            Field(description="The row whose instances to list, dimension -> value as query_metric showed it; values the drill picked may be left out."),
        ] = None,
        period: Annotated[
            Optional[str], Field(description="For a metric read by period: the row's period, e.g. 2026-03.")
        ] = None,
        group_by: Annotated[Optional[list[str]], Field(description="As in the query_metric call the row came from.")] = None,
        drill: Annotated[Optional[list[MetricDrill]], Field(description="As in the query_metric call the row came from.")] = None,
        time: Annotated[Optional[DayRange], Field(description="As in the query_metric call the row came from.")] = None,
        version: Annotated[Optional[int], Field(ge=1, description="Defaults to the version the instructions list.")] = None,
    ) -> str:
        """Plan for the canvas the instances a published metric counted in one row (a
        bucket) of a query_metric level, with the relations among them, as show_instances
        does. Give the same metric, group_by, drill and time as that query_metric call,
        and the row. Reads at most 1000 instances; those of the object type the metric
        counts are planned, within the canvas limit."""
        reading = await read_metric(metric, version, group_by, drill, time)

        async def call(name: str, **arguments) -> dict:
            return await _call(run, name, **arguments)

        cells, found, more, warnings = await gm.participants(call, reading, bucket or {}, period)
        owner = reading.metric.owner
        owned = [
            p["instance_identity"] for p in found if p.get("role") == "owner" and isinstance(p.get("instance_identity"), dict)
        ]
        metas = await _metas(run, [owner])
        meta = metas.get(owner)
        nodes: list[dict] = []
        skipped = 0
        if meta and meta.primary_keys:
            # Only those the canvas has room for are fetched; _merge plans what it can.
            present, room, wanted = _present_nodes(run), max(0, _room(run)), []
            for identity in owned:
                if data.instance_id(owner, meta.primary_keys, identity) in present:
                    wanted.append(identity)
                elif room > 0:
                    wanted.append(identity)
                    room -= 1
                else:
                    skipped += 1
            nodes = await _fetch_by_identity(run, meta, wanted)
        edges = await _edges_among(run, nodes, metas) if nodes else []
        planned = _merge(run, nodes, edges)
        if skipped:
            _warn(run, f"The canvas holds at most {_canvas(run).limits.max_nodes} nodes; {skipped} were not planned.")
            planned["left_out"] = planned.get("left_out", 0) + skipped
        keep_metric_step(
            "show_metric_participants",
            {"metric": metric, "bucket": bucket, "period": period, "group_by": group_by, "drill": drill, "time": time, "version": version},
            reading,
            cells=cells,
        )
        out: dict[str, Any] = {"participants": len(found)}
        if more:
            out["more"] = f"The bucket has more than the {len(found)} read."
        others = len(found) - len(owned)
        if others:
            out["other_roles"] = f"{others} reached along a relation path are counted, not planned."
        if warnings:
            out["warnings"] = warnings
        return _dump({**out, **_summary(nodes, with_properties=False), "edges": _edge_summary(edges), **planned})

    return [
        _tool(fn)
        for fn in (
            search_instances,
            query_instances,
            show_instances,
            expand_neighbours,
            run_cypher,
            remove_instances,
            canvas_state,
            view_state,
            configure_display,
            configure_analysis,
            arrange_canvas,
            canvas_control,
            manual_group,
            edit_analysis_cards,
            show_html,
            start_whatif,
            revise_whatif,
            query_metric,
            show_metric_participants,
        )
    ]


ACTION_TYPES = frozenset(
    {
        "merge_subgraph",
        "remove_nodes",
        "set_display",
        "set_analysis",
        "set_layout",
        "group",
        "layout_params",
        "tree_root",
        "select",
        "degree_sizing",
        "distance_heatmap",
        "fit",
        "path_start",
        "path_end",
        "find_path",
        "clear_path",
        "arrange_selection",
        "clear",
        "manual_group",
        "undo",
        "show_html",
    }
)


async def _instructions(run: builtin_tools.Run) -> str:
    """The network's object and relation types, as the EE explorer's prompt lists
    them, so the model names types and relations exactly instead of guessing."""
    try:
        network = await _network(run)
    except ToolException as exc:
        return "\n".join(
            [f"The network schema could not be read ({exc}); read it before naming types.", *_card_instructions(run)]
        )
    objects = [
        f"- {ot_id} ({t['name']})"
        + (f"\n  key: {', '.join(t['keys'])}" if t.get("keys") else "")
        + (f"\n  properties: {', '.join(t['properties'])}" if t["properties"] else "")
        for ot_id, t in network["object_types"].items()
    ]
    relations = [
        f"- {rel_id} ({r['name']}): {r['source']} -> {r['target']}"
        for rel_id, r in network["relation_types"].items()
    ]
    if network.get("relations_unlisted"):
        relations = ["(This network is too large to list its relation types here; ask the user which relation to use.)"]
    if network.get("properties_shown"):
        objects.append(
            f"(Only the first {network['properties_shown']} properties of each object type fit here; "
            "an instance's own properties show the rest.)"
        )
    elif "properties_shown" in network:
        objects.append("(The properties do not fit here; an instance's own properties show them.)")
    return "\n".join(
        [
            "Object types of this network (id, name):",
            *objects,
            "",
            "Relation types (id, name): source object type -> target object type:",
            *relations,
            *(await _metric_instructions(run, network)),
            *_card_instructions(run),
        ]
    )


async def _metric_instructions(run: builtin_tools.Run, network: dict) -> list[str]:
    """The published metrics and when to use them; nothing for a network without any."""
    try:
        metrics = list((await _metric_catalog(run)).values())
    except ToolException as exc:
        # The schema still helps; figures are then worked out with Cypher.
        logger.warning("graph explorer metrics unavailable: %s", exc)
        return []
    if not metrics:
        return []
    names = {ot_id: t["name"] for ot_id, t in network["object_types"].items()}
    in_analysis = getattr(_canvas(run), "analysis_cards", None) is not None
    return [
        "",
        "Published metrics of this network (id, version, name, the object type it counts; unit; dimensions it"
        " can be split by; time dimension; description). They are the network's own definitions of these"
        " figures, not configure_analysis metric cards:",
        *gm.catalog(metrics, names),
        "",
        "For a count, amount, ratio, ranking or trend, first look for a metric above whose name and"
        " description fit the question. When one fits, read the figure with query_metric, split and drill"
        " with it too, and list the instances behind a figure with show_metric_participants; do not work"
        " the same figure out again with run_cypher. Use run_cypher only when no metric fits or the metric"
        " does not open the dimension needed, and say why in the answer (e.g. the metric Win rate does not"
        " open the dimension Opponent). When unsure a metric means what the user asked, say which metric you used."
        " This comes before the advice above on statistics with run_cypher and on charting figures.",
        (
            "In an analysis each query_metric becomes a metric card; drilling the same metric further in the"
            " same answer, with the same group_by and time and the earlier drill as its start, updates that"
            " card. The picture of figures read from a metric is query_metric's chart, not configure_analysis"
            " or show_html. A metric card the cards below list comes with what it reads in query_metric's"
            " arguments: to go on from it (split it further, drill into a bucket, the instances of one), give"
            " those arguments and add to them."
            if in_analysis
            else "Here the figures of a metric are in your answer only: do not draw their instances or"
            " configure_analysis for them unless the user asks."
        ),
    ]


def _check_chain(run: builtin_tools.Run, chart: dict) -> None:
    """A chain follows a relation from a type to itself; refuses one the network
    lists otherwise, so the model does not leave the chart without links."""
    if chart.get("kind") == "chain" and not chart.get("chainRelByOt"):
        raise ToolException("A chain needs chainRelByOt: the type's id -> a relation type from it to itself.")
    relations = (run.state.get("network") or {}).get("relation_types") or {}
    for ot, rel in (chart.get("chainRelByOt") or {}).items():
        known = relations.get(rel)
        if known and (known.get("source"), known.get("target")) != (ot, ot):
            raise ToolException(f"{rel} does not link {ot} to itself; a chain follows a relation from a type to itself.")


def _card_instructions(run: builtin_tools.Run) -> list[str]:
    """The analysis cards, when the question is asked in an analysis: the user
    names them as `#<number>`, which is easily taken for a node."""
    canvas = _canvas(run)
    cards = getattr(canvas, "analysis_cards", None)
    if cards is None:
        return []

    def line(card: AnalysisCard) -> str:
        out = f"- #{card.no} {_brief(card.title or card.kind, CARD_TITLE_CAP)} ({_brief(card.kind, CARD_TITLE_CAP)})"
        reads = gm.card_query(card.metric) if card.metric else None
        if reads:
            out += f"; reads query_metric {json.dumps(reads, ensure_ascii=False)}"
        return out

    listed = [line(card) for card in cards[-CARD_LIST:]]
    if len(cards) > CARD_LIST:
        listed.insert(0, f"(This analysis has {len(cards)} cards; the latest {CARD_LIST} are listed.)")
    if canvas.analysis_from is not None:
        listed.append(f"The user asks this question from card #{canvas.analysis_from}.")
    return [
        "",
        "This question is asked in an analysis made of cards. `#<number>` in the user's message names a card,"
        " never a node. Delete or rename cards with edit_analysis_cards.",
        "When a picture makes the answer easier to take in, show one picture per answer, after the data is"
        " gathered, and still answer in text. A chart (configure_analysis) when one can show it: the user can"
        " click into a chart, and it counts the instances on your canvas. Otherwise show_html: figures you"
        " worked out with run_cypher, figures side by side, a ranking, a comparison, a timeline. Never both"
        " for the same figures.",
        "Your canvas is what the card the user continues from holds. Clearing it (canvas_control clear) starts"
        " a new line from nothing: no card is deleted and the user is not asked to confirm, so say that, not"
        " that a confirmation follows. Layout, labels, grouping and the other view tools change nothing in an"
        " analysis; do not offer or claim them.",
        "An industry chain, supply chain or upstream and downstream is a chain chart:"
        " one run_cypher that returns the instances of one type and the links of a relation from that type to"
        " itself (MATCH (a:T)-[r:R]->(b:T) RETURN a, r, b), then configure_analysis with kind chain, otIds [T]"
        " and chainRelByOt {T: R}. Do not draw the chain by adding batches of nodes, and do not clear to start"
        " it again.",
        "Cards of the analysis (number, title, kind):",
        *(listed or ["(none)"]),
        *_whatif_instructions(canvas, cards),
    ]


def _clip(value: str, cap: int) -> str:
    """A text kept to cap characters, its lines as they are."""
    value = value.strip()
    return value if len(value) <= cap else value[: cap - 1] + "…"


def _whatif_instructions(canvas: CanvasContext, cards: list[AnalysisCard]) -> list[str]:
    """What a what-if is and when to start or change one, with the summaries of
    the one the user has open and the latest, as the page wrote them."""
    whatifs = [card for card in cards if card.kind == "whatif"]
    out = [
        "",
        wi.text("graph.whatif_instructions.1"),
        wi.text("graph.whatif_instructions.base"),
        wi.text("graph.whatif_instructions.2"),
        "Answer a question about a what-if's figures from its summary below. A figure it has not worked out"
        " (no model yet, or a setting no scenario has) is worked out in the what-if itself: say how there"
        " (build the model, or add a scenario with that setting); do not work it out another way.",
    ]
    open_no = canvas.analysis_open if any(card.no == canvas.analysis_open for card in whatifs) else None
    if open_no is not None:
        out.append(
            f'The user has what-if #{open_no} open: "the path", "step 3" and the like, without a number, are about it.'
        )
    # The one open first, then the latest; only those the page wrote a summary of.
    ordered = sorted(whatifs, key=lambda card: (card.no != open_no, -card.no))
    shown = [card for card in ordered if card.summary.strip()][:WHATIF_SUMMARIES]
    if shown:
        out.append("What-ifs as the page worked them out:")
        for card in shown:
            cap = WHATIF_OPEN_SUMMARY_CHARS if card.no == open_no else WHATIF_SUMMARY_CHARS
            out += [f"### #{card.no} {_brief(card.title or card.kind, CARD_TITLE_CAP)}", _clip(card.summary, cap)]
    if len(whatifs) > len(shown):
        out.append("(Other what-ifs are listed with the cards only; the user opens one to see its figures.)")
    return out


def _keep_cypher_result(run: builtin_tools.Run, query: str, graph: data.CypherGraph, limited: bool) -> None:
    """What a graph query found that is on the canvas once its plan applies, for
    the page to keep as that query's result instead of running it again. Nodes the
    canvas already had come with the query's own computed values; nodes left out
    for lack of room are not in it and make it truncated."""
    present, planned = _present_nodes(run), _planned_nodes(run)
    nodes = []
    for node in graph.nodes:
        if node["id"] not in present:
            continue
        # A node planned earlier in the run holds its fetched data; the computed
        # values are this query's alone.
        item = {k: v for k, v in planned.get(node["id"], node).items() if k != "computed"}
        if node.get("computed"):
            item["computed"] = node["computed"]
        nodes.append(item)
    ids = {n["id"] for n in nodes}
    run.state.setdefault("cypher_results", []).append(
        {
            "query": query,
            "nodes": nodes,
            "edges": [e for e in graph.edges if e["source"] in ids and e["target"] in ids],
            "truncated": limited or len(nodes) < len(graph.nodes),
        }
    )


def _progress(run: builtin_tools.Run) -> dict | None:
    """The actions planned since the last call, with the graph data they name, and
    the graph queries finished since then with what each found (`cypher`, in the
    order they finished: tool calls may run side by side, so the page matches a
    query to its step by text). Metric steps (`metrics`) come the same way, each
    with the arguments the model gave."""
    actions = _actions(run)
    start = run.state.get("emitted", 0)
    run.state["emitted"] = len(actions)
    new = actions[start:]
    cypher = run.state.pop("cypher_results", [])
    metrics = run.state.pop("metric_steps", [])
    if not new and not cypher and not metrics:
        return None
    merges = [a for a in new if a["type"] == "merge_subgraph"]

    def named(store: dict, key: str) -> list:
        return [store[i] for a in merges for i in dict.fromkeys(a.get(key, ())) if i in store]

    return {
        "nodes": named(_planned_nodes(run), "node_ids"),
        "edges": named(_planned_edges(run), "edge_ids"),
        "aggregates": named(_planned_aggregates(run), "aggregate_ids"),
        "actions": new,
        **({"cypher": cypher} if cypher else {}),
        # The metric steps finished since then, each as the card keeps its query.
        **({"metrics": metrics} if metrics else {}),
    }


def _result(run: builtin_tools.Run) -> dict:
    """canvas_result: graph data held once, actions referring to it by id."""
    canvas = _canvas(run)
    nodes: dict[str, dict] = run.state.get("nodes", {})
    edges: dict[str, dict] = run.state.get("edges", {})
    aggregates: dict[str, dict] = run.state.get("aggregates", {})
    actions = _actions(run)
    known = {n.id for n in canvas.nodes} | set(nodes)
    removable = known | {a.id for a in canvas.aggregates} | set(aggregates)
    for edge in edges.values():
        if edge["source"] not in known or edge["target"] not in known:
            raise ValueError(f"edge {edge['id']} has an endpoint outside the canvas")
    for action in actions:
        if action.get("type") not in ACTION_TYPES:
            raise ValueError(f"action type {action.get('type')!r} is not allowed")
        # Removal names aggregates too, so it is checked against both.
        if action["type"] == "remove_nodes":
            for node_id in action["node_ids"]:
                if node_id not in removable:
                    raise ValueError(f"action {action['action_id']} removes unknown {node_id}")
            continue
        for node_id in action.get("node_ids", ()):
            if node_id not in known:
                raise ValueError(f"action {action.get('action_id')} names unknown node {node_id}")
        for edge_id in action.get("edge_ids", ()):
            if edge_id not in edges:
                raise ValueError(f"action {action.get('action_id')} names unknown edge {edge_id}")
        for aggregate_id in action.get("aggregate_ids", ()):
            if aggregate_id not in aggregates:
                raise ValueError(f"action {action.get('action_id')} names unknown aggregate {aggregate_id}")
    for aggregate in aggregates.values():
        if aggregate["seed_id"] not in known:
            raise ValueError(f"aggregate {aggregate['id']} has a seed outside the canvas")
    return {
        "canvas_id": canvas.canvas_id,
        "base_revision": canvas.revision,
        "nodes": list(nodes.values()),
        "edges": list(edges.values()),
        "aggregates": list(aggregates.values()),
        "actions": actions,
        "warnings": run.state.get("warnings", []),
    }


TOOL_NAMES = frozenset(
    {
        "search_instances",
        "query_instances",
        "show_instances",
        "expand_neighbours",
        "run_cypher",
        "remove_instances",
        "canvas_state",
        "view_state",
        "configure_display",
        "configure_analysis",
        "arrange_canvas",
        "canvas_control",
        "manual_group",
        "edit_analysis_cards",
        "show_html",
        "start_whatif",
        "revise_whatif",
        "query_metric",
        "show_metric_participants",
    }
)

builtin_tools.register(
    builtin_tools.Provider(
        name=PROVIDER_NAME,
        tool_names=TOOL_NAMES,
        context_key="canvas",
        context_model=CanvasContext,
        factory=_tools,
        result_key="canvas_result",
        result=_result,
        instructions=_instructions,
        progress=_progress,
    )
)
