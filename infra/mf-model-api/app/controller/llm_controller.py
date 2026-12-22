from fastapi.responses import JSONResponse
from app.logs.stand_log import StandLogger
from app.mydb.ConnectUtil import redis_util, get_redis_util
from app.utils import llm_utils
from app.utils.llm_utils import openai_series_stream, OpenAIClientRequest
from app.utils.permission_manager import permission_manager
from app.utils.param_verify_utils import *
from app.utils.reshape_utils import *
from app.utils import log_redact, openai_error
from sse_starlette import EventSourceResponse
from app.controller.model_audit_controller import (
    MODEL_REQUEST_HEADER,
    begin_model_metering_request,
    model_metering_request,
    persist_model_request_receipt,
)
import json
import time


def openai_error_response(error_body, status, headers=None):
    """Return an OpenAI-compatible {"error": {...}} response.

    llm_utils carries an upstream status in a private key when available. Pop
    that key before serialization so implementation metadata cannot leak.
    """
    resolved = openai_error.pop_http_status(error_body, status)
    retry_after = openai_error.pop_retry_after(error_body)
    resp_headers = dict(headers or {})
    if retry_after is not None:
        resp_headers["Retry-After"] = str(retry_after)
    return JSONResponse(status_code=resolved, content=error_body,
                        headers=resp_headers or None)


def envelope_error_response(envelope, status, headers=None):
    """Convert an internal parameter, permission, or quota envelope to OpenAI format."""
    return openai_error_response(
        openai_error.from_envelope(envelope, status), status, headers)


def _parse_cached_quota(value):
    quota_rows = json.loads(value)
    if quota_rows == []:
        return quota_rows
    if not isinstance(quota_rows, list) or len(quota_rows) != 1 or not isinstance(quota_rows[0], dict):
        raise ValueError("Invalid quota cache structure")
    input_tokens = quota_rows[0].get("remaining_input_tokens")
    output_tokens = quota_rows[0].get("remaining_output_tokens")
    if type(input_tokens) is not int or (type(output_tokens) is not int and output_tokens is not True):
        raise ValueError("Invalid remaining token values")
    return quota_rows


async def used_model_openai(request, user_id, language, func_module, trace_headers=None, role=None, private=True):
    # Only trusted internal model calls opt into task-level metering correlation.
    correlation = begin_model_metering_request(trace_headers) if private else None
    if correlation is None:
        return await _used_model_openai(request, user_id, language, func_module, trace_headers, role, private)
    StandLogger.info_log(json.dumps({
        "event": "model_request_started",
        "request_id": correlation.request_id,
        "client_request_id": correlation.client_request_id,
        "agent_task_id": correlation.agent_task_id,
    }))
    account_type = (trace_headers or {}).get("x-account-type", "")
    token = model_metering_request.set(correlation)
    try:
        response = await _used_model_openai(request, user_id, language, func_module, trace_headers, role, private)
    except BaseException:
        await persist_model_request_receipt(correlation, user_id, account_type, False)
        raise
    finally:
        model_metering_request.reset(token)
    response.headers[MODEL_REQUEST_HEADER] = correlation.request_id
    if isinstance(response, EventSourceResponse):
        # The async iterator can start after this handler returns.
        original = response.body_iterator

        async def correlated_stream():
            stream_token = model_metering_request.set(correlation)
            completed = False
            try:
                async for chunk in original:
                    yield chunk
                completed = True
            finally:
                model_metering_request.reset(stream_token)
                await persist_model_request_receipt(correlation, user_id, account_type, completed)

        response.body_iterator = correlated_stream()
    else:
        await persist_model_request_receipt(correlation, user_id, account_type, True)
    return response


async def resolve_model_data(model_name, model_id):
    """Resolve the same cached configuration used for actual model calls."""
    is_default = False
    if not model_name and not model_id:
        model_name = "default_model_3ed523"
        is_default = True
    if model_name:
        cache_key = f"dip:model-api:llm:{model_name}:list"
    else:
        cache_key = f"dip:model-api:llm:{model_id}:list"
    try:
        # Lazily initialize the Redis client.
        global redis_util
        if redis_util is None:
            redis_util = await get_redis_util()
        t1 = time.time()
        res = await redis_util.get_str(cache_key)
        t2 = time.time()
        StandLogger.info_log(f"从redis中获取llm配置耗时：{t2 - t1}s")
        if res is not None and isinstance(res, (str, bytes)):
            try:
                # Parse cached JSON without executing arbitrary expressions.
                if isinstance(res, bytes):
                    res = res.decode('utf-8')
                model_info = json.loads(res)
            except (json.JSONDecodeError, ValueError) as e:
                StandLogger.warn(f"解析缓存数据失败: {str(e)}, key={cache_key}, value={res[:100]}...")
                # Fall back to the database when cached data is invalid.
                if not is_default:
                    model_info = llm_model_dao.get_data_from_model_list_by_name_id(model_name, model_id)
                else:
                    model_info = llm_model_dao.get_data_from_default_model()
                if len(model_info) == 0:
                    if not is_default:
                        return envelope_error_response(ModelFactory_ExternalSmallModel_Used_NameNotExist, 404)
                    else:
                        return envelope_error_response(ModelFactory_DedaultModel_NotExist, 400)
                # Refresh the cache with valid JSON.
                await redis_util.set_str(key=cache_key, value=json.dumps(model_info), expire=60 if is_default else 3600 * 24)
        else:
            # Query the database when the cache is missing or has an unexpected type.
            if not is_default:
                model_info = llm_model_dao.get_data_from_model_list_by_name_id(model_name, model_id)
            else:
                model_info = llm_model_dao.get_data_from_default_model()
            if len(model_info) == 0:
                if not is_default:
                    return envelope_error_response(ModelFactory_ExternalSmallModel_Used_NameNotExist, 404)
                else:
                    return envelope_error_response(ModelFactory_DedaultModel_NotExist, 400)
            # Cache the database result as JSON.
            await redis_util.set_str(key=cache_key, value=json.dumps(model_info), expire=60 if is_default else 3600 * 24)
    except Exception as e:
        StandLogger.error(e.args)
        error_dict = DataBaseError.copy()
        error_dict["detail"] = str(e)
        return envelope_error_response(error_dict, 500)
    return model_info[0]


async def model_capacity(model_name: str):
    model_data = await resolve_model_data(model_name, "")
    if isinstance(model_data, JSONResponse):
        return model_data
    # The model catalog stores lengths in thousands of tokens. Export only
    # the execution identity and capacity, never the provider configuration.
    try:
        capacity = int(model_data["f_max_model_len"]) * 1000
        if capacity <= 0 or not model_data["f_model_name"] or not model_data["f_model_id"]:
            raise ValueError("invalid model capacity")
    except (TypeError, ValueError, KeyError):
        return envelope_error_response(DataBaseError, 500)
    return {"model_id": str(model_data["f_model_id"]), "model_name": model_data["f_model_name"],
            "context_tokens": capacity}


async def _used_model_openai(request, user_id, language, func_module, trace_headers=None, role=None, private=True):
    # The caller's own choice for this call, on either face: whether the model thinks it through.
    thinking_mode = ""
    if trace_headers:
        candidate = str(trace_headers.get("x-bkn-model-thinking-mode", "")).strip().lower()
        if candidate in {"enabled", "disabled"}:
            thinking_mode = candidate
    if "stream" not in request.keys():
        stream = True
    else:
        stream = request["stream"]
        if not isinstance(stream, bool):
            error_dict = ModelFactory_Router_ParamError_TypeError_Error.copy()
            error_dict["detail"] = "stream " + error_dict["detail"]
            StandLogger.error(error_dict["detail"])
            return envelope_error_response(error_dict, 400)

    model_data = await resolve_model_data(request["model"], request["model_id"])
    if isinstance(model_data, JSONResponse):
        return model_data
    model_series = model_data["f_model_series"]
    context_size = model_data["f_max_model_len"]
    model_id = model_data["f_model_id"]
    quota = model_data["f_quota"]
    # Object-level authorization on the execute face, mirroring small_model
    # (small_model_controller.py). Only the public route enforces (private=False);
    # the S2S private route skips, by the same convention. resource_type is
    # large_model so a caller must hold large_model:execute on this model.
    if not private:
        permission = await permission_manager.check_single_permission(
            user_id=user_id, resource_id=model_id, operations="execute",
            resource_type="large_model", role=role)
        if not permission:
            return envelope_error_response(NotPermissionError, 403)
    if quota:
        # Version the key so older replicas can keep using their cache during an upgrade.
        quota_cache_key = f"{user_id}:dip:model-api:llm-quota:v2:{model_id}"
        cached_quota = await redis_util.get_str(quota_cache_key)
        model_quota_info = None
        if cached_quota is not None:
            try:
                model_quota_info = _parse_cached_quota(cached_quota)
            except (TypeError, ValueError, RecursionError):
                StandLogger.warn(f"Invalid LLM quota cache entry, key={quota_cache_key}")
        if model_quota_info is None:
            quota_rows = llm_model_dao.get_quota_by_user_and_model(user_id, model_id)
            model_quota_info = []
            if quota_rows:
                quota_row = quota_rows[0]
                output_tokens = quota_row["remaining_output_tokens"]
                # SQL SUM can return Decimal for integral usage. Keep the shared-quota marker.
                model_quota_info.append({
                    "remaining_input_tokens": int(quota_row["remaining_input_tokens"]),
                    "remaining_output_tokens": True if output_tokens is True else int(output_tokens),
                })
            await redis_util.set_str(key=quota_cache_key, value=json.dumps(model_quota_info), expire=300)
        if len(model_quota_info) == 0 or model_quota_info[0]["remaining_input_tokens"] <= 0 or model_quota_info[0][
            "remaining_output_tokens"] <= 0:
            error_dict = ModelQuotaControllerUserModelConfigNoLeftSpaceError.copy()
            return envelope_error_response(error_dict, 400)

    if request["max_tokens"] > context_size * 1000:
        error_dict = ModelFactory_Router_ParamError_FormatError_Error.copy()
        error_dict["detail"] = f"max_tokens_limit: {context_size}k"
        return envelope_error_response(error_dict, 400)
    messages = request["messages"]
    message = messages[len(messages) - 1]["content"]
    history_dia = []
    for i in range(0, len(messages)):
        if messages[i]["tool_calls"] is None:
            messages[i].pop("tool_calls")
        if messages[i]["tool_call_id"] is None:
            messages[i].pop("tool_call_id")
        # OpenAI permits null content for assistant messages with tool_calls.
        # Normalize it because downstream concatenation and metering require strings.
        if messages[i]["content"] is None:
            messages[i]["content"] = ""
        tmp_item = {
            "role": messages[i]["role"],
            "message": messages[i]["content"]
        }
        if tmp_item["role"] == "assistant":
            tmp_item["role"] = "ai"
        elif tmp_item["role"] in ["user", "system"]:
            tmp_item["role"] = "human"
        history_dia.append(tmp_item)

    if model_series == "openai":
        _, mess_str = llm_utils.prompt(message + "", "", "", history_dia.copy())
        config = json.loads(model_data["f_model_config"].replace("'", '"'))
        try:
            openai_client = OpenAIClientRequest(
                api_url=config['api_url'],
                api_model=config['api_model'],
                api_key=config.get("api_key", ""),
                model_id=model_data["f_model_id"],
                temperature=request["temperature"],
                top_p=request["top_p"],
                frequency_penalty=request["frequency_penalty"],
                presence_penalty=request["presence_penalty"],
                max_tokens=request["max_tokens"],
                top_k=request["top_k"],
                response_format=request["response_format"],
                stop=request["stop"],
                tools=request.get("tools", None),
                tool_choice=request.get("tool_choice", None),
            )
            if stream:
                return EventSourceResponse(
                    openai_client.chat_completion_stream_openai(messages, user_id, True, func_module, request["cache"]),
                    ping=3600)
            else:
                res = await openai_client.chat_completion(messages, user_id, func_module, request["cache"])
                if openai_error.is_error(res):
                    return openai_error_response(res, 502)
                else:
                    return JSONResponse(status_code=200, content=res)
        except Exception as e:
            StandLogger.error(e.args)
            return envelope_error_response(
                ModelFactory_ModelController_Model_ConnectError_Error, 502)
    elif model_series.lower() == "claude":
        config = json.loads(model_data["f_model_config"].replace("'", '"'))
        from app.utils.llm_utils import ClaudeClient
        try:
            claude_client = ClaudeClient(
                api_url=config['api_url'],
                api_model=config['api_model'],
                api_key=config['api_key'],
                model_id=model_data["f_model_id"],
                temperature=request["temperature"],
                top_p=request["top_p"],
                frequency_penalty=request["frequency_penalty"],
                presence_penalty=request["presence_penalty"],
                max_tokens=request["max_tokens"],
                top_k=request["top_k"],
                system=request.get("system", []),
                tools=request.get("tools", None),
                tool_choice=request.get("tool_choice", None),
            )
            if stream:
                return EventSourceResponse(
                    claude_client.chat_completion_stream_openai(messages, user_id, func_module, request["cache"]),
                    ping=3600)
            else:
                res = await claude_client.chat_completion(messages, user_id, func_module, request["cache"])
                if openai_error.is_error(res):
                    return openai_error_response(res, 502)
                else:
                    return JSONResponse(status_code=200, content=res)
        except Exception as e:
            StandLogger.error(e.args)
            return envelope_error_response(
                ModelFactory_ModelController_Model_ConnectError_Error, 502)
    elif model_series.lower() == "baidu":
        config = json.loads(model_data["f_model_config"].replace("'", '"'))
        from app.utils.llm_utils import BaiduClient
        baidu_client = BaiduClient(
            api_url=config['api_url'],
            api_model=config['api_model'],
            api_key=config['api_key'],
            model_id=model_data["f_model_id"],
            temperature=request["temperature"],
            top_p=request["top_p"],
            frequency_penalty=request["frequency_penalty"],
            presence_penalty=request["presence_penalty"],
            max_tokens=request["max_tokens"],
            top_k=request["top_k"],
            stop=request["stop"],
            secret_key=config["secret_key"]
        )
        if stream:
            return EventSourceResponse(
                baidu_client.chat_completion_stream_openai(messages, user_id, True, func_module, request["cache"]),
                ping=3600)
        else:
            res = await baidu_client.chat_completion(messages, user_id, func_module, request["cache"])
            if openai_error.is_error(res):
                return openai_error_response(res, 502)
            else:
                return JSONResponse(status_code=200, content=res)
    elif model_series.lower() == "baidu_tianchen":
        config = json.loads(model_data["f_model_config"].replace("'", '"'))
        from app.utils.llm_utils import BaiduTianchenClient
        try:
            baidu_tianchen_client = BaiduTianchenClient(
                api_url=config['api_url'],
                api_model=config['api_model'],
                model_id=model_data["f_model_id"],
                temperature=request["temperature"],
                top_p=request["top_p"],
                frequency_penalty=request["frequency_penalty"],
                presence_penalty=request["presence_penalty"],
                max_tokens=request["max_tokens"],
                top_k=request["top_k"],
                stop=request["stop"],
                OperationCode=config['OperationCode'],
                ClientId=config['ClientId']
            )
            if stream:
                return EventSourceResponse(
                    baidu_tianchen_client.chat_completion_stream_openai(messages, user_id, True, request["cache"]),
                    ping=3600)
            else:
                res = await baidu_tianchen_client.chat_completion(messages, user_id, request["cache"])
                if openai_error.is_error(res):
                    return openai_error_response(res, 502)
                else:
                    return JSONResponse(status_code=200, content=res)
        except Exception as e:
            return envelope_error_response(
                ModelFactory_ModelController_Model_ConnectError_Error, 502)
    else:
        config = json.loads(model_data["f_model_config"].replace("'", '"'))
        from app.utils.llm_utils import OtherClient
        try:
            other_client = OtherClient(
                api_url=config['api_url'],
                api_model=config['api_model'],
                api_key=config.get("api_key", ""),
                model_id=model_data["f_model_id"],
                temperature=request["temperature"],
                top_p=request["top_p"],
                frequency_penalty=request["frequency_penalty"],
                presence_penalty=request["presence_penalty"],
                max_tokens=request["max_tokens"],
                top_k=request["top_k"],
                response_format=request["response_format"],
                stop=request["stop"],
                model_type=model_data["f_model_type"],
                tools=request.get("tools", None),
                tool_choice=request.get("tool_choice", None),
                thinking_mode=thinking_mode,
            )
            if stream:
                return EventSourceResponse(
                    other_client.chat_completion_stream_openai(messages, user_id, True, model_data, func_module),
                    ping=3600)
            else:
                res = await other_client.chat_completion(messages, user_id, func_module)
                if openai_error.is_error(res):
                    return openai_error_response(res, 502)
                else:
                    return JSONResponse(status_code=200, content=res)
        except Exception as e:
            StandLogger.error(
                f"call llmModelError {config['api_model']} error "
                f"request={log_redact.messages_digest(messages)},error={e}")
            return envelope_error_response(
                ModelFactory_ModelController_Model_ConnectError_Error, 502)
