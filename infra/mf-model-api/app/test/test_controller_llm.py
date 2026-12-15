"""Tests for test_controller_llm."""
import pytest
from unittest.mock import Mock, AsyncMock, patch, MagicMock
import json
from fastapi.responses import JSONResponse
from app.controller.llm_controller import used_model_openai


class TestUsedModelOpenai:
    """Tests for test used model openai."""

    @pytest.fixture
    def valid_request(self):
        """Test valid request."""
        return {
            "model": "test_model",
            "model_id": "",
            "messages": [
                {"role": "user", "content": "你好", "tool_calls": None, "tool_call_id": None}
            ],
            "temperature": 0.7,
            "top_p": 0.9,
            "frequency_penalty": 0,
            "presence_penalty": 0,
            "max_tokens": 1000,
            "top_k": 1,
            "response_format": None,
            "stop": None,
            "stream": False,
            "cache": True
        }

    @pytest.fixture
    def mock_model_data(self):
        """Test mock model data."""
        return [{
            "f_model_id": "123456789012345678",
            "f_model_name": "test_model",
            "f_model_series": "openai",
            "f_model": "gpt-3.5-turbo",
            "f_model_config": '{"api_url": "http://test.com", "api_model": "gpt-3.5-turbo", "api_key": "test_key"}',
            "f_max_model_len": 4096,
            "f_quota": False,
            "f_model_type": "llm",
        }]

    @pytest.mark.asyncio
    async def test_stream_parameter_type_error(self, valid_request):
        """Test test stream parameter type error."""
        request = valid_request.copy()
        request["stream"] = "invalid"  # Should be bool.
        
        with patch('app.controller.llm_controller.get_redis_util', new_callable=AsyncMock):
            result = await used_model_openai(request, "user1", "zh", "test")
            assert isinstance(result, JSONResponse)
            assert result.status_code == 400

    @pytest.mark.asyncio
    async def test_missing_model_and_id(self, valid_request):
        """Test test missing model and id."""
        request = valid_request.copy()
        request["model"] = ""
        request["model_id"] = ""
        
        mock_redis = AsyncMock()
        mock_redis.get_str = AsyncMock(return_value=None)
        
        with patch('app.controller.llm_controller.get_redis_util', return_value=mock_redis):
            with patch('app.controller.llm_controller.llm_model_dao.get_data_from_default_model', return_value=[]):
                result = await used_model_openai(request, "user1", "zh", "test")
                assert isinstance(result, JSONResponse)
                assert result.status_code == 400
                assert json.loads(result.body)["error"]["code"] == "ModelFactory.LLM.DefaultNotExist"

    @pytest.mark.asyncio
    async def test_missing_named_model_returns_not_found(self, valid_request):
        """Test test missing named model returns not found."""
        mock_redis = AsyncMock()
        mock_redis.get_str = AsyncMock(return_value=None)

        with patch('app.controller.llm_controller.get_redis_util', return_value=mock_redis):
            with patch('app.controller.llm_controller.llm_model_dao.get_data_from_model_list_by_name_id',
                       return_value=[]):
                result = await used_model_openai(valid_request, "user1", "zh", "test")

        assert isinstance(result, JSONResponse)
        assert result.status_code == 404
        assert json.loads(result.body)["error"]["code"] == \
            "ModelFactory.ExternalSmallModel.Used.NameNotExist"

    @pytest.mark.asyncio
    async def test_max_tokens_exceeds_limit(self, valid_request, mock_model_data):
        """Test test max tokens exceeds limit."""
        request = valid_request.copy()
        request["max_tokens"] = 10000000  # Exceeds the limit.
        
        mock_redis = AsyncMock()
        mock_redis.get_str = AsyncMock(return_value=json.dumps(mock_model_data))
        mock_redis.set_str = AsyncMock()
        
        with patch('app.controller.llm_controller.get_redis_util', return_value=mock_redis):
            with patch('app.controller.llm_controller.llm_model_dao.get_data_from_model_list_by_name_id', return_value=mock_model_data):
                result = await used_model_openai(request, "user1", "zh", "test")
                assert isinstance(result, JSONResponse)
                assert result.status_code == 400
                assert json.loads(result.body)["error"]["code"] == \
                    "ModelFactory.Router.ParamError.FormatError"

    @pytest.mark.asyncio
    async def test_quota_check_no_space(self, valid_request, mock_model_data):
        """Test test quota check no space."""
        request = valid_request.copy()
        quota_model_data = mock_model_data.copy()
        quota_model_data[0]["f_quota"] = True
        
        mock_redis = AsyncMock()
        mock_redis.get_str = AsyncMock(side_effect=[
            json.dumps(quota_model_data),
            json.dumps([{"remaining_input_tokens": 0, "remaining_output_tokens": 0}])
        ])
        
        with patch('app.controller.llm_controller.get_redis_util', return_value=mock_redis):
            with patch('app.controller.llm_controller.llm_model_dao.get_quota_by_user_and_model', return_value=[{
                "remaining_input_tokens": 0,
                "remaining_output_tokens": 0
            }]):
                result = await used_model_openai(request, "user1", "zh", "test")
                assert isinstance(result, JSONResponse)
                assert result.status_code == 400

    @pytest.mark.asyncio
    async def test_openai_model_success(self, valid_request, mock_model_data):
        """Test test openai model success."""
        request = valid_request.copy()
        
        mock_redis = AsyncMock()
        mock_redis.get_str = AsyncMock(return_value=json.dumps(mock_model_data))
        mock_redis.set_str = AsyncMock()
        
        mock_response = {
            "choices": [{"message": {"content": "你好！"}}],
            "usage": {"total_tokens": 10}
        }
        
        with patch('app.controller.llm_controller.get_redis_util', return_value=mock_redis):
            with patch('app.controller.llm_controller.llm_model_dao.get_data_from_model_list_by_name_id', return_value=mock_model_data):
                with patch('app.controller.llm_controller.OpenAIClientRequest') as mock_client:
                    mock_client_instance = AsyncMock()
                    mock_client_instance.chat_completion = AsyncMock(return_value=mock_response)
                    mock_client.return_value = mock_client_instance
                    
                    result = await used_model_openai(request, "user1", "zh", "test")
                    assert isinstance(result, JSONResponse)
                    assert result.status_code == 200

    @pytest.mark.asyncio
    async def test_private_gateway_forwards_valid_thinking_mode_to_generic_provider(self, valid_request, mock_model_data):
        model_data = [dict(mock_model_data[0], f_model_series="deepseek")]
        mock_redis = AsyncMock()
        mock_redis.get_str = AsyncMock(return_value=json.dumps(model_data))
        mock_redis.set_str = AsyncMock()
        mock_response = {"choices": [{"message": {"content": "{}"}}], "usage": {"total_tokens": 10}}

        with patch('app.controller.llm_controller.get_redis_util', return_value=mock_redis):
            with patch('app.controller.llm_controller.llm_model_dao.get_data_from_model_list_by_name_id', return_value=model_data):
                with patch('app.utils.llm_utils.OtherClient') as mock_client:
                    mock_client.return_value.chat_completion = AsyncMock(return_value=mock_response)
                    result = await used_model_openai(
                        valid_request,
                        "user1",
                        "zh",
                        "test",
                        {"x-bkn-model-thinking-mode": "disabled"},
                    )

        assert result.status_code == 200
        assert mock_client.call_args.kwargs["thinking_mode"] == "disabled"

    @pytest.mark.asyncio
    async def test_public_route_forwards_valid_thinking_mode_to_generic_provider(self, valid_request, mock_model_data):
        """A browser's own call, through the public route, chooses whether the model thinks too."""
        model_data = [dict(mock_model_data[0], f_model_series="deepseek")]
        mock_redis = AsyncMock()
        mock_redis.get_str = AsyncMock(return_value=json.dumps(model_data))
        mock_redis.set_str = AsyncMock()
        mock_response = {"choices": [{"message": {"content": "{}"}}], "usage": {"total_tokens": 10}}

        with patch('app.controller.llm_controller.get_redis_util', return_value=mock_redis):
            with patch('app.controller.llm_controller.llm_model_dao.get_data_from_model_list_by_name_id', return_value=model_data):
                with patch('app.controller.llm_controller.permission_manager.check_single_permission', AsyncMock(return_value=True)):
                    with patch('app.utils.llm_utils.OtherClient') as mock_client:
                        mock_client.return_value.chat_completion = AsyncMock(return_value=mock_response)
                        result = await used_model_openai(
                            valid_request,
                            "user1",
                            "zh",
                            "test",
                            {"x-bkn-model-thinking-mode": "enabled"},
                            private=False,
                        )

        assert result.status_code == 200
        assert mock_client.call_args.kwargs["thinking_mode"] == "enabled"

    @pytest.mark.asyncio
    async def test_claude_model_ignores_generic_thinking_mode(self, valid_request, mock_model_data):
        """Claude does not accept the generic provider's thinking_mode option."""
        model_data = [dict(mock_model_data[0], f_model_series="claude")]
        mock_redis = AsyncMock()
        mock_redis.get_str = AsyncMock(return_value=json.dumps(model_data))
        mock_redis.set_str = AsyncMock()
        mock_response = {"choices": [{"message": {"content": "你好！"}}], "usage": {"total_tokens": 10}}

        with patch('app.controller.llm_controller.get_redis_util', return_value=mock_redis):
            with patch('app.controller.llm_controller.llm_model_dao.get_data_from_model_list_by_name_id', return_value=model_data):
                with patch('app.utils.llm_utils.ClaudeClient') as mock_client:
                    mock_client.return_value.chat_completion = AsyncMock(return_value=mock_response)
                    result = await used_model_openai(
                        valid_request,
                        "user1",
                        "zh",
                        "test",
                        {"x-bkn-model-thinking-mode": "disabled"},
                    )

        assert result.status_code == 200
        assert "thinking_mode" not in mock_client.call_args.kwargs

    @pytest.mark.asyncio
    @pytest.mark.skip(reason="Baidu客户端在llm_utils模块中，需要更复杂的mock")
    async def test_baidu_model(self, valid_request):
        """Test test baidu model."""
        pass

    @pytest.mark.asyncio
    async def test_stream_mode(self, valid_request, mock_model_data):
        """Test test stream mode."""
        request = valid_request.copy()
        request["stream"] = True
        
        mock_redis = AsyncMock()
        mock_redis.get_str = AsyncMock(return_value=json.dumps(mock_model_data))
        
        with patch('app.controller.llm_controller.get_redis_util', return_value=mock_redis):
            with patch('app.controller.llm_controller.llm_model_dao.get_data_from_model_list_by_name_id', return_value=mock_model_data):
                with patch('app.controller.llm_controller.OpenAIClientRequest') as mock_client:
                    mock_client_instance = AsyncMock()
                    async def mock_stream():
                        yield "data: test"
                    mock_client_instance.chat_completion_stream_openai = mock_stream
                    mock_client.return_value = mock_client_instance
                    
                    result = await used_model_openai(request, "user1", "zh", "test")
                    # Streaming responses should be EventSourceResponse.
                    assert result is not None
