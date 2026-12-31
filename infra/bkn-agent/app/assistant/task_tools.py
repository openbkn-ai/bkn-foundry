# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Tools on work other services do: list it, find what it can be done on, start it."""

import json
from dataclasses import replace
from typing import Any

from langchain_core.tools import StructuredTool, ToolException
from pydantic import BaseModel, Field, ValidationError

from app import db
from app.assistant import background, registry, store, tasks
from app.assistant.common import account_of, came_across, needs_edition, show, text, tool
from app.assistant.i18n import tr
from app.assistant.pages import link_of
from app.assistant.tables import AssistantTaskRow
from app.assistant.targets import FINDERS
from app.core import builtin_tools
from app.core.autonomy import ApprovalCard, ToolPolicy, Undo

# About 800 tokens.
_LIST_CHARS = 2000
_TOLD = ("task_id", "type", "title", "status", "reason", "detail", "summary", "link", "stale")


class _ListTasks(BaseModel):
    status: registry.TaskStatus | None = None


class _FindTargets(BaseModel):
    type: str = Field(
        description="Only a kind named in the directory, or a task type from it, for what the task can run on."
    )
    name: str = Field("", description="Part of its name; left out, any of them.", max_length=200)
    kn_id: str | None = Field(None, description="For what belongs to a network, like a metric; the one on screen when left out.")


class _StartTask(BaseModel):
    type: str = Field(description="A task type from the task directory.")
    params: dict[str, Any] = Field(default_factory=dict, description="The params of that type.")


class _StopTask(BaseModel):
    task_id: str = Field(description="From list_tasks.")


async def _stoppable(run: builtin_tools.Run, args: dict) -> AssistantTaskRow:
    async with db.SessionLocal() as session:
        row = await store.owned(session, account_of(run), args["task_id"])
    if row is None:
        raise ToolException("There is no such task; list_tasks has the ids.")
    if "cancel" not in store.out(row)["actions"]:
        raise ToolException(
            "It has ended already." if row.f_status in registry.FINISHED else
            "Work of this kind cannot be stopped once it runs; it ends by itself."
        )
    return row


async def _describe_stop(run: builtin_tools.Run, args: dict) -> ApprovalCard:
    row = await _stoppable(run, args)
    return ApprovalCard(title=text(*tr("Stop the task")), target=row.f_title, state={"status": row.f_status})


def _adapter(run: builtin_tools.Run, task_type: str) -> registry.TaskAdapter:
    if edition := registry.missing_edition(task_type):
        known = registry.adapters().get(task_type)
        title = known.title if known else registry.NAMED_ONLY[task_type][0]
        raise needs_edition(run, task_type, str(title), edition)
    if adapter := registry.adapters().get(task_type):
        return adapter
    raise ToolException("There is no such task type; use one from the task directory.")


async def _prepare(run: builtin_tools.Run, args: dict) -> tuple[registry.TaskAdapter, registry.Proposal]:
    adapter = _adapter(run, args["type"])
    try:
        params = adapter.params.model_validate(args.get("params") or {})
    except ValidationError as exc:
        wrong = "; ".join(f"{'.'.join(map(str, e['loc']))}: {e['msg']}" for e in exc.errors())
        fields = json.dumps(adapter.params.model_json_schema().get("properties", {}), ensure_ascii=False)
        raise ToolException(f"Invalid params: {wrong}. It takes: {fields}") from None
    try:
        ctx = registry.TaskContext.of_request(account_of(run))
        return adapter, await adapter.prepare(ctx, params)
    except (registry.Rejected, registry.CallFailed, registry.CallTimeout) as exc:
        raise ToolException(tasks.refusal(exc)) from None


def _level(args: dict) -> str:
    """The adapter's level; L0 when the call starts nothing."""
    adapter = registry.adapters().get(str(args.get("type")))
    starts = adapter and adapter.launch == "server" and registry.served(adapter.edition)
    return adapter.level if starts else "L0"


async def _describe(run: builtin_tools.Run, args: dict) -> ApprovalCard:
    adapter, proposal = await _prepare(run, args)
    return ApprovalCard(
        title=proposal.title, target=proposal.target, impact=proposal.impact,
        state={**proposal.state, "payload_version": adapter.payload_version},
    )


def _resources(args: dict, result: str):
    adapter = registry.adapters().get(args.get("type"))
    if not adapter or not adapter.resources or "task_id" not in json.loads(result):
        return []
    # The params stand in for the payload: they name what the task runs on.
    return adapter.resources(args.get("params") or {}, {})


def _undo(args: dict, result: str) -> Undo | None:
    task_id = json.loads(result).get("task_id")
    return Undo(method="POST", path=f"/tasks/{task_id}/undo") if task_id else None


POLICIES: dict[str, ToolPolicy] = {
    "list_tasks": ToolPolicy("L0"),
    "find_task_targets": ToolPolicy("L0"),
    "start_task": ToolPolicy(
        _level, may_be_unasked=True, describe=_describe, resources=_resources, undo=_undo,
    ),
    "stop_task": ToolPolicy("L3", describe=_describe_stop),
}


def build(run: builtin_tools.Run) -> list[StructuredTool]:
    async def list_tasks(status: str | None = None) -> str:
        account = account_of(run)
        missing, stale = await tasks.refresh(account)
        async with db.SessionLocal() as session:
            page = await tasks.listing(session, account, statuses=[status] if status else None)
            entries = await store.outs(session, page["entries"], stale)
        told: list[dict] = []
        for item in entries:
            line = {key: item[key] for key in _TOLD if item[key]}
            if "detail" in line:
                line["detail"] = line["detail"][:100]
            if "summary" in line:
                line["summary"] = line["summary"][:200]
            if len(json.dumps([*told, line], ensure_ascii=False)) > _LIST_CHARS:
                break
            told.append(line)
            if item["status"] in store.UNFINISHED:  # The others would only crowd the answer.
                show(run, "tasks", item, key="task_id")
        answer: dict[str, Any] = {"tasks": told, "total": page["total"]}
        if missing:
            answer["not_read"] = missing
            answer["note"] = "These sources could not be read; say so, and do not say there are no other tasks."
        return json.dumps(answer, ensure_ascii=False)

    async def find_task_targets(type: str, name: str = "", kn_id: str | None = None) -> str:
        ctx = replace(registry.TaskContext.of_request(account_of(run)), kn_id=kn_id or run.context.kn_id or "")
        try:
            if type in FINDERS:
                found, total = await FINDERS[type][1](ctx, name)
            else:
                found, total = await _adapter(run, type).find_targets(ctx, name), None
        except (registry.Rejected, registry.CallFailed, registry.CallTimeout) as exc:
            raise ToolException(tasks.refusal(exc)) from None
        for one in found[:10]:
            came_across(run, one.name, link_of(one.params))
        answer: dict[str, Any] = {
            "found": [{"name": one.name, "detail": one.detail[:100], "params": one.params} for one in found[:10]]
        }
        if total is not None:
            answer["total"] = total
        elif len(found) >= 10:
            answer["note"] = "There may be more than these 10: say so, or give a part of the name."
        return json.dumps(answer, ensure_ascii=False)

    async def start_task(type: str, params: dict[str, Any] | None = None) -> str:
        adapter, proposal = await _prepare(run, {"type": type, "params": params})
        if adapter.launch == "page":
            asks = {"request": proposal.request} if proposal.request else {}
            return json.dumps(
                {
                    "page": proposal.page,
                    "page_params": proposal.page_params,
                    **asks,
                    "note": "Nothing was started. Call navigate with this page and these params; "
                    + (
                        "once there, call ask_agent with this request." if asks else "the user starts it there."
                    ),
                },
                ensure_ascii=False,
            )
        row, new = await tasks.start(account_of(run), adapter, proposal, run.state.get("thread_id"))
        async with db.SessionLocal() as session:
            item = (await store.outs(session, [row]))[0]
        show(run, "tasks", item, key="task_id")
        if row.f_status == "failed":
            raise ToolException(f"The start failed: {row.f_detail}")
        answer = {key: item[key] for key in _TOLD if item[key]}
        if not new:
            answer["note"] = "An earlier start of the same is still being checked; nothing new was started."
        elif row.f_status == "unknown":
            answer["note"] = "It is not known yet whether it started; it is being checked. Do not start it again."
        return json.dumps(answer, ensure_ascii=False)

    async def stop_task(task_id: str) -> str:
        row = await _stoppable(run, {"task_id": task_id})
        if row.f_type in store.BACKGROUND:
            done = await background.cancel(row)
        else:
            try:
                done = await tasks.cancel(account_of(run), row)
            except (registry.Rejected, registry.CallFailed, registry.CallTimeout) as exc:
                raise ToolException(tasks.refusal(exc)) from None
        async with db.SessionLocal() as session:
            item = (await store.outs(session, [await store.owned(session, account_of(run), task_id)]))[0]
        show(run, "tasks", item, key="task_id")
        if not done:
            raise ToolException("It ended before it could be stopped.")
        return json.dumps({key: item[key] for key in _TOLD if item[key]}, ensure_ascii=False)

    return [
        tool(list_tasks, "list_tasks", "The user's tasks with how they stand now.", _ListTasks),
        tool(
            find_task_targets, "find_task_targets",
            "Find or list by name things of a kind in the directory, with the ids that pages and tasks need. Any other thing: find_api.",
            _FindTargets,
        ),
        tool(start_task, "start_task", "Check and start a task; a costly one is confirmed by the user first.", _StartTask),
        tool(stop_task, "stop_task", "Stop a task that waits or runs, where its kind can be stopped.", _StopTask),
    ]
