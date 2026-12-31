# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""docs/api/bkn-connect describes the API that is served."""

from pathlib import Path

import pytest
import yaml

from app.auth_types import AUTH_TYPES
from app.resource_types import RESOURCE_TYPES
from app.routes import internal

from .conftest import ADDRESS, IN, VALUE

DOCS = Path(__file__).parents[2] / "docs/api/bkn-connect"
LIMITS = ("type", "enum", "default", "minLength", "maxLength", "minItems", "maxItems", "additionalProperties")


@pytest.fixture(scope="module")
def documented():
    return yaml.safe_load((DOCS / "internal.yaml").read_text("utf-8"))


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
                        if p["name"].lower() not in ("x-service-id", "x-service-key")
                    },
                    "body": shape(body["schema"], spec) if body else None,
                },
            )


def test_the_requests_are_as_documented(client, documented):
    # The kinds are data, not types: name them for the comparison.
    assert documented["components"]["schemas"]["ResourceType"]["enum"] == list(RESOURCE_TYPES)
    assert documented["components"]["schemas"]["AuthType"]["enum"] == list(AUTH_TYPES)
    for name in ("ResourceType", "AuthType"):
        del documented["components"]["schemas"][name]["enum"]
    assert documented["servers"] == [{"url": internal.PREFIX}]
    assert dict(operations(documented)) == dict(operations(client.app.openapi(), IN))


def test_the_answers_are_as_documented(api, documented):
    def check(path, method, answer):
        schema = documented["paths"][path][method]["responses"][str(answer.status_code)]
        schema = resolve(schema, documented)["content"]["application/json"]["schema"]
        compare(resolve(schema, documented), answer.json())

    def compare(schema, value):
        schema = resolve(schema, documented)
        parts = [resolve(s, documented) for s in schema.get("allOf", [schema])]
        properties = {k: v for part in parts for k, v in part.get("properties", {}).items()}
        if properties:
            required = {k for part in parts for k in part["required"]}
            assert required <= value.keys() <= properties.keys()
            for key in value:
                compare(properties[key], value[key])
        for entry in value if "items" in schema else ():
            compare(schema["items"], entry)
        assert value in schema.get("enum", [value])

    resource = {"type": "mcp", "id": "m1", "slot": "draft"}
    new = {"name": "n", "address": ADDRESS, "auth_type": "static", "resource": resource}
    new["static_items"] = [{"in": "header", "name": "Authorization", "value": VALUE}]
    answers = [
        ("/connections", "post", api.post(f"{IN}/connections", json=new, headers={"Idempotency-Key": "k"}))
        for _ in range(2)
    ]
    connection_id = answers[0][2].json()["id"]
    one = "/connections/{connection_id}"
    reference = {"connection_id": connection_id, "resource_type": "mcp", "resource_id": "m1", "slot": "x"}
    call = {"target": ADDRESS, "resource": resource}
    refused = {**call, "generation": 1, "status": 401}
    lost = {**reference, "connection_id": "0" * 8 + connection_id[8:], "slot": "draft"}
    for path, method, body in (
        ("/connections", "post", {}),
        (one, "patch", {"name": "new"}),
        (f"{one}/material", "post", call),
        (f"{one}/material", "post", {**call, "target": ""}),
        (f"{one}/test-result", "post", {"generation": 1, "error": None}),
        (f"{one}/invalidate", "post", refused),
        ("/references/states", "get", None),
        ("/references/reconcile", "post", {"references": [lost]}),
        ("/references", "put", reference),
        ("/references", "put", lost),
    ):
        url = IN + path.replace("{connection_id}", connection_id)
        answers.append((path, method, api.request(method, url, json=body)))
    for path, method, answer in answers:
        check(path, method, answer)
    assert [a.status_code for _, _, a in answers] == [
        201,
        200,
        400,
        200,
        200,
        403,
        200,
        409,
        200,
        200,
        400,
        404,
    ]
