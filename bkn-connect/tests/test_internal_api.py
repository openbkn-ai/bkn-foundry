# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The internal API, over HTTP. What needs real row locks is in test_mariadb.py."""

import dataclasses
from datetime import timedelta

import pytest
from sqlalchemy import func, select, update

from app import crypto, db
from app.auth_types import AUTH_TYPES, Item, Material, Problem, static
from app.auth_types.base import unusable
from app.locale.notices import TITLES
from app.resource_types import RESOURCE_TYPES, ResourceType
from app.routes.shared import ItemBody
from app.state import READY

from .conftest import ADDRESS, AS_SERVICE, IN, OUT, SERVICE_KEY, TOKEN, VALUE

HEADER = {"in": "header", "name": "Authorization", "value": VALUE}
QUERY = {"in": "query", "name": "api_key", "value": VALUE + "&é"}


def create(api, key="k1", resource_id="m1", slot="draft", **changes):
    body = {
        "name": "工单系统",
        "address": ADDRESS,
        "auth_type": "static",
        "static_items": [HEADER],
        "resource": {"type": "mcp", "id": resource_id, "slot": slot},
        **changes,
    }
    return api.post(f"{IN}/connections", json=body, headers={"Idempotency-Key": key})


def material(api, connection_id, resource_id="m1", slot="draft", target=ADDRESS, headers=None, **more):
    body = {"target": target, "resource": {"type": "mcp", "id": resource_id, "slot": slot}, **more}
    path = "invalidate" if "status" in more else "material"
    return api.post(f"{IN}/connections/{connection_id}/{path}", json=body, headers=headers)


def reference(connection_id, resource_id="m1", slot="release"):
    return {
        "connection_id": connection_id,
        "resource_type": "mcp",
        "resource_id": resource_id,
        "slot": slot,
    }


def states(api, **params):
    entries = api.get(f"{IN}/references/states", params=params).json()["entries"]
    return [(e["resource_id"], e["slot"], e["state"], e["reason"]) for e in entries]


def count(engine, table=db.connection):
    with engine.connect() as c:
        return c.scalar(select(func.count()).select_from(table))


def problem(response):
    body = response.json()
    where = [(d["field"], d["reason"]) for d in body.get("details", [])]
    return response.status_code, body["error_code"], body.get("reason") or where


def test_a_connection_from_creation_to_deletion(api, engine):
    created = create(api, static_items=[HEADER, QUERY])
    assert created.status_code == 201
    connection_id = created.json()["id"]

    issued = material(api, connection_id)
    assert issued.headers["cache-control"] == "no-store"
    assert issued.json() == {
        "generation": 1,
        "headers": {"Authorization": VALUE},
        "query": {"api_key": VALUE + "&é"},
        "expires_at": None,
    }

    new = {**HEADER, "value": VALUE + "-new"}
    changed = api.patch(f"{IN}/connections/{connection_id}", json={"static_items": [new]})
    assert changed.json() == {"id": connection_id, "generation": 2, "state": "ready", "reason": None}
    assert material(api, connection_id).json()["headers"] == {"Authorization": VALUE + "-new"}
    assert material(api, connection_id).json()["query"] == {}

    where = {"resource_type": "mcp", "resource_id": "m1"}
    assert api.delete(f"{IN}/references", params=where).status_code == 204
    assert [count(engine, table) for table in db.metadata.tables.values()] == [0] * 5
    assert problem(material(api, connection_id)) == (404, "REFERENCE_NOT_FOUND", [])
    assert api.delete(f"{IN}/references", params=where).status_code == 204


def test_the_same_key_returns_the_same_connection(api, engine):
    first = create(api).json()["id"]
    api.patch(f"{IN}/connections/{first}", json={"static_items": [{**HEADER, "value": "x"}]})
    again = create(api)
    assert (again.status_code, again.json()["id"]) == (200, first)
    assert material(api, first).json()["headers"] == {"Authorization": "x"}
    assert count(engine) == 1

    conflict = (409, "IDEMPOTENCY_CONFLICT", [])
    assert problem(create(api, address=ADDRESS + "/")) == conflict
    assert problem(create(api, resource_id="m2")) == conflict
    assert create(api, key="k2").json()["id"] != first


def test_repeating_a_creation_renews_the_reference(api, engine):
    connection_id = create(api).json()["id"]
    age(engine, hours=1)
    create(api)
    assert api.post(f"{IN}/references/reconcile", json={"references": []}).json()["removed"] == 0
    assert material(api, connection_id).status_code == 200


@pytest.mark.parametrize(
    ("changes", "field", "reason"),
    [
        ({"auth_type": "kerberos"}, "auth_type", "not_supported"),
        ({"resource": {"type": "ftp", "id": "m1", "slot": "draft"}}, "resource.type", "not_supported"),
        ({"resource": {"type": "mcp", "id": "m1", "slot": "live"}}, "resource", "unknown_slot"),
        ({"resource": {"type": "mcp", "id": "é", "slot": "draft"}}, "resource.id", "string_pattern_mismatch"),
        ({"address": "ftp://ticket.example.com"}, "address", "not_an_http_address"),
        ({"address": "https:///mcp"}, "address", "not_an_http_address"),
        ({"address": f"https://u:{VALUE}@ticket.example.com"}, "address", "not_an_http_address"),
        ({"address": "https://ticket.example.com/a b"}, "address", "not_an_http_address"),
        ({"address": "https://ticket.example.com:99999"}, "address", "not_an_http_address"),
        ({"name": ""}, "name", "string_too_short"),
        ({"static_items": []}, "static_items", "too_short"),
        ({"static_items": [{**HEADER, "in": "cookie"}]}, "static_items.0.in", "literal_error"),
        ({"static_items": [{**HEADER, "name": "a b"}]}, "static_items.0.name", "not_a_header_name"),
        ({"static_items": [{**HEADER, "name": "X-Account-ID"}]}, "static_items.0.name", "reserved_name"),
        ({"static_items": [{**HEADER, "name": "Bkn-Anything"}]}, "static_items.0.name", "reserved_name"),
        ({"static_items": [{**HEADER, "name": "Mcp-Session-Id"}]}, "static_items.0.name", "reserved_name"),
        ({"static_items": [{**HEADER, "name": "Host"}]}, "static_items.0.name", "reserved_name"),
        ({"static_items": [HEADER, {**HEADER, "name": "AUTHORIZATION"}]}, "static_items.1.name",
         "repeated_name"),
        ({"static_items": [{**HEADER, "value": VALUE + "\r\nX: 1"}]}, "static_items.0.value",
         "control_character"),
        ({"static_items": [HEADER, {"in": "query", "name": "k"}]}, "static_items.1.value", "missing"),
        ({"static_items": [{**HEADER, "value": ""}]}, "static_items.0.value", "string_too_short"),
        ({"secret": VALUE}, "secret", "extra_forbidden"),
    ],
)  # fmt: skip
def test_a_connection_that_cannot_be_used_is_refused(api, engine, changes, field, reason):
    assert problem(create(api, **changes)) == (400, "INVALID_PARAMETER", [(field, reason)])
    assert count(engine) == 0


def test_a_connection_without_items_is_refused(api):
    body = {
        "name": "n", "address": ADDRESS, "auth_type": "static",
        "resource": {"type": "mcp", "id": "m1", "slot": "draft"},
    }  # fmt: skip
    answer = api.post(f"{IN}/connections", json=body, headers={"Idempotency-Key": "k1"})
    assert problem(answer) == (400, "INVALID_PARAMETER", [("static_items", "missing")])


def test_a_creation_needs_a_key_and_an_account(api):
    del api.headers["X-Account-Id"]
    answer = api.post(f"{IN}/connections", json={})
    assert {("header.X-Account-Id", "missing"), ("header.idempotency-key", "missing")} <= set(
        problem(answer)[2]
    )


def test_the_credential_goes_only_to_the_address_and_only_to_its_resource(api):
    connection_id = create(api).json()["id"]
    refused = [
        material(api, connection_id, target=target)
        for target in (ADDRESS + "/", ADDRESS + "?a=1", "https://TICKET.example.com/mcp", "")
    ]
    assert {problem(r)[:2] for r in refused} == {(403, "TARGET_NOT_ALLOWED")}
    assert problem(material(api, connection_id, slot="release"))[:2] == (404, "REFERENCE_NOT_FOUND")
    assert problem(material(api, connection_id, resource_id="m2"))[:2] == (404, "REFERENCE_NOT_FOUND")


def test_another_service_does_not_find_the_connection(keys_dir, start, engine, api):
    connection_id = create(api).json()["id"]
    (keys_dir / "other").write_text(SERVICE_KEY + "2")
    api = start(**{**AS_SERVICE, "X-Service-Id": "other", "X-Service-Key": SERVICE_KEY + "2"})
    path = f"{IN}/connections/{connection_id}"
    result = {"generation": 1, "error": None}
    for answer in (
        material(api, connection_id),
        material(api, connection_id, generation=1, status=401),
        api.patch(path, json={"name": "mine"}),
        api.post(f"{path}/test-result", json=result),
        api.put(f"{IN}/references", json=reference(connection_id, slot="draft")),
    ):
        assert problem(answer)[:2] == (404, "REFERENCE_NOT_FOUND")
    assert states(api) == []
    assert problem(create(api))[:2] == (409, "IDEMPOTENCY_CONFLICT")
    api.delete(f"{IN}/references", params={"resource_type": "mcp", "resource_id": "m1"})
    reported = {"references": [reference(connection_id)]}
    answer = api.post(f"{IN}/references/reconcile", json=reported).json()
    assert answer == {"added": 0, "removed": 0, "refused": [reference(connection_id)]}
    assert count(engine, db.connection_ref) == 1


def test_references_are_added_and_removed_one_by_one(api, engine):
    connection_id = create(api).json()["id"]
    for _ in range(2):
        assert api.put(f"{IN}/references", json=reference(connection_id)).status_code == 204
    assert count(engine, db.connection_ref) == 2
    answer = api.put(f"{IN}/references", json=reference(connection_id, resource_id="m2"))
    assert problem(answer)[:2] == (409, "REFERENCE_CONFLICT")

    where = {"resource_type": "mcp", "resource_id": "m1", "slot": "draft", "connection_id": connection_id}
    api.delete(f"{IN}/references", params=where)
    assert material(api, connection_id, slot="release").status_code == 200
    api.delete(f"{IN}/references", params={**where, "slot": "release"})
    assert count(engine) == 0
    answer = api.put(f"{IN}/references", json=reference(connection_id))
    assert problem(answer)[:2] == (404, "REFERENCE_NOT_FOUND")


def test_a_change_of_address_moves_one_version_at_a_time(api, engine):
    old = create(api, key="k1").json()["id"]
    api.put(f"{IN}/references", json=reference(old))
    new = create(api, key="k2", address="https://new.example.com/mcp").json()["id"]
    where = {"resource_type": "mcp", "resource_id": "m1", "slot": "draft", "connection_id": old}
    api.delete(f"{IN}/references", params=where)
    assert material(api, old, slot="release").status_code == 200
    assert material(api, new, target="https://new.example.com/mcp").status_code == 200


def test_changing_settings(api, engine):
    connection_id = create(api, static_items=[HEADER, QUERY]).json()["id"]
    path = f"{IN}/connections/{connection_id}"

    def change(**body):
        return api.patch(path, json=body)

    assert change(name="新名称", verify_tls=False).json()["generation"] == 1
    with engine.connect() as c:
        assert c.execute(select(db.connection.c.f_name)).scalar() == "新名称"
        assert c.execute(select(db.connection_env.c.f_verify_tls)).scalar() is False

    without_values = [{"in": i["in"], "name": i["name"]} for i in (HEADER, QUERY)]
    assert change(static_items=without_values).json()["generation"] == 1
    # One is replaced, the other keeps its value.
    changed = change(static_items=[without_values[0], {**QUERY, "value": "q"}])
    assert changed.json()["generation"] == 2
    issued = material(api, connection_id).json()
    assert (issued["headers"], issued["query"]) == ({"Authorization": VALUE}, {"api_key": "q"})
    # One is removed.
    assert change(static_items=without_values[:1]).json()["generation"] == 3
    assert material(api, connection_id).json()["query"] == {}

    answer = change(static_items=[{"in": "header", "name": "X-Key"}])
    assert problem(answer) == (400, "INVALID_PARAMETER", [("static_items.0.value", "missing")])
    for field in ("address", "auth_type"):
        assert problem(change(**{field: ADDRESS})) == (
            400,
            "INVALID_PARAMETER",
            [(field, "extra_forbidden")],
        )


def test_an_import_waits_for_its_credential(api):
    connection_id = create(api, static_items=[{"in": "header", "name": "Authorization"}]).json()["id"]
    assert states(api) == [("m1", "draft", "incomplete", "credential_missing")]
    assert problem(material(api, connection_id)) == (409, "CREDENTIAL_INVALID", "credential_missing")
    api.patch(f"{IN}/connections/{connection_id}", json={"static_items": [HEADER]})
    assert states(api) == [("m1", "draft", "ready", None)]
    assert material(api, connection_id).json()["generation"] == 1


def test_a_rejected_credential(api):
    connection_id = create(api).json()["id"]
    path = f"{IN}/connections/{connection_id}"

    # Not allowed to do one thing: the credential is as good as before.
    refused = material(api, connection_id, generation=1, status=403, challenge="Bearer")
    assert problem(refused) == (409, "CREDENTIAL_INVALID", "forbidden")
    assert states(api) == [("m1", "draft", "ready", None)]

    refused = material(api, connection_id, generation=1, status=401)
    assert problem(refused) == (409, "CREDENTIAL_INVALID", "credential_rejected")
    assert states(api) == [("m1", "draft", "invalid", "credential_rejected")]
    # Some servers answer 401 to single tools only.
    assert material(api, connection_id).status_code == 200

    api.patch(path, json={"static_items": [{**HEADER, "value": "new"}]})
    assert states(api) == [("m1", "draft", "ready", None)]
    # A late report about the old one returns the new one and does not harm it.
    late = material(api, connection_id, generation=1, status=401)
    assert (late.json()["generation"], late.json()["headers"]) == (2, {"Authorization": "new"})
    assert states(api) == [("m1", "draft", "ready", None)]


def test_changes_while_a_rejection_is_reported(api, monkeypatch):
    connection_id = create(api).json()["id"]
    path, update_row = f"{IN}/connections/{connection_id}", static._update

    def report_while(change):
        def meanwhile(*args, **columns):
            monkeypatch.setattr(static, "_update", update_row)
            change()
            return update_row(*args, **columns)

        monkeypatch.setattr(static, "_update", meanwhile)
        generation = material(api, connection_id).json()["generation"]
        return material(api, connection_id, generation=generation, status=401)

    new = {"static_items": [{**HEADER, "value": "new"}]}
    replaced = report_while(lambda: api.patch(path, json=new))
    assert (replaced.json()["generation"], replaced.json()["headers"]) == (2, {"Authorization": "new"})
    last = {"resource_type": "mcp", "resource_id": "m1"}
    gone = report_while(lambda: api.delete(f"{IN}/references", params=last))
    assert problem(gone)[:2] == (404, "REFERENCE_NOT_FOUND")


def test_results_of_tests(api, engine):
    connection_id = create(api).json()["id"]

    def report(generation, error):
        body = {"generation": generation, "error": error}
        return api.post(f"{IN}/connections/{connection_id}/test-result", json=body).json()["recorded"]

    def stored():
        with engine.connect() as c:
            row = c.execute(select(db.connection_env)).one()
        return row.f_tested_at is not None, row.f_test_error, row.f_rejected_at is not None

    assert not report(2, None)
    assert stored() == (False, None, False)
    assert report(1, "credential_rejected")
    assert stored() == (True, "credential_rejected", True)
    assert states(api) == [("m1", "draft", "invalid", "credential_rejected")]
    assert report(1, None)
    assert stored() == (True, None, False)
    assert states(api) == [("m1", "draft", "ready", None)]
    assert report(1, "protocol_error")
    assert states(api) == [("m1", "draft", "ready", None)]


def test_states_can_be_limited(api):
    for resource_id in ("m1", "m2", "m3"):
        create(api, key=resource_id, resource_id=resource_id)
    assert [e[0] for e in states(api)] == ["m1", "m2", "m3"]
    assert [e[0] for e in states(api, resource_type="mcp", resource_id=["m3", "m1", "none"])] == ["m1", "m3"]
    answer = api.get(f"{IN}/references/states", params={"resource_type": "ftp"})
    assert problem(answer) == (400, "INVALID_PARAMETER", [("query.resource_type", "not_supported")])


def age(engine, **by):
    with engine.begin() as c:
        c.execute(update(db.connection_ref).values(f_created_at=db.utcnow() - timedelta(**by)))


def test_reconciling_the_references(api, engine):
    ids = {name: create(api, key=name, resource_id=name).json()["id"] for name in ("m1", "m2")}
    age(engine, minutes=11)
    ids["m3"] = create(api, key="m3", resource_id="m3").json()["id"]
    # m1 has been published, m2 was deleted, m3 is being created; nobody knows the last one.
    unknown = "00000000-0000-0000-0000-000000000000"
    reported = [
        reference(ids["m1"], "m1", "draft"), reference(ids["m1"], "m1"), reference(ids["m1"], "m1"),
        reference(unknown, "m4"),
    ]  # fmt: skip
    answer = api.post(f"{IN}/references/reconcile", json={"references": reported}).json()
    assert answer == {"added": 1, "removed": 1, "refused": [reference(unknown, "m4")]}
    assert [e[:2] for e in states(api)] == [("m1", "draft"), ("m1", "release"), ("m3", "draft")]
    assert count(engine) == 2


def test_a_missing_encryption_key(api, keys_dir, start, engine):
    connection_id = create(api, static_items=[HEADER, QUERY]).json()["id"]
    material(api, connection_id, generation=1, status=401)
    old = (keys_dir / "secret-keys").read_text()

    def restart(keys):
        (keys_dir / "secret-keys").write_text(keys)
        return start(**AS_SERVICE)

    def stored():
        with engine.connect() as c:
            return c.execute(select(db.connection_env)).one()

    before = stored()
    api = restart(crypto.new_key_entry())
    assert states(api) == [("m1", "draft", "invalid", "key_missing")]
    assert problem(material(api, connection_id)) == (409, "CREDENTIAL_INVALID", "key_missing")
    keep_one = [HEADER, {"in": "query", "name": "api_key"}]
    answer = api.patch(f"{IN}/connections/{connection_id}", json={"static_items": keep_one})
    assert problem(answer)[:2] == (409, "KEY_MISSING")
    assert stored() == before

    api = restart(old)
    assert states(api) == [("m1", "draft", "invalid", "credential_rejected")]
    assert material(api, connection_id).status_code == 200

    # Without the old key: enter everything again.
    api = restart(crypto.new_key_entry())
    api.patch(f"{IN}/connections/{connection_id}", json={"static_items": [HEADER, QUERY]})
    assert states(api) == [("m1", "draft", "ready", None)]


def test_a_failure_to_issue_is_in_the_log(api, caplog):
    connection_id = create(api).json()["id"]
    material(api, connection_id, target="https://elsewhere.example.com")
    lines = [r.getMessage() for r in caplog.records if r.name == "bkn_connect"]
    assert f"/{connection_id}/material 403 TARGET_NOT_ALLOWED" in lines[-1]


def test_new_kinds_need_no_change_elsewhere(api, signed_in, platform, notices, monkeypatch):
    class Fixed:
        def new(self, items, resource_type, keys, aad):
            return {"f_generation": 7}

        def holder(self, user):
            return None

        def state(self, row, keys):
            return READY

        def material(self, call):
            return Material(call.row.f_generation, {"X-Fixed": call.caller.user})

        def renewed(self, call, generation, status, challenge):
            if status == 403:
                call.tell(call.caller.user)
                raise unusable("used_up")
            return Material(generation + 1, {"X-Fixed": challenge})

        def problems(self, engine, row, holder):
            return [Problem("fixed.used_up", f"used:{holder}", ("u-0", holder), "/fixed")]

        def tested(self, engine, row, generation, error):
            return True

        def shown(self, row):
            return {"fixed": True}

    class SameHost(ResourceType):
        def allows(self, target, address):
            return target.startswith(address)

    monkeypatch.setitem(AUTH_TYPES, "fixed", Fixed())
    kind = SameHost(
        slots=frozenset({"only"}),
        public_slots=frozenset({"only"}),
        safe_type="tool_box",
        view="read",
        modify="write",
        audit_module="tools",
        probe={},
    )
    monkeypatch.setitem(RESOURCE_TYPES, "toolbox", kind)
    resource = {"type": "toolbox", "id": "t1", "slot": "only"}
    body = {"name": "t", "address": "https://t.example.com/", "auth_type": "fixed", "resource": resource}
    connection_id = api.post(f"{IN}/connections", json=body, headers={"Idempotency-Key": "t"}).json()["id"]
    call = {"target": "https://t.example.com/orders", "resource": resource}
    path = f"{IN}/connections/{connection_id}"
    assert api.post(f"{path}/material", json=call).json()["error_code"] == "IDENTITY_MISSING"
    issued = api.post(f"{path}/material", json=call, headers={"Authorization": f"Bearer {TOKEN}u-7"})
    assert issued.json()["headers"] == {"X-Fixed": "u-7"}
    report = {**call, "generation": 7, "status": 401, "challenge": "Fixed"}
    again = api.post(f"{path}/invalidate", json=report).json()
    assert (again["generation"], again["headers"]) == (8, {"X-Fixed": "Fixed"})
    platform.deleted.add("u-0")
    monkeypatch.setitem(TITLES, "fixed.used_up", "{}")
    as_user = {"Authorization": f"Bearer {TOKEN}u-7"}
    refused = api.post(f"{path}/invalidate", json={**report, "status": 403}, headers=as_user)
    assert refused.json()["reason"] == "used_up"
    assert notices() == [("fixed.used_up", "u-7", True)]
    assert api.post(f"{path}/test-result", json={"generation": 7, "error": None}).json() == {"recorded": True}
    assert states(api, resource_type="toolbox") == [("t1", "only", "ready", None)]
    platform.granted["u-1", "tool_box", "t1"] = ["read", "write"]
    shown = signed_in().get(f"{OUT}/connections/{connection_id}").json()
    assert (shown["type"], shown["operations"], shown["fixed"]) == ("toolbox", ["view", "modify"], True)


def test_credentials_are_not_in_representations(api):
    texts = [Item("header", "A", VALUE), Material(1, {"A": VALUE}, {"b": VALUE}), ItemBody(**HEADER)]
    assert VALUE not in repr(texts)
    assert dataclasses.asdict(texts[0])["value"] == VALUE


def test_every_route_checks_the_calling_service(client):
    paths = {path: item for path, item in client.app.openapi()["paths"].items() if path.startswith(IN)}
    called = 0
    for path, item in paths.items():
        for method in item:
            url = path.replace("{connection_id}", "00000000-0000-0000-0000-000000000000")
            assert client.request(method, url).status_code == 401, (method, path)
            called += 1
    assert called == 9
