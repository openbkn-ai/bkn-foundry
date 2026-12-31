# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What the assistant's routes share: who may call them and the shapes they have in common."""

from typing import Annotated, Literal

from fastapi import Depends, Query
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from app.auth import Account
from app.db import get_session
from app.errors import err
from app.public_auth import get_public_account

Limit = Annotated[int, Query(ge=1, le=100)]


async def get_user(account: Account = Depends(get_public_account)) -> Account:
    """A signed-in person or their own AppKey; the assistant acts as nobody else."""
    if account.account_type != "user":
        raise err(403, "BknAgent.Assistant.UserOnly")
    return account


User = Annotated[Account, Depends(get_user)]
Session = Annotated[AsyncSession, Depends(get_session)]


class Body(BaseModel):
    model_config = ConfigDict(extra="forbid")


class Mark(BaseModel):
    """How the user marked an answer."""

    feedback_id: str
    rating: Literal["right", "wrong"]


class Listed(BaseModel):
    total: int
    next_cursor: str | None
