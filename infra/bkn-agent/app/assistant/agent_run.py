# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""One part of a background run: the Agent with what it may use, run until it ends or waits.

The run goes through the same turn as every other execution (app.routers.executions);
its thread is the task's id. What to do with the outcome is app.assistant.background's.
"""

import json
import logging
import re
import uuid
from dataclasses import dataclass, field
from typing import Any

from langchain.agents.middleware import AgentMiddleware
from langchain_core.messages import AIMessage
from langgraph.errors import GraphRecursionError
from pydantic import ValidationError

from app import dao, db
from app.assistant import approvals, memory, registry, store, usage
from app.assistant.common import text
from app.assistant.i18n import tr
from app.assistant.tables import AssistantTaskRow
from app.config import config
from app.core import builtin_tools
from app.core.agent_settings import merge
from app.core.autonomy import AutonomyPolicy, Change, ToolPolicy, spoken
from app.core.public_chat import PublicChat
from app.core.turn_messages import internal_instruction
from app.core.unfinished_answer import _counted, _text, unfinished
from app.models import AgentLimits, AgentOut
from app.routers import executions

logger = logging.getLogger("bkn-agent.assistant.run")

PROTOCOL = "assistant-run"

_ENDING = (
    "\n\nYou cannot ask questions in this run: where the goal leaves something open, decide, and say what you "
    "assumed. The platform puts a step that changes something before the user, unless they allowed it "
    "beforehand, and runs it only with their consent: what ran, the user agreed to. "
    "The platform brings your conclusion to the user, by email too when they asked for it: do not send it "
    "yourself, and say nothing of sending. "
    "End your answer with this block and nothing after it:\n"
    "```conclusion\n"
    '{"summary": "<the conclusion, at most 300 characters of plain text, in the language of the goal>", '
    '"needs_attention": <true or false>, "changes": ["<one line for each thing you changed>"]}\n'
    "```\n"
    "needs_attention is true when the user should look at it: a problem found, something that failed, "
    "an open question."
)
_CARRY_ON = (
    "This run was interrupted while you were working. Go on from what is above. A call without a result may "
    "or may not have run: look at the current state before you change anything again. End with the "
    "conclusion block as asked."
)
_NO_CONCLUSION = (
    "Your answer does not end with the conclusion block, so the user would get no conclusion. Write your "
    "complete answer again, only what you found and did, and end it with the block as asked: only your "
    "next reply is kept."
)
_CONCLUSION = re.compile(r"\s*```conclusion\s*\n(.*?)\n?\s*```\s*$", re.S)
# What a notification cannot show of an answer: tables and rules, and the signs of the rest.
_DRAWN = re.compile(r"^\s*(?:\|.*|[-*_]{3,}\s*|```.*)$|^\s*(?:#+|[-*+>])\s+|\*\*|`", re.M)


@dataclass
class Outcome:
    run_id: str
    # succeeded, failed, cancelled or paused
    status: str
    # The answer without its conclusion block.
    answer: str = ""
    conclusion: registry.SubAgentConclusion | None = None
    # The answer broke off at the length the model may write.
    cut_off: bool = False
    failure: str = ""
    # What the run waits for, as (interrupt id, value).
    waits: list[tuple[str, dict]] = field(default_factory=list)


class _TokenLimit(AgentMiddleware):
    """Ends the run like any other used-up limit: with a closing answer."""

    def __init__(self, public: PublicChat, limit: int):
        super().__init__()
        self.public, self.limit = public, limit

    async def awrap_model_call(self, request, handler):
        used = self.public.usage
        if used.get("input_tokens", 0) + used.get("output_tokens", 0) >= self.limit:
            raise GraphRecursionError(f"{self.limit} tokens are used")
        return await handler(request)


class _Concludes(AgentMiddleware):
    """Asks once more for an answer without a conclusion that can be read. At the end of its
    tool calls a model may write a notice of its own instead, which the user would then read
    as the outcome."""

    async def awrap_model_call(self, request, handler):
        response = await handler(request)
        last = response.result[-1] if response.result else None
        if not isinstance(last, AIMessage) or last.tool_calls or unfinished(last):
            return response
        answer = _text(last.content)
        if not answer.strip() or _split(answer)[0]:
            return response
        logger.warning("the answer of a run has no conclusion; asking for it once more")
        asked = [*request.messages, last, internal_instruction(_NO_CONCLUSION)]
        return _counted(await handler(request.override(messages=asked)), last.usage_metadata)


class _Progress(AgentMiddleware):
    """Shows with the task what the run is at: how many calls it made and what it said last."""

    def __init__(self, task_id: str, calls: int):
        super().__init__()
        self.task_id, self.calls = task_id, calls

    async def awrap_tool_call(self, request, handler):
        self.calls += 1
        said = " ".join(spoken(request.state).split())[:100]
        done = text(*tr("Tool call {calls}", calls=self.calls))
        await store.move(
            self.task_id, "running", only_from={"running"}, f_detail=f"{said} ({done})" if said else done
        )
        return await handler(request)


class _KeepsPayload(AgentMiddleware):
    """Stores what a spec's own tools noted down as soon as they did: after a restart the
    run must know of work it already started elsewhere."""

    def __init__(self, ctx: registry.SubAgentContext):
        super().__init__()
        self.ctx, self.kept = ctx, json.dumps(ctx.payload)

    async def awrap_tool_call(self, request, handler):
        try:
            return await handler(request)
        finally:
            if self.kept != (now := json.dumps(self.ctx.payload)):
                self.kept = now
                await store.keep(self.ctx.task_id, f_payload=json.loads(now))


def _split(answer: str) -> tuple[registry.SubAgentConclusion | None, str]:
    """The conclusion an answer ends with, None when it cannot be read, and the answer without it."""
    found = _CONCLUSION.search(answer)
    if not found:
        return None, answer
    said = answer[: found.start()]
    try:
        return registry.SubAgentConclusion.model_validate_json(found.group(1)), said
    except ValidationError:
        return None, said


def read_conclusion(answer: str) -> tuple[registry.SubAgentConclusion, str]:
    """The conclusion an answer ends with, and the answer without it. One that cannot be
    read is for the user to look at."""
    conclusion, said = _split(answer)
    if conclusion:
        return conclusion, said
    plain = " ".join((_DRAWN.sub("", said).strip() or said).split())
    return registry.SubAgentConclusion(summary=plain[:300], needs_attention=True), said


async def read_answer(session, task: AssistantTaskRow) -> tuple[str, list[dict]] | None:
    """The whole answer of a run's last part, without its conclusion, and the source texts it
    rests on; None when it gave none."""
    run_id = (task.f_external_ref or {}).get("run_id")
    stored = await dao.get_task(session, run_id) if run_id else None
    if not stored or stored.status != "succeeded":
        return None
    result = executions._decode(stored).result
    return read_conclusion(result["answer"])[1], result.get("citations") or []


def _narrowed(agent: AgentOut, spec: registry.SubAgentSpec | None) -> AgentOut:
    """The Agent as a background run starts it: its Context Loader tools, the built-in
    ones the spec names, and the limits of such a run."""
    budget = spec.budget if spec else registry.Budget()
    limits = agent.limits or AgentLimits()

    def least(own: int | None, given: int | None, default: int) -> int:
        return given or min(own or default, default)

    kinds = {"context_loader", "builtin"} if spec and spec.builtin_tools else {"context_loader"}
    tools = [ref for ref in agent.tools if ref.get("type") in kinds]
    if not any(ref["type"] == "context_loader" for ref in tools):
        tools.append({"type": "context_loader"})  # The spec names the queries an Agent of a page does without.
    return agent.model_copy(update={
        "model": (spec and spec.model) or agent.model,
        "tools": tools,
        "limits": limits.model_copy(update={
            "max_turns": budget.max_turns or limits.max_turns,
            "max_tool_calls": least(limits.max_tool_calls, budget.max_tool_calls, config.ASSISTANT_RUN_TOOL_CALLS),
            "timeout_s": least(limits.timeout_s, budget.timeout_s, config.ASSISTANT_RUN_TIMEOUT_S),
        }),
    })


def _policies(spec: registry.SubAgentSpec | None, query: frozenset[str]) -> dict[str, ToolPolicy]:
    # What is not listed asks the user first. What it declares L1 is its own draft: the user
    # agreed to that when sending it out.
    return {name: ToolPolicy("L0") for name in query | {"read_skill_file"}} | (spec.policies if spec else {})


def _message(ctx: registry.SubAgentContext, role: str) -> str:
    asked = ctx.payload.get("message") or ctx.goal
    return (f"Your part: {role}\n\nThe goal: {asked}" if role else asked) + _ENDING


async def _standing(ctx: registry.SubAgentContext, run_id: str, credential: str | None, asked: set[str], step: dict):
    """The approval of a step the user said not to be asked about in this run, or None."""
    if step["item_id"] in asked:
        return None
    kinds = ctx.payload.get("no_ask") or {}
    taken = kinds.get(step["same_action"])
    if taken is None:
        return None
    if step["item_id"] not in taken:
        if credential is None or len(taken) >= approvals.MAX_NOT_ASKED:
            return None
        taken.append(step["item_id"])
    row = await approvals.not_asked(ctx.account, ctx.task_id, run_id, step)
    return approvals.Decided(row, credential=credential)


async def run(
    ctx: registry.SubAgentContext,
    spec: registry.SubAgentSpec | None,
    agent: AgentOut,
    *,
    source: str,
    credential: str | None = None,
    resume: dict[str, Any] | None = None,
) -> Outcome:
    """Run until the Agent ends or waits. `resume` goes on where it waited, or starts over
    from what the thread holds when it no longer waits there. Confirmed steps are done with
    `credential`, the user's own."""
    account = ctx.account
    async with db.SessionLocal() as session:
        paused = await dao.paused_execution(session, ctx.task_id) if resume is not None else None
        cards = await approvals.of_thread(session, ctx.task_id)
        network = await dao.get_network_setting(session, agent.agent_id, ctx.kn_id)
        user = await dao.get_user_setting(session, agent.agent_id, account.account_id)
        version = await dao.current_version(session, agent.agent_id)
        fills = {} if paused else await approvals.open_call_results(session, ctx.task_id, None)
        settings = await memory.settings(session, account)
    before = paused.f_input["paused"] if paused else {}
    if paused:
        # The Agent as the run began with it.
        agent = AgentOut.model_validate(paused.f_input["agent_snapshot"])
    else:
        agent = _narrowed(agent, spec)
    effective = merge(
        agent,
        executions._layer(network), network.f_version if network else 0,
        executions._layer(user), user.f_version if user else 0,
    )
    agent = effective.agent

    run_id = paused.f_task_id if paused else str(uuid.uuid4())
    message = _message(ctx, ctx.payload.get("role") or "")
    query = (spec and spec.allowed_tools) or frozenset(ctx.payload.get("tools") or ()) or registry.QUERY_TOOLS
    public = PublicChat(run_id, ctx.kn_id)
    public.saves_each_step = True
    public.carry_on = _CARRY_ON
    public.fills = fills
    public.resume = resume if paused else None
    public.usage, public.spent = dict(before.get("usage") or {}), before.get("spent") or {}
    public.instructions = effective.instructions
    public.allowed_tools = set(query if effective.allowed_tools is None else query & effective.allowed_tools)
    provider = builtin_tools.provider_of(agent.tools)
    if spec:
        public.allowed_tools |= set(spec.write_tools)
        kept = set(spec.builtin_tools)
        public.allowed_builtin_tools = (
            kept if effective.allowed_builtin_tools is None else kept & effective.allowed_builtin_tools
        )
        for one in spec.extra_tools:
            tool = one.build(ctx)
            tool.handle_tool_error = True
            public.extra_tools.append(tool)
    if provider:
        public.builtin_run = builtin_tools.Run(
            provider=provider, kn_id=ctx.kn_id, context=provider.context_model.model_validate({}),
            account_id=account.account_id, account_type=account.account_type, run_id=run_id,
            state=before.get("state") or {},
        )

    async def on_change(change: Change) -> None:
        await store.record_changes(ctx.task_id, change.resources)

    asked = {
        item["item_id"] for row in cards for item in row.f_items if approvals.was_asked(row)
    }
    # A step that waits for the user keeps waiting, also when they let the tool act alone meanwhile.
    policies = _policies(spec, query)
    allowed = {*settings["unasked"], *(name for name, one in policies.items() if one.level == "L1")}
    unasked = frozenset(allowed).intersection(before.get("unasked", allowed))
    public.middleware = [
        AutonomyPolicy(
            ctx, policies, unasked,
            decided=approvals.Decided(*(row for row in cards if row.f_status == "decided"), credential=credential),
            on_change=on_change,
            standing=lambda step: _standing(ctx, run_id, credential, asked, step),
        ),
        _Progress(ctx.task_id, public.spent.get("tool_calls", 0)),
        _TokenLimit(public, (spec and spec.budget.max_tokens) or config.ASSISTANT_RUN_TOKENS),
        _Concludes(),
    ]
    if spec and spec.extra_tools:
        public.middleware.append(_KeepsPayload(ctx))

    outcome = Outcome(run_id, "failed")
    counted = dict(public.usage)

    async def on_pause():
        outcome.waits = [(item.id, item.value) for item in public.interrupts]
        return {"state": _storable(public.builtin_run), "unasked": sorted(unasked)}, []

    async def on_stored(_status: str) -> None:
        spent = {key: value - counted.get(key, 0) for key, value in public.usage.items()}
        if any(spent.values()):
            async with db.SessionLocal() as session:
                await usage.record(
                    session, account, source=source, model=agent.model or "", usage=spent, task_id=ctx.task_id
                )

    request = {"message": message, "context": {"kn_id": ctx.kn_id}}
    turn = executions.Turn(
        run_id=run_id, thread_id=ctx.task_id, agent=agent, account=account, message=message,
        context=request["context"], public=public, run=public.builtin_run,
        system_extension=spec.note if spec else None, on_pause=on_pause, on_stored=on_stored,
        begin=dao.continue_execution if paused else dao.begin_execution,
    )
    if not paused:
        async with db.SessionLocal() as session:
            await dao.drop_paused_executions(session, ctx.task_id)
            await dao.reserve_execution(
                session, run_id, agent.agent_id,
                {
                    "protocol": PROTOCOL,
                    "subject": executions._identity(account),
                    "request": request,
                    "agent_snapshot": agent.model_dump(mode="json"),
                    "agent_version": version.f_version if version else None,
                },
                account.account_id, ctx.task_id,
            )
    executions._thread_claims.add(ctx.task_id)
    async for _ in executions.turn_events(turn):
        pass  # Nobody reads the stream; the stored record is the outcome.
    if public.out_of_steps or public.calls_left.get("exhausted_emitted"):
        ctx.payload["limit_reached"] = True
    async with db.SessionLocal() as session:
        stored = executions._decode(await dao.get_task(session, run_id))
    outcome.status = stored.status
    if stored.status == "succeeded":
        outcome.conclusion, outcome.answer = read_conclusion(stored.result["answer"])
        outcome.cut_off = bool(stored.result.get("incomplete_reason"))
    elif stored.error:
        outcome.failure = stored.error["detail"]
    return outcome


def _storable(run: builtin_tools.Run | None) -> dict:
    """What a provider keeps of its run, where it can be stored; else it starts from nothing."""
    try:
        return json.loads(json.dumps(run.state)) if run else {}
    except (TypeError, ValueError):
        logger.warning("the state of provider %s cannot be kept over a pause", run.provider.name)
        return {}
