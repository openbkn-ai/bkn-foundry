# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Vega: scan a data connection or one of its resources, build the index of a resource.

Called on the public routes with the user's own credential, so Vega checks their
rights; without one, for a user who is away, on its in-cluster routes. An external_ref is {"task_id": ...}, as its notifications name the task.
Vega cannot list tasks by creator yet, so there is no list_running.
"""

from typing import Any
from urllib.parse import parse_qs, quote, urlsplit

from pydantic import BaseModel, ConfigDict, Field, model_validator

from app.assistant.common import text
from app.assistant.i18n import tr
from app.assistant.registry import (
    CallFailed, NotificationKind, Proposal, Rejected, Started, Target, TaskAdapter, TaskContext,
    TaskState, Text, add_notification_kinds, add_task_adapter,
)
from app.assistant.targets import FINDERS
from app.config import config
from app.core.autonomy import ResourceKey

SCAN = "vega.scan"
INDEX = "vega.index"
# Allowed difference between Vega's clock and ours when looking for a task we asked for.
_CLOCK_MS = 5000
_STATES = {
    "pending": "running", "running": "running", "stopping": "running", "completed": "succeeded",
    "failed": "failed", "stopped": "cancelled", "cancelled": "cancelled",
}


class _Scanned(BaseModel):
    """One of the two."""

    model_config = ConfigDict(extra="forbid")

    catalog_id: str | None = Field(None, min_length=1, max_length=128, description="A data connection, as a whole.")
    resource_id: str | None = Field(None, min_length=1, max_length=128, description="Or only one of its resources.")

    @model_validator(mode="after")
    def _one(self):
        if bool(self.catalog_id) == bool(self.resource_id):
            raise ValueError("give catalog_id or resource_id")
        return self


class _Resource(BaseModel):
    model_config = ConfigDict(extra="forbid")

    resource_id: str = Field(min_length=1, max_length=128)


async def _call(ctx: TaskContext, method: str, path: str, **options: Any) -> Any:
    base, away = config.VEGA_BACKEND_BASE.rstrip("/"), ctx.credential is None
    if away:
        base = base.removesuffix("/v1") + "/in/v1"
    return await ctx.call(method, base + path, internal=away, **options)


async def _one(ctx: TaskContext, kind: str, ident: str) -> dict:
    return (await _call(ctx, "GET", f"/{kind}/{quote(ident, safe='')}"))["entries"][0]


async def _manageable_catalog(ctx: TaskContext, catalog_id: str) -> dict:
    """A catalog the user may start tasks in."""
    catalog = await _one(ctx, "catalogs", catalog_id)
    if not catalog.get("enabled"):
        raise Rejected(text(*tr("This data connection is disabled.")))
    operations = catalog.get("operations")
    if operations and "task_manage" not in operations:
        raise Rejected(text(*tr("You may not start tasks on this data connection.")))
    return catalog


def _link(tab: str, task_id: str) -> str:
    return f"/task-management?tab={tab}&task_id={task_id}"


def _state(tab: str, task: dict) -> TaskState:
    status = task.get("status")
    detail = None
    if status == "stopping":
        detail = text(*tr("Stopping"))
    elif status == "failed":
        detail = str(task.get("error_msg") or task.get("message") or "")[:500] or None
    elif status == "completed":
        detail = str(task.get("failure_detail") or "")[:500] or None
    return TaskState(status=_STATES.get(status), detail=detail, link=_link(tab, task["id"]))


async def _find(ctx: TaskContext, path: str, filters: dict, since: int) -> str | None:
    """The id of the task this account asked for at `since` or later."""
    found = await _call(
        ctx, "GET", path,
        params={**filters, "trigger_type": "manual", "sort": "create_time", "direction": "desc", "limit": 10},
    )
    for task in found["entries"]:
        if task["creator"]["id"] == ctx.account.account_id and task["create_time"] >= since - _CLOCK_MS:
            # A scan of one resource is not the scan of its catalog.
            if "catalog_id" not in filters or not task.get("resource_id"):
                return task["id"]
    return None


def _started(tab: str, task_id: str) -> Started:
    return Started(external_ref={"task_id": task_id}, state=TaskState(status="running", link=_link(tab, task_id)))


# ---- Scan a data connection or one resource ----


async def _find_connections(ctx: TaskContext, name: str, **filters: str) -> tuple[list[Target], int | None]:
    found = await _call(ctx, "GET", "/catalogs", params={"name": name, "type": "physical", "limit": 10, **filters})
    return [
        Target(
            id=one["id"], name=one["name"],
            detail=" ".join(
                filter(None, (text(*tr(
                    "data connection",
                )), one.get("connector_type"), one.get("health_check_status"), one.get("description")))
            ),
            params={"catalog_id": one["id"]},
        )
        for one in found["entries"]
    ], found.get("total_count")


async def _find_scanned(ctx: TaskContext, name: str) -> list[Target]:
    connections, _ = await _find_connections(ctx, name, enabled="true")
    return connections + await _find_resources(ctx, name)


async def _find_tables(ctx: TaskContext, name: str) -> tuple[list[Target], int | None]:
    return await _find_resources(ctx, name), None


FINDERS["data_connection"] = ("data source connections", _find_connections)
FINDERS["data_resource"] = ("tables and views of the data catalog", _find_tables)


async def _prepare_scan(ctx: TaskContext, params: _Scanned) -> Proposal:
    resource = await _one(ctx, "resources", params.resource_id) if params.resource_id else None
    if resource and not resource.get("enabled"):
        raise Rejected(text(*tr("This resource is disabled.")))
    catalog = await _manageable_catalog(ctx, resource["catalog_id"] if resource else params.catalog_id)
    if catalog.get("type") != "physical":
        raise Rejected(text(*tr("Only a physical data connection can be scanned.")))
    if resource:
        return Proposal(
            title=text(*tr("Scan resource {name}", name=resource['name'])),
            target=resource["name"],
            impact=[text(*tr("Updates its metadata, which other users see too."))],
            state={"update_time": resource.get("update_time")},
            payload={"resource_id": params.resource_id},
        )
    return Proposal(
        title=text(*tr("Scan data connection {name}", name=catalog['name'])),
        target=catalog["name"],
        impact=[
            text(*tr("Updates the metadata of its resources, which other users see too."))
        ],
        state={"update_time": catalog.get("update_time")},
        payload={"catalog_id": params.catalog_id},
    )


async def _start_scan(ctx: TaskContext, proposal: Proposal) -> Started:
    (key, ident), = proposal.payload.items()
    kind = "resources" if key == "resource_id" else "catalogs"
    return _started("discover", (await _call(ctx, "POST", f"/{kind}/{quote(ident, safe='')}/discover"))["id"])


async def _scan_status(ctx: TaskContext, ref: dict) -> TaskState:
    return _state("discover", await _call(ctx, "GET", f"/discover-tasks/{ref['task_id']}"))


async def _reconcile_scan(ctx: TaskContext, proposal: Proposal, since: int) -> Started | None:
    task_id = await _find(ctx, "/discover-tasks", proposal.payload, since)
    return _started("discover", task_id) if task_id else None


# ---- Build the index of a resource ----


async def _find_resources(ctx: TaskContext, name: str) -> list[Target]:
    found = await _call(ctx, "GET", "/resources", params={"name": name, "enabled": "true", "limit": 10})
    return [
        Target(
            id=one["id"], name=one["name"],
            detail=" ".join(filter(None, (one.get("category"), one.get("source_identifier")))),
            params={"resource_id": one["id"]},
        )
        for one in found["entries"]
    ]


async def _prepare_index(ctx: TaskContext, params: _Resource) -> Proposal:
    resource = await _one(ctx, "resources", params.resource_id)
    name = resource["name"]
    if not resource.get("enabled"):
        raise Rejected(text(*tr("This resource is disabled.")))
    if not (resource.get("index_config") or {}).get("primary_key_fields"):
        raise Rejected(
            text(*tr("This resource has no primary key; set one in the data catalog first."))
        )
    await _manageable_catalog(ctx, resource["catalog_id"])
    active = await _call(
        ctx, "GET", "/build-tasks",
        params=[("resource_id", params.resource_id), ("limit", 1)]
        + [("status", status) for status in ("pending", "running", "stopping")],
    )
    if active["entries"]:
        raise Rejected(text(*tr("An index of this resource is already being built.")))
    impact = [text(*tr("A full build, which takes shared build capacity."))]
    rows = resource.get("row_count") or resource.get("estimated_row_count")
    if rows:
        impact.append(text(*tr("About {rows} rows.", rows=rows)))
    return Proposal(
        title=text(*tr("Build the index of {name}", name=name)),
        target=name,
        impact=impact,
        state={"update_time": resource.get("update_time"), "local_status": resource.get("local_status")},
        payload={"resource_id": params.resource_id},
    )


async def _start_index(ctx: TaskContext, proposal: Proposal) -> Started:
    # Vega queues a new task by itself; its /start is only for a stopped or failed one.
    body = {"resource_id": proposal.payload["resource_id"], "mode": "batch", "execute_type": "full"}
    return _started("index-build", (await _call(ctx, "POST", "/build-tasks", json=body))["id"])


async def _index_status(ctx: TaskContext, ref: dict) -> TaskState:
    return _state("index-build", await _call(ctx, "GET", f"/build-tasks/{ref['task_id']}"))


async def _reconcile_index(ctx: TaskContext, proposal: Proposal, since: int) -> Started | None:
    task_id = await _find(ctx, "/build-tasks", {"resource_id": proposal.payload["resource_id"]}, since)
    return _started("index-build", task_id) if task_id else None


async def _cancel_index(ctx: TaskContext, ref: dict) -> TaskState:
    try:
        await _call(ctx, "POST", f"/build-tasks/{ref['task_id']}/stop")
    except CallFailed as exc:
        if exc.status != 409:  # 409: it is stopping or over already; say which.
            raise
    return await _index_status(ctx, ref)


def _scanned(payload: dict, ref: dict) -> list[ResourceKey]:
    task = ResourceKey(type="discover_task", id=ref.get("task_id", ""))
    if payload.get("resource_id"):
        return [ResourceKey(type="resource", id=payload["resource_id"]), task]
    # A scan of a whole connection adds, changes and drops resources of it.
    return [ResourceKey(type="catalog", id=payload["catalog_id"]), ResourceKey(type="resource"), task]


def _indexed(payload: dict, ref: dict) -> list[ResourceKey]:
    return [
        ResourceKey(type="resource", id=payload["resource_id"]),
        ResourceKey(type="build_task", id=ref.get("task_id", "")),
    ]


add_task_adapter(
    TaskAdapter(
        type=SCAN,
        title=Text(*tr("Scan a data source")),
        summary=Text(*tr("Scan a data connection or one of its resources and refresh the metadata")),
        params=_Scanned,
        edition="community",
        level="L3",
        find_targets=_find_scanned,
        prepare=_prepare_scan,
        start=_start_scan,
        status=_scan_status,
        reconcile=_reconcile_scan,
        resources=_scanned,
    )
)
add_task_adapter(
    TaskAdapter(
        type=INDEX,
        title=Text(*tr("Build an index")),
        summary=Text(*tr("Build the index of a data catalog resource in full")),
        params=_Resource,
        edition="community",
        level="L3",
        find_targets=_find_resources,
        prepare=_prepare_index,
        start=_start_index,
        status=_index_status,
        reconcile=_reconcile_index,
        cancel=_cancel_index,
        resources=_indexed,
    )
)


def _notified(notification: dict) -> dict | None:
    task_id = parse_qs(urlsplit(notification.get("link") or "").query).get("task_id")
    return {"task_id": task_id[0]} if task_id else None


add_notification_kinds(
    [
        NotificationKind(f"vega-backend.{kind}", task_type, status, _notified)
        for kind, task_type, status in (
            ("build_task.completed", INDEX, "succeeded"),
            ("build_task.failed", INDEX, "failed"),
            ("discover_task.completed", SCAN, "succeeded"),
            ("discover_task.failed", SCAN, "failed"),
            # No task adapter: only its failures are told, and the assistant does not start it.
            ("semantic_understanding_task.failed", "vega.semantic_understanding", "failed"),
        )
    ]
)
