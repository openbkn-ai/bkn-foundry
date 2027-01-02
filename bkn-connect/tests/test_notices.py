# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Who is told when a call fails, when not, and when it is over."""

from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from threading import Event

import httpx
import pytest
from sqlalchemy import select, update

from app import crypto, daily, db
from app.locale.notices import TITLES
from app.notices import Notices

from .conftest import AS_SERVICE, IN, NOTIFY, OUT, TOKEN, VALUE, grant_of
from .mock_provider.provider import MARK
from .oauth_steps import authorize, come_back, create, leave, result, save, sign_in, state
from .test_internal_api import HEADER, count, material, reference
from .test_internal_api import create as create_fixed
from .test_oauth_tokens import as_user, lasts, refused_there

pytestmark = pytest.mark.usefixtures("public")

NOTICE = db.connection_notice
CONTACTS = "/api/safe/in/v1/users/contacts"
REFUSED = 400, {"error": "invalid_grant"}
UNKNOWN_CLIENT = 401, {"error": "invalid_client"}
REJECTED = {"generation": 1, "status": 401}


def details(connection_id):
    return f"/data-connect?connection={connection_id}"


@pytest.fixture
def published(api, editor):
    """One account for all, used by a published resource. ``u-1`` has set it up, ``u-admin`` made it."""
    connection = create(api, slot="release")
    assert save(editor, connection).status_code == 200
    return connection


@pytest.fixture
def fixed(api, platform):
    """A fixed credential, of a published resource."""
    platform.granted["u-1", "mcp", "m1"] = ["view", "modify"]
    return create_fixed(api, slot="release").json()["id"]


@pytest.fixture
def ask(api):
    """A call by way of the published resource."""

    def ask(connection_id, user="u-2", **more):
        return material(api, connection_id, slot="release", headers=as_user(user), **more)

    return ask


@pytest.fixture
def check(api, engine):
    """The daily work of one replica."""
    platform = api.app.state
    return lambda: daily.run(engine, platform.peers, platform.notices)


# -- the user ---------------------------------------------------------------------------------------------


def test_from_the_first_call_to_the_next_failure(
    api, start, engine, platform, user, provider, personal, ask, notices, later
):
    assert ask(personal).status_code == 409
    assert notices() == [("grant.missing", "u-2", True)]
    (notice,) = platform.notices
    assert notice["link"] == f"/connections/authorize/{personal}"
    assert notice["params"] == {"server_name": "工单系统"} and "工单系统" in notice["title"]

    replicas = [api, start(**AS_SERVICE)]
    with ThreadPoolExecutor(20) as pool:
        calls = [
            pool.submit(material, replicas[n % 2], personal, slot="release", headers=as_user("u-2"))
            for n in range(20)
        ]
        assert {call.result().status_code for call in calls} == {409}
    assert len(notices()) == 1
    later(days=1)
    ask(personal)
    assert notices() == [("grant.missing", "u-2", True)] * 2

    authorize(user("u-2"), provider, personal)
    assert notices() == [("grant.missing", "u-2", False)] * 2
    assert count(engine, NOTICE) == 0
    lasts(engine, -5)
    provider.options.token_answer = REFUSED
    ask(personal)
    ask(personal)
    assert notices()[2:] == [("grant.expired", "u-2", True)]


def test_signed_in_again_and_lost_again_on_the_same_day(engine, user, provider, personal, ask, notices):
    for n in range(1, 3):
        provider.options.token_answer = None
        authorize(user("u-2"), provider, personal)
        assert [is_open for *_, is_open in notices()] == [False] * (n - 1)
        lasts(engine, -5)
        provider.options.token_answer = REFUSED
        ask(personal)
        assert notices()[-1] == ("grant.expired", "u-2", True) and len(notices()) == n


def test_others_are_not_told_and_keep_theirs(user, provider, personal, ask, notices):
    for name in ("u-2", "u-3"):
        ask(personal, name)
    authorize(user("u-2"), provider, personal)
    assert notices() == [("grant.missing", "u-2", False), ("grant.missing", "u-3", True)]


def test_a_user_who_revokes(engine, user, provider, personal, ask, notices):
    authorize(user("u-2"), provider, personal)
    lasts(engine, -5)
    provider.options.token_answer = REFUSED
    ask(personal)
    assert notices() == [("grant.expired", "u-2", True)]
    grant = grant_of(engine, "user:u-2").f_grant_id
    assert user("u-2").delete(f"{OUT}/me/grants/{grant}").status_code == 204
    assert notices() == [("grant.expired", "u-2", False)]


def test_a_missing_scope(api, engine, user, provider, personal, ask, notices):
    authorize(user("u-2"), provider, personal)
    provider.options.scopes = ["tickets", "admin"]
    provider.options.server_scopes.append("admin")
    as_u2 = {"slot": "release", "headers": as_user("u-2")}
    for _ in range(3):
        refused_there(api, provider, personal, **as_u2)
        # The token is renewed every hour: that is not another problem.
        lasts(engine, -5)
    assert notices() == [("grant.insufficient", "u-2", True)]
    authorize(user("u-2"), provider, personal)
    assert notices() == [("grant.insufficient", "u-2", False)]


# -- administrators ---------------------------------------------------------------------------------------


@pytest.mark.parametrize("end", ["signs in", "revokes"])
def test_the_account_of_all_is_lost(engine, platform, editor, provider, published, ask, notices, end):
    authorize(editor, provider, published)
    lasts(engine, -5)
    provider.options.token_answer = REFUSED
    ask(published)
    assert notices() == [("shared_grant.expired", "u-1", True)]
    assert platform.notices[0]["link"] == details(published)
    provider.options.token_answer = None
    if end == "signs in":
        authorize(editor, provider, published)
    else:
        assert editor.delete(f"{OUT}/connections/{published}/shared-grant").status_code == 204
    assert notices() == [("shared_grant.expired", "u-1", False)]
    # Somebody has taken it back on purpose: no news.
    assert ask(published).status_code == (200 if end == "signs in" else 409)
    assert len(notices()) == 1 and count(engine, NOTICE) == 0


def test_the_account_of_all_lacks_a_scope(api, editor, provider, published, notices):
    authorize(editor, provider, published)
    provider.options.scopes = ["tickets", "admin"]
    refused_there(api, provider, published, slot="release")
    assert notices() == [("shared_grant.expired", "u-1", True)]


def test_a_fixed_credential_is_replaced(api, editor, platform, fixed, ask, notices):
    assert ask(fixed, **REJECTED).json()["reason"] == "credential_rejected"
    assert notices() == [("credential.rejected", "u-admin", True)]
    assert platform.notices[0]["link"] == details(fixed)
    new = {"static_items": [{**HEADER, "value": VALUE + "2"}]}
    assert editor.put(f"{OUT}/connections/{fixed}/static-items", json=new).status_code == 200
    assert notices() == [("credential.rejected", "u-admin", False)]

    # Now it is the business of the one who has replaced it.
    ask(fixed, generation=2, status=401)
    assert notices()[1:] == [("credential.rejected", "u-1", True)]
    new = {"static_items": [{**HEADER, "value": VALUE + "3"}]}
    assert api.patch(f"{IN}/connections/{fixed}", json=new).status_code == 200
    assert notices()[1:] == [("credential.rejected", "u-1", False)]


def test_a_fixed_credential_works_again_and_is_rejected_again(api, editor, fixed, ask, notices):
    test = f"{IN}/connections/{fixed}/test-result"
    for n in range(1, 3):
        ask(fixed, **REJECTED)
        since = editor.get(f"{OUT}/connections/{fixed}").json()["rejected_time"]
        ask(fixed, **REJECTED)
        api.post(test, json={"generation": 1, "error": "credential_rejected"})
        ask(fixed, **REJECTED)
        assert editor.get(f"{OUT}/connections/{fixed}").json()["rejected_time"] == since
        assert notices()[n - 1 :] == [("credential.rejected", "u-admin", True)]
        api.post(test, json={"generation": 1, "error": None})
        assert notices() == [("credential.rejected", "u-admin", False)] * n
        assert state(editor, fixed) == ("ready", None)


@pytest.mark.parametrize("end", ["saved again", "accepted again"])
def test_the_client_is_rejected(engine, platform, user, editor, provider, personal, ask, notices, end):
    authorize(user("u-2"), provider, personal)
    for n in range(1, 3):
        lasts(engine, -5)
        provider.options.token_answer = UNKNOWN_CLIENT
        for _ in range(3):
            ask(personal)
        assert notices()[n - 1 :] == [("client.rejected", "u-1", True)]
        assert platform.notices[-1]["link"] == details(personal)
        provider.options.token_answer = None
        if end == "saved again":
            assert save(editor, personal).status_code == 200
        else:
            assert ask(personal).status_code == 200
        assert notices() == [("client.rejected", "u-1", False)] * n


def test_the_client_is_rejected_while_a_user_signs_in(user, provider, personal, notices):
    provider.options.token_answer = UNKNOWN_CLIENT
    assert authorize(user("u-2"), provider, personal) == "client_rejected"
    assert notices() == [("client.rejected", "u-1", True)]
    provider.options.token_answer = None
    assert authorize(user("u-2"), provider, personal) == "succeeded"
    assert notices() == [("client.rejected", "u-1", False)]


def test_the_client_is_rejected_and_somebody_has_not_signed_in(user, provider, personal, ask, notices):
    provider.options.token_answer = UNKNOWN_CLIENT
    authorize(user("u-2"), provider, personal)
    ask(personal, "u-3")
    assert notices() == [("client.rejected", "u-1", True), ("grant.missing", "u-3", True)]


def test_one_problem_is_solved_and_another_is_left(engine, editor, provider, published, ask, notices):
    authorize(editor, provider, published)
    lasts(engine, -5)
    provider.options.token_answer = REFUSED
    ask(published)
    with engine.begin() as c:
        c.execute(update(db.connection_env).values(f_rejected_at=db.utcnow()))
    save(editor, published)
    assert notices() == [("shared_grant.expired", "u-1", True)]


def test_administrators_who_have_left(platform, editor, fixed, ask, notices, later, caplog):
    new = {"static_items": [{**HEADER, "value": VALUE + "2"}]}
    editor.put(f"{OUT}/connections/{fixed}/static-items", json=new)
    platform.disabled.add("u-1")
    ask(fixed, generation=2, status=401)
    assert notices() == [("credential.rejected", "u-admin", True)]

    later(days=1)
    platform.deleted.add("u-admin")
    for _ in range(3):
        ask(fixed, generation=2, status=401)
        assert len(notices()) == 1
    assert caplog.text.count("nobody can be told") == 1


# -- nobody is told ---------------------------------------------------------------------------------------


def test_where_an_administrator_looks_on(api, engine, personal, ask, notices):
    draft = create_fixed(api, key="k2", resource_id="m2").json()["id"]
    assert material(api, draft, resource_id="m2", **REJECTED).status_code == 409
    assert ask(personal, purpose="test").status_code == 409
    # The same connection is used by both versions.
    assert api.put(f"{IN}/references", json=reference(personal, slot="draft")).status_code == 204
    assert material(api, personal, headers=as_user("u-2")).status_code == 409
    assert notices() == [] and count(engine, NOTICE) == 0


def test_an_administrator_signs_in_for_the_first_time(editor, provider, shared, notices):
    provider.options.token_answer = UNKNOWN_CLIENT
    assert authorize(editor, provider, shared) == "client_rejected"
    assert notices() == []


def test_calls_that_no_user_has_made(api, platform, personal, notices):
    platform.tokens[TOKEN + "app"] = {"active": True, "sub": "a-1", "client_id": "a-1"}
    platform.disabled.add("u-9")
    for headers in (None, as_user("app"), as_user("u-9")):
        answer = material(api, personal, slot="release", headers=headers)
        assert answer.json()["error_code"] == "IDENTITY_MISSING"
    assert notices() == []


def test_failures_that_nobody_can_solve_there(
    engine, internet, user, editor, provider, personal, fixed, ask, notices
):
    assert ask(fixed, generation=1, status=403).json()["reason"] == "forbidden"
    authorize(user("u-2"), provider, personal)
    generation = ask(personal).json()["generation"]
    assert ask(personal, generation=generation, status=403).json()["reason"] == "forbidden"
    lasts(engine, -5)
    internet.broken["login.example.net"] = httpx.ConnectError(MARK)
    assert ask(personal).status_code == 502
    assert notices() == []


def test_a_missing_key(api, keys_dir, start, engine, user, provider, personal, fixed, ask, notices):
    authorize(user("u-2"), provider, personal)
    ask(fixed, **REJECTED)
    assert notices() == [("credential.rejected", "u-admin", True)]
    (keys_dir / "secret-keys").write_text(crypto.new_key_entry())
    other = start(**AS_SERVICE)
    for connection in (personal, fixed):
        answer = material(other, connection, slot="release", headers=as_user("u-2"))
        assert answer.json()["reason"] == "key_missing"
    state = other.app.state
    daily.run(engine, state.peers, state.notices)
    # The one there is does not go away with the key.
    assert notices() == [("credential.rejected", "u-admin", True)]


# -- a resource that is gone ------------------------------------------------------------------------------


@pytest.mark.parametrize("how", ["taken offline", "deleted", "not reported any more"])
def test_the_resource_is_gone(api, engine, personal, ask, notices, later, how):
    for name in ("u-2", "u-3"):
        ask(personal, name)
    assert [is_open for *_, is_open in notices()] == [True, True]
    where = {"resource_type": "mcp", "resource_id": "m1"}
    if how == "taken offline":
        assert api.put(f"{IN}/references", json=reference(personal, slot="draft")).status_code == 204
        api.delete(f"{IN}/references", params={**where, "slot": "release"})
    elif how == "deleted":
        api.delete(f"{IN}/references", params=where)
    else:
        later(hours=1)
        answer = api.post(f"{IN}/references/reconcile", json={"references": []}).json()
        assert answer["removed"] == 1
    assert [is_open for *_, is_open in notices()] == [False, False]
    assert count(engine, NOTICE) == 0
    assert count(engine) == (1 if how == "taken offline" else 0)
    # Somebody may still sign in, for the draft; it is not for the users any more.
    assert ask(personal).status_code == 404


# -- bkn-notify and bkn-safe ------------------------------------------------------------------------------


@pytest.mark.parametrize("path", [NOTIFY, CONTACTS])
def test_what_could_not_be_sent(platform, fixed, ask, notices, path):
    platform.broken[path] = httpx.ConnectError(MARK)
    first = ask(fixed, **REJECTED)
    assert first.json()["reason"] == "credential_rejected" and notices() == []
    platform.broken[path] = httpx.Response(503)
    ask(fixed, **REJECTED)
    assert notices() == []
    platform.broken.clear()
    ask(fixed, **REJECTED)
    assert notices() == [("credential.rejected", "u-admin", True)]


def test_errors_without_their_text(fixed, ask, notices, monkeypatch, caplog):
    def fails(*_):
        raise RuntimeError(MARK)

    monkeypatch.setattr(Notices, "_used", fails)
    ask(fixed, **REJECTED)
    assert notices() == [] and "are not up to date: RuntimeError" in caplog.text


def test_what_could_not_be_closed(platform, user, provider, personal, ask, check, notices, later):
    for _ in range(2):
        ask(personal)
        notices()
        later(days=1)
    platform.broken[NOTIFY + "/close"] = httpx.ConnectError(MARK)
    assert authorize(user("u-2"), provider, personal) == "succeeded"
    assert notices() == [("grant.missing", "u-2", True)] * 2
    with pytest.raises(Exception, match="bkn-notify"):
        check()
    platform.broken.clear()
    check()
    assert notices() == [("grant.missing", "u-2", False)] * 2


def test_the_daily_work_leaves_what_is_not_solved(engine, personal, ask, check, notices, later):
    ask(personal)
    notices()
    check()
    assert notices() == [("grant.missing", "u-2", True)]
    later(days=89)
    check()
    assert count(engine, NOTICE) == 1
    later(days=2)
    check()
    assert count(engine, NOTICE) == 0


def test_an_answer_that_got_lost(platform, fixed, ask, notices, monkeypatch):
    """bkn-notify has taken it, but nobody knows."""
    publish = platform.publish

    def lost(**body):
        publish(**body)
        raise httpx.ReadTimeout(MARK)

    monkeypatch.setattr(platform, "publish", lost)
    ask(fixed, **REJECTED)
    notices()
    monkeypatch.undo()
    ask(fixed, **REJECTED)
    assert notices() == [("credential.rejected", "u-admin", True)]


def test_nobody_waits_for_bkn_notify(platform, personal, ask, notices, monkeypatch):
    answered, waiting, publish = Event(), Event(), platform.publish

    def slowly(**body):
        waiting.set()
        assert answered.wait(10), "the call waited"
        return publish(**body)

    monkeypatch.setattr(platform, "publish", slowly)
    for name in ("u-2", "u-2", "u-3"):
        assert ask(personal, name).status_code == 409
    assert waiting.wait(10)
    answered.set()
    assert notices() == [("grant.missing", "u-2", True), ("grant.missing", "u-3", True)]


def test_what_waits_does_not_grow_with_the_calls(api, personal, ask, notices, monkeypatch):
    go, done, tell = Event(), [], Notices._tell

    def slowly(self, *about):
        assert go.wait(10)
        done.append(about)
        tell(self, *about)

    monkeypatch.setattr(Notices, "_tell", slowly)
    for _ in range(10):
        ask(personal)
    go.set()
    notices()
    # The one that was under way, and one for all that came later.
    assert 1 <= len(done) <= 2


def test_without_bkn_notify(environ, api, start, engine, platform, personal, notices, later):
    environ["BKN_NOTIFY_URL"] = ""
    other = start(**AS_SERVICE)
    answer = material(other, personal, slot="release", headers=as_user("u-2"))
    assert answer.json()["error_code"] == "AUTHORIZATION_REQUIRED"
    assert notices() == [] and count(engine, NOTICE) == 0
    # What is left of the time before is not kept for ever.
    material(api, personal, slot="release", headers=as_user("u-2"))
    assert len(notices()) == 1
    later(days=91)
    daily.run(engine, other.app.state.peers, other.app.state.notices)
    assert count(engine, NOTICE) == 0 and len(platform.closed) == 0


# -- solved in the meantime -------------------------------------------------------------------------------


def test_solved_before_it_is_looked_at(api, user, provider, personal, ask, notices, monkeypatch):
    tell = Notices._tell

    def late(self, *about):
        assert authorize(user("u-2"), provider, personal) == "succeeded"
        tell(self, *about)

    monkeypatch.setattr(Notices, "_tell", late)
    ask(personal)
    assert notices() == []


def test_solved_while_it_is_written_down(engine, user, provider, personal, ask, notices, monkeypatch):
    """Whoever signs in at that moment finds nothing to close."""
    write, browser = Notices._is_new, user("u-2")
    departure = leave(browser, personal)

    def late(self, *about):
        assert result(come_back(browser, sign_in(provider, departure))) == "succeeded"
        return write(self, *about)

    monkeypatch.setattr(Notices, "_is_new", late)
    ask(personal)
    assert notices() == [] and count(engine, NOTICE) == 0


def test_closed_while_it_is_sent(engine, platform, user, provider, personal, ask, notices, monkeypatch):
    """It arrives after it was closed."""
    publish, app = platform.publish, user("u-2")

    def late(**body):
        assert authorize(app, provider, personal) == "succeeded"
        app.app.state.notices._worker.submit(lambda: None).result()
        return publish(**body)

    monkeypatch.setattr(platform, "publish", late)
    ask(personal)
    assert notices() == [("grant.missing", "u-2", False)] and count(engine, NOTICE) == 0


# -- what it says -----------------------------------------------------------------------------------------


def test_a_long_name(api, platform, notices):
    name = "系" * 255
    connection = create_fixed(api, slot="release", name=name).json()["id"]
    material(api, connection, slot="release", **REJECTED)
    assert notices() == [("credential.rejected", "u-admin", True)]
    (notice,) = platform.notices
    assert notice["params"] == {"server_name": name} and notice["title"].startswith("“系系系")


def test_every_kind_is_registered():
    listed = (Path(__file__).parents[2] / "docs/api/bkn-notify/kinds.md").read_text("utf-8")
    registered = {line.split("`")[1] for line in listed.splitlines() if line.startswith("| `bkn-connect.")}
    assert registered == {f"bkn-connect.{kind}" for kind in TITLES}


def test_what_is_recorded(engine, fixed, ask, personal, notices):
    ask(personal)
    ask(fixed, **REJECTED)
    notices()
    with engine.connect() as c:
        rows = {r.f_connection_id: r for r in c.execute(select(NOTICE))}
        env = db.connection_env.c
        since = c.scalar(select(env.f_rejected_at).where(env.f_connection_id == fixed))
    today = f"{db.utcnow():%Y-%m-%d}"
    assert rows[personal].f_dedup_key == f"never:{personal}:u-2:{today}"
    assert rows[fixed].f_dedup_key == f"setting:{fixed}:{since:%Y%m%d%H%M%S%f}:{today}"
    assert (rows[personal].f_holder, rows[fixed].f_holder) == ("user:u-2", "shared")
    assert rows[personal].f_published_at and rows[fixed].f_published_at
