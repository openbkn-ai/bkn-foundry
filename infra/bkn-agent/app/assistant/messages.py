# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Messages between users: stored here, announced through bkn-notify without their text."""

import uuid

from sqlalchemy import func, select

from app import db, observability
from app.assistant import notify, registry
from app.assistant.i18n import tr
from app.assistant.tables import MessageRecipientRow, MessageRow
from app.assistant.common import day_start, refuse_credentials, text, today
from app.auth import Account
from app.config import config
from app.dao import _now_ms

BODY_CHARS = 1000
MAX_LINKS = 5
MAX_RECIPIENTS = 10


def platform_path(link: str) -> bool:
    """A path on this platform: no scheme, no host, nothing a browser could read as one."""
    return (
        0 < len(link) <= 500
        and link.startswith("/")
        and not link.startswith("//")
        and "\\" not in link
        and link.isprintable()
        and " " not in link
    )


async def contacts(account: Account, ids) -> dict[str, dict] | None:
    """bkn-safe's records of these users by id, never stored; None when it cannot be asked."""
    ids = sorted(set(ids))
    url = config.BKN_SAFE_BASE.removesuffix("/v1") + "/in/v1/users/contacts"
    found: dict[str, dict] = {}
    try:
        for start in range(0, len(ids), 200):
            answer = await registry.TaskContext(account, timeout_s=10).call(
                "POST", url, json={"ids": ids[start : start + 200]}, internal=True
            )
            found |= {entry["id"]: entry for entry in answer["entries"]}
    except (registry.CallFailed, registry.CallTimeout, KeyError, TypeError):
        return None
    return found


async def check_daily_limit(session, account: Account) -> None:
    """Raise registry.Rejected when today's messages are used up."""
    midnight = day_start(today())
    sent = await session.scalar(
        select(func.count())
        .select_from(MessageRow)
        .where(MessageRow.f_sender_id == account.account_id, MessageRow.f_create_time >= midnight)
    )
    limit = config.ASSISTANT_MESSAGES_PER_DAY
    if sent >= limit:
        raise registry.Rejected(text(*tr(
            "At most {limit} messages a day can be sent; today's are used up.",
            limit=limit,
        )))


async def send(
    account: Account,
    recipient_ids: list[str],
    body: str,
    links: list[str],
    *,
    thread_id: str | None = None,
    channels: list[str] | None = None,
) -> tuple[dict, list[str]]:
    """Store and announce one message. Returns it as the API shows it, and the ids left
    out because the user is disabled or gone. Raises registry.Rejected."""
    refuse_credentials(body)
    recipients = list(dict.fromkeys(recipient_ids))
    if not 0 < len(recipients) <= MAX_RECIPIENTS:
        raise registry.Rejected(text(*tr(
            "A message takes 1 to {max_recipients} recipients, chosen by the user on the card.",
            max_recipients=MAX_RECIPIENTS,
        )))
    people = await contacts(account, [account.account_id, *recipients])
    skipped = []
    if people is not None:
        skipped = [
            ident for ident in recipients
            if ident != account.account_id and not (people.get(ident) or {}).get("enabled")
        ]
        recipients = [ident for ident in recipients if ident not in skipped]
    if not recipients:
        raise registry.Rejected(text(*tr("None of the recipients can receive messages; nothing was sent.")))
    row = MessageRow(
        f_message_id=str(uuid.uuid4()),
        f_sender_id=account.account_id,
        f_body=body,
        f_links=links,
        f_thread_id=thread_id,
        f_create_time=_now_ms(),
    )
    async with db.SessionLocal() as session:
        await check_daily_limit(session, account)
        session.add(row)
        session.add_all(
            MessageRecipientRow(f_message_id=row.f_message_id, f_recipient_id=ident) for ident in recipients
        )
        await session.commit()
    observability.record_fact("assistant.message.sent", recipients=len(recipients))
    sender = ((people or {}).get(account.account_id) or {}).get("name") or ""
    notify.publish(
        notify.MESSAGE_RECEIVED,
        f"message:{row.f_message_id}",
        recipients,
        text(*tr("A message from {sender}", sender=sender)) if sender
        else text(*tr("You have a new message")),
        params={"sender": sender},
        link=f"/account/assistant?message={row.f_message_id}",
        # A channel outside is the user's own choice for themselves, never for a colleague.
        channels=channels if recipients == [account.account_id] else None,
    )
    return out(row, recipients, people), skipped


def out(row: MessageRow, recipient_ids: list[str], people: dict | None, read_at: int | None = None) -> dict:
    def person(ident: str) -> dict:
        return {"id": ident, "name": ((people or {}).get(ident) or {}).get("name") or ""}

    return {
        "message_id": row.f_message_id,
        "sender": person(row.f_sender_id),
        "recipients": [person(ident) for ident in recipient_ids],
        "body": row.f_body,
        "links": row.f_links or [],
        "created_at": row.f_create_time,
        "read_at": read_at,
    }


async def outs(session, account: Account, rows: list[MessageRow]) -> list[dict]:
    """Messages with the names of the people, and when this user read them."""
    recipients = list(
        (
            await session.execute(
                select(MessageRecipientRow)
                .where(MessageRecipientRow.f_message_id.in_([row.f_message_id for row in rows]))
                .order_by(MessageRecipientRow.f_recipient_id)
            )
        ).scalars()
    )
    people = await contacts(account, [r.f_sender_id for r in rows] + [r.f_recipient_id for r in recipients])
    entries = []
    for row in rows:
        own = [r for r in recipients if r.f_message_id == row.f_message_id]
        read_at = next((r.f_read_time for r in own if r.f_recipient_id == account.account_id), None)
        entries.append(out(row, [r.f_recipient_id for r in own], people, read_at))
    return entries


def received_by(account: Account):
    """The ids of the messages sent to this user, as a subquery."""
    return select(MessageRecipientRow.f_message_id).where(MessageRecipientRow.f_recipient_id == account.account_id)
