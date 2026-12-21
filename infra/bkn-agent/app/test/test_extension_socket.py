# Copyright openbkn.ai
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The socket the enterprise distribution plugs its Agents' code into: routes,
built-in tool providers and structured executions. What it registers is served
while registered; nothing of it stays after a failed load or a reset."""

import asyncio
import dataclasses
import json
import logging
from typing import Optional

import httpx
import pytest
from fastapi import APIRouter, Depends, FastAPI
from pydantic import BaseModel
from sqlalchemy.ext.asyncio import AsyncSession

from app import dao, extension
from app.auth import Account
from app.core import builtin_tools
from app.db import get_session
from app.main import API_PREFIX, _include_extension_routes, app
from app.models import AgentRow, ExecutionRequest, ExecutionScope, TaskRow
from app.public_auth import get_public_account
from app.routers import executions
from app.test.test_public_execution import AUTH, environment, parse_sse

AGENT_ID = "probe_designer"
PROTOCOL = "probe-design-v1"
INVALID = "BknAgent.Execution.ResultInvalid"


@pytest.fixture(autouse=True)
def _clean():
    extension.reset()
    yield
    extension.reset()


class _Empty(BaseModel):
    pass


class _Scope(BaseModel):
    kn_id: str


class _Design(BaseModel):
    client_request_id: str
    thread_id: Optional[str] = None
    model_id: Optional[str] = None
    scope: _Scope
    message: str


class _Rejected(Exception):
    pass


def _validate(content, design):
    if not isinstance(content.get("title"), str):
        raise _Rejected("title")
    return {"title": content["title"], "kn_id": design.scope.kn_id}


async def _repair(model, content, design, error):
    raise error


STRUCTURED = extension.StructuredExecution(
    protocol=PROTOCOL,
    agent_id=AGENT_ID,
    request_key="probe_request",
    result_key="design",
    invalid_code="BknAgent.Chat.StructuredInvalid",
    error=_Rejected,
    schema=lambda design: {"type": "object", "properties": {"title": {"type": "string"}}},
    instructions=lambda design: "Answer with a title.",
    validate=_validate,
    repair=_repair,
    failure=lambda error: json.dumps({"code": INVALID, "field": str(error)}),
    schema_error=lambda: _Rejected("schema"),
    summary=lambda design: design["title"],
)


def _probe_router():
    router = APIRouter()

    @router.post("/probe-design/executions")
    async def run(
        req: _Design,
        account: Account = Depends(get_public_account),
        session: AsyncSession = Depends(get_session),
    ):
        execution = ExecutionRequest(
            agent_id=AGENT_ID,
            client_request_id=req.client_request_id,
            thread_id=req.thread_id,
            message=req.message,
            context=ExecutionScope(kn_id=req.scope.kn_id),
        )
        return await executions.execute_structured(execution, account, session, STRUCTURED, req)

    return router


def _provider():
    return builtin_tools.Provider(
        name="probe_tools",
        tool_names=frozenset({"probe"}),
        context_key="canvas",
        context_model=_Empty,
        factory=lambda run: [],
        result_key="probe",
        result=lambda run: None,
    )


def test_routes_a_distribution_adds_are_served_once_per_app():
    extension.Registry().add_router(_probe_router(), tags=["Probe"])
    served = FastAPI()
    _include_extension_routes(served)
    _include_extension_routes(served)
    assert len(served.routes) == len(FastAPI().routes) + 1
    paths = served.openapi()["paths"]
    assert paths[f"{API_PREFIX}/probe-design/executions"]["post"]["tags"] == ["Probe"]


def test_a_structured_execution_is_registered_once_per_protocol_and_agent():
    registry = extension.Registry()
    registry.add_structured_execution(STRUCTURED)
    with pytest.raises(ValueError):
        registry.add_structured_execution(STRUCTURED)
    with pytest.raises(ValueError):
        registry.add_structured_execution(dataclasses.replace(STRUCTURED, protocol="probe-design-v2"))
    assert extension.structured_execution(PROTOCOL) is STRUCTURED
    assert extension.structured_execution_for(AGENT_ID) is STRUCTURED


def test_a_registration_that_fails_part_way_leaves_nothing_behind(monkeypatch, caplog):
    class _Partial:
        name = "partial"

        def load(self):
            def register(registry):
                registry.add_router(_probe_router(), tags=["Probe"])
                registry.add_builtin_provider(_provider())
                registry.add_structured_execution(STRUCTURED)
                raise RuntimeError("broken package")

            return register

    monkeypatch.setattr(extension.metadata, "entry_points", lambda group: [_Partial()])
    with caplog.at_level(logging.ERROR, logger="bkn-agent.extension"):
        extension.load()
    assert "running as Community" in caplog.text
    assert extension.routers() == []
    assert builtin_tools.get("probe_tools") is None
    assert extension.structured_execution(PROTOCOL) is None
    assert extension.mounts() is None


def test_an_answer_off_the_schema_ends_as_the_structured_execution_schema_failure(monkeypatch):
    """The model's answer did not match the schema at all: the run ends with the
    execution's own schema failure, not another execution's code."""
    from app.core.structured import StructuredOutputError

    async def run():
        async with environment(monkeypatch, stream=False) as (_, factory, calls):
            async with factory() as session:
                session.add(AgentRow(
                    f_agent_id=AGENT_ID, f_name="Probe", f_mode="chat", f_prompt_id=None,
                    f_tools=[], f_skills=[], f_status="published", f_create_user="admin",
                    f_update_user="admin", f_create_time=1, f_update_time=1,
                ))
                await session.commit()

            async def chat(session, agent, req, account_id, account_type, *, public, system_extension):
                await dao.touch_thread(session, req.thread_id, agent.agent_id, account_id)

                async def events():
                    # What the graph sends when the structured answer cannot be extracted.
                    code, upstream = public.failure(StructuredOutputError("'title' is a required property"))
                    yield "event: error\ndata: " + json.dumps({"code": code, "upstream": upstream}) + "\n\n"

                return events()

            monkeypatch.setattr(executions, "stream_chat", chat)
            extension.Registry().add_structured_execution(STRUCTURED)
            extension.Registry().add_router(_probe_router(), tags=["Probe"])
            served = FastAPI()
            served.include_router(executions.router, prefix=API_PREFIX)
            _include_extension_routes(served)
            served.dependency_overrides = app.dependency_overrides
            async with httpx.AsyncClient(transport=httpx.ASGITransport(app=served), base_url="http://test") as client:
                body = {"client_request_id": "r-1", "scope": {"kn_id": "network-1"}, "message": "Name it"}
                response = await client.post(f"{API_PREFIX}/probe-design/executions", json=body, headers=AUTH)
                assert response.status_code == 200, response.text
                terminal = parse_sse(response.text)[-1][1]
                assert terminal["status"] == "failed"
                assert terminal["error"]["code"] == INVALID

    asyncio.run(run())


@pytest.mark.parametrize("answer, outcome", [({"title": "Orders"}, "succeeded"), ({"name": "x"}, "failed")])
def test_a_structured_execution_runs_through_the_public_execution_path(monkeypatch, answer, outcome):
    async def run():
        async with environment(monkeypatch, stream=False) as (_, factory, calls):
            async with factory() as session:
                session.add(AgentRow(
                    f_agent_id=AGENT_ID, f_name="Probe", f_mode="chat", f_prompt_id=None,
                    f_tools=[], f_skills=[], f_status="published", f_create_user="admin",
                    f_update_user="admin", f_create_time=1, f_update_time=1,
                ))
                await session.commit()

            async def chat(session, agent, req, account_id, account_type, *, public, system_extension):
                calls.append((req, system_extension))
                await dao.touch_thread(session, req.thread_id, agent.agent_id, account_id)

                async def events():
                    yield "event: structured\ndata: " + json.dumps({"content": answer}) + "\n\n"
                    yield "event: done\ndata: {}\n\n"

                return events()

            monkeypatch.setattr(executions, "stream_chat", chat)
            extension.Registry().add_structured_execution(STRUCTURED)
            extension.Registry().add_router(_probe_router(), tags=["Probe"])
            served = FastAPI()
            served.include_router(executions.router, prefix=API_PREFIX)
            _include_extension_routes(served)
            served.dependency_overrides = app.dependency_overrides
            async with httpx.AsyncClient(transport=httpx.ASGITransport(app=served), base_url="http://test") as client:
                body = {"client_request_id": "r-1", "scope": {"kn_id": "network-1"}, "message": "Name it"}
                response = await client.post(f"{API_PREFIX}/probe-design/executions", json=body, headers=AUTH)
                assert response.status_code == 200, response.text
                events = parse_sse(response.text)
                terminal = events[-1][1]
                assert terminal["status"] == outcome
                req, system_extension = calls[0]
                assert "Answer with a title." in system_extension
                assert req.response_format == STRUCTURED.schema(None)
                run_id = events[0][1]["run_id"]
                async with factory() as session:
                    task = await session.get(TaskRow, run_id)
                    assert task.f_input["protocol"] == PROTOCOL
                    assert task.f_input["probe_request"]["scope"] == {"kn_id": "network-1"}
                recovered = (await client.get(f"{API_PREFIX}/executions/{run_id}", headers=AUTH)).json()
                if outcome == "succeeded":
                    design = {"title": "Orders", "kn_id": "network-1"}
                    assert [name for name, _ in events if name == "design"] == ["design"]
                    assert events[-2][1]["content"]["design"] == design
                    assert recovered["result"]["design"] == design
                    assert recovered["result"]["answer"] == "Orders"
                else:
                    # A rejected result keeps the check that failed, under the spec's own code.
                    assert terminal["error"]["code"] == INVALID
                    assert recovered["error"]["code"] == INVALID
                # Once the distribution is gone, its runs answer as missing.
                extension.reset()
                gone = await client.get(f"{API_PREFIX}/executions/{run_id}", headers=AUTH)
                assert gone.status_code == 404

    asyncio.run(run())


def test_a_structured_execution_may_name_what_its_account_needs(monkeypatch):
    """An execution's own check replaces the default (write access to the network's settings),
    when a run starts and when its account reads it again; a refusal ends the request."""
    seen = []
    allow = {"value": True}

    async def authorize(account, kn_id, request):
        seen.append((account.account_id, kn_id, request["scope"], request["message"]))
        if not allow["value"]:
            from app.errors import err

            raise err(403, "BknAgent.Execution.Forbidden")

    structured = dataclasses.replace(STRUCTURED, authorize=authorize)

    async def run():
        async with environment(monkeypatch, stream=False) as (_, factory, calls):
            async with factory() as session:
                session.add(AgentRow(
                    f_agent_id=AGENT_ID, f_name="Probe", f_mode="chat", f_prompt_id=None,
                    f_tools=[], f_skills=[], f_status="published", f_create_user="admin",
                    f_update_user="admin", f_create_time=1, f_update_time=1,
                ))
                await session.commit()

            async def chat(session, agent, req, account_id, account_type, *, public, system_extension):
                await dao.touch_thread(session, req.thread_id, agent.agent_id, account_id)

                async def events():
                    yield "event: structured\ndata: " + json.dumps({"content": {"title": "T"}}) + "\n\n"
                    yield "event: done\ndata: {}\n\n"

                return events()

            checked = []

            async def no_network_check(*args, **kwargs):
                checked.append(args)

            monkeypatch.setattr(executions, "stream_chat", chat)
            monkeypatch.setattr(executions, "authorize_network_setting", no_network_check)
            router = APIRouter()

            @router.post("/probe-design/executions")
            async def probe(
                req: _Design,
                account: Account = Depends(get_public_account),
                session: AsyncSession = Depends(get_session),
            ):
                execution = ExecutionRequest(
                    agent_id=AGENT_ID, client_request_id=req.client_request_id, thread_id=req.thread_id,
                    message=req.message, context=ExecutionScope(kn_id=req.scope.kn_id),
                )
                return await executions.execute_structured(execution, account, session, structured, req)

            extension.Registry().add_structured_execution(structured)
            extension.Registry().add_router(router, tags=["Probe"])
            served = FastAPI()
            served.include_router(executions.router, prefix=API_PREFIX)
            _include_extension_routes(served)
            served.dependency_overrides = app.dependency_overrides
            async with httpx.AsyncClient(transport=httpx.ASGITransport(app=served), base_url="http://test") as client:
                body = {"client_request_id": "r-1", "scope": {"kn_id": "network-1"}, "message": "Name it"}
                response = await client.post(f"{API_PREFIX}/probe-design/executions", json=body, headers=AUTH)
                assert response.status_code == 200, response.text
                run_id = parse_sse(response.text)[0][1]["run_id"]
                assert (await client.get(f"{API_PREFIX}/executions/{run_id}", headers=AUTH)).status_code == 200
                assert seen == [("user-1", "network-1", {"kn_id": "network-1"}, "Name it")] * 2
                assert checked == []

                allow["value"] = False
                refused = await client.get(f"{API_PREFIX}/executions/{run_id}", headers=AUTH)
                assert refused.status_code == 403
                body = {**body, "client_request_id": "r-2"}
                refused = await client.post(f"{API_PREFIX}/probe-design/executions", json=body, headers=AUTH)
                assert refused.status_code == 403
                async with factory() as session:
                    assert await session.get(TaskRow, run_id) is not None

    asyncio.run(run())


def test_a_structured_execution_without_its_own_check_needs_write_access_to_the_network(monkeypatch):
    async def run():
        async with environment(monkeypatch, stream=False) as (_, factory, calls):
            async with factory() as session:
                session.add(AgentRow(
                    f_agent_id=AGENT_ID, f_name="Probe", f_mode="chat", f_prompt_id=None,
                    f_tools=[], f_skills=[], f_status="published", f_create_user="admin",
                    f_update_user="admin", f_create_time=1, f_update_time=1,
                ))
                await session.commit()
            checked = []

            async def network_check(account, kn_id, *, write):
                checked.append((kn_id, write))

            monkeypatch.setattr(executions, "authorize_network_setting", network_check)

            async def chat(session, agent, req, account_id, account_type, *, public, system_extension):
                await dao.touch_thread(session, req.thread_id, agent.agent_id, account_id)

                async def events():
                    yield "event: structured\ndata: " + json.dumps({"content": {"title": "T"}}) + "\n\n"
                    yield "event: done\ndata: {}\n\n"

                return events()

            monkeypatch.setattr(executions, "stream_chat", chat)
            extension.Registry().add_structured_execution(STRUCTURED)
            extension.Registry().add_router(_probe_router(), tags=["Probe"])
            served = FastAPI()
            served.include_router(executions.router, prefix=API_PREFIX)
            _include_extension_routes(served)
            served.dependency_overrides = app.dependency_overrides
            async with httpx.AsyncClient(transport=httpx.ASGITransport(app=served), base_url="http://test") as client:
                body = {"client_request_id": "r-1", "scope": {"kn_id": "network-1"}, "message": "Name it"}
                response = await client.post(f"{API_PREFIX}/probe-design/executions", json=body, headers=AUTH)
                assert response.status_code == 200, response.text
                assert checked == [("network-1", True)]

    asyncio.run(run())
