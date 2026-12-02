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
