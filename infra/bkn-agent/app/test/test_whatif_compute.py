# Copyright openbkn.ai
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""A query the platform turns down: all it said for the AI, why in short for people; what a read
sends to run_cypher."""

import asyncio
import json

import pytest

from app.core.whatif import compute
from app.core.whatif.compute import Caller

CALLER = Caller("u1", "user", "tok")


def _posted(monkeypatch):
    """Fakes the HTTP client run_cypher is called with; returns the bodies it was sent."""
    sent = []

    class Response:
        status = 200

        async def text(self):
            return json.dumps({"columns": [{"name": "n", "type": "integer"}], "entries": [{"n": "1"}]})

        async def __aenter__(self):
            return self

        async def __aexit__(self, *exc):
            return False

    class Client:
        def __init__(self, **kwargs):
            pass

        def post(self, url, params=None, json=None, headers=None):
            sent.append(json)
            return Response()

        async def __aenter__(self):
            return self

        async def __aexit__(self, *exc):
            return False

    monkeypatch.setattr(compute.aiohttp, "ClientSession", Client)
    return sent


def test_a_query_with_parameters_sends_them_and_one_without_is_sent_as_before(monkeypatch):
    sent = _posted(monkeypatch)
    rows, cut = asyncio.run(compute.cypher(CALLER, "kn-1", "MATCH (p) WHERE p.code IN $objects RETURN 1 AS n", {"objects": ["A"]}))
    assert rows == [{"n": 1}] and cut is False
    asyncio.run(compute.cypher(CALLER, "kn-1", "MATCH (p) RETURN 1 AS n"))
    assert sent == [
        {"kn_id": "kn-1", "query": "MATCH (p) WHERE p.code IN $objects RETURN 1 AS n", "parameters": {"objects": ["A"]}},
        {"kn_id": "kn-1", "query": "MATCH (p) RETURN 1 AS n"},
    ]


def test_every_query_is_read_with_the_same_parameters_and_the_time_the_reading_started(monkeypatch):
    seen = []

    async def cypher(caller, kn_id, query, parameters=None):
        seen.append((query, parameters))
        return [{"n": 1}], False

    monkeypatch.setattr(compute, "cypher", cypher)
    monkeypatch.setattr(compute.time, "time", lambda: 1_700_000_000.5)
    queries = {"bom": "MATCH (b) RETURN b.qty AS q", "so": "MATCH (s) RETURN s.id AS id"}
    read = asyncio.run(compute.read_data(CALLER, "kn-1", queries, {"objects": ["A", "B"]}))
    assert sorted(parameters["objects"] for _, parameters in seen) == [["A", "B"], ["A", "B"]]
    assert read["rows"] == {"bom": 1, "so": 1} and read["read_at"] == 1_700_000_000_500
    seen.clear()
    asyncio.run(compute.read_data(CALLER, "kn-1", queries))
    assert [parameters for _, parameters in seen] == [None, None]

UNSUPPORTED = {
    "error_code": "Public.BadRequest",
    "description": "请求参数无效。请检查请求参数后重试。",
    "error_details": {
        "error_code": "BknBackend.Cypher.Unsupported",
        "description": "Cypher 查询使用了本接口不支持的语法。请改写为受支持的只读子集。",
        "error_details": "line 1:37: relationships without a type is not supported",
    },
}


def test_the_ai_gets_all_the_platform_said_and_people_the_inner_reason_in_short():
    text = compute._error_text(400, UNSUPPORTED)
    assert "请求参数无效" in text and "line 1:37" in text
    assert compute._error_reason(400, UNSUPPORTED) == "Cypher 查询使用了本接口不支持的语法"


@pytest.mark.parametrize(
    "body, reason",
    [
        ({"description": "知识网络不存在。"}, "知识网络不存在"),
        ({"message": "upstream timeout"}, "upstream timeout"),
        (None, "HTTP 502"),
    ],
)
def test_the_reason_falls_back_to_what_there_is(body, reason):
    assert compute._error_reason(502, body) == reason


def run_here(code, data, params=None):
    """The sandbox's handler, run here on the event the sandbox gets."""
    scope = {}
    exec(compile(compute.RUNNER, "<runner>", "exec"), scope)
    return scope["handler"]({"code": code, "data": data, "params": params or {}})


def test_the_runner_says_which_columns_the_script_read_that_its_query_does_not_return():
    data = {
        # A row may leave out an empty column: the query still returns it.
        "claims": [{"cid": "c1", "dst": "火电", "dir": "+"}, {"cid": "c2", "dst": "钢铁"}],
        "sources": [{"cid": "c1", "sid": "web:x"}],
        "none": [],
    }
    code = (
        "kept = [r for r in data['claims'] if r.get('itype') == '成本传导' or r.get('dir') == '+']\n"
        "for r in data['claims']:\n"
        "    r['note'] = r['dst']\n"
        "    r.get('note')\n"
        "names = {r['cid']: r.get('sname') for r in data['sources']}\n"
        "rows = [dict(r) for r in data['claims']]\n"
        "result = {'summary': 's', 'headline': {'label': 'x', 'value': len(kept), 'unit': '条'}, "
        "'figures': [], 'factors': {'label': 'x', 'rows': []}, 'rows': rows}\n"
    )
    out = run_here(code, data)
    assert out["absent"] == {"claims": ["itype"], "sources": ["sname"]}
    # The rows behave as they did: kept as plain values in the result.
    assert out["result"]["headline"]["value"] == 1
    assert out["result"]["rows"][0] == {"cid": "c1", "dst": "火电", "dir": "+", "note": "火电"}


def test_a_script_that_reads_only_what_is_there_has_nothing_absent():
    out = run_here("result = {'n': sum(1 for r in data['q'] if r.get('a'))}", {"q": [{"a": 1}, {"a": None}]})
    assert out == {"result": {"n": 1}, "absent": {}}


def test_a_script_error_keeps_the_error_apart_from_the_output_printed_before_it(monkeypatch):
    traceback = "Traceback (most recent call last):\n  File \"script.py\", line 41\nValueError: boom"

    class Response:
        status = 200

        async def text(self):
            return json.dumps({"stdout": "s5 在途最多可少买 0\n", "result": {"error": traceback}})

        async def __aenter__(self):
            return self

        async def __aexit__(self, *exc):
            return False

    class Client:
        def __init__(self, **kwargs):
            pass

        def post(self, url, json=None, headers=None):
            return Response()

        async def __aenter__(self):
            return self

        async def __aexit__(self, *exc):
            return False

    monkeypatch.setattr(compute.aiohttp, "ClientSession", Client)
    monkeypatch.setattr(compute.config, "WHATIF_SANDBOX_URL", "http://sandbox")
    with pytest.raises(compute.SandboxError) as raised:
        asyncio.run(compute.run_script(CALLER, "print(1)", {}, {}))
    # The AI is told all of it; a check quotes the error's own last lines.
    assert raised.value.kind == "script" and raised.value.reason == traceback
    assert "ValueError: boom" in str(raised.value) and "s5 在途最多可少买 0" in str(raised.value)
