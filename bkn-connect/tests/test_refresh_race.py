# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Twenty calls at a time in two processes on one MariaDB, and one token that is due.

The authorization server takes back the grant when a refresh token comes twice, as many do. So one
request too many ends the authorization: the users would have to sign in again.
"""

import os
import time
from concurrent.futures import ThreadPoolExecutor
from threading import Barrier

import pytest
from sqlalchemy import update

from app import db

from .conftest import ADDRESS, IN, grant_of
from .oauth_steps import authorize

pytestmark = pytest.mark.mariadb

ROUNDS = int(os.environ.get("BKN_CONNECT_RACE_COUNT", "5"))
CALLS = 20


@pytest.fixture(autouse=True)
def slow_renewal(provider, monkeypatch):
    """So that all calls meet it."""
    answer = provider._refreshed

    def slowly(token):
        time.sleep(0.05)
        return answer(token)

    monkeypatch.setattr(provider, "_refreshed", slowly)


@pytest.mark.parametrize("why", ["due", "rejected"])
def test_one_token_is_renewed_once(replicas, engine, editor, provider, shared, why):
    authorize(editor, provider, shared)
    everybody = Barrier(CALLS)
    body = {"target": ADDRESS, "resource": {"type": "mcp", "id": "m1", "slot": "draft"}}
    path = f"{IN}/connections/{shared}/{'material' if why == 'due' else 'invalidate'}"

    def call(n):
        everybody.wait()
        return replicas[n % 2].post(path, json=body)

    with ThreadPoolExecutor(CALLS) as pool:
        for n in range(1, ROUNDS + 1):
            before = grant_of(engine).f_generation
            if why == "due":
                with engine.begin() as c:
                    c.execute(update(db.connection_grant).values(f_expires_at=db.utcnow()))
            else:
                body |= {"generation": before, "status": 401}
            answers = list(pool.map(call, range(CALLS)))
            assert [a.status_code for a in answers] == [200] * CALLS, f"round {n}: {answers[0].text}"
            assert provider.refreshes == n
            issued = [a.json() for a in answers]
            assert issued == [issued[0]] * CALLS
            assert issued[0]["generation"] == before + 1
            token = issued[0]["headers"]["Authorization"].removeprefix("Bearer ")
            assert provider.access[token]["user"] == "li"
