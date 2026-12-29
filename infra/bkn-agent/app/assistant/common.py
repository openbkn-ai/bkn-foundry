# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What the modules that give the assistant its tools share."""

from contextlib import contextmanager
from datetime import date, datetime, time
from functools import cache
from typing import Any
from zoneinfo import ZoneInfo

from fastapi import HTTPException
from langchain_core.tools import StructuredTool, ToolException
from pydantic import BaseModel

from app.assistant import registry
from app.assistant.i18n import tr
from app.auth import Account
from app.commons.locale import get_effective_locale
from app.config import config
from app.core import builtin_tools
from app.core.sensitive import holds_credential


class _Tool(StructuredTool):
    @property
    def tool_call_schema(self) -> dict:
        return _as_read(self.args_schema)


@cache
def _as_read(args: type[BaseModel]) -> dict:
    """What a tool takes, as the model reads it on every call: what is not required may be left out, so that it may
    also be null need not be told of each."""

    def short(part):
        if isinstance(part, list):
            return [short(one) for one in part]
        if not isinstance(part, dict):
            return part
        kept = {
            key: short(value)
            for key, value in part.items()
            if not (key == "title" and isinstance(value, str)) and not (key == "default" and value is None)
        }
        if {"type": "null"} in kept.get("anyOf", ()):
            others = [one for one in kept.pop("anyOf") if one != {"type": "null"}]
            kept = {**others[0], **kept} if len(others) == 1 else {"anyOf": others, **kept}
        return kept

    return short(args.model_json_schema())


def tool(coroutine, name: str, description: str, args: type[BaseModel]) -> StructuredTool:
    return _Tool.from_function(coroutine=coroutine, name=name, description=description, args_schema=args)


def account_of(run: builtin_tools.Run) -> Account:
    return Account(run.account_id, run.account_type)


def told(exc: HTTPException) -> ToolException:
    """A service error as the model reads it."""
    return ToolException(exc.detail["detail"] if isinstance(exc.detail, dict) else str(exc.detail))


@contextmanager
def refusals():
    """Service errors as the model reads them."""
    try:
        yield
    except registry.Rejected as exc:
        raise ToolException(str(exc)) from None
    except HTTPException as exc:
        raise told(exc) from None


def today() -> date:
    """The day it is where the deployment is."""
    return datetime.now(ZoneInfo(config.ASSISTANT_TIMEZONE)).date()


def day_of(at: int) -> str:
    """The day a time in milliseconds falls on there."""
    return datetime.fromtimestamp(at / 1000, ZoneInfo(config.ASSISTANT_TIMEZONE)).strftime("%Y-%m-%d")


def day_start(day: date) -> int:
    """When that day begins there, in milliseconds."""
    return int(datetime.combine(day, time.min, ZoneInfo(config.ASSISTANT_TIMEZONE)).timestamp() * 1000)


def refuse_credentials(value: Any) -> None:
    """Raise registry.Rejected for what is about to be stored with something that looks like one."""
    if holds_credential(value):
        raise registry.Rejected(text(*tr(
            "It contains what looks like a password or key. Nothing was stored or done; leave it out and try again.",
        )))


def text(zh: str, en: str) -> str:
    """Words the user reads, in the language of the request."""
    return zh if get_effective_locale().startswith("zh") else en


def show(run: builtin_tools.Run, kind: str, item: dict[str, Any], key: str | None = None) -> None:
    """Put something on the page beside the answer, under assistant_result.<kind>: sent
    with the tool's result and again with the answer. An item with the same `key` value
    replaces the one shown before."""
    shown = run.state.setdefault(kind, [])
    if key:
        shown[:] = [old for old in shown if old.get(key) != item.get(key)]
    shown.append(item)
    run.state.setdefault("news", {}).setdefault(kind, []).append(item)


def came_across(run: builtin_tools.Run, name: str, link: str | None) -> None:
    """Let the page make a link of this name wherever the answer writes it on its own."""
    if link:
        show(run, "things", {"name": name, "link": link}, key="link")


def rests_on(run: builtin_tools.Run, kn_id: str) -> None:
    """Note a network the answer is taken from, for when it is marked wrong: the last one is
    the one it is mostly about."""
    asked = run.state.setdefault("networks", [])
    asked[:] = [one for one in asked if one != kn_id] + [kn_id]


def needs_edition(run: builtin_tools.Run, type: str, title: str, edition: str) -> ToolException:
    """The error for something this deployment's edition lacks. Shows one upgrade card for
    each edition, beside whatever tasks are shown."""
    show(run, "tasks", {"type": type, "title": title, "required_edition": edition}, key="required_edition")
    return ToolException(
        f"edition_required: {title} needs the {edition} edition, so nothing was started. "
        "Tell the user which edition it needs, in one sentence; the way to upgrade is shown below your answer."
    )
