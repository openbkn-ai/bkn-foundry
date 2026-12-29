# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What was done, merged by time from the assistant's own tables."""

import base64
import json
from datetime import date, timedelta

from sqlalchemy import and_, func, or_, select

from app.assistant import messages
from app.assistant.common import day_start, text
from app.assistant.i18n import tr
from app.assistant.tables import ApprovalRow, AssistantTaskRow, AssistantThreadRow, MessageRow, ScheduleRow
from app.auth import Account
from app.errors import bad_request


def _entry(kind: str, ident: str, title: str, outcome: str | None, at: int, link: str | None) -> dict:
    return {"kind": kind, "id": ident, "title": title, "outcome": outcome, "at": at, "link": link}


def _task(row: AssistantTaskRow, _account: Account) -> dict:
    return _entry(
        "task", row.f_task_id, row.f_title, row.f_status, row.f_create_time,
        f"/account/assistant?task={row.f_task_id}",
    )


def _schedule_link(row: ScheduleRow) -> str | None:
    return None if row.f_status == "deleted" else f"/account/assistant?schedule={row.f_schedule_id}"


def _schedule(row: ScheduleRow, _account: Account) -> dict:
    return _entry("schedule", row.f_schedule_id, row.f_title, "created", row.f_create_time, _schedule_link(row))


def _schedule_ended(row: ScheduleRow, _account: Account) -> dict:
    return _entry("schedule", row.f_schedule_id, row.f_title, row.f_status, row.f_update_time, _schedule_link(row))


def _approval(row: ApprovalRow, _account: Account) -> dict:
    decisions = row.f_decisions or {}
    titles, outcomes = [], []
    for item in row.f_items:
        card = item["card"]
        titles.append(card["title"] + (text(*tr(": ")) + card["target"] if card.get("target") else ""))
        if (decisions.get(item["item_id"]) or {}).get("type") == "reject":
            outcomes.append("rejected")
        else:
            outcomes.append("approved" if item["state"] == "waiting" else item["state"])
    return _entry(
        "approval", row.f_approval_id, text(*tr("; ")).join(titles), ", ".join(outcomes), row.f_decided_time,
        f"/account/assistant?approval={row.f_approval_id}",
    )


def _conversation(row: AssistantThreadRow, _account: Account) -> dict:
    return _entry(
        "conversation", row.f_thread_id, row.f_title, None, row.f_create_time,
        f"/account/assistant?thread={row.f_thread_id}",
    )


def _message(row: MessageRow, account: Account) -> dict:
    return _entry(
        "message", row.f_message_id, row.f_body[:80],
        "sent" if row.f_sender_id == account.account_id else "received", row.f_create_time,
        f"/account/assistant?message={row.f_message_id}",
    )


def _owned(row, account: Account) -> list:
    return [row.f_account_id == account.account_id, row.f_account_type == account.account_type]


# (kind, row, time column, id column, whose, columns q searches, entry)
_SOURCES = (
    (
        "task", AssistantTaskRow, AssistantTaskRow.f_create_time, AssistantTaskRow.f_task_id,
        lambda account: _owned(AssistantTaskRow, account),
        (AssistantTaskRow.f_title, AssistantTaskRow.f_summary), _task,
    ),
    (
        "schedule", ScheduleRow, ScheduleRow.f_create_time, ScheduleRow.f_schedule_id,
        lambda account: _owned(ScheduleRow, account), (ScheduleRow.f_title,), _schedule,
    ),
    (
        "schedule", ScheduleRow, ScheduleRow.f_update_time, ScheduleRow.f_schedule_id,
        lambda account: [
            *_owned(ScheduleRow, account), ScheduleRow.f_status.in_(("paused", "expired", "deleted"))
        ],
        (ScheduleRow.f_title,), _schedule_ended,
    ),
    # A card's words are inside JSON, stored escaped: q is matched after reading.
    (
        "approval", ApprovalRow, ApprovalRow.f_decided_time, ApprovalRow.f_approval_id,
        lambda account: [*_owned(ApprovalRow, account), ApprovalRow.f_status == "decided"],
        (), _approval,
    ),
    (
        "conversation", AssistantThreadRow, AssistantThreadRow.f_create_time, AssistantThreadRow.f_thread_id,
        lambda account: _owned(AssistantThreadRow, account),
        (AssistantThreadRow.f_title,), _conversation,
    ),
    (
        "message", MessageRow, MessageRow.f_create_time, MessageRow.f_message_id,
        lambda account: [
            or_(
                MessageRow.f_sender_id == account.account_id,
                MessageRow.f_message_id.in_(messages.received_by(account)),
            )
        ],
        (MessageRow.f_body,), _message,
    ),
)


async def search(
    session, account: Account, *, start: date | None = None, end: date | None = None, since_ms: int | None = None,
    kind: str | None = None, q: str | None = None, limit: int = 20, cursor: str | None = None,
) -> dict:
    """A page as {"entries", "total", "next_cursor"}, newest first; equal times are
    ordered by kind and id, which the cursor carries."""
    after = None
    if cursor:
        try:
            after = json.loads(base64.urlsafe_b64decode(cursor.encode()))
            at, last_kind, last_id = after
            if not (isinstance(at, int) and isinstance(last_kind, str) and isinstance(last_id, str)):
                raise ValueError(cursor)
        except (ValueError, TypeError):
            raise bad_request("BknAgent.ParamError.FormatError") from None
    found, total = [], 0
    for name, row, at_column, id_column, whose, searched, entry in _SOURCES:
        if kind and name != kind:
            continue
        where = whose(account)
        if since_ms is not None:
            where.append(at_column >= since_ms)
        if start:
            where.append(at_column >= day_start(start))
        if end:
            where.append(at_column < day_start(end + timedelta(days=1)))
        if q and searched:
            where.append(or_(*(column.contains(q, autoescape=True) for column in searched)))
        older = []
        if after:
            if name == last_kind:
                older = [or_(at_column < at, and_(at_column == at, id_column < last_id))]
            else:
                older = [at_column <= at if name < last_kind else at_column < at]
        query = select(row).where(*where, *older).order_by(at_column.desc(), id_column.desc())
        if q and not searched:
            matches = [
                one for one in (entry(r, account) for r in (await session.execute(
                    select(row).where(*where).order_by(at_column.desc(), id_column.desc())
                )).scalars())
                if q.lower() in one["title"].lower()
            ]
            total += len(matches)
            found += [
                one for one in matches if not after or (one["at"], name, one["id"]) < (at, last_kind, last_id)
            ][: limit + 1]
        else:
            total += await session.scalar(select(func.count()).select_from(row).where(*where))
            found += [entry(r, account) for r in (await session.execute(query.limit(limit + 1))).scalars()]
    found.sort(key=lambda one: (one["at"], one["kind"], one["id"]), reverse=True)
    more, found = len(found) > limit, found[:limit]
    return {
        "entries": found,
        "total": total,
        "next_cursor": base64.urlsafe_b64encode(
            json.dumps([found[-1]["at"], found[-1]["kind"], found[-1]["id"]]).encode()
        ).decode()
        if more
        else None,
    }
