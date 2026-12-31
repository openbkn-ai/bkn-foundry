# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Finding the authorization server of a connection and setting up the platform as its client."""

import ssl

import httpx
import pytest
from sqlalchemy import select, update

from app import db
from app.oauth import challenge, setup

from .conftest import ADDRESS, ISSUER, OUT, PUBLIC, audited
from .mock_provider.provider import MARK
from .oauth_steps import (
    CALLBACK,
    CLIENT,
    DOCUMENT,
    authorize,
    create,
    discover,
    refusal,
    save,
    shown,
    state,
)

AT = "https://login.example.net"


@pytest.fixture
def connection(public, api):
    return create(api)


def asked(provider):
    return [entry["url"] for entry in provider.seen]


def failure(answer):
    status, code, extra = refusal(answer)
    assert (status, code) == (502, "DISCOVERY_FAILED")
    return extra["stage"], extra["reason"]


# -- discovery --------------------------------------------------------------------------------------------


def test_an_authorization_server_elsewhere_is_named_first(editor, provider, connection):
    """Another host could be anything, inside the company's network too."""
    found = discover(editor, connection).json()
    assert found == {
        "resource": ADDRESS,
        "authorization_servers": [{"issuer": ISSUER, "same_host": False}],
        "server": None,
        "scopes": ["tickets"],
        "redirect_uri": CALLBACK,
    }
    assert asked(provider) == [
        ADDRESS,
        "https://ticket.example.com/.well-known/oauth-protected-resource/mcp",
    ]
    found = discover(editor, connection, authorization_server=ISSUER).json()
    assert found["server"] == {
        "issuer": ISSUER,
        "other_hosts": [],
        "registrations": ["manual"],
        "scopes_supported": ["tickets", "offline_access"],
    }
    assert found["scopes"] == ["tickets", "offline_access"]
    assert state(editor, connection) == ("incomplete", "client_missing")


def test_one_on_the_same_host_is_read_at_once(editor, provider, connection):
    provider.issuer = "https://ticket.example.com:8443"
    found = discover(editor, connection).json()
    assert found["authorization_servers"] == [{"issuer": provider.issuer, "same_host": True}]
    assert found["server"]["issuer"] == provider.issuer


def test_a_server_that_does_not_say_where_its_metadata_is(editor, provider, connection):
    provider.options.challenge = False
    assert discover(editor, connection).json()["authorization_servers"][0]["issuer"] == ISSUER


@pytest.mark.parametrize(
    "named",
    [
        "https://elsewhere.example.org/metadata",
        "http://ticket.example.com/metadata",
        "https://ticket.example.com:8443/metadata",
        "https://ticket.example.com@elsewhere.example.org/metadata",
        "not an address",
    ],
)
def test_metadata_from_elsewhere_is_ignored(editor, provider, connection, named):
    challenge_with = {"WWW-Authenticate": f'Bearer resource_metadata="{named}", scope="a b"'}
    provider.options.mcp_answer = 401, challenge_with
    found = discover(editor, connection).json()
    assert found["authorization_servers"][0]["issuer"] == ISSUER
    # What the answer to the call asks for goes before what the document lists.
    assert found["scopes"] == ["a", "b"]
    assert all(url.startswith("https://ticket.example.com/") for url in asked(provider))


@pytest.mark.parametrize(
    ("address", "resource", "accepted"),
    [
        (ADDRESS, ADDRESS, True),
        (ADDRESS, ADDRESS + "/", True),
        (ADDRESS + "/", ADDRESS, True),
        (ADDRESS, "https://ticket.example.com", True),
        (ADDRESS, "https://TICKET.example.com:443/", True),
        (ADDRESS, "https://ticket.example.com/mc", False),
        (ADDRESS, ADDRESS + "/tools", False),
        (ADDRESS, "https://example.com/mcp", False),
        (ADDRESS, "http://ticket.example.com/mcp", False),
        (ADDRESS, ADDRESS + "#x", False),
        (ADDRESS, "", False),
    ],
)
def test_the_resource_has_to_cover_the_address(api, editor, internet, address, resource, accepted):
    connection = create(api, address=address)
    document = {"resource": resource, "authorization_servers": [ISSUER]}
    provider = internet.provider
    provider._resource_metadata = lambda: document
    provider.resource = address
    answer = discover(editor, connection)
    if accepted:
        assert answer.json()["resource"] == resource
        return
    assert failure(answer) == ("resource", "resource_mismatch")
    # The administrator knows better: then the token is for the address itself.
    known = discover(editor, connection, authorization_server=ISSUER).json()
    assert (known["resource"], known["scopes"]) == (address, [])
    assert known["server"]["issuer"] == ISSUER


def test_without_metadata_the_administrator_names_the_server(api, editor, provider):
    connection = create(api, address=ADDRESS + "?key=hidden-in-the-address")
    provider.options.challenge = False
    provider._resource_metadata = lambda: []
    assert failure(discover(editor, connection)) == ("resource", "not_found")
    found = discover(editor, connection, authorization_server=ISSUER).json()
    assert (found["resource"], found["authorization_servers"]) == (ADDRESS, [])
    assert save(editor, connection).status_code == 200


@pytest.mark.parametrize(
    ("overrides", "reason"),
    [
        ({"issuer": ISSUER + "/"}, "issuer_mismatch"),
        ({"issuer": "https://other.example.com"}, "issuer_mismatch"),
        ({"code_challenge_methods_supported": None}, "no_pkce"),
        ({"code_challenge_methods_supported": ["plain"]}, "no_pkce"),
        ({"token_endpoint": "http://login.example.net/token"}, "not_https"),
        ({"authorization_endpoint": "javascript:alert(1)"}, "invalid_metadata"),
        ({"authorization_endpoint": None}, "invalid_metadata"),
        ({"token_endpoint": ["https://login.example.net/token"]}, "invalid_metadata"),
        ({"registration_endpoint": "http://login.example.net/register"}, "not_https"),
    ],
)
def test_authorization_servers_that_are_refused(editor, provider, connection, overrides, reason):
    provider.overrides = overrides
    for answer in (discover(editor, connection, authorization_server=ISSUER), save(editor, connection)):
        assert failure(answer) == ("authorization_server", reason)
    assert shown(editor, connection)["oauth"] is None


def test_where_the_metadata_of_an_authorization_server_is_looked_for(editor, provider, connection):
    def places(issuer):
        provider.seen.clear()
        assert failure(discover(editor, connection, authorization_server=issuer))[1] == "not_found"
        return [url for url in asked(provider) if url.startswith(AT)]

    assert places(AT + "/other/b") == [
        AT + "/.well-known/oauth-authorization-server/other/b",
        AT + "/.well-known/openid-configuration/other/b",
        AT + "/other/b/.well-known/openid-configuration",
    ]
    assert places(AT) == [
        AT + "/.well-known/oauth-authorization-server",
        AT + "/.well-known/openid-configuration",
    ]


def test_an_authorization_server_needs_https(editor, provider, connection):
    given = "http://login.example.net/realms/a"
    answer = discover(editor, connection, authorization_server=given)
    assert failure(answer) == ("authorization_server", "not_https")
    assert not [url for url in asked(provider) if "login.example.net" in url]


def test_what_goes_wrong_on_the_way(editor, internet, connection):
    def reasons():
        named = discover(editor, connection, authorization_server=ISSUER)
        return failure(named)

    internet.broken["login.example.net"] = httpx.ConnectError("refused")
    assert reasons() == ("authorization_server", "unreachable")
    problem = httpx.ConnectError("certificate")
    problem.__cause__ = ssl.SSLCertVerificationError()
    internet.broken["login.example.net"] = problem
    assert reasons() == ("authorization_server", "certificate_invalid")
    internet.broken["ticket.example.com"] = httpx.ReadTimeout("slow")
    assert reasons() == ("resource", "unreachable")


def test_internal_addresses_are_not_asked(editor, internet, connection):
    internet.addresses["login.example.net"] = "169.254.169.254"
    answer = discover(editor, connection, authorization_server=ISSUER)
    assert failure(answer) == ("authorization_server", "address_not_allowed")
    internet.addresses["ticket.example.com"] = "127.0.0.1"
    assert failure(discover(editor, connection)) == ("resource", "address_not_allowed")
    assert ISSUER not in "".join(asked(internet.provider))


def test_redirects_are_not_followed(editor, provider, connection):
    provider.options.mcp_answer = 302, {"Location": "http://169.254.169.254/"}
    # The well-known address still answers.
    assert discover(editor, connection).json()["authorization_servers"][0]["issuer"] == ISSUER


@pytest.mark.parametrize(
    ("header", "found"),
    [
        ('Bearer realm="a, b", scope="x y"', {"realm": "a, b", "scope": "x y"}),
        ('Basic realm="Bearer scope=1", bearer Scope=x', {"scope": "x"}),
        ("Negotiate YWJj==, Bearer error=invalid_token", {"error": "invalid_token"}),
        ('Bearer error="a \\"quoted\\" word", Basic realm="b"', {"error": 'a "quoted" word'}),
        ("Bearer", {}),
        ('Bearer scope="not closed', {}),
        ("Basic realm=x", {}),
        ("", {}),
    ],
)
def test_reading_a_challenge(header, found):
    assert challenge.bearer([header]) == found
    assert challenge.bearer(["Digest a=b", header]) == found


# -- the client -------------------------------------------------------------------------------------------


def test_saving_a_client(api, editor, platform, engine, connection):
    before = shown(editor, connection)
    saved = save(editor, connection)
    assert saved.status_code == 200, saved.text
    assert saved.json() == shown(editor, connection)
    assert saved.json()["oauth"] == {
        "authorization_server": ISSUER,
        "registration": "manual",
        "client_id": "bkn",
        "has_secret": True,
        "secret_expire_time": None,
        "scopes": ["tickets", "offline_access"],
        "redirect_uri": CALLBACK,
    }
    assert saved.json()["redirect_uri"] == CALLBACK
    assert saved.json()["update_time"] > before["update_time"]
    assert state(editor, connection) == ("incomplete", "unauthorized")
    (record,) = [r for r in audited(editor, platform) if r["facts"]["action"] == "update_client"]
    assert record["actor"]["id"] == "u-1" and record["summary"] == "修改连接“工单系统”的登录设置"


def stored(engine, connection):
    env = db.connection_env
    with engine.connect() as c:
        return c.execute(select(env).where(env.c.f_connection_id == connection)).one()


def test_what_changes_with_the_client(editor, provider, connection, engine):
    provider.options.clients |= {"second": None}
    save(editor, connection)
    first = stored(engine, connection)
    with engine.begin() as c:
        seen = {"f_tested_at": db.utcnow(), "f_test_error": "forbidden", "f_rejected_at": db.utcnow()}
        c.execute(update(db.connection_env).values(seen))
    assert authorize(editor, provider, connection) == "succeeded"

    # Other scopes, the same client: the secret does not have to be entered again.
    assert save(editor, connection, client_secret=None, scopes=[]).status_code == 200
    second = stored(engine, connection)
    assert second.f_secret == first.f_secret and second.f_generation == first.f_generation + 1
    assert (second.f_tested_at, second.f_test_error, second.f_rejected_at) == (None, None, None)
    assert shown(editor, connection)["grant_count"] == 1

    # Another client: nobody's authorization holds any longer, and that is said before.
    refused = save(editor, connection, client_id="second", client_secret=None)
    assert refusal(refused) == (409, "CONFIRMATION_REQUIRED", {"hosts": [], "grant_count": 1})
    assert stored(engine, connection) == second
    changed = save(editor, connection, client_id="second", client_secret=None, void_grants=True).json()
    assert (changed["oauth"]["client_id"], changed["oauth"]["has_secret"]) == ("second", False)
    assert (changed["state"], changed["reason"], changed["grant_count"]) == ("invalid", "grant_expired", 0)
    assert changed["shared_grant"]["reason"] == "client_changed"
    with engine.connect() as c:
        assert c.execute(select(db.connection_grant.c.f_secret)).scalars().all() == [None]
    assert authorize(editor, provider, connection) == "succeeded"

    # And the same client without its secret.
    provider.options.clients["second"] = MARK + "x"
    save(editor, connection, client_id="second", client_secret=MARK + "x")
    assert shown(editor, connection)["oauth"]["has_secret"] is True
    save(editor, connection, client_id="second", client_secret="")
    assert shown(editor, connection)["oauth"]["has_secret"] is False


def test_endpoints_on_other_hosts_are_confirmed(editor, provider, connection):
    provider.overrides = {
        "token_endpoint": "https://api.example.org/token",
        "revocation_endpoint": "https://ticket.example.com/revoke",
    }
    found = discover(editor, connection, authorization_server=ISSUER).json()
    assert found["server"]["other_hosts"] == ["api.example.org"]
    refused = save(editor, connection, confirmed_hosts=["example.org"])
    assert refusal(refused) == (409, "CONFIRMATION_REQUIRED", {"hosts": ["api.example.org"]})
    assert save(editor, connection, confirmed_hosts=["api.example.org"]).status_code == 200


def test_two_administrators_at_once(editor, connection, engine, monkeypatch):
    def interrupted(*args):
        result = discover_as_usual(*args)
        with engine.begin() as c:
            c.execute(update(db.connection_env).values(f_generation=5))
        return result

    discover_as_usual = setup.discover
    monkeypatch.setattr(setup, "discover", interrupted)
    assert refusal(save(editor, connection)) == (409, "SETTINGS_CHANGED", {})
    assert shown(editor, connection)["oauth"] is None


@pytest.mark.parametrize(
    ("changes", "field", "reason"),
    [
        ({"client_id": None}, "client_id", "missing"),
        ({"registration": "cimd"}, "registration", "not_offered"),
        ({"registration": "dynamic"}, "registration", "not_offered"),
        ({"registration": "other"}, "registration", "literal_error"),
        ({"client_id": "é"}, "client_id", "string_pattern_mismatch"),
        ({"client_secret": MARK + "\n"}, "client_secret", "string_pattern_mismatch"),
        ({"scopes": ["a b"]}, "scopes.0", "string_pattern_mismatch"),
        ({"scopes": None}, "scopes", "missing"),
        ({"authorization_server": "login"}, "authorization_server", "not_an_http_address"),
        ({"secret": MARK}, "secret", "extra_forbidden"),
    ],
)
def test_settings_that_are_refused(editor, connection, changes, field, reason):
    answer = save(editor, connection, **changes)
    assert (answer.status_code, answer.json()["error_code"]) == (400, "INVALID_PARAMETER")
    assert answer.json()["details"] == [{"field": field, "reason": reason}]


def test_setting_up_needs_the_permission(editor, platform, connection, provider):
    platform.granted["u-1", "mcp", "m1"] = ["view"]
    assert discover(editor, connection).status_code == 403
    assert save(editor, connection).status_code == 403
    assert not provider.seen
    (record,) = [r for r in audited(editor, platform) if r["facts"]["action"] == "update_client"]
    assert record["outcome"] == "denied"
    assert discover(editor, "0" * 8 + connection[8:]).status_code == 404


def test_without_public_addresses(environ, api, signed_in, platform):
    environ["CONNECT_PUBLIC_URL"] = PUBLIC
    platform.granted["u-1", "mcp", "m1"] = ["view", "modify"]
    editor, connection = signed_in(), create(api)
    for answer in (discover(editor, connection), save(editor, connection)):
        assert refusal(answer) == (409, "OAUTH_UNAVAILABLE", {"reason": "no_public_url"})
    assert shown(editor, connection)["redirect_uri"] is None


def test_other_ways_to_authenticate_have_no_client(api, editor):
    from .test_internal_api import create as create_static

    connection = create_static(api).json()["id"]
    for answer in (discover(editor, connection), save(editor, connection)):
        assert refusal(answer) == (409, "OAUTH_UNAVAILABLE", {"reason": "not_oauth"})
    # And the other way round.
    connection = create(api, resource_id="m1", slot="release")
    items = {"static_items": [{"in": "header", "name": "X-Key", "value": "v"}]}
    answer = editor.put(f"{OUT}/connections/{connection}/static-items", json=items)
    assert answer.json()["details"] == [{"field": "static_items", "reason": "not_used"}]


# -- the three registrations ------------------------------------------------------------------------------


@pytest.mark.parametrize("secret", [MARK + "client-secret", None])
@pytest.mark.parametrize("methods", [None, ["client_secret_post"], ["none", "client_secret_basic"]])
def test_a_client_that_an_administrator_registered(editor, provider, connection, secret, methods):
    seen = []
    token = provider._token
    provider._token = lambda headers, body: seen.append("authorization" in headers) or token(headers, body)
    provider.options.clients = {"b:k n%": secret}
    provider.options.auth_methods = methods
    assert save(editor, connection, client_id="b:k n%", client_secret=secret).status_code == 200
    assert authorize(editor, provider, connection) == "succeeded"
    assert seen == [secret is not None and methods != ["client_secret_post"]]


def test_the_description_of_the_platform_as_the_client(
    public, environ, start, provider, platform, signed_in, api
):
    path = f"{OUT}/oauth/client-metadata.json"
    assert start().get(path).status_code == 404
    provider.options.registrations = ["cimd"]
    platform.granted["u-1", "mcp", "m1"] = ["view", "modify"]
    connection = create(api)
    editor = signed_in()
    assert discover(editor, connection, authorization_server=ISSUER).json()["server"]["registrations"] == [
        "manual"
    ]

    environ["CONNECT_CLIENT_METADATA_DOCUMENT"] = "true"
    anyone = start()
    assert anyone.get(path).json() == {
        "client_id": DOCUMENT,
        "client_name": "OpenBKN",
        "redirect_uris": [CALLBACK],
        "grant_types": ["authorization_code", "refresh_token"],
        "response_types": ["code"],
        "application_type": "web",
        "token_endpoint_auth_method": "none",
    }
    provider.fetch = lambda url: anyone.get(url.removeprefix(PUBLIC)).json()
    editor = signed_in()
    editor.base_url = PUBLIC
    found = discover(editor, connection, authorization_server=ISSUER).json()
    assert found["server"]["registrations"] == ["manual", "cimd"]
    refused = save(editor, connection, registration="cimd")
    assert refused.json()["details"] == [{"field": "client_id", "reason": "not_used"}]
    saved = save(editor, connection, registration="cimd", client_id=None, client_secret=None).json()
    assert (saved["oauth"]["client_id"], saved["oauth"]["has_secret"]) == (DOCUMENT, False)
    assert authorize(editor, provider, connection) == "succeeded"


def test_registering_automatically(editor, provider, connection):
    provider.options.registrations = ["dynamic"]
    provider.options.secret_ttl = 3600
    dynamic = {"registration": "dynamic", "client_id": None, "client_secret": None}
    first = save(editor, connection, **dynamic).json()["oauth"]
    assert first["client_id"].startswith("registered-") and first["has_secret"]
    assert first["secret_expire_time"] is not None
    assert authorize(editor, provider, connection) == "succeeded"

    # Saved again it stays the same client, unless that is asked for.
    assert save(editor, connection, **dynamic, scopes=["tickets"]).json()["oauth"] == {
        **first,
        "scopes": ["tickets"],
    }
    again = {**dynamic, "register_again": True}
    before = len(provider.options.clients)
    assert refusal(save(editor, connection, **again))[2] == {"hosts": [], "grant_count": 1}
    # Asked first, registered then.
    assert len(provider.options.clients) == before
    second = save(editor, connection, **again, void_grants=True).json()["oauth"]
    assert second["client_id"] != first["client_id"]
    assert authorize(editor, provider, connection) == "succeeded"


def test_registering_a_client_without_a_secret(editor, provider, connection):
    provider.options.registrations = ["dynamic"]
    provider.options.auth_methods = ["none"]
    dynamic = {"registration": "dynamic", "client_id": None, "client_secret": None}
    assert save(editor, connection, **dynamic).json()["oauth"]["has_secret"] is False
    assert authorize(editor, provider, connection) == "succeeded"


def test_a_registration_that_fails(editor, provider, connection):
    provider.options.registrations = ["dynamic"]
    dynamic = {"registration": "dynamic", "client_id": None, "client_secret": None}
    register = provider._register
    provider.overrides["registration_endpoint"] = ISSUER + "/missing"
    assert refusal(save(editor, connection, **dynamic)) == (
        502,
        "REGISTRATION_FAILED",
        {"reason": "refused", "error": None},
    )
    provider.overrides.clear()

    def refuse(headers, body):
        answer = register(headers, body)
        answer.status = 400
        answer.body = b'{"error": "invalid_redirect_uri", "error_description": "<script>"}'
        return answer

    provider._register = refuse
    assert refusal(save(editor, connection, **dynamic))[2] == {
        "reason": "refused",
        "error": "invalid_redirect_uri",
    }
    assert shown(editor, connection)["oauth"] is None


def test_a_client_is_not_in_representations():
    wish = setup.Wish(**CLIENT, confirmed_hosts=(), void_grants=False, register_again=False)
    assert MARK not in repr(wish)
