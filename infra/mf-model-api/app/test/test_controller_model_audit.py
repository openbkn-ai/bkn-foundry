"""Tests for test_controller_model_audit."""
import json

import pytest
from unittest.mock import AsyncMock, Mock, patch
from app.controller.model_audit_controller import add_llm_model_call_log
from app.interfaces import logics

PRODUCE_PATH = 'app.controller.model_audit_controller.produce_metering_record'


class TestModelAuditController:
    """Tests for test model audit controller."""

    @pytest.fixture
    def mock_audit_request(self):
        """Test mock audit request."""
        request = Mock(spec=logics.AddModelUsedAudit)
        request.model_id = "123456789012345678"
        request.user_id = "user123"
        request.input_tokens = 100
        request.output_tokens = 50
        request.total_time = 1.5
        request.first_time = 0.5
        request.status = "success"
        return request

    @pytest.mark.asyncio
    async def test_request_correlation_uses_actual_metering_identifier(self, mock_audit_request):
        from app.controller import model_audit_controller as audit
        from uuid import uuid4

        client_id = str(uuid4())
        request = audit.begin_model_metering_request({audit.MODEL_CLIENT_REQUEST_HEADER: client_id})
        assert request.client_request_id == client_id
        token = audit.model_metering_request.set(request)
        try:
            with patch(PRODUCE_PATH, new_callable=AsyncMock, return_value=True) as producer:
                await add_llm_model_call_log(mock_audit_request)
                await add_llm_model_call_log(mock_audit_request)
            records = [json.loads(call.kwargs["value"]) for call in producer.call_args_list]
            assert records[0]["conf_id"] == request.request_id
            assert records[1]["conf_id"] != request.request_id
        finally:
            audit.model_metering_request.reset(token)
        assert audit.model_metering_request.get() is None

    @pytest.mark.asyncio
    async def test_add_llm_model_call_log_success(self, mock_audit_request):
        """Test test add llm model call log success."""
        with patch(PRODUCE_PATH, new_callable=AsyncMock) as mock_produce:
            mock_produce.return_value = True

            # Should not raise an exception.
            await add_llm_model_call_log(mock_audit_request)

            # Verify the metering producer is called.
            mock_produce.assert_called_once()

    @pytest.mark.asyncio
    async def test_add_llm_model_call_log_queue_full(self, mock_audit_request):
        """Test test add llm model call log queue full."""
        with patch(PRODUCE_PATH, new_callable=AsyncMock) as mock_produce:
            mock_produce.return_value = False

            # Should not raise an exception; only record a warning.
            await add_llm_model_call_log(mock_audit_request)

            mock_produce.assert_called_once()

    @pytest.mark.asyncio
    async def test_add_llm_model_call_log_exception(self, mock_audit_request):
        """Test test add llm model call log exception."""
        with patch(PRODUCE_PATH, new_callable=AsyncMock) as mock_produce:
            mock_produce.side_effect = Exception("metering transport error")

            # Should not raise an exception; only record an error.
            await add_llm_model_call_log(mock_audit_request)

    @pytest.mark.asyncio
    async def test_add_llm_model_call_log_message_format(self, mock_audit_request):
        """Test test add llm model call log message format."""
        with patch(PRODUCE_PATH, new_callable=AsyncMock) as mock_produce:
            mock_produce.return_value = True

            await add_llm_model_call_log(mock_audit_request)

            # Get call arguments.
            call_args = mock_produce.call_args

            # Verify key and value are correctly encoded as bytes.
            assert 'value' in call_args.kwargs
            assert 'key' in call_args.kwargs
            assert isinstance(call_args.kwargs['value'], bytes)
            assert isinstance(call_args.kwargs['key'], bytes)

            # Verify message body fields are complete.
            payload = json.loads(call_args.kwargs['value'].decode('utf-8'))
            assert payload['model_id'] == mock_audit_request.model_id
            assert payload['user_id'] == mock_audit_request.user_id
            assert payload['input_tokens'] == mock_audit_request.input_tokens
            assert payload['output_tokens'] == mock_audit_request.output_tokens
            assert payload['status'] == mock_audit_request.status

    @pytest.mark.asyncio
    async def test_add_llm_model_call_log_with_different_status(self):
        """Test test add llm model call log with different status."""
        for status in ['success', 'failed', 'timeout']:
            request = Mock(spec=logics.AddModelUsedAudit)
            request.model_id = "123456789012345678"
            request.user_id = "user123"
            request.input_tokens = 100
            request.output_tokens = 50
            request.total_time = 1.5
            request.first_time = 0.5
            request.status = status

            with patch(PRODUCE_PATH, new_callable=AsyncMock) as mock_produce:
                mock_produce.return_value = True

                await add_llm_model_call_log(request)

                mock_produce.assert_called_once()

    @pytest.mark.asyncio
    async def test_add_llm_model_call_log_zero_tokens(self):
        """Test test add llm model call log zero tokens."""
        request = Mock(spec=logics.AddModelUsedAudit)
        request.model_id = "123456789012345678"
        request.user_id = "user123"
        request.input_tokens = 0
        request.output_tokens = 0
        request.total_time = 0.1
        request.first_time = 0.1
        request.status = "success"

        with patch(PRODUCE_PATH, new_callable=AsyncMock) as mock_produce:
            mock_produce.return_value = True

            await add_llm_model_call_log(request)

            mock_produce.assert_called_once()

    @pytest.mark.asyncio
    async def test_add_llm_model_call_log_large_tokens(self):
        """Test test add llm model call log large tokens."""
        request = Mock(spec=logics.AddModelUsedAudit)
        request.model_id = "123456789012345678"
        request.user_id = "user123"
        request.input_tokens = 100000
        request.output_tokens = 50000
        request.total_time = 30.0
        request.first_time = 5.0
        request.status = "success"

        with patch(PRODUCE_PATH, new_callable=AsyncMock) as mock_produce:
            mock_produce.return_value = True

            await add_llm_model_call_log(request)

            mock_produce.assert_called_once()

    @pytest.mark.asyncio
    async def test_add_llm_model_call_log_timing(self):
        """Test test add llm model call log timing."""
        request = Mock(spec=logics.AddModelUsedAudit)
        request.model_id = "123456789012345678"
        request.user_id = "user123"
        request.input_tokens = 100
        request.output_tokens = 50
        request.total_time = 1.5
        request.first_time = 0.5
        request.status = "success"

        with patch(PRODUCE_PATH, new_callable=AsyncMock) as mock_produce:
            mock_produce.return_value = True

            import time
            start = time.time()
            await add_llm_model_call_log(request)
            elapsed = time.time() - start

            # Async sending should complete quickly, under one second.
            assert elapsed < 1.0


@pytest.mark.asyncio
async def test_late_gateway_metering_receipt_uses_only_actual_records():
    from uuid import uuid4
    from app.controller import model_audit_controller as audit

    request = audit.begin_model_metering_request({audit.MODEL_CLIENT_REQUEST_HEADER: str(uuid4()),
                                                  "x-bkn-model-agent-task-id": str(uuid4())})
    token = audit.model_metering_request.set(request)
    try:
        with patch(PRODUCE_PATH, new_callable=AsyncMock, return_value=True):
            await audit.add_llm_model_call_log(logics.AddModelUsedAudit(
                model_id="model", user_id="owner", input_tokens=12, output_tokens=8, status="success"))
        with patch("app.dao.model_request_receipt.save_receipt") as save:
            await audit.persist_model_request_receipt(request, "owner", "user", True)
            owner, account_type, task_id, receipt = save.call_args.args
            assert (owner, account_type, task_id) == ("owner", "user", request.agent_task_id)
            assert receipt["gateway_request_id"] == request.request_id
            assert receipt["metering_state"] == "confirmed"
            assert (receipt["input_tokens"], receipt["output_tokens"]) == (12, 8)
            assert receipt["metering_records"][0]["metering_id"] == request.request_id
            await audit.persist_model_request_receipt(request, "owner", "user", False)
            assert save.call_args.args[-1]["metering_state"] == "unconfirmed"
        with patch(PRODUCE_PATH, new_callable=AsyncMock, return_value=False):
            await audit.add_llm_model_call_log(logics.AddModelUsedAudit(
                model_id="model", user_id="owner", input_tokens=2, output_tokens=3, status="success"))
        with patch("app.dao.model_request_receipt.save_receipt") as save:
            await audit.persist_model_request_receipt(request, "owner", "user", True)
            assert save.call_args.args[-1]["metering_state"] == "unconfirmed"
            assert "input_tokens" not in save.call_args.args[-1]
    finally:
        audit.model_metering_request.reset(token)


@pytest.mark.asyncio
async def test_gateway_receipt_read_is_scoped_to_account_and_task():
    from uuid import uuid4
    from starlette.requests import Request
    from app.routers.private_route import model_request_receipts

    task_id = str(uuid4())
    request = Request({"type": "http", "headers": [(b"x-account-id", b"owner"), (b"x-account-type", b"user")]})
    with patch("app.dao.model_request_receipt.read_receipts", return_value=[]) as read:
        assert await model_request_receipts(task_id, request) == {"entries": []}
        read.assert_called_once_with("owner", "user", task_id)
        denied = await model_request_receipts(task_id, Request({"type": "http", "headers": []}))
        assert denied.status_code == 401
        read.assert_called_once()
