# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""docs/api/bkn-connect describes the API that is served."""

from pathlib import Path

import httpx
import pytest
import yaml

from app.auth_types import AUTH_TYPES
from app.resource_types import RESOURCE_TYPES
from app.routes import internal, public

from . import oauth_steps
from .conftest import ADDRESS, IN, ISSUER, OUT, TOKEN, VALUE, grant_of
from .oauth_steps import CLIENT, PAGE

DOCS = Path(__file__).parents[2] / "docs/api/bkn-connect"
LIMITS = ("type", "enum", "default", "minLength", "maxLength", "minItems", "maxItems", "additionalProperties")


APIS = {"internal": internal.PREFIX, "connections": public.PREFIX}


def documented(name):
    return yaml.safe_load((DOCS / f"{name}.yaml").read_text("utf-8"))


def resolve(node, root):
    while "$ref" in node:
        target = root
        for part in node["$ref"].removeprefix("#/").split("/"):
            target = target[part]
        node = target
    return node


def shape(schema, root):
    """What a caller has to know of a schema, however it is written."""
    schema = resolve(schema, root)
    if "anyOf" in schema:
        (only,) = (s for s in schema["anyOf"] if s.get("type") != "null")
        schema = {**resolve(only, root), **{k: v for k, v in schema.items() if k in LIMITS}}
    found = {k: schema[k] for k in LIMITS if schema.get(k) not in (None, "")}
    if "enum" in found:
        found["enum"] = {value for value in found["enum"] if value is not None}
    if "properties" in schema:
        found["properties"] = {k: shape(v, root) for k, v in schema["properties"].items()}
        found["required"] = set(schema.get("required", ()))
    if "items" in schema:
        found["items"] = shape(schema["items"], root)
    return found


def operations(spec, prefix=""):
    for path, item in spec["paths"].items():
        if not path.startswith(prefix):
            continue
        for method in item.keys() & {"get", "put", "post", "patch", "delete"}:
            operation = item[method]
            parameters = [
                resolve(p, spec) for p in item.get("parameters", []) + operation.get("parameters", [])
            ]
            body = operation.get("requestBody", {}).get("content", {}).get("application/json", {})
            yield (
                (method, path.removeprefix(prefix)),
                {
                    "parameters": {
                        (p["in"], p["name"].lower(), p.get("required", False)): shape(p["schema"], spec)
                        for p in parameters
                        # Documented as the security scheme.
                        if p["name"].lower() not in ("x-service-id", "x-service-key", "authorization")
                    },
                    "body": shape(body["schema"], spec) if body else None,
                },
            )


@pytest.mark.parametrize("name", APIS)
def test_the_requests_are_as_documented(client, name):
    spec = documented(name)
    # The kinds are data, not types: name them for the comparison.
    assert spec["components"]["schemas"]["ResourceType"]["enum"] == list(RESOURCE_TYPES)
    assert spec["components"]["schemas"]["AuthType"]["enum"] == list(AUTH_TYPES)
    for schema in ("ResourceType", "AuthType"):
        del spec["components"]["schemas"][schema]["enum"]
    assert spec["servers"] == [{"url": APIS[name]}]
    assert dict(operations(spec)) == dict(operations(client.app.openapi(), APIS[name]))


def check(spec, path, method, answer):
    """The answer is one that the document describes."""
    found = resolve(spec["paths"][path][method]["responses"][str(answer.status_code)], spec)
    if "content" in found:
        compare(found["content"]["application/json"]["schema"], answer.json(), spec)
    else:
        assert answer.content == b""


def parts_of(schema, spec):
    schema = resolve(schema, spec)
    if "allOf" not in schema:
        return [schema]
    return [part for each in schema["allOf"] for part in parts_of(each, spec)]


def compare(schema, value, spec):
    schema = resolve(schema, spec)
    if value is None:
        assert schema["nullable"] is True
        return
    parts = list(parts_of(schema, spec))
    properties = {k: v for part in parts for k, v in part.get("properties", {}).items()}
    if properties:
        required = {k for part in parts for k in part.get("required", ())}
        assert required <= value.keys() <= properties.keys()
        for key in value:
            compare(properties[key], value[key], spec)
    for entry in value if "items" in schema else ():
        compare(schema["items"], entry, spec)
    assert value in schema.get("enum", [value])


RESOURCE = {"type": "mcp", "id": "m1", "slot": "draft"}
ITEM = {"in": "header", "name": "Authorization", "value": VALUE}
NEW = {"name": "n", "address": ADDRESS, "auth_type": "static", "static_items": [ITEM], "resource": RESOURCE}
ONE = "/connections/{connection_id}"


def test_the_internal_answers_are_as_documented(api):
    spec = documented("internal")

    def create():
        return api.post(f"{IN}/connections", json=NEW, headers={"Idempotency-Key": "k"})

    answers = [("/connections", "post", create()) for _ in range(2)]
    connection_id = answers[0][2].json()["id"]
    reference = {"connection_id": connection_id, "resource_type": "mcp", "resource_id": "m1", "slot": "x"}
    call = {"target": ADDRESS, "resource": RESOURCE}
    refused = {**call, "generation": 1, "status": 401}
    lost = {**reference, "connection_id": "0" * 8 + connection_id[8:], "slot": "draft"}
    for path, method, body in (
        ("/connections", "post", {}),
        (ONE, "patch", {"name": "new"}),
        (f"{ONE}/material", "post", call),
        (f"{ONE}/material", "post", {**call, "target": ""}),
        (f"{ONE}/test-result", "post", {"generation": 1, "error": None}),
        (f"{ONE}/invalidate", "post", refused),
        ("/references/states", "get", None),
        ("/references/reconcile", "post", {"references": [lost]}),
        ("/references", "put", reference),
        ("/references", "put", lost),
    ):
        url = IN + path.replace("{connection_id}", connection_id)
        answers.append((path, method, api.request(method, url, json=body)))
    for answer in answers:
        check(spec, *answer)
    codes = [answer.status_code for _, _, answer in answers]
    assert codes == [201, 200, 400, 200, 200, 403, 200, 409, 200, 200, 400, 404]


def test_the_public_answers_are_as_documented(api, start, signed_in, platform):
    spec, browser = documented("connections"), signed_in()
    created = api.post(f"{IN}/connections", json=NEW, headers={"Idempotency-Key": "k"}).json()["id"]
    api.post(
        f"{IN}/connections/{created}/test-result", json={"generation": 1, "error": "credential_rejected"}
    )
    platform.granted["u-1", "mcp", "m1"] = ["view", "modify"]
    items, lost = {"static_items": [ITEM]}, "0" * 8 + created[8:]
    cases = [
        (client, path, method, connection_id, body)
        for client, connection_id in ((browser, created), (browser, lost), (signed_in("u-2"), created))
        for path, method, body in ((ONE, "get", None), (f"{ONE}/static-items", "put", items))
    ]
    cases += [(browser, "/connections", "get", "", None), (start(), "/connections", "get", "", None)]
    cases += [(browser, f"{ONE}/static-items", "put", created, {})]
    codes = []
    for client, path, method, connection_id, body in cases:
        answer = client.request(method, OUT + path.replace("{connection_id}", connection_id), json=body)
        check(spec, path, method, answer)
        codes.append(answer.status_code)
    assert codes == [200, 200, 404, 404, 403, 403, 200, 401, 400]
    platform.broken["/api/safe/v1/authz/resource-filter"] = httpx.Response(500)
    for path, method, body in ((ONE, "get", None), (f"{ONE}/static-items", "put", items)):
        answer = browser.request(method, OUT + path.replace("{connection_id}", created), json=body)
        check(spec, path, method, answer)
        assert answer.status_code == 503


def test_the_oauth_answers_are_as_documented(api, editor, signed_in, internet, platform):
    """One connection from its setup to its end, and what goes wrong on the way."""
    spec, provider = documented("connections"), internet.provider
    shared = oauth_steps.create(api)
    personal = oauth_steps.create(api, "oauth_personal", "m2", "release")
    platform.granted["u-1", "mcp", "m2"] = ["view", "modify"]
    user, codes = signed_in("u-2"), []
    user.base_url = editor.base_url

    def call(client, path, method, body=None, **ids):
        answer = client.request(method, OUT + path.format(**ids), json=body, follow_redirects=False)
        check(spec, path, method, answer)
        codes.append(answer.status_code)
        return answer

    find, save, leave = f"{ONE}/oauth/discover", f"{ONE}/oauth/client", f"{ONE}/authorize"
    end, mine, grant = f"{ONE}/shared-grant", "/me/connections/{connection_id}", "/me/grants/{grant_id}"
    away = {"return_to": PAGE}
    for connection_id in (shared, personal):
        this = {"connection_id": connection_id}
        call(editor, find, "post", {}, **this)
        call(editor, find, "post", {"authorization_server": ISSUER}, **this)
        call(editor, leave, "post", away, **this)
        call(editor, save, "put", CLIENT, **this)
        call(user, find, "post", {}, **this)
    assert codes == [200, 200, 409, 200, 403] * 2
    codes.clear()

    call(user, mine, "get", connection_id=personal)
    for client, connection_id in ((editor, shared), (user, personal)):
        departure = call(client, leave, "post", away, connection_id=connection_id)
        back = client.get(oauth_steps.sign_in(provider, departure), follow_redirects=False)
        check(spec, "/oauth/callback", "get", back)
        assert oauth_steps.result(back) == "succeeded"
        call(editor, ONE, "get", connection_id=connection_id)
        call(editor, "/connections", "get")
    call(user, mine, "get", connection_id=personal)
    (one,) = call(user, "/me/grants", "get").json()["entries"]
    call(editor, save, "put", {**CLIENT, "client_id": "other"}, connection_id=personal)
    call(user, grant, "delete", grant_id=one["id"])
    call(user, grant, "delete", grant_id=one["id"])
    call(editor, end, "delete", connection_id=shared)
    assert codes == [200] + [200, 200, 200] * 2 + [200, 200, 409, 204, 404, 204]
    codes.clear()

    call(editor, save, "put", {**CLIENT, "registration": "dynamic"}, connection_id=shared)
    provider.options.pkce = False
    call(editor, find, "post", {"authorization_server": ISSUER}, connection_id=shared)
    call(editor, save, "put", CLIENT, connection_id=shared)
    call(editor, "/oauth/client-metadata.json", "get")
    assert codes == [400, 502, 502, 404]
    states = api.get(f"{IN}/references/states")
    check(documented("internal"), "/references/states", "get", states)


def test_the_answers_about_tokens_are_as_documented(api, engine, user, internet, platform, personal):
    spec, me = documented("internal"), {"Authorization": f"Bearer {TOKEN}u-2"}

    def call(action, headers=me, **more):
        body = {"target": ADDRESS, "resource": {**RESOURCE, "slot": "release"}, **more}
        answer = api.post(f"{IN}/connections/{personal}/{action}", json=body, headers=headers)
        check(spec, f"{ONE}/{action}", "post", answer)
        return answer.status_code, answer.json().get("error_code")

    rejected = {"generation": 1, "status": 401}
    for action, more in (("material", {}), ("invalidate", rejected)):
        assert call(action, headers={}, **more) == (409, "IDENTITY_MISSING")
        assert call(action, **more) == (409, "AUTHORIZATION_REQUIRED")
    oauth_steps.authorize(user("u-2"), internet.provider, personal)
    assert call("material") == call("invalidate", **rejected) == (200, None)
    rejected["generation"] = grant_of(engine, "user:u-2").f_generation
    forbidden = {**rejected, "status": 403, "challenge": "Bearer"}
    assert call("invalidate", **forbidden) == (409, "CREDENTIAL_INVALID")
    internet.provider.options.token_answer = 503, {}
    assert call("invalidate", **rejected) == (502, "IDP_UNREACHABLE")
    platform.broken["/admin/oauth2/introspect"] = httpx.Response(500)
    for action, more in (("material", {}), ("invalidate", rejected)):
        assert call(action, **more) == (503, "IDENTITY_UNAVAILABLE")


def test_the_published_client_is_as_documented(environ, public, start):
    environ["CONNECT_CLIENT_METADATA_DOCUMENT"] = "true"
    answer = start().get(f"{OUT}/oauth/client-metadata.json")
    assert answer.status_code == 200
    check(documented("connections"), "/oauth/client-metadata.json", "get", answer)
