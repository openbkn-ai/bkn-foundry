# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What the assistant remembers of a user, and the user's assistant settings.

Memories steer how it answers and what it assumes. They never widen what it may do:
what may be changed without asking is in the settings, which code reads.
"""

import uuid

from sqlalchemy import delete, func, or_, select, update

from app import db, observability
from app.auth import Account
from app.assistant.tables import MemoryRow
from app.core.sensitive import holds_credential, holds_personal_number
from app.dao import _now_ms
from app.errors import err

MAX_EXPLICIT = 50
MAX_CHARS = 200
# What the user decided about changes to a network's ontology: kept apart from what they
# said to remember, the newest of each network.
DECISION = "ontology_decision"
MAX_DECISIONS = 200
# About 500 tokens of Chinese text.
CONTEXT_CHARS = 700

DEFAULT_SETTINGS = {
    "follow_navigation": False, "auto_memory": True, "show_usage": True, "unasked": [],
    "instructions": "", "summarize": "default",
}
# When a long conversation is summarized, against what administrators set for everyone.
SUMMARIZE = {"earlier": 0.5, "default": 1, "later": 2}


def _mine(account: Account) -> list:
    return [
        MemoryRow.f_account_id == account.account_id,
        MemoryRow.f_account_type == account.account_type,
    ]


def _settings_id(account: Account) -> str:
    return str(
        uuid.uuid5(uuid.NAMESPACE_URL, f"assistant-settings:{account.account_type}:{account.account_id}")
    )


def out(row: MemoryRow) -> dict:
    return {
        "memory_id": row.f_memory_id,
        "kind": row.f_kind,
        "scope_type": row.f_scope_type,
        "scope_id": row.f_scope_id,
        "content": row.f_content,
        "source": row.f_source,
        "thread_id": row.f_thread_id,
        "last_used_at": row.f_last_used_time,
        "created_at": row.f_create_time,
        "updated_at": row.f_update_time,
    }


def checked(content: str) -> str:
    content = " ".join(content.split())
    if not content or len(content) > MAX_CHARS:
        raise err(400, "BknAgent.Memory.Length", limit=MAX_CHARS)
    return not_sensitive(content)


def not_sensitive(content: str) -> str:
    if holds_credential(content) or holds_personal_number(content):
        raise err(400, "BknAgent.Memory.Sensitive")
    return content


def filters(account: Account, *, kind=None, source=None, scope_type=None, scope_id=None, q=None) -> list:
    where = [*_mine(account), MemoryRow.f_source != "settings"]
    for column, value in (
        (MemoryRow.f_kind, kind),
        (MemoryRow.f_source, source),
        (MemoryRow.f_scope_type, scope_type),
        (MemoryRow.f_scope_id, scope_id),
    ):
        if value is not None:
            where.append(column == value)
    if q:
        where.append(MemoryRow.f_content.contains(q, autoescape=True))
    return where


async def get(session, account: Account, memory_id: str) -> MemoryRow | None:
    return (
        await session.execute(
            select(MemoryRow).where(*filters(account), MemoryRow.f_memory_id == memory_id)
        )
    ).scalar_one_or_none()


async def add(
    session,
    account: Account,
    *,
    kind: str,
    content: str,
    scope_type: str = "global",
    scope_id: str = "",
    thread_id: str | None = None,
) -> MemoryRow:
    """Save what the user said to remember; the same words in the same scope are one memory."""
    content = checked(content)
    if (scope_type == "global") != (not scope_id):
        raise err(400, "BknAgent.Memory.Scope")
    same = (
        await session.execute(
            select(MemoryRow).where(
                *filters(account, scope_type=scope_type, scope_id=scope_id),
                MemoryRow.f_content == content,
            )
        )
    ).scalars().first()
    if same:
        return same
    if kind == DECISION:
        decided = filters(account, kind=DECISION, scope_type=scope_type, scope_id=scope_id)
        oldest = select(MemoryRow).where(*decided).order_by(MemoryRow.f_create_time.desc()).offset(MAX_DECISIONS - 1)
        for old in (await session.execute(oldest)).scalars().all():
            await session.delete(old)
    else:
        held = await session.scalar(
            select(func.count()).select_from(MemoryRow)
            .where(*filters(account, source="explicit"), MemoryRow.f_kind != DECISION)
        )
        if held >= MAX_EXPLICIT:
            raise err(409, "BknAgent.Memory.Full", limit=MAX_EXPLICIT)
    now = _now_ms()
    row = MemoryRow(
        f_memory_id=str(uuid.uuid4()),
        f_account_id=account.account_id,
        f_account_type=account.account_type,
        f_kind=kind,
        f_scope_type=scope_type,
        f_scope_id=scope_id,
        f_content=content,
        f_source="explicit",
        f_thread_id=thread_id,
        f_create_time=now,
        f_update_time=now,
    )
    session.add(row)
    await session.commit()
    return row


async def change(session, row: MemoryRow, *, content: str | None, kind: str | None) -> MemoryRow:
    if content is not None:
        row.f_content = checked(content)
    if kind is not None:
        row.f_kind = kind
    observability.record_fact("assistant.memory.corrected", source=row.f_source)
    row.f_source = "explicit"
    row.f_update_time = _now_ms()
    await session.commit()
    return row


async def remove(session, account: Account, *, memory_id: str | None = None, source: str | None = None) -> int:
    where = filters(account, source=source)
    if memory_id is not None:
        where.append(MemoryRow.f_memory_id == memory_id)
    result = await session.execute(delete(MemoryRow).where(*where))
    await session.commit()
    observability.record_fact("assistant.memory.removed", count=result.rowcount)
    return result.rowcount


async def for_context(account: Account, kn_id: str | None, project_id: str | None) -> list[dict]:
    """The memories a message starts with, within CONTEXT_CHARS: the global ones the user
    said, those of the network or project on screen, then the recently used inferred ones."""
    here = [
        (MemoryRow.f_scope_type == scope) & (MemoryRow.f_scope_id == ident)
        for scope, ident in (("kn", kn_id), ("project", project_id))
        if ident
    ]
    async with db.SessionLocal() as session:
        rows = (
            await session.execute(
                select(MemoryRow)
                .where(
                    *filters(account), MemoryRow.f_kind != DECISION, or_(MemoryRow.f_scope_type == "global", *here)
                )
                .order_by(MemoryRow.f_create_time, MemoryRow.f_memory_id)
            )
        ).scalars()
        ranked = sorted(
            rows,
            key=lambda row: (
                0 if (row.f_source, row.f_scope_type) == ("explicit", "global")
                else 1 if row.f_scope_type != "global" or row.f_source == "explicit"
                else 2,
                -(row.f_last_used_time or row.f_update_time) if row.f_source == "inferred" else 0,
            ),
        )
        chosen, size = [], 0
        for row in ranked:
            if size + len(row.f_content) > CONTEXT_CHARS:
                break
            size += len(row.f_content)
            chosen.append(row)
        # Oldest first, so that adding one leaves the ones before it in place.
        chosen.sort(key=lambda row: (row.f_create_time, row.f_memory_id))
        await used(session, [row.f_memory_id for row in chosen])
        return [
            {"memory_id": row.f_memory_id, "kind": row.f_kind, "content": row.f_content}
            for row in chosen
        ]


async def decisions(account: Account, kn_id: str) -> list[str]:
    """What the user decided last about changes to a network's ontology, the newest first."""
    decided = filters(account, kind=DECISION, scope_type="kn", scope_id=kn_id)
    async with db.SessionLocal() as session:
        return list(await session.scalars(
            select(MemoryRow.f_content).where(*decided).order_by(MemoryRow.f_create_time.desc()).limit(10)
        ))


async def used(session, memory_ids: list[str]) -> None:
    if memory_ids:
        await session.execute(
            update(MemoryRow)
            .where(MemoryRow.f_memory_id.in_(memory_ids))
            .values(f_last_used_time=_now_ms())
        )
        await session.commit()


async def settings(session, account: Account) -> dict:
    row = await session.get(MemoryRow, _settings_id(account))
    return {**DEFAULT_SETTINGS, **((row.f_attrs or {}) if row else {})}


def summarize_after(settings: dict, shared: int, window: int | None = None) -> int:
    """`window`: what the model the user chose can read at once; the answer needs room in it too."""
    after = int(shared * SUMMARIZE[settings["summarize"]])
    return min(after, int(window * 0.7)) if window else after


async def take_doubts(session, account: Account) -> list[tuple[MemoryRow, str]]:
    """The memories the user's own words went against lately, each with what they seem to want now. Told once."""
    doubts = (await settings(session, account)).get("doubts")
    if not doubts:
        return []
    await change_settings(session, account, {"doubts": []})
    found = [(await get(session, account, doubt["memory_id"]), doubt["content"]) for doubt in doubts]
    return [(row, content) for row, content in found if row]


async def change_settings(session, account: Account, changes: dict) -> dict:
    merged = {**await settings(session, account), **changes}
    now = _now_ms()
    row = await session.get(MemoryRow, _settings_id(account))
    if row is None:
        row = MemoryRow(
            f_memory_id=_settings_id(account),
            f_account_id=account.account_id,
            f_account_type=account.account_type,
            f_kind="preference",
            f_scope_type="global",
            f_scope_id="",
            f_content="",
            f_source="settings",
            f_create_time=now,
        )
        session.add(row)
    row.f_attrs = merged
    row.f_update_time = now
    await session.commit()
    return merged
