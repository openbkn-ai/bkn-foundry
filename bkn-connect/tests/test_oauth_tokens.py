# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Handing out OAuth tokens: whose, renewed when, and what happens when that fails."""

import json
from datetime import timedelta

import httpx
import pytest
from sqlalchemy import insert, select, update

from app import crypto, daily, db
from app.oauth import grants, tokens

from .conftest import ADDRESS, IN, OUT, STUDIO, TOKEN, grant_of
from .mock_provider.provider import MARK
from .oauth_steps import authorize, create, refusal, save, shown, state
from .test_internal_api import count, material

pytestmark = pytest.mark.usefixtures("public")

GRANT = db.connection_grant


def as_user(user, prefix=""):
    return {"Authorization": f"Bearer {prefix}{TOKEN}{user}"}


def mcp(provider, answer):
    """The MCP server's answer to a call with what bkn-connect has handed out."""
    assert answer.status_code == 200, answer.text
    headers = {name.lower(): value for name, value in answer.json()["headers"].items()}
    call = {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": "whoami"}}
    return provider.answer("POST", ADDRESS, headers, json.dumps(call).encode())


def whoami(provider, answer):
    found = mcp(provider, answer)
    assert found.status == 200, found
    return json.loads(found.body)["result"]["content"][0]["text"]


def change(engine, **values):
    with engine.begin() as c:
        c.execute(update(GRANT).values(values))


def lasts(engine, seconds):
    change(engine, f_expires_at=db.utcnow() + timedelta(seconds=seconds))


def stored(client, engine, holder="shared"):
    return grants.tokens_of(grant_of(engine, holder), client.app.state.settings.secret_keys)


def required(situation, connection_id):
    page = f"{STUDIO}/connections/authorize/{connection_id}"
    return 409, "AUTHORIZATION_REQUIRED", {"situation": situation, "authorize_url": page}


def invalid(reason):
    return 409, "CREDENTIAL_INVALID", {"reason": reason}


def unreachable(reason="unreachable"):
    return 502, "IDP_UNREACHABLE", {"reason": reason}


# -- whose ------------------------------------------------------------------------------------------------


def test_the_account_of_all(api, engine, editor, provider, platform, shared):
    assert refusal(material(api, shared)) == invalid("unauthorized")
    authorize(editor, provider, shared, "service")
    platform.requests.clear()
    issued = material(api, shared)
    assert whoami(provider, issued) == "service"
    assert issued.headers["cache-control"] == "no-store"
    grant = grant_of(engine)
    assert issued.json()["generation"] == grant.f_generation
    assert issued.json()["expires_at"] == db.time_text(grant.f_expires_at)
    # Nobody has to be known for it.
    assert not platform.requests and provider.refreshes == 0


def test_everybody_calls_with_their_own_account(api, provider, user, personal):
    for name, account in (("u-2", "wang"), ("u-3", "zhao")):
        authorize(user(name), provider, personal, account)
    for name, account in (("u-2", "wang"), ("u-3", "zhao"), ("u-2", "wang")):
        for prefix, more in (("", {}), ("bak_", {}), ("bex_", {"kn_id": "kn-1"})):
            issued = material(api, personal, slot="release", headers=as_user(name, prefix), **more)
            assert whoami(provider, issued) == account


def test_calls_that_come_from_no_user(api, provider, platform, user, personal):
    authorize(user("u-2"), provider, personal)
    app, app_key, gone = as_user("app"), as_user("app", "bak_"), as_user("gone")
    platform.tokens = {
        TOKEN + "app": {"active": True, "sub": "u-2", "client_id": "u-2"},
        f"bak_{TOKEN}app": {"active": True, "sub": "u-2", "account_type": "app"},
        TOKEN + "gone": {"active": False, "sub": "u-2"},
    }
    wrong = [
        {},
        {"X-Account-Id": "u-2"},
        {"Authorization": f"Basic {TOKEN}u-2"},
        {"Authorization": "Bearer "},
    ]
    wrong += [{"Authorization": f"Bearer {start}unknown"} for start in ("", "bak_", "bex_")]
    wrong += [app, app_key, gone]
    for headers in wrong:
        for more in (
            {},
            {"kn_id": "kn-1"},
            {"generation": 1, "status": 401},
            {"generation": 1, "status": 403},
        ):
            answer = material(api, personal, slot="release", headers=headers, **more)
            assert refusal(answer) == (409, "IDENTITY_MISSING", {}), headers
    # Issued for another knowledge network, or used without one.
    for more in ({"kn_id": "kn-2"}, {}):
        answer = material(api, personal, slot="release", headers=as_user("u-2", "bex_"), **more)
        assert refusal(answer)[1] == "IDENTITY_MISSING"
    for accounts in (platform.disabled, platform.deleted):
        accounts.add("u-2")
        for prefix in ("", "bak_", "bex_"):
            answer = material(api, personal, slot="release", headers=as_user("u-2", prefix), kn_id="kn-1")
            assert refusal(answer)[1] == "IDENTITY_MISSING"
        accounts.clear()
    assert material(api, personal, slot="release", headers=as_user("u-2")).status_code == 200


@pytest.mark.parametrize(
    ("path", "prefix"),
    [
        ("/admin/oauth2/introspect", ""),
        ("/api/safe/v1/api-keys/introspect", "bak_"),
        ("/api/safe/v1/execution-grants/introspect", "bex_"),
        ("/api/safe/in/v1/users/contacts", ""),
    ],
)
def test_without_an_answer_about_the_caller_there_is_no_token(
    api, provider, platform, user, personal, path, prefix
):
    authorize(user("u-2"), provider, personal)
    platform.broken[path] = httpx.Response(500, json={"message": TOKEN})
    answer = material(api, personal, slot="release", headers=as_user("u-2", prefix), kn_id="kn-1")
    assert refusal(answer) == (503, "IDENTITY_UNAVAILABLE", {})


def test_who_has_to_sign_in(api, engine, editor, provider, user, personal, shared):
    def ask():
        return refusal(material(api, personal, slot="release", headers=as_user("u-2")))

    assert ask() == required("never", personal)
    authorize(user("u-2"), provider, personal)
    # One user's sign-in is nobody else's.
    other = material(api, personal, slot="release", headers=as_user("u-3"))
    assert refusal(other) == required("never", personal)
    authorize(editor, provider, shared)
    for connection in (personal, shared):
        assert save(editor, connection, client_id="other", void_grants=True).status_code == 200
    assert ask() == required("expired", personal)
    assert refusal(material(api, shared)) == invalid("grant_expired")
    assert provider.refreshes == 0


def test_before_the_client_is_set_up(api, platform):
    for auth_type in ("oauth_shared", "oauth_personal"):
        connection = create(api, auth_type, resource_id=auth_type)
        assert refusal(material(api, connection, resource_id=auth_type)) == invalid("client_missing")


def test_without_an_address_of_studio_there_is_no_link(environ, api, start, engine, personal):
    del environ["CONNECT_STUDIO_URL"]
    api = start(**dict(api.headers))
    _, code, extra = refusal(material(api, personal, slot="release", headers=as_user("u-2")))
    assert (code, extra) == ("AUTHORIZATION_REQUIRED", {"situation": "never", "authorize_url": None})


# -- renewing ---------------------------------------------------------------------------------------------


def test_a_token_is_renewed_before_it_expires(api, engine, editor, provider, shared):
    authorize(editor, provider, shared)
    before, kept = grant_of(engine), stored(api, engine)
    lasts(engine, 70)
    assert whoami(provider, material(api, shared)) == "li" and provider.refreshes == 0
    lasts(engine, 50)
    issued = material(api, shared)
    assert whoami(provider, issued) == "li" and provider.refreshes == 1
    after = grant_of(engine)
    assert issued.json()["generation"] == after.f_generation == before.f_generation + 1
    assert after.f_expires_at > db.utcnow() + timedelta(minutes=50) and after.f_lock_until is None
    # It is the same authorization.
    same = ("f_grant_id", "f_status", "f_account", "f_scopes", "f_authorized_by", "f_authorized_at")
    assert [getattr(after, c) for c in same] == [getattr(before, c) for c in same]
    assert all(stored(api, engine)[name] != kept[name] for name in ("access_token", "refresh_token"))
    lasts(engine, -5)
    assert whoami(provider, material(api, shared)) == "li" and provider.refreshes == 2


def test_a_server_that_gives_no_other_refresh_token(api, engine, editor, provider, shared):
    authorize(editor, provider, shared)
    kept = stored(api, engine)["refresh_token"]
    provider.options.refresh_tokens = False
    for n in (1, 2):
        lasts(engine, -5)
        assert whoami(provider, material(api, shared)) == "li" and provider.refreshes == n
        assert stored(api, engine)["refresh_token"] == kept


def test_tokens_that_last_less_than_a_minute(api, editor, provider, shared):
    provider.options.token_ttl = 5
    authorize(editor, provider, shared)
    assert whoami(provider, material(api, shared)) == "li" and provider.refreshes == 1


def test_a_token_without_a_known_end_is_used_until_it_is_rejected(api, engine, editor, provider, shared):
    provider.options.token_ttl, provider.options.refresh_tokens = None, False
    authorize(editor, provider, shared)
    change(engine, f_authorized_at=db.utcnow() - timedelta(days=400))
    issued = material(api, shared)
    assert whoami(provider, issued) == "li" and issued.json()["expires_at"] is None
    report = {"generation": issued.json()["generation"], "status": 401}
    assert refusal(material(api, shared, **report)) == invalid("grant_expired")
    assert state(editor, shared) == ("invalid", "grant_expired")


def test_without_a_refresh_token_it_ends_with_the_access_token(api, engine, user, provider, personal):
    provider.options.refresh_tokens = False
    authorize(user("u-2"), provider, personal)
    ask = {"slot": "release", "headers": as_user("u-2")}
    lasts(engine, 20)
    assert whoami(provider, material(api, personal, **ask)) == "li"
    lasts(engine, -1)
    assert refusal(material(api, personal, **ask)) == required("expired", personal)
    grant = grant_of(engine, "user:u-2")
    assert (grant.f_status, grant.f_reason, grant.f_secret) == ("invalid", "expired", None)
    (mine,) = user("u-2").get(f"{OUT}/me/grants").json()["entries"]
    assert (mine["status"], mine["reason"]) == ("invalid", "expired")
    assert provider.refreshes == 0


def test_a_rejected_token_is_renewed(api, engine, editor, provider, shared):
    authorize(editor, provider, shared)
    issued = material(api, shared)
    provider.access.clear()
    assert mcp(provider, issued).status == 401
    report = {"generation": issued.json()["generation"], "status": 401}
    again = material(api, shared, **report)
    assert whoami(provider, again) == "li" and provider.refreshes == 1
    # The others that had the old one get the new one, too.
    assert material(api, shared, **report).json() == again.json()
    assert material(api, shared).json() == again.json() and provider.refreshes == 1


def test_a_late_rejection_does_not_end_a_new_authorization(api, engine, user, provider, personal):
    provider.options.refresh_tokens = False
    authorize(user("u-2"), provider, personal, "wang")
    ask = {"slot": "release", "headers": as_user("u-2")}
    old = material(api, personal, **ask).json()["generation"]
    authorize(user("u-2"), provider, personal, "li")
    for status in (401, 403):
        again = material(api, personal, generation=old, status=status, **ask)
        assert whoami(provider, again) == "li"
    assert grant_of(engine, "user:u-2").f_status == "active"


@pytest.mark.parametrize(
    ("answer", "reason"),
    [
        ((400, {"error": "invalid_grant"}), None),
        ((401, {"error": "invalid_grant"}), None),
        ((400, {"error": "interaction_required"}), None),
        # GitHub's way of saying it.
        ((200, {"error": "bad_refresh_token"}), None),
        ((400, {"error": "temporarily_unavailable"}), "refused"),
        ((400, {"error": MARK * 20}), "refused"),
        ((500, {"error": "invalid_grant"}), "unreachable"),
        ((429, {}), "unusable_answer"),
        ((200, {"access_token": MARK, "token_type": "mac"}), "unusable_answer"),
    ],
)
def test_when_an_authorization_ends(api, engine, user, provider, personal, answer, reason):
    """Only when the server says that the refresh token is not accepted."""
    authorize(user("u-2"), provider, personal)
    ask = {"slot": "release", "headers": as_user("u-2")}
    lasts(engine, -5)
    provider.options.token_answer = answer
    refused = refusal(material(api, personal, **ask))
    grant = grant_of(engine, "user:u-2")
    provider.options.token_answer = None
    if reason:
        assert refused == unreachable(reason) and grant.f_status == "active"
        # And the next call does not wait for a lock.
        assert whoami(provider, material(api, personal, **ask)) == "li"
    else:
        assert refused == required("expired", personal)
        assert (grant.f_status, grant.f_reason, grant.f_secret) == ("invalid", "refused", None)
        assert refusal(material(api, personal, **ask)) == refused and provider.refreshes == 0


def test_while_the_authorization_server_is_down(api, engine, editor, provider, internet, shared):
    authorize(editor, provider, shared)
    issued = material(api, shared).json()
    internet.broken["login.example.net"] = httpx.ConnectError(MARK)
    # A token that lasts is not affected.
    assert material(api, shared).json() == issued
    lasts(engine, -5)
    assert refusal(material(api, shared)) == unreachable()
    report = {"generation": issued["generation"], "status": 401}
    assert refusal(material(api, shared, **report)) == unreachable()
    assert state(editor, shared) == ("incomplete", "not_tested")
    internet.broken.clear()
    assert whoami(provider, material(api, shared)) == "li"


def test_a_client_that_is_rejected(api, engine, user, editor, provider, personal):
    authorize(user("u-2"), provider, personal)
    ask = {"slot": "release", "headers": as_user("u-2")}
    lasts(engine, -5)
    provider.options.token_answer = 401, {"error": "invalid_client"}
    # Signing in again would not help the user.
    assert refusal(material(api, personal, **ask)) == invalid("client_rejected")
    assert state(editor, personal) == ("invalid", "client_rejected")
    assert grant_of(engine, "user:u-2").f_status == "active"
    provider.options.token_answer = None
    assert whoami(provider, material(api, personal, **ask)) == "li"
    assert state(editor, personal) == ("incomplete", "not_tested")


def test_scopes_that_a_renewal_changes(api, engine, editor, provider, shared):
    authorize(editor, provider, shared)
    lasts(engine, -5)
    answer = {"access_token": MARK + "at", "token_type": "Bearer", "scope": "tickets"}
    provider.options.token_answer = 200, answer
    assert material(api, shared).status_code == 200
    assert shown(editor, shared)["shared_grant"]["scopes"] == ["tickets"]
    assert grant_of(engine).f_expires_at is None


def test_a_missing_encryption_key(api, keys_dir, start, engine, editor, provider, shared):
    authorize(editor, provider, shared)
    file, before = keys_dir / "secret-keys", grant_of(engine)
    old, new = file.read_text(), crypto.new_key_entry()
    file.write_text(new)
    other = start(**dict(api.headers))
    assert refusal(material(other, shared)) == invalid("key_missing")
    report = {"generation": before.f_generation, "status": 401}
    assert refusal(material(other, shared, **report)) == invalid("key_missing")
    assert grant_of(engine) == before
    # Only the secret of the client cannot be read.
    file.write_text(f"{old},{new}")
    kid, secret = crypto.KeyRing(new).encrypt({"client_secret": "x"}, crypto.env_aad(shared, "prod"))
    with engine.begin() as c:
        c.execute(update(db.connection_env).values(f_key_id=kid, f_secret=secret))
    file.write_text(old)
    lasts(engine, -5)
    assert refusal(material(start(**dict(api.headers)), shared)) == invalid("key_missing")
    assert grant_of(engine).f_lock_until is None and provider.refreshes == 0


def test_when_it_was_last_used(api, engine, editor, provider, shared):
    authorize(editor, provider, shared)
    material(api, shared)
    first = grant_of(engine).f_last_used_at
    assert db.utcnow() - first < timedelta(seconds=10)
    material(api, shared)
    assert grant_of(engine).f_last_used_at == first
    change(engine, f_last_used_at=first - timedelta(minutes=2))
    material(api, shared)
    assert grant_of(engine).f_last_used_at >= first


# -- several at a time ------------------------------------------------------------------------------------


@pytest.fixture
def locked(api, engine, editor, provider, shared, monkeypatch):
    """Another request renews the grant. Returns a function for what that one does while this one
    waits."""
    authorize(editor, provider, shared)
    change(engine, f_expires_at=db.utcnow(), f_lock_until=db.utcnow() + timedelta(seconds=30))

    def meanwhile(**values):
        monkeypatch.setattr(tokens.time, "sleep", lambda _: change(engine, **values))
        answer = material(api, shared)
        assert provider.refreshes == 0
        return answer

    return meanwhile


def test_waiting_for_the_one_who_renews(api, engine, locked, shared):
    grant, keys = grant_of(engine), api.app.state.settings.secret_keys
    aad = crypto.grant_aad(shared, "prod", "shared")
    kid, secret = keys.encrypt({"access_token": MARK + "new", "refresh_token": MARK + "rt"}, aad)
    issued = locked(
        f_generation=grant.f_generation + 1,
        f_key_id=kid,
        f_secret=secret,
        f_lock_until=None,
        # Even if it does not last long.
        f_expires_at=db.utcnow() + timedelta(seconds=5),
    )
    assert issued.json()["headers"] == {"Authorization": f"Bearer {MARK}new"}


def test_waiting_for_one_who_fails(engine, locked):
    assert refusal(locked(f_lock_until=None)) == unreachable()


def test_waiting_for_one_whose_client_is_rejected(engine, locked):
    with engine.begin() as c:
        c.execute(update(db.connection_env).values(f_rejected_at=db.utcnow()))
    assert refusal(locked(f_lock_until=None)) == invalid("client_rejected")


def test_waiting_for_one_whose_authorization_ends(locked):
    ended = {"f_status": "invalid", "f_reason": "refused", "f_secret": None, "f_lock_until": None}
    assert refusal(locked(**ended)) == invalid("grant_expired")


def test_waiting_has_an_end(locked, monkeypatch):
    monkeypatch.setattr(tokens, "WAIT", 0)
    assert refusal(locked(f_last_used_at=db.utcnow())) == unreachable()


def test_a_lock_that_is_not_given_back_ends(api, engine, editor, provider, shared):
    authorize(editor, provider, shared)
    change(engine, f_expires_at=db.utcnow(), f_lock_until=db.utcnow() - timedelta(seconds=1))
    assert whoami(provider, material(api, shared)) == "li" and provider.refreshes == 1


def test_somebody_was_faster(api, engine, editor, provider, shared, monkeypatch):
    """A refresh token that was read before another request used it is not sent."""
    authorize(editor, provider, shared)
    lasts(engine, -5)
    lock = grants.lock

    def late(*args):
        monkeypatch.setattr(grants, "lock", lock)
        assert material(api, shared).status_code == 200
        return lock(*args)

    monkeypatch.setattr(grants, "lock", late)
    assert whoami(provider, material(api, shared)) == "li" and provider.refreshes == 1


def test_changes_while_a_token_is_renewed(api, engine, editor, provider, shared):
    authorize(editor, provider, shared)
    token = provider._token

    def renewing(change):
        def meanwhile(headers, body):
            provider._token = token
            answer = token(headers, body)
            change()
            return answer

        lasts(engine, -5)
        provider._token = meanwhile
        return material(api, shared)

    # Somebody signs in again: that authorization counts.
    assert whoami(provider, renewing(lambda: authorize(editor, provider, shared, "service"))) == "service"
    assert whoami(provider, material(api, shared)) == "service"
    ended = renewing(lambda: save(editor, shared, client_id="other", void_grants=True))
    assert refusal(ended) == invalid("grant_expired")
    save(editor, shared)
    authorize(editor, provider, shared)
    path = f"{OUT}/connections/{shared}/shared-grant"
    assert refusal(renewing(lambda: editor.delete(path))) == invalid("unauthorized")
    assert count(engine, GRANT) == 0


# -- scopes -----------------------------------------------------------------------------------------------


def refused_there(api, provider, connection_id, **ask):
    """A call that the MCP server answers with 403, and what is reported about it."""
    issued = material(api, connection_id, **ask)
    answer = mcp(provider, issued)
    assert answer.status == 403
    challenge = answer.headers["WWW-Authenticate"]
    generation = issued.json()["generation"]
    return material(api, connection_id, generation=generation, status=403, challenge=challenge, **ask)


def test_a_scope_that_is_missing(api, engine, user, editor, provider, personal, shared):
    browser, ask = user("u-2"), {"slot": "release", "headers": as_user("u-2")}
    authorize(browser, provider, personal)
    authorize(editor, provider, shared)
    provider.options.scopes = ["tickets", "admin"]
    provider.options.server_scopes.append("admin")
    assert refusal(refused_there(api, provider, personal, **ask)) == required("scope", personal)
    assert refusal(refused_there(api, provider, shared)) == invalid("scope_insufficient")
    assert state(editor, shared) == ("invalid", "scope_insufficient")
    # One user's token says nothing about the connection.
    assert state(editor, personal) == ("incomplete", "not_tested")
    # It is still good for everything else.
    assert material(api, personal, **ask).status_code == material(api, shared).status_code == 200
    (mine,) = browser.get(f"{OUT}/me/grants").json()["entries"]
    assert (mine["status"], mine["missing_scopes"]) == ("active", ["admin"])

    authorize(browser, provider, personal)
    assert whoami(provider, material(api, personal, **ask)) == "li"
    grant = grant_of(engine, "user:u-2")
    assert "admin" in grants.scopes_of(grant.f_scopes) and grant.f_needed_scopes is None
    # Nothing more can be had by signing in once more.
    provider.options.mcp_answer = (
        403,
        {"WWW-Authenticate": 'Bearer error="insufficient_scope", scope="admin"'},
    )
    assert refusal(refused_there(api, provider, personal, **ask)) == invalid("forbidden")
    assert grant_of(engine, "user:u-2").f_needed_scopes is None


def test_what_is_missing_adds_up(api, engine, editor, provider, shared):
    authorize(editor, provider, shared)
    generation = grant_of(engine).f_generation
    for scope in ("a", "b tickets", "a"):
        challenge = f'Bearer error="insufficient_scope", scope="{scope}"'
        report = {"generation": generation, "status": 403, "challenge": challenge}
        assert refusal(material(api, shared, **report)) == invalid("scope_insufficient")
    assert grants.scopes_of(grant_of(engine).f_needed_scopes) == ["a", "b"]


@pytest.mark.parametrize(
    "challenge",
    [
        "",
        "Bearer",
        'Bearer error="insufficient_scope"',
        'Bearer scope="admin"',
        'Basic realm="x", scope="admin"',
    ],
)
def test_other_refusals_change_nothing(api, engine, editor, provider, shared, challenge):
    authorize(editor, provider, shared)
    before = grant_of(engine)
    report = {"generation": before.f_generation, "status": 403, "challenge": challenge}
    assert refusal(material(api, shared, **report)) == invalid("forbidden")
    assert grant_of(engine) == before and provider.refreshes == 0


# -- tests of the connection ------------------------------------------------------------------------------


def test_results_of_tests(api, engine, editor, user, provider, shared, personal):
    def report(connection_id, generation, error=None):
        body = {"generation": generation, "error": error}
        return api.post(f"{IN}/connections/{connection_id}/test-result", json=body).json()["recorded"]

    authorize(editor, provider, shared)
    authorize(user("u-2"), provider, personal)
    asked = ((shared, {}), (personal, {"slot": "release", "headers": as_user("u-2")}))
    for connection, ask in asked:
        generation = material(api, connection, purpose="test", **ask).json()["generation"]
        assert not report(connection, generation - 1)
        assert state(editor, connection) == ("incomplete", "not_tested")
        assert report(connection, generation, "protocol_error")
        assert state(editor, connection) == ("incomplete", "test_failed")
        assert report(connection, generation) and state(editor, connection) == ("ready", None)
        # Other scopes are another setting.
        save(editor, connection, scopes=["tickets"])
        assert state(editor, connection) == ("incomplete", "not_tested")
        # Once the client is gone, so is what was tested.
        save(editor, connection, client_id="other", void_grants=True)
        assert not report(connection, generation)
    # Not of another connection.
    assert not report(shared, grant_of(engine, "user:u-2").f_generation)


def test_a_result_that_comes_with_another_client(api, engine, editor, provider, shared, monkeypatch):
    authorize(editor, provider, shared)
    generation = grant_of(engine).f_generation
    check = grants.is_current

    def meanwhile(*args):
        found = check(*args)
        save(editor, shared, client_id="other", void_grants=True)
        return found

    monkeypatch.setattr(grants, "is_current", meanwhile)
    body = {"generation": generation, "error": None}
    assert api.post(f"{IN}/connections/{shared}/test-result", json=body).json() == {"recorded": False}
    assert shown(editor, shared)["last_test"] is None


# -- once a day -------------------------------------------------------------------------------------------


def test_users_who_do_not_exist_any_more(engine, app, platform, editor, user, provider, shared, personal):
    peers, notices = app.state.peers, app.state.notices
    for name in ("u-1", "u-2", "u-3"):
        authorize(user(name), provider, personal)
    authorize(editor, provider, shared)
    platform.disabled.add("u-3")
    daily.run(engine, peers, notices)
    assert count(engine, GRANT) == 4
    platform.broken["/api/safe/in/v1/users/contacts"] = httpx.Response(500)
    platform.deleted |= {"u-1", "u-2"}
    with pytest.raises(Exception, match="cannot be checked"):
        daily.run(engine, peers, notices)
    assert count(engine, GRANT) == 4
    platform.broken.clear()
    daily.run(engine, peers, notices)
    # The one for all goes on, though it was u-1 who signed in for it.
    with engine.connect() as c:
        assert sorted(c.scalars(select(GRANT.c.f_holder))) == ["shared", "user:u-3"]


def test_many_users(engine, app, platform):
    def grant(n):
        ids = {"f_grant_id": f"g{n}", "f_connection_id": "c", "f_env": "prod", "f_holder": f"user:u{n}"}
        now = {"f_authorized_by": "u", "f_authorized_at": db.utcnow()}
        return {**ids, **now, "f_status": "active", "f_generation": 1}

    with engine.begin() as c:
        c.execute(insert(GRANT), [grant(n) for n in range(450)])
    platform.deleted = {f"u{n}" for n in range(0, 450, 2)}
    daily.run(engine, app.state.peers, app.state.notices)
    assert count(engine, GRANT) == 225
    assert sum(path.endswith("/contacts") for _, path in platform.requests) == 3


def test_it_runs_with_the_service(monkeypatch, client, caplog):
    done, failures = [], [RuntimeError(MARK)]

    def run(*args):
        if failures:
            raise failures.pop()
        done.append(args)

    monkeypatch.setattr(daily, "run", run)
    monkeypatch.setattr(daily, "FIRST", 0.01)
    monkeypatch.setattr(daily, "AFTER_FAILURE", 0.01)
    monkeypatch.setattr(daily, "DAY", 0.01)
    with client:
        for _ in range(500):
            if len(done) > 1:
                break
            daily.Event().wait(0.01)
    count = len(done)
    platform = client.app.state
    assert count > 1 and done[0] == (platform.engine, platform.peers, platform.notices)
    assert "the daily work failed: RuntimeError" in caplog.text
    daily.Event().wait(0.05)
    assert len(done) == count
