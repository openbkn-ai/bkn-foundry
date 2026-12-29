# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Messages to people, the history of what was done, and marking an answer wrong."""

import json

from fastapi import HTTPException
from langchain_core.utils.function_calling import convert_to_openai_tool
from sqlalchemy import select

from app.assistant import message_tools, messages, notify, registry, schedules, store
from app.assistant.tables import FeedbackRow, MessageRecipientRow, MessageRow
from app.auth import Account
from app.config import config
from app.routers import assistant_messages
from app.test.test_assistant import (
    AUTH, OTHER, PAGE, ROOT, assistant_test, call, calls, last_results,
)


def people(monkeypatch, *disabled):
    """bkn-safe and bkn-notify as the messages see them; returns what was published."""
    published = []

    async def contacts(account, ids):
        return {i: {"id": i, "name": f"Name of {i}", "enabled": i not in disabled} for i in ids}

    monkeypatch.setattr(messages, "contacts", contacts)
    monkeypatch.setattr(notify, "publish", lambda *args, **kwargs: published.append((args, kwargs)))
    return published


async def stored(client):
    async with client.factory() as session:
        rows = (await session.execute(select(MessageRow))).scalars().all()
        to = (await session.execute(select(MessageRecipientRow.f_recipient_id))).scalars().all()
    return rows, sorted(to)


@assistant_test
async def test_a_message_to_oneself_is_sent_without_asking_once_the_user_said_so(client, monkeypatch):
    published = people(monkeypatch)
    client.script(calls(call("send_message", to="me", body="Buy milk")))
    assert (await client.say("Remind me", page=PAGE)).outcome != "succeeded" and not published
    await client.unasked("send_message")
    client.script(calls(call("send_message", to="me", body="Buy milk", channels=["email"])), "Sent.")
    events = await client.say("Remind me", page=PAGE)
    assert events.outcome == "succeeded", events.response.text
    assert [m["body"] for m in events["result"]["content"]["assistant_result"]["messages"]] == ["Buy milk"]
    assert (await stored(client))[1] == ["user-1"]
    (args, kwargs), = published
    assert args[0] == notify.MESSAGE_RECEIVED and args[2] == ["user-1"]
    assert kwargs["channels"] == ["email"] and "Buy milk" not in f"{args}{kwargs}"


@assistant_test
async def test_a_message_to_colleagues_goes_to_whom_the_user_picks_on_the_card(client, monkeypatch):
    published = people(monkeypatch, "user-gone")
    client.script(calls(call("send_message", to="colleagues", body="Hi", recipient_hint="Li")))
    events = await client.say("Tell Li", page=PAGE)
    assert events.outcome == "paused", events.response.text
    card = events["interrupt"]
    assert card["items"][0]["editable"] == ["body", "links", "recipient_ids"]
    assert (await stored(client))[0] == []

    client.script("Sent.")
    done = await client.resume(
        events.run_id, approval_id=card["approval_id"],
        decisions={"call-1": {"type": "edit", "args": {
            "body": "Hello", "recipient_ids": ["other", "user-gone"], "links": ["/account/assistant"],
        }}},
    )
    assert done.outcome == "succeeded", done.response.text
    rows, to = await stored(client)
    assert [(r.f_body, r.f_links) for r in rows] == [("Hello", ["/account/assistant"])] and to == ["other"]
    assert published[0][1].get("channels") is None
    assert "skipped_disabled_or_unknown" in last_results(client)["call-1"].content


@assistant_test
async def test_the_model_cannot_choose_recipients(client, monkeypatch):
    people(monkeypatch)
    schema = convert_to_openai_tool(message_tools.build(None)[0])["function"]["parameters"]
    assert "recipient_ids" not in schema["properties"]
    client.script(calls(call("send_message", to="colleagues", body="Hi", recipient_ids=["other"])), "No.")
    events = await client.say("Tell them", page=PAGE)
    assert events.outcome == "succeeded", events.response.text
    assert "recipient_ids" in last_results(client)["call-1"].content
    assert (await stored(client))[0] == []


@assistant_test
async def test_the_limits_of_a_message(client, monkeypatch):
    people(monkeypatch)
    await client.unasked("send_message")
    for link in ("https://example.com/a", "//example.com", "account", "/a\\b"):
        assert not messages.platform_path(link), link
    client.script(
        calls(call("send_message", to="me", body="x" * 1001)),
        calls(call("send_message", "call-2", to="me", body="x", links=["https://example.com"])),
        "No.",
    )
    await client.say("Send", page=PAGE)
    assert (await stored(client))[0] == []

    monkeypatch.setattr(config, "ASSISTANT_MESSAGES_PER_DAY", 1)
    client.script(
        calls(call("send_message", to="me", body="one")),
        calls(call("send_message", "call-2", to="me", body="two")),
        "Done.",
    )
    await client.say("Send two", page=PAGE)
    assert [r.f_body for r in (await stored(client))[0]] == ["one"]


@assistant_test
async def test_only_sender_and_recipients_read_a_message(client, monkeypatch):
    people(monkeypatch)
    message, _ = await messages.send(Account("user-1", "user"), ["other"], "Hi", [])
    path = f"/messages/{message['message_id']}"
    assert (await client.get("/messages", box="sent"))["total"] == 1
    assert (await client.get("/messages"))["total"] == 0
    inbox = await client.get("/messages", headers=OTHER)
    assert inbox["entries"][0]["read_at"] is None
    assert inbox["entries"][0]["sender"] == {"id": "user-1", "name": "Name of user-1"}
    assert (await client.get(path, headers=OTHER))["read_at"]

    await messages.send(Account("user-1", "user"), ["user-1"], "Note", [])
    own = (await client.get("/messages"))["entries"][0]["message_id"]
    await client.get(f"/messages/{own}", expect=404, headers=OTHER)


@assistant_test
async def test_history_merges_what_was_done_and_pages_through_it(client, monkeypatch):
    people(monkeypatch)
    client.script(calls(call("remember", content="Answers go in a table")), "Saved.")
    paused = await client.say("Remember it", page=PAGE)
    client.script("Done.")
    await client.resume(
        paused.run_id, approval_id=paused["interrupt"]["approval_id"], decisions={"call-1": {"type": "approve"}}
    )
    account = Account("user-1", "user")
    await messages.send(account, ["other"], "Report is ready", [])
    async with client.factory() as session:
        for index in range(2):
            session.add(store.new_row(
                account, type=registry.SUBAGENT_TASK, title=f"Check {index}", status="succeeded",
                origin="assistant", f_create_time=5,
            ))
        await session.commit()
    await schedules.create(account, schedules.NewSchedule(
        title="Build", kind="reminder", text="Look", cron="0 9 * * *", timezone="UTC"
    ), None)

    seen, cursor = [], None
    while True:
        page = await client.get("/history", limit=2, **({"cursor": cursor} if cursor else {}))
        seen += [(e["kind"], e["id"]) for e in page["entries"]]
        if not (cursor := page["next_cursor"]):
            break
    assert len(seen) == len(set(seen)) == page["total"] == 6
    assert [kind for kind, _ in seen][-2:] == ["task", "task"]
    assert (await client.get("/history", q="table"))["entries"][0]["outcome"] == "done"
    assert (await client.get("/history", q="report"))["entries"][0]["kind"] == "message"
    (made,) = (await client.get("/history", kind="schedule"))["entries"]
    assert (made["title"], made["outcome"], made["link"]) == (
        "Build", "created", f"/account/assistant?schedule={made['id']}"
    )
    assert (await client.get("/history", to="2000-01-01"))["total"] == 2
    assert (await client.get("/history", headers=OTHER))["total"] == 1  # The message it received.

    client.script(calls(call("search_history", kind="message")), "There.")
    await client.say("What did I send?", page=PAGE)
    found = json.loads(last_results(client)["call-1"].content)
    [read] = found["entries"]
    assert (found["total"], read["text"], read["from"], read["to"]) == (1, "Report is ready", "the user", ["Name of other"])

    # A schedule is there when it was made and when it ended.
    await client.http.post(f"{ROOT}/schedules/{made['id']}/pause", headers=AUTH)
    both = (await client.get("/history", kind="schedule"))["entries"]
    assert sorted(one["outcome"] for one in both) == ["created", "paused"]


@assistant_test
async def test_a_channel_that_reaches_nobody_is_said(client, monkeypatch):
    settings = {"entries": [
        {"channel": "email", "mode": "all", "reason": None}, {"channel": "feishu", "mode": "off", "reason": None},
    ]}

    async def answer(_, method, url, **__):
        assert (method, url) == ("GET", "http://notify/api/notify/v1/settings/channels")
        return settings

    monkeypatch.setattr(registry.TaskContext, "call", answer)
    account = Account("user-1", "user")
    assert "email: " in await notify.off_channels(account, ["email"])  # No bkn-notify, no channel.
    monkeypatch.setattr(config, "BKN_NOTIFY_URL", "http://notify")
    assert await notify.off_channels(account, ["email"]) is None and await notify.off_channels(account, []) is None
    told = await notify.off_channels(account, ["email", "feishu"])
    assert "feishu: the user has it turned off" in told and "email: " not in told


@assistant_test
async def test_an_answer_of_ones_own_is_marked_wrong_once(client, monkeypatch):
    client.script("42.")
    events = await client.say("How many?", page=PAGE)

    async def mark(comment, headers=AUTH, rating="wrong"):
        return await client.http.post(
            f"{ROOT}/feedback", json={"run_id": events.run_id, "rating": rating, "comment": comment}, headers=headers
        )

    assert (await mark("x", OTHER)).status_code == 404
    # The page only said which network it was: whoever may not view it marks for themselves.
    status = [403]

    async def allowed(account, kn_id):
        if status:
            raise HTTPException(status[0])

    monkeypatch.setattr(assistant_messages, "authorize_execution", allowed)
    hidden = (await mark("wrong count")).json()
    assert hidden["kn_id"] == ""
    await client.http.delete(f"{ROOT}/feedback/{hidden['feedback_id']}", headers=AUTH)
    status[0] = 503
    assert (await mark("wrong count")).status_code == 503
    status.clear()
    first, second = (await mark("wrong count")).json(), (await mark("off by one")).json()
    assert second["feedback_id"] == first["feedback_id"]
    assert (second["kn_id"], second["comment"]) == ("network-1", "off by one")
    # Opened again, the conversation still shows the mark, whichever it is by now.
    assert (await mark("", rating="right")).json()["feedback_id"] == first["feedback_id"]
    kept = (await client.get(f"/threads/{events['meta']['thread_id']}"))["runs"][events.run_id]["feedback"]
    assert kept == {"feedback_id": first["feedback_id"], "rating": "right"}
    path = f"{ROOT}/feedback/{first['feedback_id']}"
    assert (await client.http.delete(path, headers=OTHER)).status_code == 404
    assert (await client.http.delete(path, headers=AUTH)).status_code == 204
    async with client.factory() as session:
        assert (await session.execute(select(FeedbackRow))).first() is None


@assistant_test
async def test_a_wrong_answer_counts_for_the_network_it_was_taken_from(client, monkeypatch):
    async def answer(*_, **__):
        return {"entries": [{"n": 1}], "limited": False}

    monkeypatch.setattr(registry.TaskContext, "call", answer)
    client.script(
        calls(call("query_network", "a", cypher="MATCH (n) RETURN n")),
        calls(call("query_network", "b", cypher="MATCH (n) RETURN n", kn_id="network-2")), "One.",
    )
    events = await client.say("How many over there?", page=PAGE)
    marked = await client.http.post(f"{ROOT}/feedback", json={"run_id": events.run_id, "rating": "wrong", "comment": "no"}, headers=AUTH)
    assert marked.json()["kn_id"] == "network-2", marked.text
