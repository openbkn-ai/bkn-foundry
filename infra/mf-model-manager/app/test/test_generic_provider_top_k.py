# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Exercise actual provider methods without loading service bootstrap or SDKs."""
import ast
import asyncio
import json
import re
import time
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import pytest



@pytest.fixture
def provider():
    response = Mock(status=200, headers={})
    response.text = AsyncMock(return_value=json.dumps({
        "choices": [{"message": {"content": "OK"}}],
        "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}}))
    response_cm = AsyncMock()
    response_cm.__aenter__.return_value = response
    session = Mock()
    session.post.return_value = response_cm
    session_cm = AsyncMock()
    session_cm.__aenter__.return_value = session
    env = dict(
        json=json, time=time, asyncio=asyncio, re=re,
        aiohttp=Mock(ClientSession=Mock(return_value=session_cm)),
        base_config=Mock(), StandLogger=Mock(), get_logger=Mock(return_value=None),
        add_llm_model_call_log=AsyncMock(), logics=Mock(), log_redact=Mock(),
        _platform_stream_error=Mock(), _platform_envelope_error=Mock(),
        ModelFactory_ModelController_Model_Error_Error={"code": "ProviderError"},
    )
    path = Path(__file__).parents[1] / "utils/llm_utils.py"
    tree = ast.parse(path.read_text())
    node = next(node for node in tree.body if isinstance(node, ast.ClassDef) and node.name == "OtherClient")
    exec(compile(ast.Module(body=[node], type_ignores=[]), str(path), "exec"), env)
    def client():
        return env["OtherClient"](
            api_url="https://provider.invalid/v1/chat/completions",
            api_model="matrix-local-llm-chat", api_key="synthetic-key", model_id="1",
            temperature=0.7, top_p=0.9, frequency_penalty=0, presence_penalty=0,
            max_tokens=100, top_k=50, tools=[{"type": "function", "function": {"name": "lookup"}}],
            tool_choice="auto")
    return SimpleNamespace(response=response, session=session, client=client)


def assert_request(provider, stream):
    call = provider.session.post.call_args
    assert call.args[0] == "https://provider.invalid/v1/chat/completions"
    assert call.kwargs["headers"]["Authorization"] == "Bearer synthetic-key"
    body = call.kwargs["json"]
    assert body["model"] == "matrix-local-llm-chat"
    assert body["messages"][0]["content"] == "hi"
    assert body["stream"] is stream
    assert body["tools"][0]["function"]["name"] == "lookup"
    assert body["tool_choice"] == "auto"
    assert "top_k" not in body
    assert body["top_p"] == 0.9
    assert body["temperature"] == 0.7
    assert body["max_tokens"] == 100


@pytest.mark.asyncio
async def test_provider_rejecting_top_k_nonstream(provider):
    original_post = provider.session.post.return_value
    def strict_post(*args, **kwargs):
        if "top_k" in kwargs["json"]:
            provider.response.status = 400
            provider.response.text.return_value = json.dumps({
                "error": {"message": "Unknown parameter: top_k. Did you mean top_p?",
                          "type": "invalid_request_error", "param": "top_k", "code": "unknown_parameter"}})
        return original_post
    provider.session.post.side_effect = strict_post
    result = await provider.client().chat_completion(
        [{"role": "user", "content": "hi"}], "user", "test")
    assert result["choices"][0]["message"]["content"] == "OK"
    assert provider.session.post.call_count == 1
    assert_request(provider, False)


@pytest.mark.asyncio
async def test_openai_stream_omits_top_k(provider):
    async def content():
        yield b'data: {"id":"1","choices":[{"delta":{"content":"OK"},"finish_reason":null}]}\n'
        yield b'data: [DONE]\n'
    provider.response.content = content()
    frames = [frame async for frame in provider.client().chat_completion_stream_openai(
        [{"role": "user", "content": "hi"}], "user", True, {}, "test")]
    assert any("OK" in frame for frame in frames)
    assert_request(provider, True)
    assert provider.session.post.call_args.kwargs["json"]["stream_options"] == {"include_usage": True}


@pytest.mark.asyncio
async def test_legacy_stream_omits_top_k(provider):
    async def content():
        yield b'data: {"choices":[{"delta":{"content":"OK"}}]}\n'
        yield b'data: [DONE]\n'
    provider.response.content = content()
    frames = [frame async for frame in provider.client().chat_completion_stream(
        [{"role": "user", "content": "hi"}], "user", False, {})]
    assert frames == ["OK", "--end--"]
    assert_request(provider, True)
