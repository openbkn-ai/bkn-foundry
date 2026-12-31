# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Shared fixtures.

``MARKS`` stand in for credentials in every test. After each test they are looked for in what the
service logged, answered, stored and sent to the audit: one found is a leak, whatever the test was
about.
"""

from __future__ import annotations

import json
import logging
import os
from pathlib import Path
from urllib.parse import parse_qs

import httpx
import pytest
from fastapi.testclient import TestClient
from sqlalchemy import create_engine, delete, make_url, select, text
from sqlalchemy.pool import StaticPool

from app import audit, config, crypto, db
from app.auth_types import Item
from app.connections import NewConnection, Resource
from app.main import create_app
from app.peers import Peers

SERVICE = "agent-operator-integration"
SERVICE_KEY = "service-key-MARK-0123456789abcdef"
VALUE = "credential-MARK-5b1f"
TOKEN = "ory_at_MARK_"
MARKS = (SERVICE_KEY, VALUE, TOKEN)
AS_SERVICE = {"X-Service-Id": SERVICE, "X-Service-Key": SERVICE_KEY, "X-Account-Id": "u-admin"}
IN = "/api/bkn-connect/in/v1"
OUT = "/api/bkn-connect/v1"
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


class Platform:
    """Hydra, bkn-safe and Kafka, as far as bkn-connect uses them."""

    def __init__(self):
        # (user, type in bkn-safe, id) -> operations
        self.granted = {}
        self.names = {"u-admin": "Li Lei", "u-1": "Han Mei"}
        # What Hydra says of a token, when it is not a user's sign-in.
        self.tokens = {}
        self.broken = {}  # path -> answer
        self.requests = []
        self.records = []
        self.kafka_error = None

    def __call__(self, request: httpx.Request) -> httpx.Response:
        path = request.url.path
        self.requests.append((f"{request.url.scheme}://{request.url.netloc.decode()}", path))
        if path in self.broken:
            if isinstance(self.broken[path], Exception):
                raise self.broken[path]
            return self.broken[path]
        if path == "/admin/oauth2/introspect":
            (token,) = parse_qs(request.content.decode())["token"]
            user = {"active": True, "sub": token.removeprefix(TOKEN), "client_id": "studio"}
            known = token.startswith(TOKEN)
            return httpx.Response(200, json=self.tokens.get(token, user if known else {"active": False}))
        body = json.loads(request.content)
        if path == "/api/safe/v1/authz/resource-filter":
            asked = [(r["type"], r["id"]) for r in body["resources"]]
            granted = {(k, i): self.granted.get((body["accessor_id"], k, i), []) for k, i in asked}
            assert body["include_operations"] is True
            entries = [
                {"resource_type": kind, "resource_id": resource_id, "operations": operations}
                for (kind, resource_id), operations in granted.items()
            ]
            return httpx.Response(200, json={"resources": entries})
        assert path == "/api/safe/v1/directory/names"
        found = [{"id": i, "name": self.names[i]} for i in body["user_ids"] if i in self.names]
        return httpx.Response(200, json={"user_names": found, "app_names": []})

    def produce(self, topic, key, value, headers, on_delivery):
        self.records.append((topic, key, value, headers))
        on_delivery(self.kafka_error, None)

    def flush(self, timeout):
        return 0


@pytest.fixture
def platform():
    return Platform()


@pytest.fixture
def start(environ, engine, answers, platform):
    """Start the service with the keys that are in ``keys_dir`` now. Returns a client."""
    audits = []

    def start(**headers) -> TestClient:
        settings = config.load(environ)
        peers = Peers(settings.hydra_admin_url, settings.safe_url, httpx.MockTransport(platform))
        audits.append(audit.Audit(peers, platform, "test"))
        app = create_app(settings, engine, peers, audits[-1])
        client = TestClient(app, raise_server_exceptions=False, headers=headers)
        client.event_hooks["response"].append(lambda r: answers.append((r, r.read())))
        return client

    yield start
    for each in audits:
        each._worker.shutdown()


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


@pytest.fixture
def signed_in(start):
    """Clients for a browser in which ``user`` is signed in."""
    return lambda user="u-1": start(Authorization=f"Bearer {TOKEN}{user}")


def audited(client, platform):
    """The records for the audit, when all are sent."""
    client.app.state.audit._worker.submit(lambda: None).result()
    return [json.loads(value) for _, _, value, _ in platform.records]


def resource(resource_id="m1", slot="draft", service=SERVICE):
    return Resource(service, "mcp", resource_id, slot)


def new_connection(value=VALUE, address=ADDRESS):
    return NewConnection("ticket", address, True, "static", [Item("header", "Authorization", value)])


@pytest.fixture
def answers():
    return []


@pytest.fixture(autouse=True)
def no_leak(caplog, engine, answers, platform):
    caplog.set_level(logging.DEBUG)
    yield
    seen = [("log", record.getMessage() + str(record.exc_info or "")) for record in caplog.records]
    # Handing the credential to the calling service is what these two are for.
    seen += [
        ("answer", f"{response.headers}{body!r}")
        for response, body in answers
        if not (response.status_code == 200 and response.url.path.endswith(("/material", "/invalidate")))
    ]
    seen += [("audit", str(record)) for record in platform.records]
    with engine.connect() as c:
        seen += [(t.name, str(row)) for t in db.metadata.sorted_tables for row in c.execute(select(t))]
    leaks = [where for where, text in seen if any(mark in text for mark in MARKS)]
    assert not leaks, f"a credential reached: {leaks}"
