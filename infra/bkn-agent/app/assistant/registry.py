# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What the assistant can start, send out and watch: the contracts and their directory.

A kind of task is one TaskAdapter, an Agent it can send out one SubAgentSpec. The
tools the model sees stay the same however many there are. The paid distribution
adds its own through app.extension.Registry; without it, or below the edition an
entry needs, the entry is named with that edition and cannot be used.
"""

from __future__ import annotations

import asyncio
from dataclasses import dataclass, field
from typing import Any, Awaitable, Callable, Literal, Mapping, Sequence

import aiohttp
from pydantic import BaseModel, Field, field_validator

from app import auth, extension, observability
from app.assistant.i18n import tr
from app.auth import Account
from app.commons import locale
from app.core.autonomy import Level, ResourceKey, ToolPolicy

Edition = Literal["community", "professional", "enterprise"]
TaskStatus = Literal[
    "queued", "starting", "running", "needs_attention", "unknown", "succeeded", "failed", "cancelled"
]
FINISHED = frozenset({"succeeded", "failed", "cancelled"})

SUBAGENT_TASK = "agent.run"
OPTIMIZATION_TASK = "ontology.optimization"
# What dispatch_subagents calls an Agent put together for one goal, and the built-in
# Agent behind it.
COMPOSED = "composed"
WORKER = extension.ASSISTANT_WORKER_AGENT_ID
# The Context Loader's tools that only read: those whose role is discovery or semantic
# query, the paid editions' included. Any other tool has to be named by the
# SubAgentSpec that may use it.
QUERY_TOOLS = frozenset({
    "search_schema", "get_kn_detail", "get_object_types", "get_relation_types", "search_native_tools",
    "describe_native_tool", "search_instance", "query_object_instance", "query_instance_subgraph",
    "explore_subgraph", "get_logic_properties_values", "run_cypher",
    "query_metric", "drill_through_metric", "query_events", "get_event", "get_action_info",
    "list_action_executions", "get_action_execution", "list_skills", "get_skill_content", "read_skill_file", "search_capabilities",
})


def served(edition: Edition) -> bool:
    """Whether the deployment runs at this edition right now."""
    return {
        "community": lambda: True,
        "professional": extension.professional,
        "enterprise": extension.enterprise,
    }[edition]()


@dataclass(frozen=True)
class Text:
    zh: str
    en: str

    def __str__(self) -> str:
        return self.zh if locale.get_effective_locale().startswith("zh") else self.en


# ---- Tasks run elsewhere ----


class Rejected(Exception):
    """The task cannot be started, for a reason to tell the user."""


class CallFailed(Exception):
    """The executor answered with an error."""

    def __init__(self, status: int, code: str = "", detail: str = "", more: str = ""):
        super().__init__(f"{status} {code} {detail}".strip())
        # `more` is for whoever can put the request right, not for the user.
        self.status, self.code, self.detail, self.more = status, code, detail, more


class CallTimeout(Exception):
    """No answer: a write may or may not have gone through."""


@dataclass(frozen=True)
class TaskContext:
    """What an adapter gets: whose work it is and a way to call, no session and no model."""

    account: Account
    # The user's own Authorization header; None in work done while they are away.
    credential: str | None = None
    timeout_s: float = 30.0
    # The network on screen, for finding what belongs to one.
    kn_id: str = ""

    @classmethod
    def of_request(cls, account: Account, timeout_s: float = 30.0) -> "TaskContext":
        return cls(account, auth.caller_token(), timeout_s)

    async def call(
        self, method: str, url: str, *, params: Mapping[str, Any] | None = None, json: Any = None,
        internal: bool = False, extra: Mapping[str, str] | None = None,
    ) -> Any:
        """The JSON answer, or CallFailed or CallTimeout. `internal` is for the
        in-cluster routes, which take the account from headers and check its rights;
        `extra` are headers one route asks for."""
        headers = {**observability.outbound_headers(), **(extra or {})}
        if internal:
            headers |= {"x-account-id": self.account.account_id, "x-account-type": self.account.account_type}
        else:
            headers = {k: v for k, v in headers.items() if k not in ("x-account-id", "x-account-type")}
            if self.credential:
                headers["Authorization"] = self.credential
        try:
            async with aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=self.timeout_s)) as client:
                async with client.request(
                    method, url, params=params, json=json, allow_redirects=False,
                    headers=locale.internal_request_headers(headers),
                ) as response:
                    try:
                        body = await response.json(content_type=None)
                    except ValueError:
                        body = None
                    if response.status >= 300:
                        told = body if isinstance(body, dict) else {}
                        code = str(told.get("code") or told.get("error_code") or "")
                        # Each service has its own words for these.
                        said = next((told[key] for key in ("description", "detail", "message", "msg") if told.get(key)), "")
                        more = told.get("error_details") or told.get("details") or code
                        raise CallFailed(response.status, code, str(said)[:300], str(more)[:500])
                    return body
        except (aiohttp.ClientError, asyncio.TimeoutError) as exc:
            raise CallTimeout(str(exc) or type(exc).__name__) from exc


class Target(BaseModel):
    """Something a task can be started on, found by name."""

    id: str
    name: str
    detail: str = ""
    # What to put into start_task's params for it.
    params: dict[str, Any] = Field(default_factory=dict)


class Proposal(BaseModel):
    """What a start would do. Written by code; for L3 it is the confirmation card."""

    title: str = Field(max_length=200)
    target: str | None = None
    impact: list[str] = Field(default_factory=list)
    # What the check found; a start whose object no longer looks like this is refused.
    state: dict[str, Any] = Field(default_factory=dict)
    # What start() and reconcile() need. No credentials.
    payload: dict[str, Any] = Field(default_factory=dict)
    link: str | None = None
    # With launch="page": where to take the user, as navigate's page and params, and what
    # to ask the assistant of that page once they are there.
    page: str | None = None
    page_params: dict[str, str] = Field(default_factory=dict)
    request: str | None = None


class TaskState(BaseModel):
    # None: the executor named a state this version does not know. The last one stays, marked stale.
    status: TaskStatus | None
    reason: Literal["executor"] | None = None
    detail: str | None = Field(default=None, max_length=500)
    link: str | None = None


class Started(BaseModel):
    external_ref: dict[str, Any]
    state: TaskState = Field(default_factory=lambda: TaskState(status="running"))


class Running(BaseModel):
    """Work the user started on a page, as the executor lists it."""

    external_ref: dict[str, Any]
    title: str
    state: TaskState
    started_at: int | None = None


@dataclass(frozen=True)
class TaskAdapter:
    # Never changed once released.
    type: str
    title: Text
    # A line in the directory the model reads.
    summary: Text
    params: type[BaseModel]
    edition: Edition
    # Of the start itself. With L3 the proposal is the card.
    level: Level
    find_targets: Callable[[TaskContext, str], Awaitable[list[Target]]]
    # Checks and changes nothing. Raises Rejected.
    prepare: Callable[[TaskContext, BaseModel], Awaitable[Proposal]]
    launch: Literal["server", "page"] = "server"
    payload_version: int = 1
    # Required when the server launches it.
    start: Callable[[TaskContext, Proposal], Awaitable[Started]] | None = None
    # Also asked without a credential, for a user who is away: then on the in-cluster routes.
    status: Callable[[TaskContext, dict], Awaitable[TaskState]] | None = None
    # After a start without an answer: the work it began, or None when there is none.
    reconcile: Callable[[TaskContext, Proposal, int], Awaitable[Started | None]] | None = None
    cancel: Callable[[TaskContext, dict], Awaitable[TaskState]] | None = None
    # Unfinished work this user started on a page.
    list_running: Callable[[TaskContext], Awaitable[list[Running]]] | None = None
    # What finished work changed, for the pages that show it.
    resources: Callable[[dict, dict], list[ResourceKey]] | None = None
    # L2: takes the start back, for a day after it. Raises Rejected when it no longer can.
    undo: Callable[[TaskContext, dict], Awaitable[None]] | None = None

    def check(self) -> None:
        if self.launch == "server" and not (self.start and self.status and self.reconcile):
            raise ValueError(f"task adapter {self.type} must have start, status and reconcile")
        if self.launch == "server" and self.level == "L2" and not self.undo:
            raise ValueError(f"task adapter {self.type} must have undo")


@dataclass(frozen=True)
class NotificationKind:
    """A bkn-notify kind that says how a piece of work ended."""

    kind: str
    task_type: str
    status: TaskStatus
    # The notification's fields -> the external_ref of the work, or None when it names none.
    external_ref: Callable[[dict], dict | None]


# ---- Agents sent out in the background ----


class SubAgentConclusion(BaseModel):
    """How the run went, for the user and for whoever sent it out."""

    summary: str = Field(description="The conclusion, at most 300 characters, in the language of the goal.")
    needs_attention: bool = Field(description="Whether the user should look at this: a problem, a failure, an open question.")
    changes: list[str] = Field(default_factory=list, description="What was changed, one line each. Empty when nothing was.")

    @field_validator("summary")
    @classmethod
    def _short(cls, value: str) -> str:
        return value if len(value) <= 300 else value[:299] + "…"


@dataclass(frozen=True)
class Budget:
    """Limits of one run; None keeps the default of config."""

    max_turns: int | None = None
    max_tool_calls: int | None = None
    timeout_s: int | None = None
    max_tokens: int | None = None


@dataclass
class SubAgentContext:
    """One background run as a spec's own code sees it."""

    account: Account
    task_id: str
    agent_id: str
    kn_id: str
    goal: str
    # What the run was started with and what its code keeps; stored with the task. Once the
    # run ended, "limit_reached" is true when its last part used up its rounds, tool calls,
    # tokens or time.
    payload: dict[str, Any]
    # The run's execution credential ("Bearer bex_..."), in memory only. It is renewed
    # when the run goes on after a wait, so ask each time.
    credential: Callable[[], str | None]
    # Raises when the grant behind the run was withdrawn or ran out.
    check_grant: Callable[[], Awaitable[None]]
    # What the run produced, shown at GET /tasks/{id}/result; stored with the task.
    result: dict[str, Any] = field(default_factory=dict)
    schedule_id: str | None = None
    # The conversation it was sent out from.
    thread_id: str | None = None

    def calls(self, timeout_s: float = 30.0) -> TaskContext:
        return TaskContext(self.account, self.credential(), timeout_s)


@dataclass(frozen=True)
class PreparedInput:
    message: str


@dataclass(frozen=True)
class PolicyTool:
    """A tool written in code, with how far it may act on its own."""

    name: str
    policy: ToolPolicy
    # Called once per part of a run. The tool may suspend the run on outside work with
    # autonomy.wait_external(ref); poll_external below says when it is over.
    build: Callable[[SubAgentContext], Any]


@dataclass(frozen=True)
class SubAgentSpec:
    agent_id: str
    summary: Text
    edition: Edition
    # Query tools of the Context Loader it may call, out of those the Agent mounts.
    allowed_tools: frozenset[str] = frozenset()
    # Context Loader tools that change something, each with its policy.
    write_tools: Mapping[str, ToolPolicy] = field(default_factory=dict)
    extra_tools: Sequence[PolicyTool] = ()
    # Built-in provider tools of the Agent it may keep, each with its policy.
    builtin_tools: Mapping[str, ToolPolicy] = field(default_factory=dict)
    # Added to the Agent's prompt, which was written for its page: what is different here.
    note: str | None = None
    model: str | None = None
    budget: Budget = Budget()
    # What else a run uses, said beside its budget on the card of a schedule.
    budget_note: Text | None = None
    task_type: str = SUBAGENT_TASK
    # Below: code before, around and after the run.
    # None: there is nothing to do, and no model is called. payload and result may be filled.
    prepare_input: Callable[[SubAgentContext], Awaitable[PreparedInput | None]] | None = None
    # Whether outside work a tool waits for is over: the text the tool returns, or None.
    poll_external: Callable[[SubAgentContext, dict], Awaitable[str | None]] | None = None
    # Told the conclusion once the run ended.
    on_result: Callable[[SubAgentContext, SubAgentConclusion], Awaitable[None]] | None = None
    # Told instead that the run failed or was cancelled: fills ctx.result with what it leaves
    # behind for the user. It has ctx.payload only and calls nothing.
    on_failure: Callable[[SubAgentContext], Awaitable[None]] | None = None
    # How a result that is still open stands, now that the user may have taken it up on
    # another page: the new result, or None when nothing changed. Also called without the
    # user's credential, so it reads in-cluster routes only.
    settle: Callable[[TaskContext, dict], Awaitable[dict | None]] | None = None
    # POST /tasks/{id}/revert and /abandon, as the signed-in user; the answer is the new result.
    revert: Callable[[TaskContext, dict, list[dict]], Awaitable[dict]] | None = None
    abandon: Callable[[TaskContext, dict], Awaitable[dict]] | None = None
    # What a run may be sent out for more than its default: whether the user may.
    authorize: Callable[[TaskContext, str], Awaitable[None]] | None = None

    @property
    def policies(self) -> dict[str, ToolPolicy]:
        """Of every tool it has beside the queries."""
        return {**self.write_tools, **self.builtin_tools, **{t.name: t.policy for t in self.extra_tools}}

    @property
    def writes(self) -> bool:
        return any(p.level not in ("L0", "L1") for p in self.policies.values())

    def check(self) -> None:
        named = self.policies
        for name, policy in named.items():
            level = policy.level
            if level == "L3" and policy.describe is None:
                raise ValueError(f"{self.agent_id}: tool {name} needs describe")
            if level == "L2" and policy.undo is None:
                raise ValueError(f"{self.agent_id}: tool {name} needs undo")
        if self.task_type == OPTIMIZATION_TASK and any(p.level not in ("L0", "L1") for p in named.values()):
            raise ValueError(f"{self.agent_id}: an optimizer changes drafts only")


# ---- Conditions a schedule can watch ----


@dataclass(frozen=True)
class Reading:
    """A condition looked at now."""

    # Shown to the user: "pass rate 92%", "3 changes".
    text: str
    # For a goal: compared with the target.
    value: float | None = None
    # For an event: identifies what is new. Empty when there is nothing; a run
    # starts when it differs from the one last dealt with.
    mark: str = ""


@dataclass(frozen=True)
class Condition:
    name: str
    summary: Text
    edition: Edition
    # Whether it can be a goal, held against a target value.
    goal: bool
    params: type[BaseModel]
    # kn_id is the schedule's network. Called with the grant's credential, never a model.
    # Raises Rejected, with the reason for the user, when there is nothing it could read.
    read: Callable[[TaskContext, str, BaseModel], Awaitable[Reading]]
    # False: it is about the user's own work, and kn_id may be empty.
    of_network: bool = True


# ---- The directory ----

_adapters: dict[str, TaskAdapter] = {}
_kinds: dict[str, NotificationKind] = {}
_subagents: dict[str, SubAgentSpec] = {}
_conditions: dict[str, Condition] = {}
# Of the platform's APIs, beside the core's own: app.assistant.apis.Catalog.
_api_catalogs: dict[str, Any] = {}
_paid: list[tuple[dict, str]] = []
# Paid Agents the core names without having them, for "needs the ... edition".
NAMED_ONLY_AGENTS: dict[str, tuple[Text, Edition]] = {
    "studio_smart_qa_write": (
        Text(*tr("Queries a network and runs its actions; asks the user before each change")),
        "professional",
    ),
    "graph_explorer": (Text(*tr("Explores instances along relations: links and paths")), "professional"),
    "eval_assistant": (Text(*tr("Reads evaluation results and suggests test cases")), "professional"),
    "object_metric_designer": (Text(*tr("Designs metrics")), "professional"),
    "analysis_writer": (Text(*tr("Writes an analysis up as a report")), "professional"),
}
# Paid task types the core names without having them, for "needs the ... edition".
NAMED_ONLY: dict[str, tuple[Text, Edition]] = {
    "bkn-project.build": (Text(*tr("Build a knowledge network from a description")), "professional"),
    "bkn-project.create": (Text(*tr("Create a construction project")), "professional"),
    "eval.run": (Text(*tr("Evaluate a knowledge network")), "professional"),
    "whatif.run": (Text(*tr("What-if analysis")), "enterprise"),
}


def _add(into: dict, key: str, item: Any, paid: bool) -> None:
    if key in into:
        raise ValueError(f"{key} is already registered with the assistant")
    into[key] = item
    if paid:
        _paid.append((into, key))


def add_task_adapter(adapter: TaskAdapter, *, paid: bool = False) -> None:
    adapter.check()
    _add(_adapters, adapter.type, adapter, paid)


def add_notification_kinds(kinds: Sequence[NotificationKind], *, paid: bool = False) -> None:
    for kind in kinds:
        _add(_kinds, kind.kind, kind, paid)


def add_subagent(spec: SubAgentSpec, *, name: str | None = None, paid: bool = False) -> None:
    """`name` is what dispatch_subagents calls it; the Agent's id when left out. One
    Agent can be in the directory twice, read-only and allowed to change data."""
    spec.check()
    _add(_subagents, name or spec.agent_id, spec, paid)


def add_condition(condition: Condition, *, paid: bool = False) -> None:
    _add(_conditions, condition.name, condition, paid)


def add_api_catalog(name: str, catalog: Any, *, paid: bool = False) -> None:
    _add(_api_catalogs, name, catalog, paid)


def reset_paid() -> None:
    """Forget what the paid distribution added."""
    for into, key in _paid:
        into.pop(key, None)
    _paid.clear()


def adapters() -> dict[str, TaskAdapter]:
    return dict(_adapters)


def notification_kinds() -> dict[str, NotificationKind]:
    return dict(_kinds)


def subagents() -> dict[str, SubAgentSpec]:
    return dict(_subagents)


def conditions() -> dict[str, Condition]:
    return dict(_conditions)


def api_catalogs() -> dict[str, Any]:
    return dict(_api_catalogs)


def optimizer() -> tuple[str, SubAgentSpec] | None:
    """The Agent that improves a network's draft, with its directory name."""
    return next(((name, s) for name, s in _subagents.items() if s.task_type == OPTIMIZATION_TASK), None)


def missing_edition(task_type: str) -> Edition | None:
    """The edition a task type needs that this deployment does not have; None when it
    can be used or is not a task type at all."""
    if adapter := _adapters.get(task_type):
        return None if served(adapter.edition) else adapter.edition
    return NAMED_ONLY[task_type][1] if task_type in NAMED_ONLY else None
