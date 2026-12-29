# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The tool that sends a message to the user or to a colleague."""

import json
from typing import Literal

from langchain_core.tools import StructuredTool, ToolException
from pydantic import BaseModel, Field, field_validator
from pydantic.json_schema import SkipJsonSchema

from app import db
from app.assistant import messages, notify, registry
from app.assistant.common import account_of, show, text, tool
from app.assistant.i18n import tr
from app.core import builtin_tools
from app.core.autonomy import ApprovalCard, ToolPolicy


class _Send(BaseModel):
    to: Literal["me", "colleagues"]
    body: str = Field(min_length=1, max_length=messages.BODY_CHARS)
    links: list[str] = Field(
        default_factory=list, max_length=messages.MAX_LINKS, description="Paths on this platform, starting with /."
    )
    recipient_hint: str = Field(
        "", max_length=100,
        description="With colleagues: the name the user said. The user picks the recipients on the card.",
    )
    channels: list[Literal["email", "feishu"]] = Field(
        default_factory=list, description="With me: also remind on these, only when the user asked."
    )
    # The user's choice on the card; the model is not shown it and may not give it.
    recipient_ids: SkipJsonSchema[list[str]] = Field(default_factory=list, max_length=messages.MAX_RECIPIENTS)

    @field_validator("links")
    @classmethod
    def _paths(cls, links: list[str]) -> list[str]:
        if not all(messages.platform_path(link) for link in links):
            raise ValueError("a link must be a path on this platform, such as /account/assistant")
        return links


def build(run: builtin_tools.Run) -> list[StructuredTool]:
    async def send_message(
        to: str, body: str, links: list[str] | None = None, recipient_hint: str = "",
        channels: list[str] | None = None, recipient_ids: list[str] | None = None,
    ) -> str:
        me = to == "me"
        try:
            message, skipped = await messages.send(
                account_of(run), [run.account_id] if me else recipient_ids or [], body, links or [],
                thread_id=run.state.get("thread_id"), channels=channels if me else None,
            )
        except registry.Rejected as exc:
            raise ToolException(str(exc)) from None
        show(run, "messages", message)
        return json.dumps(
            {
                "message_id": message["message_id"],
                "sent_to": [person["name"] or person["id"] for person in message["recipients"]],
                **({"skipped_disabled_or_unknown": len(skipped)} if skipped else {}),
                **({"note": off} if me and (off := await notify.off_channels(account_of(run), channels)) else {}),
            },
            ensure_ascii=False,
        )

    return [
        tool(
            send_message, "send_message",
            "Send a message to the user (to=me) or to colleagues, whom "
            "the user picks on the card. It cannot be taken back.",
            _Send,
        )
    ]


async def _describe(run: builtin_tools.Run, args: dict) -> ApprovalCard:
    if args.get("recipient_ids"):
        raise ToolException("Leave recipient_ids out: the user picks the recipients on the card.")
    try:
        async with db.SessionLocal() as session:
            await messages.check_daily_limit(session, account_of(run))
    except registry.Rejected as exc:
        raise ToolException(str(exc)) from None
    me = args["to"] == "me"
    return ApprovalCard(
        title=text(*tr("Send a message to yourself")) if me
        else text(*tr("Send a message to colleagues")),
        target=None if me else args.get("recipient_hint") or None,
        impact=[text(*tr("It cannot be taken back once sent"))]
        + ([] if me else [
            text(*tr("The text is sent to them exactly as written")),
            text(*tr("It may hold data they have no right to see; make sure it can be sent")),
        ]),
    )


POLICIES: dict[str, ToolPolicy] = {
    "send_message": ToolPolicy(
        # To oneself nothing reaches anyone else; a sent message has no way back, so it is not L2.
        level=lambda args: "L1" if args.get("to") == "me" else "L3", may_be_unasked=True,
        describe=_describe,
        editable=frozenset({"body", "links", "recipient_ids"}),
    )
}
