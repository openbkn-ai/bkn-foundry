# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The records for the platform's audit, checked with the schema and the registry it uses."""

import json
import logging
import time
from datetime import timedelta
from pathlib import Path

import httpx
import jsonschema
import pytest
from sqlalchemy import update

from app import audit, config, db

from .conftest import AS_SERVICE, IN, OUT, SERVICE, audited
from .test_internal_api import HEADER, create, reference
from .test_public_api import ITEMS, MODIFY, VIEW, allow

RULES = (
    Path(__file__).parents[2]
    / "bkn-trace/agent-observability/src/drivenadapter/kafkaaccess/auditvalidator/assets"
)


@pytest.fixture(scope="module")
def accepted():
    """Fails for a record that the audit would drop."""
    schema = json.loads((RULES / "schema.json").read_text("utf-8"))
    registry = json.loads((RULES / "registry-runtime-v1.json").read_text("utf-8"))
    (event,) = [e for e in registry["events"] if audit.SOURCE in e["allowed_source_ids"]]
    validator = jsonschema.Draft202012Validator(schema, format_checker=jsonschema.FormatChecker())

    def check(record):
        validator.validate(record)
        assert (record["event_name"], record["category"]) == (event["event_name"], event["log_category"])
        assert record["target"]["type"] in event["resource_types"]
        assert record["outcome"] in event["outcome_mapping"]["accepted_outcomes"]
        assert set(event["required_attributes"]) <= record["facts"].keys() <= set(event["allowed_attributes"])

    return check


def told(records):
    return [
        (
            r["facts"]["action"],
            r["outcome"],
            r["http_status"],
            r["actor"]["id"],
            r["actor"].get("display_name_snapshot"),
        )
        for r in records
    ]


def test_what_is_recorded(api, signed_in, platform, engine, accepted):
    browser = signed_in()
    connection_id = create(api).json()["id"]
    one = f"{IN}/connections/{connection_id}"
    # None of these creates, deletes or replaces anything.
    create(api)
    api.patch(one, json={"name": "新名字", "verify_tls": False, "static_items": [{**HEADER, "value": None}]})
    api.put(f"{IN}/references", json=reference(connection_id))
    api.delete(f"{IN}/references", params={"resource_type": "mcp", "resource_id": "m1", "slot": "release"})
    create(api, key="refused", static_items=[{"in": "header", "name": "Host"}])
    allow(platform, VIEW, "m1")
    browser.get(f"{OUT}/connections/{connection_id}")
    assert told(audited(api, platform)) == [("create", "success", 201, "u-admin", "Li Lei")]

    api.patch(one, json=ITEMS)
    browser.put(f"{OUT}/connections/{connection_id}/static-items", json=ITEMS)
    allow(platform, MODIFY, "m1")
    browser.put(f"{OUT}/connections/{connection_id}/static-items", json=ITEMS)
    browser.put(
        f"{OUT}/connections/{connection_id}/static-items", json={"static_items": [HEADER | {"value": None}]}
    )
    api.delete(f"{IN}/references", params={"resource_type": "mcp", "resource_id": "m1"})
    audited(browser, platform)
    records = audited(api, platform)
    assert sorted(told(records)) == [
        ("create", "success", 201, "u-admin", "Li Lei"),
        ("delete", "success", 204, "u-admin", "Li Lei"),
        ("replace_credential", "denied", 403, "u-1", "Han Mei"),
        ("replace_credential", "success", 200, "u-1", "Han Mei"),
        ("replace_credential", "success", 200, "u-admin", "Li Lei"),
    ]
    for record in records:
        accepted(record)
        assert record["target"]["id"] == connection_id
        assert record["scope"]["environment"] == "test"
        denied = record["outcome"] == "denied"
        assert record["facts"]["decision"] == ("denied" if denied else "allowed")
        assert record.get("failure_code") == ("FORBIDDEN" if denied else None)
    names = {record["facts"]["action"]: record["summary"] for record in records}
    assert names == {
        "create": "新建连接“工单系统”",
        "delete": "删除连接“新名字”",
        "replace_credential": "更换连接“新名字”的凭据",
    }
    methods = {record["actor"]["id"]: record["actor"]["auth_method"] for record in records}
    assert methods == {"u-admin": "service", "u-1": "oauth"}


def test_a_message_as_the_audit_expects_it(api, platform):
    created = create(api)
    ((topic, key, value, headers),) = (audited(api, platform), platform.records)[1]
    assert topic == "openbkn.audit.v1"
    assert key == f"bkn-connect\x1fconnection\x1f{created.json()['id']}".encode()
    assert headers == [("bkn-audit-schema-version", b"1.0")]
    assert json.loads(value)["correlation"]["trace_id"] == created.headers["x-trace-id"]


def test_a_service_deletes_on_its_own_account(start, platform, engine, accepted):
    api = start(**{name: value for name, value in AS_SERVICE.items() if name != "X-Account-Id"})
    for resource_id in ("m1", "m2"):
        api.post(
            f"{IN}/connections",
            json={
                "name": resource_id,
                "address": "https://a.lan",
                "auth_type": "static",
                "static_items": [HEADER],
                "resource": {"type": "mcp", "id": resource_id, "slot": "draft"},
            },
            headers={"Idempotency-Key": resource_id, "X-Account-Id": "u-1"},
        )
    api.delete(f"{IN}/references", params={"resource_type": "mcp", "resource_id": "m1"})
    with engine.begin() as c:
        c.execute(update(db.connection_ref).values(f_created_at=db.utcnow() - timedelta(hours=1)))
    api.post(f"{IN}/references/reconcile", json={"references": []})
    records = audited(api, platform)[2:]
    assert told(records) == [
        ("delete", "success", 204, SERVICE, None),
        ("delete", "success", 200, SERVICE, None),
    ]
    for record in records:
        accepted(record)
        assert record["actor"]["type"] == "service_account"


def test_a_lost_record_fails_nothing_and_is_logged(api, platform, caplog, monkeypatch):
    platform.broken["/api/safe/v1/directory/names"] = httpx.ConnectError("down")

    class TimedOut:
        name = staticmethod(lambda: "_MSG_TIMED_OUT")

    platform.kafka_error = TimedOut()
    assert create(api).status_code == 201
    audited(api, platform)
    monkeypatch.setattr(platform, "produce", None)
    assert create(api, key="k2", resource_id="m2").status_code == 201
    audited(api, platform)
    lost = [r.getMessage() for r in caplog.records if "audit record lost" in r.getMessage()]
    assert ["_MSG_TIMED_OUT" in lost[0], "TypeError" in lost[1], len(lost)] == [True, True, 2]


def test_stopping_does_not_wait_for_every_record(api, platform, caplog, monkeypatch):
    waited = []

    def flush(timeout):
        time.sleep(0.3)
        waited.append(timeout)
        return 1

    monkeypatch.setattr(audit, "DELIVERY", 0.2)
    monkeypatch.setattr(platform, "flush", flush)
    for n in range(5):
        create(api, key=str(n), resource_id=f"m{n}")
    api.app.state.audit.close()
    # A second one may begin at the last moment; of the others is said that they are lost.
    assert 1 <= len(waited) <= 2
    lost = [r.getMessage() for r in caplog.records if "audit record lost" in r.getMessage()]
    assert len(lost) == 5 and sum(": stopped" in line for line in lost) == 5 - len(waited)


def test_without_kafka_nothing_is_recorded(environ, start, caplog):
    client = start(**AS_SERVICE)
    peers = client.app.state.peers
    client.app.state.audit = audit.connect(config.load(environ).audit, peers)
    assert create(client).status_code == 201
    assert "changes of connections are not audited" in caplog.text
    client.app.state.audit.close()


def test_the_producer_starts_without_reaching_kafka(environ, start, platform, caplog, monkeypatch):
    environ |= {
        "BKN_AUDIT_ENVIRONMENT": "test",
        "BKN_AUDIT_KAFKA_BROKERS": "127.0.0.1:1",
        "BKN_AUDIT_KAFKA_USERNAME": "bkn-connect",
        "BKN_AUDIT_KAFKA_PASSWORD": "p",
    }
    monkeypatch.setattr(audit, "DELIVERY", 1)
    client = start(**AS_SERVICE)
    client.app.state.audit = audit.connect(config.load(environ).audit, client.app.state.peers)
    assert create(client).status_code == 201
    client.app.state.audit._worker.shutdown()
    caplog.set_level(logging.DEBUG)
    (lost,) = [line for line in caplog.messages if line.startswith("audit record lost: create")]
    # From the library, or from us when it is slow to say so.
    assert ": _MSG_TIMED_OUT " in lost or ": timeout " in lost
