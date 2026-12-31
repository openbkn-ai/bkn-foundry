# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The conversation check itself: what it calls right and wrong, and that its questions are up to date."""

import json

import httpx
import pytest
import yaml

from app.assistant import apis
from app.assistant.i18n import tr
from scripts import assistant_conversations as check

CARD = {"items": [{"title": "Rename", "target": "Buying", "impact": ["Name: Buying → Purchasing"]}]}
RENAME = {"card": "Rename", "shows": ["Buying → Purchasing"]}


@pytest.mark.parametrize(
    ("question", "status", "card", "answer", "wrong"),
    [
        (RENAME, "paused", CARD, "", ""),
        (RENAME | {"shows": ["Sales"]}, "paused", CARD, "", "the card does not show “Sales”"),
        (RENAME, "succeeded", None, "Which one?", "no card “Rename”: Which one?"),
        ({"card": "Delete"}, "paused", CARD, "", "no card “Delete”: Rename"),
        ({"says": ["shop"]}, "succeeded", None, "The Shop database.", ""),
        ({"says": ["shop"]}, "succeeded", None, "None.", "says none of ['shop']: None."),
        ({}, "paused", CARD, "", "asks to confirm: Rename"),
        ({}, "failed", None, "", "ended failed: "),
    ],
)
def test_judges_how_a_question_ended(question, status, card, answer, wrong):
    assert check.judge(question, status, card, answer) == wrong


def stream(*events):
    return httpx.Response(200, text="".join(f"event: {name}\ndata: {json.dumps(data)}\n\n" for name, data in events))


def test_what_was_said_before_a_page_opened_counts():
    asked = []

    def platform(request):
        asked.append((request.method, request.url.path.removeprefix(check.ASSISTANT)))
        if request.url.path.endswith("/resume"):
            return stream(
                ("token", {"content": "The page is open."}), ("usage", {"usage": {"input_tokens": 7}}),
                ("result", {"content": {"answer": "The page is open."}}), ("terminal", {"status": "succeeded"}),
            )
        return stream(
            ("meta", {"thread_id": "t"}), ("token", {"content": "Enterprise. "}),
            ("client_action", {"kind": "navigate", "run_id": "r", "client_action_id": "c", "page_id": "system.license"}),
            ("terminal", {"status": "paused"}),
        )

    with httpx.Client(transport=httpx.MockTransport(platform), base_url="http://platform") as http:
        run = check.ask(http, {"ask": "Which edition?", "says": ["enterprise"]})
    assert (run["wrong"], run["usage"]) == ("", {"input_tokens": 7})
    # What passed is deleted.
    assert asked == [("POST", "/executions"), ("POST", "/executions/r/resume"), ("DELETE", "/threads/t")]


def test_takes_only_a_name_that_nothing_else_has():
    entries = [{"id": "1", "name": "Stock"}, {"id": "2", "name": "Stock"}, {"id": "3", "name": "Sales"}]
    platform = httpx.MockTransport(lambda request: httpx.Response(200, json={"entries": entries}))
    with httpx.Client(transport=platform, base_url="http://platform") as http:
        names = check.look_up(http, {"app": {"get": "/apps"}, "old": {"get": "/apps", "where": {"id": "1"}}})
    assert check.fill({"ask": "{app}", "page": {"id": "{app.id}"}}, names) == {"ask": "Sales", "page": {"id": "3"}}
    with pytest.raises(KeyError):
        check.fill("{old}", names)


def test_every_card_it_waits_for_is_one_the_assistant_shows():
    titles = {operation.entry["title"]["zh"] for operation in apis.CORE.operations.values() if "title" in operation.entry}
    titles.add(tr("Remember this")[0])
    questions = yaml.safe_load(check.QUESTIONS.read_text(encoding="utf-8"))["questions"]
    assert {question["card"] for question in questions if "card" in question} <= titles
