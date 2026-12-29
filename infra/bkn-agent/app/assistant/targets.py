# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Networks and Agents, listed or by name. A finder gives the first of them and how many there are, when it knows."""

import asyncio
from urllib.parse import quote

from fastapi import HTTPException
from sqlalchemy import select

from app import dao, db
from app.assistant.common import day_of
from app.assistant.registry import CallFailed, CallTimeout, Target, TaskContext
from app.auth import Account
from app.config import config
from app.models import AgentOut, AgentRow
from app.public_auth import BUILTIN_AGENT_IDS, authorize

_FOUND = 10


async def find_networks(ctx: TaskContext, name: str) -> tuple[list[Target], int | None]:
    base = f"{config.BKN_BACKEND_BASE}/knowledge-networks"
    found = await ctx.call("GET", base, params={"name_pattern": name, "limit": _FOUND})

    async def detail(one: dict) -> str:
        said = [f"changed {day_of(one['update_time'])}"] if one.get("update_time") else []
        try:
            read = await ctx.call("GET", f"{base}/{quote(one['id'], safe='')}", params={"include_statistics": "true"})
            holds = read["statistics"]
            said.insert(0, f"{holds['object_types_total']} object types, {holds['relation_types_total']} relations")
        except (CallFailed, CallTimeout, KeyError):
            pass  # Found all the same.
        return "; ".join([*said, one.get("comment") or ""]).strip("; ")

    details = await asyncio.gather(*map(detail, found["entries"]))
    return [
        Target(id=one["id"], name=one["name"], detail=said, params={"kn_id": one["id"]})
        for one, said in zip(found["entries"], details)
    ], found.get("total_count")


async def may_use(account: Account, agent: AgentOut) -> bool:
    """Whoever made an Agent uses it as they change it, without a grant; others need one."""
    if agent.create_user and agent.create_user == account.account_id:
        return True
    try:
        await authorize(account, [{"resource": {"type": "agent", "id": agent.agent_id}, "operation": "use"}])
    except HTTPException as exc:
        if exc.status_code == 403:
            return False
        raise
    return True


async def find_agents(ctx: TaskContext, name: str) -> tuple[list[Target], int | None]:
    """The published Agents users made that this user may use."""
    async with db.SessionLocal() as session:
        rows = (
            await session.execute(
                select(AgentRow)
                .where(
                    AgentRow.f_name.contains(name, autoescape=True), AgentRow.f_status == "published",
                    AgentRow.f_mode == "chat", AgentRow.f_agent_id.not_in(BUILTIN_AGENT_IDS),
                )
                .order_by(AgentRow.f_update_time.desc())
                .limit(2 * _FOUND)
            )
        ).scalars().all()
    agents = [agent for agent in map(dao._to_out, rows) if any(ref.get("type") == "context_loader" for ref in agent.tools)]
    allowed = await asyncio.gather(*(may_use(ctx.account, agent) for agent in agents))
    return [
        Target(id=agent.agent_id, name=agent.name, params={"agent": agent.agent_id})
        for agent, may in zip(agents, allowed) if may
    ], None


# What find_task_targets finds besides the targets of a task type, each with its line in the
# directory the model reads.
FINDERS = {
    "knowledge_network": ("knowledge networks", find_networks),
    "agent": ("Agents that users made", find_agents),
}
