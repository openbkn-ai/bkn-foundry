# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Token usage of the assistant, by day, source and model, and the daily limits."""

from datetime import date, timedelta

from sqlalchemy import case, func, select, union, update
from sqlalchemy.dialects import mysql, sqlite

from app import observability
from app.auth import Account
from app.assistant import memory
from app.assistant.common import today
from app.assistant.tables import AssistantTaskRow, AssistantThreadRow, QuotaRow, UsageDailyRow
from app.config import config
from app.dao import _now_ms
from app.errors import err


async def record(
    session,
    account: Account,
    *,
    source: str,
    model: str,
    usage: dict,
    thread_id: str | None = None,
    task_id: str | None = None,
) -> None:
    """Add one finished part of a run. `usage` is what that part alone used.

    `source` is chat, page, subagent, optimization, schedule, memory or condition; page is an
    assistant of the page on screen. A conversation's total takes `thread_id`, a background run's task takes `task_id`.
    """
    tokens = {
        "f_input_tokens": usage.get("input_tokens", 0),
        "f_cached_tokens": usage.get("cached_tokens", 0),
        "f_output_tokens": usage.get("output_tokens", 0),
    }
    key = {
        "f_account_id": account.account_id,
        "f_day": today().isoformat(),
        "f_source": source,
        "f_model_id": model or "default",
    }
    first = {**key, **tokens, "f_calls": 1, "f_update_time": _now_ms()}
    more = {name: getattr(UsageDailyRow, name) + value for name, value in {**tokens, "f_calls": 1}.items()}
    more["f_update_time"] = first["f_update_time"]
    # One statement: runs that end together both write the first line of a day.
    if session.get_bind().dialect.name == "sqlite":
        statement = sqlite.insert(UsageDailyRow).values(**first).on_conflict_do_update(index_elements=list(key), set_=more)
    else:
        statement = mysql.insert(UsageDailyRow).values(**first).on_duplicate_key_update(**more)
    await session.execute(statement)
    if thread_id:
        await session.execute(
            update(AssistantThreadRow)
            .where(AssistantThreadRow.f_thread_id == thread_id)
            .values(**{name: getattr(AssistantThreadRow, name) + value for name, value in tokens.items()})
        )
    if task_id:
        await session.execute(
            update(AssistantTaskRow)
            .where(AssistantTaskRow.f_task_id == task_id)
            .values(**{name: getattr(AssistantTaskRow, name) + value for name, value in tokens.items()})
        )
    await session.commit()
    observability.record_fact(
        "assistant.tokens.used", source=source, model=key["f_model_id"],
        **{name.removeprefix("f_"): value for name, value in tokens.items()},
    )


async def used_today(session, account: Account) -> int:
    return (
        await session.execute(
            select(
                func.coalesce(func.sum(UsageDailyRow.f_input_tokens + UsageDailyRow.f_output_tokens), 0)
            ).where(
                UsageDailyRow.f_account_id == account.account_id,
                UsageDailyRow.f_day == today().isoformat(),
            )
        )
    ).scalar_one()


async def limits(session, account_id: str) -> tuple[int, int | None]:
    """The daily limit of everybody, 0 for none, and the user's own when they have one."""
    held = {
        row.f_account_id: row.f_daily_tokens
        for row in (
            await session.execute(select(QuotaRow).where(QuotaRow.f_account_id.in_(("", account_id))))
        ).scalars()
    }
    return held.get("", config.ASSISTANT_DAILY_TOKENS), held.get(account_id) if account_id else None


async def daily_limit(session, account: Account) -> int:
    everybody, own = await limits(session, account.account_id)
    return everybody if own is None else own


async def set_limit(session, account_id: str, tokens: int | None, by: Account) -> None:
    """None takes the limit away again: a user falls back to everybody's, and everybody to the deployment's."""
    row = await session.get(QuotaRow, account_id)
    if tokens is None:
        if row:
            await session.delete(row)
    else:
        await session.merge(
            QuotaRow(
                f_account_id=account_id, f_daily_tokens=tokens, f_update_user=by.account_id, f_update_time=_now_ms()
            )
        )
    await session.commit()


async def check_limit(session, account: Account) -> None:
    limit = await daily_limit(session, account)
    if limit and await used_today(session, account) >= limit:
        observability.record_fact("assistant.limit.reached", limit=limit)
        raise err(429, "BknAgent.Assistant.DailyLimit", limit=limit)


async def near_limit(session, account: Account) -> bool:
    """True once a day, when 80 % of the daily limit is used: the answer then says so."""
    limit = await daily_limit(session, account)
    if not limit or await used_today(session, account) < limit * 0.8:
        return False
    day = today().isoformat()
    if (await memory.settings(session, account)).get("usage_hint_day") == day:
        return False
    await memory.change_settings(session, account, {"usage_hint_day": day})
    return True


async def by_user(session, *, limit: int, offset: int) -> tuple[list[dict], int]:
    """Who used the assistant in the last 30 days or has a limit of their own, the heaviest first.
    Numbers only: nothing of what anybody asked."""
    now = today()
    tokens = UsageDailyRow.f_input_tokens + UsageDailyRow.f_output_tokens
    used = (
        select(
            UsageDailyRow.f_account_id.label("account_id"),
            func.sum(case((UsageDailyRow.f_day == now.isoformat(), tokens), else_=0)).label("today"),
            func.sum(tokens).label("month"),
        )
        .where(UsageDailyRow.f_day >= (now - timedelta(days=29)).isoformat())
        .group_by(UsageDailyRow.f_account_id)
        .subquery()
    )
    people = union(
        select(used.c.account_id), select(QuotaRow.f_account_id).where(QuotaRow.f_account_id != "")
    ).subquery()
    rows = await session.execute(
        select(people.c.account_id, used.c.today, used.c.month, QuotaRow.f_daily_tokens)
        .outerjoin(used, used.c.account_id == people.c.account_id)
        .outerjoin(QuotaRow, QuotaRow.f_account_id == people.c.account_id)
        .order_by(func.coalesce(used.c.month, 0).desc(), people.c.account_id)
        .limit(limit)
        .offset(offset)
    )
    entries = [
        {"account_id": ident, "today_tokens": int(day or 0), "month_tokens": int(month or 0), "daily_tokens": own}
        for ident, day, month, own in rows
    ]
    return entries, await session.scalar(select(func.count()).select_from(people))


async def report(session, account: Account, start: date | None, end: date | None, group_by: str) -> dict:
    end = end or today()
    start = start or end - timedelta(days=29)
    if start > end or (end - start).days > 400:
        raise err(400, "BknAgent.Assistant.UsageRange")
    column = {
        "day": UsageDailyRow.f_day,
        "source": UsageDailyRow.f_source,
        "model": UsageDailyRow.f_model_id,
    }[group_by]
    rows = await session.execute(
        select(
            column,
            func.sum(UsageDailyRow.f_input_tokens),
            func.sum(UsageDailyRow.f_cached_tokens),
            func.sum(UsageDailyRow.f_output_tokens),
            func.sum(UsageDailyRow.f_calls),
        )
        .where(
            UsageDailyRow.f_account_id == account.account_id,
            UsageDailyRow.f_day >= start.isoformat(),
            UsageDailyRow.f_day <= end.isoformat(),
        )
        .group_by(column)
        .order_by(column)
    )

    def tokens(values) -> dict:
        # MariaDB sums to Decimal.
        spent, cached, output, calls = (int(value or 0) for value in values)
        return {
            "input_tokens": spent,
            "cached_tokens": cached,
            "output_tokens": output,
            "calls": calls,
            "cache_hit_rate": round(cached / spent, 4) if spent else None,
        }

    entries = [(key, values) for key, *values in rows]
    limit = await daily_limit(session, account)
    spent = int(await used_today(session, account)) if limit else 0
    return {
        "from": start.isoformat(),
        "to": end.isoformat(),
        "entries": [{group_by: key, **tokens(values)} for key, values in entries],
        "total": tokens([sum(v[i] or 0 for _, v in entries) for i in range(4)]),
        "daily_limit": {"limit": limit, "used": spent, "left": max(limit - spent, 0)} if limit else None,
    }
