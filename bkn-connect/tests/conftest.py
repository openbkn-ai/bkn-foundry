# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Shared fixtures.

``MARKS`` stand in for credentials in every test. After each test they are looked for in what the
service logged, answered and stored: one found is a leak, whatever the test was about.
"""

from __future__ import annotations

import logging
import os
from pathlib import Path

import pytest
from fastapi.testclient import TestClient
from sqlalchemy import create_engine, delete, make_url, select, text
from sqlalchemy.pool import StaticPool

from app import config, crypto, db
from app.auth_types import Item
from app.connections import NewConnection, Resource
from app.main import create_app

SERVICE = "agent-operator-integration"
SERVICE_KEY = "service-key-MARK-0123456789abcdef"
VALUE = "credential-MARK-5b1f"
MARKS = (SERVICE_KEY, VALUE)
AS_SERVICE = {"X-Service-Id": SERVICE, "X-Service-Key": SERVICE_KEY, "X-Account-Id": "u-admin"}
IN = "/api/bkn-connect/in/v1"
ADDRESS = "https://ticket.example.com/mcp"
DSN = "BKN_CONNECT_TEST_DSN"
INIT = Path(__file__).parents[2] / "migrations/bkn-connect/mariadb/0.3.1/init.sql"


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


@pytest.fixture(scope="session")
def mariadb():
    """The schema named by ``BKN_CONNECT_TEST_DSN``, with the tables of the migration, or None."""
    if not os.environ.get(DSN):
        yield None
        return
    url = make_url(os.environ[DSN])
    assert url.database and "test" in url.database, "the schema's name has to contain 'test'"
    engine = db.connect(url)
    script = "\n".join(line for line in INIT.read_text("utf-8").splitlines() if not line.startswith("--"))
    statements = [s for s in script.split(";\n") if s.strip() and not s.strip().startswith("USE ")]
    with engine.begin() as c:
        for table in db.metadata.tables:
            c.execute(text(f"DROP TABLE IF EXISTS {table}"))
        for statement in statements:
            c.exec_driver_sql(statement.strip().rstrip(";").replace("%", "%%"))
    yield engine
    engine.dispose()


@pytest.fixture
def engine(mariadb):
    """An empty database: MariaDB when one is given, otherwise SQLite in memory."""
    if mariadb:
        with mariadb.begin() as c:
            for table in db.metadata.sorted_tables:
                c.execute(delete(table))
        yield mariadb
        return
    engine = create_engine("sqlite://", poolclass=StaticPool, connect_args={"check_same_thread": False})
    db.metadata.create_all(engine)
    yield engine
    engine.dispose()


@pytest.fixture
def start(environ, engine, answers):
    """Start the service with the keys that are in ``keys_dir`` now. Returns a client."""

    def start(**headers) -> TestClient:
        app = create_app(config.load(environ), engine)
        client = TestClient(app, raise_server_exceptions=False, headers=headers)
        client.event_hooks["response"].append(lambda r: answers.append((r, r.read())))
        return client

    return start


@pytest.fixture
def client(start):
    return start()


@pytest.fixture
def app(client):
    return client.app


@pytest.fixture
def api(start):
    """A client that is the execution factory."""
    return start(**AS_SERVICE)


def resource(resource_id="m1", slot="draft", service=SERVICE):
    return Resource(service, "mcp", resource_id, slot)


def new_connection(value=VALUE, address=ADDRESS):
    return NewConnection("ticket", address, True, "static", [Item("header", "Authorization", value)])


@pytest.fixture
def answers():
    return []


@pytest.fixture(autouse=True)
def no_leak(caplog, engine, answers):
    caplog.set_level(logging.DEBUG)
    yield
    seen = [("log", record.getMessage() + str(record.exc_info or "")) for record in caplog.records]
    # Handing the credential to the calling service is what these two are for.
    seen += [
        ("answer", f"{response.headers}{body!r}")
        for response, body in answers
        if not (response.status_code == 200 and response.url.path.endswith(("/material", "/invalidate")))
    ]
    with engine.connect() as c:
        seen += [(t.name, str(row)) for t in db.metadata.sorted_tables for row in c.execute(select(t))]
    leaks = [where for where, text in seen if any(mark in text for mark in MARKS)]
    assert not leaks, f"a credential reached: {leaks}"
