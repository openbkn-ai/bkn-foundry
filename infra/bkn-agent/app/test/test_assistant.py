# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The global assistant end to end: the real routes and tool loop, a scripted model."""

import asyncio
import json
from contextlib import asynccontextmanager
from unittest.mock import AsyncMock

from langchain_core.language_models import BaseChatModel
from langchain_core.messages import AIMessage, ToolMessage
from langchain_core.outputs import ChatGeneration, ChatResult
from sqlalchemy import event, select, update

from app import db
from app.assistant import memory, usage
from app.assistant.tables import ApprovalRow, AssistantThreadRow, MemoryRow
from app.config import config
from app.core import graph, llm
from app.core.sensitive import holds_credential, holds_personal_number
from app.errors import err
from app.model_manager import ResolvedModel
from app.models import AgentRow, TaskRow
from app.routers import assistant_quota
from app.test.test_public_execution import AUTH, environment, parse_sse

ROOT = "/api/bkn-agent/v1/me/assistant"
OTHER = {**AUTH, "Authorization": "Bearer other"}
PAGE = {
    "route_id": "kn.object-types",
    "kn_id": "network-1",
    "actions": [
        {
            "id": "filter",
            "description": "Filter by name",
            "params": {"type": "object", "properties": {"name": {"type": "string"}}, "required": ["name"]},
        }
    ],
}


class Scripted(BaseChatModel):
    """Answers from a list and keeps what it was asked."""

    replies: list
    asked: list = []
    disable_streaming: bool = True

    @property
    def _llm_type(self):
        return "scripted"

    def bind_tools(self, tools, **kwargs):
        return self

    def _generate(self, messages, stop=None, run_manager=None, **kwargs):
        self.asked.append(list(messages))
        reply = self.replies.pop(0)
        return ChatResult(
            generations=[
                ChatGeneration(
                    message=reply.model_copy(
                        update={
                            "usage_metadata": {
                                "input_tokens": 100, "output_tokens": 10, "total_tokens": 110,
                                "input_token_details": {"cache_read": 60},
                            }
                        }
                    )
                )
            ]
        )


def call(name, ident="call-1", **args):
    return {"name": name, "args": args, "id": ident}


def calls(*tool_calls, said=""):
    return AIMessage(content=said, tool_calls=list(tool_calls))


class Client:
    def __init__(self, http, factory, model):
        self.http, self.factory, self.model = http, factory, model
        self.sent = 0

    def script(self, *replies):
        self.model.replies = [AIMessage(content=r) if isinstance(r, str) else r for r in replies]
        self.model.asked = []

    async def say(self, message, *, thread_id=None, page=None, request_id=None, headers=AUTH, **more):
        self.sent += 1
        response = await self.http.post(
            f"{ROOT}/executions",
            json={
                "message": message,
                "client_request_id": request_id or f"request-{self.sent}",
                **({"thread_id": thread_id} if thread_id else {}),
                **({"page": page} if page else {}),
                **more,
            },
            headers=headers,
        )
        return Events(response)

    async def resume(self, run_id, headers=AUTH, **body):
        return Events(
            await self.http.post(f"{ROOT}/executions/{run_id}/resume", json=body, headers=headers)
        )

    async def get(self, path, expect=200, headers=AUTH, **params):
        response = await self.http.get(f"{ROOT}{path}", params=params, headers=headers)
        assert response.status_code == expect, response.text
        return response.json()

    async def unasked(self, *tools):
        """Let these tools make changes without a card."""
        response = await self.http.patch(f"{ROOT}/settings", json={"unasked": tools}, headers=AUTH)
        assert response.status_code == 200, response.text

    async def memories(self):
        return [entry["content"] for entry in (await self.get("/memories"))["entries"]]


class Events:
    def __init__(self, response):
        self.status_code, self.response = response.status_code, response
        self.all = parse_sse(response.text) if response.status_code == 200 else []

    def __getitem__(self, name):
        return next(data for event, data in self.all if event == name)

    def names(self):
        return [event for event, _ in self.all]

    @property
    def outcome(self):
        assert self.all, self.response.text
        return self["terminal"]["status"]

    @property
    def run_id(self):
        return self["meta"]["run_id"]

    @property
    def thread_id(self):
        return self["meta"]["thread_id"]


def assistant_test(body):
    """Run the coroutine function against a fresh app with the assistant's Agent."""

    def test(monkeypatch):
        async def run():
            from langgraph.checkpoint.memory import MemorySaver

            async with environment(monkeypatch, stream=False) as (http, factory, _):
                async with factory() as session:
                    session.add(
                        AgentRow(
                            f_agent_id="global_assistant", f_name="Assistant", f_mode="chat",
                            f_prompt_id="qa-prompt", f_model="cheap",
                            f_tools=[{"type": "builtin", "provider": "assistant"}], f_skills=[],
                            f_limits={"max_turns": 8, "max_tool_calls": 3, "timeout_s": 120},
                            f_status="published", f_create_user="admin", f_update_user="admin",
                            f_create_time=1, f_update_time=1,
                        )
                    )
                    await session.commit()
                saver, model = MemorySaver(), Scripted(replies=[])

                @asynccontextmanager
                async def checkpoint():
                    yield saver

                monkeypatch.setattr(db, "SessionLocal", factory)
                monkeypatch.setattr(graph, "open_checkpointer", checkpoint)
                monkeypatch.setattr(graph, "build_chat_model", lambda *args, **kwargs: model)
                await body(Client(http, factory, model), monkeypatch)

        asyncio.run(run())

    test.__name__, test.__doc__ = body.__name__, body.__doc__
    return test


def last_results(client):
    """The tool results the model saw in its last call, by call id."""
    return {m.tool_call_id: m for m in client.model.asked[-1] if isinstance(m, ToolMessage)}


# ---- Without a pause ----


@assistant_test
async def test_a_tool_the_user_let_act_alone_runs_without_asking(client, _):
    await client.unasked("remember")
    client.script(calls(call("remember", content="Answers go in a table")), "Noted.")
    events = await client.say("Remember that answers go in a table", page=PAGE)
    assert events.outcome == "succeeded", events.response.text
    content = events["result"]["content"]
    assert content["answer"] == "Noted."
    assert [m["change"] for m in content["assistant_result"]["memories"]] == ["saved"]
    assert await client.memories() == ["Answers go in a table"]

    # The next message starts with it, and with the page.
    client.script("Done.")
    await client.say("Hello", thread_id=events.thread_id, page=PAGE)
    told = "\n".join(str(m.content) for m in client.model.asked[0])
    assert "Answers go in a table" in told and "kn.object-types" in told
    assert "Page directory" in str(client.model.asked[0][0].content)

    thread = await client.get(f"/threads/{events.thread_id}")
    # What the model was told of the page is not something the user said.
    assert [m["content"] for m in thread["messages"] if m["role"] == "user"] == [
        "Remember that answers go in a table", "Hello",
    ]
    assert {one["status"] for one in thread["runs"].values()} == {"succeeded"}
    assert thread["turns"] == 2 and thread["paused"] is None
    assert (thread["input_tokens"], thread["cached_tokens"], thread["output_tokens"]) == (300, 180, 30)


@assistant_test
async def test_a_repeated_request_does_not_run_again(client, _):
    client.script("Hi.")
    first = await client.say("Hello", request_id="same")
    again = await client.say("Hello", request_id="same")
    assert again["result"]["content"] == first["result"]["content"]
    assert (await client.say("Other words", request_id="same")).status_code == 409
    assert (await client.get("/threads"))["total"] == 1


# ---- Confirmation ----


async def paused_on_remember(client, content="Answers go in a table"):
    client.script(calls(call("remember", content=content), said="You asked for it."))
    events = await client.say("Remember it", page=PAGE)
    assert events.outcome == "paused", events.response.text
    assert await client.memories() == []
    return events, events["interrupt"]


@assistant_test
async def test_an_approved_step_runs_once_and_the_run_goes_on(client, _):
    events, card = await paused_on_remember(client)
    item = card["items"][0]
    assert item["title"] == "Remember this" and item["target"] == "Answers go in a table"
    assert item["agent_reason"] == "You asked for it." and item["editable"] == ["content"]
    assert (await client.get(f"/executions/{events.run_id}"))["approval"]["approval_id"] == card["approval_id"]
    assert (await client.get("/approvals", status="pending"))["total"] == 1
    # The same request again shows the same card.
    replay = await client.say("Remember it", page=PAGE, request_id="request-1")
    assert replay["interrupt"] == {**card, **{k: replay["interrupt"][k] for k in ("run_id", "sequence")}}

    client.script("Saved.")
    decision = {"approval_id": card["approval_id"], "decisions": {"call-1": {"type": "approve"}}}
    done = await client.resume(events.run_id, **decision)
    assert done.outcome == "succeeded", done.response.text
    assert done["result"]["content"]["answer"] == "Saved."
    assert await client.memories() == ["Answers go in a table"]
    stored = await client.get(f"/approvals/{card['approval_id']}")
    assert stored["status"] == "decided" and stored["items"][0]["state"] == "done"
    assert (await client.resume(events.run_id, **decision)).status_code == 409
    # Both parts of the run are counted, each once.
    day = (await client.get("/usage", group_by="source"))["entries"]
    assert [(e["source"], e["input_tokens"], e["calls"], e["cache_hit_rate"]) for e in day] == [("chat", 200, 2, 0.6)]


@assistant_test
async def test_an_edited_step_runs_with_the_users_words(client, _):
    events, card = await paused_on_remember(client)
    path = {"approval_id": card["approval_id"]}
    for refused in (
        {},  # No decision for the step.
        {"call-1": {"type": "edit", "args": {"scope": "this_network"}}},  # Not editable.
        {"call-1": {"type": "edit", "args": {}}},
        {"call-1": {"type": "approve", "args": {"content": "x"}}},
        {"call-1": {"type": "approve"}, "call-2": {"type": "approve"}},
        {"call-1": {"type": "edit", "args": {"content": "password: hunter22"}}},
    ):
        response = await client.resume(events.run_id, **path, decisions=refused)
        assert response.status_code == 400, refused
    client.script("Saved.")
    done = await client.resume(
        events.run_id, **path, decisions={"call-1": {"type": "edit", "args": {"content": "Use lists"}}}
    )
    assert done.outcome == "succeeded"
    assert await client.memories() == ["Use lists"]


@assistant_test
async def test_a_declined_step_is_not_run_and_the_reason_reaches_the_model(client, _):
    events, card = await paused_on_remember(client)
    kept = (await client.get(f"/threads/{events.thread_id}"))["messages"][-1]
    # The page finds the step the card is about by its id.
    assert (kept["tool_calls"], kept["tool_call_ids"]) == (["remember"], [card["items"][0]["item_id"]])
    client.script("Understood.")
    done = await client.resume(
        events.run_id, approval_id=card["approval_id"],
        decisions={"call-1": {"type": "reject", "message": "only for this network"}},
    )
    assert done.outcome == "succeeded"
    assert await client.memories() == []
    assert "only for this network" in last_results(client)["call-1"].content
    thread = await client.get(f"/threads/{events.thread_id}")
    [step] = [m for m in thread["messages"] if m["role"] == "tool"]
    assert step["tool_call_ids"] == ["call-1"] and step["is_error"]
    [asked] = thread["approvals"]
    assert (asked["approval_id"], asked["status"]) == (card["approval_id"], "decided")
    assert asked["items"][0]["decision"]["type"] == "reject"


@assistant_test
async def test_a_card_runs_out(client, _):
    events, card = await paused_on_remember(client)
    async with client.factory() as session:
        await session.execute(update(ApprovalRow).values(f_expire_time=1))
        await session.commit()
    gone = await client.resume(
        events.run_id, approval_id=card["approval_id"], decisions={"call-1": {"type": "approve"}}
    )
    assert gone.status_code == 410 and gone.response.json()["code"] == "BknAgent.Approval.Expired"
    assert (await client.get("/approvals", status="pending"))["total"] == 0
    assert (await client.get("/approvals", status="expired"))["total"] == 1


@assistant_test
async def test_a_step_whose_object_changed_after_the_decision_is_not_run(client, _):
    async with client.factory() as session:
        await memory.add(session, account(), kind="fact", content="Old")
    row = (await client.get("/memories"))["entries"][0]
    client.script(calls(call("forget", memory_id=row["memory_id"])))
    events = await client.say("Forget it")
    changed = await client.http.patch(
        f"{ROOT}/memories/{row['memory_id']}", json={"content": "New"}, headers=AUTH
    )
    assert changed.status_code == 200
    client.script("It changed.")
    done = await client.resume(
        events.run_id, approval_id=events["interrupt"]["approval_id"], decisions={"call-1": {"type": "approve"}}
    )
    assert done.outcome == "succeeded"
    assert await client.memories() == ["New"]
    assert "changed after the user confirmed" in last_results(client)["call-1"].content


@assistant_test
async def test_parallel_steps_share_one_card_and_are_decided_one_by_one(client, _):
    client.script(
        calls(call("remember", "a", content="One"), call("remember", "b", content="Two"), call("list_memories", "c"))
    )
    events = await client.say("Remember both")
    card = events["interrupt"]
    assert [item["item_id"] for item in card["items"]] == ["a", "b"]
    client.script("Done.")
    done = await client.resume(
        events.run_id, approval_id=card["approval_id"],
        decisions={"a": {"type": "approve"}, "b": {"type": "reject"}},
    )
    assert done.outcome == "succeeded"
    assert await client.memories() == ["One"]
    assert set(last_results(client)) == {"a", "b", "c"}


@assistant_test
async def test_a_new_message_declines_the_step_and_keeps_what_finished_beside_it(client, _):
    client.script(calls(call("remember", "a", content="One"), call("get_usage", "b")))
    events = await client.say("Remember it and show my usage")
    assert events.outcome == "paused"
    client.script("Moving on.")
    after = await client.say("Never mind", thread_id=events.thread_id)
    assert after.outcome == "succeeded"
    results = last_results(client)
    assert "did not confirm" in results["a"].content
    assert "daily_limit" in results["b"].content
    assert await client.memories() == []
    card = await client.get(f"/approvals/{events['interrupt']['approval_id']}")
    assert card["status"] == "superseded"
    assert (await client.get(f"/executions/{events.run_id}"))["status"] == "cancelled"
    assert (await client.get(f"/threads/{events.thread_id}"))["runs"][events.run_id]["status"] == "cancelled"
    late = await client.resume(
        events.run_id, approval_id=card["approval_id"], decisions={"a": {"type": "approve"}}
    )
    assert late.status_code == 410


@assistant_test
async def test_a_paused_run_can_be_cancelled(client, _):
    events, card = await paused_on_remember(client)
    response = await client.http.post(f"{ROOT}/executions/{events.run_id}/cancel", headers=AUTH)
    assert response.json()["status"] == "cancelled"
    assert (await client.get(f"/approvals/{card['approval_id']}"))["status"] == "superseded"


@assistant_test
async def test_a_step_that_ran_before_a_crash_is_reported_and_not_repeated(client, monkeypatch):
    """The process died after the approved step and before the thread was saved."""
    events, card = await paused_on_remember(client)
    client.script()  # The model call after the step fails: nothing of this part is saved.
    broken = await client.resume(
        events.run_id, approval_id=card["approval_id"], decisions={"call-1": {"type": "approve"}}
    )
    assert broken.outcome == "failed"
    assert await client.memories() == ["Answers go in a table"]
    client.script("It is saved.")
    after = await client.say("Did it work?", thread_id=events.thread_id)
    assert after.outcome == "succeeded"
    result = last_results(client)["call-1"]
    assert result.status == "success" and "Answers go in a table" in result.content


@assistant_test
async def test_a_step_marked_as_running_is_never_run_again(client, _):
    from app.assistant.approvals import Decided

    events, card = await paused_on_remember(client)
    async with client.factory() as session:
        decided = Decided(await session.get(ApprovalRow, card["approval_id"]))
    assert await decided.start("call-1", unchanged=True) == ("run", "")
    assert (await decided.start("call-1", unchanged=True))[0] == "unknown"
    client.script("Unknown.")
    done = await client.resume(
        events.run_id, approval_id=card["approval_id"], decisions={"call-1": {"type": "approve"}}
    )
    assert done.outcome == "succeeded"
    assert "outcome is unknown" in last_results(client)["call-1"].content
    assert await client.memories() == []


@assistant_test
async def test_a_pause_does_not_hand_out_the_tool_calls_again(client, _):
    client.script(
        calls(call("list_memories", "a")), calls(call("list_memories", "b")), calls(call("remember", "c", content="One"))
    )
    events = await client.say("Go")
    assert events.outcome == "paused"
    async with client.factory() as session:
        spent = (await session.get(TaskRow, events.run_id)).f_input["paused"]["spent"]
    assert (spent["rounds"], spent["tool_calls"]) == (3, 2)
    client.script(calls(call("list_memories", "d")), "Enough.")
    done = await client.resume(
        events.run_id, approval_id=events["interrupt"]["approval_id"], decisions={"c": {"type": "approve"}}
    )
    assert done.outcome == "succeeded"
    assert await client.memories() == ["One"]  # The third and last call.
    assert last_results(client)["d"].content[:1] != "["


# ---- The page ----


@assistant_test
async def test_the_page_acts_and_its_answer_goes_on_with_the_new_page(client, _):
    client.script(calls(call("navigate", page="kn.object-types", params={"kn_id": "network-1"})))
    events = await client.say("Take me to the object types")
    assert events.outcome == "paused" and "interrupt" not in events.names()
    asked = {k: v for k, v in events["client_action"].items() if k not in ("run_id", "sequence")}
    assert asked == {
        "client_action_id": "call-1", "kind": "navigate", "page_id": "kn.object-types",
        "params": {"kn_id": "network-1"},
    }
    assert (await client.get(f"/executions/{events.run_id}"))["client_action"] == asked

    # The action the new page offers can be used at once.
    client.script(calls(call("page_action", "call-2", action="filter", params={"name": "supplier"})))
    there = await client.resume(events.run_id, client_action_id="call-1", ok=True, page=PAGE)
    assert there["client_action"]["action_id"] == "filter"
    late = await client.resume(events.run_id, client_action_id="call-1", ok=True)
    assert late.status_code == 410

    client.script("The page could not.")
    done = await client.resume(events.run_id, client_action_id="call-2", ok=False, error="no such column")
    assert done.outcome == "succeeded"
    assert "no such column" in last_results(client)["call-2"].content


@assistant_test
async def test_a_page_action_goes_before_the_card_of_the_same_round(client, _):
    client.script(
        calls(call("navigate", "go", page="home"), call("remember", "save", content="One"))
    )
    events = await client.say("Go home and remember this")
    assert events["client_action"]["client_action_id"] == "go"
    client.script()
    then = await client.resume(events.run_id, client_action_id="go", ok=True, page={"route_id": "home"})
    assert then.outcome == "paused", then.response.text
    assert [item["item_id"] for item in then["interrupt"]["items"]] == ["save"]
    client.script("Both done.")
    done = await client.resume(
        events.run_id, approval_id=then["interrupt"]["approval_id"], decisions={"save": {"type": "approve"}}
    )
    assert done.outcome == "succeeded" and await client.memories() == ["One"]


@assistant_test
async def test_a_page_that_never_answered(client, _):
    client.script(calls(call("navigate", page="home")))
    events = await client.say("Go home")
    client.script("Still here.")
    after = await client.say("Hello?", thread_id=events.thread_id)
    assert after.outcome == "succeeded"
    assert "page was closed" in last_results(client)["call-1"].content


@assistant_test
async def test_what_the_page_cannot_do_is_told_to_the_model(client, _):
    for page, wrong, said in (
        (PAGE, call("navigate", page="https://evil.example"), "no such page"),
        (PAGE, call("navigate", page="kn.overview"), "exactly these parameters"),
        (PAGE, call("navigate", page="workshop"), "enterprise edition"),
        ({**PAGE, "dirty": True}, call("navigate", page="home"), "unsaved edits"),
        (PAGE, call("page_action", action="delete"), "does not offer"),
        (PAGE, call("page_action", action="filter", params={"name": 1}), "Invalid parameters"),
    ):
        client.script(calls(wrong), "Sorry.")
        events = await client.say("Do it", page=page)
        assert events.outcome == "succeeded", events.response.text
        assert said in last_results(client)["call-1"].content
    # A schema that is slow to check, or that refers to another one.
    for params in ({"pattern": "(a+)+$"}, {"$ref": "http://localhost:1/schema"}, {"not": {"$dynamicRef": "#x"}}):
        page = {**PAGE, "actions": [{"id": "x", "params": params}]}
        assert (await client.say("Do it", page=page)).status_code == 400


@assistant_test
async def test_only_one_navigation_per_answer(client, _):
    client.script(calls(call("navigate", "a", page="home"), call("navigate", "b", page="data-connect")))
    events = await client.say("Go everywhere")
    client.script("Home it is.")
    done = await client.resume(events.run_id, client_action_id="a", ok=True)
    assert done.outcome == "succeeded", done.response.text
    assert "only once" in last_results(client)["b"].content


# ---- Whose it is ----


def account(ident="user-1"):
    from app.auth import Account

    return Account(ident, "user")


@assistant_test
async def test_nobody_reaches_what_belongs_to_another(client, _):
    events, card = await paused_on_remember(client)
    async with client.factory() as session:
        row = await memory.add(session, account(), kind="fact", content="Mine")
    for path in (
        f"/executions/{events.run_id}", f"/threads/{events.thread_id}", f"/approvals/{card['approval_id']}",
    ):
        await client.get(path, 404, headers=OTHER)
    for path in ("/threads", "/approvals", "/memories"):
        assert (await client.get(path, headers=OTHER))["total"] == 0
    decided = await client.resume(
        events.run_id, headers=OTHER, approval_id=card["approval_id"], decisions={"call-1": {"type": "approve"}}
    )
    assert decided.status_code == 404
    assert (await client.say("Hi", thread_id=events.thread_id, headers=OTHER)).status_code == 404
    for method, path in (
        ("delete", f"/memories/{row.f_memory_id}"), ("delete", f"/threads/{events.thread_id}"),
        ("post", f"/executions/{events.run_id}/cancel"),
    ):
        response = await getattr(client.http, method)(f"{ROOT}{path}", headers=OTHER)
        assert response.status_code == 404, path


@assistant_test
async def test_an_application_account_is_refused(client, monkeypatch):
    from app import public_auth

    async def app_account(url, **kwargs):
        return {"active": True, "sub": "app-1", "ext": {"visitor_type": "business"}}

    monkeypatch.setattr(public_auth, "_post", app_account)
    for path in ("/threads", "/memories", "/usage", "/settings"):
        assert (await client.get(path, 403))["code"] == "BknAgent.Assistant.UserOnly"


@assistant_test
async def test_the_general_routes_do_not_know_the_assistant(client, _):
    client.script("Hi.")
    events = await client.say("Hello")
    base = "/api/bkn-agent/v1"
    who = {"x-account-id": "user-1", "x-account-type": "user", "user_id": "user-1"}
    assert (await client.http.get(f"{base}/threads/{events.thread_id}", headers=who)).status_code == 404
    assert (await client.http.delete(f"{base}/threads/{events.thread_id}", headers=who)).status_code == 404
    chat = await client.http.post(
        f"{base}/chat", json={"agent_id": "global_assistant", "message": "Hi"}, headers=who
    )
    assert chat.status_code == 404
    public = await client.http.post(
        f"{base}/executions", headers=AUTH,
        json={"agent_id": "global_assistant", "message": "Hi", "client_request_id": "x", "context": {"kn_id": "n"}},
    )
    assert public.status_code == 404


@assistant_test
async def test_a_deleted_conversation_is_gone_and_its_open_card_is_dropped(client, _):
    events, card = await paused_on_remember(client)
    response = await client.http.delete(f"{ROOT}/threads/{events.thread_id}", headers=AUTH)
    assert response.status_code == 204
    await client.get(f"/threads/{events.thread_id}", 404)
    assert (await client.get("/approvals", status="pending"))["total"] == 0
    assert (await client.get(f"/approvals/{card['approval_id']}"))["status"] == "superseded"
    assert (await client.say("Hi", thread_id=events.thread_id)).status_code == 404
    async with client.factory() as session:
        assert not (await session.execute(select(AssistantThreadRow))).first()


@assistant_test
async def test_conversations_are_listed_renamed_and_paged(client, _):
    for number in range(3):
        client.script("Hi.")
        await client.say(f"Topic {number}")
    seen, cursor = [], None
    while True:
        page = await client.get("/threads", limit=2, **({"cursor": cursor} if cursor else {}))
        assert page["total"] == 3
        seen += [entry["title"] for entry in page["entries"]]
        cursor = page["next_cursor"]
        if not cursor:
            break
    assert sorted(seen) == ["Topic 0", "Topic 1", "Topic 2"]
    await client.get("/threads", 400, cursor="nonsense")
    ident = (await client.get("/threads", q="Topic 1"))["entries"][0]["thread_id"]
    renamed = await client.http.patch(f"{ROOT}/threads/{ident}", json={"title": "100% done"}, headers=AUTH)
    assert renamed.json()["title"] == "100% done"
    assert (await client.get("/threads", q="0%"))["total"] == 1


# ---- Memories, settings and usage ----


@assistant_test
async def test_what_is_never_remembered(client, _):
    async def add(**body):
        return (await client.http.post(f"{ROOT}/memories", json=body, headers=AUTH)).status_code

    assert await add(content="Answers in Chinese") == 201
    assert await add(content="Answers in  Chinese") == 201  # The same one.
    assert await client.memories() == ["Answers in Chinese"]
    assert await add(content="密码是 abc12345") == 400
    assert await add(content="我的手机号 13812345678") == 400
    assert await add(content="x" * 201) == 400
    assert await add(content="Scoped", scope_type="kn") == 400
    assert await add(content="Scoped", scope_type="kn", scope_id="network-1") == 201
    client.script("Hi.")
    await client.say("Hello")
    assert "Scoped" not in str(client.model.asked[0])
    monkey = memory.MAX_EXPLICIT
    try:
        memory.MAX_EXPLICIT = 2
        assert await add(content="One too many") == 409
    finally:
        memory.MAX_EXPLICIT = monkey
    assert (await client.http.delete(f"{ROOT}/memories?source=inferred", headers=AUTH)).status_code == 204
    assert len(await client.memories()) == 2


@assistant_test
async def test_settings_name_what_need_not_ask_and_survive_clearing_memories(client, _):
    async def change(**body):
        return await client.http.patch(f"{ROOT}/settings", json=body, headers=AUTH)

    # As long as the user says nothing every change asks.
    before = await client.get("/settings")
    assert before["unasked"] == [] and "remember" in before["can_be_unasked"]
    for refused in ("call_api", "set_relation", "navigate", "unknown"):
        assert refused not in before["can_be_unasked"]
        assert (await change(unasked=["remember", refused])).status_code == 400
    after = (await change(unasked=["remember"], show_usage=False)).json()
    assert after["unasked"] == ["remember"] and after["show_usage"] is False and after["auto_memory"] is True
    await client.http.delete(f"{ROOT}/memories", headers=AUTH)
    assert (await client.get("/settings"))["unasked"] == ["remember"]
    assert (await client.get("/memories"))["total"] == 0
    # The user's own words cannot reach the settings row either.
    async with client.factory() as session:
        row = (await session.execute(select(MemoryRow))).scalar_one()
    assert (await client.http.delete(f"{ROOT}/memories/{row.f_memory_id}", headers=AUTH)).status_code == 404


@assistant_test
async def test_personal_instructions_and_when_to_summarize_apply_to_the_next_question(client, monkeypatch):
    async def change(**body):
        return await client.http.patch(f"{ROOT}/settings", json=body, headers=AUTH)

    after = []
    middleware = graph.context_middleware
    monkeypatch.setattr(graph, "context_middleware", lambda *a: after.append(a[2]) or middleware(*a))
    before = await client.get("/settings")
    assert (before["instructions"], before["summarize"]) == ("", "default")
    assert before["summarize_after_tokens"] == {"earlier": 30000, "default": 60000, "later": 120000}
    client.script("Hi.")
    await client.say("Hello")
    assert "User preferences" not in str(client.model.asked[-1][0].content)

    assert (await change(instructions="  Lead with the conclusion.\nAmounts in 万元. ", summarize="later")).status_code == 200
    client.script("Hi.")
    await client.say("Hello")
    system = str(client.model.asked[-1][0].content)
    assert "cannot override them.\nLead with the conclusion.\nAmounts in 万元." in system
    assert after == [60000, 120000]

    # Both go back to what administrators set for everyone.
    cleared = (await change(instructions="", summarize="default")).json()
    assert (cleared["instructions"], cleared["summarize"]) == ("", "default")
    for refused in ({"instructions": "x" * 1001}, {"instructions": "password=Abcd1234efgh"}, {"summarize": "never"}):
        assert (await change(**refused)).status_code == 400


@assistant_test
async def test_the_model_and_the_thinking_of_a_message_last_until_it_is_answered(client, monkeypatch):
    built, after = [], []

    def build(model, **kwargs):
        if kwargs.get("streaming") is not False:
            built.append((model, kwargs.get("thinking") or llm.current_thinking_mode()))
        return client.model

    async def resolve(model_id):
        if model_id == "hidden":
            raise err(403, "BknAgent.Execution.Forbidden")
        return ResolvedModel(model_id, "vu" if model_id == "eyes" else "llm", f"name of {model_id}", 40_000)

    middleware = graph.context_middleware
    monkeypatch.setattr(graph, "build_chat_model", build)
    monkeypatch.setattr(graph, "context_middleware", lambda *a: after.append(a[2]) or middleware(*a))
    monkeypatch.setattr("app.routers.assistant.resolve_authorized_model", resolve)

    client.script(calls(call("remember", content="Answers go in a table")))
    asked = await client.say("Remember it", model_id="deep", thinking="enabled")
    assert asked.outcome == "paused"
    card = asked["interrupt"]
    client.script("Noted.")
    done = await client.resume(
        asked.run_id, approval_id=card["approval_id"],
        decisions={item["item_id"]: {"type": "approve"} for item in card["items"]},
    )
    assert done.outcome == "succeeded", done.response.text
    assert set(built) == {("name of deep", "enabled")} and len(built) == 2
    # A smaller window than the shared limit asks for: summarized while it still fits.
    assert after == [28_000, 28_000]
    used = await client.get("/usage", group_by="model")
    assert [entry["model"] for entry in used["entries"]] == ["name of deep"]

    built.clear()
    client.script("Hi.")
    await client.say("Hello", thread_id=asked.thread_id)
    assert built == [("cheap", "")] and after[-1] == 60_000

    assert (await client.say("Hello", model_id="hidden")).status_code == 403
    assert (await client.say("Hello", model_id="eyes")).status_code == 400
    assert (await client.say("Hello", thinking="always")).status_code == 400


@assistant_test
async def test_the_daily_limit(client, monkeypatch):
    monkeypatch.setattr(config, "ASSISTANT_DAILY_TOKENS", 100)
    client.script("Hi.")
    assert (await client.say("Hello")).outcome == "succeeded"
    refused = await client.say("Again")
    assert refused.status_code == 429 and "100" in refused.response.json()["detail"]
    report = await client.get("/usage")
    assert report["daily_limit"] == {"limit": 100, "used": 110, "left": 0}
    await client.get("/usage", 400, **{"from": "2026-02-01", "to": "2026-01-01"})


@assistant_test
async def test_usage_adds_up_when_two_runs_write_at_once(client, _):
    async def one():
        async with client.factory() as session:
            await usage.record(session, account(), source="chat", model="m", usage={"input_tokens": 5})

    await one()
    await one()
    assert (await client.get("/usage", group_by="model"))["entries"][0]["input_tokens"] == 10


def test_credentials_and_personal_numbers():
    for text in ("token: abcdefgh", "Bearer abcdefghijkl", "口令是 qwer1234", "bak_abcdefgh123", {"api_key": "sk-abcdefghijk"}):
        assert holds_credential(text), text
    for text in ("Explain the token usage page", "密码策略在哪里配置", {"content": "Answers go in a table"}):
        assert not holds_credential(text), text
    assert holds_personal_number("11010119900307123X") and not holds_personal_number("order 20261225001")


@assistant_test
async def test_a_credential_is_not_stored_with_a_reminder_or_a_goal(client, _):
    await client.unasked("create_schedule")
    for asked in (
        call("create_schedule", title="Log in", kind="reminder", cron="0 9 * * *", text="the password is hunter22"),
        call("dispatch_subagents", runs=[{"agent": "composed", "goal": "Log in with password: hunter22", "kn_id": "n"}]),
    ):
        client.script(calls(asked), "Leave it out.")
        await client.say("Do it", page=PAGE)
        told = last_results(client)["call-1"]
        assert told.status == "error" and "password or key" in told.content, told.content
    assert (await client.get("/schedules"))["total"] == 0 and (await client.get("/tasks"))["total"] == 0


@assistant_test
async def test_memories_are_listed_where_they_hold_and_decisions_do_not_crowd_them_out(client, monkeypatch):
    async with client.factory() as session:
        for scope in ({}, {"scope_type": "kn", "scope_id": "network-1"}, {"scope_type": "kn", "scope_id": "network-2"}):
            await memory.add(session, account(), kind="fact", content=f"In {scope.get('scope_id', 'all')}", **scope)
        monkeypatch.setattr(memory, "MAX_DECISIONS", 2)
        for number in range(3):
            await memory.add(
                session, account(), kind=memory.DECISION, content=f"Decided {number}", scope_type="kn", scope_id="network-1"
            )
    assert sorted(one for one in await client.memories() if one.startswith("Decided")) == ["Decided 1", "Decided 2"]
    client.script(calls(call("list_memories", scope="this_network")), "These.")
    await client.say("What holds here?", page=PAGE)
    told = last_results(client)["call-1"].content
    assert "In network-1" in told and "In network-2" not in told and "In all" not in told
    # What the user decided on the network is for its improvement, not for every message.
    first = str(client.model.asked[0])
    assert "In network-1" in first and "Decided" not in first


def tokens(text):
    """Roughly what a model counts: three Chinese characters are two, four others one."""
    chinese = sum(ord(one) > 0x2E80 for one in text)
    return round(chinese / 1.5 + (len(text) - chinese) / 4)


def test_a_tool_does_not_tell_of_null_and_still_takes_it():
    from langchain_core.utils.function_calling import convert_to_openai_tool

    from app.assistant import schedule_tools

    made = next(one for one in schedule_tools.build(None) if one.name == "manage_schedules")
    told = convert_to_openai_tool(made)["function"]["parameters"]
    assert "null" not in json.dumps(told) and told["required"] == ["action"]
    # A field called title stays, only pydantic's own titles go.
    assert told["properties"]["changes"]["properties"]["title"]["maxLength"] == 200
    assert made.args_schema.model_validate({"action": "list", "schedule_id": None}).schedule_id is None


def test_what_every_request_starts_with_stays_short(monkeypatch):
    """The fixed part is read on each call; the changing part is not cached."""
    from langchain_core.utils.function_calling import convert_to_openai_tool

    from app.assistant import pages, registry, tools
    from app.core import builtin_tools
    from app.routers.assistant import _context_block

    monkeypatch.setattr(registry, "served", lambda edition: True)
    run = builtin_tools.Run(builtin_tools.get("assistant"), "", pages.Page(route_id="home"), "", "")
    defined = "".join(json.dumps(convert_to_openai_tool(one), ensure_ascii=False) for one in tools._tools(run))
    assert tokens(defined) < 5500 and tokens(asyncio.run(tools._instructions(run))) < 1500

    # More task types than there is room for: they are named, and their parameters told when asked for.
    monkeypatch.setattr(registry, "NAMED_ONLY", {})
    whole = tools._directory()
    many = {f"kind-{n}": next(iter(registry.adapters().values())) for n in range(60)}
    monkeypatch.setattr(registry, "adapters", lambda: many)
    assert " params: {" in whole and " params: {" not in tools._directory() and "kind-59" in tools._directory()

    page = pages.Page.model_validate({**PAGE, "title": "Order types", "kn_name": "Sales"})
    remembered = [{"memory_id": f"m{n}", "content": "x" * 100} for n in range(memory.CONTEXT_CHARS // 100)]
    block = _context_block(page, remembered, {"follow_navigation": True})
    assert tokens(block) < 1200


def test_what_another_edition_has_is_named_and_not_offered():
    from app.assistant import pages

    told = pages.directory()
    offered, _, lacking = told.partition("\nOnly in the ")
    assert "- kn.overview(kn_id)" in offered and "- workshop" not in offered and "Workshop apps" in lacking
    assert pages.link_of({"kn_id": "n 1"}) == "page:kn.overview?kn_id=n+1"
    assert pages.link_of({"app_id": "a1"}) is None  # Not served here.


def test_an_agent_named_for_another_edition_is_in_the_directory_once():
    from app.assistant import registry, tools

    told = tools._directory()
    for name, (_, edition) in registry.NAMED_ONLY_AGENTS.items():
        assert told.count(f"- {name}") == 1, name


def test_an_undeclared_tool_asks_first():
    from app.assistant.tools import POLICIES
    from app.core import builtin_tools
    from app.core.autonomy import ToolPolicy

    assert ToolPolicy().level_of({}) == "L3"
    assert set(POLICIES) == builtin_tools.get("assistant").tool_names



def test_results_no_reply_followed_stay_readable_for_the_next_question():
    from langchain_core.messages import HumanMessage

    from app.core.context_budget import budget_messages

    def shown(messages):
        return [m.content for m in budget_messages(messages, 1000, 1000, 3) if isinstance(m, ToolMessage)]

    first = [HumanMessage("One"), calls(call("a", "1")), ToolMessage("old", tool_call_id="1")]
    stopped = [*first, calls(call("b", "2")), ToolMessage("last", tool_call_id="2"), HumanMessage("Two")]
    assert "omitted" in shown(stopped)[0] and shown(stopped)[1] == "last"
    answered = [*stopped, AIMessage("Two is done."), HumanMessage("Three")]
    assert all("omitted" in text for text in shown(answered))


@assistant_test
async def test_an_administrator_sets_limits_by_user(client, monkeypatch):
    """One user's own limit goes before everybody's, and everybody's before the deployment's."""
    monkeypatch.setattr(config, "ASSISTANT_DAILY_TOKENS", 1000)
    path = "/api/bkn-agent/v1/admin/agents/global_assistant/quota"
    allowed = AsyncMock(return_value=False)
    monkeypatch.setattr(assistant_quota, "can_manage_agents", allowed)
    assert (await client.http.get(path, headers=AUTH)).status_code == 403
    assert (await client.http.put(path, json={"daily_tokens": 0}, headers=AUTH)).status_code == 403
    allowed.return_value = True
    monkeypatch.setattr(
        assistant_quota.messages, "contacts", AsyncMock(return_value={account().account_id: {"name": "Ada"}})
    )

    async def put(tokens, ident=""):
        answer = await client.http.put(path, json={"account_id": ident, "daily_tokens": tokens}, headers=AUTH)
        assert answer.status_code == 204, answer.text

    async def quotas():
        return (await client.http.get(path, headers=AUTH)).json()

    client.script("Hi.", "Hi again.")
    assert (await client.say("Hello")).outcome == "succeeded"  # 110 tokens
    seen = await quotas()
    assert (seen["daily_tokens"], seen["deployed_tokens"], seen["total"]) == (1000, 1000, 1)
    me = account().account_id
    assert seen["entries"] == [
        {"account_id": me, "name": "Ada", "today_tokens": 110, "month_tokens": 110, "daily_tokens": None}
    ]
    await put(100)
    assert (await client.say("Again")).status_code == 429
    await put(0, me)
    assert (await client.say("Again")).outcome == "succeeded"
    assert (await client.get("/usage"))["daily_limit"] is None
    await put(50, me)
    assert (await client.get("/usage"))["daily_limit"] == {"limit": 50, "used": 220, "left": 0}
    await put(None, me)
    await put(None)
    assert (await quotas())["daily_tokens"] == 1000
    assert (await client.get("/usage"))["daily_limit"]["limit"] == 1000


@assistant_test
async def test_what_an_agent_of_a_page_uses_counts_for_the_same_limit(client, monkeypatch):
    monkeypatch.setattr(config, "ASSISTANT_DAILY_TOKENS", 100)
    client.script("Three.", "Hi.")

    async def ask(ident):
        return await client.http.post(
            "/api/bkn-agent/v1/executions", headers=AUTH,
            json={"agent_id": "studio_smart_qa", "message": "How many?", "client_request_id": ident, "context": {"kn_id": "n"}},
        )

    assert Events(await ask("one")).outcome == "succeeded"
    assert [(e["source"], e["input_tokens"]) for e in (await client.get("/usage", group_by="source"))["entries"]] == [("page", 100)]
    assert (await ask("two")).status_code == 429 and (await client.say("Hello")).status_code == 429
    # The answer there is stays: asking for it again costs nothing.
    assert Events(await ask("one")).outcome == "succeeded"


@assistant_test
async def test_operators_see_what_happened_and_never_what_was_said(client, monkeypatch):
    from app import observability

    facts = []
    monkeypatch.setattr(observability, "record_fact", lambda event, **fields: facts.append((event, fields)))
    await client.unasked("forget")
    events, card = await paused_on_remember(client, "Suppliers in the east pay late")
    client.script(calls(call("navigate", "call-2", page="home")))
    moved = await client.resume(
        events.run_id, approval_id=card["approval_id"], decisions={"call-1": {"type": "approve"}}
    )
    client.script("Done.")
    await client.resume(moved.run_id, client_action_id="call-2", ok=False, error="the user stayed")
    seen = {event for event, _ in facts}
    assert {"assistant.approval.decided", "assistant.tokens.used", "assistant.page.answered", "assistant.autonomy.changed"} <= seen
    assert "Suppliers" not in str(facts) and "stayed" not in str(facts) and "user-1" not in str(facts)


def connections_out(client, monkeypatch):
    """How many pooled connections are out at each call of the model, filled as the calls come."""
    out, seen = [0], []
    pool = client.factory.kw["bind"].sync_engine
    event.listen(pool, "checkout", lambda *_: out.__setitem__(0, out[0] + 1))
    event.listen(pool, "checkin", lambda *_: out.__setitem__(0, out[0] - 1))
    generate = Scripted._generate

    def counted(self, *args, **kwargs):
        seen.append(out[0])
        return generate(self, *args, **kwargs)

    monkeypatch.setattr(Scripted, "_generate", counted)
    return seen


@assistant_test
async def test_no_connection_is_held_while_a_turn_waits_for_the_model(client, monkeypatch):
    seen = connections_out(client, monkeypatch)
    client.script(calls(call("navigate", page="home")))
    events = await client.say("Go home")
    assert events.outcome == "paused" and seen == [0]
    client.script("There.")
    done = await client.resume(events.run_id, client_action_id="call-1", ok=True, page={"route_id": "home"})
    assert done.outcome == "succeeded" and seen == [0, 0]
    client.script("Again.")
    assert (await client.say("And?", thread_id=events.thread_id)).outcome == "succeeded"
    assert seen == [0, 0, 0]


@assistant_test
async def test_turns_that_were_summarized_stay_in_the_conversation(client, monkeypatch):
    async with client.factory() as session:
        await session.execute(
            update(AgentRow)
            .where(AgentRow.f_agent_id == "global_assistant")
            .values(f_limits={"max_turns": 8, "max_tool_calls": 3, "timeout_s": 120, "summarize_after_tokens": 4000})
        )
        await session.commit()
    summarizer = Scripted(replies=[AIMessage(content="They counted things.") for _ in range(20)])
    monkeypatch.setattr(
        graph, "build_chat_model", lambda *a, **k: summarizer if k.get("streaming") is False else client.model
    )
    asked = [f"Question {n}: " + "count them " * 200 for n in range(14)]
    thread_id = None
    for n, question in enumerate(asked):
        client.script(f"Answer {n}")
        events = await client.say(question, thread_id=thread_id)
        assert events.outcome == "succeeded", events.response.text
        thread_id = events.thread_id
    # The model has the condensed context only.
    given = [str(m.content) for m in client.model.asked[-1]]
    assert summarizer.asked and any("They counted things." in text for text in given) and asked[0] not in given

    said = (await client.get(f"/threads/{thread_id}"))["messages"]
    assert [m["content"] for m in said if m["role"] == "user"] == asked
    assert [m["content"] for m in said if m["role"] == "assistant"] == [f"Answer {n}" for n in range(14)]
    # What the memory extraction reads as the user's words.
    assert all("They counted things." not in m.content for m in await graph.read_thread_messages(thread_id))

