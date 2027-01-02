# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What is looked after once a day. Every replica does it: doing it again changes nothing."""

from __future__ import annotations

import logging
from collections.abc import Callable
from threading import Event, Thread

from sqlalchemy.engine import Engine

from .notices import Notices
from .oauth import grants
from .peers import Peers

log = logging.getLogger("bkn_connect")

# Seconds. Not at once, as the other services may be starting as well.
FIRST, DAY, AFTER_FAILURE = 600.0, 86400.0, 3600.0


def run(engine: Engine, peers: Peers, notices: Notices) -> None:
    _forget_users(engine, peers)
    # Afterwards, so that what this has changed is taken into account.
    notices.check()


def _forget_users(engine: Engine, peers: Peers) -> None:
    """Delete what users authorized who do not exist any more. Those who are only disabled may come
    back; until then they get no token."""
    users = grants.users(engine)
    known = peers.enabled(users)
    deleted = sum(grants.forget(engine, user) for user in users if user not in known)
    if deleted:
        log.info("%d authorizations of users who no longer exist were deleted", deleted)


def start(engine: Engine, peers: Peers, notices: Notices) -> Callable[[], None]:
    """Returns what ends it."""
    end = Event()

    def work() -> None:
        wait = FIRST
        while not end.wait(wait):
            try:
                run(engine, peers, notices)
                wait = DAY
            except Exception as exc:
                # Without the text: it may have more in it than belongs in a log.
                log.error("the daily work failed: %s", type(exc).__name__)
                wait = AFTER_FAILURE

    thread = Thread(target=work, name="daily", daemon=True)
    thread.start()

    def stop() -> None:
        end.set()
        thread.join(5)

    return stop
