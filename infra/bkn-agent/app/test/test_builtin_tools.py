# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Built-in tool source: registry, loading, guarding and the public execution entry."""

import asyncio
import json

import pytest
from langchain_core.tools import StructuredTool
from pydantic import BaseModel, ValidationError
from sqlalchemy import update

from app.core import builtin_tools, tools as tools_module
from app.core.agent_settings import merge
from app.core.public_chat import PublicChat
from app.models import AgentOut, AgentRow, AgentSetting, AgentSpec
from app.routers import executions
from app.test.test_public_execution import AUTH, BODY, URL, environment, parse_sse


class CanvasContext(BaseModel):
    # A provider's context model accepts {}; this one refuses what it does not know.
    model_config = {"extra": "forbid"}
    canvas_id: str = ""
    revision: int = 0


def _tool(name, run):
    async def call(note: str = "") -> str:
        run.state.setdefault("calls", []).append(name)
        return f"{name} ok"

    return StructuredTool.from_function(coroutine=call, name=name, description=name)


def _result(run):
    if run.state.get("invalid"):
        raise ValueError("unknown node referenced")
    return {"canvas_id": run.context.canvas_id, "actions": run.state.get("calls", [])}


PROVIDER = builtin_tools.Provider(
    name="test_canvas",
    tool_names=frozenset({"show_instances", "canvas_state"}),
    context_key="canvas",
    context_model=CanvasContext,
    factory=lambda run: [_tool("show_instances", run), _tool("canvas_state", run)],
    result_key="canvas_result",
    result=_result,
)


@pytest.fixture(autouse=True)
def provider():
    builtin_tools.register(PROVIDER)
    try:
        yield PROVIDER
    finally:
        builtin_tools._providers.pop(PROVIDER.name, None)
        builtin_tools.set_current(None)


def _run(state=None):
    return builtin_tools.Run(
        provider=PROVIDER,
        kn_id="network-1",
        context=CanvasContext(canvas_id="c1", revision=1),
        account_id="user-1",
        account_type="user",
        state=state or {},
    )


def _spec(tools):
    return AgentSpec(name="Graph", model="m", tools=tools)


def test_reference_names_a_registered_provider_and_its_tools():
    assert _spec([{"type": "builtin", "provider": "test_canvas"}]).tools[0]["provider"] == "test_canvas"
    with pytest.raises(ValidationError, match="unknown provider"):
        _spec([{"type": "builtin", "provider": "missing"}])
    with pytest.raises(ValidationError, match="has no tools"):
        _spec([{"type": "builtin", "provider": "test_canvas", "tools": ["drop_table"]}])


def test_load_tools_mounts_the_current_runs_tools_first():
    async def run():
        builtin_tools.set_current(_run())
        loaded = await tools_module.load_tools(
            [{"type": "builtin", "provider": "test_canvas", "tools": ["canvas_state"]}],
            "user-1",
            "user",
        )
        # The subset is honoured, and Community never adds a Skill reader.
        assert [t.name for t in loaded] == ["canvas_state"]
        assert builtin_tools.is_builtin(loaded[0])
        assert await loaded[0].ainvoke({"note": ""}) == "canvas_state ok"

    asyncio.run(run())


def test_load_tools_without_a_run_mounts_nothing_and_rejects_unknown_refs():
    async def run():
        builtin_tools.set_current(None)
        loaded = await tools_module.load_tools(
            [{"type": "builtin", "provider": "test_canvas"}], "user-1", "user"
        )
        assert loaded == []
        with pytest.raises(Exception) as caught:
            await tools_module.load_tools(
                [{"type": "builtin", "provider": "missing"}], "user-1", "user"
            )
        assert caught.value.detail["code"] == "BknAgent.ParamError.ToolRef"

    asyncio.run(run())


def test_guard_admits_builtin_tools_by_marker_and_layer_narrowing():
    run = _run()
    builtin_tools.set_current(run)
    mounted = builtin_tools.tools_for({"type": "builtin", "provider": "test_canvas"})
    forged = _tool("canvas_state", run)
    forged.metadata = {"bkn_builtin_trust_token": object()}

    public = PublicChat("run-1", "network-1")
    assert [t.name for t in public.guard_tools([*mounted, forged])] == [
        "show_instances",
        "canvas_state",
    ]
    public.allowed_builtin_tools = {"canvas_state"}
    assert [t.name for t in public.guard_tools(mounted)] == ["canvas_state"]


def test_layers_narrow_builtin_tools():
    agent = AgentOut(
        agent_id="graph_explorer",
        name="Graph",
        model="m",
        tools=[{"type": "builtin", "provider": "test_canvas"}],
        create_user="admin",
        update_user="admin",
        create_time=1,
        update_time=1,
    )
    assert merge(agent, None, 0, None, 0).allowed_builtin_tools is None
    narrowed = merge(agent, AgentSetting(allowed_tools=["canvas_state"]), 1, None, 0)
    assert narrowed.allowed_builtin_tools == {"canvas_state"}


CANVAS = {"canvas_id": "c1", "revision": 3}


async def _use_builtin(factory, tools):
    async with factory() as session:
        await session.execute(
            update(AgentRow)
            .where(AgentRow.f_agent_id == "studio_smart_qa")
            .values(f_tools=tools)
        )
        await session.commit()


def _chat_calling(*names, invalid=False, runs=None):
    """A stand-in for stream_chat that calls the run's tools like the model would;
    each run it sees goes into `runs`."""

    async def chat(session, agent, req, account_id, account_type, *, public):
        run = builtin_tools.current()
        if runs is not None:
            runs.append(run)
        mounted = builtin_tools.tools_for(agent.tools[0]) if run else []
        for tool in mounted:
            if tool.name in names:
                await tool.ainvoke({"note": ""})
        if invalid:
            run.state["invalid"] = True
        public.answer.append("Answer")
        public.prompt_version = 1

        async def events():
            yield public.event("token", {"content": "Answer"})
            yield "event: done\ndata: {}\n\n"

        return events()

    return chat


def test_execution_returns_the_providers_fragment(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            await _use_builtin(factory, [{"type": "builtin", "provider": "test_canvas"}])
            runs = []
            monkeypatch.setattr(executions, "stream_chat", _chat_calling("show_instances", runs=runs))
            body = {**BODY, "context": {"kn_id": "network-1", "canvas": CANVAS}}
            response = await client.post(URL, json=body, headers=AUTH)
            events = parse_sse(response.text)
            assert events[-1][1]["status"] == "succeeded", events
            result = dict(events)["result"]["content"]
            assert result["canvas_result"] == {"canvas_id": "c1", "actions": ["show_instances"]}
            run_id = events[0][1]["run_id"]
            # The provider's tools know the run they belong to.
            assert [r.run_id for r in runs] == [run_id]
            stored = (await client.get(f"{URL}/{run_id}", headers=AUTH)).json()
            assert stored["result"]["canvas_result"]["actions"] == ["show_instances"]

    asyncio.run(run())


def test_invalid_fragment_fails_the_execution(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            await _use_builtin(factory, [{"type": "builtin", "provider": "test_canvas"}])
            monkeypatch.setattr(executions, "stream_chat", _chat_calling(invalid=True))
            body = {**BODY, "context": {"kn_id": "network-1", "canvas": CANVAS}}
            events = parse_sse((await client.post(URL, json=body, headers=AUTH)).text)
            assert "result" not in dict(events)
            terminal = events[-1][1]
            assert terminal["status"] == "failed"
            assert terminal["error"]["code"] == "BknAgent.Execution.ResultInvalid"

    asyncio.run(run())


def test_provider_context_never_refuses_the_question(monkeypatch):
    # Each of these used to answer 400 BknAgent.Execution.ContextInvalid or ContextMissing.
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            # An Agent without the provider ignores canvas context.
            body = {**BODY, "context": {"kn_id": "network-1", "canvas": CANVAS}}
            response = await client.post(URL, json=body, headers=AUTH)
            assert response.status_code == 200, response.text
            assert parse_sse(response.text)[-1][1]["status"] == "succeeded"
            assert len(calls) == 1

            # An Agent with it reads a missing or invalid canvas as an empty one.
            await _use_builtin(factory, [{"type": "builtin", "provider": "test_canvas"}])
            monkeypatch.setattr(executions, "stream_chat", _chat_calling("show_instances"))
            for request_id, canvas in (("request-2", None), ("request-3", {"canvas_id": "c1", "unknown": 1})):
                context = {"kn_id": "network-1", **({"canvas": canvas} if canvas else {})}
                sent = {**BODY, "client_request_id": request_id, "context": context}
                events = parse_sse((await client.post(URL, json=sent, headers=AUTH)).text)
                assert events[-1][1]["status"] == "succeeded", events
                assert dict(events)["result"]["content"]["canvas_result"] == {
                    "canvas_id": "",
                    "actions": ["show_instances"],
                }

    asyncio.run(run())


class TaskContext(BaseModel):
    model_config = {"extra": "forbid"}
    app_id: str = ""
    task_id: str = ""


TASK_PROVIDER = builtin_tools.Provider(
    name="test_task",
    tool_names=frozenset({"submit_analysis"}),
    context_key="workshop_task",
    context_model=TaskContext,
    factory=lambda run: [_tool("submit_analysis", run)],
    result_key="task_result",
    result=lambda run: {"task_id": run.context.task_id, "actions": run.state.get("calls", [])},
)

TASK = {"app_id": "a1", "task_id": "t1"}


def test_a_provider_reads_the_workshop_task_and_never_refuses_one_not_valid(monkeypatch):
    async def run():
        builtin_tools.register(TASK_PROVIDER)
        try:
            async with environment(monkeypatch) as (client, factory, calls):
                await _use_builtin(factory, [{"type": "builtin", "provider": "test_task"}])
                monkeypatch.setattr(executions, "stream_chat", _chat_calling("submit_analysis"))
                body = {**BODY, "context": {"kn_id": "network-1", "workshop_task": TASK}}
                events = parse_sse((await client.post(URL, json=body, headers=AUTH)).text)
                assert events[-1][1]["status"] == "succeeded", events
                result = dict(events)["result"]["content"]
                assert result["task_result"] == {"task_id": "t1", "actions": ["submit_analysis"]}
                assert result["context"]["workshop_task"] == TASK

                # A task that is not an object, or not one the provider reads, is no task.
                for request_id, task in (("request-2", "t1"), ("request-3", {"task_id": "t1", "unknown": 1})):
                    context = {"kn_id": "network-1", "workshop_task": task}
                    sent = {**BODY, "client_request_id": request_id, "context": context}
                    events = parse_sse((await client.post(URL, json=sent, headers=AUTH)).text)
                    assert events[-1][1]["status"] == "succeeded", events
                    assert dict(events)["result"]["content"]["task_result"]["task_id"] == ""
        finally:
            builtin_tools._providers.pop(TASK_PROVIDER.name, None)

    asyncio.run(run())


def test_a_run_without_a_workshop_task_keeps_its_record_and_its_thread(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, factory, calls):
            events = parse_sse((await client.post(URL, json=BODY, headers=AUTH)).text)
            assert events[-1][1]["status"] == "succeeded", events
            # Left out, as runs before the field existed recorded them.
            assert "workshop_task" not in dict(events)["result"]["content"]["context"]
            thread_id = events[0][1]["thread_id"]
            next_turn = {**BODY, "client_request_id": "request-2", "thread_id": thread_id}
            assert (await client.post(URL, json=next_turn, headers=AUTH)).status_code == 200
            # A thread stays about the task it began with, or about none.
            about_a_task = {
                **next_turn,
                "client_request_id": "request-3",
                "context": {**BODY["context"], "workshop_task": TASK},
            }
            assert (await client.post(URL, json=about_a_task, headers=AUTH)).status_code == 409

    asyncio.run(run())


def test_an_agent_mounts_one_builtin_provider(monkeypatch):
    async def run():
        builtin_tools.register(
            builtin_tools.Provider(
                name="test_other",
                tool_names=frozenset({"x"}),
                context_key="canvas",
                context_model=CanvasContext,
                factory=lambda run: [],
                result_key="other",
                result=lambda run: None,
            )
        )
        try:
            async with environment(monkeypatch) as (client, factory, calls):
                await _use_builtin(
                    factory,
                    [
                        {"type": "builtin", "provider": "test_canvas"},
                        {"type": "builtin", "provider": "test_other"},
                    ],
                )
                body = {**BODY, "context": {"kn_id": "network-1", "canvas": CANVAS}}
                response = await client.post(URL, json=body, headers=AUTH)
                assert response.status_code == 409
        finally:
            builtin_tools._providers.pop("test_other", None)

    asyncio.run(run())


def test_admin_lists_tools_by_source():
    from app.routers.agent_settings import _tool_sources

    sources = _tool_sources(
        [
            {"type": "builtin", "provider": "test_canvas"},
            {"type": "builtin", "provider": "test_canvas", "tools": ["show_instances"]},
            {"type": "context_loader", "allowed_tools": ["search_schema", "run_cypher"]},
            {"type": "context_loader"},
            {"type": "toolbox", "box_id": "box-1", "name": "Functions"},
            "not a reference",
        ]
    )
    canvas = sources[0].definitions
    assert [d["name"] for d in canvas] == ["canvas_state", "show_instances"]
    assert set(canvas[0]["parameters"]["properties"]) == {"note"}
    assert [d["name"] for d in sources[1].definitions] == ["show_instances"]
    assert [s.model_dump(exclude_none=True, exclude={"definitions"}) for s in sources] == [
        {"type": "builtin", "provider": "test_canvas", "names": ["canvas_state", "show_instances"]},
        {"type": "builtin", "provider": "test_canvas", "names": ["show_instances"]},
        {"type": "context_loader", "names": ["run_cypher", "search_schema"]},
        {"type": "context_loader"},
        {"type": "toolbox", "box_id": "box-1", "name": "Functions"},
    ]


def test_a_builtin_tool_result_carries_what_the_provider_planned_since():
    import dataclasses

    from langchain_core.messages import ToolMessage

    sent = []
    provider = dataclasses.replace(
        PROVIDER, progress=lambda run: (sent.append(1), {"actions": ["show"]})[1] if not sent else None
    )
    run = _run()
    run.provider = provider
    public = PublicChat("run-1", "network-1")
    public.builtin_run = run

    def finished(name):
        frame = next(public.updates({"tools": {"messages": [ToolMessage(content="ok", tool_call_id=name, name=name)]}}))
        return json.loads(frame.split("data: ", 1)[1])

    assert finished("show_instances")["progress"] == {"canvas_result": {"actions": ["show"]}}
    # Nothing new since, and tools from elsewhere never ask the provider.
    assert "progress" not in finished("canvas_state")
    assert "progress" not in finished("search_schema")
