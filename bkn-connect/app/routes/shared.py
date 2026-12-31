# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What the requests and answers of both APIs have in common."""

from __future__ import annotations

from datetime import UTC, datetime
from typing import Annotated, Literal

from fastapi import Path
from pydantic import BaseModel, ConfigDict, Field

from ..auth_types import Item

Uuid = Annotated[str, Field(pattern=r"^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$")]
ConnectionId = Annotated[Uuid, Path()]


class Body(BaseModel):
    model_config = ConfigDict(extra="forbid", hide_input_in_errors=True)


class ItemBody(Body):
    place: Literal["header", "query"] = Field(alias="in")
    name: Annotated[str, Field(min_length=1, max_length=256)]
    value: Annotated[str, Field(min_length=1, max_length=8192)] | None = Field(default=None, repr=False)


ItemsBody = Annotated[list[ItemBody], Field(min_length=1, max_length=32)]


def items_of(body: list[ItemBody]) -> list[Item]:
    return [Item(item.place, item.name, item.value) for item in body]


def time_text(value: datetime | None) -> str | None:
    """Always with three decimals, so that the texts sort like the times."""
    return value and value.replace(tzinfo=UTC).isoformat(timespec="milliseconds").replace("+00:00", "Z")
