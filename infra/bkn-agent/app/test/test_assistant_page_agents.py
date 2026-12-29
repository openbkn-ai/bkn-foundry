# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The assistants of a page: the request goes to the page, its answer ends the turn."""

from app.test.test_assistant import AUTH, ROOT, Events, assistant_test, call, calls, last_results

PAGE = {
    "route_id": "bkn-project.construction", "title": "Purchase network", "project_id": "project-1",
    "agents": [{"id": "project", "name": "Project", "description": "Changes the project."}],
}


async def handed_over(client, message="Merge the two suppliers", *, page=PAGE, agent=None, files=None, **args):
    body = {"message": message, "client_request_id": f"r-{client.sent}", "page": page}
    if agent:
        body["agent"] = agent
    if files:
        body["files"] = files
    client.sent += 1
    if not agent:
        client.script(calls(call("ask_agent", agent="project", request=message, **args)))
    return Events(await client.http.post(f"{ROOT}/executions", json=body, headers=AUTH))


@assistant_test
async def test_the_answer_of_the_page_is_the_answer_of_the_turn(client, _):
    events = await handed_over(client)
    assert events.outcome == "paused", events.response.text
    action = events["client_action"]
    assert {k: action[k] for k in ("kind", "agent_id", "request", "more_to_do")} == {
        "kind": "ask_agent", "agent_id": "project", "request": "Merge the two suppliers", "more_to_do": False,
    }
    asked = len(client.model.asked)
    done = await client.resume(
        events.run_id, client_action_id=action["client_action_id"], ok=True, answer="Merged; 3 relations moved.",
    )
    assert done.outcome == "succeeded", done.response.text
    assert done["result"]["content"]["answer"] == "Merged; 3 relations moved."
    # No model was asked to say it again.
    assert len(client.model.asked) == asked
    thread = await client.get(f"/threads/{events.thread_id}")
    assert [m["content"] for m in thread["messages"] if m["role"] == "assistant" and m["content"]] == [
        "Merged; 3 relations moved."
    ]
    # The next turn knows what was said.
    client.script("Three.")
    await client.say("How many relations?", thread_id=events.thread_id, page=PAGE)
    assert any(m.content == "Merged; 3 relations moved." for m in client.model.asked[0])


@assistant_test
async def test_with_more_to_do_the_model_goes_on(client, _):
    events = await handed_over(client, more_to_do=True)
    client.script("And the reminder is set.")
    done = await client.resume(
        events.run_id, client_action_id=events["client_action"]["client_action_id"], ok=True, answer="Merged.",
    )
    assert done["result"]["content"]["answer"].endswith("And the reminder is set.")
    assert "Merged." in last_results(client)["call-1"].content


@assistant_test
async def test_what_the_page_could_not_do_reaches_the_model(client, _):
    events = await handed_over(client)
    client.script("The project is locked.")
    done = await client.resume(
        events.run_id, client_action_id=events["client_action"]["client_action_id"], ok=False, error="It is locked by Li",
    )
    assert done["result"]["content"]["answer"] == "The project is locked."
    assert "locked by Li" in last_results(client)["call-1"].content


@assistant_test
async def test_only_the_assistants_of_the_page_on_screen_can_be_asked(client, _):
    client.script(calls(call("ask_agent", agent="workshop", request="Build an app")), "Not here.")
    events = await client.say("Build an app", page=PAGE)
    assert events.outcome == "succeeded"
    told = last_results(client)["call-1"].content
    assert "It has: project" in told


@assistant_test
async def test_after_a_navigation_the_new_page_has_its_assistants(client, _):
    client.script(calls(call("navigate", page="knowledge-network")))
    moved = await client.say("Merge the two suppliers", page={"route_id": "home"})
    client.script(calls(call("ask_agent", "call-2", agent="project", request="Merge")))
    asked = await client.resume(
        moved.run_id, client_action_id=moved["client_action"]["client_action_id"], ok=True, page=PAGE
    )
    assert asked.outcome == "paused" and asked["client_action"]["kind"] == "ask_agent", asked.response.text


@assistant_test
async def test_a_message_to_an_assistant_goes_there_without_a_model(client, _):
    client.script()
    events = await handed_over(client, "Is it ready?", agent="project")
    assert events.outcome == "paused", events.response.text
    assert events["client_action"]["request"] == "Is it ready?" and client.model.asked == []
    done = await client.resume(
        events.run_id, client_action_id=events["client_action"]["client_action_id"], ok=True, answer="Yes.",
    )
    assert done["result"]["content"]["answer"] == "Yes." and client.model.asked == []


@assistant_test
async def test_attached_files_are_read_but_not_shown_as_the_users_words(client, _):
    client.script("Two rules.")
    events = Events(await client.http.post(f"{ROOT}/executions", json={
        "message": "What is in it?", "client_request_id": "r", "page": PAGE,
        "files": [{"name": "rules.md", "text": "Orders over 5000 need approval."}, {"name": "scan.png", "text": ""}],
    }, headers=AUTH))
    assert events.outcome == "succeeded", events.response.text
    told = "\n".join(str(m.content) for m in client.model.asked[0])
    assert "Orders over 5000 need approval." in told and "scan.png" in told
    thread = await client.get(f"/threads/{events.thread_id}")
    [mine] = [m for m in thread["messages"] if m["role"] == "user"]
    assert (mine["content"], mine["files"]) == ("What is in it?", ["rules.md", "scan.png"])
    too_long = await client.http.post(f"{ROOT}/executions", json={
        "message": "x", "client_request_id": "long", "files": [{"name": "a", "text": "x" * 30001}],
    }, headers=AUTH)
    assert too_long.status_code in (400, 422)


@assistant_test
async def test_what_the_page_keeps_comes_back_with_the_conversation(client, _):
    events = await handed_over(client)
    call_id = events["client_action"]["client_action_id"]
    too_long = await client.resume(events.run_id, client_action_id=call_id, ok=True, record={"plan": "x" * 2000})
    assert too_long.response.status_code in (400, 422)
    # Also when the page failed: what it had made by then is still there.
    client.script("Not merged.")
    done = await client.resume(
        events.run_id, client_action_id=call_id, ok=False, error="It is locked", record={"plan": "plan-1"},
    )
    pages = [{"call_id": call_id, "record": {"plan": "plan-1"}}]
    assert done["result"]["content"]["assistant_result"]["pages"] == pages
    thread = await client.get(f"/threads/{events.thread_id}")
    assert thread["runs"][events.run_id]["assistant_result"]["pages"] == pages
