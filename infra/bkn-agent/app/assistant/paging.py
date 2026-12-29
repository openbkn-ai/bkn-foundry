# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Newest-first lists with an opaque cursor."""

import base64
import json

from sqlalchemy import and_, func, or_, select

from app.errors import bad_request


async def page(session, row, where: list, time_column, id_column, *, limit: int, cursor: str | None) -> dict:
    """A page of rows matching `where`, as {"entries", "total", "next_cursor"}."""
    total = (await session.execute(select(func.count()).select_from(row).where(*where))).scalar_one()
    after = []
    if cursor:
        try:
            at, ident = json.loads(base64.urlsafe_b64decode(cursor.encode()))
            if not isinstance(at, int) or not isinstance(ident, str):
                raise ValueError(cursor)
        except ValueError:
            raise bad_request("BknAgent.ParamError.FormatError") from None
        after = [or_(time_column < at, and_(time_column == at, id_column < ident))]
    rows = list(
        (
            await session.execute(
                select(row)
                .where(*where, *after)
                .order_by(time_column.desc(), id_column.desc())
                .limit(limit + 1)
            )
        ).scalars()
    )
    more, rows = len(rows) > limit, rows[:limit]
    last = rows[-1] if more else None
    return {
        "entries": rows,
        "total": total,
        "next_cursor": base64.urlsafe_b64encode(
            json.dumps([getattr(last, time_column.key), getattr(last, id_column.key)]).encode()
        ).decode()
        if last
        else None,
    }
