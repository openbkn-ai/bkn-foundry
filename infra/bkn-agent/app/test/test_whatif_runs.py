# Copyright openbkn.ai
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The what-if routes over real SQL: a stage runs in the background as a task,
the page reads or follows where it has got to, and stops it. The stage itself,
identity and the sandbox are faked."""

import asyncio
import json
import os
import tempfile
import uuid
from contextlib import asynccontextmanager

import httpx
import pymysql
import pytest
from sqlalchemy.ext.asyncio import async_sessionmaker, create_async_engine

from app import public_auth
from app.commons.i18n import whatif as wi
from app.commons.locale import get_effective_locale
from app.core.whatif import compute, runs
from app.core.whatif.compute import SandboxError
from app.core.whatif.stage import StageFailed
from app.db import get_session
from app.main import app
from app.models import AgentRow, Base, PromptRow, PromptVersionRow, TaskRow
from app.routers import whatif

URL = "/api/bkn-agent/v1/whatif"
AUTH = {"Authorization": "Bearer token-1"}
MARIADB_HOST = os.getenv("BKN_AGENT_TEST_MARIADB_HOST")
MARIADB_PORT = int(os.getenv("BKN_AGENT_TEST_MARIADB_PORT", "3306"))
KN = {
    "id": "kn-1",
    "name": "供应链",
    "objectTypes": {"order": {"name": "订单", "properties": []}, "part": {"name": "物料", "properties": []}},
    "relations": [{"id": "uses", "name": "用料", "source": "order", "target": "part"}],
}
PATH = {
    "steps": [
        {"id": "s1", "label": "取消的订单", "does": "按型号筛", "types": ["order"], "relations": [], "after": []},
        {"id": "s2", "label": "少掉的物料", "does": "沿用料走", "types": ["part"], "relations": ["uses"], "after": ["s1"]},
    ]
}


def plan_body(**extra):
    return {"stage": "plan", "kn": KN, "question": "取消这批订单能少买多少料", "card": "card-1", **extra}


@asynccontextmanager
async def environment(monkeypatch, *, allowed=True, mariadb=False):
    """The routes over SQLite, or over a disposable database on the MariaDB
    server BKN_AGENT_TEST_MARIADB_HOST names."""
    directory = tempfile.TemporaryDirectory(prefix="bkn-whatif-test-")
    server = None
    if mariadb:
        name = "whatif_" + uuid.uuid4().hex
        server = pymysql.connect(host=MARIADB_HOST, port=MARIADB_PORT, user="root", password="", autocommit=True)
        with server.cursor() as cursor:
            cursor.execute(f"CREATE DATABASE `{name}`")
        engine = create_async_engine(f"mysql+aiomysql://root@{MARIADB_HOST}:{MARIADB_PORT}/{name}")
    else:
        engine = create_async_engine(f"sqlite+aiosqlite:///{directory.name}/test.db")
    factory = async_sessionmaker(engine, expire_on_commit=False)
    async with engine.begin() as connection:
        await connection.run_sync(Base.metadata.create_all)
    async with factory() as session:
        for stage, agent_id in runs.STAGE_AGENTS.items():
            session.add_all([
                AgentRow(
                    f_agent_id=agent_id, f_name=f"沙盘推演{stage}", f_mode="task",
                    f_prompt_id=f"{agent_id}_prompt", f_tools=[], f_skills=[], f_status="published",
                    f_create_user="admin", f_update_user="admin", f_create_time=1, f_update_time=1,
                ),
                PromptRow(
                    f_prompt_id=f"{agent_id}_prompt", f_name=f"{stage} prompt", f_current_version=1,
                    f_update_user="admin", f_update_time=1,
                ),
                PromptVersionRow(
                    f_prompt_id=f"{agent_id}_prompt", f_version=1, f_content=f"{stage} rules",
                    f_create_user="admin", f_create_time=1,
                ),
            ])
        await session.commit()
    checks = []

    async def post(url, **kwargs):
        if url.endswith("/oauth2/introspect"):
            token = kwargs["data"]["token"]
            return {"active": True, "sub": "other" if token == "other" else "user-1", "ext": {"visitor_type": "realname"}}
        checks.extend(kwargs["json"]["checks"])
        return {
            "allowed": allowed,
            "results": [
                {"resource_type": c["resource"]["type"], "resource_id": c["resource"]["id"],
                 "operation": c["operation"], "allowed": allowed}
                for c in kwargs["json"]["checks"]
            ],
        }

    async def session_dependency():
        async with factory() as session:
            yield session

    monkeypatch.setattr(runs, "SessionLocal", factory)
    monkeypatch.setattr(whatif, "SessionLocal", factory)
    monkeypatch.setattr(whatif, "_POLL_S", 0.01)
    monkeypatch.setattr(runs, "FLUSH_S", 0.01)
    monkeypatch.setattr(public_auth, "_post", post)
    app.dependency_overrides[get_session] = session_dependency
    try:
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://test") as client:
            yield client, factory, checks
    finally:
        app.dependency_overrides.pop(get_session, None)
        for task in list(runs._running.values()):
            task.cancel()
        await asyncio.sleep(0.05)
        runs._running.clear()
        runs._card_runs.clear()
        await engine.dispose()
        if server is not None:
            with server.cursor() as cursor:
                cursor.execute(f"DROP DATABASE `{name}`")
            server.close()
        directory.cleanup()


class Scripted:
    """A stage the test lets go on: it reports progress, then waits to be released."""

    def __init__(self, output=None, error=None):
        self.output = output if output is not None else {"path": PATH}
        self.error = error
        self.release = asyncio.Event()
        self.started = asyncio.Event()
        self.seen = []

    async def __call__(self, stage, req):
        self.seen.append((stage, req))
        stage.progress.set(phase="planning", tokens=12)
        self.started.set()
        await self.release.wait()
        if self.error:
            raise self.error
        return self.output


async def until(client, run_id, status, headers=AUTH):
    for _ in range(300):
        view = (await client.get(f"{URL}/runs/{run_id}", headers=headers)).json()
        if view["status"] == status:
            return view
        await asyncio.sleep(0.01)
    raise AssertionError(f"run {run_id} never became {status}: {view}")


def test_a_stage_runs_in_the_background_and_ends_with_its_output(monkeypatch, professional_edition):
    async def run():
        stage = Scripted()
        monkeypatch.setattr(runs, "_stage_output", stage)
        async with environment(monkeypatch) as (client, factory, checks):
            response = await client.post(f"{URL}/runs", json=plan_body(), headers=AUTH)
            assert response.status_code == 200, response.text
            started = response.json()
            assert started["stage"] == "plan" and started["status"] in ("pending", "running")
            await stage.started.wait()
            running = await until(client, started["run_id"], "running")
            for _ in range(100):
                if running["progress"]:
                    break
                await asyncio.sleep(0.01)
                running = (await client.get(f"{URL}/runs/{started['run_id']}", headers=AUTH)).json()
            assert running["progress"] == {"phase": "planning", "tokens": 12}
            # The stage runs with its Agent's prompt, as the caller, on the network checked.
            context, req = stage.seen[0]
            assert context.system == "plan rules"
            assert (context.caller.account_id, context.caller.token) == ("user-1", "Bearer token-1")
            assert req.kn["id"] == "kn-1" and req.card == "card-1"
            assert {"type": "knowledge_network", "id": "kn-1"} in [c["resource"] for c in checks]
            stage.release.set()
            done = await until(client, started["run_id"], "succeeded")
            assert done["output"] == {"path": PATH}
            assert done["failure"] is None
            async with factory() as session:
                row = await session.get(TaskRow, started["run_id"])
                assert row.f_agent_id == "whatif_planner" and row.f_account_id == "user-1"
                assert row.f_input["whatif"]["card"] == "card-1"

    asyncio.run(run())


def test_a_stage_that_fails_ends_failed_with_why(monkeypatch, professional_edition):
    async def run():
        stage = Scripted(error=StageFailed("没有排出成立的路径：步骤 s2 须包含 label"))
        monkeypatch.setattr(runs, "_stage_output", stage)
        async with environment(monkeypatch) as (client, _, _):
            run_id = (await client.post(f"{URL}/runs", json=plan_body(), headers=AUTH)).json()["run_id"]
            await stage.started.wait()
            stage.release.set()
            failed = await until(client, run_id, "failed")
            assert failed["failure"] == "没有排出成立的路径：步骤 s2 须包含 label"
            assert failed["output"] is None
            # What it had got to is kept with the failure.
            assert failed["progress"]["phase"] == "planning"

    asyncio.run(run())


def test_a_background_run_keeps_the_language_of_the_request_that_started_it(monkeypatch, professional_edition):
    async def run():
        seen = []

        async def stage(context, req):
            await asyncio.sleep(0)
            seen.append(get_effective_locale())
            raise StageFailed(wi.text("run.execute.1", v=15))

        monkeypatch.setattr(runs, "_stage_output", stage)
        async with environment(monkeypatch) as (client, _, _):
            headers = {**AUTH, "Accept-Language": "en-US"}
            run_id = (await client.post(f"{URL}/runs", json=plan_body(), headers=headers)).json()["run_id"]
            failed = await until(client, run_id, "failed")
            assert seen == ["en-US"]
            assert failed["failure"] == "The run did not finish within 15 minutes and was stopped. Please try again."
            other = (await client.post(f"{URL}/runs", json=plan_body(card="card-2"), headers=AUTH)).json()["run_id"]
            await until(client, other, "failed")
            assert seen == ["en-US", "zh-CN"]

    asyncio.run(run())


def test_a_stage_that_runs_over_its_time_is_stopped(monkeypatch, professional_edition):
    async def run():
        stage = Scripted()
        monkeypatch.setattr(runs, "_stage_output", stage)
        monkeypatch.setitem(runs.STAGE_TIMEOUT_S, "plan", 0.05)
        async with environment(monkeypatch) as (client, _, _):
            run_id = (await client.post(f"{URL}/runs", json=plan_body(), headers=AUTH)).json()["run_id"]
            failed = await until(client, run_id, "failed")
            assert "未完成，已停止" in failed["failure"]

    asyncio.run(run())


def test_cancel_stops_a_running_stage(monkeypatch, professional_edition):
    async def run():
        stage = Scripted()
        monkeypatch.setattr(runs, "_stage_output", stage)
        async with environment(monkeypatch) as (client, _, _):
            run_id = (await client.post(f"{URL}/runs", json=plan_body(), headers=AUTH)).json()["run_id"]
            await stage.started.wait()
            response = await client.post(f"{URL}/runs/{run_id}/cancel", headers=AUTH)
            assert response.status_code == 200, response.text
            stopped = await until(client, run_id, "failed")
            assert stopped["failure"] == runs.STOPPED
            assert run_id not in runs._running

    asyncio.run(run())


def test_cancel_of_a_run_lost_with_an_earlier_process_ends_it(monkeypatch, professional_edition):
    async def run():
        async with environment(monkeypatch) as (client, factory, _):
            async with factory() as session:
                session.add(TaskRow(
                    f_task_id="lost", f_agent_id="whatif_builder", f_status="running", f_input={},
                    f_account_id="user-1", f_create_time=1, f_update_time=1,
                ))
                await session.commit()
            view = (await client.post(f"{URL}/runs/lost/cancel", headers=AUTH)).json()
            assert (view["status"], view["failure"], view["stage"]) == ("failed", runs.STOPPED, "build")

    asyncio.run(run())


@pytest.mark.skipif(not MARIADB_HOST, reason="needs a MariaDB server: BKN_AGENT_TEST_MARIADB_HOST")
def test_on_mariadb_a_run_just_started_is_read_back(monkeypatch, professional_edition):
    # The run's row is written in its own session. Under MariaDB's repeatable read the request
    # that started it kept the snapshot of its first read and answered the new run as missing.
    async def run():
        stage = Scripted()
        monkeypatch.setattr(runs, "_stage_output", stage)
        async with environment(monkeypatch, mariadb=True) as (client, _, _):
            response = await client.post(f"{URL}/runs", json=plan_body(), headers=AUTH)
            assert response.status_code == 200, response.text
            run_id = response.json()["run_id"]
            await stage.started.wait()
            assert (await client.post(f"{URL}/runs/{run_id}/cancel", headers=AUTH)).status_code == 200
            assert (await until(client, run_id, "failed"))["failure"] == runs.STOPPED

    asyncio.run(run())


def test_a_new_run_of_the_same_card_stops_the_one_before(monkeypatch, professional_edition):
    async def run():
        first, second = Scripted(), Scripted()
        stages = iter([first, second])
        monkeypatch.setattr(runs, "_stage_output", lambda stage, req: next(stages)(stage, req))
        async with environment(monkeypatch) as (client, _, _):
            old = (await client.post(f"{URL}/runs", json=plan_body(), headers=AUTH)).json()["run_id"]
            await first.started.wait()
            new = (await client.post(f"{URL}/runs", json=plan_body(), headers=AUTH)).json()["run_id"]
            assert (await until(client, old, "failed"))["failure"] == runs.STOPPED
            await second.started.wait()
            second.release.set()
            await until(client, new, "succeeded")
            # Another card's run is left alone.
            other = Scripted()
            monkeypatch.setattr(runs, "_stage_output", other)
            third = (await client.post(f"{URL}/runs", json=plan_body(card="card-2"), headers=AUTH)).json()["run_id"]
            await other.started.wait()
            assert (await client.get(f"{URL}/runs/{third}", headers=AUTH)).json()["status"] == "running"

    asyncio.run(run())


def test_someone_elses_run_and_other_tasks_answer_as_missing(monkeypatch, professional_edition):
    async def run():
        stage = Scripted()
        monkeypatch.setattr(runs, "_stage_output", stage)
        async with environment(monkeypatch) as (client, factory, _):
            run_id = (await client.post(f"{URL}/runs", json=plan_body(), headers=AUTH)).json()["run_id"]
            other = {"Authorization": "Bearer other"}
            assert (await client.get(f"{URL}/runs/{run_id}", headers=other)).status_code == 404
            assert (await client.post(f"{URL}/runs/{run_id}/cancel", headers=other)).status_code == 404
            assert (await client.get(f"{URL}/runs/{run_id}/events", headers=other)).status_code == 404
            async with factory() as session:
                session.add(TaskRow(
                    f_task_id="chat-task", f_agent_id="analysis_writer", f_status="succeeded", f_input={},
                    f_account_id="user-1", f_create_time=1, f_update_time=1,
                ))
                await session.commit()
            assert (await client.get(f"{URL}/runs/chat-task", headers=AUTH)).status_code == 404
            stage.release.set()

    asyncio.run(run())


@pytest.mark.parametrize(
    "body, reason",
    [
        (plan_body(stage="report"), "stage 只能为"),
        (plan_body(kn={"id": "kn-1"}), "kn 须为知识网络的结构"),
        (plan_body(question="  "), "question 不能为空"),
        (plan_body(card=""), "card 须填写推演卡片的标识"),
        (plan_body(stage="build"), "build 须携带已确认的路径"),
        (plan_body(stage="game", game={"values": {}}), "game 须携带"),
        (plan_body(stage="game", game={"model": {}, "grow": "a"}), "game.grow 须指定一张已推演出的卡片"),
    ],
)
def test_a_request_that_does_not_hold_is_refused_with_why(monkeypatch, professional_edition, body, reason):
    async def run():
        async with environment(monkeypatch) as (client, _, _):
            response = await client.post(f"{URL}/runs", json=body, headers=AUTH)
            assert response.status_code == 400, response.text
            assert reason in response.text

    asyncio.run(run())


def test_a_network_the_caller_cannot_read_is_refused_before_anything_runs(monkeypatch, professional_edition):
    async def run():
        stage = Scripted()
        monkeypatch.setattr(runs, "_stage_output", stage)
        async with environment(monkeypatch, allowed=False) as (client, factory, _):
            response = await client.post(f"{URL}/runs", json=plan_body(), headers=AUTH)
            assert response.status_code == 403, response.text
            assert not stage.seen
            async with factory() as session:
                assert (await session.get(TaskRow, "x")) is None
            assert (await client.post(
                f"{URL}/compute", json={"kn_id": "kn-1", "model": {}, "scenarios": []}, headers=AUTH
            )).status_code == 403

    asyncio.run(run())


def test_below_professional_the_stages_are_not_served(monkeypatch):
    async def run():
        async with environment(monkeypatch) as (client, _, _):
            response = await client.post(f"{URL}/runs", json=plan_body(), headers=AUTH)
            assert response.status_code == 404, response.text

    asyncio.run(run())


def parse(text):
    events = []
    for block in text.strip().split("\n\n"):
        lines = block.splitlines()
        if lines[0].startswith(":"):
            continue
        events.append((lines[0][len("event: "):], json.loads(lines[1][len("data: "):])))
    return events


def test_following_a_run_gives_snapshots_then_how_it_ended(monkeypatch, professional_edition):
    async def run():
        stage = Scripted()
        monkeypatch.setattr(runs, "_stage_output", stage)
        async with environment(monkeypatch) as (client, _, _):
            run_id = (await client.post(f"{URL}/runs", json=plan_body(), headers=AUTH)).json()["run_id"]
            await stage.started.wait()

            async def finish():
                await asyncio.sleep(0.1)
                stage.release.set()

            releasing = asyncio.create_task(finish())
            response = await client.get(f"{URL}/runs/{run_id}/events", headers=AUTH)
            await releasing
            assert response.headers["content-type"].startswith("text/event-stream")
            events = parse(response.text)
            assert events[0][0] == "snapshot" and events[-1][0] == "terminal"
            assert [name for name, _ in events[:-1]] == ["snapshot"] * (len(events) - 1)
            assert events[-1][1]["status"] == "succeeded" and events[-1][1]["output"] == {"path": PATH}
            # A follower that comes after the end gets the end at once.
            again = parse((await client.get(f"{URL}/runs/{run_id}/events", headers=AUTH)).text)
            assert [name for name, _ in again] == ["terminal"]

    asyncio.run(run())


MODEL = {"queries": {"orders": "MATCH (o:order) RETURN o.id AS id"}, "code": "result = {}", "params": [
    {"name": "share", "label": "取消比例", "type": "number", "default": 1},
]}


def test_compute_reads_once_and_runs_each_scenario(monkeypatch, professional_edition):
    async def run():
        reads, scripts = [], []

        async def read_data(caller, kn_id, queries):
            reads.append((caller.account_id, kn_id, queries))
            return {"rows": {"orders": 2}, "data": {"orders": [{"id": "o1"}, {"id": "o2"}]}}

        async def run_script(caller, code, data, values):
            scripts.append(values)
            if values["share"] == 0:
                raise SandboxError("脚本出错：division by zero", "script")
            return {"output": "", "result": {"headline": {"value": values["share"] * 10}}}

        monkeypatch.setattr(runs, "read_data", read_data)
        monkeypatch.setattr(runs, "run_script", run_script)
        async with environment(monkeypatch) as (client, _, _):
            response = await client.post(
                f"{URL}/compute",
                json={"kn_id": "kn-1", "model": MODEL, "scenarios": [{"share": 0.5}, {"share": 0}, {}]},
                headers=AUTH,
            )
            assert response.status_code == 200, response.text
            body = response.json()
            assert body["rows"] == {"orders": 2}
            assert len(reads) == 1 and reads[0][:2] == ("user-1", "kn-1")
            first, failed, default = body["results"]
            assert first["result"]["headline"]["value"] == 5 and "ms" in first
            assert failed == {"error": "脚本出错：division by zero", "kind": "script"}
            # A scenario that leaves a parameter out takes its default.
            assert default["result"]["headline"]["value"] == 10

    asyncio.run(run())


@pytest.mark.parametrize("kind, status", [("query", 422), ("result", 422), ("access", 403), ("sandbox", 503)])
def test_compute_answers_a_read_that_fails_by_its_kind(monkeypatch, professional_edition, kind, status):
    async def run():
        async def read_data(caller, kn_id, queries):
            raise SandboxError("读不出来", kind)

        monkeypatch.setattr(runs, "read_data", read_data)
        async with environment(monkeypatch) as (client, _, _):
            response = await client.post(
                f"{URL}/compute", json={"kn_id": "kn-1", "model": MODEL, "scenarios": [{}]}, headers=AUTH
            )
            assert response.status_code == status, response.text
            assert "读不出来" in response.text

    asyncio.run(run())


def test_compute_without_a_sandbox_says_so(monkeypatch, professional_edition):
    async def run():
        async def read_data(caller, kn_id, queries):
            return {"rows": {}, "data": {}}

        monkeypatch.setattr(runs, "read_data", read_data)
        monkeypatch.setattr(compute.config, "WHATIF_SANDBOX_URL", "")
        async with environment(monkeypatch) as (client, _, _):
            response = await client.post(
                f"{URL}/compute", json={"kn_id": "kn-1", "model": MODEL, "scenarios": [{}]}, headers=AUTH
            )
            assert response.status_code == 200, response.text
            assert response.json()["results"][0]["kind"] == "sandbox"

    asyncio.run(run())


def test_read_gives_the_rows_of_the_queries_as_a_model_reads_them(monkeypatch, professional_edition):
    async def run():
        seen = []

        async def read_data(caller, kn_id, queries):
            seen.append((caller.account_id, kn_id, queries))
            if "bad" in queries:
                raise SandboxError("查询 bad 失败：语法错误", "query")
            return {"rows": {"orders": 1}, "data": {"orders": [{"id": "o1"}]}}

        monkeypatch.setattr(runs, "read_data", read_data)
        async with environment(monkeypatch) as (client, _, _):
            queries = {"orders": "MATCH (o:order) RETURN o.id AS id"}
            response = await client.post(f"{URL}/read", json={"kn_id": "kn-1", "queries": queries}, headers=AUTH)
            assert response.status_code == 200, response.text
            assert response.json() == {"rows": {"orders": 1}, "data": {"orders": [{"id": "o1"}]}}
            assert seen == [("user-1", "kn-1", queries)]
            failed = await client.post(f"{URL}/read", json={"kn_id": "kn-1", "queries": {"bad": "x"}}, headers=AUTH)
            assert failed.status_code == 422 and "语法错误" in failed.text
            missing = await client.post(f"{URL}/read", json={"kn_id": "kn-1"}, headers=AUTH)
            assert missing.status_code == 400

    asyncio.run(run())


def test_the_thinking_shown_is_the_end_of_what_the_model_thought():
    from app.core.whatif.stage import THOUGHT_KEPT, Progress

    progress = Progress()
    progress.think("先看数据。")
    progress.think("x" * THOUGHT_KEPT)
    assert progress.state["thought"] == "x" * THOUGHT_KEPT
