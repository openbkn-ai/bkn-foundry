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

from .conftest import ADDRESS, IN, OUT, VALUE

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
    schema = spec["paths"][path][method]["responses"][str(answer.status_code)]
    schema = resolve(schema, spec)["content"]["application/json"]["schema"]
    compare(schema, answer.json(), spec)


def compare(schema, value, spec):
    schema = resolve(schema, spec)
    if value is None:
        assert schema["nullable"] is True
        return
    parts = [resolve(s, spec) for s in schema.get("allOf", [schema])]
    properties = {k: v for part in parts for k, v in part.get("properties", {}).items()}
    if properties:
        required = {k for part in parts for k in part["required"]}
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
