# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Tools that send Agents out in the background and read what they concluded."""

import json

from langchain_core.tools import StructuredTool, ToolException
from pydantic import BaseModel, Field
from sqlalchemy import select

from app import db
from app.assistant import agent_run, background, registry, store
from app.assistant.common import account_of, needs_edition, refusals, rests_on, show, text, tool
from app.assistant.i18n import tr
from app.assistant.tables import AssistantTaskRow
from app.config import config
from app.core import builtin_tools
from app.core.autonomy import ApprovalCard, Level, ToolPolicy

_SUMMARY_CHARS = 300
_ANSWER_CHARS = 4000


class _Run(BaseModel):
    agent: str = Field(
        description="A name from the Agent directory, the id of an Agent found with find_task_targets, or "
        f"{registry.COMPOSED} for one put together for this goal."
    )
    goal: str = Field(max_length=4000, description="What to find out or do, complete in itself: it sees nothing of this conversation.")
    kn_id: str | None = Field(None, description="The network it works in; the one on screen when left out.")
    title: str = Field("", max_length=200, description="A few words, in the user's language.")
    role: str = Field("", max_length=500, description=f"Only for {registry.COMPOSED}: the part it plays.")
    tools: list[str] = Field(
        default_factory=list, max_length=20,
        description=f"Only for {registry.COMPOSED}: the tools it gets, all when left out. Out of: "
        + ", ".join(sorted(registry.QUERY_TOOLS)),
    )


class _Dispatch(BaseModel):
    runs: list[_Run] = Field(min_length=1, max_length=config.ASSISTANT_RUNS_PER_REQUEST)


class _Read(BaseModel):
    group_id: str | None = Field(None, description="Of runs sent out together.")
    task_ids: list[str] = Field(default_factory=list, max_length=10)
    whole: bool = Field(False, description="The whole answer instead of the conclusion; for a single task id.")


def _requests(run: builtin_tools.Run, runs: list) -> list[background.RunRequest]:
    requests = []
    for one in map(_Run.model_validate, runs):
        spec = registry.subagents().get(one.agent)
        if spec and not registry.served(spec.edition):
            raise needs_edition(run, spec.task_type, str(spec.summary), spec.edition)
        if not spec and one.agent in registry.NAMED_ONLY_AGENTS:
            summary, edition = registry.NAMED_ONLY_AGENTS[one.agent]
            raise needs_edition(run, registry.SUBAGENT_TASK, str(summary), edition)
        if not (kn_id := one.kn_id or run.context.kn_id):
            raise ToolException("Say which knowledge network it works in; find_task_targets finds one by name.")
        requests.append(background.RunRequest(**{**one.model_dump(), "kn_id": kn_id}))
    return requests


def _line(row: AssistantTaskRow) -> dict:
    said = {
        "task_id": row.f_task_id, "title": row.f_title, "status": row.f_status, "waits_for": row.f_reason,
        "detail": row.f_detail, "conclusion": (row.f_summary or "")[:_SUMMARY_CHARS],
        "changes": (row.f_result or {}).get("changes"),
        "needs_attention": (row.f_result or {}).get("needs_attention"),
    }
    return {key: value for key, value in said.items() if value}


async def _show(run: builtin_tools.Run, session, rows: list[AssistantTaskRow]) -> None:
    for item in await store.outs(session, rows):
        show(run, "tasks", item, key="task_id")
    for row in rows:
        _, sources = await agent_run.read_answer(session, row) or ("", [])
        for source in sources:
            show(run, "sources", source)


def build(run: builtin_tools.Run) -> list[StructuredTool]:
    async def dispatch_subagents(runs: list) -> str:
        requests = _requests(run, runs)
        for request in requests:
            rests_on(run, request.kn_id)
        with refusals():
            sent = await background.dispatch(
                account_of(run), requests, origin="assistant", thread_id=run.state.get("thread_id")
            )
        await background.wait([row.f_task_id for row in sent], config.ASSISTANT_DISPATCH_WAIT_S)
        async with db.SessionLocal() as session:
            rows = [await session.get(AssistantTaskRow, row.f_task_id) for row in sent]
            await _show(run, session, rows)
        answer = {"group_id": rows[0].f_group_id, "runs": [_line(row) for row in rows]}
        if any(row.f_status in store.UNFINISHED for row in rows):
            answer["note"] = (
                "Those not finished go on in the background. Tell the user what was sent out, and that they are "
                "notified when all have ended or when one needs their confirmation. Do not wait or ask again now."
            )
        return json.dumps(answer, ensure_ascii=False)

    async def read_subagent_results(
        group_id: str | None = None, task_ids: list[str] | None = None, whole: bool = False
    ) -> str:
        mine = [
            AssistantTaskRow.f_account_id == run.account_id, AssistantTaskRow.f_account_type == run.account_type,
            AssistantTaskRow.f_type.in_(store.BACKGROUND),
        ]
        async with db.SessionLocal() as session:
            if not task_ids and not group_id:
                group_id = (
                    await session.execute(
                        select(AssistantTaskRow.f_group_id)
                        .where(*mine, AssistantTaskRow.f_thread_id == run.state.get("thread_id"))
                        .order_by(AssistantTaskRow.f_create_time.desc())
                        .limit(1)
                    )
                ).scalar_one_or_none()
            chosen = AssistantTaskRow.f_task_id.in_(task_ids) if task_ids else AssistantTaskRow.f_group_id == group_id
            rows = list(
                (await session.execute(select(AssistantTaskRow).where(*mine, chosen).limit(10))).scalars()
            ) if task_ids or group_id else []
            if not rows:
                raise ToolException("There are no such runs; list_tasks has the ids.")
            await _show(run, session, rows)
            if not whole:
                return json.dumps([_line(row) for row in rows], ensure_ascii=False)
            if len(rows) > 1:
                raise ToolException("The whole answer is read of one run at a time; give a single task id.")
            read = await agent_run.read_answer(session, rows[0])
        if read is None:
            return json.dumps(_line(rows[0]), ensure_ascii=False)
        answer, _ = read
        cut = "\n[cut off here; the user can open the whole answer from its card]" if len(answer) > _ANSWER_CHARS else ""
        return answer[:_ANSWER_CHARS] + cut

    return [
        tool(
            dispatch_subagents, "dispatch_subagents",
            f"Send out up to {config.ASSISTANT_RUNS_PER_REQUEST} Agents at once, each into one knowledge network with "
            "a goal of its own. Returns their conclusions, or leaves them in the background when they take longer.",
            _Dispatch,
        ),
        tool(
            read_subagent_results, "read_subagent_results",
            "What Agents sent out concluded; the ones this conversation sent out last when no ids are given.", _Read,
        ),
    ]


async def _describe(run: builtin_tools.Run, args: dict) -> ApprovalCard:
    requests = _requests(run, args["runs"])
    with refusals():
        for request in requests:
            await background.check(account_of(run), request)
    return ApprovalCard(
        title=text(*tr("Send out {requests} Agents", requests=len(requests))),
        impact=[f"{one.title or one.agent}: {one.goal}"[:300] for one in requests] + [
            text(*tr("It changes the draft without asking at each step; it publishes nothing"))
        ] * any(_own_draft(one.agent) for one in requests),
    )


def _own_draft(agent: str | None) -> bool:
    """Whether it changes a draft of its own without asking at each step."""
    spec = registry.subagents().get(agent or "")
    return bool(spec) and any(one.level == "L1" for one in spec.policies.values())


def _level(args: dict) -> Level:
    runs = args.get("runs")
    named = [one.get("agent") for one in runs if isinstance(one, dict)] if isinstance(runs, list) else []
    return "L1" if any(map(_own_draft, named)) else "L0"


POLICIES: dict[str, ToolPolicy] = {
    # Sending one out changes nothing: it asks before each change. One that works on a draft
    # of its own does not, so there the user agrees to it here.
    "dispatch_subagents": ToolPolicy(_level, may_be_unasked=True, describe=_describe),
    "read_subagent_results": ToolPolicy("L0"),
}
