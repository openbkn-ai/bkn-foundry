# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Schedules: times, what is confirmed, what the scheduler does with them, and retention."""

from datetime import datetime
from zoneinfo import ZoneInfo

import pytest
from pydantic import BaseModel
from sqlalchemy import select, update

from app import db
from app.assistant import background, cleanup, grants, notify, registry, scheduler, schedules, store
from app.assistant.tables import AssistantTaskRow, FeedbackRow, ScheduleRow, UsageDailyRow
from app.auth import Account
from app.commons import locale
from app.config import config
from app.dao import _now_ms
from app.errors import err
from app.models import TaskRow
from app.test.test_assistant import AUTH, OTHER, ROOT, assistant_test, call, calls, last_results
from app.test.test_assistant_tasks import adapter


class NoParams(BaseModel):
    pass


def at(zone, *parts):
    return int(datetime(*parts, tzinfo=ZoneInfo(zone)).timestamp() * 1000)


def test_cron_follows_the_clocks_of_its_time_zone():
    zone = "America/New_York"
    # 02:30 does not exist on 8 March 2026: it runs an hour later, and at 02:30 again the day after.
    first = schedules.next_run("30 2 * * *", zone, at(zone, 2026, 3, 8, 0, 0))
    assert first == at(zone, 2026, 3, 8, 3, 30)
    assert schedules.next_run("30 2 * * *", zone, first) == at(zone, 2026, 3, 9, 2, 30)
    # 01:30 happens twice on 1 November 2026 and runs once.
    once = schedules.next_run("30 1 * * *", zone, at(zone, 2026, 11, 1, 0, 0))
    assert schedules.next_run("30 1 * * *", zone, once) == at(zone, 2026, 11, 2, 1, 30)
    # Weekdays from Friday evening; day of month or weekday when both are given.
    zone = "Asia/Shanghai"
    assert schedules.next_run("0 9 * * 1-5", zone, at(zone, 2026, 12, 25, 10, 0)) == at(zone, 2026, 12, 28, 9, 0)
    assert schedules.next_run("0 9 1 * 0", "UTC", at("UTC", 2026, 12, 28, 0, 0)) == at("UTC", 2027, 1, 1, 9, 0)
    assert schedules.shortest_gap_s("*/15 * * * *") == 900
    assert schedules.shortest_gap_s("0 9 * * 1") == 86400
    for bad in ("* * *", "61 * * * *", "*/0 * * * *"):
        with pytest.raises(ValueError):
            schedules.next_run(bad, "UTC", 0)


def test_a_time_is_said_in_words():
    before = locale.get_effective_locale()

    def said(cron, language="zh-CN"):
        locale.set_effective_locale(language)
        try:
            return schedules.recurrence(ScheduleRow(f_trigger="time", f_cron=cron))
        finally:
            locale.set_effective_locale(before)

    assert [said(cron) for cron in ("0 9 * * *", "30 8 * * 1-5", "0 2 * * 1", "0 9 * * 0,6", "0 9 1 * *")] == [
        "每天 09:00", "工作日 08:30", "每周一 02:00", "每周六、周日 09:00", "每月 1 日 09:00",
    ]
    assert said("0 9 * * 1", "en-US") == "Every Monday at 09:00"
    assert said("*/20 * * * *") == "*/20 * * * *" and said(None) == "只运行一次"


class World:
    """bkn-safe, bkn-notify and the background runs, faked."""

    def __init__(self, monkeypatch):
        self.issued, self.revoked, self.told, self.sent = [], [], [], []
        self.languages, self.links = [], []
        self.refuse = None

        async def issue_standing(account, kn_id, agent_id, schedule_id, ttl_s):
            self.issued.append((kn_id, agent_id, ttl_s))
            return f"grant-{len(self.issued)}"

        async def revoke_standing(standing_id):
            self.revoked.append(standing_id)

        async def exchange(standing_id, task_id, ttl_s=3600):
            return grants.Grant(standing_id, task_id, "bex_test", 4_000_000_000)

        async def check(account, request):
            return None

        async def dispatch(account, requests, *, origin, thread_id=None, schedule=None, payload=None):
            if isinstance(self.refuse, Exception):
                raise self.refuse
            if self.refuse:
                raise registry.Rejected(self.refuse)
            row = store.new_row(
                account, type=registry.SUBAGENT_TASK, title=requests[0].title, status="queued", origin=origin,
                f_schedule_id=schedule.f_schedule_id,
            )
            async with db.SessionLocal() as session:
                session.add(row)
                await session.commit()
            self.sent.append(row.f_task_id)
            self.languages.append(locale.get_effective_locale())
            return [row]

        def publish(kind, dedup_key, recipients, title, **more):
            self.told.append((kind, more.get("params")))
            self.links.append(more.get("link"))

        monkeypatch.setattr(grants, "issue_standing", issue_standing)
        monkeypatch.setattr(grants, "revoke_standing", revoke_standing)
        monkeypatch.setattr(grants, "exchange", exchange)
        monkeypatch.setattr(background, "check", check)
        monkeypatch.setattr(background, "dispatch", dispatch)
        monkeypatch.setattr(notify, "publish", publish)


async def saved(schedule_id):
    async with db.SessionLocal() as session:
        return await session.get(ScheduleRow, schedule_id)


async def runs():
    async with db.SessionLocal() as session:
        rows = await session.execute(select(AssistantTaskRow).order_by(AssistantTaskRow.f_create_time))
        return list(rows.scalars())


async def due(schedule_id, ago_ms=1000):
    await schedules.patch(schedule_id, f_next_run_time=_now_ms() - ago_ms, f_last_run_time=None)


async def ended(task_id, status, **fields):
    await store.move(task_id, status, **fields)
    async with db.SessionLocal() as session:
        task = await session.get(AssistantTaskRow, task_id)
    await schedules.run_finished(task)


async def make(client, **args):
    client.script(calls(call("create_schedule", **{"title": "Check", **args})), "Set.")
    events = await client.say("Set it up")
    if events.outcome == "paused":
        client.script("Set.")
        events = await client.resume(
            events.run_id, approval_id=events["interrupt"]["approval_id"],
            decisions={"call-1": {"type": "approve"}},
        )
    assert events.outcome == "succeeded", events.response.text
    return events["result"]["content"]["assistant_result"]["schedules"][0]


AGENT_RUN = {"kind": "subagent", "cron": "0 9 * * 1-5", "agent": "qa", "kn_id": "network-1", "goal": "Look for odd data"}
WATCHED = {"kind": "subagent", "agent": "qa", "kn_id": "network-1", "goal": "Look for odd data"}


@assistant_test
async def test_a_reminder_is_made_and_sent_once(client, monkeypatch):
    world = World(monkeypatch)
    await client.unasked("create_schedule")
    client.script(
        calls(call("create_schedule", title="Build", kind="reminder", cron="0 9 * * *", text="Look at the build")),
        "Set.",
    )
    events = await client.say("Remind me")
    assert events.outcome == "succeeded", events.response.text
    shown = events["result"]["content"]["assistant_result"]
    schedule_id = shown["schedules"][0]["schedule_id"]
    assert len(shown["schedules"][0]["next_runs"]) == 3 and world.issued == []
    assert shown["undo"][0]["path"] == f"/schedules/{schedule_id}"

    await due(schedule_id)
    row = await saved(schedule_id)
    await scheduler.fire(row)
    await scheduler.fire(row)  # Another look at the same due time claims nothing.
    assert world.told == [(notify.SCHEDULE_REMINDER, {"text": "Look at the build"})]
    assert [r.f_status for r in await runs()] == ["succeeded"]

    await due(schedule_id, ago_ms=3 * schedules.DAY_MS)
    await scheduler.tick()
    assert "Missed" in [r.f_detail for r in await runs()]

    # Someone else's schedule is as good as missing; delete can be taken back.
    await client.get(f"/schedules/{schedule_id}", 404, headers=OTHER)
    assert (await client.http.delete(f"{ROOT}/schedules/{schedule_id}", headers=AUTH)).status_code == 204
    await client.get(f"/schedules/{schedule_id}", 404)
    restored = await client.http.post(f"{ROOT}/schedules/{schedule_id}/restore", headers=AUTH)
    assert restored.json()["status"] == "active", restored.text
    detail = await client.get(f"/schedules/{schedule_id}")
    assert len(detail["runs"]) >= 2 and len(detail["next_runs"]) == 3


@assistant_test
async def test_a_digest_lists_what_was_done_without_a_model(client, monkeypatch):
    world = World(monkeypatch)
    schedule_id = (await make(client, kind="digest", cron="0 9 * * 1"))["schedule_id"]
    async with db.SessionLocal() as session:
        session.add(store.new_row(
            Account("user-1", "user"), type="x.y", title="Built the network", status="succeeded", origin="assistant",
        ))
        await session.commit()
    owner = (await saved(schedule_id)).f_account_id
    async with db.SessionLocal() as session:
        await session.execute(update(AssistantTaskRow).values(f_account_id=owner))
        await session.commit()
    client.model.asked = []
    await due(schedule_id)
    zone = (await saved(schedule_id)).f_timezone
    day_back = [schedules.when(_now_ms() - schedules.DAY_MS, zone)]
    await scheduler.tick()
    day_back.append(schedules.when(_now_ms() - schedules.DAY_MS, zone))
    begin, done, *_ = world.told[0][1]["text"].split("\n")
    # A day back when nothing else was asked for, and without the states only the code knows.
    assert begin.removeprefix("Since ") in day_back and client.model.asked == []
    assert done.startswith("1 tasks: Built the network") and "succeeded" not in done


@assistant_test
async def test_an_agent_is_sent_only_after_the_card_and_holds_a_grant_while_on(client, monkeypatch):
    world = World(monkeypatch)

    async def network(ctx, method, url, **_):
        assert (method, url.rsplit("/", 1)[1]) == ("GET", "network-1")
        return {"name": "Wholesale"}

    monkeypatch.setattr(registry.TaskContext, "call", network)
    client.script(calls(call("create_schedule", title="Check", channels=["email"], **AGENT_RUN)), "Set.")
    events = await client.say("Check it every workday")
    assert events.outcome == "paused", events.response.text
    card = events["interrupt"]["items"][0]
    # By their names: an id says nothing to the user.
    assert card["title"] == "Create the schedule Check"
    assert {"Network: Wholesale", "Also sent by: email"} <= set(card["impact"])
    assert "studio_smart_qa" not in "".join(card["impact"]) and world.issued == []
    client.script("Set.")
    done = await client.resume(
        events.run_id, approval_id=events["interrupt"]["approval_id"], decisions={"call-1": {"type": "approve"}}
    )
    schedule_id = done["result"]["content"]["assistant_result"]["schedules"][0]["schedule_id"]
    assert world.issued[0][:2] == ("network-1", "qa") and world.issued[0][2] <= 90 * 86400

    for action, grant in (("pause", None), ("resume", "grant-2"), ("renew", "grant-3")):
        response = await client.http.post(f"{ROOT}/schedules/{schedule_id}/{action}", headers=AUTH)
        assert response.status_code == 200, response.text
        assert (await saved(schedule_id)).f_grant_id == grant
    assert world.revoked == ["grant-1", "grant-2"]


def test_amounts_of_tokens_read_as_on_the_pages():
    assert [schedules.amount(n) for n in (950, 500_000, 1_500_000, 2_000_000)] == ["950", "500K", "1.5M", "2M"]


@assistant_test
async def test_runs_wait_for_each_other_and_three_failures_pause(client, monkeypatch):
    world = World(monkeypatch)
    schedule_id = (await make(client, **AGENT_RUN, notify="on_problem"))["schedule_id"]
    await due(schedule_id)
    await scheduler.tick()
    await due(schedule_id)
    await scheduler.tick()  # The first run has not ended.
    assert len(world.sent) == 1 and "The last run is still waiting" in [r.f_detail for r in await runs()]

    await ended(world.sent[0], "succeeded", f_result={"needs_attention": False})
    assert world.told == []
    for _ in range(2):
        await due(schedule_id)
        await scheduler.tick()
        await ended(world.sent[-1], "succeeded", f_result={})  # Unreadable: look at it.
    assert [kind for kind, _ in world.told] == [notify.SCHEDULE_FINISHED] * 2

    world.refuse = "no such Agent"
    for _ in range(3):
        await due(schedule_id)
        await scheduler.tick()
    row = await saved(schedule_id)
    assert (row.f_status, row.f_grant_id, world.revoked) == ("paused", None, ["grant-1"])
    assert world.told[-1][0] == notify.SCHEDULE_PAUSED


@assistant_test
async def test_a_network_no_longer_theirs_pauses_a_schedule_at_once(client, monkeypatch):
    world = World(monkeypatch)
    timed = (await make(client, **AGENT_RUN))["schedule_id"]
    watched = (await make(client, **WATCHED, trigger="event", condition="answer_marked_wrong"))["schedule_id"]

    async def refused(*args, **kwargs):
        raise grants.Refused()

    world.refuse = grants.Refused()
    monkeypatch.setattr(grants, "exchange", refused)
    scheduler._credentials.clear()
    for schedule_id in (timed, watched):
        await due(schedule_id)
    await scheduler.tick()
    assert [(await saved(one)).f_status for one in (timed, watched)] == ["paused", "paused"]
    assert [kind for kind, _ in world.told] == [notify.SCHEDULE_PAUSED] * 2


@assistant_test
async def test_the_least_time_between_two_runs_is_a_setting(client, monkeypatch):
    World(monkeypatch)
    often = {**AGENT_RUN, "cron": "*/15 * * * *"}
    client.script(calls(call("create_schedule", title="Check", **often)), "No.")
    await client.say("Set it up")
    assert last_results(client)["call-1"].status == "error"
    monkeypatch.setitem(vars(config), "ASSISTANT_SUBAGENT_MIN_INTERVAL_S", 900)
    assert (await make(client, **often))["schedule_id"]


@assistant_test
async def test_an_event_runs_once_for_each_new_mark_and_moves_on_after_success(client, monkeypatch):
    world = World(monkeypatch)
    schedule_id = (await make(client, **WATCHED, trigger="event", condition="answer_marked_wrong"))["schedule_id"]
    await due(schedule_id)
    await scheduler.tick()
    assert world.sent == [] and await runs() == []

    async with db.SessionLocal() as session:
        session.add(FeedbackRow(
            f_feedback_id="f1", f_account_id="someone", f_run_id="r1", f_kn_id="network-1", f_rating="wrong",
            f_create_time=_now_ms(),
        ))
        await session.commit()
    await due(schedule_id)
    await scheduler.tick()
    await ended(world.sent[0], "failed")
    assert (await saved(schedule_id)).f_cursor["mark"] == ""
    await due(schedule_id)
    await scheduler.tick()
    await ended(world.sent[1], "succeeded")
    await due(schedule_id)
    await scheduler.tick()
    assert len(world.sent) == 2

    # One the user cancels, or whose card nobody decides, is not sent again for the same event.
    async with db.SessionLocal() as session:
        session.add(FeedbackRow(
            f_feedback_id="f2", f_account_id="someone", f_run_id="r2", f_kn_id="network-1", f_rating="wrong",
            f_create_time=_now_ms(),
        ))
        await session.commit()
    await due(schedule_id)
    await scheduler.tick()
    await ended(world.sent[2], "cancelled")
    await due(schedule_id)
    await scheduler.tick()
    assert len(world.sent) == 3


@assistant_test
async def test_an_event_with_a_comparison_runs_when_the_value_comes_to_hold(client, monkeypatch):
    world, value = World(monkeypatch), [80]

    async def read(ctx, kn_id, params):
        return registry.Reading(f"{value[0]}%", mark=str(value[0]), value=value[0])

    monkeypatch.setitem(registry._conditions, "rate", registry.Condition(
        "rate", registry.Text("通过率", "Pass rate"), "community", True, NoParams, read
    ))
    schedule_id = (await make(
        client, **WATCHED, trigger="event", condition="rate", operator="<", target=70
    ))["schedule_id"]
    # Under the target once is one run, however the value moves there; back over it and under again is another.
    for now, sent in ((80, 0), (60, 1), (50, 1), (90, 1), (65, 2)):
        value[0] = now
        await due(schedule_id)
        await scheduler.tick()
        assert len(world.sent) == sent, now
        for row in await runs():
            if row.f_status == "queued":
                await ended(row.f_task_id, "succeeded", f_result={"needs_attention": False})


@assistant_test
async def test_a_goal_pauses_after_three_runs_that_gain_nothing(client, monkeypatch):
    world, value = World(monkeypatch), [50]

    async def read(ctx, kn_id, params):
        return registry.Reading(f"pass rate {value[0]}%", value=value[0])

    monkeypatch.setitem(registry._conditions, "rate", registry.Condition(
        "rate", registry.Text("通过率", "Pass rate"), "community", True, NoParams, read
    ))
    goal = {**WATCHED, "trigger": "goal", "condition": "rate", "operator": ">=", "target": 90}
    schedule_id = (await make(client, **goal))["schedule_id"]
    # While there is nothing to judge by, it neither runs nor counts as failing.
    value[0] = None
    for _ in range(4):
        await due(schedule_id)
        await scheduler.tick()
    row = await saved(schedule_id)
    assert (world.sent, row.f_status, row.f_condition["last_value"]) == ([], "active", None)
    value[0] = 50
    for number in range(4):
        await due(schedule_id)
        await scheduler.tick()
        if number < 3:
            await ended(world.sent[-1], "succeeded", f_input_tokens=10_000_000)  # No limit, only counted.
    row = await saved(schedule_id)
    assert (len(world.sent), row.f_status) == (3, "paused")
    assert (await client.get(f"/schedules/{schedule_id}"))["usage"]["input_tokens"] == 30_000_000


@assistant_test
async def test_what_cannot_be_made_says_why(client, monkeypatch):
    World(monkeypatch)
    account = Account("user-1", "user")

    async def refused(**args):
        with pytest.raises(registry.Rejected) as told:
            await schedules.prepare(account, schedules.NewSchedule(**{"title": "t", "timezone": "UTC", **args}))
        return str(told.value)

    for once in ({"in_minutes": 5, "cron": "0 9 * * *"}, {}):
        assert "in_minutes" in await refused(kind="reminder", text="x", **once)
    soon = await schedules.prepare(
        account, schedules.NewSchedule(title="t", kind="reminder", text="x", in_minutes=30, timezone="UTC")
    )
    assert abs(soon.f_run_at - _now_ms() - 30 * 60_000) < 60_000
    assert "15" in await refused(kind="reminder", cron="*/5 * * * *", text="x")
    assert "edition_required" in await refused(**WATCHED, trigger="event", condition="metric")
    assert "edition_required" in await refused(kind="kn_optimize", cron="0 2 * * 1", kn_id="network-1")


@assistant_test
async def test_retention_drops_only_old_and_only_its_own_records(client, _):
    account, old = Account("user-1", "user"), _now_ms() - 500 * schedules.DAY_MS
    async with db.SessionLocal() as session:
        session.add(store.new_row(
            account, type=registry.SUBAGENT_TASK, title="old", status="succeeded", origin="assistant",
            f_external_ref={"run_id": "mine"}, f_finish_time=old,
        ))
        session.add(store.new_row(account, type="x.y", title="new", status="succeeded", origin="assistant"))
        for task_id in ("mine", "theirs"):
            session.add(TaskRow(f_task_id=task_id, f_agent_id="a", f_account_id="user-1", f_create_time=old,
                                f_update_time=old))
        session.add(UsageDailyRow(f_account_id="user-1", f_day="2020-01-01", f_source="chat", f_model_id="m",
                                  f_update_time=old))
        await session.commit()
    await cleanup.run()
    assert [r.f_title for r in await runs()] == ["new"]
    async with db.SessionLocal() as session:
        assert (await session.execute(select(TaskRow.f_task_id))).scalars().all() == ["theirs"]
        assert (await session.execute(select(UsageDailyRow))).first() is None


@assistant_test
async def test_a_run_speaks_the_language_its_schedule_was_made_in(client, monkeypatch):
    world = World(monkeypatch)
    schedule_id = (await make(client, **AGENT_RUN))["schedule_id"]
    for language in ("en-US", "zh-CN"):
        await schedules.patch(schedule_id, payload={"language": language})
        await due(schedule_id)
        await scheduler.tick()
        await ended(world.sent[-1], "succeeded")
    assert world.languages == ["en-US", "zh-CN"]
    # Two unread notices of one schedule are two.
    first, second = world.links[-2:]
    assert first.startswith(f"/account/assistant?schedule={schedule_id}") and first != second


@assistant_test
async def test_a_one_off_that_sent_nothing_out_says_so(client, monkeypatch):
    world = World(monkeypatch)
    once = {**{k: v for k, v in AGENT_RUN.items() if k != "cron"}, "in_minutes": 30}
    made = [(await make(client, **once))["schedule_id"] for _ in range(2)]
    silent = (await make(client, **once, notify="never"))["schedule_id"]
    world.refuse = "The Agent was deleted."
    for schedule_id, ago in ((made[0], 1000), (made[1], 2 * schedules.HOUR_MS), (silent, 1000)):
        await due(schedule_id, ago_ms=ago)
        await scheduler.tick()
        row = await saved(schedule_id)
        assert (row.f_status, row.f_grant_id) == ("finished", None)
    assert [(kind, more["outcome"]) for kind, more in world.told] == [
        (notify.SCHEDULE_FINISHED, "The Agent was deleted."), (notify.SCHEDULE_FINISHED, "Missed"),
    ]
    assert world.sent == [] and sorted(world.revoked) == ["grant-1", "grant-2", "grant-3"]


@assistant_test
async def test_a_used_up_limit_is_put_down_once_a_day_for_what_is_checked_often(client, monkeypatch):
    world = World(monkeypatch)
    schedule_id = (await make(client, **WATCHED, trigger="event", condition="answer_marked_wrong"))["schedule_id"]
    async with db.SessionLocal() as session:
        session.add(FeedbackRow(
            f_feedback_id="f1", f_account_id="someone", f_run_id="r1", f_kn_id="network-1", f_rating="wrong",
            f_create_time=_now_ms(),
        ))
        await session.commit()
    world.refuse = err(429, "BknAgent.Assistant.RunsLimit", limit=1)
    for _ in range(3):
        await due(schedule_id)
        await scheduler.tick()
    assert [r.f_status for r in await runs()] == ["cancelled"]
    row = await saved(schedule_id)
    assert (row.f_status, row.f_failure_count, world.told) == ("active", 0, [])
    # The next day it is put down again; with room it runs, for the same mark.
    await schedules.patch(schedule_id, condition={"refused_day": "2000-01-01"})
    await due(schedule_id)
    await scheduler.tick()
    assert len(await runs()) == 2
    world.refuse = None
    await due(schedule_id)
    await scheduler.tick()
    assert len(world.sent) == 1


@assistant_test
async def test_what_the_administrator_turned_off_stays_due(client, monkeypatch):
    world = World(monkeypatch)
    schedule_id = (await make(client, **WATCHED, trigger="event", condition="answer_marked_wrong"))["schedule_id"]
    async with db.SessionLocal() as session:
        session.add(FeedbackRow(
            f_feedback_id="f1", f_account_id="someone", f_run_id="r1", f_kn_id="network-1", f_rating="wrong",
            f_create_time=_now_ms(),
        ))
        await session.commit()
    monkeypatch.setattr(config, "ASSISTANT_EVENTS_ENABLED", False)
    await due(schedule_id)
    await scheduler.tick()
    assert world.sent == [] and (await saved(schedule_id)).f_next_run_time < _now_ms()
    with pytest.raises(registry.Rejected, match="停用"):
        await schedules.prepare(Account("user-1", "user"), schedules.NewSchedule(
            **WATCHED, title="t", timezone="UTC", trigger="event", condition="answer_marked_wrong"
        ))
    monkeypatch.setattr(config, "ASSISTANT_EVENTS_ENABLED", True)
    await scheduler.tick()
    assert len(world.sent) == 1


@assistant_test
async def test_a_queued_run_the_used_up_limit_stops_is_no_failure_of_its_schedule(client, monkeypatch):
    world = World(monkeypatch)
    schedule_id = (await make(client, **AGENT_RUN))["schedule_id"]
    for reason, counted in (("limit", 0), (None, 1)):
        await due(schedule_id)
        await scheduler.tick()
        await ended(world.sent[-1], "failed", f_reason=reason, f_detail="Used up")
        assert (await saved(schedule_id)).f_failure_count == counted


@assistant_test
async def test_a_card_says_in_words_what_a_schedule_waits_for(client, monkeypatch):
    World(monkeypatch)
    with adapter():
        client.script(calls(call(
            "create_schedule", title="Check", **WATCHED, trigger="event", condition="task_finished",
            condition_params={"task_type": "test.build", "outcome": "failed"},
        )), "Set.")
        [card] = (await client.say("Tell me when a build fails"))["interrupt"]["items"]
        assert "Condition: A task of a type, started by the user, ended: Test task, failed" in card["impact"]


@assistant_test
async def test_an_event_of_a_finished_task_reads_the_task_while_its_user_is_away(client, monkeypatch):
    world = World(monkeypatch)
    with adapter() as executor:
        condition = {"trigger": "event", "condition": "task_finished", "condition_params": {"task_type": "test.build"}}
        schedule_id = (await make(client, **WATCHED, **condition))["schedule_id"]
        async with db.SessionLocal() as session:
            session.add(store.new_row(
                Account("user-1", "user"), type="test.build", title="Build p1", status="running", origin="assistant",
                f_external_ref={"id": "job-1"},
            ))
            await session.commit()
        await due(schedule_id)
        await scheduler.tick()
        assert executor.looked == 1 and world.sent == []
        executor.answer = "succeeded"
        async with db.SessionLocal() as session:
            await session.execute(update(AssistantTaskRow).values(f_checked_time=None))
            await session.commit()
        await due(schedule_id)
        await scheduler.tick()
        assert executor.looked == 2 and len(world.sent) == 1


@assistant_test
async def test_an_event_reminds_without_a_network_an_agent_or_a_model(client, monkeypatch):
    world = World(monkeypatch)
    with adapter():
        schedule_id = (await make(
            client, kind="reminder", text="Look at the build", trigger="event", condition="task_finished",
            condition_params={"task_type": "test.build"},
        ))["schedule_id"]
        client.model.asked = []

        async def built(title, status="succeeded"):
            async with db.SessionLocal() as session:
                session.add(store.new_row(
                    Account("user-1", "user"), type="test.build", title=title, status=status, origin="assistant",
                    f_finish_time=_now_ms(),
                ))
                await session.commit()

        async def look():
            await schedules.patch(schedule_id, f_next_run_time=_now_ms() - 1000)
            await scheduler.tick()

        await look()
        assert world.told == []
        for title, status, said in (("Build p1", "succeeded", "succeeded"), ("Build p2", "failed", "failed")):
            await built(title, status)
            # Told once for each, also when the next one ends right after it.
            await look()
            await look()
            assert world.told.pop() == (
                notify.SCHEDULE_REMINDER, {"text": f"Look at the build\n{title}: {said}"}
            )
            assert world.told == []
    assert world.issued == world.sent == client.model.asked == []


@assistant_test
async def test_an_event_of_a_network_reminds_only_who_may_view_it(client, monkeypatch):
    world = World(monkeypatch)
    asked = {"kind": "reminder", "text": "Look at it", "trigger": "event", "condition": "answer_marked_wrong"}
    account, viewed = Account("user-1", "user"), []

    async def authorize(_account, kn_id):
        viewed.append(kn_id)
        if kn_id != "network-1":
            raise err(403, "BknAgent.Forbidden")

    monkeypatch.setattr(background, "authorize_execution", authorize)

    async def refused(**args):
        with pytest.raises(registry.Rejected) as told:
            await schedules.prepare(account, schedules.NewSchedule(title="t", timezone="UTC", **{**asked, **args}))
        return str(told.value)

    assert "请指明知识网络" in await refused()
    assert "没有查看该知识网络的权限" in await refused(kn_id="network-2")
    assert "提醒请使用事件" in await refused(kn_id="network-1", trigger="goal")
    schedule_id = (await make(client, **asked, kn_id="network-1"))["schedule_id"]
    # Its right to look is checked at bkn-safe again while the user is away.
    assert [one[:2] for one in world.issued] == [("network-1", grants.PROJECT)] and "network-1" in viewed
    await client.http.post(f"{ROOT}/schedules/{schedule_id}/pause", headers=AUTH)
    await client.http.post(f"{ROOT}/schedules/{schedule_id}/resume", headers=AUTH)
    assert world.revoked == ["grant-1"] and (await saved(schedule_id)).f_grant_id == "grant-2"


@assistant_test
async def test_a_schedule_is_changed_in_place_and_changed_back(client, monkeypatch):
    World(monkeypatch)
    await client.unasked("manage_schedules")
    made = await make(client, kind="reminder", cron="0 9 * * 1", text="Water the plants")

    async def change(**changes):
        client.script(calls(call("manage_schedules", action="change", schedule_id=made["schedule_id"], changes=changes)), "Ok.")
        return await client.say("Change it")

    events = await change(cron="0 18 * * 5", text="Water the ferns", channels=["email"])
    [now] = events["result"]["content"]["assistant_result"]["schedules"]
    assert (now["schedule_id"], now["cron"], now["text"], now["channels"]) == (
        made["schedule_id"], "0 18 * * 5", "Water the ferns", ["email"],
    )
    assert now["next_run_time"] == schedules.next_run("0 18 * * 5", now["timezone"], _now_ms())
    [undo] = events["result"]["content"]["assistant_result"]["undo"]
    back = await client.http.request(undo["method"], f"{ROOT}{undo['path']}", headers=AUTH)
    assert back.status_code == 200, back.text
    was = back.json()
    assert (was["cron"], was["text"], was["channels"]) == ("0 9 * * 1", "Water the plants", [])
    assert was["next_run_time"] == made["next_run_time"]
    assert (await client.http.request(undo["method"], f"{ROOT}{undo['path']}", headers=AUTH)).status_code == 409

    # Once instead of every week; nothing named, or what a reminder has not, is refused.
    [once] = (await change(in_minutes=60))["result"]["content"]["assistant_result"]["schedules"]
    assert once["cron"] is None and once["run_at"] == once["next_run_time"]
    for refused in ({}, {"notify": "never"}, {"cron": "* * * * *"}):
        events = await change(**refused)
        assert "schedules" not in {k for k, v in events["result"]["content"]["assistant_result"].items() if v}
