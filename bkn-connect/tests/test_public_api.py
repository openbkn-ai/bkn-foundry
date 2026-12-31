# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The public API, over HTTP: who may see and change what, and the order of the list."""

from datetime import datetime

import httpx
import pytest
from sqlalchemy import update

from app import db

from .conftest import IN, OUT, TOKEN, VALUE
from .test_internal_api import HEADER, QUERY, create, material, problem, reference

# The address is stored as it is, so this is not one of the MARKS; no answer may have it.
IN_ADDRESS = "secret-in-the-address"
VIEW, MODIFY = ["view"], ["modify", "view", "publish"]
ITEMS = {"static_items": [{**HEADER, "value": VALUE + "2"}]}


@pytest.fixture
def browser(signed_in):
    return signed_in()


def allow(platform, operations, *ids, user="u-1"):
    for resource_id in ids:
        platform.granted[user, "mcp", resource_id] = operations


def listed(browser, field="name", **params):
    answer = browser.get(f"{OUT}/connections", params=params)
    assert answer.status_code == 200, answer.text
    assert answer.json()["total"] == len(answer.json()["entries"])
    return [entry[field] for entry in answer.json()["entries"]]


def set_columns(engine, table, connection_id, **values):
    with engine.begin() as c:
        c.execute(update(table).where(table.c.f_connection_id == connection_id).values(values))


def test_what_a_viewer_sees(api, browser, platform):
    connection_id = create(
        api, address="https://ticket.example.com:8443/mcp?key=" + IN_ADDRESS, static_items=[HEADER, QUERY]
    ).json()["id"]
    api.put(f"{IN}/references", json=reference(connection_id))
    allow(platform, VIEW, "m1")

    (entry,) = browser.get(f"{OUT}/connections").json()["entries"]
    created, changed = entry.pop("create_time"), entry.pop("update_time")
    assert datetime.fromisoformat(created).utcoffset().total_seconds() == 0 and created == changed
    assert entry == {
        "id": connection_id,
        "name": "工单系统",
        "type": "mcp",
        "auth_type": "static",
        "address": "https://ticket.example.com:8443/mcp",
        "state": "ready",
        "reason": None,
        "grant_count": 0,
        "references": [
            {"resource_type": "mcp", "resource_id": "m1", "slot": "draft"},
            {"resource_type": "mcp", "resource_id": "m1", "slot": "release"},
        ],
        "operations": ["view"],
    }
    assert browser.get(f"{OUT}/connections/{connection_id}").json() == {
        **entry,
        "create_time": created,
        "update_time": changed,
        "verify_tls": True,
        "creator": {"id": "u-admin", "name": "Li Lei"},
        "last_test": None,
        "rejected_time": None,
        "static_items": [{"in": "header", "name": "Authorization"}, {"in": "query", "name": "api_key"}],
        "redirect_uri": None,
        "oauth": None,
        "shared_grant": None,
    }


def test_the_details_tell_what_became_of_the_credential(api, browser, platform):
    connection_id = create(api).json()["id"]
    allow(platform, VIEW, "m1")

    def details():
        found = browser.get(f"{OUT}/connections/{connection_id}").json()
        return (
            found["reason"],
            found["last_test"] and found["last_test"]["error"],
            bool(found["rejected_time"]),
        )

    api.post(f"{IN}/connections/{connection_id}/test-result", json={"generation": 1, "error": "forbidden"})
    assert details() == (None, "forbidden", False)
    material(api, connection_id, generation=1, status=401)
    assert details() == ("credential_rejected", "forbidden", True)
    del platform.names["u-admin"]
    platform.broken["/api/safe/v1/directory/names"] = httpx.Response(500)
    creator = browser.get(f"{OUT}/connections/{connection_id}").json()["creator"]
    assert creator == {"id": "u-admin", "name": None}


def test_permissions_are_those_of_the_mcp_server(api, signed_in, platform):
    ids = [create(api, key=m, resource_id=m).json()["id"] for m in ("m1", "m2", "m3")]
    allow(platform, MODIFY, "m1")
    allow(platform, VIEW, "m2", "m3")
    allow(platform, MODIFY, "m2", user="u-2")
    # bkn-safe never grants this alone; it would not open the connection.
    allow(platform, ["modify"], "m3", user="u-2")
    rights = {}
    for user in ("u-1", "u-2", "u-3"):
        browser = signed_in(user)
        assert set(listed(browser, "id")) == {ids[n] for n in {"u-1": (0, 1, 2), "u-2": (1,)}.get(user, ())}
        rights[user] = [
            (
                browser.get(f"{OUT}/connections/{one}").status_code,
                browser.put(f"{OUT}/connections/{one}/static-items", json=ITEMS).status_code,
            )
            for one in ids
        ]
    assert rights == {
        "u-1": [(200, 200), (200, 403), (200, 403)],
        "u-2": [(403, 403), (200, 200), (403, 403)],
        "u-3": [(403, 403)] * 3,
    }
    refused = browser.put(f"{OUT}/connections/{ids[0]}/static-items", json=ITEMS)
    assert problem(refused) == (403, "FORBIDDEN", [])
    assert [
        material(api, one, m).json()["generation"] for one, m in zip(ids, ("m1", "m2", "m3"), strict=True)
    ] == [
        2,
        2,
        1,
    ]


def test_there_is_no_such_connection(api, browser, platform):
    connection_id = create(api).json()["id"]
    allow(platform, MODIFY, "m1")
    lost = "0" * 8 + connection_id[8:]
    for answer in (
        browser.get(f"{OUT}/connections/{lost}"),
        browser.put(f"{OUT}/connections/{lost}/static-items", json=ITEMS),
    ):
        assert problem(answer) == (404, "RESOURCE_NOT_FOUND", [])
    assert listed(browser, "id") == [connection_id]


def test_replacing_the_credential(api, browser, platform, engine):
    connection_id = create(api, static_items=[HEADER, QUERY]).json()["id"]
    allow(platform, MODIFY, "m1")
    set_columns(
        engine, db.connection_env, connection_id, f_rejected_at=db.utcnow(), f_updated_at=datetime(2026, 1, 1)
    )
    url = f"{OUT}/connections/{connection_id}"

    # One is replaced, one added; the one without a value stays, and what is not listed goes.
    items = [{**HEADER, "value": "x"}, {"in": "query", "name": "api_key"}, {**QUERY, "name": "tenant"}]
    changed = browser.put(f"{url}/static-items", json={"static_items": items})
    assert changed.status_code == 200 and changed.json() == browser.get(url).json()
    assert [item["name"] for item in changed.json()["static_items"]] == ["Authorization", "api_key", "tenant"]
    assert (changed.json()["state"], changed.json()["update_time"] > "2026-02") == ("ready", True)
    issued = material(api, connection_id).json()
    assert (issued["headers"], issued["query"]) == (
        {"Authorization": "x"},
        {"api_key": QUERY["value"], "tenant": QUERY["value"]},
    )
    assert browser.put(f"{url}/static-items", json={"static_items": items[:1]}).status_code == 200
    issued = material(api, connection_id).json()
    assert (issued["generation"], issued["headers"], issued["query"]) == (3, {"Authorization": "x"}, {})

    refused = browser.put(f"{url}/static-items", json={"static_items": [{"in": "header", "name": "Host"}]})
    assert problem(refused) == (400, "INVALID_PARAMETER", [("static_items.0.name", "reserved_name")])
    assert problem(browser.put(f"{url}/static-items", json={"static_items": []}))[0] == 400
    assert problem(browser.put(f"{url}/static-items", json={**ITEMS, "address": "http://x"}))[0] == 400


def test_the_order_is_that_of_vega(api, browser, platform, engine):
    # By code point: neither by pinyin nor without case.
    names = ["B", "a", "中", "一", "a"]
    ids = [
        create(api, key=str(n), resource_id=f"m{n}", name=name).json()["id"] for n, name in enumerate(names)
    ]
    allow(platform, VIEW, *(f"m{n}" for n in range(5)))
    a1, a2 = sorted([ids[1], ids[4]])
    by_name = [ids[0], a1, a2, ids[3], ids[2]]
    assert listed(browser, "id", sort="name", direction="asc") == by_name
    assert listed(browser, "id", sort="name", direction="desc") == by_name[::-1]

    # The first two differ by less than a millisecond, which Vega does not store: the id decides,
    # against the microseconds.
    ids[:2] = sorted(ids[:2])
    for one, micros in zip(ids, (5_900, 5_100, 3_000, 9_000, 1_000), strict=True):
        at = datetime(2026, 12, 31, 8, 0, 0, micros)
        set_columns(engine, db.connection, one, f_created_at=at)
        set_columns(engine, db.connection_env, one, f_updated_at=at)
    by_time = [ids[4], ids[2], ids[0], ids[1], ids[3]]
    for field in ("create_time", "update_time"):
        assert listed(browser, "id", sort=field, direction="asc") == by_time
        assert listed(browser, "id", sort=field, direction="desc") == by_time[::-1]
    assert listed(browser, "id") == by_time[::-1]


def test_filters(api, browser, platform):
    create(
        api, key="1", resource_id="m1", name="Ticket", address=f"https://a.example.com/mcp?key={IN_ADDRESS}"
    )
    waiting = [{"in": "header", "name": "X-Key"}]
    create(
        api, key="2", resource_id="m2", name="工单", address="https://ticket.lan/mcp", static_items=waiting
    )
    create(api, key="3", resource_id="m3", name="不可见", address="https://ticket.lan/mcp")
    allow(platform, VIEW, "m1", "m2")
    assert listed(browser, keyword=" TICKET ", sort="name") == ["工单", "Ticket"]
    assert listed(browser, keyword="example.com") == ["Ticket"]
    assert listed(browser, keyword="工") == ["工单"]
    assert listed(browser, state="incomplete") == ["工单"]
    assert listed(browser, state="ready", keyword="ticket") == ["Ticket"]
    # The query of an address is not shown, so it cannot be searched for either.
    assert listed(browser, keyword="key=") == listed(browser, keyword=IN_ADDRESS) == []
    for wrong in ({"state": "bad"}, {"sort": "id"}, {"direction": "up"}, {"keyword": "x" * 256}):
        assert problem(browser.get(f"{OUT}/connections", params=wrong))[0] == 400


def test_only_a_users_sign_in_is_accepted(api, start, platform):
    connection_id = create(api).json()["id"]
    app, business, gone = TOKEN + "app", TOKEN + "no-sub", TOKEN + "gone"
    platform.tokens = {
        app: {"active": True, "sub": "app-1", "client_id": "app-1"},
        business: {"active": True, "client_id": "studio"},
        gone: {"active": False, "sub": "u-1"},
    }
    allow(platform, MODIFY, "m1", user="app-1")
    wrong = [None, "", "Bearer", "Bearer ", f"Basic {TOKEN}u-1", "Bearer unknown"]
    wrong += [f"Bearer {token}" for token in (app, business, gone, f"bak_{TOKEN}", f"bex_{TOKEN}")]
    for header in wrong:
        client = start(**({} if header is None else {"Authorization": header}))
        for method, path in (
            ("GET", "/connections"),
            ("GET", f"/connections/{connection_id}"),
            ("PUT", f"/connections/{connection_id}/static-items"),
        ):
            assert problem(client.request(method, OUT + path, json=ITEMS)) == (401, "UNAUTHORIZED", []), (
                header
            )
    # A credential that is not a sign-in is not sent anywhere.
    asked = sum(path == "/admin/oauth2/introspect" for _, path in platform.requests)
    assert asked == 3 * len(["unknown", app, business, gone])
    # The key of a service opens the internal API only, and a sign-in the public one.
    assert api.get(f"{OUT}/connections").status_code == 401
    assert start(Authorization=f"Bearer {TOKEN}u-1").get(f"{IN}/references/states").status_code == 401


def test_a_sign_out_counts_at_once(api, browser, platform):
    create(api)
    allow(platform, VIEW, "m1")
    assert len(listed(browser)) == 1
    platform.tokens[TOKEN + "u-1"] = {"active": False}
    assert browser.get(f"{OUT}/connections").status_code == 401


@pytest.mark.parametrize("path", ["/admin/oauth2/introspect", "/api/safe/v1/authz/resource-filter"])
@pytest.mark.parametrize(
    "answer",
    [
        httpx.ConnectError(f"refused {TOKEN}"),
        httpx.Response(500, json={"message": TOKEN}),
        httpx.Response(302, headers={"location": "http://elsewhere"}),
        httpx.Response(200, text="<html>"),
        httpx.Response(200, json=[]),
    ],
)
def test_without_an_answer_about_the_user_there_is_none(api, browser, platform, path, answer):
    connection_id = create(api).json()["id"]
    allow(platform, MODIFY, "m1")
    platform.broken[path] = answer
    url = f"{OUT}/connections"
    for refused in (
        browser.get(url),
        browser.get(f"{url}/{connection_id}"),
        browser.put(f"{url}/{connection_id}/static-items", json=ITEMS),
    ):
        assert problem(refused) == (503, "IDENTITY_UNAVAILABLE", [])
    assert material(api, connection_id).json()["generation"] == 1
