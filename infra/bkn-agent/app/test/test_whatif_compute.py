# Copyright openbkn.ai
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""A query the platform turns down: all it said for the AI, why in short for people."""

import pytest

from app.core.whatif import compute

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
