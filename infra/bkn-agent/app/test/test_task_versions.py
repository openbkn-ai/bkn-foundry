# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Pinned one-shot runs and task provenance, using the existing JSON column."""

import asyncio
from unittest.mock import AsyncMock

import pytest
from langchain_core.messages import AIMessage, AIMessageChunk
from langchain_core.outputs import ChatGeneration, ChatGenerationChunk, ChatResult
from langchain_openai import ChatOpenAI
from sqlalchemy import text

from app import dao
from app.core import llm, runner, tools
from app.models import AgentRow, AgentVersionRow, PromptRow, PromptVersionRow
from app.test.test_public_execution import environment

AGENT = "studio_smart_qa"
HEADERS = {"x-account-id": "svc-test", "x-account-type": "app"}


async def seed_versions(factory):
    async with factory() as session:
        agent = await session.get(AgentRow, AGENT)
        agent.f_mode = "task"
        agent.f_model = "new-model"
        agent.f_limits = {"max_output_tokens": 200}
        prompt = await session.get(PromptRow, "qa-prompt")
        prompt.f_current_version = 2
        session.add(PromptVersionRow(
            f_prompt_id="qa-prompt", f_version=2, f_content="New instructions",
            f_create_user="admin", f_create_time=2,
        ))
        for version, model, current, prompt_version, limit in (
            (1, "accepted-model", False, 1, 100),
            (2, "new-model", True, 2, 200),
        ):
            session.add(AgentVersionRow(
                f_agent_id=AGENT, f_version=version, f_model=model,
                f_tools=[{"type": "toolbox", "box_id": "accepted-tools"}] if version == 1 else [],
                f_limits={"max_output_tokens": limit}, f_prompt_version=prompt_version,
                f_current=current, f_create_user="admin", f_create_time=version,
            ))
        await session.commit()


def wire_runner(monkeypatch, factory, calls, *, stream_content='{"answer": "ok"}'):
    monkeypatch.setattr(runner, "SessionLocal", factory)
    monkeypatch.setattr(runner, "load_skills", AsyncMock(return_value=""))
    monkeypatch.setattr(runner.evidence, "submit_interaction_started", AsyncMock(return_value=False))

    async def load_tools(refs, *args, **kwargs):
        calls.append(("tools", refs))
        return []

    monkeypatch.setattr(tools, "load_tools", load_tools)

    async def generate(self, *args, **kwargs):
        # ChatOpenAI keeps response.model in llm_output before ainvoke merges it.
        return ChatResult(
            generations=[ChatGeneration(message=AIMessage(content='{"answer": "ok"}'))],
            llm_output={"model_name": "extraction-provider"},
        )

    monkeypatch.setattr(ChatOpenAI, "_agenerate", generate)

    async def stream(self, *args, **kwargs):
        yield ChatGenerationChunk(
            message=AIMessageChunk(content=stream_content),
            generation_info={"model_name": "provider-model-202610"},
        )

    monkeypatch.setattr(ChatOpenAI, "_astream", stream)

    def create_agent(model, refs, *, system_prompt, middleware=()):
        calls.append(("config", model.model_name, model.max_tokens, system_prompt))

        class Graph:
            async def ainvoke(self, inp, cfg):
                message = await model.ainvoke(inp["messages"])
                return {"messages": [message]}

        return Graph()

    monkeypatch.setattr(runner, "create_agent", create_agent)


@pytest.mark.parametrize("endpoint", ["run", "invoke"])
@pytest.mark.parametrize("version", [1, None])
@pytest.mark.parametrize("structured", [False, True])
def test_task_uses_selected_version_and_persists_actual_usage(monkeypatch, endpoint, version, structured):
    async def run():
        async with environment(monkeypatch) as (client, factory, _):
            await seed_versions(factory)
            calls = []
            wire_runner(monkeypatch, factory, calls)
            # Still exercise execute_task, while making the async endpoint deterministic.
            if endpoint == "run":
                monkeypatch.setattr(runner, "submit_task", lambda *args: calls.append(("submitted", args)))
            body = {"message": "Extract"}
            if version is not None:
                body["agent_version"] = version
            if structured:
                body["response_format"] = {"type": "object", "required": ["answer"]}
            if endpoint == "run":
                body["agent_id"] = AGENT
            url = "/api/bkn-agent/v1/run" if endpoint == "run" else f"/api/bkn-agent/v1/invoke/{AGENT}"
            response = await client.post(url, json=body, headers=HEADERS)
            assert response.status_code == 200, response.text
            if endpoint == "run":
                assert response.json()["status"] == "pending"
                args = next(c[1] for c in calls if c[0] == "submitted")
                await runner.execute_task(*args)
            result = await client.get(f"/api/bkn-agent/v1/tasks/{response.json()['task_id']}", headers=HEADERS)
            task = result.json()
            assert task["status"] == "succeeded", task
            expected = version or 2
            assert task["agent_version"] == expected
            assert task["prompt_version"] == expected
            assert task["model"] == ("accepted-model" if version else "new-model")
            assert task["model_id"] == "provider-model-202610"
            config = next(c for c in calls if c[0] == "config")
            assert config[1:] == (
                task["model"], 100 if version else 200,
                "Shared instructions" if version else "New instructions",
            )
            refs = next(c[1] for c in calls if c[0] == "tools")
            assert refs == ([{"type": "toolbox", "box_id": "accepted-tools"}] if version else [])
            async with factory() as session:
                assert (await dao.get_agent(session, AGENT)).model == "new-model"
                assert (await dao.current_version(session, AGENT)).f_version == 2
                assert (await session.get(PromptRow, "qa-prompt")).f_current_version == 2
    asyncio.run(run())


@pytest.mark.parametrize("endpoint", ["run", "invoke"])
@pytest.mark.parametrize("deleted", [False, True])
def test_missing_or_deleted_version_is_rejected_before_task_creation(monkeypatch, endpoint, deleted):
    async def run():
        async with environment(monkeypatch) as (client, factory, _):
            await seed_versions(factory)
            if deleted:
                async with factory() as session:
                    row = await session.get(AgentVersionRow, (AGENT, 1))
                    row.f_deleted = True
                    await session.commit()
            body = {"message": "Extract", "agent_version": 1 if deleted else 99}
            if endpoint == "run":
                body["agent_id"] = AGENT
            create = AsyncMock()
            monkeypatch.setattr(dao, "create_task", create)
            url = "/api/bkn-agent/v1/run" if endpoint == "run" else f"/api/bkn-agent/v1/invoke/{AGENT}"
            response = await client.post(url, json=body, headers=HEADERS)
            assert response.status_code == 404, response.text
            create.assert_not_awaited()
    asyncio.run(run())


def test_historical_task_fields_remain_unknown(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (_, factory, _):
            async with factory() as session:
                task = await dao.create_task(session, AGENT, {"message": "old"}, "svc-test")
                assert (task.agent_version, task.prompt_version, task.model, task.model_id) == (None,) * 4
                assert (task.input_tokens, task.output_tokens, task.model_calls, task.unmetered_calls) == (None,) * 4
    asyncio.run(run())


def test_streaming_model_response_is_recorded_without_evidence(monkeypatch):
    async def stream(self, *args, **kwargs):
        yield ChatGenerationChunk(message=AIMessageChunk(content="ok"))
        yield ChatGenerationChunk(message=AIMessageChunk(content=""), generation_info={"model_name": "stream-provider"})

    monkeypatch.setattr(ChatOpenAI, "_astream", stream)
    monkeypatch.setattr(llm.evidence, "new_operation", lambda: (None, None))

    async def run():
        usage = {"model": "registered"}
        token = llm.set_task_usage(usage)
        try:
            model = llm.build_chat_model("registered")
            async for _ in model._astream([]):
                pass
            assert usage["model_id"] == "stream-provider"
        finally:
            llm.reset_task_usage(token)
    asyncio.run(run())


def test_structured_extraction_records_its_own_model_response(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, _):
            await seed_versions(factory)
            wire_runner(monkeypatch, factory, [], stream_content="Needs extraction")
            response = await client.post(
                f"/api/bkn-agent/v1/invoke/{AGENT}", headers=HEADERS,
                json={"message": "Extract", "agent_version": 1, "response_format": {
                    "type": "object", "properties": {"answer": {"type": "string"}},
                    "required": ["answer"],
                }},
            )
            task = response.json()
            assert task["status"] == "succeeded", task
            assert task["model"] == "accepted-model"
            assert task["model_id"] == "extraction-provider"
    asyncio.run(run())


def test_default_model_and_prompt_override_record_effective_values(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, _):
            await seed_versions(factory)
            async with factory() as session:
                agent = await session.get(AgentRow, AGENT)
                agent.f_model = ""
                await session.commit()
            monkeypatch.setattr(llm.config, "DEFAULT_MODEL", "service-default")
            calls = []
            wire_runner(monkeypatch, factory, calls)
            response = await client.post(
                f"/api/bkn-agent/v1/invoke/{AGENT}", headers=HEADERS,
                json={"message": "Extract", "prompt_override": "Request instructions"},
            )
            task = response.json()
            assert task["status"] == "succeeded", task
            assert task["model"] == "service-default"
            assert task["prompt_version"] is None
            assert next(c for c in calls if c[0] == "config")[3] == "Request instructions"
    asyncio.run(run())


def test_missing_historical_prompt_does_not_fall_back_to_current(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, _):
            await seed_versions(factory)
            async with factory() as session:
                await session.delete(await session.get(PromptVersionRow, ("qa-prompt", 1)))
                await session.commit()
            calls = []
            wire_runner(monkeypatch, factory, calls)
            response = await client.post(
                f"/api/bkn-agent/v1/invoke/{AGENT}", headers=HEADERS,
                json={"message": "Extract", "agent_version": 1},
            )
            assert response.json()["status"] == "failed"
            assert response.json()["failure_detail"]
            assert not calls
    asyncio.run(run())


@pytest.mark.parametrize("version", [0, -1, True, "1", 1.5])
def test_agent_version_requires_a_positive_integer(version):
    from pydantic import ValidationError
    from app.models import InvokeRequest, RunRequest

    for request in (InvokeRequest, RunRequest):
        with pytest.raises(ValidationError):
            request(message="Extract", agent_id=AGENT, agent_version=version)


def _metered(monkeypatch, *, reported=True):
    async def generate(self, *args, **kwargs):
        message = AIMessage(content='{"answer": "ok"}')
        if reported:
            message.usage_metadata = {"input_tokens": 1200, "output_tokens": 300, "total_tokens": 1500}
        return ChatResult(generations=[ChatGeneration(message=message)], llm_output={"model_name": "p"})

    async def stream(self, *args, **kwargs):
        yield ChatGenerationChunk(message=AIMessageChunk(content="draft"))
        if reported:
            yield ChatGenerationChunk(message=AIMessageChunk(
                content="", usage_metadata={"input_tokens": 100, "output_tokens": 40, "total_tokens": 140}))

    monkeypatch.setattr(ChatOpenAI, "_agenerate", generate)
    monkeypatch.setattr(ChatOpenAI, "_astream", stream)
    monkeypatch.setattr(llm.evidence, "new_operation", lambda: (None, None))


def test_task_usage_adds_tokens_of_every_call(monkeypatch):
    _metered(monkeypatch)

    async def run():
        usage = {"model": "m"}
        token = llm.set_task_usage(usage)
        try:
            async for _ in llm.build_chat_model("m")._astream([]):
                pass
            await llm.build_chat_model("m", streaming=False)._agenerate([])
            await llm.build_chat_model("m", streaming=False)._agenerate([])
        finally:
            llm.reset_task_usage(token)
        assert (usage["input_tokens"], usage["output_tokens"], usage["model_calls"]) == (2500, 640, 3)
        assert "unmetered_calls" not in usage
    asyncio.run(run())


def test_tracked_model_requests_keep_gateway_ids_and_failures(monkeypatch):
    requests = []

    async def generate(self, *args, **kwargs):
        requests.append(kwargs["extra_headers"]["x-bkn-model-client-request-id"])
        if len(requests) == 2:
            raise RuntimeError("network unavailable")
        return ChatResult(
            generations=[ChatGeneration(
                message=AIMessage(content="ok", usage_metadata={
                    "input_tokens": 12, "output_tokens": 3, "total_tokens": 15}),
                generation_info={"headers": {"X-BKN-Model-Request-ID": "gateway-a"}},
            )],
            llm_output={"model_name": "provider-model"},
        )

    async def stream(self, *args, **kwargs):
        requests.append(kwargs["extra_headers"]["x-bkn-model-client-request-id"])
        yield ChatGenerationChunk(
            message=AIMessageChunk(content="x", usage_metadata={
                "input_tokens": 5, "output_tokens": 2, "total_tokens": 7}),
            generation_info={"headers": {"x-bkn-model-request-id": "gateway-b"}},
        )

    monkeypatch.setattr(ChatOpenAI, "_agenerate", generate)
    monkeypatch.setattr(ChatOpenAI, "_astream", stream)
    monkeypatch.setattr(llm.evidence, "new_operation", lambda: (None, None))

    async def run():
        usage = {"model": "m", "track_model_requests": True}
        token = llm.set_task_usage(usage)
        try:
            model = llm.build_chat_model("m", streaming=False)
            assert model.max_retries == 0
            await model._agenerate([])
            with pytest.raises(RuntimeError):
                await model._agenerate([])
            async for _ in llm.build_chat_model("m")._astream([]):
                pass
        finally:
            llm.reset_task_usage(token)
        assert len(set(requests)) == 3
        first, failed, last = usage["model_requests"]
        assert first["gateway_request_id"] == "gateway-a"
        assert first["model_id"] == "provider-model"
        assert first["input_tokens"] == 12
        assert failed["status"] == "failed"
        assert "gateway_request_id" not in failed and "input_tokens" not in failed
        assert last["gateway_request_id"] == "gateway-b"
        assert last["output_tokens"] == 2
        assert (usage["input_tokens"], usage["output_tokens"], usage["model_calls"], usage["unmetered_calls"]) == (17, 5, 2, 1)
    asyncio.run(run())


def test_failed_structured_response_preserves_reported_usage(monkeypatch):
    from openai import LengthFinishReasonError
    from openai.types.chat import ChatCompletion
    import httpx

    completion = ChatCompletion.model_validate({
        "id": "c", "created": 1, "model": "provider-model", "object": "chat.completion",
        "choices": [{"index": 0, "finish_reason": "length", "message": {"role": "assistant", "content": "partial"}}],
        "usage": {"prompt_tokens": 23, "completion_tokens": 48, "total_tokens": 71}
    })

    async def generate(self, *args, **kwargs):
        error = LengthFinishReasonError(completion=completion)
        error.response = httpx.Response(200, headers={"x-bkn-model-request-id": "gateway-failed"})
        raise error

    monkeypatch.setattr(ChatOpenAI, "_agenerate", generate)
    monkeypatch.setattr(llm.evidence, "new_operation", lambda: (None, None))
    async def run():
        usage = {"model": "m", "track_model_requests": True}
        token = llm.set_task_usage(usage)
        try:
            with pytest.raises(LengthFinishReasonError):
                await llm.build_chat_model("m", streaming=False)._agenerate([])
        finally:
            llm.reset_task_usage(token)
        receipt = usage["model_requests"][0]
        assert receipt["status"] == "failed" and receipt["gateway_request_id"] == "gateway-failed"
        assert (receipt["input_tokens"], receipt["output_tokens"]) == (23, 48)
        assert (usage["input_tokens"], usage["output_tokens"], usage["model_calls"]) == (23, 48, 1)
        assert "unmetered_calls" not in usage
    asyncio.run(run())


def test_stream_usage_repeated_as_running_totals_counts_once(monkeypatch):
    # Upstreams that send usage on every chunk send running totals, some with
    # zeros first: the gateway meters the last, and so does the task.
    async def stream(self, *args, **kwargs):
        for counts in ((0, 0), (100, 10), (100, 25), (100, 40)):
            yield ChatGenerationChunk(message=AIMessageChunk(content="x", usage_metadata={
                "input_tokens": counts[0], "output_tokens": counts[1], "total_tokens": sum(counts)}))

    monkeypatch.setattr(ChatOpenAI, "_astream", stream)
    monkeypatch.setattr(llm.evidence, "new_operation", lambda: (None, None))

    async def run():
        usage = {"model": "m"}
        token = llm.set_task_usage(usage)
        try:
            async for _ in llm.build_chat_model("m")._astream([]):
                pass
        finally:
            llm.reset_task_usage(token)
        assert (usage["input_tokens"], usage["output_tokens"], usage["model_calls"]) == (100, 40, 1)
    asyncio.run(run())


def test_task_usage_counts_calls_without_usage_apart(monkeypatch):
    _metered(monkeypatch, reported=False)

    async def run():
        usage = {"model": "m"}
        token = llm.set_task_usage(usage)
        try:
            async for _ in llm.build_chat_model("m")._astream([]):
                pass
            await llm.build_chat_model("m", streaming=False)._agenerate([])
        finally:
            llm.reset_task_usage(token)
        assert usage["unmetered_calls"] == 2
        assert "input_tokens" not in usage
    asyncio.run(run())


def test_openai_token_usage_is_read_when_usage_metadata_is_missing():
    assert llm._usage_counts({"prompt_tokens": 7, "completion_tokens": 3}) == (7, 3)
    assert llm._usage_counts({"input_tokens": -1, "output_tokens": 3}) is None
    assert llm._usage_counts(None) is None


def test_finished_task_reports_its_tokens(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, _):
            await seed_versions(factory)
            wire_runner(monkeypatch, factory, [])
            _metered(monkeypatch)
            response = await client.post(
                f"/api/bkn-agent/v1/invoke/{AGENT}", headers=HEADERS,
                json={"message": "Extract", "agent_version": 1, "response_format": {
                    "type": "object", "properties": {"answer": {"type": "string"}},
                    "required": ["answer"],
                }},
            )
            task = response.json()
            assert task["status"] == "succeeded", task
            # The free-form call drafted text that is not the JSON, so the
            # structured call ran too: both are counted.
            assert (task["input_tokens"], task["output_tokens"], task["model_calls"]) == (1300, 340, 2)
            assert task["unmetered_calls"] is None
    asyncio.run(run())


@pytest.mark.parametrize("size", [62952, 63934, 65535, 80000])
def test_failed_task_persists_utf8_detail_and_survives_recovery(monkeypatch, caplog, size):
    from app.core.structured import StructuredOutputError

    prefix = "StructuredOutputError: 'coverage' is a required property. "
    sample = "错🙂"
    remaining = size - len(prefix.encode())
    detail = prefix + sample * (remaining // len(sample.encode())) + "x" * (remaining % len(sample.encode()))

    async def run():
        async with environment(monkeypatch) as (client, factory, _):
            await seed_versions(factory)
            # SQLite does not enforce the TEXT byte limit. Reproduce the MariaDB
            # write failure in the route's database without requiring a live server.
            async with factory() as session:
                await session.execute(text("""
                    CREATE TRIGGER enforce_task_failure_detail_limit
                    BEFORE UPDATE OF f_failure_detail ON t_agent_task
                    WHEN length(CAST(NEW.f_failure_detail AS BLOB)) > 65535
                    BEGIN SELECT RAISE(ABORT, 'failure detail too long'); END
                """))
                await session.commit()

            monkeypatch.setattr(runner, "SessionLocal", factory)
            monkeypatch.setattr(runner, "run_agent_once", AsyncMock(
                side_effect=StructuredOutputError(detail.removeprefix("StructuredOutputError: "))
            ))
            response = await client.post(f"/api/bkn-agent/v1/invoke/{AGENT}", json={"message": "Extract"}, headers=HEADERS)
            task_id = response.json()["task_id"]
            async with factory() as session:
                assert await dao.recover_stale_tasks(session) == 0
            saved = await client.get(f"/api/bkn-agent/v1/tasks/{task_id}", headers=HEADERS)
            assert saved.status_code == 200
            assert saved.json()["status"] == "failed"
            error = saved.json()["failure_detail"]
            assert error.startswith(prefix)
            assert len(error.encode()) <= 65535
            if size <= 65535:
                assert error == detail
            else:
                assert error.endswith("… [truncated]")
                assert "Truncated task failure detail" in caplog.text

    asyncio.run(run())


def test_planned_document_model_budget_pins_version_and_limits(monkeypatch):
    from app.models import TaskModelBudget
    from app.routers import tasks

    async def run():
        async with environment(monkeypatch, stream=False) as (client, factory, _):
            await seed_versions(factory)
            async with factory() as session:
                version = await session.get(AgentVersionRow, (AGENT, 2))
                version.f_limits = {"max_output_tokens": 32000, "timeout_s": 600}
                await session.commit()
            async def resolve(agent, execution):
                assert execution["agent_version"] == 2
                assert agent.limits.max_output_tokens == 32000
                return TaskModelBudget(agent_version=2, model_id="model-A", model_name="resolved-default",
                                       context_tokens=128000, max_output_tokens=32000, timeout_s=600)
            monkeypatch.setattr(tasks, "resolve_task_model", resolve)
            submitted = []
            def submit(task_id, agent, inputs, *args):
                submitted.append((agent.model, agent.limits.max_output_tokens, inputs["execution"]))
            monkeypatch.setattr(runner, "submit_task", submit)
            response = await client.get(f"/api/bkn-agent/v1/agents/{AGENT}/task-model-budget", headers=HEADERS)
            assert response.status_code == 200 and response.json()["context_tokens"] == 128000
            payload = {"agent_id": AGENT, "agent_version": 2, "message": "Extract", "planned_model": {
                "model_id": "model-A", "context_tokens": 128000, "max_output_tokens": 12000}}
            headers = {**HEADERS, "Idempotency-Key": "document-unit"}
            first = await client.post("/api/bkn-agent/v1/run", headers=headers, json=payload)
            async def changed_capacity(agent, execution):
                return TaskModelBudget(agent_version=2, model_id="model-B", model_name="new-default",
                                       context_tokens=64000, max_output_tokens=32000, timeout_s=600)
            monkeypatch.setattr(tasks, "resolve_task_model", changed_capacity)
            second = await client.post("/api/bkn-agent/v1/run", headers=headers, json=payload)
            assert first.status_code == second.status_code == 200
            assert first.json()["task_id"] == second.json()["task_id"]
            assert len(submitted) == 1 and submitted[0][:2] == ("resolved-default", 12000)
            assert submitted[0][2]["model_id"] == "model-A"
            payload["planned_model"]["model_id"] = "different"
            response = await client.post("/api/bkn-agent/v1/run", headers=HEADERS, json=payload)
            assert response.status_code == 409 and len(submitted) == 1
    asyncio.run(run())


def test_late_metering_reconciles_original_requests_without_changing_task_outcome():
    from app.models import TaskOut
    from app.routers.tasks import merge_model_usage

    task = TaskOut(task_id="task", agent_id="agent", status="failed", create_time=1, update_time=3,
                   failure_detail="timeout", model_requests=[
                       {"client_request_id": "one", "gateway_request_id": "g1", "status": "failed",
                        "started_at": 1, "finished_at": 2, "input_tokens": 10, "output_tokens": 5},
                       {"client_request_id": "two", "status": "running", "started_at": 2},
                       {"client_request_id": "three", "status": "cancelled", "started_at": 2},
                   ])
    receipt = {"client_request_id": "two", "gateway_request_id": "g2", "finished_at": 4,
               "metering_state": "confirmed", "input_tokens": 25, "output_tokens": 6}
    foreign = {**receipt, "client_request_id": "foreign"}
    original = {**receipt, "client_request_id": "one", "gateway_request_id": "g1",
                "input_tokens": 10, "output_tokens": 5}
    merge_model_usage(task, [{**original, "metering_state": "unconfirmed"}, receipt])
    assert task.model_requests[0].metering_state == "unconfirmed"
    assert task.unmetered_calls == 2
    for _ in range(2):
        merge_model_usage(task, [original, receipt, foreign])
        assert (task.input_tokens, task.output_tokens, task.model_calls, task.unmetered_calls) == (35, 11, 2, 1)
        assert task.status == "failed" and task.failure_detail == "timeout" and task.update_time == 3
        assert task.model_requests[1].gateway_request_id == "g2"
        assert task.model_requests[2].metering_state == "unconfirmed"
    merge_model_usage(task, [{**receipt, "client_request_id": "three", "gateway_request_id": "g3", "metering_state": "unconfirmed"}])
    assert task.unmetered_calls == 1


def test_tracked_request_identity_checkpoint_precedes_model_call(monkeypatch):
    import copy
    persisted = []
    observed = []

    async def checkpoint():
        persisted.append(copy.deepcopy(usage))

    async def generate(self, *args, **kwargs):
        request_id = kwargs["extra_headers"]["x-bkn-model-client-request-id"]
        assert persisted[-1]["model_requests"][0]["client_request_id"] == request_id
        observed.append(request_id)
        raise asyncio.CancelledError()

    monkeypatch.setattr(ChatOpenAI, "_agenerate", generate)
    monkeypatch.setattr(llm.evidence, "new_operation", lambda: (None, None))
    usage = {"track_model_requests": True, "metering_task_id": "task"}
    async def run():
        token = llm.set_task_usage(usage)
        checkpoint_token = llm.set_usage_checkpoint(checkpoint)
        try:
            with pytest.raises(asyncio.CancelledError):
                await llm.build_chat_model("m", streaming=False)._agenerate([])
        finally:
            llm.reset_usage_checkpoint(checkpoint_token)
            llm.reset_task_usage(token)
    asyncio.run(run())
    assert observed and persisted[-1]["model_requests"][0]["status"] == "cancelled"
    assert persisted[-1]["unmetered_calls"] == 1

def test_local_usage_does_not_confirm_gateway_metering():
    from app.models import TaskOut
    from app.routers.tasks import merge_model_usage

    task = TaskOut(task_id="task", agent_id="agent", status="succeeded", create_time=1, update_time=3,
                   model_requests=[{"client_request_id": "one", "gateway_request_id": "g1",
                                    "status": "succeeded", "started_at": 1, "finished_at": 2,
                                    "input_tokens": 10, "output_tokens": 5}])
    merge_model_usage(task, [])
    assert task.model_requests[0].metering_state == "unconfirmed"
    assert (task.input_tokens, task.output_tokens, task.unmetered_calls) == (10, 5, 1)


@pytest.mark.parametrize("model_fails", [False, True])
def test_completion_checkpoint_failure_preserves_model_outcome(monkeypatch, model_fails):
    checkpoint = AsyncMock(side_effect=[None, RuntimeError("database unavailable")])

    async def generate(self, *args, **kwargs):
        if model_fails:
            raise ValueError("original model error")
        return ChatResult(generations=[ChatGeneration(message=AIMessage(content="ok"))])

    monkeypatch.setattr(ChatOpenAI, "_agenerate", generate)
    monkeypatch.setattr(llm.evidence, "new_operation", lambda: (None, None))
    usage = {"track_model_requests": True, "metering_task_id": "task"}

    async def run():
        usage_token = llm.set_task_usage(usage)
        checkpoint_token = llm.set_usage_checkpoint(checkpoint)
        try:
            model = llm.build_chat_model("m", streaming=False)
            if model_fails:
                with pytest.raises(ValueError, match="original model error"):
                    await model._agenerate([])
            else:
                assert (await model._agenerate([])).generations[0].message.content == "ok"
        finally:
            llm.reset_usage_checkpoint(checkpoint_token)
            llm.reset_task_usage(usage_token)

    asyncio.run(run())
    assert checkpoint.await_count == 2
    assert usage["model_requests"][0]["status"] == ("failed" if model_fails else "succeeded")
