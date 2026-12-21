from app.commons.snow_id import worker
from app.interfaces import logics
from app.logs.stand_log import StandLogger
import json
from contextvars import ContextVar
from dataclasses import dataclass
from uuid import UUID

from app.utils.metering_producer import produce_metering_record

MODEL_REQUEST_HEADER = "x-bkn-model-request-id"
MODEL_CLIENT_REQUEST_HEADER = "x-bkn-model-client-request-id"


@dataclass
class ModelMeteringRequest:
    request_id: str
    client_request_id: str
    agent_task_id: str | None = None
    meter_count: int = 0

    def next_metering_id(self) -> str:
        self.meter_count += 1
        # The first metering entry uses the identifier allocated at the
        # gateway boundary. Distinct audit entries keep distinct billing IDs.
        return self.request_id if self.meter_count == 1 else str(worker.get_id())


model_metering_request: ContextVar[ModelMeteringRequest | None] = ContextVar(
    "model_metering_request", default=None
)


def begin_model_metering_request(headers) -> ModelMeteringRequest | None:
    raw = (headers or {}).get(MODEL_CLIENT_REQUEST_HEADER)
    if not raw:
        return None
    try:
        client_id = str(UUID(raw))
    except (ValueError, TypeError, AttributeError):
        return None
    agent_task_id = (headers or {}).get("x-bkn-model-agent-task-id")
    try:
        agent_task_id = str(UUID(agent_task_id)) if agent_task_id else None
    except (ValueError, TypeError, AttributeError):
        agent_task_id = None
    return ModelMeteringRequest(str(worker.get_id()), client_id, agent_task_id)


async def add_llm_model_call_log(para: logics.AddModelUsedAudit):
    """
    Write token usage information to the metering queue, using Kafka or Redis Stream according to METERING_BACKEND.
    :param para:
    :return:
    """
    try:
        request = model_metering_request.get()
        metering_id = request.next_metering_id() if request else str(worker.get_id())
        # Prepare message data using the consumer fields from kafka_streams_processor.py.
        message_data = {
            'model_id': para.model_id,
            'user_id': para.user_id,
            'input_tokens': para.input_tokens,
            'output_tokens': para.output_tokens,
            'conf_id': metering_id,
            'total_price': 0.0,  # This value is calculated by the consumer.
            'currency_type': 0,  # Default value, updated by the consumer.
            'price_type': ["thousand", "thousand"],  # Default value, updated by the consumer.
            'referprice_in': 0.0,  # Default value, updated by the consumer.
            'referprice_out': 0.0,  # Default value, updated by the consumer.
            'total_time': para.total_time,
            'first_time': para.first_time,
            'status': para.status
        }

        # Convert message data to JSON.
        message_json = json.dumps(message_data, ensure_ascii=False)

        # Send to the metering queue asynchronously without blocking.
        import time
        t1 = time.time()
        success = await produce_metering_record(
            value=message_json.encode('utf-8'),
            key=f"{para.model_id}_{para.user_id}_{message_data['conf_id']}".encode('utf-8')  # Include conf_id for troubleshooting and tracing.
        )
        t2 = time.time()

        if request:
            StandLogger.info_log(json.dumps({
                "event": "model_request_metering",
                "request_id": request.request_id,
                "client_request_id": request.client_request_id,
                "agent_task_id": request.agent_task_id,
                "metering_id": metering_id,
                "model_id": para.model_id,
                "input_tokens": para.input_tokens,
                "output_tokens": para.output_tokens,
                "status": para.status,
                "metering_queued": success,
                "first_time": para.first_time,
                "total_time": para.total_time,
            }, ensure_ascii=False))
        if success:
            StandLogger.info_log(f"消息已加入计量队列，耗时：{t2 - t1}s")
        else:
            StandLogger.warn(f"计量队列发送失败，消息已丢弃，耗时：{t2 - t1}s")
    except Exception as e:
        StandLogger.error(f"将token消费信息写入计量队列时出错: {e}")

