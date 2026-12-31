# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""How far a tool may act on its own, decided in code by what the call leads to.

L0 reads or only changes what is on screen. L1 changes only the user's own
sandbox and can be taken back. L2 is a real change that affects only the user and
can be undone. L3 cannot be undone, reaches other people, costs a lot or leaves the
platform. The run stops before every step but those of L0 and the user decides. For L1
and L2 a user can say that a tool need not ask; for L3 nobody can. A tool that declares
nothing is L3.

AutonomyPolicy is the outermost wrapper of every tool call, outside the evidence
record and the tool call cap: a run that stops here has not called the tool yet.
LangGraph starts a stopped call again from the top when the run continues, so
whether an approved step already ran is read from its stored record, not from the
graph.
"""

import logging
from dataclasses import dataclass, field
from typing import Any, Awaitable, Callable, Literal, Mapping, Protocol

from jsonschema import Draft202012Validator
from langchain.agents.middleware import AgentMiddleware
from langchain_core.messages import AIMessage, ToolMessage
from langchain_core.tools import ToolException
from langgraph.errors import GraphBubbleUp
from langgraph.types import interrupt
from pydantic import BaseModel, Field, ValidationError

from app.core.sensitive import holds_credential

logger = logging.getLogger("bkn-agent.autonomy")

Level = Literal["L0", "L1", "L2", "L3"]


class ResourceKey(BaseModel):
    """Something a page can show, named so that the page can reload just it."""

    type: str
    kn_id: str | None = None
    id: str = ""
    # Of `object_instances`: the identities of those that changed, where they are known.
    instances: list[dict] | None = Field(None, exclude_if=lambda value: value is None)


class Undo(BaseModel):
    """The ordinary call that takes a step back, for the user's page to send."""

    method: Literal["POST", "DELETE"]
    # Below /api/bkn-agent/v1/me/assistant.
    path: str


class ApprovalCard(BaseModel):
    """What the user decides on, written by code from the arguments and a read-only check."""

    title: str
    target: str | None = None
    impact: list[str] = Field(default_factory=list)
    # What must be read to its end, like code that would run: each with its label, never cut.
    whole: list[tuple[str, str]] = Field(default_factory=list)
    # What the check found. A step whose object no longer looks like this is not run.
    state: dict[str, Any] = Field(default_factory=dict)


@dataclass(frozen=True)
class Approved:
    """A confirmed step, about to be carried out for the user who confirmed it."""

    # The same however often the step is tried.
    idempotency_key: str
    # That user's own Authorization header, never the run's credential.
    credential: str | None = None
    # What Governed named when an earlier try was held back.
    ref: dict | None = None


class Governed(Exception):
    """The step was not run: it needs an approval given elsewhere first."""

    def __init__(self, ref: dict, detail: str, link: str | None = None):
        super().__init__(detail)
        self.ref, self.detail, self.link = ref, detail, link


@dataclass(frozen=True)
class ToolPolicy:
    # May depend on the arguments: a message to oneself is not one to a colleague.
    level: Level | Callable[[dict], Level] = "L3"
    # For a level that depends on the arguments: whether it can be L1 or L2.
    may_be_unasked: bool = False
    # The read-only check behind an L3 card, run again before the step runs.
    describe: Callable[[Any, dict], Awaitable[ApprovalCard]] | None = None
    # Arguments the user may change on the card.
    editable: frozenset[str] = field(default_factory=frozenset)
    # The step is done by the user's page: gives what to ask of it, or raises
    # ToolException. The tool itself is not called; the page's answer is its result.
    client_action: Callable[[Any, dict], dict] | None = None
    # What the step changed, from its arguments and result, for the pages that show it.
    resources: Callable[[dict, str], list[ResourceKey]] | None = None
    # L2: how to take the step back, from its arguments and result; None when it
    # changed nothing.
    undo: Callable[[dict, str], Undo | None] | None = None
    # L3 in a background run: carries the confirmed step out in place of the tool, as
    # the user who confirmed it. ToolException: it was refused. Governed: not yet.
    execute: Callable[[Any, dict, Approved], Awaitable[str]] | None = None
    # L3 in a background run, when the step only starts something: from its result, waits
    # until that is over, with wait_external() if it takes long, and gives the outcome.
    follow: Callable[[Any, str], Awaitable[str]] | None = None
    # Which steps count as the same action, for "do not ask again in this run".
    kind_of: Callable[[dict], str] | None = None
    # Where the user can look up whether the step ran, when that is not known here.
    record_link: Callable[[Any, dict], str | None] | None = None

    @property
    def can_be_unasked(self) -> bool:
        return self.may_be_unasked or self.level in ("L1", "L2")

    def level_of(self, args: dict) -> Level:
        return self.level(args) if callable(self.level) else self.level


class DecidedItems(Protocol):
    """The stored record of the card a continued run was decided on."""

    def card(self, item_id: str) -> dict | None: ...

    async def start(
        self, item_id: str, *, unchanged: bool
    ) -> tuple[Literal["run", "changed", "done", "failed", "unknown"], str]:
        """Mark the step as running and say so, unless it was started before, in
        which case what is known of it, or unless its object changed."""
        ...

    async def finish(self, item_id: str, status: Literal["done", "failed", "unknown"], result: str) -> None: ...

    def approved(self, item_id: str) -> Approved: ...

    async def hold(self, item_id: str, ref: dict) -> None:
        """The step was not run and will be tried again with this ref."""
        ...


_OUTCOME_UNKNOWN = (
    "This step was started but its outcome is unknown. Do not treat it as done and do not run it "
    "again; check the current state first and tell the user."
)


@dataclass(frozen=True)
class Change:
    """A step that was carried out and changed something."""

    item_id: str
    tool: str
    level: Level
    resources: list[ResourceKey]
    undo: Undo | None = None


def wait_external(ref: dict) -> str:
    """Called inside a tool of a background run: the run is put aside until the outside
    work is over, and this returns what came of it. The tool runs again from its top
    then, so it must find the work it already started and not start it twice."""
    return interrupt({"kind": "wait_external", "ref": ref})


class AutonomyPolicy(AgentMiddleware):
    def __init__(
        self,
        context: Any,
        policies: Mapping[str, ToolPolicy],
        unasked: frozenset[str] = frozenset(),
        decided: DecidedItems | None = None,
        on_change: Callable[[Change], Awaitable[None]] | None = None,
        standing: Callable[[dict], Awaitable[DecidedItems | None]] | None = None,
    ):
        super().__init__()
        self.context = context
        self.policies = policies
        # The tools the user lets act without asking, where their level allows it.
        self.unasked = unasked
        self.decided = decided
        self.on_change = on_change
        # Given a step: the record of its approval when the user said not to be asked
        # again about this kind of step and was not asked about this one, else None.
        self.standing = standing

    async def awrap_tool_call(self, request, handler):
        call = request.tool_call
        name, args, item_id = call["name"], call.get("args") or {}, call["id"]
        if request.tool is None:
            return await handler(request)  # Not a tool of this run: the node says so to the model.
        policy = self.policies.get(name, ToolPolicy())

        def answer(content: str, error: bool = True, artifact: Any = None) -> ToolMessage:
            return ToolMessage(
                content=content, tool_call_id=item_id, name=name, status="error" if error else "success",
                artifact=artifact,
            )

        if policy.client_action:
            if self._second_of_its_turn(request, name, item_id):
                return answer("The page can be changed this way only once per answer. Nothing was done.")
            try:
                action = policy.client_action(self.context, args)
            except ToolException as exc:
                return answer(str(exc))
            result = interrupt({"kind": "client_action", "item_id": item_id, "action": action})
            return answer(result["content"], error=not result["ok"], artifact=result.get("artifact"))

        level = policy.level_of(args)
        if level == "L0" or (level != "L3" and name in self.unasked):
            message = await handler(request)
            await self._changed(policy, level, call, args, message)
            return message

        # The card must not ask the user about a call that could never run.
        if problem := _invalid(request.tool, args):
            return answer(problem)
        if holds_credential(args):
            return answer("The arguments contain what looks like a credential. It was not run or stored.")
        record = self.decided if self.decided and self.decided.card(item_id) else None
        try:
            card = (
                await policy.describe(self.context, args)
                if policy.describe
                else ApprovalCard(title=name)
            ).model_dump(mode="json")
        except ToolException as exc:
            card = None
            if record is None:
                return answer(str(exc))
        step = {
            "kind": "approval",
            "item_id": item_id,
            "tool": name,
            "args": args,
            "card": card,
            "editable": sorted(policy.editable),
            "reason": spoken(request.state)[:300],
            # Of a tool the user could let act without asking, every step is the same.
            "same_action": policy.kind_of(args) if policy.kind_of else None if level == "L3" else name,
            "record_link": policy.record_link(self.context, args) if policy.record_link else None,
        }
        # Asked first also when the run continues: a step that was let through without a
        # question must not take the answer to a later question for its decision.
        if self.standing and (free := await self.standing(step)):
            record, decision = free, {"type": "approve"}
        else:
            decision = interrupt(step)
        if decision["type"] == "reject":
            said = (decision.get("message") or "").strip()
            return answer(
                "The user declined this step; it was not run."
                + (f" The user said: {said}" if said else "")
            )
        shown = record.card(item_id) if record else None
        if shown is None:
            return answer("The confirmation of this step was not found; it was not run.")
        if decision["type"] == "edit":
            args = {**args, **{key: value for key, value in decision["args"].items() if key in policy.editable}}
            if problem := _invalid(request.tool, args):
                return answer(problem)
        # Asked before comparing: a step that already ran has changed its object.
        state, result = await record.start(
            item_id, unchanged=card is not None and card["state"] == shown["state"]
        )
        if state == "changed":
            return answer(
                "What this step acts on changed after the user confirmed it; it was not run. "
                "Look at the current state and ask again if it is still wanted."
            )
        if state == "done" and policy.follow:  # Started before the run was put aside.
            return await self._follow(policy, level, call, args, answer, result)
        if state != "run":
            return answer(result or _OUTCOME_UNKNOWN, error=state != "done")
        try:
            if policy.execute:
                message = await self._execute(policy, args, record, item_id, answer)
            else:
                message = await handler(request.override(tool_call={**call, "args": args}))
        except GraphBubbleUp:
            raise
        except Exception:
            # It may have gone through: a timeout says nothing about the other side.
            logger.exception("approved step %s ended without a result", name)
            await record.finish(item_id, "unknown", _OUTCOME_UNKNOWN)
            return answer(_OUTCOME_UNKNOWN)
        text = message.content if isinstance(message.content, str) else str(message.content)
        await record.finish(item_id, "failed" if message.status == "error" else "done", text)
        await self._changed(policy, level, call, args, message)
        if policy.follow and message.status != "error":
            return await self._follow(policy, level, call, args, answer, text)
        return message

    async def _follow(self, policy: ToolPolicy, level: Level, call: dict, args: dict, answer, started: str):
        try:
            said = await policy.follow(self.context, started)
        except GraphBubbleUp:
            raise
        except Exception:  # Its start stands: the run goes on with what that said.
            logger.exception("step %s could not be followed to its end", call["name"])
            said = started
        message = answer(said, error=False)
        await self._changed(policy, level, call, args, message)  # Only now can a page see it.
        return message

    async def _execute(self, policy: ToolPolicy, args: dict, record: DecidedItems, item_id: str, answer):
        while True:
            try:
                return answer(await policy.execute(self.context, args, record.approved(item_id)), error=False)
            except ToolException as exc:
                return answer(str(exc))
            except Governed as held:
                await record.hold(item_id, held.ref)
                interrupt({"kind": "governance", "item_id": item_id, "detail": held.detail, "link": held.link})

    async def _changed(self, policy: ToolPolicy, level: Level, call: dict, args: dict, message) -> None:
        if self.on_change is None or not isinstance(message, ToolMessage) or message.status == "error":
            return
        text = message.content if isinstance(message.content, str) else str(message.content)
        try:
            resources = policy.resources(args, text) if policy.resources else []
            undo = policy.undo(args, text) if policy.undo and level == "L2" else None
            if resources or undo:
                await self.on_change(Change(call["id"], call["name"], level, resources, undo))
        except Exception:  # The step is done; a page that is not told reloads later.
            logger.exception("the change of tool %s could not be described", call["name"])

    @staticmethod
    def _second_of_its_turn(request, name: str, item_id: str) -> bool:
        """Whether another navigation of this answer came first. Read from the
        thread, so a continued run decides the same way."""
        if name != "navigate":
            return False
        for message in reversed(request.state["messages"]):
            if message.type == "human":
                return False
            if isinstance(message, ToolMessage) and message.name == name and message.status != "error":
                return True
            if isinstance(message, AIMessage):
                same = [call["id"] for call in message.tool_calls if call["name"] == name]
                if item_id in same and same[0] != item_id:
                    return True
        return False


def spoken(state) -> str:
    """What the model said as it asked for the step."""
    for message in reversed(state["messages"]):
        if isinstance(message, AIMessage):
            return message.content if isinstance(message.content, str) else ""
    return ""


def _invalid(tool, args: dict) -> str | None:
    schema = tool.args_schema
    if isinstance(schema, dict):
        wrong = [(e.path, e.message) for e in Draft202012Validator(schema).iter_errors(args)]
    else:
        try:
            schema.model_validate(args)
            return None
        except ValidationError as exc:
            wrong = [(e["loc"], e["msg"]) for e in exc.errors()]
    said = [": ".join(filter(None, (".".join(map(str, path)), message))) for path, message in wrong]
    return "Invalid arguments: " + "; ".join(said) if said else None
