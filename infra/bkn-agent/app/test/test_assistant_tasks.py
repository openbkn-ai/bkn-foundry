# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Tasks of other services: starting, reading, cancelling, and the Vega adapters."""

import asyncio
import json
import os
import pathlib
import uuid
from contextlib import contextmanager
from datetime import datetime, timezone

import pymysql
import pytest
from pydantic import BaseModel, ValidationError
from sqlalchemy import select, update
from sqlalchemy.ext.asyncio import async_sessionmaker, create_async_engine

from app import db, extension
from app.assistant import background, notify, registry, store, tasks
from app.assistant.adapters import vega
from app.assistant.tables import AssistantTaskRow
from app.auth import Account
from app.config import config
from app.core.autonomy import ResourceKey
from app.models import Base
from app.routers import assistant_runs, assistant_tasks
from app.test.test_assistant import AUTH, OTHER, ROOT, assistant_test, call, calls, last_results

USER = Account("user-1", "user")


class Params(BaseModel):
    project_id: str


class Executor:
    """A service that answers as the test says."""

    def __init__(self):
        self.started, self.looked, self.cancelled, self.undone = [], 0, 0, 0
        self.version, self.answer, self.fails, self.found, self.running = 1, "running", None, None, []
        self.slow = 0

    async def find(self, ctx, name):
        return [registry.Target(id="p1", name=name, params={"project_id": "p1"})]

    async def prepare(self, ctx, params):
        return registry.Proposal(
            title=f"Build {params.project_id}", impact=["Calls the model."], state={"version": self.version},
            payload={"project_id": params.project_id}, page="bkn-project", page_params={},
        )

    async def start(self, ctx, proposal):
        self.started.append(proposal.payload)
        if self.fails:
            raise self.fails
        return registry.Started(external_ref={"id": f"job-{len(self.started)}"})

    async def status(self, ctx, ref):
        self.looked += 1
        await asyncio.sleep(self.slow)
        if isinstance(self.answer, Exception):
            raise self.answer
        return registry.TaskState(status=self.answer)

    async def reconcile(self, ctx, proposal, since):
        return self.found

    async def cancel(self, ctx, ref):
        self.cancelled += 1
        return registry.TaskState(status="cancelled")

    async def undo(self, ctx, ref):
        self.undone += 1

    async def list_running(self, ctx):
        if isinstance(self.running, Exception):
            raise self.running
        return self.running


@contextmanager
def adapter(kind="test.build", *, level="L3", launch="server", edition="community", cancel=True):
    executor = Executor()
    registry.add_task_adapter(
        registry.TaskAdapter(
            type=kind, title=registry.Text("测试任务", "Test task"), summary=registry.Text("测试", "Test"),
            params=Params, edition=edition, level=level, launch=launch,
            find_targets=executor.find, prepare=executor.prepare, start=executor.start, status=executor.status,
            reconcile=executor.reconcile, cancel=executor.cancel if cancel else None, undo=executor.undo,
            list_running=executor.list_running,
            resources=lambda payload, ref: [ResourceKey(type="project", id=payload.get("project_id", ""))],
        )
    )
    try:
        yield executor
    finally:
        registry._adapters.pop(kind)


def begin(kind="test.build", ident="s1"):
    return call("start_task", ident, type=kind, params={"project_id": "p1"})


async def rows(client):
    async with client.factory() as session:
        return list((await session.execute(select(AssistantTaskRow))).scalars())


async def age(client, **values):
    async with client.factory() as session:
        await session.execute(update(AssistantTaskRow).values(**values))
        await session.commit()


async def approve(client, events):
    card = events["interrupt"]
    return await client.resume(
        events.run_id, approval_id=card["approval_id"],
        decisions={item["item_id"]: {"type": "approve"} for item in card["items"]},
    )


async def started(client):
    client.script(calls(begin()), "Started.")
    return await approve(client, await client.say("Build p1"))


@assistant_test
async def test_a_costly_start_shows_the_check_and_runs_once(client, _):
    with adapter() as executor:
        client.script(calls(begin()), "Started.")
        events = await client.say("Build p1")
        assert events.outcome == "paused" and not executor.started
        item = events["interrupt"]["items"][0]
        assert "Build p1" in json.dumps(item) and "Calls the model." in json.dumps(item)
        done = await approve(client, events)
        assert executor.started == [{"project_id": "p1"}]
        [shown] = done["result"]["content"]["assistant_result"]["tasks"]
        assert shown["status"] == "running" and shown["actions"] == ["cancel"]


def test_every_task_type_is_whole():
    """What each registered type has to have for the start, the card and the pages."""
    for kind, one in registry.adapters().items():
        assert one.type == kind and one.title.zh and one.title.en and one.summary.en, kind
        assert one.level in ("L1", "L2", "L3") and one.launch in ("server", "page"), kind
        schema = one.params.model_json_schema()
        assert schema["type"] == "object" and set(schema.get("required", [])) <= set(schema["properties"]), kind


@assistant_test
async def test_wrong_parameters_are_answered_with_what_it_takes(client, _):
    with adapter() as executor:
        client.script(calls(call("start_task", type="test.build", params={"project": "p1"})), "Which one?")
        await client.say("Build it")
        told = last_results(client)["call-1"]
        assert told.status == "error" and "It takes:" in told.content and "project_id" in told.content
        assert executor.started == []


@assistant_test
async def test_a_start_whose_object_changed_is_not_run(client, _):
    with adapter() as executor:
        client.script(calls(begin()), "It changed.")
        events = await client.say("Build p1")
        executor.version = 2
        await approve(client, events)
        assert not executor.started and not await rows(client)


@assistant_test
async def test_a_start_without_an_answer_is_looked_for_and_never_repeated(client, _):
    with adapter() as executor:
        executor.fails = registry.CallTimeout("timeout")
        await started(client)
        assert [row.f_status for row in await rows(client)] == ["unknown"]
        await started(client)  # asked again while nothing is known
        assert len(executor.started) == 1 and len(await rows(client)) == 1
        executor.found = registry.Started(external_ref={"id": "job-1"})
        await age(client, f_checked_time=None)
        [task] = (await client.get("/tasks"))["entries"]
        assert task["status"] == "running" and len(executor.started) == 1


@assistant_test
async def test_a_start_never_found_fails_after_two_minutes(client, _):
    with adapter() as executor:
        executor.fails = registry.CallFailed(503)
        await started(client)
        await age(client, f_checked_time=None)
        assert (await client.get("/tasks"))["entries"][0]["status"] == "unknown"
        await age(client, f_checked_time=None, f_start_time=1)
        assert (await client.get("/tasks"))["entries"][0]["status"] == "failed"


@assistant_test
async def test_a_refused_start_fails_with_the_reason(client, _):
    with adapter() as executor:
        executor.fails = registry.CallFailed(409, detail="already building")
        await started(client)
        [row] = await rows(client)
        assert row.f_status == "failed" and "already building" in row.f_detail
        assert last_results(client)["s1"].status == "error"


@assistant_test
async def test_reading_refreshes_at_most_every_ten_seconds_and_keeps_the_last_state(client, patch):
    with adapter() as executor:
        await started(client)
        assert (await client.get("/tasks"))["entries"][0]["status"] == "running"
        await client.get("/tasks")
        assert executor.looked == 1
        for failing in (registry.CallTimeout("t"), None):  # an error, a state this version does not know
            executor.answer = failing
            await age(client, f_checked_time=None)
            [task] = (await client.get("/tasks"))["entries"]
            assert task["status"] == "running" and task["stale"]
        patch.setattr(tasks, "_ALL_S", 0.05)
        executor.slow, executor.answer = 5, "succeeded"
        await age(client, f_checked_time=None)
        assert (await client.get("/tasks"))["entries"][0]["stale"]
        executor.slow = 0
        await age(client, f_checked_time=None)
        [task] = (await client.get("/tasks"))["entries"]
        assert task["status"] == "succeeded" and not task["stale"]
        assert task["changed_resources"] == [{"seq": 1, "type": "project", "kn_id": None, "id": "p1"}]


@assistant_test
async def test_work_started_on_a_page_is_added_once_and_merged_with_its_notification(client, patch):
    patch.setattr(config, "BKN_NOTIFY_URL", "http://notify")
    now = datetime.now(timezone.utc).isoformat()
    told = [
        {
            "kind": "vega-backend.discover_task.completed", "created_at": now, "fallback_title": "Scan done",
            "link": f"/task-management?tab=discover&task_id={task_id}",
        }
        for task_id in ("d1", "d2")
    ]

    async def call_(self, method, url, **kwargs):
        if url == "http://notify/api/notify/v1/me/notifications":
            if told is None:
                raise registry.CallTimeout("down")
            return {"entries": told}
        return {"id": "d1", "status": "running"}

    patch.setattr(registry.TaskContext, "call", call_)
    async with client.factory() as session:
        session.add(tasks.store.new_row(
            USER, type="vega.scan", title="Scan", status="running", origin="assistant",
            f_external_ref={"task_id": "d1"},
        ))
        await session.commit()
    with adapter() as executor:
        executor.running = [
            registry.Running(external_ref={"id": "j9"}, title="From a page", state=registry.TaskState(status="running"))
        ]
        for _ in range(2):
            listed = (await client.get("/tasks"))["entries"]
        assert sorted((t["title"], t["origin"], t["status"]) for t in listed) == [
            ("From a page", "page", "running"),
            ("Scan", "assistant", "succeeded"),
            ("Scan done", "page", "succeeded"),
        ]
        executor.running, told = registry.CallTimeout("down"), None
        client.script(calls(call("list_tasks")), "Here.")
        done = await client.say("How are my tasks?")
        answer = json.loads(last_results(client)["call-1"].content)
        assert answer["total"] == 3 and answer["not_read"] == ["Test task", "in-app notifications"]
        # Only what still goes on stands beside the answer.
        assert [t["title"] for t in done["result"]["content"]["assistant_result"]["tasks"]] == ["From a page"]


@assistant_test
async def test_a_reminder_that_was_closed_waits_no_more(client, patch):
    patch.setattr(config, "BKN_NOTIFY_URL", "http://notify")
    kind = registry.NotificationKind("paid.waits", "test.work", "needs_attention", lambda told: {"id": told["link"]})
    registry.add_notification_kinds([kind], paid=True)
    now = datetime.now(timezone.utc).isoformat()

    async def call_(self, method, url, **kwargs):
        return {"entries": [
            {"kind": "paid.waits", "created_at": now, "fallback_title": id_, "link": id_, "closed_at": closed}
            for id_, closed in (("open", None), ("over", now))
        ]}

    patch.setattr(registry.TaskContext, "call", call_)
    try:
        assert [t["title"] for t in (await client.get("/tasks"))["entries"]] == ["open"]
        assert (await client.get("/tasks/summary"))["needs_attention"] == 1
    finally:
        registry.reset_paid()


def test_what_waits_is_counted_by_the_bell_and_reaches_the_channels_for_todos(monkeypatch):
    sent = []
    monkeypatch.setattr(notify, "_later", lambda path, body: sent.append(body))
    notify.publish(notify.APPROVAL_PENDING, "a1", ["u1"], "Waiting", todo=True)
    notify.publish(notify.GROUP_FINISHED, "g1", ["u1"], "Ended")
    assert [body.get("channels") for body in sent] == [["email", "feishu"], None]
    # The bell leaves out todo reminders, and nothing else in the top bar counts these.
    assert not any("todo_reminder" in body for body in sent)


@assistant_test
async def test_what_cannot_be_started_here_is_said_and_starts_nothing(client, _):
    with adapter("test.page", level="L0", launch="page") as executor:
        client.script(
            calls(
                call("start_task", "paid", type="whatif.run", params={}), begin("test.page", "page"),
                call("start_task", "none", type="nope", params={}),
            ),
            "Told.",
        )
        done = await client.say("Do these")
        results = last_results(client)
        assert results["paid"].content.startswith("edition_required")
        assert json.loads(results["page"].content)["page"] == "bkn-project"
        assert results["none"].status == "error"
        [card] = done["result"]["content"]["assistant_result"]["tasks"]
        assert card["required_edition"] == "enterprise" and card["type"] == "whatif.run"
        assert not executor.started and not await rows(client)


@assistant_test
async def test_cancel_undo_and_the_badge(client, _):
    await client.unasked("start_task")
    with adapter(level="L2") as executor:
        client.script(calls(begin()), "Done.")
        done = await client.say("Create p1")
        [undo] = done["result"]["content"]["assistant_result"]["undo"]
        task_id = undo["path"].split("/")[2]
        assert (await client.get("/tasks/summary"))["running"] == 1 and executor.looked == 0
        for path in (f"/tasks/{task_id}", "/tasks/missing"):
            await client.get(path, 404, headers=OTHER)
        refused = await client.http.post(f"{ROOT}{undo['path']}", headers=AUTH)
        assert refused.status_code == 409 and refused.json()["code"] == "BknAgent.Assistant.TaskNotUndoable"
        executor.answer = "succeeded"
        assert "undo" in (await client.get(f"/tasks/{task_id}"))["actions"]
        undone = await client.http.post(f"{ROOT}{undo['path']}", headers=AUTH)
        assert undone.json()["status"] == "cancelled" and executor.undone == 1
        gone = await client.http.post(f"{ROOT}/tasks/{task_id}/cancel", headers=AUTH)
        assert gone.status_code == 409 and not executor.cancelled

        executor.answer = "running"
        client.script(calls(begin(ident="s2")), "Done.")
        await client.say("Create p1 again")
        running = next(t for t in (await client.get("/tasks"))["entries"] if t["task_id"] != task_id)
        cancelled = await client.http.post(f"{ROOT}/tasks/{running['task_id']}/cancel", headers=AUTH)
        assert cancelled.json()["status"] == "cancelled" and executor.cancelled == 1


@assistant_test
async def test_what_waits_for_the_user_comes_first_and_pages(client, _):
    async with client.factory() as session:
        for number, status in enumerate(("needs_attention", "succeeded", "failed")):
            session.add(tasks.store.new_row(
                USER, type="agent.run", title=status, status=status, origin="assistant", f_create_time=number,
            ))
        await session.commit()
    first = await client.get("/tasks", limit=2)
    rest = await client.get("/tasks", limit=2, cursor=first["next_cursor"])
    assert [t["title"] for t in first["entries"] + rest["entries"]] == ["needs_attention", "failed", "succeeded"]
    assert first["total"] == 3 and rest["next_cursor"] is None
    assert [t["title"] for t in (await client.get("/tasks", status="failed"))["entries"]] == ["failed"]


@assistant_test
async def test_a_task_the_user_may_no_longer_see_keeps_its_status(client, _):
    with adapter() as executor:
        done = await started(client)
        task_id = done["result"]["content"]["assistant_result"]["tasks"][0]["task_id"]
        await age(client, f_checked_time=None, f_detail="Reading table 3")
        executor.answer = registry.CallFailed(403)
        task = await client.get(f"/tasks/{task_id}")
        assert (task["status"], task["detail"]) == ("running", "No permission")


# ---- Vega ----


def test_vega_scan_and_index_build_over_its_routes(monkeypatch):
    sent = []
    task = {"id": "t1", "status": "stopping", "creator": {"id": "user-1"}, "create_time": 10_000}
    catalog = {"id": "c1", "name": "Sales", "type": "physical", "enabled": True, "update_time": 1}
    resource = {
        "id": "r1", "name": "Orders", "enabled": True, "catalog_id": "c1", "row_count": 12,
        "index_config": {"primary_key_fields": ["id"]},
    }
    active = []

    async def call_(self, method, url, *, params=None, json=None, internal=False):
        path = url.removeprefix(config.VEGA_BACKEND_BASE)
        sent.append((method, path, json, internal))
        if path == "/catalogs/c1":
            return {"entries": [catalog]}
        if path == "/resources/r1":
            return {"entries": [resource]}
        if method == "GET" and path in ("/build-tasks", "/discover-tasks"):
            return {"entries": active}
        if path.endswith("/stop"):
            raise registry.CallFailed(409)
        if method == "POST":
            return {"id": "t1"}
        return task

    monkeypatch.setattr(registry.TaskContext, "call", call_)
    ctx = registry.TaskContext(USER, "Bearer token-1")

    async def run():
        scan, build = registry.adapters()["vega.scan"], registry.adapters()["vega.index"]
        proposal = await build.prepare(ctx, build.params(resource_id="r1"))
        sent.clear()
        begun = await build.start(ctx, proposal)
        assert begun.external_ref == {"task_id": "t1"}
        assert sent == [
            ("POST", "/build-tasks", {"resource_id": "r1", "mode": "batch", "execute_type": "full"}, False)
        ]
        assert (await build.cancel(ctx, begun.external_ref)).status == "running"
        task["status"] = "a new one"
        assert (await build.status(ctx, begun.external_ref)).status is None
        active.append(task)
        assert (await build.reconcile(ctx, proposal, 10_000)).external_ref == {"task_id": "t1"}
        assert await build.reconcile(ctx, proposal, 60_000) is None
        try:
            await build.prepare(ctx, build.params(resource_id="r1"))
            raise AssertionError("a second build of one resource was prepared")
        except registry.Rejected:
            pass

        catalog["operations"] = ["view_detail"]
        try:
            await scan.prepare(ctx, scan.params(catalog_id="c1"))
            raise AssertionError("a scan was prepared without the permission")
        except registry.Rejected:
            pass
        catalog["operations"] = ["task_manage"]
        proposal = await scan.prepare(ctx, scan.params(catalog_id="c1"))
        sent.clear()
        await scan.start(ctx, proposal)
        assert sent == [("POST", "/catalogs/c1/discover", None, False)]

        # Only one resource of it: its catalog says who may, and its scan is not the catalog's.
        one = await scan.prepare(ctx, scan.params(resource_id="r1"))
        sent.clear()
        await scan.start(ctx, one)
        assert sent == [("POST", "/resources/r1/discover", None, False)] and one.target == "Orders"
        task["resource_id"] = "r1"
        assert await scan.reconcile(ctx, proposal, 10_000) is None
        assert (await scan.reconcile(ctx, one, 10_000)).external_ref == {"task_id": "t1"}
        for wrong in ({}, {"catalog_id": "c1", "resource_id": "r1"}):
            with pytest.raises(ValidationError):
                scan.params(**wrong)

        # While the user is away: the routes only this cluster reaches, as the user by name.
        sent.clear()
        await scan.status(registry.TaskContext(USER), begun.external_ref)
        assert sent == [("GET", config.VEGA_BACKEND_BASE.removesuffix("/v1") + "/in/v1/discover-tasks/t1", None, True)]

    asyncio.run(run())

    def told(kind, payload, ref):
        return [(key.type, key.id) for key in registry.adapters()[kind].resources(payload, ref)]

    # What the pages of the data catalog load again, when it starts and when it ends.
    assert told("vega.scan", {"catalog_id": "c1"}, {}) == [("catalog", "c1"), ("resource", ""), ("discover_task", "")]
    assert told("vega.scan", {"resource_id": "r1"}, {"task_id": "t1"}) == [("resource", "r1"), ("discover_task", "t1")]
    assert told("vega.index", {"resource_id": "r1"}, {"task_id": "t1"}) == [("resource", "r1"), ("build_task", "t1")]
    kind = registry.notification_kinds()["vega-backend.build_task.failed"]
    assert kind.external_ref({"link": "/task-management?tab=index-build&task_id=t1"}) == {"task_id": "t1"}


async def stop(client, task_id):
    client.script(calls(call("stop_task", task_id=task_id)), "Done.")
    events = await client.say("Stop it")
    if events.outcome == "paused":  # It cannot be taken back, so the user confirms it.
        assert events["interrupt"]["items"][0]["title"] == "Stop the task"
        client.script("Done.")
        await approve(client, events)
    return last_results(client)["call-1"]


@assistant_test
async def test_the_user_can_have_a_task_stopped_by_saying_so(client, _):
    with adapter() as executor:
        await started(client)
        [row] = await rows(client)
        client.script(calls(call("stop_task", task_id=row.f_task_id)), "Done.")
        assert (await client.say("Stop it")).outcome == "paused" and executor.cancelled == 0
        assert "cancelled" in (await stop(client, row.f_task_id)).content and executor.cancelled == 1
        assert "ended already" in (await stop(client, row.f_task_id)).content
        assert "no such task" in (await stop(client, "another")).content
    with adapter(cancel=False):
        await started(client)
        [_, row] = await rows(client)
        assert "cannot be stopped" in (await stop(client, row.f_task_id)).content


@assistant_test
async def test_the_overview_says_why_a_task_failed(client, _):
    with adapter() as executor:
        executor.fails = registry.CallFailed(400, "x", "The model service is not available")
        await started(client)
        client.script("Because of the model service.")
        await client.say("Why did it fail?")
        told = "\n".join(str(m.content) for m in client.model.asked[0])
        assert "failed (" in told and "The model service is not available" in told


@assistant_test
async def test_a_licence_that_lapses_ends_what_it_brought_with_the_next_message(client, monkeypatch):
    held = [True]
    monkeypatch.setattr(extension, "professional", lambda: held[0])
    await client.unasked("start_task")
    with adapter("test.paid", level="L2", edition="professional") as executor:
        client.script(calls(begin("test.paid")), "Started.")
        thread_id = (await client.say("Start it")).thread_id
        assert len(executor.started) == 1
        held[0] = False
        client.script(calls(begin("test.paid", "again")), "Not here.")
        await client.say("Once more", thread_id=thread_id)
        assert last_results(client)["again"].content.startswith("edition_required")
        assert len(executor.started) == 1


def test_every_kind_of_notification_is_declared():
    declared = (pathlib.Path(__file__).parents[4] / "docs/api/bkn-notify/kinds.md").read_text()
    kinds = {value for name, value in vars(notify).items() if name.isupper() and str(value).startswith("bkn-agent.")}
    assert len(kinds) == 7
    assert all(f"| `{kind}` | bkn-agent |" in declared for kind in kinds)
    known = set(registry.notification_kinds())
    assert len(known) == 5 and all(f"| `{kind}` | vega-backend |" in declared for kind in known)

    registry.add_notification_kinds([registry.NotificationKind("paid.done", "paid.task", "succeeded", lambda _: None)], paid=True)
    assert "paid.done" in registry.notification_kinds()
    registry.reset_paid()
    assert set(registry.notification_kinds()) == known


@pytest.mark.skipif(not os.getenv("BKN_AGENT_TEST_MARIADB_HOST"), reason="isolated MariaDB not configured")
def test_a_task_moved_through_another_session_is_shown_as_it_is_now(monkeypatch):
    """REPEATABLE READ: the request's session, which read the task first, would still see it as it was."""
    host, port = os.environ["BKN_AGENT_TEST_MARIADB_HOST"], int(os.getenv("BKN_AGENT_TEST_MARIADB_PORT", "3306"))
    name = "assistant_shown_" + uuid.uuid4().hex
    admin = pymysql.connect(host=host, port=port, user="root", password="", autocommit=True)

    async def new_run(status):
        row = store.new_row(
            USER, type=registry.SUBAGENT_TASK, title="Late orders", status=status, origin="assistant",
            f_payload={"agent": "composed"},
        )
        async with db.SessionLocal() as session:
            session.add(row)
            await session.commit()
        return row

    async def rerun(account, task):
        return await new_run("queued")

    async def run():
        engine = create_async_engine(f"mysql+aiomysql://root:@{host}:{port}/{name}?charset=utf8mb4")
        monkeypatch.setattr(db, "SessionLocal", async_sessionmaker(engine, expire_on_commit=False))
        monkeypatch.setattr(background, "rerun", rerun)
        monkeypatch.setattr(notify, "close", lambda *args: None)
        monkeypatch.setattr(notify, "publish", lambda *args, **kwargs: None)
        try:
            async with engine.begin() as connection:
                await connection.run_sync(Base.metadata.create_all)
            old = await new_run("queued")
            async with db.SessionLocal() as session:
                shown = await assistant_tasks.cancel_task(old.f_task_id, USER, session)
            assert shown["status"] == "cancelled"
            async with db.SessionLocal() as session:
                shown = await assistant_runs.rerun(old.f_task_id, USER, session)
            assert shown["task_id"] != old.f_task_id and shown["status"] == "queued"
        finally:
            await engine.dispose()

    try:
        with admin.cursor() as cursor:
            cursor.execute(f"CREATE DATABASE `{name}` CHARACTER SET utf8mb4")
        asyncio.run(run())
    finally:
        with admin.cursor() as cursor:
            cursor.execute(f"DROP DATABASE IF EXISTS `{name}`")
        admin.close()

