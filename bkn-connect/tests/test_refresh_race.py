# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Twenty calls at a time in two processes on one MariaDB, and one token that is due.

The authorization server takes back the grant when a refresh token comes twice, as many do. So one
request too many ends the authorization: the users would have to sign in again.
"""

import os
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from threading import Barrier, Thread

import httpx
import pytest
from sqlalchemy import update

from app import db

from .conftest import ADDRESS, AS_SERVICE, DSN, IN, ISSUER, MARKS, grant_of
from .mock_provider.__main__ import serve
from .oauth_steps import authorize

pytestmark = pytest.mark.mariadb

ROUNDS = int(os.environ.get("BKN_CONNECT_RACE_COUNT", "5"))
CALLS = 20


@pytest.fixture
def idp(provider, monkeypatch):
    """The port of the authorization server. A renewal takes a moment, so that all calls meet it."""
    answer = provider._refreshed

    def slowly(token):
        time.sleep(0.05)
        return answer(token)

    monkeypatch.setattr(provider, "_refreshed", slowly)
    server = serve(provider, ISSUER.removesuffix("/realms/a"), 0, "127.0.0.1")
    Thread(target=server.serve_forever, daemon=True).start()
    yield server.server_address[1]
    server.shutdown()
    server.server_close()


@pytest.fixture
def replicas(mariadb, engine, environ, public, idp, tmp_path):
    """Clients of two processes."""
    assert mariadb, f"{DSN} is not set"
    command = [sys.executable, "-m", "tests.replica", str(idp)]
    logs = [tmp_path / f"replica-{n}.log" for n in range(2)]
    processes, clients = [], []
    try:
        for log in logs:
            with log.open("w") as to:
                process = subprocess.Popen(
                    command,
                    cwd=Path(__file__).parents[1],
                    env={**os.environ, **environ},
                    stdout=subprocess.PIPE,
                    stderr=to,
                    text=True,
                )
            processes.append(process)
        for process, log in zip(processes, logs, strict=True):
            port = process.stdout.readline().strip()
            assert port, log.read_text()
            client = httpx.Client(base_url=f"http://127.0.0.1:{port}", headers=AS_SERVICE, timeout=60)
            clients.append(client)
            assert client.get("/health/ready").status_code == 200
        yield clients
    finally:
        for client in clients:
            client.close()
        for process in processes:
            process.terminate()
        for process in processes:
            process.wait(10)
            process.stdout.close()
    assert not [mark for mark in MARKS for log in logs if mark in log.read_text()]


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
