# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Shared fixtures.

``MARKS`` stand in for credentials in every test. After each test they are looked for in what the
service logged, answered and stored: one found is a leak, whatever the test was about.
"""

from __future__ import annotations

import logging

import pytest
from fastapi.testclient import TestClient
from sqlalchemy import create_engine, select
from sqlalchemy.pool import StaticPool

from app import config, crypto, db
from app.main import create_app

SERVICE = "agent-operator-integration"
SERVICE_KEY = "service-key-MARK-0123456789abcdef"
VALUE = "credential-MARK-5b1f"
MARKS = (SERVICE_KEY, VALUE)


@pytest.fixture
def keys_dir(tmp_path):
    directory = tmp_path / "keys"
    directory.mkdir()
    (directory / "secret-keys").write_text(crypto.new_key_entry())
    (directory / SERVICE).write_text(SERVICE_KEY + "\n")
    return directory


@pytest.fixture
def environ(keys_dir):
    return {"CONNECT_KEYS_DIR": str(keys_dir), "RDSHOST": "db", "RDSUSER": "root", "RDSPASS": VALUE}


@pytest.fixture
def engine():
    engine = create_engine("sqlite://", poolclass=StaticPool, connect_args={"check_same_thread": False})
    db.metadata.create_all(engine)
    yield engine
    engine.dispose()


@pytest.fixture
def app(environ, engine):
    return create_app(config.load(environ), engine)


@pytest.fixture
def client(app, answers):
    client = TestClient(app, raise_server_exceptions=False)
    client.event_hooks["response"].append(lambda r: answers.append((r, r.read())))
    return client


@pytest.fixture
def answers():
    return []


@pytest.fixture(autouse=True)
def no_leak(caplog, engine, answers):
    caplog.set_level(logging.DEBUG)
    yield
    seen = [("log", record.getMessage() + str(record.exc_info or "")) for record in caplog.records]
    seen += [("answer", f"{response.headers}{body!r}") for response, body in answers]
    with engine.connect() as c:
        seen += [(t.name, str(row)) for t in db.metadata.sorted_tables for row in c.execute(select(t))]
    leaks = [where for where, text in seen if any(mark in text for mark in MARKS)]
    assert not leaks, f"a credential reached: {leaks}"
