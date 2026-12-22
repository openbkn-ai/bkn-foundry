# Copyright openbkn.ai
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Resolve actual LLM cache paths without contacting a provider."""
import ast
import asyncio
import json
import time
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import pytest
from starlette.responses import JSONResponse


@pytest.mark.parametrize("identity", ["default", "name", "id"])
@pytest.mark.parametrize("cached", [None, "invalid", "valid"])
def test_lookup_cache_ttl_and_hit_behavior(identity, cached):
    row = dict(f_model_id="id-A", f_model_series="openai", f_max_model_len=8, f_quota=False)
    cache = SimpleNamespace(get_str=AsyncMock(return_value=None if cached is None else
                            json.dumps([row]) if cached == "valid" else "invalid"), set_str=AsyncMock())
    dao = Mock()
    dao.get_data_from_default_model.return_value = [row]
    dao.get_data_from_model_list_by_name_id.return_value = [row]
    namespace = dict(JSONResponse=JSONResponse, redis_util=cache, llm_model_dao=dao, time=time, json=json, StandLogger=Mock(),
                     permission_manager=SimpleNamespace(check_single_permission=AsyncMock(return_value=False)),
                     NotPermissionError={}, envelope_error_response=lambda body, code: JSONResponse(body, code))
    source = Path(__file__).parents[1] / "controller/llm_controller.py"
    nodes = [node for node in ast.parse(source.read_text()).body
             if isinstance(node, ast.AsyncFunctionDef) and node.name in {"_used_model_openai", "resolve_model_data"}]
    exec(compile(ast.Module(body=nodes, type_ignores=[]), str(source), "exec"), namespace)
    request = dict(model="A" if identity == "name" else "", model_id="id-A" if identity == "id" else "")
    response = asyncio.run(namespace["_used_model_openai"](request, "user", "en-US", "test", private=False))
    assert response.status_code == 403  # Stop before provider execution.
    key = "dip:model-api:llm:" + {"default": "default_model_3ed523", "name": "A", "id": "id-A"}[identity] + ":list"
    cache.get_str.assert_awaited_once_with(key)
    if cached == "valid":
        assert not dao.mock_calls
        cache.set_str.assert_not_awaited()
    else:
        cache.set_str.assert_awaited_once_with(key=key, value=json.dumps([row]),
                                              expire=60 if identity == "default" else 86400)
        if identity == "default":
            dao.get_data_from_default_model.assert_called_once_with()
        else:
            dao.get_data_from_model_list_by_name_id.assert_called_once_with(request["model"], request["model_id"])


def test_model_capacity_reuses_actual_resolution_and_only_returns_capacity():
    row = dict(f_model_id="id-A", f_model_name="configured-model", f_max_model_len=128,
               f_model_config={"api_key": "private"})
    lookup = AsyncMock(return_value=row)
    namespace = dict(resolve_model_data=lookup, JSONResponse=JSONResponse)
    source = Path(__file__).parents[1] / "controller/llm_controller.py"
    nodes = [node for node in ast.parse(source.read_text()).body
             if isinstance(node, ast.AsyncFunctionDef) and node.name == "model_capacity"]
    exec(compile(ast.Module(body=nodes, type_ignores=[]), str(source), "exec"), namespace)
    result = asyncio.run(namespace["model_capacity"](""))
    lookup.assert_awaited_once_with("", "")
    assert result == {"model_id": "id-A", "model_name": "configured-model", "context_tokens": 128000}
