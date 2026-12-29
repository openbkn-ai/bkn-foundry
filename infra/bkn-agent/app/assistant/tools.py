# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The assistant's own tools, as the built-in provider "assistant".

Their number stays fixed: what can be done grows in the directories of pages, tasks
and Agents and in what a page registers, not in the tool list the model reads on
every call. Each area keeps its tools in its own module; the ones here are on
memories, usage and the page.
"""

import json
from datetime import date
from typing import Any, Literal

import jsonschema
import referencing
from fastapi import HTTPException
from langchain_core.tools import StructuredTool, ToolException
from pydantic import BaseModel, Field, ValidationError
from sqlalchemy import select

from app import db
from app.assistant import (
    api_tools, history_tools, memory, message_tools, network_tools, registry, run_tools, schedule_tools, task_tools, usage,
)
from app.assistant import adapters, agents  # noqa: F401  (they register what can be started and sent out)
from app.assistant.common import account_of, show, text, told, tool
from app.assistant.i18n import tr
from app.assistant.pages import DESTINATIONS, Page, directory
from app.assistant.tables import MemoryRow
from app.assistant.targets import FINDERS
from app.core import builtin_tools
from app.core.autonomy import ApprovalCard, ToolPolicy

PROVIDER = "assistant"
_AREAS = (task_tools, network_tools, run_tools, schedule_tools, message_tools, history_tools, api_tools)
# What the page shows beside an answer, under assistant_result; and the networks it was
# taken from, for when it is marked wrong; things: names it may write, each with its link;
# pages: what a page keeps with an answer of its assistant, by the call it answered.
SHOWN = ("memories", "tasks", "schedules", "messages", "sources", "undo", "networks", "things", "pages")


class _Remember(BaseModel):
    content: str = Field(description="One self-contained sentence, at most 200 characters, in the user's language.")
    kind: Literal["preference", "fact"] = "preference"
    scope: Literal["everywhere", "this_network", "this_project"] = Field(
        "everywhere", description="Where it holds. The other two mean the network or project on screen."
    )


class _ListMemories(BaseModel):
    keyword: str | None = Field(None, max_length=100)
    scope: Literal["everywhere", "this_network", "this_project"] | None = Field(
        None, description="Only what holds there; all when left out."
    )


class _Forget(BaseModel):
    memory_id: str


class _Usage(BaseModel):
    start: date | None = Field(None, description="First day, YYYY-MM-DD; 30 days ago when left out.")
    end: date | None = Field(None, description="Last day; today when left out.")
    group_by: Literal["day", "source", "model"] = "day"


class _Navigate(BaseModel):
    page: str = Field(description="A page id from the page directory.")
    params: dict[str, str] = Field(default_factory=dict, description="The ids the page needs; what is marked ? may be left out.")
    leave_unsaved: bool = Field(
        False, description="Only true after the user agreed to leave the unsaved edits on the page."
    )


class _PageAction(BaseModel):
    action: str = Field(description="The id of an action the page on screen offers.")
    params: dict[str, Any] = Field(default_factory=dict)


class _AskAgent(BaseModel):
    agent: str = Field(description="The id of an assistant the page on screen has.")
    request: str = Field(
        min_length=1, max_length=20000,
        description="What to do, in the user's language and complete in itself: it sees nothing of this conversation.",
    )
    more_to_do: bool = Field(
        False,
        description="True only when the user also asked for something else that comes after it. Otherwise its answer "
        "is your answer and ends the turn.",
    )


def _memory_scope(page: Page, scope: str) -> tuple[str, str]:
    if scope == "everywhere":
        return "global", ""
    kind, ident = ("kn", page.kn_id) if scope == "this_network" else ("project", page.project_id)
    if not ident:
        raise ToolException("The page on screen has no such network or project; ask where it should hold.")
    return kind, ident


def _tools(run: builtin_tools.Run) -> list[StructuredTool]:
    # Read the run only when a tool is called: definitions() builds these from a placeholder.
    def changed(change: str, row: MemoryRow) -> None:
        show(run, "memories", {"change": change, "memory": memory.out(row)})

    async def remember(content: str, kind: str = "preference", scope: str = "everywhere") -> str:
        scope_type, scope_id = _memory_scope(run.context, scope)
        async with db.SessionLocal() as session:
            try:
                row = await memory.add(
                    session, account_of(run), kind=kind, content=content, scope_type=scope_type, scope_id=scope_id,
                    thread_id=run.state.get("thread_id"),
                )
            except HTTPException as exc:
                raise told(exc) from None
        changed("saved", row)
        return json.dumps({"memory_id": row.f_memory_id, "content": row.f_content}, ensure_ascii=False)

    async def list_memories(keyword: str | None = None, scope: str | None = None) -> str:
        where = dict(zip(("scope_type", "scope_id"), _memory_scope(run.context, scope))) if scope else {}
        async with db.SessionLocal() as session:
            rows = list(
                (
                    await session.execute(
                        select(MemoryRow)
                        .where(*memory.filters(account_of(run), q=keyword, **where))
                        .order_by(MemoryRow.f_update_time.desc())
                        .limit(50)
                    )
                ).scalars()
            )
            await memory.used(session, [row.f_memory_id for row in rows])
        return json.dumps(
            [
                {
                    "memory_id": row.f_memory_id,
                    "kind": row.f_kind,
                    "scope": row.f_scope_type + (f":{row.f_scope_id}" if row.f_scope_id else ""),
                    "content": row.f_content,
                }
                for row in rows
            ],
            ensure_ascii=False,
        )

    async def forget(memory_id: str) -> str:
        async with db.SessionLocal() as session:
            row = await memory.get(session, account_of(run), memory_id)
            if row is None:
                raise ToolException("There is no such memory; call list_memories for the ids.")
            await memory.remove(session, account_of(run), memory_id=memory_id)
        changed("deleted", row)
        return "Deleted."

    async def get_usage(start: date | None = None, end: date | None = None, group_by: str = "day") -> str:
        async with db.SessionLocal() as session:
            try:
                return json.dumps(await usage.report(session, account_of(run), start, end, group_by))
            except HTTPException as exc:
                raise told(exc) from None

    async def on_page(**_: Any) -> str:
        # Reached only where no autonomy policy hands the call to the page.
        raise ToolException("There is no page to do this on.")

    return [
        tool(remember, "remember", "Save a preference or fact the user explicitly asked to be remembered.", _Remember),
        tool(list_memories, "list_memories", "List what is remembered of the user, with ids.", _ListMemories),
        tool(forget, "forget", "Delete one memory the user asked to be forgotten.", _Forget),
        tool(get_usage, "get_usage", "Token usage of the assistant for this user, with the cache hit rate and what is left of the daily limit.", _Usage),
        tool(on_page, "navigate", "Take the user to a page. At most once per answer.", _Navigate),
        tool(on_page, "page_action", "Run one of the actions the page on screen offers. It changes only what is shown.", _PageAction),
        tool(
            on_page, "ask_agent",
            "Hand a request to an assistant of the page on screen. It works there in front of the user, asks them "
            "itself and shows what it did.", _AskAgent,
        ),
        *(one for area in _AREAS for one in area.build(run)),
    ]


def _navigate(run: builtin_tools.Run, args: dict) -> dict:
    page = DESTINATIONS.get(args.get("page") or "")
    if page is None:
        raise ToolException("There is no such page; use an id from the page directory.")
    if not page.served():
        raise ToolException(f"This page needs the {page.edition} edition.")
    params = args.get("params") or {}
    if problem := page.wrong(params):
        raise ToolException(problem)
    if run.context.dirty and args.get("leave_unsaved") is not True:
        raise ToolException("The page has unsaved edits. Ask the user whether to leave it first.")
    return {"kind": "navigate", "page_id": args["page"], "params": params}


def _page_action(run: builtin_tools.Run, args: dict) -> dict:
    action = next((a for a in run.context.actions if a.id == args.get("action")), None)
    if action is None:
        offered = ", ".join(a.id for a in run.context.actions) or "none"
        raise ToolException(f"The page on screen does not offer this action. It offers: {offered}.")
    params = args.get("params") or {}
    try:
        # An empty registry: a reference in the page's schema is never fetched.
        jsonschema.Draft202012Validator(
            action.params or {"type": "object"}, registry=referencing.Registry()
        ).validate(params)
    except jsonschema.ValidationError as exc:
        raise ToolException(f"Invalid parameters: {exc.message}") from None
    except Exception:  # The page's own schema is broken or refers elsewhere.
        raise ToolException("The page describes this action in a way that cannot be checked.") from None
    return {"kind": "page_action", "action_id": action.id, "params": params}


def _ask_agent(run: builtin_tools.Run, args: dict) -> dict:
    try:
        asked = _AskAgent.model_validate(args)
    except ValidationError as exc:
        raise ToolException(f"Invalid arguments: {exc.errors()[0]['msg']}") from None
    if asked.agent not in {one.id for one in run.context.agents}:
        offered = ", ".join(one.id for one in run.context.agents) or "none"
        raise ToolException(
            f"The page on screen has no such assistant. It has: {offered}. The page directory says which page has one."
        )
    return {"kind": "ask_agent", "agent_id": asked.agent, "request": asked.request, "more_to_do": asked.more_to_do}


async def _describe_remember(run: builtin_tools.Run, args: dict) -> ApprovalCard:
    _memory_scope(run.context, args.get("scope", "everywhere"))
    return ApprovalCard(title=text(*tr("Remember this")), target=args["content"])


async def _describe_forget(run: builtin_tools.Run, args: dict) -> ApprovalCard:
    async with db.SessionLocal() as session:
        row = await memory.get(session, account_of(run), args["memory_id"])
    if row is None:
        raise ToolException("There is no such memory; call list_memories for the ids.")
    return ApprovalCard(
        title=text(*tr("Forget this")), target=row.f_content, state={"content": row.f_content}
    )


POLICIES = {
    "remember": ToolPolicy("L1", describe=_describe_remember, editable=frozenset({"content"})),
    "list_memories": ToolPolicy("L0"),
    "forget": ToolPolicy("L1", describe=_describe_forget),
    "get_usage": ToolPolicy("L0"),
    "navigate": ToolPolicy("L0", client_action=_navigate),
    "page_action": ToolPolicy("L0", client_action=_page_action),
    # What it changes is up to the page, which asks the user itself.
    "ask_agent": ToolPolicy("L0", client_action=_ask_agent),
    **{name: policy for area in _AREAS for name, policy in area.POLICIES.items()},
}
# Of the task directory with every type's parameters, about 2,000 tokens. Beyond it the
# types stand alone, and start_task answers wrong params with the schema.
_DIRECTORY_CHARS = 8000


def can_be_unasked() -> set[str]:
    """The tools a user can let change something without being asked first."""
    return {name for name, policy in POLICIES.items() if policy.can_be_unasked}


def _line(name: str, summary: registry.Text, edition: str, more: str = "") -> str:
    lacking = "" if registry.served(edition) else f" [needs the {edition} edition]"
    return f"- {name}{lacking}: {summary.en}{more}"


def _directory() -> str:
    """The tasks and Agents of this deployment, a line each. In one language and order,
    so that the prompt's start stays the same for every user and can be cached."""
    known = sorted(registry.adapters().items())
    tasks = [
        _line(
            kind, one.summary, one.edition,
            f" params: {json.dumps(one.params.model_json_schema().get('properties', {}), ensure_ascii=False)}",
        )
        for kind, one in known
    ]
    if sum(map(len, tasks)) > _DIRECTORY_CHARS:
        tasks = [_line(kind, one.summary, one.edition) for kind, one in known]
    tasks += [
        _line(kind, title, edition)
        for kind, (title, edition) in sorted(registry.NAMED_ONLY.items())
        if kind not in registry.adapters()
    ]
    agents = [
        _line(name, spec.summary, spec.edition, " Changes data; asks the user before each change." if spec.writes else "")
        for name, spec in sorted(registry.subagents().items())
    ] + [
        _line(name, summary, edition)
        for name, (summary, edition) in sorted(registry.NAMED_ONLY_AGENTS.items())
        if name not in registry.subagents()
    ]
    watched = [
        _line(name, one.summary, one.edition, " Can be a goal." if one.goal else "")
        for name, one in sorted(registry.conditions().items())
    ]
    kinds = [f"- {kind}: {what}" for kind, (what, _) in sorted(FINDERS.items())]
    parts = [("Kinds for find_task_targets", kinds), ("Tasks for start_task", tasks), ("Agents for dispatch_subagents", agents), ("Conditions for create_schedule", watched)]
    return "\n\n".join(f"{title}:\n" + "\n".join(lines) for title, lines in parts if lines)


async def _instructions(_run: builtin_tools.Run) -> str:
    return f"Page directory (id(parameters): purpose):\n{directory()}\n\n{_directory()}".rstrip()


def register() -> None:
    if builtin_tools.get(PROVIDER) is None:
        builtin_tools.register(
            builtin_tools.Provider(
                name=PROVIDER,
                tool_names=frozenset(POLICIES),
                context_key="page",
                context_model=Page,
                factory=_tools,
                result_key="assistant_result",
                result=lambda run: {kind: run.state.get(kind, []) for kind in SHOWN},
                progress=lambda run: run.state.pop("news", None),
                instructions=_instructions,
                policies=POLICIES,
            )
        )
