# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Signing in at the authorization server and coming back, and the authorizations a user has."""

import json
import re
import time
from urllib.parse import parse_qs, parse_qsl, urlencode, urlsplit

import httpx
import pytest
from sqlalchemy import select, update

from app import db
from app.oauth import flow, grants

from .conftest import IN, ISSUER, OUT, PUBLIC, STUDIO, audited
from .mock_provider.provider import MARK
from .oauth_steps import (
    CALLBACK,
    PAGE,
    authorize,
    come_back,
    create,
    leave,
    refusal,
    result,
    save,
    shown,
    sign_in,
    state,
)
from .test_internal_api import count, material, reference

pytestmark = pytest.mark.usefixtures("public")


@pytest.fixture
def shared(api, editor):
    """A connection with one account for all, ready to be signed in to."""
    connection = create(api)
    assert save(editor, connection).status_code == 200
    return connection


@pytest.fixture
def personal(api, editor):
    """One where everybody signs in for themselves, of a published resource."""
    connection = create(api, "oauth_personal", slot="release")
    assert save(editor, connection).status_code == 200
    return connection


@pytest.fixture
def user(signed_in):
    """Browsers of users without any permission on the resource."""

    def user(name):
        client = signed_in(name)
        client.base_url = PUBLIC
        return client

    return user


def grant_of(engine, holder="shared"):
    table = db.connection_grant
    with engine.connect() as c:
        return c.execute(select(table).where(table.c.f_holder == holder)).one_or_none()


def tokens(app, engine, holder="shared"):
    return grants.tokens_of(grant_of(engine, holder), app.state.settings.secret_keys)


def changed(url, **values):
    """The address of the callback with other parameters; None leaves one out."""
    at = urlsplit(url)
    query = {k: v for k, v in {**dict(parse_qsl(at.query)), **values}.items() if v is not None}
    return at._replace(query=urlencode(query)).geturl()


# -- there and back ---------------------------------------------------------------------------------------


def test_one_account_for_all(app, engine, editor, provider, platform, shared):
    departure = leave(editor, shared)
    at = urlsplit(departure.json()["authorization_url"])
    query = {k: v for k, (v,) in parse_qs(at.query).items()}
    assert at._replace(query="").geturl() == ISSUER + "/authorize"
    assert re.fullmatch(r"[0-9A-Za-z_-]{43}", query.pop("code_challenge"))
    assert re.fullmatch(r"[0-9a-f]{8}\.[0-9A-Za-z_~-]+", query.pop("state"))
    assert query == {
        "response_type": "code",
        "client_id": "bkn",
        "redirect_uri": CALLBACK,
        "code_challenge_method": "S256",
        "resource": provider.resource,
        "scope": "tickets offline_access",
        "prompt": "consent",
    }
    assert departure.headers["cache-control"] == "no-store"

    returned = come_back(editor, sign_in(provider, departure))
    assert returned.headers["location"] == f"{STUDIO}{PAGE}&authorization=succeeded"
    assert returned.headers["referrer-policy"] == "no-referrer"
    assert returned.headers["cache-control"] == "no-store"
    assert state(editor, shared) == ("incomplete", "not_tested")
    found = shown(editor, shared)
    grant = found["shared_grant"]
    assert found["grant_count"] == 1 and grant.pop("authorize_time")
    assert grant == {
        "status": "active",
        "reason": None,
        "account": "li",
        "scopes": ["tickets", "offline_access"],
        "authorizer": {"id": "u-1", "name": "Han Mei"},
        "last_use_time": None,
    }
    kept = tokens(app, engine)
    assert provider.access[kept["access_token"]]["user"] == "li"
    assert kept["refresh_token"] in provider.refresh
    (record,) = [r for r in audited(editor, platform) if r["facts"]["action"] == "authorize"]
    assert record["actor"]["id"] == "u-1" and record["summary"] == "授权连接“工单系统”"
    assert record["target"]["id"] == shared and record["outcome"] == "success"


def test_an_account_for_each(app, engine, provider, user, editor, personal):
    first, second = user("u-2"), user("u-3")
    # Each signs in for themselves, without any permission on the resource.
    assert authorize(first, provider, personal, "wang") == "succeeded"
    assert authorize(second, provider, personal, "zhao") == "succeeded"
    for name, account in (("u-2", "wang"), ("u-3", "zhao")):
        kept = tokens(app, engine, f"user:{name}")
        assert provider.access[kept["access_token"]]["user"] == account
    assert shown(editor, personal)["grant_count"] == 2
    assert shown(editor, personal)["shared_grant"] is None
    assert state(editor, personal) == ("incomplete", "not_tested")
    assert first.get(f"{OUT}/connections/{personal}").status_code == 403


def test_the_link_of_one_user_in_the_browser_of_another(app, engine, provider, user, personal):
    """Otherwise the account of the second one would be the first one's."""
    url = sign_in(provider, leave(user("u-2"), personal), "zhao")
    assert result(come_back(user("u-3"), url)) == "other_browser"
    # The same with a sign-in of their own under way: that one is not touched.
    other = user("u-3")
    own = sign_in(provider, leave(other, personal), "zhao")
    assert result(come_back(other, url)) == "other_browser"
    assert count(engine, db.connection_grant) == 0
    assert result(come_back(other, own)) == "succeeded"
    assert grant_of(engine, "user:u-2") is None and grant_of(engine, "user:u-3")


def test_two_pages_at_the_same_time(provider, editor, shared):
    first, second = (sign_in(provider, leave(editor, shared)) for _ in range(2))
    assert result(come_back(editor, second)) == "succeeded"
    assert result(come_back(editor, first)) == "succeeded"
    assert not editor.cookies


def test_coming_back_twice(provider, editor, shared):
    url = sign_in(provider, leave(editor, shared))
    assert result(come_back(editor, url)) == "succeeded"
    assert result(come_back(editor, url)) == "other_browser"


def test_coming_back_too_late(provider, editor, shared, monkeypatch, engine):
    url = sign_in(provider, leave(editor, shared))
    now = time.time()
    monkeypatch.setattr(flow.time, "time", lambda: now + flow.LIFETIME + 1)
    assert result(come_back(editor, url)) == "expired"
    assert grant_of(engine) is None


def test_a_state_that_is_not_ours(provider, editor, shared):
    url = sign_in(provider, leave(editor, shared))
    ((given, _),) = [(v, k) for k, v in parse_qsl(urlsplit(url).query) if k == "state"]
    kid, blob = given.split(".")
    for wrong in (None, "", "x", ".", "é", f"{kid}.", f"00000000.{blob}", f"{kid}.{blob[:-6]}AAAAAA"):
        answer = come_back(editor, changed(url, state=wrong))
        assert answer.headers["location"] == f"{STUDIO}/?authorization=invalid_request"
    assert result(come_back(editor, url)) == "succeeded"


def test_the_server_that_answers_is_the_one_asked(provider, editor, shared, engine, caplog):
    for issuer in (None, "https://evil.example.com", ISSUER + "/", ISSUER.upper(), ""):
        url = sign_in(provider, leave(editor, shared))
        assert result(come_back(editor, changed(url, iss=issuer))) == "issuer_mismatch"
        # What it says is of no interest then.
        url = changed(url, iss=issuer, code=None, error="made_up_by_somebody")
        assert result(come_back(editor, url)) in ("issuer_mismatch", "other_browser")
    assert "made_up_by_somebody" not in "".join(
        r.getMessage() for r in caplog.records if r.name == "bkn_connect"
    )
    assert grant_of(engine) is None and not [e for e in provider.seen if e["url"].endswith("/token")]


def test_a_server_that_does_not_name_itself(provider, editor, api):
    provider.options.iss = False
    connection = create(api)
    save(editor, connection)
    url = sign_in(provider, leave(editor, connection))
    assert result(come_back(editor, changed(url, iss="https://evil.example.com"))) == "issuer_mismatch"
    assert authorize(editor, provider, connection) == "succeeded"


def test_a_sign_in_that_is_refused(provider, editor, shared, engine):
    assert authorize(editor, provider, shared, "nobody") == "declined"
    save(editor, shared, scopes=["unknown"])
    assert authorize(editor, provider, shared) == "refused"
    url = sign_in(provider, leave(editor, shared))
    assert result(come_back(editor, changed(url, error="<script>"))) == "refused"
    url = sign_in(provider, leave(editor, shared))
    assert result(come_back(editor, changed(url, error=None))) == "refused"
    assert grant_of(engine) is None


ANSWER = {"access_token": MARK + "at", "token_type": "Bearer"}


@pytest.mark.parametrize(
    ("answer", "expected"),
    [
        ((400, {"error": "invalid_grant"}), "refused"),
        # GitHub's way of saying it.
        ((200, {"error": "bad_verification_code"}), "refused"),
        ((200, {"error": "incorrect_client_credentials"}), "client_rejected"),
        ((401, {"error": "invalid_client"}), "client_rejected"),
        ((401, {}), "client_rejected"),
        ((400, {"error": {"code": MARK}}), "refused"),
        ((503, {}), "unreachable"),
        ((404, {}), "unusable_answer"),
        ((200, {}), "unusable_answer"),
        ((200, {**ANSWER, "token_type": "mac"}), "unusable_answer"),
        ((200, {**ANSWER, "token_type": None}), "unusable_answer"),
        ((200, {**ANSWER, "access_token": MARK + "\n"}), "unusable_answer"),
        ((200, {**ANSWER, "access_token": 1}), "unusable_answer"),
        ((200, ANSWER), "succeeded"),
    ],
)
def test_what_the_token_endpoint_can_answer(provider, editor, shared, engine, answer, expected):
    provider.options.token_answer = answer
    assert authorize(editor, provider, shared) == expected
    assert (grant_of(engine) is not None) == (expected == "succeeded")


def test_the_authorization_server_cannot_be_reached(provider, internet, editor, shared):
    url = sign_in(provider, leave(editor, shared))
    internet.broken["login.example.net"] = httpx.ConnectError("no")
    assert result(come_back(editor, url)) == "unreachable"
    assert state(editor, shared) == ("incomplete", "unauthorized")


def test_a_rejected_client_until_it_is_accepted_again(provider, editor, shared):
    provider.options.token_answer = 401, {"error": "invalid_client"}
    assert authorize(editor, provider, shared) == "client_rejected"
    assert state(editor, shared) == ("invalid", "client_rejected")
    assert shown(editor, shared)["rejected_time"]
    provider.options.token_answer = None
    assert authorize(editor, provider, shared) == "succeeded"
    assert state(editor, shared) == ("incomplete", "not_tested")


@pytest.mark.parametrize(
    ("answer", "scopes", "lasts"),
    [
        ({}, ["tickets", "offline_access"], None),
        ({"expires_in": 3600, "scope": "a a  b"}, ["a", "b"], 3600),
        ({"expires_in": "60", "scope": None}, ["tickets", "offline_access"], 60),
        ({"expires_in": 0}, ["tickets", "offline_access"], None),
        ({"expires_in": 1e400, "scope": ""}, [], None),
        ({"expires_in": 10**30, "id_token": "a.b.c"}, ["tickets", "offline_access"], None),
        ({"id_token": ["x"], "refresh_token": 7}, ["tickets", "offline_access"], None),
    ],
)
def test_what_is_kept_of_an_answer(app, provider, editor, shared, engine, answer, scopes, lasts):
    provider.options.token_answer = 200, {**ANSWER, **answer}
    assert authorize(editor, provider, shared) == "succeeded"
    grant = grant_of(engine)
    assert grants.scopes_of(grant.f_scopes) == scopes and grant.f_account is None
    left = grant.f_expires_at and (grant.f_expires_at - db.utcnow()).total_seconds()
    assert left is None if lasts is None else lasts - 10 < left <= lasts
    assert tokens(app, engine) == {"access_token": MARK + "at"}


def test_signing_in_again(app, provider, editor, shared, engine):
    authorize(editor, provider, shared)
    before = grant_of(engine)
    with engine.begin() as c:
        ended = {"f_status": "invalid", "f_reason": "expired", "f_needed_scopes": json.dumps(["admin"])}
        c.execute(update(db.connection_grant).values(ended))
    assert state(editor, shared) == ("invalid", "grant_expired")
    provider.options.server_scopes.append("admin")
    departure = leave(editor, shared)
    # What was missing the last time is asked for as well.
    asked = parse_qs(urlsplit(departure.json()["authorization_url"]).query)["scope"]
    assert asked == ["tickets offline_access admin"]
    assert result(come_back(editor, sign_in(provider, departure))) == "succeeded"
    after = grant_of(engine)
    assert after.f_grant_id == before.f_grant_id and after.f_generation > before.f_generation
    assert (after.f_status, after.f_reason, after.f_needed_scopes) == ("active", None, None)


def test_missing_scopes_are_a_state(provider, editor, shared, engine):
    authorize(editor, provider, shared)
    with engine.begin() as c:
        c.execute(update(db.connection_grant).values(f_needed_scopes='["admin"]'))
    assert state(editor, shared) == ("invalid", "scope_insufficient")
    with engine.begin() as c:
        c.execute(update(db.connection_grant).values(f_needed_scopes=None))
        c.execute(update(db.connection_env).values(f_tested_at=db.utcnow(), f_test_error="forbidden"))
    assert state(editor, shared) == ("incomplete", "test_failed")
    with engine.begin() as c:
        c.execute(update(db.connection_env).values(f_test_error=None))
    assert state(editor, shared) == ("ready", None)
    with engine.begin() as c:
        c.execute(update(db.connection_grant).values(f_key_id="00000000"))
    assert state(editor, shared) == ("invalid", "key_missing")


def test_changes_while_the_user_is_away(api, provider, editor, shared, engine):
    url = sign_in(provider, leave(editor, shared))
    save(editor, shared)
    assert result(come_back(editor, url)) == "settings_changed"

    url = sign_in(provider, leave(editor, shared))
    # And at the last moment, while the token is on its way.
    token = provider._token

    def meanwhile(headers, body):
        with engine.begin() as c:
            c.execute(update(db.connection_env).values(f_generation=db.connection_env.c.f_generation + 1))
        return token(headers, body)

    provider._token = meanwhile
    assert result(come_back(editor, url)) == "settings_changed"
    provider._token = token

    url = sign_in(provider, leave(editor, shared))
    api.delete(f"{IN}/references", params={"resource_type": "mcp", "resource_id": "m1"})
    assert result(come_back(editor, url)) == "settings_changed"
    assert count(engine, db.connection_grant) == 0


def test_a_missing_encryption_key(provider, editor, shared, engine):
    url = sign_in(provider, leave(editor, shared))
    with engine.begin() as c:
        c.execute(update(db.connection_env).values(f_key_id="00000000"))
    assert result(come_back(editor, url)) == "key_missing"
    assert refusal(leave(editor, shared))[2]["reason"] == "key_missing"
    assert state(editor, shared) == ("invalid", "key_missing")
    # Entering the secret again is enough.
    save(editor, shared)
    assert authorize(editor, provider, shared) == "succeeded"


def test_after_the_platform_has_moved(environ, api, provider, editor, shared, signed_in, engine):
    """What was authorized goes on; whoever starts now is stopped before they leave."""
    assert authorize(editor, provider, shared) == "succeeded"
    before, moved = grant_of(engine), "https://new.example.com"
    environ |= {"CONNECT_PUBLIC_URL": moved, "CONNECT_STUDIO_URL": moved + "/studio"}
    browser = signed_in()
    browser.base_url = moved
    callback = moved + OUT + "/oauth/callback"
    assert refusal(leave(browser, shared)) == (
        409,
        "OAUTH_UNAVAILABLE",
        {"reason": "callback_changed", "redirect_uri": callback},
    )
    assert not browser.cookies
    found = shown(browser, shared)
    assert (found["oauth"]["redirect_uri"], found["redirect_uri"]) == (CALLBACK, callback)
    assert grant_of(engine) == before and found["grant_count"] == 1
    # The administrator has entered the new address there, and says so here.
    assert save(browser, shared, client_secret=None).status_code == 200
    assert grant_of(engine) == before
    departure = leave(browser, shared)
    answer = come_back(browser, sign_in(provider, departure))
    assert answer.headers["location"] == f"{moved}/studio{PAGE}&authorization=succeeded"


# -- what the browser is given ----------------------------------------------------------------------------


@pytest.mark.parametrize("public", [PUBLIC, "http://192.168.1.5:8080/base"])
def test_the_cookie(environ, signed_in, platform, api, provider, public):
    environ |= {"CONNECT_PUBLIC_URL": public, "CONNECT_STUDIO_URL": public}
    platform.granted["u-1", "mcp", "m1"] = ["view", "modify"]
    browser, connection = signed_in(), create(api)
    save(browser, connection)
    cookie = leave(browser, connection).headers["set-cookie"].split("; ")
    assert re.fullmatch(r"bkn_connect_[0-9a-f]{12}=[0-9A-Za-z_-]{43}", cookie[0])
    path = urlsplit(public).path + OUT + "/oauth/callback"
    expected = {"HttpOnly", "Max-Age=600", f"Path={path}", "SameSite=lax"}
    # Without HTTPS a browser would not keep a secure one.
    assert set(cookie[1:]) == expected | ({"Secure"} if public == PUBLIC else set())


@pytest.mark.parametrize("page", ["/", "/a/b?c=d&e=%2F#f", "/connections/authorize/x"])
def test_pages_to_return_to(provider, editor, shared, page):
    answer = come_back(editor, sign_in(provider, leave(editor, shared, page)))
    location = urlsplit(answer.headers["location"])
    assert location.path == "/studio" + page.partition("?")[0]
    assert location.fragment == ("f" if "#" in page else "")
    assert dict(parse_qsl(location.query))["authorization"] == "succeeded"


@pytest.mark.parametrize(
    "page",
    [
        "",
        "a",
        "//evil.example.com",
        "/\\evil.example.com",
        "/a\\b",
        "https://evil.example.com",
        "/a\nb",
        "/a b",
        "/é",
        "/../api",
        "/a/%2e%2E/../b",
        "/%2e%2e/api",
        "/" + "a" * 1024,
    ],
)
def test_pages_not_to_return_to(editor, shared, page):
    answer = leave(editor, shared, page)
    assert answer.status_code == 400 and "authorization_url" not in answer.json()
    assert answer.json()["details"][0]["field"] == "return_to"


# -- who may ----------------------------------------------------------------------------------------------


def test_who_may_sign_in(api, editor, user, platform, provider, shared, personal):
    platform.granted["u-2", "mcp", "m1"] = ["view"]
    viewer = user("u-2")
    # The account of all is the editors' to choose.
    assert leave(viewer, shared).status_code == 403
    assert leave(viewer, personal).status_code == 200
    (record,) = [r for r in audited(viewer, platform) if r["outcome"] == "denied"]
    assert (record["facts"]["action"], record["target"]["id"]) == ("authorize", shared)

    # As long as nothing is published, only its editors have a use for it.
    draft = create(api, "oauth_personal", resource_id="m2")
    platform.granted["u-1", "mcp", "m2"] = ["view", "modify"]
    platform.granted["u-2", "mcp", "m2"] = ["view"]
    save(editor, draft)
    assert leave(editor, draft).status_code == 200
    assert leave(viewer, draft).status_code == 403
    assert viewer.get(f"{OUT}/me/connections/{draft}").status_code == 403
    api.put(f"{IN}/references", json=reference(draft, "m2"))
    assert leave(viewer, draft).status_code == 200


def test_before_the_client_is_set_up(api, editor):
    connection = create(api)
    status, code, extra = refusal(leave(editor, connection))
    assert (status, code, extra["reason"]) == (409, "OAUTH_UNAVAILABLE", "client_missing")
    assert leave(editor, "0" * 8 + connection[8:]).status_code == 404


def test_tokens_are_not_handed_out_yet(api, editor, provider, shared):
    authorize(editor, provider, shared)
    assert refusal(material(api, shared)) == (501, "NOT_IMPLEMENTED", {})
    assert refusal(material(api, shared, generation=1, status=401))[0] in (409, 501)
    result = {"generation": 2, "error": None}
    assert api.post(f"{IN}/connections/{shared}/test-result", json=result).status_code == 501


# -- the user's own page ----------------------------------------------------------------------------------


def test_what_the_page_for_signing_in_shows(user, provider, editor, personal, shared):
    browser = user("u-2")
    path = f"{OUT}/me/connections/{personal}"
    assert browser.get(path).json() == {
        "id": personal,
        "name": "工单系统",
        "type": "mcp",
        "host": "ticket.example.com",
        "authorization_server": ISSUER,
        "unavailable": None,
        "grant": None,
    }
    authorize(browser, provider, personal, "wang")
    grant = browser.get(path).json()["grant"]
    assert (grant["status"], grant["account"], grant["missing_scopes"]) == ("active", "wang", [])
    assert editor.get(path).json()["grant"] is None
    assert browser.get(f"{OUT}/me/connections/{shared}").status_code == 404


def test_my_authorizations(app, api, engine, user, editor, platform, provider, personal, shared):
    browser, other = user("u-2"), user("u-3")
    for each, account in ((browser, "wang"), (other, "zhao"), (editor, "li")):
        authorize(each, provider, personal, account)
    authorize(editor, provider, shared, "service")
    mine = browser.get(f"{OUT}/me/grants").json()
    (entry,) = mine["entries"]
    assert mine["total"] == 1 and entry["account"] == "wang"
    assert entry["connection"] == {
        "id": personal,
        "name": "工单系统",
        "type": "mcp",
        "address": provider.resource,
    }
    # The shared one is not the editor's own.
    assert [e["account"] for e in editor.get(f"{OUT}/me/grants").json()["entries"]] == ["li"]

    assert other.delete(f"{OUT}/me/grants/{entry['id']}").status_code == 404
    kept = tokens(app, engine, "user:u-2")
    assert kept["access_token"] in provider.access
    assert browser.delete(f"{OUT}/me/grants/{entry['id']}").status_code == 204
    assert browser.get(f"{OUT}/me/grants").json() == {"entries": [], "total": 0}
    # At the authorization server too, and nobody else's.
    assert kept["access_token"] not in provider.access and kept["refresh_token"] not in provider.refresh
    assert len(provider.access) == 3
    assert browser.delete(f"{OUT}/me/grants/{entry['id']}").status_code == 404
    (record,) = [r for r in audited(browser, platform) if r["facts"]["action"] == "revoke"]
    assert record["actor"]["id"] == "u-2" and record["summary"] == "撤销连接“工单系统”的授权"


def test_revoking_for_all(app, engine, editor, user, platform, provider, internet, shared):
    path = f"{OUT}/connections/{shared}/shared-grant"
    assert editor.delete(path).status_code == 204
    authorize(editor, provider, shared)
    platform.granted["u-2", "mcp", "m1"] = ["view"]
    assert user("u-2").delete(path).status_code == 403
    before = grant_of(engine)
    # That the other side cannot be told changes nothing here.
    internet.broken["login.example.net"] = httpx.ConnectError("no")
    assert editor.delete(path).status_code == 204
    assert state(editor, shared) == ("incomplete", "unauthorized")
    assert grant_of(engine) is None and len(provider.access) == 1
    records = [r for r in audited(editor, platform) if r["facts"]["action"] == "revoke"]
    assert [r["outcome"] for r in records] == ["denied", "success"]
    internet.broken.clear()
    authorize(editor, provider, shared)
    # A report about the revoked one cannot be taken for the new one.
    assert grant_of(engine).f_generation > before.f_generation


def test_a_server_without_revocation(editor, provider, api):
    provider.overrides["revocation_endpoint"] = None
    connection = create(api)
    save(editor, connection)
    authorize(editor, provider, connection)
    provider.seen.clear()
    assert editor.delete(f"{OUT}/connections/{connection}/shared-grant").status_code == 204
    assert not provider.seen


def test_the_list_and_the_calling_service_see_the_state(api, editor, provider, personal, user):
    authorize(user("u-2"), provider, personal)
    (entry,) = editor.get(f"{OUT}/connections").json()["entries"]
    assert (entry["auth_type"], entry["reason"], entry["grant_count"]) == ("oauth_personal", "not_tested", 1)
    (entry,) = api.get(f"{IN}/references/states").json()["entries"]
    assert (entry["reason"], entry["grant_count"]) == ("not_tested", 1)
