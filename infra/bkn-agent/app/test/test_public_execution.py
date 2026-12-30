# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Public executions use real SQL persistence; model/identity servers are isolated."""

import asyncio
import json
import tempfile
from contextlib import asynccontextmanager

import httpx
import pytest
from fastapi import HTTPException
from langchain_core.language_models.fake_chat_models import FakeMessagesListChatModel
from langchain_core.messages import AIMessage, ToolMessage
from langchain_core.tools import StructuredTool, ToolException
from sqlalchemy import select
from sqlalchemy.ext.asyncio import async_sessionmaker, create_async_engine
from starlette.requests import Request

from app import dao, observability, public_auth
from app.auth import Account
from app.core.context_loader import _MCP_RECEIPT_TRUST_TOKEN
from app.core.public_chat import PublicChat, project
from app.core.turn_messages import attached_files
from app.db import get_session
from app.main import app
from app.model_manager import ResolvedModel
from app.models import (
    AgentRow,
    Base,
    ExecutionRequest,
    PromptOverrideRow,
    PromptRow,
    PromptVersionRow,
    TaskRow,
)
from app.routers import executions

URL = "/api/bkn-agent/v1/executions"
BODY = {
    "agent_id": "studio_smart_qa",
    "message": "Question",
    "client_request_id": "request-1",
    "context": {"kn_id": "network-1"},
}
AUTH = {"Authorization": "Bearer token-1", "Accept-Language": "en-US"}


def parse_sse(text):
    return [
        (block.splitlines()[0][7:], json.loads(block.splitlines()[1][6:]))
        for block in text.strip().split("\n\n")
    ]


def test_execution_scope_accepts_maximum_length_network_id():
    maximum = "n" * 128
    request = ExecutionRequest.model_validate(
        {**BODY, "context": {"kn_id": maximum}}
    )
    assert request.context.kn_id == maximum
    with pytest.raises(ValueError):
        ExecutionRequest.model_validate(
            {**BODY, "context": {"kn_id": maximum + "x"}}
        )


def test_eval_analysis_disables_all_tools_and_preserves_purpose(
    monkeypatch, professional_edition
):
    async def run():
        async with environment(monkeypatch, stream=False) as (client, factory, _):
            async with factory() as session:
                session.add(AgentRow(
                    f_agent_id="eval_assistant", f_name="Eval", f_mode="chat",
                    f_prompt_id="qa-prompt", f_tools=[{"type": "context_loader"}],
                    f_skills=[], f_status="published", f_create_user="admin",
                    f_update_user="admin", f_create_time=1, f_update_time=1,
                ))
                await session.commit()
            calls = []

            async def chat(session, agent, req, account_id, account_type, *, public):
                calls.append(req)
                assert agent.tools == [] and agent.skills == []
                assert public.allowed_tools == set()
                assert public.allowed_builtin_tools == set()
                assert public.builtin_run is None
                await dao.touch_thread(session, req.thread_id, agent.agent_id, account_id)
                public.final = '{"summary":"暂未确定根因"}'

                async def events():
                    yield "event: done\ndata: {}\n\n"
                return events()

            monkeypatch.setattr(executions, "stream_chat", chat)
            body = {**BODY, "agent_id": "eval_assistant", "context": {
                "kn_id": "network-1", "purpose": "eval_root_cause",
            }}
            response = await client.post(URL, json=body, headers=AUTH)
            frames = parse_sse(response.text)
            assert frames[-1][1]["status"] == "succeeded"
            run_id = frames[0][1]["run_id"]
            persisted = (await client.get(f"{URL}/{run_id}", headers=AUTH)).json()
            assert persisted["result"]["context"]["purpose"] == "eval_root_cause"
            replay = await client.post(URL, json=body, headers=AUTH)
            assert parse_sse(replay.text)[-1][1]["status"] == "succeeded"
            assert len(calls) == 1
            rejected = await client.post(URL, json={**body, "agent_id": "studio_smart_qa"}, headers=AUTH)
            assert rejected.status_code == 409

    asyncio.run(run())


@asynccontextmanager
async def environment(monkeypatch, *, stream=True):
    directory = tempfile.TemporaryDirectory(prefix="bkn-execution-test-")
    engine = create_async_engine(f"sqlite+aiosqlite:///{directory.name}/test.db")
    factory = async_sessionmaker(engine, expire_on_commit=False)
    async with engine.begin() as connection:
        await connection.run_sync(Base.metadata.create_all)
    async with factory() as session:
        session.add_all(
            [
                AgentRow(
                    f_agent_id="studio_smart_qa",
                    f_name="QA",
                    f_mode="chat",
                    f_prompt_id="qa-prompt",
                    f_tools=[],
                    f_skills=[],
                    f_status="published",
                    f_create_user="admin",
                    f_update_user="admin",
                    f_create_time=1,
                    f_update_time=1,
                ),
                PromptRow(
                    f_prompt_id="qa-prompt",
                    f_name="Shared",
                    f_current_version=1,
                    f_update_user="admin",
                    f_update_time=1,
                ),
                PromptVersionRow(
                    f_prompt_id="qa-prompt",
                    f_version=1,
                    f_content="Shared instructions",
                    f_create_user="admin",
                    f_create_time=1,
                ),
            ]
        )
        await session.commit()
    calls = []

    async def post(url, **kwargs):
        if url.endswith("/oauth2/introspect"):
            token = kwargs["data"]["token"]
            if token == "invalid":
                return {"active": False}
            return {
                "active": True,
                "sub": "other" if token == "other" else "user-1",
                "ext": {"visitor_type": "realname"},
            }
        checks = kwargs["json"]["checks"]
        return {
            "allowed": True,
            "results": [
                {
                    "resource_type": c["resource"]["type"],
                    "resource_id": c["resource"]["id"],
                    "operation": c["operation"],
                    "allowed": True,
                }
                for c in checks
            ],
        }

    async def session_dependency():
        async with factory() as session:
            yield session

    async def chat(session, agent, req, account_id, account_type, *, public):
        calls.append(req)
        await dao.touch_thread(session, req.thread_id, agent.agent_id, account_id)
        public.answer.append("Answer")
        public.prompt_version = 1

        async def events():
            yield public.event("token", {"content": "Answer"})
            yield "event: done\ndata: {}\n\n"

        return events()

    monkeypatch.setattr(executions, "SessionLocal", factory)
    monkeypatch.setattr(public_auth, "_post", post)
    if stream:
        monkeypatch.setattr(executions, "stream_chat", chat)
    app.dependency_overrides[get_session] = session_dependency
    try:
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app), base_url="http://test"
        ) as client:
            yield client, factory, calls
    finally:
        app.dependency_overrides.pop(get_session, None)
        executions._active.clear()
        executions._thread_claims.clear()
        await engine.dispose()
        directory.cleanup()


def test_run_persisted_before_success_and_retry_does_not_run_twice(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            response = await client.post(
                URL,
                json=BODY,
                headers={**AUTH, "x-account-id": "spoofed", "x-account-type": "app"},
            )
            assert response.status_code == 200, response.text
            events = parse_sse(response.text)
            assert [e for e, _ in events] == [
                "meta",
                "token",
                "usage",
                "result",
                "terminal",
            ]
            assert [d["sequence"] for _, d in events] == [1, 2, 3, 4, 5]
            run_id = events[0][1]["run_id"]
            thread_id = events[0][1]["thread_id"]
            result = (await client.get(f"{URL}/{run_id}", headers=AUTH)).json()
            assert result["status"] == "succeeded"
            assert result["result"]["answer"] == "Answer"
            assert "interaction_id" not in result["result"]
            async with factory() as session:
                row = await session.get(TaskRow, run_id)
                assert row.f_account_id == "user-1"
                assert row.f_input["subject"]["account_type"] == "user"
                assert "token-1" not in json.dumps(row.f_input)
            repeat = await client.post(URL, json=BODY, headers=AUTH)
            assert parse_sse(repeat.text)[-1][1]["status"] == "succeeded"
            assert len(calls) == 1
            changed = await client.post(
                URL, json={**BODY, "message": "Different"}, headers=AUTH
            )
            assert changed.status_code == 409
            # A subsequent turn is bound to the recorded network and identity.
            next_turn = {
                **BODY,
                "client_request_id": "request-2",
                "thread_id": thread_id,
            }
            assert (
                await client.post(URL, json=next_turn, headers=AUTH)
            ).status_code == 200
            assert (
                await client.post(
                    URL,
                    json={
                        **next_turn,
                        "client_request_id": "request-3",
                        "context": {"kn_id": "network-2"},
                    },
                    headers=AUTH,
                )
            ).status_code == 409
            assert (
                await client.post(
                    URL,
                    json={**next_turn, "client_request_id": "request-4"},
                    headers={**AUTH, "Authorization": "Bearer other"},
                )
            ).status_code == 404
            for suffix in ("", "/cancel"):
                method = client.post if suffix else client.get
                assert (
                    await method(
                        f"{URL}/{run_id}{suffix}",
                        headers={**AUTH, "Authorization": "Bearer other"},
                    )
                ).status_code == 404
            assert (await client.post(f"{URL}/{run_id}/cancel", headers=AUTH)).json()[
                "status"
            ] == "succeeded"

    asyncio.run(run())


@pytest.mark.parametrize(
    "headers",
    [
        {},
        {"x-account-id": "user-1", "x-account-type": "user"},
        {"Authorization": "Bearer invalid"},
    ],
)
def test_headers_and_invalid_token_cannot_start_run(monkeypatch, headers):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            assert (
                await client.post(URL, json=BODY, headers=headers)
            ).status_code == 401
            async with factory() as session:
                assert not (await session.execute(select(TaskRow))).scalars().all()
            assert not calls

    asyncio.run(run())


@pytest.mark.parametrize(
    "extra",
    [
        {"prompt_override": "replace"},
        {"skills": ["x"]},
        {"model": "x"},
        {"response_format": {"type": "object"}},
    ],
)
def test_public_request_rejects_config_and_lifecycle_overrides(monkeypatch, extra):
    # A lifecycle sent in context (bkn_context) is ignored instead; see
    # test_context_this_version_cannot_read_is_ignored.
    async def run():
        async with environment(monkeypatch) as (client, _, calls):
            assert (
                await client.post(URL, json={**BODY, **extra}, headers=AUTH)
            ).status_code == 400
            assert not calls

    asyncio.run(run())


@pytest.mark.parametrize("agent_id", ["cypher_generation", "eval_assistant"])
def test_allowed_agent_runs_on_the_public_surface(
    monkeypatch, agent_id, professional_edition
):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            async with factory() as session:
                session.add(
                    AgentRow(
                        f_agent_id=agent_id,
                        f_name="Allowed Agent",
                        f_mode="chat",
                        f_prompt_id="qa-prompt",
                        f_tools=[
                            {
                                "type": "context_loader",
                                "profile": "full",
                                "allowed_tools": ["get_object_types", "run_cypher"],
                            }
                        ],
                        f_skills=[],
                        f_status="published",
                        f_create_user="admin",
                        f_update_user="admin",
                        f_create_time=1,
                        f_update_time=1,
                    )
                )
                await session.commit()
            checked = []
            allow = public_auth._post

            async def post(url, **kwargs):
                if "json" in kwargs:
                    checked.extend(kwargs["json"]["checks"])
                return await allow(url, **kwargs)

            monkeypatch.setattr(public_auth, "_post", post)
            body = {**BODY, "agent_id": agent_id}
            response = await client.post(URL, json=body, headers=AUTH)
            assert response.status_code == 200, response.text
            events = parse_sse(response.text)
            assert events[0][1]["agent_id"] == agent_id
            assert events[-1][1]["status"] == "succeeded"
            assert [call.agent_id for call in calls] == [agent_id]
            # Access follows the network alone; no Agent permission is asked for.
            assert checked == [
                {
                    "resource": {"type": "knowledge_network", "id": BODY["context"]["kn_id"]},
                    "operation": "view_detail",
                }
            ]

    asyncio.run(run())


@pytest.mark.parametrize("change", ["draft", "task", "unknown", "unscoped"])
def test_unsupported_agent_never_starts(monkeypatch, change):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            async with factory() as session:
                agent = await session.get(AgentRow, "studio_smart_qa")
                if change == "draft":
                    agent.f_status = "draft"
                if change == "task":
                    agent.f_mode = "task"
                if change == "unscoped":
                    agent.f_tools = [{"type": "agent", "agent_id": "nested"}]
                await session.commit()
            body = (
                {**BODY, "agent_id": "graph_explorer"} if change == "unknown" else BODY
            )
            assert (await client.post(URL, json=body, headers=AUTH)).status_code in {
                404,
                409,
            }
            assert not calls

    asyncio.run(run())


def test_failed_setup_is_persisted_and_releases_thread(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):

            async def fail(*args, **kwargs):
                raise RuntimeError("secret upstream failure")

            monkeypatch.setattr(executions, "stream_chat", fail)
            response = await client.post(URL, json=BODY, headers=AUTH)
            events = parse_sse(response.text)
            assert [event for event, _ in events] == ["meta", "terminal"]
            assert events[-1][1]["status"] == "failed"
            run_id = events[0][1]["run_id"]
            assert "secret upstream failure" not in response.text
            assert (await client.get(f"{URL}/{run_id}", headers=AUTH)).json()[
                "status"
            ] == "failed"
            assert not executions._thread_claims

    asyncio.run(run())


def test_authz_rechecks_on_read_cancel_and_retry(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, _, calls):
            response = await client.post(URL, json=BODY, headers=AUTH)
            run_id = parse_sse(response.text)[0][1]["run_id"]
            old = public_auth._post

            async def denied(url, **kwargs):
                result = await old(url, **kwargs)
                if url.endswith("/checks"):
                    result["allowed"] = False
                    result["results"][0]["allowed"] = False
                return result

            monkeypatch.setattr(public_auth, "_post", denied)
            assert (
                await client.get(f"{URL}/{run_id}", headers=AUTH)
            ).status_code == 403
            assert (
                await client.post(f"{URL}/{run_id}/cancel", headers=AUTH)
            ).status_code == 403
            assert (await client.post(URL, json=BODY, headers=AUTH)).status_code == 403
            assert len(calls) == 1

    asyncio.run(run())


@pytest.mark.parametrize(
    "kind,info,expected",
    [
        ("bak_test", {"active": True, "sub": "u", "account_type": "user"}, "user"),
        ("bak_test", {"active": True, "sub": "a", "account_type": "app"}, "app"),
        ("oauth", {"active": True, "sub": "a", "client_id": "a"}, "app"),
        (
            "oauth",
            {"active": True, "sub": "u", "ext": {"visitor_type": "realname"}},
            "user",
        ),
        (
            "oauth",
            {"active": True, "sub": "u", "ext": {"visitor_type": "anonymous"}},
            None,
        ),
        (
            "oauth",
            {"active": True, "sub": " u", "ext": {"visitor_type": "realname"}},
            None,
        ),
    ],
)
def test_credential_identity_contract(monkeypatch, kind, info, expected):
    async def run():
        async def post(url, **kwargs):
            return info

        monkeypatch.setattr(public_auth, "_post", post)
        request = Request(
            {
                "type": "http",
                "headers": [
                    (b"authorization", f"Bearer {kind}".encode()),
                    (b"x-account-id", b"spoof"),
                ],
            }
        )
        if expected:
            account = await public_auth.get_public_account(request)
            assert account.account_type == expected
            assert (
                dict(request.scope["headers"])[b"x-account-id"].decode() == info["sub"]
            )
        else:
            with pytest.raises(HTTPException) as error:
                await public_auth.get_public_account(request)
            assert error.value.status_code == 401

    asyncio.run(run())


def test_tool_scope_keeps_calls_on_the_run_network_and_drops_unscoped_code(monkeypatch):
    async def run():
        calls = []

        async def query(**kwargs):
            calls.append(kwargs)
            return "ok"

        schema = {
            "type": "object",
            "properties": {"kn_id": {"type": "string"}},
            "required": ["kn_id"],
        }
        scoped = StructuredTool.from_function(
            coroutine=query,
            name="query",
            description="Query",
            args_schema=schema,
            metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
        )
        code = StructuredTool.from_function(
            coroutine=query,
            name="run_code",
            description="Code",
            args_schema={"type": "object", "properties": {"code": {"type": "string"}}},
        )
        fake = scoped.model_copy(update={"metadata": {}})
        public = PublicChat("run", "network-1")
        guarded = public.guard_tools([scoped, code, fake])
        # Tools that cannot enforce the network are never offered to the model.
        assert [tool.name for tool in guarded] == ["query"]
        assert await guarded[0].ainvoke({"kn_id": "network-1"}) == "ok"
        # Another network, as a model miscopying the id writes it, is the run's
        # network all the same: the call never leaves it.
        assert await guarded[0].ainvoke({"kn_id": "network-2"}) == "ok"
        assert calls == [{"kn_id": "network-1"}, {"kn_id": "network-1"}]
        # A run without a network has nothing to hold the tool to: it is not offered.
        assert PublicChat("run", None).guard_tools([scoped]) == []

    asyncio.run(run())


def test_tool_events_use_real_ids_errors_usage_and_redaction():
    public = PublicChat("run", "network-1")
    messages = [
        AIMessage(
            content="",
            tool_calls=[
                {
                    "name": "query",
                    "args": {"token": "private", "query": "q"},
                    "id": "call-1",
                }
            ],
            usage_metadata={"input_tokens": 5, "output_tokens": 2, "total_tokens": 7},
        ),
        ToolMessage(
            content='{"password":"secret","value":7}',
            tool_call_id="call-1",
            name="query",
            status="error",
        ),
    ]
    events = parse_sse("".join(public.updates({"model": {"messages": messages}})))
    assert events[0][1]["tool_call_id"] == events[1][1]["tool_call_id"] == "call-1"
    assert events[0][1]["input"]["token"] == "[redacted]"
    assert events[1][1]["status"] == "failed"
    assert events[1][1]["output"]["password"] == "[redacted]"
    assert public.usage["total_tokens"] == 7
    assert "bak_private" not in json.dumps(project("Bearer abc bak_private"))
    assert "truncated" in project("long " * 2000)


def test_cancel_running_execution_commits_cancelled_once(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (_, factory, calls):
            started = asyncio.Event()

            async def blocking(
                session, agent, req, account_id, account_type, *, public
            ):
                await dao.touch_thread(
                    session, req.thread_id, agent.agent_id, account_id
                )

                async def events():
                    started.set()
                    await asyncio.Event().wait()
                    yield "event: done\ndata: {}\n\n"

                return events()

            monkeypatch.setattr(executions, "stream_chat", blocking)
            async with factory() as session:
                response = await executions.execute(
                    ExecutionRequest(**BODY), Account("user-1", "user"), session
                )
            seen = []

            async def consume():
                async for event in response.body_iterator:
                    seen.append(event)

            consumer = asyncio.create_task(consume())
            await asyncio.wait_for(started.wait(), 2)
            run_id = parse_sse(seen[0])[0][1]["run_id"]
            thread_id = parse_sse(seen[0])[0][1]["thread_id"]
            # Concurrent turn and duplicate request cannot start another model.
            for body in (
                BODY,
                {**BODY, "client_request_id": "next", "thread_id": thread_id},
            ):
                async with factory() as session:
                    with pytest.raises(HTTPException) as error:
                        await executions.execute(
                            ExecutionRequest(**body), Account("user-1", "user"), session
                        )
                    assert error.value.status_code == 409
            async with factory() as session:
                await executions.cancel_execution(
                    run_id, Account("user-1", "user"), session
                )
            await asyncio.wait_for(consumer, 2)
            assert parse_sse("".join(seen))[-1][1]["status"] == "cancelled"
            async with factory() as session:
                state = await executions.get_execution(
                    run_id, Account("user-1", "user"), session
                )
                assert state.status == "cancelled"
                assert state.result is None
                await dao.finish_execution(
                    session, run_id, "succeeded", output='{"answer":"late"}'
                )
                session.expire_all()
                assert (
                    await executions.get_execution(
                        run_id, Account("user-1", "user"), session
                    )
                ).status == "cancelled"
            assert not executions._thread_claims

    asyncio.run(run())


def test_disconnect_before_setup_persists_cancel_and_releases_claim(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (_, factory, calls):
            async with factory() as session:
                response = await executions.execute(
                    ExecutionRequest(**BODY), Account("user-1", "user"), session
                )
            first = await anext(response.body_iterator)
            run_id = parse_sse(first)[0][1]["run_id"]
            await response.body_iterator.aclose()
            async with factory() as session:
                assert (
                    await executions.get_execution(
                        run_id, Account("user-1", "user"), session
                    )
                ).status == "cancelled"
            assert not calls
            assert not executions._active
            assert not executions._thread_claims

    asyncio.run(run())


def test_pending_cancel_cannot_be_overwritten_by_start(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (_, factory, calls):
            account = Account("user-1", "user")
            async with factory() as session:
                response = await executions.execute(
                    ExecutionRequest(**BODY), account, session
                )
                tasks = (await session.execute(select(TaskRow))).scalars().all()
                run_id = tasks[0].f_task_id
            async with factory() as session:
                assert (
                    await executions.cancel_execution(run_id, account, session)
                ).status == "cancelled"
            events = parse_sse(
                "".join([event async for event in response.body_iterator])
            )
            assert [event for event, _ in events] == ["meta", "terminal"]
            assert events[-1][1]["status"] == "cancelled"
            assert not calls
            assert not executions._thread_claims

    asyncio.run(run())


def test_same_id_in_different_subject_type_is_not_owner(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, _, _):
            response = await client.post(URL, json=BODY, headers=AUTH)
            run_id = parse_sse(response.text)[0][1]["run_id"]
            old = public_auth._post

            async def app_identity(url, **kwargs):
                if url.endswith("/oauth2/introspect"):
                    return {
                        "active": True,
                        "sub": "user-1",
                        "ext": {"visitor_type": "business"},
                    }
                return await old(url, **kwargs)

            monkeypatch.setattr(public_auth, "_post", app_identity)
            assert (
                await client.get(f"{URL}/{run_id}", headers=AUTH)
            ).status_code == 404

    asyncio.run(run())


def test_internal_thread_cannot_be_adopted_without_public_scope(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            async with factory() as session:
                await dao.touch_thread(session, "legacy", "studio_smart_qa", "user-1")
            assert (
                await client.post(
                    URL, json={**BODY, "thread_id": "legacy"}, headers=AUTH
                )
            ).status_code == 404
            assert not calls

    asyncio.run(run())


@pytest.mark.parametrize("delete_state", ["finished", "running"])
def test_thread_deleted_during_continuation_checks_is_not_recreated(
    monkeypatch, delete_state
):
    from app.core import graph

    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            first = await client.post(URL, json=BODY, headers=AUTH)
            thread_id = parse_sse(first.text)[0][1]["thread_id"]
            read_origin = dao.execution_thread_input

            async def delete_meanwhile(session, tid):
                origin = await read_origin(session, tid)
                # The delete lands after the row check, before the claim.
                if delete_state == "finished":
                    async with factory() as other:
                        await dao.delete_thread_row(other, tid)
                else:
                    assert graph.claim_thread(tid)
                return origin

            monkeypatch.setattr(dao, "execution_thread_input", delete_meanwhile)
            try:
                response = await client.post(
                    URL,
                    json={**BODY, "client_request_id": "next", "thread_id": thread_id},
                    headers=AUTH,
                )
            finally:
                graph.release_thread(thread_id)
            if delete_state == "finished":
                assert response.status_code == 404
                async with factory() as session:
                    assert await dao.get_thread_row(session, thread_id) is None
            else:
                assert response.status_code == 409
                assert response.json()["code"] == "BknAgent.Thread.Busy"
            assert len(calls) == 1
            assert not executions._thread_claims

    asyncio.run(run())


@pytest.mark.parametrize(
    "result,status",
    [
        ({"allowed": True, "results": []}, 503),
        ({"allowed": True, "results": [{"allowed": True}, {"allowed": True}]}, 503),
    ],
)
def test_incomplete_authorization_response_is_not_permission(
    monkeypatch, result, status
):
    async def run():
        async def post(*args, **kwargs):
            return result

        monkeypatch.setattr(public_auth, "_post", post)
        with pytest.raises(HTTPException) as error:
            await public_auth.authorize_execution(Account("u", "user"), "n")
        assert error.value.status_code == status

    asyncio.run(run())


def test_shared_prompt_does_not_read_existing_personal_override(monkeypatch):
    from app.core.prompt import resolve_prompt

    async def run():
        async with environment(monkeypatch) as (_, factory, _):
            async with factory() as session:
                session.add(
                    PromptOverrideRow(
                        f_agent_id="studio_smart_qa",
                        f_account_id="user-1",
                        f_content="Personal",
                        f_update_time=1,
                    )
                )
                await session.commit()
                agent = await dao.get_agent(session, "studio_smart_qa")
                shared = await resolve_prompt(
                    session, agent, "user-1", "Request", {}, shared_only=True
                )
                legacy = await resolve_prompt(session, agent, "user-1", None, {})
                assert shared == ("Shared instructions", "default", 1)
                assert legacy[0] == "Personal"

    asyncio.run(run())


def test_real_graph_updates_use_guarded_tool_and_final_answer(monkeypatch):
    from contextlib import asynccontextmanager

    from langchain_core.language_models.fake_chat_models import (
        FakeMessagesListChatModel,
    )
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import graph

    class Model(FakeMessagesListChatModel):
        def bind_tools(self, tools, **kwargs):
            return self

    async def run():
        async with environment(monkeypatch, stream=False) as (client, _, _):
            calls = []

            async def query(kn_id: str) -> str:
                """Read the selected network."""
                calls.append(kn_id)
                return "Network answer"

            tool = StructuredTool.from_function(
                coroutine=query,
                name="query",
                metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
            )

            async def tools(*args, **kwargs):
                return [tool]

            saver = MemorySaver()

            @asynccontextmanager
            async def checkpoint():
                yield saver

            model = Model(
                responses=[
                    AIMessage(
                        content="",
                        tool_calls=[
                            {
                                "name": "query",
                                "args": {"kn_id": "network-1"},
                                "id": "real-call",
                            }
                        ],
                    ),
                    AIMessage(
                        content=[
                            {"type": "reasoning", "text": "private reasoning"},
                            {"type": "text", "text": "Final answer"},
                        ],
                        usage_metadata={
                            "input_tokens": 5,
                            "output_tokens": 2,
                            "total_tokens": 7,
                        },
                    ),
                ]
            )
            monkeypatch.setattr(graph, "load_tools", tools)
            monkeypatch.setattr(
                graph, "build_chat_model", lambda *args, **kwargs: model
            )
            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)
            response = await client.post(URL, json=BODY, headers=AUTH)
            events = parse_sse(response.text)
            assert events[-1][1]["status"] == "succeeded", response.text
            names = [event for event, _ in events]
            assert (
                names.index("tool_started")
                < names.index("tool_finished")
                < names.index("result")
            )
            started = next(data for event, data in events if event == "tool_started")
            finished = next(data for event, data in events if event == "tool_finished")
            assert started["tool_call_id"] == finished["tool_call_id"] == "real-call"
            result = next(data for event, data in events if event == "result")
            assert result["content"]["answer"] == "Final answer"
            # Nothing tagged as source text was read: the field is present and empty.
            assert result["content"]["citations"] == []
            assert result["content"]["usage"]["total_tokens"] == 7
            assert calls == ["network-1"]
            assert "private reasoning" not in response.text

    asyncio.run(run())


def test_result_cites_the_source_text_blocks_the_run_read(monkeypatch):
    """result.content.citations lists the tagged source-text blocks this run's
    search_instance returned and the answer names; the model writes none of it."""
    from contextlib import asynccontextmanager

    from langchain_core.language_models.fake_chat_models import (
        FakeMessagesListChatModel,
    )
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import graph
    from app.core.citations import SOURCE_TEXT_TAG

    class Model(FakeMessagesListChatModel):
        def bind_tools(self, tools, **kwargs):
            return self

    found = {
        "nodes": [
            {
                "object_type_id": "clause",
                "unique_identities": {"block_id": block_id},
                "properties": {
                    "block_id": block_id,
                    "document_name": "Fire Code.md",
                    "document_id": "doc-1",
                    "content_version": "v3",
                    "text": text,
                },
            }
            for block_id, text in (("FC-3.2", "Exits stay clear."), ("FC-3.3", "Doors open out."))
        ],
        "object_types": [{"concept_id": "clause", "tags": [SOURCE_TEXT_TAG]}],
    }

    async def run():
        async with environment(monkeypatch, stream=False) as (client, _, _):

            async def search_instance(kn_id: str, query: str):
                """Search instances."""
                return "toon rows", {"structured_content": found}

            tool = StructuredTool.from_function(
                coroutine=search_instance,
                name="search_instance",
                response_format="content_and_artifact",
                metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
            )

            async def tools(*args, **kwargs):
                return [tool]

            saver = MemorySaver()

            @asynccontextmanager
            async def checkpoint():
                yield saver

            model = Model(
                responses=[
                    AIMessage(
                        content="",
                        tool_calls=[
                            {
                                "name": "search_instance",
                                "args": {"kn_id": "network-1", "query": "exit width"},
                                "id": "search-1",
                            }
                        ],
                    ),
                    AIMessage(content="Exits must stay clear [FC-3.2]."),
                ]
            )
            monkeypatch.setattr(graph, "load_tools", tools)
            monkeypatch.setattr(graph, "build_chat_model", lambda *args, **kwargs: model)
            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)
            response = await client.post(URL, json=BODY, headers=AUTH)
            events = parse_sse(response.text)
            assert events[-1][1]["status"] == "succeeded", response.text
            result = next(data for event, data in events if event == "result")
            assert result["content"]["citations"] == [
                {
                    "index": 1,
                    "document_name": "Fire Code.md",
                    "document_id": "doc-1",
                    "content_version": "v3",
                    "block_id": "FC-3.2",
                    "chunk_id": None,
                    "page_no": None,
                    "section_path": None,
                    "char_start": None,
                    "char_end": None,
                    "excerpt": "Exits stay clear.",
                    "object_type_id": "clause",
                    "tool_call_id": "search-1",
                }
            ]

    asyncio.run(run())


@pytest.mark.parametrize("mode", ["first", None])
def test_first_call_of_a_question_thinks_and_the_rest_do_not(monkeypatch, mode):
    """x-bkn-agent-thinking-mode: first sends each question's first model call (which decides
    what the question needs) to a model with thinking on, and the reads and answer after it to
    the one without; without the header no thinking model is built."""
    from contextlib import asynccontextmanager

    from langchain_core.language_models.fake_chat_models import FakeMessagesListChatModel
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import graph

    class Model(FakeMessagesListChatModel):
        def bind_tools(self, tools, **kwargs):
            return self

    async def run():
        async with environment(monkeypatch, stream=False) as (client, _, _):
            async def query(kn_id: str) -> str:
                """Read the selected network."""
                return "Network answer"

            tool = StructuredTool.from_function(
                coroutine=query,
                name="query",
                metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
            )

            async def tools(*args, **kwargs):
                return [tool]

            saver = MemorySaver()

            @asynccontextmanager
            async def checkpoint():
                yield saver

            read = AIMessage(content="", tool_calls=[{"name": "query", "args": {"kn_id": "network-1"}, "id": "c1"}])
            answer = AIMessage(content="Final answer")
            # The thinking model only ever reads; the other one, used after it, answers. A reply
            # never meant to be reached ends each list, so `i` counts the replies used.
            unused = AIMessage(content="unused")
            thinker = Model(responses=[read, unused])
            plain = Model(responses=[read, answer, unused] if mode is None else [answer, unused])
            built = []

            def build(*args, thinking=None, **kwargs):
                built.append(thinking)
                return thinker if thinking == "enabled" else plain

            monkeypatch.setattr(graph, "load_tools", tools)
            monkeypatch.setattr(graph, "build_chat_model", build)
            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)
            headers = {**AUTH, **({"x-bkn-agent-thinking-mode": mode} if mode else {})}
            response = await client.post(URL, json=BODY, headers=headers)
            events = parse_sse(response.text)
            assert events[-1][1]["status"] == "succeeded", response.text
            result = next(data for event, data in events if event == "result")
            assert result["content"]["answer"] == "Final answer"
            if mode == "first":
                assert "enabled" in built
                assert (thinker.i, plain.i) == (1, 1)
            else:
                assert "enabled" not in built
                assert (thinker.i, plain.i) == (0, 2)

    asyncio.run(run())


def test_http_cancel_stops_active_stream_and_persists_terminal(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, _):
            started = asyncio.Event()

            async def blocking(
                session, agent, req, account_id, account_type, *, public
            ):
                await dao.touch_thread(
                    session, req.thread_id, agent.agent_id, account_id
                )

                async def events():
                    started.set()
                    await asyncio.Event().wait()
                    yield "unused"

                return events()

            monkeypatch.setattr(executions, "stream_chat", blocking)
            pending = asyncio.create_task(client.post(URL, json=BODY, headers=AUTH))
            await asyncio.wait_for(started.wait(), 2)
            async with factory() as session:
                row = (await session.execute(select(TaskRow))).scalar_one()
                run_id = row.f_task_id
            response = await client.post(f"{URL}/{run_id}/cancel", headers=AUTH)
            assert response.status_code == 200
            stream = await asyncio.wait_for(pending, 2)
            assert parse_sse(stream.text)[-1][1]["status"] == "cancelled"
            assert (await client.get(f"{URL}/{run_id}", headers=AUTH)).json()[
                "status"
            ] == "cancelled"

    asyncio.run(run())


def without_heartbeats(text):
    return "".join(
        f"{block}\n\n"
        for block in text.split("\n\n")
        if block and not block.startswith(":")
    )


def test_quiet_stream_sends_heartbeats_and_still_ends_with_the_result(monkeypatch):
    """#3272: a run quiet for longer than a proxy's read timeout lost its connection and was
    cancelled; comment lines now keep the stream alive between the events."""
    from app.config import config

    async def run():
        async with environment(monkeypatch) as (client, _, _calls):

            async def quiet(session, agent, req, account_id, account_type, *, public):
                await dao.touch_thread(session, req.thread_id, agent.agent_id, account_id)
                public.answer.append("Answer")
                public.prompt_version = 1

                async def events():
                    # A model thinking, or a tool running, sends nothing for a while.
                    await asyncio.sleep(0.3)
                    yield public.event("token", {"content": "Answer"})
                    yield "event: done\ndata: {}\n\n"

                return events()

            monkeypatch.setattr(executions, "stream_chat", quiet)
            monkeypatch.setattr(config, "SSE_HEARTBEAT_S", 0.05)
            response = await client.post(URL, json=BODY, headers=AUTH)
            assert response.status_code == 200, response.text
            blocks = response.text.split("\n\n")
            beats = [i for i, block in enumerate(blocks) if block == ": ping"]
            token = next(i for i, block in enumerate(blocks) if block.startswith("event: token"))
            assert beats and beats[0] < token
            events = parse_sse(without_heartbeats(response.text))
            assert [e for e, _ in events] == ["meta", "token", "usage", "result", "terminal"]
            assert [d["sequence"] for _, d in events] == [1, 2, 3, 4, 5]
            assert events[-1][1]["status"] == "succeeded"

    asyncio.run(run())


def test_cancel_reaches_a_quiet_run_while_heartbeats_are_sent(monkeypatch):
    from app.config import config

    async def run():
        async with environment(monkeypatch) as (client, factory, _):
            started = asyncio.Event()

            async def blocking(session, agent, req, account_id, account_type, *, public):
                await dao.touch_thread(session, req.thread_id, agent.agent_id, account_id)

                async def events():
                    started.set()
                    await asyncio.Event().wait()
                    yield "unused"

                return events()

            monkeypatch.setattr(executions, "stream_chat", blocking)
            monkeypatch.setattr(config, "SSE_HEARTBEAT_S", 0.02)
            pending = asyncio.create_task(client.post(URL, json=BODY, headers=AUTH))
            await asyncio.wait_for(started.wait(), 2)
            await asyncio.sleep(0.1)
            async with factory() as session:
                run_id = (await session.execute(select(TaskRow))).scalar_one().f_task_id
            assert (await client.post(f"{URL}/{run_id}/cancel", headers=AUTH)).status_code == 200
            stream = await asyncio.wait_for(pending, 2)
            assert ": ping" in stream.text.split("\n\n")
            assert parse_sse(without_heartbeats(stream.text))[-1][1]["status"] == "cancelled"
            assert (await client.get(f"{URL}/{run_id}", headers=AUTH)).json()["status"] == "cancelled"

    asyncio.run(run())


def test_setup_timeout_is_failed_and_retry_does_not_restart(monkeypatch):
    from app.config import config

    async def run():
        async with environment(monkeypatch) as (client, _, calls):

            async def slow(*args, **kwargs):
                calls.append("setup")
                await asyncio.Event().wait()

            monkeypatch.setattr(executions, "stream_chat", slow)
            # Leave room for real SQLite commits on a busy CI worker; the
            # model setup deliberately waits forever, so timeout stays certain.
            monkeypatch.setattr(config, "DEFAULT_TIMEOUT_S", 1)
            response = await client.post(URL, json=BODY, headers=AUTH)
            events = parse_sse(response.text)
            assert events[-1][1]["status"] == "failed"
            assert events[-1][1]["error"]["code"] == "BknAgent.Chat.Timeout"
            assert "result" not in [event for event, _ in events]
            run_id = events[0][1]["run_id"]
            state = (await client.get(f"{URL}/{run_id}", headers=AUTH)).json()
            assert state["error"]["code"] == "BknAgent.Chat.Timeout"
            assert (await client.post(URL, json=BODY, headers=AUTH)).status_code == 200
            assert calls == ["setup"]

    asyncio.run(run())


def test_missing_mcp_session_is_failure_in_public_loop(monkeypatch):
    from app.core import graph

    async def run():
        async with environment(monkeypatch, stream=False) as (client, factory, _):
            async with factory() as session:
                row = await session.get(AgentRow, "studio_smart_qa")
                row.f_tools = [{"type": "context_loader"}]
                await session.commit()

            async def unavailable(*args, **kwargs):
                return None

            monkeypatch.setattr(graph.context_loader, "open_session", unavailable)
            monkeypatch.setattr(
                graph,
                "build_chat_model",
                lambda *a, **k: pytest.fail("must not run without MCP"),
            )
            response = await client.post(URL, json=BODY, headers=AUTH)
            events = parse_sse(response.text)
            assert events[-1][1]["status"] == "failed"
            assert events[-1][1]["error"]["code"] == "BknAgent.Execution.Unavailable"
            assert not executions._thread_claims

    asyncio.run(run())


def test_lifecycle_interaction_id_is_persisted_for_managed_execution(monkeypatch):
    from langchain_core.language_models.fake_chat_models import FakeMessagesListChatModel
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import graph
    from app.core.context_loader import ContextLoaderSession

    class Model(FakeMessagesListChatModel):
        def bind_tools(self, tools, **kwargs):
            return self

    async def run():
        async with environment(monkeypatch, stream=False) as (client, factory, _):
            async with factory() as session:
                row = await session.get(AgentRow, "studio_smart_qa")
                row.f_tools = [{"type": "context_loader"}]
                await session.commit()

            async def session(*args, **kwargs):
                return ContextLoaderSession("conversation-1", "interaction-1")

            async def close(*args, **kwargs):
                return None

            async def tools(*args, **kwargs):
                return []

            @asynccontextmanager
            async def checkpoint():
                yield MemorySaver()

            monkeypatch.setattr(graph.context_loader, "open_session", session)
            monkeypatch.setattr(graph.context_loader, "close_session", close)
            monkeypatch.setattr(graph, "load_tools", tools)
            monkeypatch.setattr(graph, "build_chat_model", lambda *args, **kwargs: Model(responses=[AIMessage(content="Answer")]))
            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)

            response = await client.post(URL, json=BODY, headers=AUTH)
            events = parse_sse(response.text)
            assert events[-1][1]["status"] == "succeeded", response.text
            result = next(data for name, data in events if name == "result")
            assert result["content"]["interaction_id"] == "interaction-1"
            run_id = events[0][1]["run_id"]
            persisted = (await client.get(f"{URL}/{run_id}", headers=AUTH)).json()
            assert persisted["result"]["interaction_id"] == "interaction-1"
            replay = parse_sse((await client.post(URL, json=BODY, headers=AUTH)).text)
            assert next(data for name, data in replay if name == "result")["content"]["interaction_id"] == "interaction-1"

    asyncio.run(run())


def test_asgi_disconnect_cleans_up_without_gc(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (_, factory, _):
            disconnected = asyncio.Event()

            async def blocking(
                session, agent, req, account_id, account_type, *, public
            ):
                await dao.touch_thread(
                    session, req.thread_id, agent.agent_id, account_id
                )

                async def events():
                    yield public.event("token", {"content": "partial"})
                    await asyncio.Event().wait()

                return events()

            monkeypatch.setattr(executions, "stream_chat", blocking)
            body = json.dumps(BODY).encode()
            headers = [
                (b"content-type", b"application/json"),
                (b"authorization", b"Bearer token-1"),
            ]
            request_sent = False
            received = []

            async def receive():
                nonlocal request_sent
                if not request_sent:
                    request_sent = True
                    return {"type": "http.request", "body": body, "more_body": False}
                await disconnected.wait()
                return {"type": "http.disconnect"}

            async def send(message):
                received.append(message)
                if b"event: token" in message.get("body", b""):
                    disconnected.set()

            scope = {
                "type": "http",
                "asgi": {"version": "3.0", "spec_version": "2.3"},
                "http_version": "1.1",
                "method": "POST",
                "scheme": "http",
                "path": URL,
                "raw_path": URL.encode(),
                "query_string": b"",
                "headers": headers,
                "server": ("test", 80),
                "client": ("test", 1000),
                "root_path": "",
            }
            await asyncio.wait_for(app(scope, receive, send), 2)
            async with factory() as session:
                row = (await session.execute(select(TaskRow))).scalar_one()
                assert row.f_status == "failed"
                assert row.f_failure_detail == "cancelled"
                assert row.f_output is None
            assert not executions._active
            assert not executions._thread_claims

    asyncio.run(run())


def test_token_dependency_outage_and_malformed_response_fail_closed(monkeypatch):
    async def run():
        import aiohttp

        class Response:
            status = 200

            async def __aenter__(self):
                return self

            async def __aexit__(self, *args):
                pass

            async def json(self):
                return []

        class Client:
            def __init__(self, **kwargs):
                pass

            async def __aenter__(self):
                return self

            async def __aexit__(self, *args):
                pass

            def post(self, url, **kwargs):
                assert kwargs["allow_redirects"] is False
                return Response()

        monkeypatch.setattr(aiohttp, "ClientSession", Client)
        with pytest.raises(HTTPException) as error:
            await public_auth._post("http://auth", data={"token": "private"})
        assert error.value.status_code == 503

        def unavailable(**kwargs):
            raise aiohttp.ClientConnectionError("private details")

        monkeypatch.setattr(aiohttp, "ClientSession", unavailable)
        with pytest.raises(HTTPException) as error:
            await public_auth._post("http://auth", data={"token": "private"})
        assert error.value.status_code == 503
        assert "private details" not in str(error.value.detail)

    asyncio.run(run())


@pytest.mark.parametrize(
    "name",
    ["run_code", "run_shell", "execute_skill", "execute_native_tool"],
)
def test_code_cannot_become_scoped_by_advertising_a_network_field(name):
    async def run():
        async def code(kn_id: str, code: str) -> str:
            """Execute arbitrary code."""
            pytest.fail("arbitrary code must never execute")

        tool = StructuredTool.from_function(
            coroutine=code,
            name=name,
            metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
        )
        assert PublicChat("run", "network-1").guard_tools([tool]) == []

    asyncio.run(run())


def test_mounted_tools_run_on_the_run_network_only():
    """execute_tool runs a tool the network mounted (Context Loader checks the
    mount and network execute); the model may use it, on the run's network."""

    async def run():
        calls = []

        async def execute(**kwargs):
            calls.append(kwargs)
            return "ok"

        schema = {
            "type": "object",
            "properties": {
                "kn_id": {"type": "string"},
                "toolbox_id": {"type": "string"},
                "tool_id": {"type": "string"},
                "arguments": {"type": "object"},
            },
            "required": ["kn_id", "toolbox_id", "tool_id", "arguments"],
        }
        trusted = {"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN}
        tool = StructuredTool.from_function(
            coroutine=execute,
            name="execute_tool",
            description="Run a mounted tool",
            args_schema=schema,
            metadata=trusted,
        )
        # Not from Context Loader: nothing checks the mount, never offered.
        untrusted = tool.model_copy(update={"metadata": {}})
        guarded = PublicChat("run", "network-1").guard_tools([tool, untrusted])
        assert [t.name for t in guarded] == ["execute_tool"]
        args = {"toolbox_id": "box", "tool_id": "t", "arguments": {"q": 1}}
        assert await guarded[0].ainvoke({"kn_id": "network-2", **args}) == "ok"
        assert calls == [{"kn_id": "network-1", **args}]
        # An agent's allowlist still narrows it like any other tool.
        public = PublicChat("run", "network-1")
        public.allowed_tools = {"search_capabilities"}
        assert public.guard_tools([tool]) == []

    asyncio.run(run())


def test_cancelled_real_tool_loop_can_continue_without_replaying_tool(monkeypatch):
    from langchain_core.language_models.fake_chat_models import (
        FakeMessagesListChatModel,
    )
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import graph

    class Model(FakeMessagesListChatModel):
        def bind_tools(self, tools, **kwargs):
            return self

        def _generate(self, messages, *args, **kwargs):
            # A real model rejects assistant tool_calls without matching tool
            # responses before the next user message. The fake must check it.
            pending = set()
            for message in messages:
                if isinstance(message, AIMessage):
                    pending.update(call["id"] for call in message.tool_calls)
                if isinstance(message, ToolMessage):
                    pending.discard(message.tool_call_id)
                if message.type == "human":
                    assert not pending, "unanswered tool calls in resumed history"
            return super()._generate(messages, *args, **kwargs)

    async def run():
        async with environment(monkeypatch, stream=False) as (client, factory, _):
            started = asyncio.Event()
            calls = []

            async def query(kn_id: str) -> str:
                """Read a network."""
                calls.append(kn_id)
                started.set()
                await asyncio.Event().wait()
                return "unreachable"

            tool = StructuredTool.from_function(
                coroutine=query,
                name="query",
                metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
            )

            async def tools(*args, **kwargs):
                return [tool]

            saver = MemorySaver()

            @asynccontextmanager
            async def checkpoint():
                yield saver

            model = Model(
                responses=[
                    AIMessage(
                        content="",
                        tool_calls=[
                            {
                                "name": "query",
                                "args": {"kn_id": "network-1"},
                                "id": "interrupted",
                            }
                        ],
                    )
                ]
            )
            monkeypatch.setattr(graph, "load_tools", tools)
            monkeypatch.setattr(
                graph, "build_chat_model", lambda *args, **kwargs: model
            )
            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)
            pending = asyncio.create_task(client.post(URL, json=BODY, headers=AUTH))
            await asyncio.wait_for(started.wait(), 2)
            async with factory() as session:
                row = (await session.execute(select(TaskRow))).scalar_one()
                run_id, thread_id = row.f_task_id, row.f_parent_thread_id
            await client.post(f"{URL}/{run_id}/cancel", headers=AUTH)
            await asyncio.wait_for(pending, 2)
            model = Model(responses=[AIMessage(content="Continued answer")])
            continued = await client.post(
                URL,
                json={
                    **BODY,
                    "client_request_id": "after-cancel",
                    "thread_id": thread_id,
                },
                headers=AUTH,
            )
            assert parse_sse(continued.text)[-1][1]["status"] == "succeeded", (
                continued.text
            )
            assert calls == ["network-1"]

    asyncio.run(run())


@pytest.mark.parametrize("account_type", ["other", "id_card", "contactor"])
def test_appkey_uses_the_same_user_mapping_as_context_loader(monkeypatch, account_type):
    async def run():
        async def post(*args, **kwargs):
            return {"active": True, "sub": "user-1", "account_type": account_type}

        monkeypatch.setattr(public_auth, "_post", post)
        request = Request(
            {"type": "http", "headers": [(b"authorization", b"Bearer bak_private")]}
        )
        assert await public_auth.get_public_account(request) == Account(
            "user-1", "user"
        )

    asyncio.run(run())


@pytest.mark.parametrize(
    "extra_headers", [{}, {"x-account-id": "victim", "x-account-type": "app"}]
)
@pytest.mark.parametrize("operation_admitted", [False, True])
def test_verified_http_identity_reaches_actual_model_request(
    monkeypatch, extra_headers, operation_admitted
):
    from langchain_core.messages import AIMessageChunk
    from langchain_core.outputs import ChatGenerationChunk
    from langchain_openai import ChatOpenAI
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import graph, llm

    async def run():
        async with environment(monkeypatch, stream=False) as (client, _, _):
            observed = []
            monkeypatch.setattr(
                llm.evidence,
                "new_operation",
                lambda: ("op-test", "event-test") if operation_admitted else ("", None),
            )

            @asynccontextmanager
            async def checkpoint():
                yield MemorySaver()

            async def provider(self, *args, **kwargs):
                observed.append(kwargs.get("extra_headers", {}))
                yield ChatGenerationChunk(message=AIMessageChunk(content="Answer"))

            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)
            monkeypatch.setattr(ChatOpenAI, "_astream", provider)
            response = await client.post(
                URL,
                json=BODY,
                headers={
                    **AUTH,
                    **extra_headers,
                    "x-bkn-effective-subject-id": "victim",
                    "x-bkn-effective-subject-type": "service",
                    "x-bkn-application-principal-id": "victim-app",
                    "x-bkn-delegation-id": "untrusted",
                },
            )
            assert parse_sse(response.text)[-1][1]["status"] == "succeeded", (
                response.text
            )
            assert observed
            assert all(
                headers.get("x-account-id") == "user-1" for headers in observed
            ), observed
            assert all(headers.get("x-account-type") == "user" for headers in observed)
            assert all(headers.get("bkn-request-id") for headers in observed)

    asyncio.run(run())


def test_oauth_introspection_uses_hydra_admin_http_route(monkeypatch):
    from aiohttp import web

    from app.config import config

    real_post = public_auth._post

    async def run():
        requests = []

        async def introspect(request):
            form = await request.post()
            requests.append(dict(form))
            assert "x-account-id" not in request.headers
            return web.json_response(
                {"active": True, "sub": "user-1", "ext": {"visitor_type": "realname"}}
            )

        server = web.Application()
        server.router.add_post("/admin/oauth2/introspect", introspect)
        runner = web.AppRunner(server)
        await runner.setup()
        try:
            await web.TCPSite(runner, "127.0.0.1", 0).start()
            monkeypatch.setattr(
                config, "HYDRA_ADMIN_BASE", f"http://127.0.0.1:{runner.addresses[0][1]}"
            )
            async with environment(monkeypatch) as (client, _, _):
                fake_post = public_auth._post

                async def post(url, **kwargs):
                    if "/authz/checks" in url:
                        return await fake_post(url, **kwargs)
                    return await real_post(url, **kwargs)

                monkeypatch.setattr(public_auth, "_post", post)
                response = await client.post(
                    URL,
                    json=BODY,
                    headers={**AUTH, "x-account-id": "victim", "x-account-type": "app"},
                )
                assert response.status_code == 200, response.text
                assert parse_sse(response.text)[-1][1]["status"] == "succeeded"
                assert requests == [{"token": "token-1"}]
        finally:
            await runner.cleanup()

    asyncio.run(run())


@pytest.mark.parametrize("language,chinese", [("en-US", False), ("zh-CN", True)])
def test_public_tool_error_and_failure_details_follow_request_language(
    monkeypatch, language, chinese
):
    async def run():
        async with environment(monkeypatch) as (client, _, _):

            async def blocked(session, agent, req, account_id, account_type, *, public):
                async def query(**kwargs):
                    pytest.fail("a draft the run did not ask for must not be read")

                tool = StructuredTool.from_function(
                    coroutine=query,
                    name="query",
                    description="Query",
                    args_schema={
                        "type": "object",
                        "properties": {
                            "kn_id": {"type": "string"},
                            "branch": {"type": "string"},
                        },
                    },
                    metadata={
                        "bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN
                    },
                )
                guarded = public.guard_tools([tool])[0]

                async def events():
                    result = await guarded.ainvoke({"kn_id": "network-1", "branch": "draft"})
                    message = ToolMessage(
                        content=result,
                        tool_call_id="blocked",
                        name="query",
                        status="error",
                    )
                    for event in public.updates({"tools": {"messages": [message]}}):
                        yield event
                    yield 'event: error\ndata: {"code":"BknAgent.Execution.Failed"}\n\n'

                return events()

            monkeypatch.setattr(executions, "stream_chat", blocked)
            response = await client.post(
                URL, json=BODY, headers={**AUTH, "Accept-Language": language}
            )
            events = parse_sse(response.text)
            detail = next(
                data["output"] for name, data in events if name == "tool_finished"
            )
            assert detail["code"] == "BknAgent.Execution.ToolScopeMismatch"
            assert (
                any("\u4e00" <= char <= "\u9fff" for char in detail["detail"])
                == chinese
            )
            failure = events[-1][1]["error"]
            assert failure["code"] == "BknAgent.Execution.Failed"
            assert (
                any("\u4e00" <= char <= "\u9fff" for char in failure["detail"])
                == chinese
            )
            run_id = events[0][1]["run_id"]
            read = (
                await client.get(
                    f"{URL}/{run_id}", headers={**AUTH, "Accept-Language": language}
                )
            ).json()
            assert read["error"] == failure

    asyncio.run(run())


def test_large_tool_projection_keeps_a_readable_prefix():
    rows = [{"id": index, "name": f"row-{index}" * 40} for index in range(100)]
    projected = project(json.dumps(rows))
    assert isinstance(projected, str)
    assert projected.startswith('[{"id": 0')
    assert projected.endswith("…[truncated]")
    assert len(projected) <= 16000 + len("…[truncated]")
    # Small results keep their structure.
    assert project('{"value": 7}') == {"value": 7}


def _browser_json(text):
    """JSON.parse: no NaN or Infinity, which Python's json reads without complaint."""

    def reject(constant):
        raise ValueError(f"{constant} is not JSON")

    return json.loads(text, parse_constant=reject)


def test_tool_events_stay_json_a_browser_reads():
    # Read as JSON, this order number is 20260707088 × 10^286646174833: it became
    # Infinity, the browser dropped the whole tool_finished frame and the step
    # never reached the canvas.
    order_no = "20260707088E286646174833"
    public = PublicChat("run", "network-1")
    messages = [
        AIMessage(
            content="",
            tool_calls=[{"name": "run_cypher", "args": {"query": "q"}, "id": "call-1"}],
        ),
        ToolMessage(
            content=json.dumps(
                {
                    "table": {"rows": [{"c": 68, "o": order_no, "code": "007", "n": "1e5"}]},
                    "nested": '{"ratio": NaN, "big": 1e999, "small": 0.5}',
                }
            ),
            tool_call_id="call-1",
            name="run_cypher",
        ),
    ]
    text = "".join(public.updates({"model": {"messages": messages}}))
    frames = [block.splitlines()[1][6:] for block in text.strip().split("\n\n")]
    output = _browser_json(frames[-1])["output"]
    # Texts stay the tool's texts; only JSON objects and arrays are read back.
    assert output["table"]["rows"] == [{"c": 68, "o": order_no, "code": "007", "n": "1e5"}]
    assert output["nested"] == {"ratio": "NaN", "big": "1e999", "small": 0.5}
    # Whatever a provider's progress holds, the frame still parses.
    frame = public.event("tool_finished", {"progress": {"share": float("inf"), "n": 2}})
    assert _browser_json(frame.splitlines()[1][6:])["progress"] == {"share": "inf", "n": 2}


def _closing_model(responses):
    from langchain_core.language_models.fake_chat_models import (
        FakeMessagesListChatModel,
    )

    class Model(FakeMessagesListChatModel):
        def bind_tools(self, tools, **kwargs):
            return self

        def _generate(self, messages, *args, **kwargs):
            # The closing call must not leave tool calls unanswered either.
            pending = set()
            for message in messages:
                if isinstance(message, AIMessage):
                    pending.update(call["id"] for call in message.tool_calls)
                if isinstance(message, ToolMessage):
                    pending.discard(message.tool_call_id)
            assert not pending or self.i < len(self.responses) - 1, (
                "closing call saw unanswered tool calls"
            )
            return super()._generate(messages, *args, **kwargs)

    return Model(responses=responses)


async def _run_closing_turn(
    monkeypatch,
    model,
    limits,
    tool_delay=0,
    tool_result="partial data",
    tool_name="query",
    runs=None,
    build=None,
    agent_tools=None,
    saver=None,
):
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import graph

    async with environment(monkeypatch, stream=False) as (client, factory, _):
        async with factory() as session:
            agent = await session.get(AgentRow, "studio_smart_qa")
            agent.f_limits = limits
            if agent_tools is not None:
                agent.f_tools = agent_tools
            await session.commit()

        async def query(kn_id: str) -> str:
            """Read the selected network."""
            if runs is not None:
                runs.append(kn_id)
            await asyncio.sleep(tool_delay)
            return tool_result

        tool = StructuredTool.from_function(
            coroutine=query,
            name=tool_name,
            metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
        )

        async def tools(*args, **kwargs):
            return [tool]

        saver = saver or MemorySaver()

        @asynccontextmanager
        async def checkpoint():
            yield saver

        monkeypatch.setattr(graph, "load_tools", tools)
        monkeypatch.setattr(graph, "build_chat_model", build or (lambda *args, **kwargs: model))
        monkeypatch.setattr(graph, "open_checkpointer", checkpoint)
        response = await client.post(URL, json=BODY, headers=AUTH)
        events = parse_sse(response.text)
        thread_id = events[0][1]["thread_id"]
        state = saver.get_tuple({"configurable": {"thread_id": thread_id}})
        return events, state.checkpoint["channel_values"]["messages"]


def test_step_limit_closes_with_an_answer_instead_of_failing(monkeypatch):
    def call(call_id):
        return AIMessage(
            content="",
            tool_calls=[
                {"name": "query", "args": {"kn_id": "network-1"}, "id": call_id}
            ],
        )

    model = _closing_model(
        [call("first"), call("second"), AIMessage(content="Closing answer")]
    )

    events, messages = asyncio.run(
        _run_closing_turn(monkeypatch, model, {"max_turns": 1})
    )

    assert events[-1][1]["status"] == "succeeded", events
    result = next(data for event, data in events if event == "result")
    assert result["content"]["answer"] == "Closing answer"
    # The step that asked for a tool is answered, and the closing answer is
    # saved so the next turn continues from it.
    tool_results = {m.tool_call_id for m in messages if isinstance(m, ToolMessage)}
    assert {"first", "second"} <= tool_results
    assert messages[-1].content == "Closing answer"


def test_closing_call_gets_budgeted_tool_results(monkeypatch):
    def call(call_id):
        return AIMessage(
            content="",
            tool_calls=[{"name": "query", "args": {"kn_id": "network-1"}, "id": call_id}],
        )

    base = type(_closing_model([]))
    seen = []

    class Model(base):
        def _generate(self, messages, *args, **kwargs):
            seen.append(messages)
            return super()._generate(messages, *args, **kwargs)

    model = Model(responses=[call("a"), call("b"), call("c"), AIMessage(content="Closing")])
    limits = {"max_turns": 2, "keep_tool_results": 1, "data_result_chars": 1000}
    events, messages = asyncio.run(
        _run_closing_turn(monkeypatch, model, limits, tool_result="x" * 3000)
    )

    assert events[-1][1]["status"] == "succeeded", events
    closing = [m for m in seen[-1] if "[Result of the tool call" in m.content]
    # Every raw result is in the saved thread, but the closing call, like the
    # loop's calls, sees them capped or replaced, never in full.
    assert len(closing) == 3
    assert all(len(m.content) < 1500 for m in closing)
    assert any("omitted to save context" in m.content for m in closing)
    # The interrupted call's fill does not take the kept slot: the newest real
    # result is still visible, truncated, as it was to the loop's last call.
    real = [m for m in closing if "outcome is unavailable" not in m.content]
    assert "Result truncated" in real[-1].content
    saved = [m for m in messages if isinstance(m, ToolMessage) and m.status != "error"]
    assert all(m.content == "x" * 3000 for m in saved)


def test_closing_call_sees_the_tool_history_as_text(monkeypatch):
    # Given structured tool calls and no tools to call, DeepSeek wrote its own
    # tool-call markup as the closing answer.
    base = type(_closing_model([]))
    seen = []

    class Model(base):
        def _generate(self, messages, *args, **kwargs):
            seen.append(messages)
            return super()._generate(messages, *args, **kwargs)

    def call(call_id):
        return AIMessage(
            content="Checking the network.",
            tool_calls=[{"name": "query", "args": {"kn_id": "network-1"}, "id": call_id}],
        )

    model = Model(responses=[call("a"), call("b"), AIMessage(content="Closing")])
    events, messages = asyncio.run(
        _run_closing_turn(monkeypatch, model, {"max_turns": 1}, tool_result="42 rows")
    )

    assert events[-1][1]["status"] == "succeeded", events
    closing = seen[-1]
    assert not any(isinstance(m, ToolMessage) for m in closing)
    assert not any(isinstance(m, AIMessage) and m.tool_calls for m in closing)
    text = "\n".join(str(m.content) for m in closing)
    assert '[Result of the tool call query {"kn_id": "network-1"}]\n42 rows' in text
    assert "Checking the network." in text
    # The saved thread keeps its structured calls for the next turn.
    assert any(isinstance(m, ToolMessage) for m in messages)


def test_closing_call_does_not_think(monkeypatch):
    # A thinking closing call spent the time the loop left it and lost the
    # answer to the overall timeout.
    def call(call_id):
        return AIMessage(
            content="",
            tool_calls=[{"name": "query", "args": {"kn_id": "network-1"}, "id": call_id}],
        )

    loop = _closing_model([call("a"), call("b")])
    closing = _closing_model([AIMessage(content="Closing answer")])
    built = []

    def build(*args, **kwargs):
        built.append(kwargs.get("thinking"))
        return closing if kwargs.get("thinking") == "disabled" else loop

    events, _ = asyncio.run(
        _run_closing_turn(monkeypatch, loop, {"max_turns": 1}, build=build)
    )

    assert events[-1][1]["status"] == "succeeded", events
    result = next(data for event, data in events if event == "result")
    assert result["content"]["answer"] == "Closing answer"
    assert built.count("disabled") == 1


def test_empty_final_message_gets_a_closing_answer(monkeypatch):
    model = _closing_model(
        [AIMessage(content=""), AIMessage(content="Recovered answer")]
    )

    events, _ = asyncio.run(_run_closing_turn(monkeypatch, model, None))

    assert events[-1][1]["status"] == "succeeded", events
    result = next(data for event, data in events if event == "result")
    assert result["content"]["answer"] == "Recovered answer"


def test_turn_whose_thread_stops_reading_back_still_answers_then_says_why(monkeypatch):
    # On MariaDB a question's raw tool results outgrew the read that joins a
    # thread's saved rows: the closing call's read came back cut, and a turn of
    # 51 tool calls ended as BknAgent.Chat.Failed with nothing to show.
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import graph
    from app.core.checkpoint import ThreadUnreadable

    class Saver(MemorySaver):
        """Reads back like a thread whose tool results outgrew the read."""

        async def aget_tuple(self, config):
            saved = await super().aget_tuple(config)
            messages = saved.checkpoint["channel_values"].get("messages", []) if saved else []
            if any(isinstance(m, ToolMessage) for m in messages):
                raise ThreadUnreadable(config["configurable"]["thread_id"])
            return saved

    base = type(_closing_model([]))
    seen = []

    class Model(base):
        def _generate(self, messages, *args, **kwargs):
            seen.append(messages)
            return super()._generate(messages, *args, **kwargs)

    def call(call_id):
        return AIMessage(
            content="",
            tool_calls=[{"name": "query", "args": {"kn_id": "network-1"}, "id": call_id}],
        )

    model = Model(responses=[call("a"), call("b"), AIMessage(content="Closing answer")])
    saver = Saver()

    async def run():
        async with environment(monkeypatch, stream=False) as (client, factory, _):
            async with factory() as session:
                agent = await session.get(AgentRow, "studio_smart_qa")
                agent.f_limits = {"max_turns": 1}
                await session.commit()

            async def query(kn_id: str) -> str:
                """Read the selected network."""
                return "42 rows"

            tool = StructuredTool.from_function(
                coroutine=query,
                name="query",
                metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
            )

            async def tools(*args, **kwargs):
                return [tool]

            @asynccontextmanager
            async def checkpoint():
                yield saver

            monkeypatch.setattr(graph, "load_tools", tools)
            monkeypatch.setattr(graph, "build_chat_model", lambda *args, **kwargs: model)
            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)
            first = parse_sse((await client.post(URL, json=BODY, headers=AUTH)).text)
            thread_id = first[0][1]["thread_id"]
            follow_up = {**BODY, "client_request_id": "request-2", "thread_id": thread_id}
            second = parse_sse((await client.post(URL, json=follow_up, headers=AUTH)).text)
            return first, second, saver.get_tuple({"configurable": {"thread_id": thread_id}})

    first, second, saved = asyncio.run(run())

    # The closing call words the answer from the run's own copy of the thread.
    assert first[-1][1]["status"] == "succeeded", first
    result = next(data for event, data in first if event == "result")
    assert result["content"]["answer"] == "Closing answer"
    closing = "\n".join(str(m.content) for m in seen[-1])
    assert "Question" in closing
    assert '[Result of the tool call query {"kn_id": "network-1"}]\n42 rows' in closing
    # Saving reads the thread first, so the answer is not saved to it.
    saved_messages = saved.checkpoint["channel_values"]["messages"]
    assert not any(m.content == "Closing answer" for m in saved_messages)
    # The next turn cannot read the thread either, and says so.
    assert second[-1][1]["status"] == "failed", second
    error = second[-1][1]["error"]
    assert error["code"] == "BknAgent.Thread.Unreadable"
    assert "Start a new conversation" in error["detail"]


def test_turn_saves_its_thread_once_not_at_every_step(monkeypatch):
    # The thread is one blob of every message. Saved at each step, a turn of
    # 51 tool calls wrote it about a hundred times over.
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import graph

    def call(call_id):
        return AIMessage(
            content="",
            tool_calls=[{"name": "query", "args": {"kn_id": "network-1"}, "id": call_id}],
        )

    model = type(_closing_model([]))(responses=[call("a"), call("b"), AIMessage(content="Answer")])
    saver = MemorySaver()

    async def run():
        async with environment(monkeypatch, stream=False) as (client, _, _):

            async def query(kn_id: str) -> str:
                """Read the selected network."""
                return "42 rows"

            tool = StructuredTool.from_function(
                coroutine=query,
                name="query",
                metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
            )

            async def tools(*args, **kwargs):
                return [tool]

            @asynccontextmanager
            async def checkpoint():
                yield saver

            monkeypatch.setattr(graph, "load_tools", tools)
            monkeypatch.setattr(graph, "build_chat_model", lambda *args, **kwargs: model)
            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)
            return parse_sse((await client.post(URL, json=BODY, headers=AUTH)).text)

    events = asyncio.run(run())

    assert events[-1][1]["status"] == "succeeded", events
    thread_id = events[0][1]["thread_id"]
    saved = saver.get_tuple({"configurable": {"thread_id": thread_id}})
    assert [type(m).__name__ for m in saved.checkpoint["channel_values"]["messages"]] == [
        "HumanMessage",
        "AIMessage",
        "ToolMessage",
        "AIMessage",
        "ToolMessage",
        "AIMessage",
    ]
    # One checkpoint and one copy of the message list for the whole turn.
    assert len(list(saver.list({"configurable": {"thread_id": thread_id}}))) == 1
    assert len([key for key in saver.blobs if key[0] == thread_id and key[2] == "messages"]) == 1


def test_run_copy_of_the_thread_follows_summarization():
    from langchain_core.messages import HumanMessage, RemoveMessage
    from langgraph.graph.message import REMOVE_ALL_MESSAGES

    public = PublicChat("run-1", "network-1")
    earlier = [
        HumanMessage(content="Earlier", id="h1"),
        AIMessage(content="Earlier answer", id="a1"),
    ]
    public.remember(earlier)
    public.record([*earlier, ("user", "Question")])
    question = public.thread[-1]
    updates = [
        {
            "TurnSummarization.before_model": {
                "messages": [
                    RemoveMessage(id=REMOVE_ALL_MESSAGES),
                    HumanMessage(content="Summary of earlier", id="s1"),
                    question,
                ]
            }
        },
        {
            "model": {
                "messages": [
                    AIMessage(
                        content="",
                        tool_calls=[{"name": "query", "args": {}, "id": "c1"}],
                        id="a2",
                    )
                ]
            }
        },
        {"tools": {"messages": [ToolMessage(content="rows", tool_call_id="c1", name="query", id="t1")]}},
    ]
    for update in updates:
        list(public.updates(update))

    assert [m.content for m in public.thread] == ["Summary of earlier", "Question", "", "rows"]


def test_thread_messages_fall_back_to_the_run_copy_only_when_the_thread_is_unreadable():
    from app.core.checkpoint import ThreadUnreadable

    class Graph:
        def __init__(self, failure=None):
            self.failure = failure

        async def aget_state(self, cfg):
            if self.failure:
                raise self.failure
            return type("State", (), {"values": {"messages": ["saved"]}})()

    public = PublicChat("run-1", "network-1")
    public.record([("user", "Question")])

    assert asyncio.run(public.thread_messages(Graph(), {})) == ["saved"]
    copy = asyncio.run(public.thread_messages(Graph(ThreadUnreadable("t")), {}))
    assert [m.content for m in copy] == ["Question"]
    # Any other failure is not a cut read and still fails the turn.
    with pytest.raises(RuntimeError):
        asyncio.run(public.thread_messages(Graph(RuntimeError("down")), {}))


def test_closing_answer_joins_the_run_copy_when_the_thread_is_unreadable():
    # A structured run extracts from the thread after the closing call. With the
    # thread unreadable it reads the run's copy, which must hold the closing
    # call's results for interrupted calls and its answer, or the extraction
    # sends a tool call with no result and the model rejects it.
    from types import SimpleNamespace

    from app.core.agent_settings import shared_limits
    from app.core.checkpoint import ThreadUnreadable

    class Graph:
        async def aget_state(self, cfg):
            raise ThreadUnreadable("thread-1")

        async def aupdate_state(self, cfg, values):
            raise ThreadUnreadable("thread-1")

    public = PublicChat("run-1", "network-1")
    public.record(
        [
            ("user", "Question"),
            AIMessage(
                content="",
                tool_calls=[{"name": "query", "args": {"kn_id": "network-1"}, "id": "cut"}],
            ),
        ]
    )

    async def run():
        async for _ in public.finalize(
            Graph(),
            {},
            _closing_model([AIMessage(content="Closing answer")]),
            "System",
            shared_limits(SimpleNamespace(limits=None)),
        ):
            pass
        return await public.thread_messages(Graph(), {})

    copy = asyncio.run(run())

    assert [type(m).__name__ for m in copy] == [
        "HumanMessage",
        "AIMessage",
        "ToolMessage",
        "AIMessage",
    ]
    assert copy[2].tool_call_id == "cut"
    assert copy[-1].content == "Closing answer"


@pytest.mark.parametrize("out_of_steps", [True, False])
def test_the_closing_call_is_told_why_it_is_made(out_of_steps):
    """The user is told the reason: "out of calls" must not be said when a reply was too long."""
    from types import SimpleNamespace

    from langchain_core.messages import AIMessageChunk, HumanMessage

    from app.core.agent_settings import shared_limits

    asked = []

    class Graph:
        async def aget_state(self, cfg):
            return SimpleNamespace(values={"messages": [HumanMessage("Question")]})

        async def aupdate_state(self, cfg, values):
            pass

    class Model:
        async def astream(self, request):
            asked.append(request[0].content)
            yield AIMessageChunk("Closing answer")

    public = PublicChat("run-1", "network-1")
    public.out_of_steps = out_of_steps

    async def run():
        return [text async for text in public.finalize(Graph(), {}, Model(), "System", shared_limits(SimpleNamespace(limits=None)))]

    assert asyncio.run(run()) == ["Closing answer"]
    assert ("are used up" in asked[0]) is out_of_steps
    assert ("No limit on the number of calls was reached" in asked[0]) is not out_of_steps


@pytest.fixture
def reviewing_provider():
    """A built-in provider whose check calls any answer saying 8 cases wrong:
    the run found 10. It records every answer it checks."""
    from pydantic import BaseModel

    from app.core import builtin_tools

    class Context(BaseModel):
        pass

    def review(run, question, answer):
        run.state.setdefault("checked", []).append(answer)
        if "unreadable" in answer:
            raise RuntimeError("check failed")
        return "The answer says 8 cases; the canvas shows 10 cases." if "8 cases" in answer else None

    provider = builtin_tools.Provider(
        name="test_review",
        tool_names=frozenset(),
        context_key="canvas",
        context_model=Context,
        factory=lambda run: [],
        result_key="canvas_result",
        result=lambda run: {"checked": run.state.get("checked", [])},
        review=review,
    )
    builtin_tools.register(provider)
    try:
        yield provider
    finally:
        builtin_tools.unregister(provider.name)
        builtin_tools.set_current(None)


_REVIEWED = [{"type": "builtin", "provider": "test_review"}]


def _review_turn(monkeypatch, answer, rewrite, **kwargs):
    """One turn answered by the loop model, any rewrite by the tool-free model."""
    base = type(_closing_model([]))
    rewrites = []

    class Rewriter(base):
        def _generate(self, messages, *args, **kwargs):
            rewrites.append(messages)
            return super()._generate(messages, *args, **kwargs)

    loop = _closing_model([AIMessage(content=answer)])
    closing = Rewriter(responses=[AIMessage(content=rewrite)])

    def build(*args, **kwargs):
        return closing if kwargs.get("thinking") == "disabled" else loop

    events, messages = asyncio.run(
        _run_closing_turn(monkeypatch, loop, None, build=build, agent_tools=_REVIEWED, **kwargs)
    )
    return events, messages, rewrites


def test_a_figure_the_check_disputes_is_rewritten_once(monkeypatch, reviewing_provider):
    events, messages, rewrites = _review_turn(
        monkeypatch, "There are 8 cases.", "There are 10 cases."
    )

    assert events[-1][1]["status"] == "succeeded", events
    result = next(data for event, data in events if event == "result")["content"]
    assert result["answer"] == "There are 10 cases."
    # The rewrite is checked too, and the provider's result sees that last check.
    assert result["canvas_result"] == {"checked": ["There are 8 cases.", "There are 10 cases."]}
    # One tool-free call, told what disagrees, rewrites the answer it sees.
    assert len(rewrites) == 1
    assert "the canvas shows 10 cases" in rewrites[0][-1].content
    assert any(m.content == "There are 8 cases." for m in rewrites[0] if isinstance(m, AIMessage))
    # The rewrite is not streamed: tokens carried the answer as it was written.
    tokens = "".join(data["content"] for event, data in events if event == "token")
    assert tokens == "There are 8 cases."
    # The thread keeps the rewrite in the answer's place for the next turn.
    answers = [m.content for m in messages if isinstance(m, AIMessage)]
    assert answers == ["There are 10 cases."]


def test_a_disputed_answer_is_rewritten_when_the_thread_is_unreadable(
    monkeypatch, reviewing_provider
):
    # The rewrite reads the answer from the run's copy when the saved thread no
    # longer reads back; the rewrite stands, though it cannot be saved.
    from langgraph.checkpoint.memory import MemorySaver

    from app.core.checkpoint import ThreadUnreadable

    class Saver(MemorySaver):
        async def aget_tuple(self, config):
            saved = await super().aget_tuple(config)
            messages = saved.checkpoint["channel_values"].get("messages", []) if saved else []
            if any(isinstance(m, AIMessage) for m in messages):
                raise ThreadUnreadable(config["configurable"]["thread_id"])
            return saved

    events, messages, rewrites = _review_turn(
        monkeypatch, "There are 8 cases.", "There are 10 cases.", saver=Saver()
    )

    assert events[-1][1]["status"] == "succeeded", events
    result = next(data for event, data in events if event == "result")["content"]
    assert result["answer"] == "There are 10 cases."
    assert len(rewrites) == 1
    assert any(m.content == "There are 8 cases." for m in rewrites[0] if isinstance(m, AIMessage))
    # Not saved: the thread still holds the answer as first written.
    assert [m.content for m in messages if isinstance(m, AIMessage)] == ["There are 8 cases."]


def test_a_rewrite_that_still_disagrees_is_not_rewritten_again(monkeypatch, reviewing_provider):
    events, _, rewrites = _review_turn(
        monkeypatch, "There are 8 cases.", "Still 8 cases."
    )

    result = next(data for event, data in events if event == "result")["content"]
    assert result["answer"] == "Still 8 cases."
    assert len(rewrites) == 1
    assert result["canvas_result"]["checked"] == ["There are 8 cases.", "Still 8 cases."]


@pytest.mark.parametrize("rewrite", ["", "<\uff5c\uff5cDSML\uff5ctool_calls>"])
def test_a_rewrite_without_words_keeps_the_answer(monkeypatch, reviewing_provider, rewrite):
    events, messages, rewrites = _review_turn(monkeypatch, "There are 8 cases.", rewrite)

    assert events[-1][1]["status"] == "succeeded", events
    result = next(data for event, data in events if event == "result")["content"]
    assert len(rewrites) == 1
    assert result["answer"] == "There are 8 cases."
    # The last check saw the answer the run returns.
    assert result["canvas_result"]["checked"] == ["There are 8 cases."]
    assert [m.content for m in messages if isinstance(m, AIMessage)] == ["There are 8 cases."]


def test_an_answer_the_check_accepts_is_returned_as_written(monkeypatch, reviewing_provider):
    events, _, rewrites = _review_turn(monkeypatch, "There are 10 cases.", "unused")

    result = next(data for event, data in events if event == "result")["content"]
    assert result["answer"] == "There are 10 cases."
    assert result["canvas_result"]["checked"] == ["There are 10 cases."]
    assert rewrites == []


def test_no_rewrite_without_time_left_for_it(monkeypatch, reviewing_provider):
    from app.core import graph

    # More time to keep for after the rewrite than the run has.
    monkeypatch.setattr(graph, "_AFTER_REVIEW_S", 10_000.0)
    events, _, rewrites = _review_turn(monkeypatch, "There are 8 cases.", "There are 10 cases.")

    assert events[-1][1]["status"] == "succeeded", events
    result = next(data for event, data in events if event == "result")["content"]
    assert result["answer"] == "There are 8 cases."
    assert rewrites == []


def test_a_rewrite_out_of_time_keeps_the_answer(monkeypatch, reviewing_provider):
    from app.core import public_chat

    started = []

    async def slow(*args, **kwargs):
        started.append(1)
        await asyncio.sleep(60)

    # The run's own timeout is far off; only the rewrite's share runs out.
    monkeypatch.setattr(public_chat.PublicChat, "revise", slow)
    monkeypatch.setattr(public_chat, "_REVIEW_MIN_S", 0.0)
    from app.core import graph

    monkeypatch.setattr(graph, "_AFTER_REVIEW_S", graph.config.DEFAULT_TIMEOUT_S - 1.0)
    events, _, _ = _review_turn(monkeypatch, "There are 8 cases.", "unused")

    assert started == [1]
    assert events[-1][1]["status"] == "succeeded", events
    result = next(data for event, data in events if event == "result")["content"]
    assert result["answer"] == "There are 8 cases."


def test_a_check_that_fails_leaves_the_answer(monkeypatch, reviewing_provider):
    answer = "There are 8 cases, in an unreadable table."
    events, _, rewrites = _review_turn(monkeypatch, answer, "There are 10 cases.")

    assert events[-1][1]["status"] == "succeeded", events
    result = next(data for event, data in events if event == "result")["content"]
    assert result["answer"] == answer
    assert rewrites == []


def test_answer_excludes_narration_spoken_before_tool_calls(monkeypatch):
    model = _closing_model(
        [
            AIMessage(
                content="Let me look that up first.",
                tool_calls=[
                    {"name": "query", "args": {"kn_id": "network-1"}, "id": "call"}
                ],
            ),
            AIMessage(content="Final answer"),
        ]
    )

    events, _ = asyncio.run(_run_closing_turn(monkeypatch, model, None))

    tokens = "".join(data["content"] for event, data in events if event == "token")
    result = next(data for event, data in events if event == "result")
    # Progress still streams, but the committed answer is the last message only.
    assert "Let me look that up first." in tokens
    assert result["content"]["answer"] == "Final answer"


def test_time_budget_keeps_room_to_close_with_an_answer(monkeypatch):
    model = _closing_model(
        [
            AIMessage(
                content="",
                tool_calls=[
                    {"name": "query", "args": {"kn_id": "network-1"}, "id": "slow"}
                ],
            ),
            AIMessage(content="Answer from what was found"),
        ]
    )

    # timeout_s=1 leaves 0.2s after the loop; the tool alone would take 3s.
    events, messages = asyncio.run(
        _run_closing_turn(monkeypatch, model, {"timeout_s": 1}, tool_delay=3)
    )

    assert events[-1][1]["status"] == "succeeded", events
    result = next(data for event, data in events if event == "result")
    assert result["content"]["answer"] == "Answer from what was found"
    # The interrupted call is answered as unknown, never replayed as success.
    assert any(
        isinstance(m, ToolMessage) and m.tool_call_id == "slow" and m.status == "error"
        for m in messages
    )


def test_malformed_tool_result_is_a_failed_call_not_a_failed_turn():
    async def run():
        async def query(kn_id: str) -> str:
            """Read the network."""
            raise RuntimeError(
                "Invalid structured content returned by tool query: None is not of type 'array'"
            )

        tool = StructuredTool.from_function(
            coroutine=query,
            name="query",
            metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
        )
        guarded = PublicChat("run", "network-1").guard_tools([tool])[0]
        result = await guarded.ainvoke({"kn_id": "network-1"})
        assert "Invalid structured content" in result

    asyncio.run(run())


def test_streamed_reasoning_is_kept_by_the_model_client():
    from app.core.llm import TraceChatOpenAI
    from langchain_core.messages import AIMessageChunk

    model = TraceChatOpenAI(base_url="http://unused", api_key="x", model="m")
    chunk = {
        "choices": [
            {
                "index": 0,
                "delta": {
                    "role": "assistant",
                    "content": "",
                    "reasoning_content": "think",
                },
            }
        ]
    }
    generation = model._convert_chunk_to_generation_chunk(chunk, AIMessageChunk, {})
    assert generation.message.additional_kwargs["reasoning_content"] == "think"
    assert generation.message.content == ""


def test_reasoning_streams_as_its_own_event_and_stays_out_of_the_answer(monkeypatch):
    from langchain_core.language_models.chat_models import BaseChatModel
    from langchain_core.messages import AIMessageChunk
    from langchain_core.outputs import ChatGeneration, ChatGenerationChunk, ChatResult
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import graph

    class Thinking(BaseChatModel):
        @property
        def _llm_type(self):
            return "thinking"

        def bind_tools(self, tools, **kwargs):
            return self

        def _generate(self, messages, stop=None, run_manager=None, **kwargs):
            return ChatResult(
                generations=[ChatGeneration(message=AIMessage(content="Answer"))]
            )

        async def _astream(self, messages, stop=None, run_manager=None, **kwargs):
            yield ChatGenerationChunk(
                message=AIMessageChunk(
                    content="", additional_kwargs={"reasoning_content": "Let me think"}
                )
            )
            yield ChatGenerationChunk(message=AIMessageChunk(content="Answer"))

    async def run():
        async with environment(monkeypatch, stream=False) as (client, _, _):
            saver = MemorySaver()

            @asynccontextmanager
            async def checkpoint():
                yield saver

            async def tools(*args, **kwargs):
                return []

            monkeypatch.setattr(graph, "load_tools", tools)
            monkeypatch.setattr(graph, "build_chat_model", lambda *a, **k: Thinking())
            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)
            response = await client.post(URL, json=BODY, headers=AUTH)
            events = parse_sse(response.text)
            assert events[-1][1]["status"] == "succeeded", response.text
            reasoning = [
                data["content"] for event, data in events if event == "reasoning"
            ]
            assert reasoning == ["Let me think"]
            result = next(data for event, data in events if event == "result")
            assert result["content"]["answer"] == "Answer"

    asyncio.run(run())


def test_reasoning_tokens_are_sent_in_pieces_before_the_next_event(monkeypatch):
    from app.core import public_chat

    chat = public_chat.PublicChat(run_id="run", kn_id="kn")
    monkeypatch.setattr(public_chat.time, "monotonic", lambda: 100.0)
    held = [chat.reasoning(t) for t in ["Let", " me", " think"]]
    assert held == ["", "", ""]

    out = parse_sse(chat.event("token", {"content": "Answer"}))
    assert out == [
        ("reasoning", {"content": "Let me think", "run_id": "run", "sequence": 1}),
        ("token", {"content": "Answer", "run_id": "run", "sequence": 2}),
    ]
    # Nothing held, nothing prepended.
    assert parse_sse(chat.event("usage", {}))[0][0] == "usage"


def test_reasoning_is_flushed_once_enough_text_or_time_gathers(monkeypatch):
    from app.core import public_chat

    clock = [0.0]
    monkeypatch.setattr(public_chat.time, "monotonic", lambda: clock[0])
    chat = public_chat.PublicChat(run_id="run", kn_id="kn")

    assert chat.reasoning("x" * (public_chat.REASONING_FLUSH_CHARS - 1)) == ""
    sent = parse_sse(chat.reasoning("y"))
    assert sent[0][1]["content"] == "x" * (public_chat.REASONING_FLUSH_CHARS - 1) + "y"

    assert chat.reasoning("slow") == ""
    clock[0] += public_chat.REASONING_FLUSH_S
    assert parse_sse(chat.reasoning(" thought"))[0][1]["content"] == "slow thought"


def test_model_sees_capped_and_cleared_tool_results_but_history_keeps_them(monkeypatch):
    from langchain_core.language_models.fake_chat_models import (
        FakeMessagesListChatModel,
    )

    seen = []

    class Model(FakeMessagesListChatModel):
        def bind_tools(self, tools, **kwargs):
            return self

        def _generate(self, messages, *args, **kwargs):
            seen.append([m for m in messages if isinstance(m, ToolMessage)])
            return super()._generate(messages, *args, **kwargs)

    def call(call_id):
        return AIMessage(
            content="",
            tool_calls=[
                {"name": "query", "args": {"kn_id": "network-1"}, "id": call_id}
            ],
        )

    model = Model(
        responses=[call(f"c{i}") for i in range(4)] + [AIMessage(content="Done")]
    )

    limits = {"keep_tool_results": 2, "data_result_chars": 1000, "max_turns": 10}
    events, messages = asyncio.run(
        _run_closing_turn(monkeypatch, model, limits, tool_result="x" * 3000)
    )

    assert events[-1][1]["status"] == "succeeded", events
    last = seen[-1]
    # Only the two most recent results are kept, each capped with a note.
    full = [m for m in last if "Result truncated" in m.content]
    cleared = [m for m in last if "omitted to save context" in m.content]
    assert len(full) == 2 and len(cleared) == 2
    assert all(len(m.content) < 1500 for m in full)
    # The saved thread keeps every result in full.
    saved = [m for m in messages if isinstance(m, ToolMessage)]
    assert len(saved) == 4 and all(m.content == "x" * 3000 for m in saved)


def test_cap_tool_message_uses_the_wider_schema_cap():
    from app.core.context_budget import cap_tool_message

    data = ToolMessage(content="y" * 5000, tool_call_id="1", name="run_sql")
    schema = ToolMessage(content="y" * 5000, tool_call_id="2", name="get_kn_detail")
    assert "Result truncated" in cap_tool_message(data, 1000, 8000).content
    assert cap_tool_message(schema, 1000, 8000) is schema


def test_earlier_questions_bring_answers_but_not_their_tool_results():
    from langchain_core.messages import HumanMessage

    from app.core.context_budget import ToolResultBudget

    class Request:
        def __init__(self, messages):
            self.messages = messages

        def override(self, messages):
            return Request(messages)

    history = [
        HumanMessage(content="first"),
        AIMessage(content="", tool_calls=[{"name": "q", "args": {}, "id": "a"}]),
        ToolMessage(content="old rows", tool_call_id="a", name="q"),
        AIMessage(content="First answer"),
        HumanMessage(content="second"),
        AIMessage(content="", tool_calls=[{"name": "q", "args": {}, "id": "b"}]),
        ToolMessage(content="new rows", tool_call_id="b", name="q"),
    ]
    sent = ToolResultBudget(1000, 1000, keep=3)._request(Request(history)).messages
    assert "earlier question omitted" in sent[2].content
    assert sent[3].content == "First answer"
    assert sent[6].content == "new rows"
    # The saved history is untouched.
    assert history[2].content == "old rows"


class _Request:
    def __init__(self, messages):
        self.messages = messages

    def override(self, messages):
        return _Request(messages)


def _turn(*sizes, name="run_cypher"):
    """One question whose tool calls return results of the given sizes."""
    from langchain_core.messages import HumanMessage

    messages = [HumanMessage(content="list every material")]
    for i, size in enumerate(sizes):
        call = {"name": name, "args": {"query": f"MATCH page {i}"}, "id": f"c{i}"}
        messages.append(AIMessage(content="", tool_calls=[call]))
        messages.append(ToolMessage(content="r" * size, tool_call_id=f"c{i}", name=name))
    return messages


def test_results_that_fit_the_budget_stay_visible_together():
    from app.core.context_budget import ToolResultBudget

    # keep=2 at 1000 chars allows 2000 chars: the newest large result and the
    # three small ones fit, the oldest large one does not.
    history = _turn(900, 100, 100, 100, 900)
    sent = ToolResultBudget(1000, 1000, keep=2)._request(_Request(history)).messages
    results = [m.content for m in sent if isinstance(m, ToolMessage)]
    assert results[1:] == ["r" * 100] * 3 + ["r" * 900]
    assert "omitted to save context" in results[0]
    # The placeholder names the call, so the model knows what it already ran.
    assert 'run_cypher {"query": "MATCH page 0"}' in results[0]
    assert "about 900 characters" in results[0]


def test_keep_holds_even_when_results_exceed_the_budget():
    from app.core.context_budget import ToolResultBudget

    sent = ToolResultBudget(1000, 1000, keep=2)._request(
        _Request(_turn(3000, 3000, 3000))
    ).messages
    results = [m.content for m in sent if isinstance(m, ToolMessage)]
    assert "omitted to save context" in results[0]
    assert all("Result truncated" in r for r in results[1:])


def test_truncation_note_asks_for_fewer_columns_not_pages():
    from app.core.context_budget import cap_tool_message

    note = cap_tool_message(
        ToolMessage(content="y" * 5000, tool_call_id="1", name="run_cypher"), 1000, 8000
    ).content
    assert "only the columns you need" in note
    assert "most compact response format" in note
    assert "do not split the rows into pages" in note


def test_a_repeated_read_in_the_same_question_reuses_its_result():
    from langchain_core.messages import HumanMessage

    from app.core.context_budget import earlier_result

    query = {"query": "MATCH (b) RETURN b"}
    earlier = [
        HumanMessage(content="first"),
        AIMessage(content="", tool_calls=[{"name": "run_cypher", "args": query, "id": "old"}]),
        ToolMessage(content="stale rows", tool_call_id="old", name="run_cypher"),
        AIMessage(content="First answer"),
        HumanMessage(content="second"),
    ]
    # A result from an earlier question is not reused: the data may have changed.
    again = {"name": "run_cypher", "args": query, "id": "new"}
    assert earlier_result(earlier, again) is None

    first = {"name": "run_cypher", "args": dict(reversed(list(query.items()))), "id": "a"}
    messages = earlier + [
        AIMessage(content="", tool_calls=[first]),
        ToolMessage(content="rows", tool_call_id="a", name="run_cypher"),
        AIMessage(content="", tool_calls=[again]),
    ]
    assert earlier_result(messages, again).content == "rows"
    # A failed result is retried, and calls that are not reads always run.
    messages[-2] = ToolMessage(
        content="boom", tool_call_id="a", name="run_cypher", status="error"
    )
    assert earlier_result(messages, again) is None
    assert earlier_result(messages, {**again, "name": "run_code"}) is None


def test_a_write_since_the_read_makes_it_run_again():
    from app.core.context_budget import earlier_result

    read = {"name": "run_cypher", "args": {"query": "MATCH (o) RETURN o"}, "id": "a"}
    write = {"name": "execute_action", "args": {"action": "close"}, "id": "w"}
    again = {**read, "id": "b"}
    messages = _turn() + [
        AIMessage(content="", tool_calls=[read]),
        ToolMessage(content="open", tool_call_id="a", name="run_cypher"),
        AIMessage(content="", tool_calls=[write]),
        ToolMessage(content="done", tool_call_id="w", name="execute_action"),
        AIMessage(content="", tool_calls=[again]),
    ]
    assert earlier_result(messages, again) is None

    # A write run beside the read leaves its order unknown, so it counts too.
    beside = _turn() + [
        AIMessage(content="", tool_calls=[read, write]),
        ToolMessage(content="open", tool_call_id="a", name="run_cypher"),
        ToolMessage(content="done", tool_call_id="w", name="execute_action"),
        AIMessage(content="", tool_calls=[again]),
    ]
    assert earlier_result(beside, again) is None

    # Other reads in between do not count as writes.
    explore = {"name": "explore_subgraph", "args": {"start": "o1"}, "id": "e"}
    reads = _turn() + [
        AIMessage(content="", tool_calls=[read]),
        ToolMessage(content="open", tool_call_id="a", name="run_cypher"),
        AIMessage(content="", tool_calls=[explore]),
        ToolMessage(content="graph", tool_call_id="e", name="explore_subgraph"),
        AIMessage(content="", tool_calls=[again]),
    ]
    assert earlier_result(reads, again).content == "open"


def test_public_execution_reuses_a_repeated_read(monkeypatch):
    def call(call_id):
        return AIMessage(
            content="",
            tool_calls=[
                {"name": "run_cypher", "args": {"kn_id": "network-1"}, "id": call_id}
            ],
        )

    model = _closing_model([call("first"), call("again"), AIMessage(content="Done")])
    runs = []
    events, messages = asyncio.run(
        _run_closing_turn(
            monkeypatch, model, None, tool_name="run_cypher", tool_result="rows", runs=runs
        )
    )

    assert events[-1][1]["status"] == "succeeded", events
    # The tool ran once; the repeat was answered from the saved result.
    assert runs == ["network-1"]
    results = {m.tool_call_id: m.content for m in messages if isinstance(m, ToolMessage)}
    assert results == {"first": "rows", "again": "rows"}


def test_repeated_read_cache_answers_without_calling_the_tool():
    from app.core.context_budget import RepeatedReadCache

    call = {"name": "run_cypher", "args": {"query": "MATCH page 0"}, "id": "again"}

    class ToolRequest:
        state = {"messages": _turn(10) + [AIMessage(content="", tool_calls=[call])]}
        tool_call = call

    def handler(_request):
        raise AssertionError("the tool must not run again")

    reply = RepeatedReadCache().wrap_tool_call(ToolRequest(), handler)
    assert reply.tool_call_id == "again" and reply.content == "r" * 10


def _summarizer(model=None):
    from app.core.context_budget import TurnSummarization

    return TurnSummarization(
        model or FakeMessagesListChatModel(responses=[AIMessage(content="summary")]),
        trigger=("tokens", 10), keep=("messages", 2), trim_tokens_to_summarize=4000
    )


def test_summarization_never_folds_the_current_question_away():
    from langchain_core.messages import HumanMessage

    summarizer = _summarizer()
    # One long question: LangChain would cut inside it and drop the question.
    assert summarizer._determine_cutoff_index(_turn(*[100] * 10)) == 0

    earlier = [HumanMessage(content="first"), AIMessage(content="First answer")]
    messages = earlier + _turn(*[100] * 10)
    assert summarizer._determine_cutoff_index(messages) == len(earlier)

    # Only an earlier summary before the question: nothing new to summarize.
    # LangChain's own summary message, so a change to its marker shows up here.
    summary = summarizer._build_new_messages("summary")[0]
    assert summarizer._determine_cutoff_index([summary] + _turn(*[100] * 10)) == 0

    # The files and the page that came with the question stay with it.
    files = attached_files([{"name": "a.txt", "text": "What the question is about"}])
    assert summarizer._determine_cutoff_index([files] + _turn(*[100] * 10)) == 0
    assert summarizer._determine_cutoff_index(earlier + [files] + _turn(*[100] * 10)) == len(earlier)


def test_summary_input_keeps_the_question_despite_large_tool_results():
    summarizer = _summarizer()
    # Raw results far past the trim window used to leave no question inside it,
    # and the summary became "Previous conversation was too long to summarize."
    trimmed = summarizer._trim_messages_for_summary(
        _turn(*[40000] * 3) + [AIMessage(content="First answer")]
    )
    assert trimmed and trimmed[0].content == "list every material"
    assert all(len(m.content) < 200 for m in trimmed if isinstance(m, ToolMessage))


def test_a_failed_summary_leaves_the_conversation_as_it_is():
    from langchain_core.messages import HumanMessage

    class Away(FakeMessagesListChatModel):
        async def _agenerate(self, *args, **kwargs):
            asked.append(1)
            raise RuntimeError("model unavailable")

    asked = []
    messages = [
        HumanMessage(content="first"), AIMessage(content="First answer " * 20),
        HumanMessage(content="now"),
    ]
    for model in (Away(responses=[]), FakeMessagesListChatModel(responses=[AIMessage(content=" ")])):
        summarizer = _summarizer(model)
        # LangChain made the error text the summary and dropped the messages for good.
        assert asyncio.run(summarizer.abefore_model({"messages": messages}, None)) is None
        # The next step of the same question does not ask again.
        assert asyncio.run(summarizer.abefore_model({"messages": messages}, None)) is None
    assert len(asked) == 1

    update = asyncio.run(_summarizer().abefore_model({"messages": messages}, None))
    assert "summary" in update["messages"][1].content and update["messages"][-1].content == "now"


def _append_only(messages):
    from app.core.context_budget import ToolResultCap

    return ToolResultCap(60000, 60000, keep=3)._request(_Request(messages)).messages


def test_an_append_only_question_keeps_its_results_under_the_total():
    from app.core.context_budget import QUESTION_RESULT_CHARS

    messages = _turn(*[30000] * 12)
    shown = _append_only(messages)
    results = [m for m in shown if isinstance(m, ToolMessage)]
    full = [m for m in results if len(m.content) == 30000]
    assert sum(len(m.content) for m in results) <= QUESTION_RESULT_CHARS
    assert full and full == results[-len(full):], "the newest stay"
    assert all("Earlier tool result omitted" in m.content for m in results[: -len(full)])
    # What is saved keeps the full result.
    assert all(len(m.content) == 30000 for m in messages if isinstance(m, ToolMessage))


def test_an_append_only_question_rarely_changes_what_was_already_sent():
    messages = _turn(*[10000] * 60)
    steps = [i for i, m in enumerate(messages) if isinstance(m, AIMessage)]
    sent = [[m.content for m in _append_only(messages[:i])] for i in steps]
    changed = sum(later[: len(before)] != before for before, later in zip(sent, sent[1:]))
    # 600,000 characters: cleared in blocks, not one result at every step.
    assert 0 < changed <= 10


def test_an_append_only_question_says_which_results_were_never_shown():
    calls = [{"id": f"c{i}", "name": "run_cypher", "args": {"i": i}} for i in range(4)]
    results = [ToolMessage(content="r" * 60000, tool_call_id=c["id"], name=c["name"]) for c in calls]
    # A short result, such as what a step created, costs less than the note that would replace it.
    results[0].content = "created m-1"
    asked = [_turn()[0], AIMessage(content="", tool_calls=calls)]
    shown = [m.content for m in _append_only(asked + results)[2:]]
    assert shown[0] == "created m-1" and shown[-1] == "r" * 60000
    assert "you have not seen it" in shown[1] and "you have not seen it" in shown[2]
    # It stays one the model did not see, also after later steps.
    later = _append_only(asked + results + [AIMessage(content="", tool_calls=[{**calls[0], "id": "c9"}])])
    assert [m.content for m in later[2:6]] == shown


def _status_error(status, body):
    import httpx
    import openai

    request = httpx.Request("POST", "http://mf/chat/completions")
    return openai.APIStatusError(
        "upstream", response=httpx.Response(status, request=request), body=body
    )


def test_an_answer_off_the_schema_fails_under_the_structured_execution_own_code():
    from app.core.structured import StructuredOutputError

    off_schema = StructuredOutputError("'kind' is a required property")
    public = PublicChat("run", "network-1")
    # A plain public turn has no schema of its own to miss.
    assert public.failure(off_schema) == ("BknAgent.Chat.Failed", None)

    public.invalid_code = "BknAgent.BusinessKnowledge.ProposalInvalid"
    assert public.failure(off_schema) == ("BknAgent.BusinessKnowledge.ProposalInvalid", None)
    assert public.failure(RuntimeError("boom")) == ("BknAgent.Chat.Failed", None)


def test_failures_are_classified_with_the_upstream_error():
    import httpx
    import openai

    from app.core.public_chat import classify_failure

    unreachable = openai.APIConnectionError(request=httpx.Request("POST", "http://mf"))
    assert classify_failure(unreachable) == ("BknAgent.Model.Unavailable", None)

    code, upstream = classify_failure(
        _status_error(
            500,
            {
                "error": {
                    "code": "ModelFactory.Mydb.DataBase.ParameterError",
                    "message": "模型工厂暂时无法访问数据库。 Bearer secret-token",
                }
            },
        )
    )
    assert code == "BknAgent.Model.Unavailable"
    assert upstream["code"] == "ModelFactory.Mydb.DataBase.ParameterError"
    assert "secret-token" not in upstream["message"]

    code, _ = classify_failure(
        _status_error(400, {"error": {"message": "context too long"}})
    )
    assert code == "BknAgent.Model.Rejected"
    assert classify_failure(RuntimeError("boom")) == ("BknAgent.Chat.Failed", None)

    # An error event inside an accepted stream has no HTTP status; it is still
    # the model's refusal, and its message is the real cause.
    mid_stream = openai.APIError(
        "Insufficient Balance sk-leaked",
        request=httpx.Request("POST", "http://mf"),
        body={"code": "insufficient_balance", "type": "invalid_request_error"},
    )
    code, upstream = classify_failure(mid_stream)
    assert code == "BknAgent.Model.Rejected"
    assert upstream["code"] == "insufficient_balance"
    assert upstream["message"].startswith("Insufficient Balance")
    assert "sk-leaked" not in upstream["message"]

    # Model Factory's stream is always HTTP 200, so a busy, rate-limited or
    # unreachable provider also arrives as an error frame: worth retrying.
    for body in (
        {"code": "ModelFactory.Upstream", "type": "service_unavailable_error"},
        {"code": "ModelFactory.Upstream", "type": "rate_limit_exceeded"},
        {"code": "ModelFactory.Upstream", "type": "api_connection_error"},
        # Passed through from the provider: Anthropic overload and server errors,
        # and OpenAI's 429, whose rate-limit marker is the code.
        {"type": "overloaded_error"},
        {"type": "api_error"},
        {"code": "rate_limit_exceeded", "type": "tokens"},
    ):
        transient = openai.APIError(
            "Service is too busy", request=httpx.Request("POST", "http://mf"), body=body
        )
        code, upstream = classify_failure(transient)
        assert code == "BknAgent.Model.Unavailable", body
        assert upstream["message"] == "Service is too busy"


def test_terminal_names_the_real_failure(monkeypatch):
    from langchain_core.language_models.chat_models import BaseChatModel
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import graph

    class Broken(BaseChatModel):
        @property
        def _llm_type(self):
            return "broken"

        def bind_tools(self, tools, **kwargs):
            return self

        def _generate(self, messages, stop=None, run_manager=None, **kwargs):
            raise _status_error(
                500, {"error": {"code": "ModelFactory.Down", "message": "数据库不可用"}}
            )

    async def run():
        async with environment(monkeypatch, stream=False) as (client, _, _):
            saver = MemorySaver()

            @asynccontextmanager
            async def checkpoint():
                yield saver

            async def tools(*args, **kwargs):
                return []

            monkeypatch.setattr(graph, "load_tools", tools)
            monkeypatch.setattr(graph, "build_chat_model", lambda *a, **k: Broken())
            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)
            response = await client.post(
                URL, json=BODY, headers={**AUTH, "Accept-Language": "zh-CN"}
            )
            terminal = parse_sse(response.text)[-1][1]
            assert terminal["status"] == "failed"
            assert terminal["error"]["code"] == "BknAgent.Model.Unavailable"
            assert terminal["error"]["detail"] == "模型服务暂时不可用。"
            assert terminal["error"]["upstream"] == {
                "code": "ModelFactory.Down",
                "message": "数据库不可用",
            }
            # Read again later it says the same.
            run_id = parse_sse(response.text)[0][1]["run_id"]
            kept = await client.get(f"{URL}/{run_id}", headers={**AUTH, "Accept-Language": "zh-CN"})
            assert kept.json()["error"] == terminal["error"]

    asyncio.run(run())


def test_tool_events_tell_unreachable_calls_from_tool_errors():
    async def run():
        async def down(kn_id: str) -> str:
            """Read the network."""
            raise ConnectionError("connection refused")

        tool = StructuredTool.from_function(
            coroutine=down,
            name="query",
            metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
        )
        public = PublicChat("run", "network-1")
        unreachable = await public.guard_tools([tool])[0].ainvoke(
            {"kn_id": "network-1"}
        )
        messages = [
            AIMessage(
                content="",
                tool_calls=[
                    {"name": "query", "args": {}, "id": "a"},
                    {"name": "run_cypher", "args": {}, "id": "b"},
                ],
            ),
            ToolMessage(
                content=unreachable, tool_call_id="a", name="query", status="error"
            ),
            ToolMessage(
                content='{"code":"BknBackend.Cypher.Unsupported"}',
                tool_call_id="b",
                name="run_cypher",
                status="error",
            ),
        ]
        events = parse_sse("".join(public.updates({"tools": {"messages": messages}})))
        finished = {d["tool_call_id"]: d for e, d in events if e == "tool_finished"}
        assert finished["a"]["error_kind"] == "unavailable"
        assert finished["b"]["error_kind"] == "error"

    asyncio.run(run())


def test_replayed_messages_are_not_reported_again():
    """Summarization's update carries earlier replies and results again
    (bkn-foundry issue 3282): they are not new calls, failures or tokens."""
    from langchain_core.messages import HumanMessage, RemoveMessage
    from langgraph.graph.message import REMOVE_ALL_MESSAGES

    earlier = [
        HumanMessage(content="Earlier question", id="h1"),
        AIMessage(
            content="",
            id="ai-1",
            tool_calls=[{"name": "query", "args": {}, "id": "old"}],
            usage_metadata={"input_tokens": 90, "output_tokens": 10, "total_tokens": 100},
        ),
        ToolMessage(content="failed", tool_call_id="old", name="query", status="error", id="t1"),
        AIMessage(content="Earlier answer", id="ai-2", usage_metadata={"input_tokens": 5, "output_tokens": 5, "total_tokens": 10}),
    ]
    public = PublicChat("run", "network-1")
    public.remember(earlier)
    new_call = AIMessage(
        content="",
        id="ai-3",
        tool_calls=[{"name": "query", "args": {}, "id": "new"}],
        usage_metadata={"input_tokens": 40, "output_tokens": 10, "total_tokens": 50},
    )
    # A tools node's result has no message id until the thread saves it.
    result = ToolMessage(content="ok", tool_call_id="new", name="query")
    saved = result.model_copy(update={"id": "t2"})

    def summarized(*kept):
        return {
            "TurnSummarization.before_model": {
                "messages": [
                    RemoveMessage(id=REMOVE_ALL_MESSAGES),
                    HumanMessage(content="Summary", id="s"),
                    *kept,
                ]
            }
        }

    events = parse_sse(
        "".join(
            [
                *public.updates(summarized(*earlier[1:], HumanMessage(content="Now", id="h2"))),
                *public.updates({"model": {"messages": [new_call]}}),
                *public.updates({"tools": {"messages": [result]}}),
                # A second summary in the same question keeps this run's own messages.
                *public.updates(summarized(*earlier[1:], new_call, saved)),
            ]
        )
    )
    assert [(name, data["tool_call_id"]) for name, data in events] == [
        ("tool_started", "new"),
        ("tool_finished", "new"),
    ]
    assert events[1][1]["status"] == "succeeded"
    assert public.usage["total_tokens"] == 50
    # An earlier answer kept by the summary is not this question's answer.
    assert public.final is None


def test_interrupted_call_closed_by_a_fill_is_not_a_failure_of_this_run():
    interrupted = AIMessage(
        content="", id="ai-1", tool_calls=[{"name": "query", "args": {}, "id": "cut"}]
    )
    public = PublicChat("run", "network-1")
    public.remember([interrupted])
    fills = public.interrupted_messages([interrupted])
    assert not list(public.updates({"tools": {"messages": fills}}))


def test_summarized_thread_reports_only_the_current_questions_calls(monkeypatch):
    from langchain_core.language_models.fake_chat_models import (
        FakeMessagesListChatModel,
    )
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import context_budget, graph

    class Model(FakeMessagesListChatModel):
        def bind_tools(self, tools, **kwargs):
            return self

    class Eager(context_budget.TurnSummarization):
        # Summarize earlier questions as soon as there are any.
        def __init__(self, model, **kwargs):
            super().__init__(
                model, trigger=("tokens", 1), keep=("messages", 5), trim_tokens_to_summarize=4000
            )

    def usage(total):
        return {"input_tokens": total - 1, "output_tokens": 1, "total_tokens": total}

    def call(*ids):
        return AIMessage(
            content="",
            tool_calls=[{"name": "query", "args": {"kn_id": "network-1", "q": i}, "id": i} for i in ids],
        )

    async def run():
        async with environment(monkeypatch, stream=False) as (client, factory, _):
            async def query(kn_id: str, q: str) -> str:
                """Read the selected network."""
                if q == "bad":
                    raise ToolException("no such record")
                return "found"

            tool = StructuredTool.from_function(
                coroutine=query,
                name="query",
                metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
            )

            async def tools(*args, **kwargs):
                return [tool]

            saver = MemorySaver()

            @asynccontextmanager
            async def checkpoint():
                yield saver

            first = call("good", "bad")
            first.usage_metadata = usage(100)
            second = call("again")
            second.usage_metadata = usage(50)
            model = Model(
                responses=[
                    first,
                    AIMessage(content="Answer one", usage_metadata=usage(10)),
                    second,
                    AIMessage(content="Answer two", usage_metadata=usage(20)),
                ]
            )
            summary_calls = []

            class Summaries(FakeMessagesListChatModel):
                def _generate(self, messages, *args, **kwargs):
                    summary_calls.append(messages)
                    return super()._generate(messages, *args, **kwargs)

            summaries = Summaries(
                responses=[
                    AIMessage(content=f"Summary {i}", usage_metadata=usage(1000))
                    for i in range(4)
                ]
            )
            monkeypatch.setattr(context_budget, "TurnSummarization", Eager)
            monkeypatch.setattr(graph, "load_tools", tools)
            monkeypatch.setattr(
                graph,
                "build_chat_model",
                lambda *args, **kwargs: summaries if kwargs.get("streaming") is False else model,
            )
            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)

            def report(response):
                events = parse_sse(response.text)
                assert events[-1][1]["status"] == "succeeded", response.text
                finished = [data for name, data in events if name == "tool_finished"]
                return (
                    [data["tool_call_id"] for name, data in events if name == "tool_started"],
                    [data["tool_call_id"] for data in finished],
                    sum(data["status"] == "failed" for data in finished),
                    next(data for name, data in events if name == "result")["content"],
                )

            started, finished, failed, result = report(
                await client.post(URL, json=BODY, headers=AUTH)
            )
            # The two calls run side by side; either can finish first.
            assert (started, sorted(finished), failed) == (["good", "bad"], ["bad", "good"], 1)
            assert result["usage"]["total_tokens"] == 110
            assert not summary_calls

            async with factory() as session:
                thread_id = (await session.execute(select(TaskRow))).scalar_one().f_parent_thread_id
            started, finished, failed, result = report(
                await client.post(
                    URL,
                    json={**BODY, "client_request_id": "request-2", "thread_id": thread_id},
                    headers=AUTH,
                )
            )
            # The earlier question's calls, kept by the summary, are not reported
            # again: no failure from them, no tokens from them.
            assert summary_calls
            assert (started, finished, failed) == (["again"], ["again"], 0)
            assert result["answer"] == "Answer two"
            # Every model call of this question, the summaries included.
            assert result["usage"]["total_tokens"] == 50 + 20 + 1000 * len(summary_calls)

    asyncio.run(run())


def test_execution_model_choice_is_optional_and_bounded():
    assert ExecutionRequest.model_validate(BODY).model_id is None
    chosen = ExecutionRequest.model_validate({**BODY, "model_id": "chat-model-1"})
    assert chosen.model_id == "chat-model-1"
    for bad in ("", "../unknown", "m" * 101):
        with pytest.raises(ValueError):
            ExecutionRequest.model_validate({**BODY, "model_id": bad})


def _model_recording_chat(models):
    async def chat(session, agent, req, account_id, account_type, *, public):
        models.append(agent.model)
        await dao.touch_thread(session, req.thread_id, agent.agent_id, account_id)
        public.answer.append("Answer")

        async def events():
            yield "event: done\ndata: {}\n\n"

        return events()

    return chat


def test_execution_runs_the_chosen_model_for_the_whole_thread(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, _calls):
            resolved, models = [], []

            async def resolve(model_id):
                resolved.append(model_id)
                return ResolvedModel(model_id, "llm", "chat-model-name")

            monkeypatch.setattr(executions, "resolve_authorized_model", resolve)
            monkeypatch.setattr(executions, "stream_chat", _model_recording_chat(models))
            body = {**BODY, "model_id": "chat-model-1"}
            first = await client.post(URL, json=body, headers=AUTH)
            assert first.status_code == 200, first.text
            meta = parse_sse(first.text)[0][1]
            assert models == ["chat-model-name"]
            assert resolved == ["chat-model-1"]
            async with factory() as session:
                row = await session.get(TaskRow, meta["run_id"])
                assert row.f_input["request"]["model_id"] == "chat-model-1"
                assert row.f_input["agent_snapshot"]["model"] == "chat-model-name"
            continuation = {
                **body,
                "thread_id": meta["thread_id"],
                "client_request_id": "request-2",
            }
            assert (await client.post(URL, json=continuation, headers=AUTH)).status_code == 200
            assert models == ["chat-model-name", "chat-model-name"]
            # The model cannot change within the thread, nor be dropped.
            for index, change in enumerate(({"model_id": "chat-model-2"}, {"model_id": None})):
                changed = {**continuation, "client_request_id": f"request-{3 + index}", **change}
                assert (await client.post(URL, json=changed, headers=AUTH)).status_code == 409
            assert len(models) == 2
            async with factory() as session:
                agent = await dao.get_agent(session, "studio_smart_qa")
                assert agent.model != "chat-model-name"

    asyncio.run(run())


def test_execution_without_a_model_is_stored_and_run_as_before(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, _calls):
            models = []

            async def resolve(_model_id):
                raise AssertionError("no model was chosen")

            monkeypatch.setattr(executions, "resolve_authorized_model", resolve)
            monkeypatch.setattr(executions, "stream_chat", _model_recording_chat(models))
            first = await client.post(URL, json=BODY, headers=AUTH)
            assert first.status_code == 200, first.text
            meta = parse_sse(first.text)[0][1]
            async with factory() as session:
                default = (await dao.get_agent(session, "studio_smart_qa")).model
                row = await session.get(TaskRow, meta["run_id"])
                # Stored exactly as before the field existed, so retries still match.
                assert "model_id" not in row.f_input["request"]
            assert models == [default]
            # A model cannot be chosen for a thread that began without one.
            later = {
                **BODY,
                "thread_id": meta["thread_id"],
                "client_request_id": "request-2",
                "model_id": "chat-model-1",
            }
            assert (await client.post(URL, json=later, headers=AUTH)).status_code == 409
            assert models == [default]

    asyncio.run(run())


@pytest.mark.parametrize(
    "outcome, status",
    [
        (ResolvedModel("reasoning-model", "rlm", "reasoning-model"), 400),
        (HTTPException(403, "BknAgent.Execution.Forbidden"), 403),
    ],
)
def test_execution_with_an_unusable_model_neither_reserves_nor_runs(monkeypatch, outcome, status):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):

            async def resolve(_model_id):
                if isinstance(outcome, Exception):
                    raise outcome
                return outcome

            monkeypatch.setattr(executions, "resolve_authorized_model", resolve)
            response = await client.post(
                URL, json={**BODY, "model_id": "reasoning-model"}, headers=AUTH
            )
            assert response.status_code == status
            assert not calls
            async with factory() as session:
                assert (await session.execute(select(TaskRow))).scalars().all() == []

    asyncio.run(run())


VERSIONED = {**BODY, "context": {"kn_id": "network-1", "kn_version": "draft", "draft_revision": 7}}


@pytest.mark.parametrize(
    "context",
    [
        {"kn_version": "running"},
        {"kn_version": "draft"},
        {"kn_version": "3"},
        {"kn_version": "draft", "draft_revision": 0},
        {"kn_version": "draft", "draft_revision": 128},
    ],
)
def test_execution_scope_accepts_network_versions(context):
    request = ExecutionRequest.model_validate(
        {**BODY, "context": {"kn_id": "network-1", **context}}
    )
    assert request.context.kn_version == context["kn_version"]
    assert request.context.draft_revision == context.get("draft_revision")


@pytest.mark.parametrize(
    "context",
    [
        {"kn_version": "main"},
        {"kn_version": "v3"},
        {"kn_version": "0"},
        {"kn_version": ""},
        {"kn_version": "draft", "draft_revision": -1},
        {"kn_version": "draft", "draft_revision": "seven"},
    ],
)
def test_execution_scope_rejects_malformed_network_versions(monkeypatch, context):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            body = {**BODY, "context": {"kn_id": "network-1", **context}}
            response = await client.post(URL, json=body, headers=AUTH)
            assert response.status_code == 400, response.text
            assert response.json()["code"] == "BknAgent.ParamError.FormatError"
            assert calls == []

    asyncio.run(run())


@pytest.mark.parametrize(
    "field",
    [
        {"sent_by_a_newer_page": {"x": 1}},
        # A lifecycle the caller sends never replaces the one Context Loader opens for the run.
        {"bkn_context": {"conversation_id": "someone-else", "interaction_id": "theirs"}},
        # A canvas that is not an object is read as no canvas.
        {"canvas": "c1"},
        {"canvas": []},
    ],
)
def test_context_this_version_cannot_read_is_ignored(monkeypatch, field):
    # These used to answer 400 BknAgent.ParamError.FormatError.
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            body = {**BODY, "context": {"kn_id": "network-1", **field}}
            response = await client.post(URL, json=body, headers=AUTH)
            assert response.status_code == 200, response.text
            meta = parse_sse(response.text)[0][1]
            async with factory() as session:
                stored = (await session.get(TaskRow, meta["run_id"])).f_input["request"]["context"]
            assert stored == {"kn_id": "network-1", "canvas": None}
            # Without the field it is the same request.
            again = await client.post(URL, json=BODY, headers=AUTH)
            assert parse_sse(again.text)[0][1]["run_id"] == meta["run_id"]
            assert len(calls) == 1

    asyncio.run(run())


@pytest.mark.parametrize(
    "context, read",
    [
        # Alone, a draft revision reads the draft.
        ({"draft_revision": 7}, ("draft", 7)),
        # Beside another version it has nothing to pin and is dropped.
        ({"kn_version": "running", "draft_revision": 7}, ("running", None)),
        ({"kn_version": "3", "draft_revision": 7}, ("3", None)),
    ],
)
def test_draft_revision_without_draft_version_still_runs(monkeypatch, context, read):
    # These used to answer 422 BknAgent.Execution.ContextInvalid.
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            seen = []
            chat = executions.stream_chat

            async def recording(session, agent, req, account_id, account_type, *, public):
                seen.append((public.kn_version, public.draft_revision))
                return await chat(session, agent, req, account_id, account_type, public=public)

            monkeypatch.setattr(executions, "stream_chat", recording)
            body = {**BODY, "context": {"kn_id": "network-1", **context}}
            response = await client.post(URL, json=body, headers=AUTH)
            assert response.status_code == 200, response.text
            assert seen == [read]
            meta = parse_sse(response.text)[0][1]
            async with factory() as session:
                stored = (await session.get(TaskRow, meta["run_id"])).f_input["request"]["context"]
            assert (stored.get("kn_version"), stored.get("draft_revision")) == read
            # The same request again is the same execution, not a new one.
            again = await client.post(URL, json=body, headers=AUTH)
            assert parse_sse(again.text)[0][1]["run_id"] == meta["run_id"]
            assert len(calls) == 1

    asyncio.run(run())


def _scoped_tool(calls, properties):
    async def query(**kwargs):
        calls.append(kwargs)
        return "ok"

    return StructuredTool.from_function(
        coroutine=query,
        name="query",
        description="Query",
        args_schema={"type": "object", "properties": {"kn_id": {"type": "string"}, **properties}},
        metadata={"bkn_context_loader_trust_token": _MCP_RECEIPT_TRUST_TOKEN},
    )


def test_tool_scope_pins_network_version_like_kn_id():
    async def run():
        calls = []
        tool = _scoped_tool(
            calls,
            {
                "kn_version": {"type": "string"},
                "draft_revision": {"anyOf": [{"type": "integer"}, {"type": "null"}]},
            },
        )
        public = PublicChat("run", "network-1", kn_version="draft", draft_revision=7)
        guarded = public.guard_tools([tool])[0]
        pinned = {"kn_id": "network-1", "kn_version": "draft", "draft_revision": 7}
        # Missing, explicit null and the same value are all pinned to the run's.
        assert await guarded.ainvoke({}) == "ok"
        assert await guarded.ainvoke({"kn_version": None, "draft_revision": None}) == "ok"
        assert await guarded.ainvoke({"kn_version": "draft", "draft_revision": "7"}) == "ok"
        assert calls == [pinned, pinned, pinned]
        for rewrite in (
            {"kn_version": "running"},
            {"kn_version": "3"},
            {"draft_revision": 6},
        ):
            assert "ToolScopeMismatch" in await guarded.ainvoke(rewrite)
        assert len(calls) == 3
        # The network is the run's whatever the model wrote.
        assert await guarded.ainvoke({"kn_id": "network-2"}) == "ok"
        assert calls[-1] == pinned

    asyncio.run(run())


@pytest.mark.parametrize("kn_version", ["running", "3", "draft"])
def test_tool_scope_refuses_a_draft_revision_the_run_did_not_set(kn_version):
    async def run():
        calls = []
        tool = _scoped_tool(
            calls, {"kn_version": {"type": "string"}, "draft_revision": {"type": "integer"}}
        )
        guarded = PublicChat("run", "network-1", kn_version=kn_version).guard_tools([tool])[0]
        assert "ToolScopeMismatch" in await guarded.ainvoke({"draft_revision": 5})
        assert await guarded.ainvoke({"draft_revision": None}) == "ok"
        assert await guarded.ainvoke({}) == "ok"
        pinned = {"kn_id": "network-1", "kn_version": kn_version}
        assert calls == [pinned, pinned]

    asyncio.run(run())


def test_tool_scope_passes_a_numbered_version_in_the_declared_type():
    async def run():
        calls = []
        tool = _scoped_tool(calls, {"kn_version": {"type": "integer"}})
        guarded = PublicChat("run", "network-1", kn_version="3").guard_tools([tool])[0]
        assert await guarded.ainvoke({"kn_version": 3}) == "ok"
        assert "ToolScopeMismatch" in await guarded.ainvoke({"kn_version": 4})
        assert calls == [{"kn_id": "network-1", "kn_version": 3}]

    asyncio.run(run())


def test_tool_scope_without_a_version_reads_only_the_running_version():
    async def run():
        calls = []
        tool = _scoped_tool(
            calls,
            {
                "kn_version": {"type": "string"},
                "draft_revision": {"anyOf": [{"type": "integer"}, {"type": "null"}]},
            },
        )
        guarded = PublicChat("run", "network-1").guard_tools([tool])[0]
        # A run without a version reads what the network runs. Leaving the version
        # out, null and "running" all mean that and are sent as no version.
        assert await guarded.ainvoke({}) == "ok"
        assert await guarded.ainvoke({"kn_version": None, "draft_revision": None}) == "ok"
        assert await guarded.ainvoke({"kn_version": "running"}) == "ok"
        assert calls == [{"kn_id": "network-1"}] * 3
        # The caller did not ask for the draft or an older version, so the model
        # cannot pick one: the draft holds unpublished edits.
        for rewrite in (
            {"kn_version": "draft"},
            {"kn_version": "draft", "draft_revision": 7},
            {"kn_version": "3"},
            {"kn_version": 3},
            {"draft_revision": 7},
        ):
            assert "ToolScopeMismatch" in await guarded.ainvoke(rewrite)
        assert len(calls) == 3
        # A tool that takes no version gets none, even when the run has one.
        plain = []
        versioned = PublicChat("run", "network-1", kn_version="draft", draft_revision=7)
        guarded = versioned.guard_tools([_scoped_tool(plain, {})])[0]
        assert await guarded.ainvoke({}) == "ok"
        assert plain == [{"kn_id": "network-1"}]

    asyncio.run(run())


def test_tool_scope_without_a_version_refuses_the_draft_branch():
    async def run():
        calls = []
        tool = _scoped_tool(calls, {"kn_version": {"type": "string"}, "branch": {"type": "string"}})
        guarded = PublicChat("run", "network-1").guard_tools([tool])[0]
        # Context Loader checks branch against kn_version only when the run sends
        # a version, and bkn-backend reads branch=draft of a versioned network as
        # its draft. Without a run version, the draft branch is refused too.
        for rewrite in ({"branch": "draft"}, {"branch": " Draft "}):
            assert "ToolScopeMismatch" in await guarded.ainvoke(rewrite)
        # Other branches are passed as before: an unversioned network may have them,
        # and bkn-backend refuses them on a versioned one.
        assert await guarded.ainvoke({"branch": "main"}) == "ok"
        assert await guarded.ainvoke({"branch": "dev"}) == "ok"
        assert calls == [
            {"kn_id": "network-1", "branch": "main"},
            {"kn_id": "network-1", "branch": "dev"},
        ]

    asyncio.run(run())


def test_execution_records_the_network_version_and_keeps_it_for_the_thread(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            seen = []
            chat = executions.stream_chat

            async def recording(session, agent, req, account_id, account_type, *, public):
                seen.append((public.kn_version, public.draft_revision))
                return await chat(session, agent, req, account_id, account_type, public=public)

            monkeypatch.setattr(executions, "stream_chat", recording)
            response = await client.post(URL, json=VERSIONED, headers=AUTH)
            assert response.status_code == 200, response.text
            meta = parse_sse(response.text)[0][1]
            assert seen == [("draft", 7)]
            async with factory() as session:
                row = await session.get(TaskRow, meta["run_id"])
                assert row.f_input["request"]["context"]["kn_version"] == "draft"
                assert row.f_input["request"]["context"]["draft_revision"] == 7
            persisted = (await client.get(f"{URL}/{meta['run_id']}", headers=AUTH)).json()
            assert persisted["result"]["context"]["kn_version"] == "draft"
            assert persisted["result"]["context"]["draft_revision"] == 7
            # The same request id with another version is a different request.
            other = {**VERSIONED, "context": {**VERSIONED["context"], "draft_revision": 8}}
            assert (await client.post(URL, json=other, headers=AUTH)).status_code == 409
            # A later turn reads the version the thread began with.
            later = {**VERSIONED, "thread_id": meta["thread_id"], "client_request_id": "request-2"}
            assert (await client.post(URL, json=later, headers=AUTH)).status_code == 200
            moved = {**later, "client_request_id": "request-3", "context": {"kn_id": "network-1"}}
            assert (await client.post(URL, json=moved, headers=AUTH)).status_code == 409
            assert len(calls) == 2

    asyncio.run(run())


def test_execution_without_a_version_is_stored_and_run_as_before(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, _calls):
            seen = []
            chat = executions.stream_chat

            async def recording(session, agent, req, account_id, account_type, *, public):
                seen.append((public.kn_version, public.draft_revision))
                return await chat(session, agent, req, account_id, account_type, public=public)

            monkeypatch.setattr(executions, "stream_chat", recording)
            response = await client.post(URL, json=BODY, headers=AUTH)
            meta = parse_sse(response.text)[0][1]
            assert seen == [(None, None)]
            async with factory() as session:
                row = await session.get(TaskRow, meta["run_id"])
                # Stored exactly as before the fields existed, so retries and
                # threads started earlier still match.
                assert row.f_input["request"]["context"] == {"kn_id": "network-1", "canvas": None}
            persisted = (await client.get(f"{URL}/{meta['run_id']}", headers=AUTH)).json()
            assert "kn_version" not in persisted["result"]["context"]
            # A thread that began without a version cannot switch to one.
            later = {**VERSIONED, "thread_id": meta["thread_id"], "client_request_id": "request-2"}
            assert (await client.post(URL, json=later, headers=AUTH)).status_code == 409

    asyncio.run(run())


@pytest.mark.parametrize(
    "body, expected",
    [
        (VERSIONED, {"kn_version": "draft", "draft_revision": 7}),
        (BODY, {}),
    ],
)
def test_public_run_opens_context_loader_on_the_requested_version(monkeypatch, body, expected):
    from langchain_core.language_models.fake_chat_models import FakeMessagesListChatModel
    from langgraph.checkpoint.memory import MemorySaver

    from app.core import graph
    from app.core.context_loader import ContextLoaderSession

    class Model(FakeMessagesListChatModel):
        def bind_tools(self, tools, **kwargs):
            return self

    async def run():
        async with environment(monkeypatch, stream=False) as (client, factory, _):
            async with factory() as session:
                row = await session.get(AgentRow, "studio_smart_qa")
                row.f_tools = [{"type": "context_loader"}]
                await session.commit()
            opened = []

            async def session(*args, **kwargs):
                opened.append(kwargs)
                return ContextLoaderSession("conversation-1", "interaction-1")

            async def close(*args, **kwargs):
                return None

            async def tools(*args, **kwargs):
                return []

            @asynccontextmanager
            async def checkpoint():
                yield MemorySaver()

            monkeypatch.setattr(graph.context_loader, "open_session", session)
            monkeypatch.setattr(graph.context_loader, "close_session", close)
            monkeypatch.setattr(graph, "load_tools", tools)
            monkeypatch.setattr(graph, "build_chat_model", lambda *args, **kwargs: Model(responses=[AIMessage(content="Answer")]))
            monkeypatch.setattr(graph, "open_checkpointer", checkpoint)

            response = await client.post(URL, json=body, headers=AUTH)
            assert parse_sse(response.text)[-1][1]["status"] == "succeeded", response.text
            assert len(opened) == 1
            versions = {k: opened[0][k] for k in ("kn_version", "draft_revision") if k in opened[0]}
            assert versions == expected

    asyncio.run(run())


def _with_execution_grants(monkeypatch, active=True):
    """bkn-safe answers execution credentials issued for user-1 on kn-1."""
    old = public_auth._post

    async def post(url, **kwargs):
        if url.endswith("/execution-grants/introspect"):
            token = kwargs["json"]["token"]
            if not active or token != "bex_run-1_secret":
                return {"active": False}
            return {
                "active": True,
                "sub": "user-1",
                "account_type": "other",
                "delegation_id": "run-1",
                "kn_id": BODY["context"]["kn_id"],
                "agent_id": "studio_smart_qa",
            }
        return await old(url, **kwargs)

    monkeypatch.setattr(public_auth, "_post", post)


DELEGATED = {"Authorization": "Bearer bex_run-1_secret", "Accept-Language": "en-US"}


def test_an_execution_credential_runs_for_its_delegator_on_its_network_only(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, _, calls):
            _with_execution_grants(monkeypatch)
            response = await client.post(URL, json=BODY, headers=DELEGATED)
            assert response.status_code == 200
            run_id = parse_sse(response.text)[0][1]["run_id"]
            assert len(calls) == 1
            # The run is the delegator's: a sign-in of the same person reads it.
            assert (await client.get(f"{URL}/{run_id}", headers=AUTH)).status_code == 200
            assert (await client.get(f"{URL}/{run_id}", headers=DELEGATED)).status_code == 200
            # Another network or another Agent is refused before anything runs.
            other_network = {**BODY, "context": {**BODY["context"], "kn_id": "kn-other"}}
            assert (await client.post(URL, json=other_network, headers=DELEGATED)).status_code == 403
            other_agent = {**BODY, "agent_id": "cypher_generation"}
            assert (await client.post(URL, json=other_agent, headers=DELEGATED)).status_code == 403
            assert len(calls) == 1
            # A run of the same person on another network is not reached with it,
            # neither read nor cancelled; the person's own sign-in reaches it.
            elsewhere = {**other_network, "client_request_id": "request-2"}
            response = await client.post(URL, json=elsewhere, headers=AUTH)
            other_run = parse_sse(response.text)[0][1]["run_id"]
            assert (await client.get(f"{URL}/{other_run}", headers=DELEGATED)).status_code == 404
            assert (await client.post(f"{URL}/{other_run}/cancel", headers=DELEGATED)).status_code == 404
            assert (await client.get(f"{URL}/{other_run}", headers=AUTH)).status_code == 200

    asyncio.run(run())


def test_an_execution_credential_is_refused_when_inactive_or_off_the_execution_routes(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, _, calls):
            _with_execution_grants(monkeypatch, active=False)
            assert (await client.post(URL, json=BODY, headers=DELEGATED)).status_code == 401
            _with_execution_grants(monkeypatch)
            # Agent settings and the metric designer take no execution credential.
            assert (
                await client.get("/api/bkn-agent/v1/me/agents/studio_smart_qa/setting", headers=DELEGATED)
            ).status_code == 401
            assert not calls

    asyncio.run(run())


def test_an_execution_credential_resolves_to_its_delegator_with_its_scope(monkeypatch):
    async def run():
        _with_execution_grants(monkeypatch)
        request = Request(
            {
                "type": "http",
                "headers": [
                    (b"authorization", b"Bearer bex_run-1_secret"),
                    (b"x-account-id", b"spoof"),
                    (b"x-bkn-delegation-id", b"spoof"),
                ],
            }
        )
        token = observability.set_context(observability.TraceContext(trace_id="t" * 32, request_id="r", traceparent="00-" + "t" * 32 + "-" + "s" * 16 + "-01", entry_boundary="public"))
        try:
            account = await public_auth.get_execution_account(request)
            # The trace records the grant the run acts under, not a header a caller sent.
            assert observability.current_context().delegation_id == "run-1"
            assert observability.current_context().account_id == "user-1"
        finally:
            observability.reset_context(token)
        assert (account.account_id, account.account_type) == ("user-1", "user")
        assert account.delegation.kn_id == BODY["context"]["kn_id"]
        headers = dict(request.scope["headers"])
        assert headers[b"x-account-id"] == b"user-1"
        assert b"x-bkn-delegation-id" not in headers
        # The same credential is no sign-in for any other route.
        with pytest.raises(HTTPException) as error:
            await public_auth.get_public_account(
                Request({"type": "http", "headers": [(b"authorization", b"Bearer bex_run-1_secret")]})
            )
        assert error.value.status_code == 401

    asyncio.run(run())


def test_project_chat_scope_and_continuation(monkeypatch, professional_edition):
    from pydantic import BaseModel
    from app import extension
    from app.core import builtin_tools

    class TurnContext(BaseModel):
        section: str = ""
        conversation_id: str = "conversation-1"

    calls = []
    allowed = {"project-1"}

    async def authorize(account, project_id):
        assert account.account_id in ("user-1", "other")
        if project_id not in allowed:
            raise HTTPException(status_code=403, detail="Forbidden")

    provider = builtin_tools.Provider(
        name="test_project", tool_names=frozenset(), context_key="", context_model=TurnContext,
        factory=lambda run: [], result_key="project_result", result=lambda run: {},
    )
    builtin_tools.register(provider)
    extension.Registry().add_project_chat_execution(extension.ProjectChatExecution(
        agent_id=extension.PROJECT_CHAT_AGENT_ID, provider_name=provider.name,
        authorize=authorize, turn_context_model=TurnContext,
    ))

    async def run():
        async with environment(monkeypatch, stream=False) as (client, factory, _):
            async with factory() as session:
                session.add(AgentRow(
                    f_agent_id=extension.PROJECT_CHAT_AGENT_ID, f_name="Project", f_mode="chat",
                    f_prompt_id="qa-prompt", f_tools=[{"type": "builtin", "provider": provider.name}],
                    f_skills=[], f_status="published", f_create_user="admin", f_update_user="admin",
                    f_create_time=1, f_update_time=1,
                ))
                await session.commit()

            async def chat(session, agent, req, account_id, account_type, *, public):
                assert public.kn_id is None and public.project_id == "project-1"
                assert public.builtin_run.kn_id is None
                assert public.builtin_run.project_id == "project-1"
                calls.append(public.builtin_run.context.section)
                await dao.touch_thread(session, req.thread_id, agent.agent_id, account_id)
                public.answer.append("Project answer")

                async def events():
                    yield "event: done\ndata: {}\n\n"
                return events()

            monkeypatch.setattr(executions, "stream_chat", chat)
            body = {**BODY, "agent_id": extension.PROJECT_CHAT_AGENT_ID,
                    "context": {"project_id": "project-1"}, "turn_context": {"section": "sources"}}
            first = await client.post(URL, json=body, headers=AUTH)
            assert first.status_code == 200, first.text
            meta = parse_sse(first.text)[0][1]
            run_id = meta["run_id"]
            assert (await client.get(f"{URL}/{run_id}", headers=AUTH)).json()["status"] == "succeeded"
            replay = {**body, "context": {"project_id": "project-1", "kn_id": None, "canvas": None, "future": "ignored"}}
            assert (await client.post(URL, json=replay, headers=AUTH)).status_code == 200
            second = {**replay, "thread_id": meta["thread_id"], "client_request_id": "request-2",
                      "turn_context": {"section": "tasks"}}
            assert (await client.post(URL, json=second, headers=AUTH)).status_code == 200
            assert (await client.post(URL, json={**second, "client_request_id": "cross-conversation",
                "turn_context": {"section": "tasks", "conversation_id": "conversation-2"}}, headers=AUTH)).status_code == 409
            assert calls == ["sources", "tasks"]
            assert (await client.post(URL, json={**body, "context": {"kn_id": "network-1"}}, headers=AUTH)).status_code == 409
            assert (await client.post(URL, json={**body, "context": {"project_id": "project-1", "kn_id": "network-1"}}, headers=AUTH)).status_code == 400
            for options in ({"canvas": {"id": "c"}}, {"kn_version": "draft"}, {"draft_revision": 0}, {"workshop_task": {"task_id": "t"}}):
                assert (await client.post(URL, json={**body, "context": {"project_id": "project-1", **options}}, headers=AUTH)).status_code == 400
            thread = meta["thread_id"]
            dropped = []
            async def drop_checkpoints(thread_id):
                dropped.append(thread_id)
            from app.routers import threads as threads_router
            monkeypatch.setattr(threads_router, "delete_thread_checkpoints", drop_checkpoints)
            delete_url = "/api/bkn-agent/v1/projects/project-1/conversations/conversation-1/threads"
            allowed.add("other")
            assert (await client.delete("/api/bkn-agent/v1/projects/other/conversations/conversation-1/threads", headers=AUTH)).status_code == 204
            assert (await client.delete(delete_url, headers={"Authorization": "Bearer other"})).status_code == 204
            assert dropped == []
            executions._thread_claims.add(thread)
            assert (await client.delete(delete_url, headers=AUTH)).status_code == 409
            executions._thread_claims.discard(thread)
            assert (await client.delete(f"/api/bkn-agent/v1/threads/{thread}", headers={"x-account-id": "user-1", "x-account-type": "user"})).status_code == 404
            assert (await client.delete(delete_url, headers=AUTH)).status_code == 204
            assert (await client.delete(delete_url, headers=AUTH)).status_code == 204
            assert dropped == [thread]
            assert (await client.post(URL, json={**second, "client_request_id": "request-3"}, headers=AUTH)).status_code == 404
            allowed.clear()
            assert (await client.get(f"{URL}/{run_id}", headers=AUTH)).status_code == 403
            assert (await client.post(f"{URL}/{run_id}/cancel", headers=AUTH)).status_code == 403
            assert (await client.post(URL, json=body, headers=AUTH)).status_code == 403

    try:
        asyncio.run(run())
    finally:
        builtin_tools.unregister(provider.name)
        extension.reset()


def test_steps_that_wait_are_told_in_the_order_they_were_called():
    from langgraph.types import Interrupt

    public = PublicChat("run", None)
    called = [{"name": "save", "args": {}, "id": id_} for id_ in ("b", "a")]
    list(public.updates({"model": {"messages": [AIMessage("", id="m", tool_calls=called)]}}))
    for id_ in ("a", "b"):
        list(public.updates({"__interrupt__": (Interrupt(value={"item_id": id_}, id=f"i-{id_}"),)}))
    assert [item.value["item_id"] for item in public.interrupts] == ["b", "a"]
