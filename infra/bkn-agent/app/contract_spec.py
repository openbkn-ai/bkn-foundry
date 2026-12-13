"""The Community API contract published as docs/api/bkn-agent/bkn-agent.yaml (#212).

The request models also serve the Professional distribution, which plugs into
this service through the ``openbkn.ee`` entry point group (app/extension.py), so
they keep what only Professional serves: the ``toolbox`` and ``mcp`` tool
references, which Community refuses on save, Skill mounts on a run, the Eval
root-cause purpose of an execution and the Workshop task it analyses. The
published contract describes the Community service and leaves those out; the
running service's own schema is not changed. The routes the paid editions add (the what-ifs, the metric designer)
are not in this app at all: the enterprise distribution registers them.
"""

from __future__ import annotations

import json
from typing import Any

PAID_SCHEMAS = frozenset({"McpToolRef", "ToolboxToolRef"})
_SKILLS = frozenset({"skills"})
PAID_SCHEMA_PROPERTIES = {
    # Skill mounts on a run, which Community ignores. AgentSpec and AgentOut keep
    # skills: the agent responses and the export package always carry it, and
    # its description states the edition check on save and import.
    "ChatRequest": _SKILLS,
    "InvokeRequest": _SKILLS,
    "RunRequest": _SKILLS,
    # purpose takes only eval_root_cause, which serves the Eval assistant;
    # workshop_task is read only by the Enterprise edition's Workshop task tools.
    "ExecutionScope": frozenset({"purpose", "workshop_task"}),
}

_SCHEMA_REF = "#/components/schemas/"


def _paid_ref(value: Any) -> bool:
    return isinstance(value, str) and value.startswith(_SCHEMA_REF) and value[len(_SCHEMA_REF):] in PAID_SCHEMAS


def _drop_properties(node: dict, names: frozenset) -> None:
    properties = node.get("properties")
    if not isinstance(properties, dict):
        return
    for name in names & properties.keys():
        del properties[name]
    if isinstance(node.get("required"), list):
        node["required"] = [name for name in node["required"] if name not in names]
        if not node["required"]:
            del node["required"]


def _strip(node: Any) -> None:
    if isinstance(node, list):
        for item in node:
            _strip(item)
        return
    if not isinstance(node, dict):
        return
    for key in ("oneOf", "anyOf"):
        if isinstance(node.get(key), list):
            node[key] = [item for item in node[key] if not (isinstance(item, dict) and _paid_ref(item.get("$ref")))]
    mapping = node.get("discriminator", {}).get("mapping") if isinstance(node.get("discriminator"), dict) else None
    if isinstance(mapping, dict):
        for tag in [tag for tag, ref in mapping.items() if _paid_ref(ref)]:
            del mapping[tag]
    for value in node.values():
        _strip(value)


def _refs(node: Any, found: set[str]) -> None:
    if isinstance(node, list):
        for item in node:
            _refs(item, found)
    elif isinstance(node, dict):
        for key, value in node.items():
            if key == "$ref" and isinstance(value, str) and value.startswith(_SCHEMA_REF):
                found.add(value[len(_SCHEMA_REF):])
            elif key == "mapping" and isinstance(value, dict):
                found.update(ref[len(_SCHEMA_REF):] for ref in value.values()
                             if isinstance(ref, str) and ref.startswith(_SCHEMA_REF))
            else:
                _refs(value, found)


def _prune_unreferenced(spec: dict) -> None:
    """Remove the schemas nothing reaches any more from the paths."""
    schemas = spec.get("components", {}).get("schemas", {})
    reachable: set[str] = set()
    _refs(spec.get("paths", {}), reachable)
    pending = list(reachable)
    while pending:
        name = pending.pop()
        found: set[str] = set()
        _refs(schemas.get(name, {}), found)
        for ref in found - reachable:
            reachable.add(ref)
            pending.append(ref)
    for name in [name for name in schemas if name not in reachable]:
        del schemas[name]


def community_openapi(app) -> dict:
    """The app's OpenAPI document without what only Professional serves."""
    spec = json.loads(json.dumps(app.openapi()))
    schemas = spec.get("components", {}).get("schemas", {})
    for name in PAID_SCHEMAS & schemas.keys():
        del schemas[name]
    _strip(spec)
    for name, properties in PAID_SCHEMA_PROPERTIES.items():
        if name in schemas:
            _drop_properties(schemas[name], properties)
    _prune_unreferenced(spec)
    return spec
