# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Telling those who can help that calls fail, when nobody may be looking, and when that is over.

After a failed call (``tell``) and after every change that may have solved something (``settle``), one
thread looks at what is wrong now, as the database has it. So nothing depends on the order of things:
a notice is not sent for what was solved in the meantime, and a closing that failed is made up for once
a day (``check``). No request waits for any of it.
"""

from __future__ import annotations

import logging
from collections.abc import Callable
from concurrent.futures import ThreadPoolExecutor
from datetime import timedelta
from typing import Any

import httpx
from sqlalchemy import delete, insert, select, update
from sqlalchemy.engine import Engine, Row
from sqlalchemy.exc import IntegrityError

from . import db, references
from .auth_types import AUTH_TYPES, Problem
from .locale.notices import TITLES
from .peers import Peers
from .resource_types import RESOURCE_TYPES

log = logging.getLogger("bkn_connect")

SOURCE = "bkn-connect"
PATH = "/api/notify/in/v1/notifications"
TIMEOUT = 5.0
KEPT = timedelta(days=90)  # as bkn-notify does, unless it is told otherwise
# A title may have 200 characters.
MAX_NAME = 150

_notice = db.connection_notice


class NotifyError(Exception):
    """bkn-notify did not take it."""


class Notices:
    """Without a ``url`` nobody is told."""

    def __init__(
        self, engine: Engine, peers: Peers, url: str | None, transport: httpx.BaseTransport | None = None
    ):
        self._engine = engine
        self._peers = peers
        self._url = url
        self._http = httpx.Client(timeout=TIMEOUT, trust_env=False, transport=transport)
        # One of its own: when bkn-notify does not answer, those that serve requests must not all wait.
        self._worker = ThreadPoolExecutor(1, "notices")
        self._waiting = set()

    def tell(self, connection_id: str, holder: str) -> None:
        """A call has failed for a reason that is among the ``AuthType.problems`` of ``holder``."""
        self._later(self._tell, connection_id, holder)

    def settle(self, connection_id: str) -> None:
        """Something has changed: close what is solved. Also when nobody uses the connection any more."""
        self._later(self._settle, connection_id)

    def check(self) -> None:
        """Close what is solved and still open, and forget what bkn-notify has forgotten as well."""
        with self._engine.begin() as c:
            c.execute(delete(_notice).where(_notice.c.f_created_at < db.utcnow() - KEPT))
        if not self._url:
            return
        with self._engine.connect() as c:
            ids = c.scalars(select(_notice.c.f_connection_id).distinct()).all()
        for connection_id in ids:
            self._settle(connection_id)

    def close(self) -> None:
        """Does not wait, and leaves undone what has not begun: the next failed call or ``check`` does it."""
        self._worker.shutdown(wait=False, cancel_futures=True)

    def _later(self, work: Callable[..., None], *about: str) -> None:
        # Once is enough for all that fails until it is looked at, however long bkn-notify takes.
        task = (work, *about)
        if self._url and task not in self._waiting:
            self._waiting.add(task)
            self._worker.submit(self._run, task)

    def _run(self, task: tuple) -> None:
        # Before the work: what happens from here on may need another look.
        self._waiting.discard(task)
        work, connection_id, *more = task
        try:
            work(connection_id, *more)
        except Exception as exc:
            # Others may have more in their text than belongs in a log.
            problem = exc if isinstance(exc, NotifyError) else type(exc).__name__
            log.warning("the notices of connection %s are not up to date: %s", connection_id, problem)

    def _tell(self, connection_id: str, holder: str) -> None:
        row = self._used(connection_id)
        problem = next(iter(self._problems(row, holder)), None)
        if problem is None:
            return
        key = f"{problem.key}:{db.utcnow():%Y-%m-%d}"
        if not self._is_new(row, holder, key):
            return
        if problem.key not in self._keys(self._used(connection_id), holder):
            # Solved before it was written down: whoever did that has not seen it.
            self._settle(connection_id)
            return
        known = self._peers.enabled(list(dict.fromkeys(problem.recipients)))
        recipient = next((user for user in problem.recipients if known.get(user)), None)
        if recipient:
            self._post(
                PATH,
                kind=f"{SOURCE}.{problem.kind}",
                dedup_key=key,
                recipients=[recipient],
                params={"server_name": row.f_name},
                fallback_title=TITLES[problem.kind].format(row.f_name[:MAX_NAME]),
                link=problem.page,
            )
        else:
            log.warning("nobody can be told of %s of connection %s", problem.kind, connection_id)
        with self._engine.begin() as c:
            c.execute(update(_notice).where(_notice.c.f_dedup_key == key).values(f_published_at=db.utcnow()))

    def _settle(self, connection_id: str) -> None:
        query = select(_notice.c.f_holder, _notice.c.f_dedup_key)
        with self._engine.connect() as c:
            found = c.execute(query.where(_notice.c.f_connection_id == connection_id)).all()
        row = self._used(connection_id) if found else None
        for holder in {holder for holder, _ in found}:
            left = self._keys(row, holder)
            for key in [key for of, key in found if of == holder and key.rpartition(":")[0] not in left]:
                # Also one that was not sent, as far as is known: it may be on its way.
                self._post(PATH + "/close", dedup_key=key)
                with self._engine.begin() as c:
                    c.execute(delete(_notice).where(_notice.c.f_dedup_key == key))

    def _used(self, connection_id: str) -> Row | None:
        """The connection, if others than the editors of its resource use it."""
        for row in references.listed(self._engine, connection_id=connection_id):
            if row.f_slot in RESOURCE_TYPES[row.f_type].public_slots:
                return row
        return None

    def _problems(self, row: Row | None, holder: str) -> list[Problem]:
        return AUTH_TYPES[row.f_auth_type].problems(self._engine, row, holder) if row else []

    def _keys(self, row: Row | None, holder: str) -> set[str]:
        return {problem.key for problem in self._problems(row, holder)}

    def _is_new(self, row: Row, holder: str, key: str) -> bool:
        """Write down what is going to be sent. False when it was sent."""
        this = select(_notice.c.f_published_at).where(_notice.c.f_dedup_key == key)
        with self._engine.connect() as c:
            if found := c.execute(this).first():
                return found.f_published_at is None
        values = {"f_connection_id": row.f_connection_id, "f_env": row.f_env, "f_holder": holder}
        try:
            with self._engine.begin() as c:
                c.execute(insert(_notice).values(f_dedup_key=key, f_created_at=db.utcnow(), **values))
        except IntegrityError:
            pass  # Another replica is about to send it. bkn-notify keeps one of the two.
        return True

    def _post(self, path: str, **body: Any) -> None:
        try:
            status = self._http.post(self._url + path, json={"source": SOURCE, **body}).status_code
        except httpx.HTTPError as exc:
            status = type(exc).__name__
        if status != 200:
            raise NotifyError(f"bkn-notify: {status}")


def connect(engine: Engine, peers: Peers, url: str | None) -> Notices:
    if url is None:
        log.warning("BKN_NOTIFY_URL is not set: nobody is told when a credential stops working")
    return Notices(engine, peers, url)
