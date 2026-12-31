# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The stored side of a confirmation: the card, the decision, and what became of each step.

A card is decided once. Its row is the only record of whether an approved step ran:
the graph starts a stopped call from the top when the run continues, and a process
that dies in between leaves the graph at the stop with the step already done.
"""

import asyncio
import uuid

from langchain_core.messages import ToolMessage
from sqlalchemy import select, update

from app import db, observability
from app.assistant.tables import ApprovalRow
from app.auth import Account
from app.core.autonomy import Approved
from app.core.sensitive import holds_credential
from app.dao import _now_ms

# How long a card in the conversation can be decided.
CHAT_EXPIRES_MS = 30 * 60 * 1000
# And one of a run nobody watches.
BACKGROUND_EXPIRES_MS = 24 * 3600 * 1000
# Steps on one card of a background run; the rest are asked about after it.
MAX_ITEMS = 20
# Steps of one kind a run may take without asking, once the user said so.
MAX_NOT_ASKED = 50

DECLINED_BY_MOVING_ON = (
    "The user did not confirm this step and went on with the conversation; it was not run."
)
PAGE_GONE = "The page was closed before it answered; the action was not carried out."
_UNKNOWN = (
    "This step was started but its outcome is unknown. Do not treat it as done; check the "
    "current state before doing it again."
)


# What a card keeps of a step the run stopped before; `used` is how many of the same kind
# the run took without asking.
_STEP = ("item_id", "tool", "args", "card", "editable", "reason", "same_action", "used", "record_link")


def _row(account: Account, thread_id: str, run_id: str, steps: list[dict], task_id: str | None) -> ApprovalRow:
    now = _now_ms()
    return ApprovalRow(
        f_approval_id=str(uuid.uuid4()),
        f_account_id=account.account_id,
        f_account_type=account.account_type,
        f_run_kind="background" if task_id else "chat",
        f_thread_id=thread_id,
        f_run_id=run_id,
        f_task_id=task_id,
        f_items=[
            {key: step.get(key) for key in _STEP}
            | {"state": "waiting", "result": None}
            for step in steps
        ],
        f_status="pending",
        f_expire_time=now + (BACKGROUND_EXPIRES_MS if task_id else CHAT_EXPIRES_MS),
        f_create_time=now,
        f_update_time=now,
    )


async def create(
    account: Account, thread_id: str, run_id: str, steps: list[dict], *, task_id: str | None = None
) -> ApprovalRow:
    row = _row(account, thread_id, run_id, steps, task_id)
    async with db.SessionLocal() as session:
        session.add(row)
        await session.commit()
    return row


def _unasked_id(task_id: str, item_id: str) -> str:
    return str(uuid.uuid5(uuid.NAMESPACE_URL, f"{task_id}:{item_id}"))


def was_asked(row: ApprovalRow) -> bool:
    """Whether the user saw this card; the steps they said not to be asked about have one too."""
    return row.f_approval_id != _unasked_id(row.f_thread_id, row.f_items[0]["item_id"])


async def not_asked(account: Account, task_id: str, run_id: str, step: dict) -> ApprovalRow:
    """The record of a step the user said not to be asked about. A call that starts
    over finds the one it made."""
    approval_id = _unasked_id(task_id, step["item_id"])
    async with db.SessionLocal() as session:
        if row := await session.get(ApprovalRow, approval_id):
            return row
        row = _row(account, task_id, run_id, [step], task_id)
        row.f_approval_id, row.f_status, row.f_decided_by = approval_id, "decided", account.account_id
        row.f_decisions = {step["item_id"]: {"type": "approve"}}
        row.f_decided_time = row.f_create_time
        session.add(row)
        await session.commit()
    return row


def out(row: ApprovalRow) -> dict:
    status = row.f_status
    if status == "pending" and row.f_expire_time <= _now_ms():
        status = "expired"
    decisions = row.f_decisions or {}
    return {
        "approval_id": row.f_approval_id,
        "run_id": row.f_run_id,
        "thread_id": row.f_thread_id,
        "task_id": row.f_task_id,
        "status": status,
        "same_action_allowed": row.f_task_id is not None and any(item.get("same_action") for item in row.f_items),
        "same_action_used": max(item.get("used") or 0 for item in row.f_items),
        "expires_at": row.f_expire_time,
        "created_at": row.f_create_time,
        "items": [_item(item, decisions.get(item["item_id"])) for item in row.f_items],
    }


def _item(item: dict, decision: dict | None) -> dict:
    state = "waiting" if item["state"] == "held" else item["state"]
    return {
        "item_id": item["item_id"],
        "tool": item["tool"],
        "args": item["args"],
        "title": item["card"]["title"],
        "target": item["card"]["target"],
        "impact": item["card"]["impact"],
        "whole": item["card"].get("whole") or [],
        "editable": item["editable"],
        # Written by the model, never by code: shown apart and labelled.
        "agent_reason": item["reason"] or None,
        "state": state,
        "result": item["result"],
        # Only where the user has to look for themselves.
        "record_link": item.get("record_link") if state in ("running", "unknown") else None,
        "decision": decision,
    }


async def steps_of(session, task_id: str) -> list[dict]:
    """Every step of a background run that had a card, with what became of it, oldest first."""
    return [
        _item(item, (row.f_decisions or {}).get(item["item_id"]))
        for row in await of_thread(session, task_id) if row.f_status != "pending"
        for item in row.f_items
    ]


async def owned(session, account: Account, approval_id: str) -> ApprovalRow | None:
    row = await session.get(ApprovalRow, approval_id)
    if row and (row.f_account_id, row.f_account_type) == (account.account_id, account.account_type):
        return row
    return None


async def of_run(session, run_id: str) -> ApprovalRow | None:
    """The card a paused run waits on: its latest."""
    return (
        await session.execute(
            select(ApprovalRow)
            .where(ApprovalRow.f_run_id == run_id)
            .order_by(ApprovalRow.f_create_time.desc(), ApprovalRow.f_approval_id)
            .limit(1)
        )
    ).scalar_one_or_none()


def holds_secret(decisions: dict) -> bool:
    """Whether an edit put a credential into what is about to be stored."""
    return holds_credential([decision["args"] for decision in decisions.values()])


async def decide(session, row: ApprovalRow, decisions: dict, account: Account) -> bool:
    """Record the decision; False when the card was decided, dropped or ran out meanwhile."""
    now = _now_ms()
    result = await session.execute(
        update(ApprovalRow)
        .where(
            ApprovalRow.f_approval_id == row.f_approval_id,
            ApprovalRow.f_status == "pending",
            ApprovalRow.f_expire_time > now,
        )
        .values(
            f_status="decided",
            f_decisions=decisions,
            f_decided_by=account.account_id,
            f_decided_time=now,
            f_update_time=now,
        )
    )
    await session.commit()
    if result.rowcount != 1:
        return False
    said = [decision["type"] for decision in decisions.values()]
    observability.record_fact(
        "assistant.approval.decided", approval_id=row.f_approval_id, run_kind=row.f_run_kind,
        waited_ms=now - row.f_create_time, **{kind: said.count(kind) for kind in ("approve", "edit", "reject")},
    )
    return True


async def supersede(session, *, thread_id: str | None = None, run_id: str | None = None) -> None:
    """Drop the undecided cards of a thread or a run. The caller commits."""
    await session.execute(
        update(ApprovalRow)
        .where(
            ApprovalRow.f_status == "pending",
            *([ApprovalRow.f_thread_id == thread_id] if thread_id else []),
            *([ApprovalRow.f_run_id == run_id] if run_id else []),
        )
        .values(f_status="superseded", f_update_time=_now_ms())
    )


async def of_thread(session, thread_id: str) -> list[ApprovalRow]:
    """The thread's latest cards, oldest first."""
    rows = await session.execute(
        select(ApprovalRow)
        .where(ApprovalRow.f_thread_id == thread_id)
        .order_by(ApprovalRow.f_create_time.desc(), ApprovalRow.f_approval_id)
        .limit(MAX_ITEMS + MAX_NOT_ASKED)
    )
    return list(reversed(rows.scalars().all()))


async def open_call_results(session, thread_id: str, paused: dict | None) -> dict[str, ToolMessage]:
    """What to tell the model of calls the thread left open, by call id: a step that
    ran keeps its result, one never decided was declined by moving on."""
    results = {}
    for row in await of_thread(session, thread_id):
        rejected = {
            key for key, value in (row.f_decisions or {}).items() if value["type"] == "reject"
        }
        for item in row.f_items:
            if item["state"] in ("done", "failed"):
                text = item["result"]
            elif item["state"] in ("running", "unknown"):
                text = _UNKNOWN
            elif row.f_status == "decided" and item["item_id"] not in rejected:
                text = "The user approved this step but the run stopped before it; it was not run."
            else:
                text = DECLINED_BY_MOVING_ON
            results[item["item_id"]] = (text, item["tool"], item["state"] != "done")
    if action := (paused or {}).get("client_action"):
        results[action["item_id"]] = (PAGE_GONE, action["tool"], True)
        # Cards wait behind a page action; none was shown for these yet.
        for item_id, tool in (paused or {}).get("waiting", {}).items():
            results[item_id] = (DECLINED_BY_MOVING_ON, tool, True)
    return {
        item_id: ToolMessage(
            content=text, tool_call_id=item_id, name=tool, status="error" if error else "success"
        )
        for item_id, (text, tool, error) in results.items()
    }


class Decided:
    """The decided cards of a continued run, as AutonomyPolicy reads and marks them.
    `credential` is the user's own, for the steps a background run takes as them."""

    def __init__(self, *rows: ApprovalRow, credential: str | None = None):
        self._items = {item["item_id"]: (row.f_approval_id, item) for row in rows for item in row.f_items}
        self._credential = credential
        # Approved steps run side by side and share one row.
        self._lock = asyncio.Lock()

    def card(self, item_id: str) -> dict | None:
        return self._items[item_id][1]["card"] if item_id in self._items else None

    def approved(self, item_id: str) -> Approved:
        approval_id, item = self._items[item_id]
        return Approved(f"{approval_id}:{item_id}", self._credential, item.get("ref"))

    async def start(self, item_id: str, *, unchanged: bool) -> tuple[str, str]:
        def mark(item):
            if item["state"] in ("waiting", "held") and unchanged:
                item["state"] = "running"
                return "run", ""
            if item["state"] in ("waiting", "held"):
                return "changed", ""
            state = "unknown" if item["state"] == "running" else item["state"]
            return state, item["result"] or ""

        return await self._change(item_id, mark)

    async def finish(self, item_id: str, status: str, result: str) -> None:
        def mark(item):
            item["state"], item["result"] = status, result[:4000]

        await self._change(item_id, mark)

    async def hold(self, item_id: str, ref: dict) -> None:
        def mark(item):
            item["state"], item["ref"] = "held", ref

        self._items[item_id][1]["ref"] = ref
        await self._change(item_id, mark)

    async def _change(self, item_id: str, change):
        async with self._lock, db.SessionLocal() as session:
            row = await session.get(ApprovalRow, self._items[item_id][0], with_for_update=True)
            items = [dict(item) for item in row.f_items]
            answer = change(next(item for item in items if item["item_id"] == item_id))
            row.f_items = items
            row.f_update_time = _now_ms()
            await session.commit()
            return answer
