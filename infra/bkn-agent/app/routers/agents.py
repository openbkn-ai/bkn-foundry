from fastapi import APIRouter, Depends, Query
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession

from app import dao, extension
from app.auth import Account, get_account
from app.db import get_session
from app.errors import bad_request, err, forbidden, not_found
from app.models import AgentDeleted, AgentList, AgentOut, AgentSpec, TaskVersionOut
from app.public_auth import (
    BUILTIN_AGENT_IDS,
    builtin_served,
    get_served_agent,
    unserved_agent_ids,
)

router = APIRouter()


async def _load_owned_agent(session: AsyncSession, agent_id: str, account: Account) -> AgentOut:
    """Fetch an agent and assert the caller may mutate it. Mutation is
    restricted to the creator: without this, any authenticated account could
    edit or delete every agent on the platform (the account dependency used to
    be resolved and then ignored).

    A legacy row whose creator is unknown (empty f_create_user — agents created
    before ownership was recorded) is left
    editable rather than locked to nobody; tightening that is deferred to the
    ownership model (#332). Read paths (list/get) are intentionally NOT gated
    here so existing agents stay visible to their current users.
    """
    agent = await get_served_agent(session, agent_id)
    if not agent:
        raise not_found("agent", agent_id)
    owner = (agent.create_user or "").strip()
    if owner and owner != account.account_id:
        raise forbidden(
            "BknAgent.Agent.Forbidden",
            agent_id=agent_id,
            owner=owner,
            caller=account.account_id,
        )
    return agent


@router.post("/agents", response_model=AgentOut)
async def create_agent(
    spec: AgentSpec,
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
):
    extension.require_edition_for_save(spec.tools, spec.skills)
    try:
        agent = await dao.create_agent(session, spec, account.account_id)
    except IntegrityError:
        raise bad_request("BknAgent.Agent.Conflict", name=spec.name, agent_id=spec.agent_id)
    return agent


@router.get("/agents", response_model=AgentList)
async def list_agents(
    page: int = Query(1, ge=1),
    size: int = Query(20, ge=1, le=100),
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
):
    items, total = await dao.list_agents(session, page, size, exclude=unserved_agent_ids())
    return {"items": items, "total": total, "page": page, "size": size}


@router.get("/agents/{agent_id}", response_model=AgentOut)
async def get_agent(
    agent_id: str,
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
):
    agent = await get_served_agent(session, agent_id)
    if not agent:
        raise not_found("agent", agent_id)
    return agent


@router.get("/agents/{agent_id}/task-version", response_model=TaskVersionOut)
async def get_task_version(
    agent_id: str,
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
):
    """Read a pinning receipt under the existing Agent-read boundary.

    This performs no task creation, version publication, configuration change
    or Prompt-body disclosure. Project owners do not need shared-admin access
    merely to pin the published task configuration they are about to invoke.
    """
    agent = await get_served_agent(session, agent_id)
    if not agent:
        raise not_found("agent", agent_id)
    if agent.mode != "task" or agent.status != "published":
        raise bad_request("BknAgent.Task.ModeMismatch", agent_id=agent_id, mode=agent.mode)
    snapshot = await dao.current_version(session, agent_id)
    if snapshot is None or snapshot.f_deleted:
        raise err(409, "BknAgent.Task.ConfigurationUnavailable")
    return TaskVersionOut(
        agent_id=agent_id,
        agent_version=snapshot.f_version,
        prompt_version=snapshot.f_prompt_version,
        tool_free=not snapshot.f_tools and not agent.skills,
    )


@router.put("/agents/{agent_id}", response_model=AgentOut)
async def update_agent(
    agent_id: str,
    spec: AgentSpec,
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
):
    await _load_owned_agent(session, agent_id, account)
    # Platform features depend on built-in Agents; they stay published.
    if agent_id in BUILTIN_AGENT_IDS and spec.status != "published":
        raise bad_request("BknAgent.Agent.BuiltinStaysPublished", agent_id=agent_id)
    extension.require_edition_for_save(spec.tools, spec.skills)
    try:
        agent = await dao.update_agent(session, agent_id, spec, account.account_id)
    except IntegrityError:
        raise bad_request("BknAgent.Agent.NameConflict", name=spec.name)
    if not agent:
        raise not_found("agent", agent_id)
    return agent


@router.delete("/agents/{agent_id}", response_model=AgentDeleted)
async def delete_agent(
    agent_id: str,
    account: Account = Depends(get_account),
    session: AsyncSession = Depends(get_session),
):
    if not builtin_served(agent_id):
        raise not_found("agent", agent_id)
    if agent_id in BUILTIN_AGENT_IDS:
        raise err(403, "BknAgent.Agent.BuiltinUndeletable", agent_id=agent_id)
    await _load_owned_agent(session, agent_id, account)
    if not await dao.delete_agent(session, agent_id):
        raise not_found("agent", agent_id)
    return {"deleted": agent_id}
