# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The daily token limits of the assistant, for whoever administers the built-in Agents."""

from typing import Annotated

from fastapi import APIRouter, Depends, Query
from pydantic import BaseModel, Field

from app.assistant import messages, usage
from app.assistant.deps import Body, Limit, Session, User
from app.config import config
from app.errors import err
from app.extension import ASSISTANT_AGENT_ID
from app.public_auth import can_manage_agents


async def _admin(account: User) -> None:
    if not await can_manage_agents(account):
        raise err(403, "BknAgent.Execution.Forbidden")


router = APIRouter(prefix=f"/admin/agents/{ASSISTANT_AGENT_ID}/quota", dependencies=[Depends(_admin)])


class UserQuota(BaseModel):
    account_id: str
    name: str = Field(description="Empty when bkn-safe cannot say.")
    today_tokens: int
    month_tokens: int = Field(description="Of the last 30 days, today included.")
    daily_tokens: int | None = Field(description="The user's own limit, 0 for none; null when everybody's holds.")


class Quotas(BaseModel):
    daily_tokens: int = Field(description="The limit of everybody without one of their own; 0 for none.")
    deployed_tokens: int = Field(description="The limit the deployment came with, which holds until one is set here.")
    entries: list[UserQuota] = Field(description="Who used the assistant in the last 30 days or has a limit, the heaviest first.")
    total: int


class QuotaChange(Body):
    account_id: str = Field(default="", max_length=50, description="Empty for the limit of everybody.")
    daily_tokens: int | None = Field(ge=0, le=10**12, description="0 for no limit; null takes the limit away again.")


@router.get("", response_model=Quotas)
async def get_quotas(account: User, session: Session, limit: Limit = 20, offset: Annotated[int, Query(ge=0)] = 0):
    """What each user used and may use: token counts only, never what anybody asked."""
    entries, total = await usage.by_user(session, limit=limit, offset=offset)
    people = await messages.contacts(account, [entry["account_id"] for entry in entries]) or {}
    everybody, _ = await usage.limits(session, "")
    return {
        "daily_tokens": everybody,
        "deployed_tokens": config.ASSISTANT_DAILY_TOKENS,
        "entries": [{**entry, "name": (people.get(entry["account_id"]) or {}).get("name") or ""} for entry in entries],
        "total": total,
    }


@router.put("", status_code=204)
async def set_quota(req: QuotaChange, account: User, session: Session) -> None:
    """It holds from the next message on; what runs already is not stopped."""
    await usage.set_limit(session, req.account_id, req.daily_tokens, account)
