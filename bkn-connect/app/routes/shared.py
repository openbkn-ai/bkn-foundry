# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What the requests and answers of both APIs have in common."""

from __future__ import annotations

import re
from typing import Annotated, Literal
from urllib.parse import urlsplit

from fastapi import Path
from pydantic import BaseModel, ConfigDict, Field
from pydantic_core import PydanticCustomError

from ..auth_types import Item

Uuid = Annotated[str, Field(pattern=r"^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$")]
ConnectionId = Annotated[Uuid, Path()]


def http_address(value: str) -> str:
    try:
        url = urlsplit(value)
        valid = url.scheme in ("http", "https") and bool(url.hostname) and url.port != 0
    except ValueError:
        valid = False
    # A credential in the address would be stored and shown in clear.
    if not valid or url.fragment or "@" in url.netloc or re.search(r"[\s\x00-\x1f\x7f]", value):
        raise PydanticCustomError("not_an_http_address", "not an HTTP address")
    return value


class Body(BaseModel):
    model_config = ConfigDict(extra="forbid", hide_input_in_errors=True)


class ItemBody(Body):
    place: Literal["header", "query"] = Field(alias="in")
    name: Annotated[str, Field(min_length=1, max_length=256)]
    value: Annotated[str, Field(min_length=1, max_length=8192)] | None = Field(default=None, repr=False)


ItemsBody = Annotated[list[ItemBody], Field(min_length=1, max_length=32)]


def items_of(body: list[ItemBody]) -> list[Item]:
    return [Item(item.place, item.name, item.value) for item in body]
