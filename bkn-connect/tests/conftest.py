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
import socket
import subprocess
import sys
from datetime import timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from threading import Lock, Thread
from types import SimpleNamespace
from urllib.parse import parse_qs

import httpx
import pytest
from fastapi.testclient import TestClient
from sqlalchemy import create_engine, delete, event, make_url, select, text

from app import audit, config, crypto, db, material
from app.auth_types import Call, Item
from app.connections import NewConnection, Resource
from app.main import create_app
from app.notices import Notices
from app.outbound import Outbound
from app.peers import Peers

from .mock_provider import Provider
from .mock_provider.__main__ import serve
from .mock_provider.provider import MARK

SERVICE = "agent-operator-integration"
SERVICE_KEY = "service-key-MARK-0123456789abcdef"
VALUE = "credential-MARK-5b1f"
TOKEN = "ory_at_MARK_"
MARKS = (SERVICE_KEY, VALUE, TOKEN, MARK)
AS_SERVICE = {"X-Service-Id": SERVICE, "X-Service-Key": SERVICE_KEY, "X-Account-Id": "u-admin"}
IN = "/api/bkn-connect/in/v1"
OUT = "/api/bkn-connect/v1"
ADDRESS = "https://ticket.example.com/mcp"
ISSUER = "https://login.example.net/realms/a"
PUBLIC = "https://openbkn.example.com"
STUDIO = PUBLIC + "/studio"
NOTIFY = "/api/notify/in/v1/notifications"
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
    database = {"RDSHOST": "db", "RDSUSER": "root", "RDSPASS": VALUE}
    return {"CONNECT_KEYS_DIR": str(keys_dir), "BKN_NOTIFY_URL": "http://bkn-notify:8080", **database}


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
def engine(mariadb, tmp_path):
    """An empty database: MariaDB when one is given, otherwise SQLite."""
    if mariadb:
        with mariadb.begin() as c:
            for table in db.metadata.sorted_tables:
                c.execute(delete(table))
        yield mariadb
        return
    # In a file: the notices have a thread and a connection of their own.
    engine = create_engine(f"sqlite:///{tmp_path}/db")
    event.listen(engine, "connect", lambda c, _: c.execute("PRAGMA synchronous = OFF"))
    db.metadata.create_all(engine)
    yield engine
    engine.dispose()


class Platform:
    """Hydra, bkn-safe, bkn-notify and Kafka, as far as bkn-connect uses them."""

    def __init__(self):
        # (user, type in bkn-safe, id) -> operations
        self.granted = {}
        self.names = {"u-admin": "Li Lei", "u-1": "Han Mei"}
        # What Hydra says of a token, when it is not a user's sign-in.
        self.tokens = {}
        self.disabled, self.deleted = set(), set()
        self.broken = {}  # path -> answer
        self.requests = []
        self.records = []
        self.kafka_error = None
        self.notices = []
        self.closed = set()
        self.lock = Lock()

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
        if path in ("/api/safe/v1/api-keys/introspect", "/api/safe/v1/execution-grants/introspect"):
            prefix = "bak_" if "api-keys" in path else "bex_"
            user = body["token"].removeprefix(prefix + TOKEN)
            found = {"active": user != body["token"], "sub": user, "account_type": "other", "kn_id": "kn-1"}
            return httpx.Response(200, json=self.tokens.get(body["token"], found))
        if path == "/api/safe/in/v1/users/contacts":
            assert len(body["ids"]) <= 200
            known = [i for i in body["ids"] if i not in self.deleted]
            entries = [{"id": i, "name": i, "enabled": i not in self.disabled} for i in known]
            return httpx.Response(200, json={"entries": entries})
        if path == "/api/safe/v1/authz/resource-filter":
            user, kind = body["accessor_id"], body["resource_type"]
            entries = [
                {"resource_type": kind, "resource_id": resource_id}
                for resource_id in body["resource_ids"]
                if set(body["visibility_operations"]) <= set(self.granted.get((user, kind, resource_id), []))
            ]
            return httpx.Response(200, json={"resources": entries})
        if path == NOTIFY:
            return self.publish(**body)
        if path == NOTIFY + "/close":
            return self.close(**body)
        assert path == "/api/safe/v1/directory/names"
        found = [{"id": i, "name": self.names[i]} for i in body["user_ids"] if i in self.names]
        return httpx.Response(200, json={"user_names": found, "app_names": []})

    def publish(self, source, kind, dedup_key, recipients, params, fallback_title, link):
        """As bkn-notify does it: one for each recipient and key, closed at once if the key is."""
        assert source == "bkn-connect" and kind.startswith("bkn-connect.")
        assert dedup_key.isascii() and dedup_key.isprintable() and len(dedup_key) <= 191
        assert 0 < len(fallback_title) <= 200 and link.startswith("/") and len(link) <= 1024
        created = 0
        with self.lock:
            for recipient in recipients:
                if (dedup_key, recipient) in [(n["key"], n["to"]) for n in self.notices]:
                    continue
                created += 1
                self.notices.append(
                    {
                        "kind": kind.removeprefix("bkn-connect."),
                        "to": recipient,
                        "key": dedup_key,
                        "title": fallback_title,
                        "params": params,
                        "link": link,
                        "open": dedup_key not in self.closed,
                    }
                )
        return httpx.Response(200, json={"created": created, "duplicates": len(recipients) - created})

    def close(self, source, dedup_key):
        assert source == "bkn-connect"
        with self.lock:
            self.closed.add(dedup_key)
            changed = [n for n in self.notices if n["key"] == dedup_key and n["open"]]
            for notice in changed:
                notice["open"] = False
        return httpx.Response(200, json={"updated": len(changed)})

    def produce(self, topic, key, value, headers, on_delivery):
        self.records.append((topic, key, value, headers))
        on_delivery(self.kafka_error, None)

    def flush(self, timeout):
        return 0


@pytest.fixture
def platform():
    return Platform()


class Internet:
    """The MCP server and its authorization server, under names that only exist here."""

    def __init__(self):
        self.provider = Provider(ADDRESS, ISSUER)
        self.addresses = {}  # host -> what it resolves to, when it is not the usual one
        self.broken = {}  # host -> exception

    def resolve(self, host, port, **_):
        address = self.addresses.get(host, "203.0.113.7")
        return [(socket.AF_INET, socket.SOCK_STREAM, 6, "", (address, port))]

    def __call__(self, request: httpx.Request) -> httpx.Response:
        host = request.headers["host"]
        if host in self.broken:
            raise self.broken[host]
        url = f"{request.url.scheme}://{host}{request.url.raw_path.decode()}"
        answer = self.provider.answer(request.method, url, dict(request.headers), request.content)
        return httpx.Response(answer.status, headers=answer.headers, content=answer.body)


@pytest.fixture
def internet():
    return Internet()


@pytest.fixture
def provider(internet):
    return internet.provider


@pytest.fixture
def workers():
    """Of every service that was started, the one that looks after the notices."""
    return []


@pytest.fixture
def start(environ, engine, answers, platform, internet, workers):
    """Start the service with the keys that are in ``keys_dir`` now. Returns a client."""
    audits = []

    def start(**headers) -> TestClient:
        settings = config.load(environ)
        peers = Peers(settings.hydra_admin_url, settings.safe_url, httpx.MockTransport(platform))
        audits.append(audit.Audit(peers, platform, "test"))
        outbound = Outbound(settings.internal_hosts, internet.resolve, httpx.MockTransport(internet))
        notices = Notices(engine, peers, settings.notify_url, httpx.MockTransport(platform))
        workers.append(notices._worker)
        app = create_app(settings, engine, peers, audits[-1], outbound, notices)
        client = TestClient(app, raise_server_exceptions=False, headers=headers)
        client.event_hooks["response"].append(lambda r: answers.append((r, r.read())))
        return client

    yield start
    for worker in [*workers, *(each._worker for each in audits)]:
        worker.shutdown()


@pytest.fixture
def notices(platform, workers):
    """What bkn-notify has, when everything is done: kind, recipient, and whether it is open."""

    def notices():
        for worker in workers:
            worker.submit(lambda: None).result()
        return [(n["kind"], n["to"], n["open"]) for n in platform.notices]

    return notices


@pytest.fixture
def later(monkeypatch):
    """Moves the clock of the service."""
    now, ahead = db.utcnow, [timedelta()]
    monkeypatch.setattr(db, "utcnow", lambda: now() + ahead[0])

    def later(**by):
        ahead[0] += timedelta(**by)

    return later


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


@pytest.fixture
def public(environ):
    """The deployment knows its own addresses, as OAuth needs it."""
    environ |= {"CONNECT_PUBLIC_URL": PUBLIC, "CONNECT_STUDIO_URL": STUDIO}


@pytest.fixture
def editor(public, signed_in, platform):
    """The browser of ``u-1``, who may change the resource ``m1``."""
    platform.granted["u-1", "mcp", "m1"] = ["view", "modify"]
    client = signed_in()
    client.base_url = PUBLIC
    return client


@pytest.fixture
def user(signed_in):
    """Browsers of users without any permission on the resource."""

    def user(name):
        client = signed_in(name)
        client.base_url = PUBLIC
        return client

    return user


@pytest.fixture
def shared(api, editor):
    """A connection with one account for all, ready to be signed in to."""
    from .oauth_steps import create, save  # which imports this file

    connection = create(api)
    assert save(editor, connection).status_code == 200
    return connection


@pytest.fixture
def personal(api, editor):
    """One where everybody signs in for themselves, of a published resource."""
    from .oauth_steps import create, save

    connection = create(api, "oauth_personal", slot="release")
    assert save(editor, connection).status_code == 200
    return connection


def grant_of(engine, holder="shared"):
    table = db.connection_grant
    with engine.connect() as c:
        return c.execute(select(table).where(table.c.f_holder == holder)).one_or_none()


def audited(client, platform):
    """The records for the audit, when all are sent."""
    client.app.state.audit._worker.submit(lambda: None).result()
    return [json.loads(value) for _, _, value, _ in platform.records]


@pytest.fixture
def idp(provider):
    """The port of the authorization server, for a service that is a process of its own."""
    server = serve(provider, ISSUER.removesuffix("/realms/a"), 0, "127.0.0.1")
    Thread(target=server.serve_forever, daemon=True).start()
    yield server.server_address[1]
    server.shutdown()
    server.server_close()


@pytest.fixture
def platform_server(platform, environ):
    """The other services of the platform, for the same."""

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            body = self.rfile.read(int(self.headers["Content-Length"]))
            answer = platform(httpx.Request("POST", f"http://platform{self.path}", content=body))
            self.send_response(answer.status_code)
            self.send_header("Content-Length", str(len(answer.content)))
            self.end_headers()
            self.wfile.write(answer.content)

        def log_message(self, *_):
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    Thread(target=server.serve_forever, daemon=True).start()
    url = f"http://127.0.0.1:{server.server_address[1]}"
    environ |= dict.fromkeys(("CONNECT_HYDRA_ADMIN_URL", "CONNECT_SAFE_URL", "BKN_NOTIFY_URL"), url)
    yield
    server.shutdown()
    server.server_close()


@pytest.fixture
def replicas(mariadb, engine, environ, public, platform_server, idp, tmp_path):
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


def resource(resource_id="m1", slot="draft", service=SERVICE):
    return Resource(service, "mcp", resource_id, slot)


def new_connection(value=VALUE, address=ADDRESS):
    return NewConnection("ticket", address, True, "static", [Item("header", "Authorization", value)])


def issue(engine, keys, connection_id):
    """What the service hands out for a fixed credential, with other keys than the running one has."""
    row = material.find(engine, connection_id, resource(), ADDRESS)
    return material.issue(Call(row, None, engine, SimpleNamespace(secret_keys=keys), None, None, None))


@pytest.fixture
def answers():
    return []


@pytest.fixture(autouse=True)
def no_leak(caplog, engine, answers, platform):
    caplog.set_level(logging.DEBUG)
    yield
    seen = [
        ("log", record.getMessage() + str(record.exc_info or ""))
        # ``caplog.records`` has only what came after the test.
        for record in [*caplog.get_records("setup"), *caplog.get_records("call"), *caplog.records]
        # The browser of a test, on its way back with a code.
        if not (record.name == "httpx" and "/oauth/callback?" in record.getMessage())
    ]
    # Handing the credential to the calling service is what these two are for.
    seen += [
        ("answer", f"{response.headers}{body!r}")
        for response, body in answers
        if not (response.status_code == 200 and response.url.path.endswith(("/material", "/invalidate")))
    ]
    seen += [("audit", str(record)) for record in platform.records]
    seen += [("notice", str(notice)) for notice in platform.notices]
    with engine.connect() as c:
        seen += [(t.name, str(row)) for t in db.metadata.sorted_tables for row in c.execute(select(t))]
    leaks = [where for where, text in seen if any(mark in text for mark in MARKS)]
    assert not leaks, f"a credential reached: {leaks}"
