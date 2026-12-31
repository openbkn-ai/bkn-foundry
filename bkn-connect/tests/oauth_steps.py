# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What administrators and users do in a browser, one function for each step."""

from urllib.parse import parse_qs, urlencode, urlsplit

from .conftest import ADDRESS, IN, ISSUER, OUT, PUBLIC, STUDIO
from .mock_provider.provider import MARK

CALLBACK = f"{PUBLIC}{OUT}/oauth/callback"
DOCUMENT = f"{PUBLIC}{OUT}/oauth/client-metadata.json"
PAGE = "/data-connect?connection=c1"
CLIENT = {
    "authorization_server": ISSUER,
    "registration": "manual",
    "client_id": "bkn",
    "client_secret": MARK + "client-secret",
    "scopes": ["tickets", "offline_access"],
}


def create(api, auth_type="oauth_shared", resource_id="m1", slot="draft", address=ADDRESS):
    body = {
        "name": "工单系统",
        "address": address,
        "auth_type": auth_type,
        "resource": {"type": "mcp", "id": resource_id, "slot": slot},
    }
    answer = api.post(f"{IN}/connections", json=body, headers={"Idempotency-Key": f"{resource_id}-{slot}"})
    assert answer.status_code == 201, answer.text
    return answer.json()["id"]


def discover(browser, connection_id, **body):
    return browser.post(f"{OUT}/connections/{connection_id}/oauth/discover", json=body)


def save(browser, connection_id, **changes):
    body = {k: v for k, v in {**CLIENT, **changes}.items() if v is not None}
    return browser.put(f"{OUT}/connections/{connection_id}/oauth/client", json=body)


def leave(browser, connection_id, page=PAGE):
    return browser.post(f"{OUT}/connections/{connection_id}/authorize", json={"return_to": page})


def sign_in(provider, departure, user="li"):
    """At the authorization server. Returns where it sends the browser."""
    assert departure.status_code == 200, departure.text
    url = departure.json()["authorization_url"]
    answer = provider.answer("GET", f"{url}&{urlencode({'user': user})}", {}, b"")
    assert answer.status == 302, answer.body
    return answer.headers["Location"]


def come_back(browser, url):
    return browser.get(url, follow_redirects=False)


def result(answer):
    assert answer.status_code == 303, answer.text
    assert answer.headers["location"].startswith(STUDIO + "/")
    return parse_qs(urlsplit(answer.headers["location"]).query)["authorization"][0]


def authorize(browser, provider, connection_id, user="li", page=PAGE):
    return result(come_back(browser, sign_in(provider, leave(browser, connection_id, page), user)))


def shown(browser, connection_id):
    answer = browser.get(f"{OUT}/connections/{connection_id}")
    assert answer.status_code == 200, answer.text
    return answer.json()


def state(browser, connection_id):
    found = shown(browser, connection_id)
    return found["state"], found["reason"]


def refusal(answer):
    """Status, code and what else the answer says."""
    body = answer.json()
    extra = {k: v for k, v in body.items() if k not in ("error_code", "message", "trace_id", "details")}
    return answer.status_code, body["error_code"], extra
