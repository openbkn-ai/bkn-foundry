# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

import pytest
from fastapi import APIRouter, Depends
from fastapi.testclient import TestClient
from pydantic import BaseModel
from sqlalchemy import create_engine

from app import config, db, main
from app.audit import Audit
from app.notices import Notices
from app.outbound import Outbound
from app.peers import Peers
from app.routes import internal

from .conftest import SERVICE, SERVICE_KEY, VALUE

PATH = internal.PREFIX + "/probe"
AUTH = {"X-Service-Id": SERVICE, "X-Service-Key": SERVICE_KEY}


class Body(BaseModel):
    count: int


@pytest.fixture
def probe(app, client):
    """Routes behind the service check, as the next ones will be."""
    router = APIRouter(prefix=internal.PREFIX, dependencies=[Depends(internal.calling_service)])

    @router.post("/probe")
    def show(body: Body, service: internal.CallingService):
        return {"service": service}

    @router.get("/probe")
    def fail():
        raise RuntimeError(f"failed with {VALUE}")

    app.include_router(router)
    return client


def test_health(client):
    assert client.get("/health/alive").json() == {"status": "ok"}
    assert client.get("/health/ready").json() == {"status": "ok"}


def test_not_ready_without_the_database(environ, answers):
    settings = config.load({**environ, "RDSHOST": "127.0.0.1", "RDSPORT": "1"})
    peers = Peers(settings.hydra_admin_url, settings.safe_url)
    engine, outbound = db.connect(settings.database), Outbound(settings.internal_hosts)
    notices = Notices(engine, peers, None)
    client = TestClient(main.create_app(settings, engine, peers, Audit(peers), outbound, notices))
    response = client.get("/health/ready")
    assert (response.status_code, response.json()["error_code"]) == (503, "DATABASE_UNAVAILABLE")
    assert client.get("/health/alive").status_code == 200


def test_the_calling_service_proves_itself(probe):
    assert probe.post(PATH, json={"count": 1}, headers=AUTH).json() == {"service": SERVICE}
    for headers in (
        {},
        {"X-Service-Id": SERVICE},
        {**AUTH, "X-Service-Key": "x" * 40},
        {**AUTH, "X-Service-Key": SERVICE_KEY + "x"},
        {**AUTH, "X-Service-Key": "密".encode()},
        {**AUTH, "X-Service-Id": "vega-backend"},
        {**AUTH, "X-Service-Id": "secret-keys"},
    ):
        response = probe.post(PATH, json={"count": 1}, headers=headers)
        assert (response.status_code, response.json()["error_code"]) == (401, "UNAUTHORIZED")


def test_both_keys_of_a_service_work(probe, keys_dir, app, environ):
    (keys_dir / SERVICE).write_text(f"{'n' * 32},{SERVICE_KEY}")
    app.state.settings = config.load(environ)
    for key in ("n" * 32, SERVICE_KEY):
        assert probe.post(PATH, json={"count": 1}, headers={**AUTH, "X-Service-Key": key}).status_code == 200


def test_a_rejected_value_is_not_repeated(probe):
    response = probe.post(PATH, json={"count": VALUE}, headers=AUTH)
    assert response.status_code == 400
    assert response.json()["error_code"] == "INVALID_PARAMETER"
    assert response.json()["details"] == [{"field": "count", "reason": "int_parsing"}]


def test_an_unexpected_error_shows_and_logs_no_detail(probe, caplog):
    response = probe.get(PATH, headers=AUTH)
    assert response.status_code == 500
    assert response.json()["error_code"] == "INTERNAL_ERROR"
    assert response.json()["trace_id"] == response.headers["x-trace-id"]
    assert "error=RuntimeError at=" in caplog.text and "test_app.py" in caplog.text


def test_the_query_is_not_logged(client, caplog):
    client.get(f"/api/bkn-connect/v1/oauth/callback?code={VALUE}")
    # The client library of the tests logs the address itself.
    caplog.records[:] = [r for r in caplog.records if r.name == "bkn_connect"]
    assert "GET /api/bkn-connect/v1/oauth/callback 409" in caplog.text


def test_unknown_paths_and_methods(client):
    response = client.get("/nothing")
    assert (response.status_code, response.json()["error_code"]) == (404, "RESOURCE_NOT_FOUND")
    response = client.post("/health/alive")
    assert (response.status_code, response.json()["error_code"]) == (405, "METHOD_NOT_ALLOWED")


@pytest.mark.parametrize(
    "headers, kept",
    [
        ({"x-trace-id": "A" * 32}, "a" * 32),
        ({"traceparent": f"00-{'b' * 32}-{'c' * 16}-01"}, "b" * 32),
        ({"x-trace-id": "0" * 32}, None),
        ({"x-trace-id": "not a trace"}, None),
    ],
)
def test_the_response_joins_the_callers_trace(client, headers, kept):
    trace = client.get("/nothing", headers=headers)
    assert trace.json()["trace_id"] == trace.headers["x-trace-id"]
    assert len(trace.headers["x-trace-id"]) == 32
    if kept is None:
        assert trace.headers["x-trace-id"] not in headers.values()
    else:
        assert trace.headers["x-trace-id"] == kept


def test_missing_tables_stop_the_start_and_are_named(tmp_path):
    engine = create_engine(f"sqlite:///{tmp_path / 'test.db'}")
    db.metadata.create_all(engine)
    main.check_tables(engine)
    db.connection_notice.drop(engine)
    with pytest.raises(config.ConfigError, match="t_connection_notice.*data-migrator"):
        main.check_tables(engine)
    with pytest.raises(config.ConfigError, match="cannot be read"):
        main.check_tables(create_engine("sqlite:////nonexistent/file.db"))


def test_a_refused_start_logs_the_reason_and_exits(monkeypatch, caplog):
    monkeypatch.delenv("CONNECT_KEYS_DIR", raising=False)
    with pytest.raises(SystemExit) as stop:
        main.main()
    assert stop.value.code == 1
    assert "bkn-connect cannot start: CONNECT_KEYS_DIR is not set" in caplog.text
