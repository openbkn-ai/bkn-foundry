#!/usr/bin/env python
"""Ask a running assistant a fixed set of questions, several times each, and judge every answer by rule.

    python scripts/assistant_conversations.py [questions.yaml ...] [--times 2] [--only words]

The platform is BKN_BASE_URL, the user BKN_TOKEN or the login of the openbkn command line. It changes
nothing: every card is rejected. Conversations that passed are deleted, the others stay to be read.
Name all files in one command: two at once can both renew the login, and one of them is then refused.
Run it before and after a change of the assistant's prompt, tools or model; one run says little,
because the same question can end differently.
"""
import argparse
import json
import os
import re
import subprocess
import sys
import time
import uuid
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import httpx
import yaml

ASSISTANT = "/api/bkn-agent/v1/me/assistant"
QUESTIONS = Path(__file__).resolve().parents[1] / "fixtures/assistant/conversations.yaml"


class Named(str):
    """A name found on the platform; ``{network}`` puts in the name, ``{network.id}`` the id and ``{network.total}``
    how many there are of its kind."""

    id = ""
    total = 0


def look_up(http: httpx.Client, names: dict[str, dict]) -> dict[str, Named]:
    found = {}
    for key, source in names.items():
        answer = http.get(source["get"])
        if answer.status_code == 404:  # a service of another edition
            continue
        body = answer.raise_for_status().json()
        entries = body.get("entries") or body.get("data") or []
        names_there = [entry.get("name") or entry.get("model_name") or entry.get("id") for entry in entries]
        for entry, name in zip(entries, names_there, strict=True):
            fits = all(entry.get(field) == value for field, value in source.get("where", {}).items())
            if name and fits and names_there.count(name) == 1:  # of two alike the assistant rightly asks which
                found[key] = Named(name)
                found[key].id = entry.get("id") or entry.get("model_id")
                found[key].total = body.get("total_count", len(entries))
                break
    return found


def fill(value, names: dict[str, Named]):
    """The value with the names put in. KeyError when the platform has none of that kind."""
    if isinstance(value, str):
        return value.format_map(names)
    if isinstance(value, list):
        return [fill(item, names) for item in value]
    return {key: fill(item, names) for key, item in value.items()} if isinstance(value, dict) else value


def events(stream: str) -> list[tuple[str, dict]]:
    return [(name, json.loads(data)) for name, data in re.findall(r"^event: (\S+)\ndata: (.*)$", stream, re.M)]


def judge(question: dict, status: str, card: dict | None, answer: str) -> str:
    """What is wrong with how the question ended, "" when nothing is."""
    if wanted := question.get("card"):
        items = (card or {}).get("items", [])
        if not any(item["title"] == wanted for item in items):
            return f"no card “{wanted}”: " + ("; ".join(item["title"] for item in items) or answer or status)
        text = json.dumps(items, ensure_ascii=False)
        return "; ".join(f"the card does not show “{words}”" for words in question.get("shows", []) if words not in text)
    if card:
        return "asks to confirm: " + "; ".join(item["title"] for item in card["items"])
    if status != "succeeded" or not answer:
        return f"ended {status or 'without an outcome'}: {answer}"
    says = question.get("says", [])
    return "" if not says or any(words.lower() in answer.lower() for words in says) else f"says none of {says}: {answer}"


def ask(http: httpx.Client, question: dict) -> dict:
    began = time.monotonic()
    page = {"route_id": "home", "path": "/", **question.get("page", {})}
    path, body = "/executions", {"message": question["ask"], "client_request_id": str(uuid.uuid4()), "page": page}
    thread, usage, said = "", {}, ""
    while True:
        answer = http.post(ASSISTANT + path, json=body)
        if not answer.is_success:
            wrong = f"HTTP {answer.status_code}: {answer.text[:300]}"
            break
        seen = events(answer.text)
        last = dict(seen)
        # All the user reads, also what was said before a page opened; the result holds the last part.
        said += "".join(data["content"] for name, data in seen if name == "token")
        thread, usage = last.get("meta", {}).get("thread_id", thread), last.get("usage", {}).get("usage") or usage
        card, step = last.get("interrupt"), last.get("client_action")
        if step and not card and step["kind"] == "navigate":  # the page would open; say that it did
            path = f"/executions/{step['run_id']}/resume"
            body = {"client_action_id": step["client_action_id"], "ok": True, "page": page | {"route_id": step["page_id"]}}
            continue
        text = last.get("result", {}).get("content", {}).get("answer") or ""
        wrong = judge(question, last.get("terminal", {}).get("status", ""), card, said if text in said else said + text)
        if card:
            decisions = {item["item_id"]: {"type": "reject"} for item in card["items"]}
            body = {"approval_id": card["approval_id"], "decisions": decisions}
            ended = http.post(f"{ASSISTANT}/executions/{card['run_id']}/resume", json=body)
            usage = dict(events(ended.text)).get("usage", {}).get("usage") or usage
        break
    if thread and not wrong:
        http.delete(f"{ASSISTANT}/threads/{thread}")
    return {"ask": question["ask"], "wrong": wrong, "thread": thread, "usage": usage, "seconds": time.monotonic() - began}


def main() -> int:
    options = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    options.add_argument("files", nargs="*", type=Path, default=[QUESTIONS])
    options.add_argument("--times", type=int, default=2)
    options.add_argument("--at-once", type=int, default=12)
    options.add_argument("--only", default="", help="only the questions with these words")
    options.add_argument("--insecure", "-k", action="store_true", help="accept a self-signed certificate")
    chosen = options.parse_args()
    token = os.environ.get("BKN_TOKEN") or subprocess.check_output(["openbkn", "auth", "token"], text=True).strip()
    headers = {"Authorization": f"Bearer {token}", "Accept-Language": "zh-CN"}
    base = os.environ.get("BKN_BASE_URL", "http://127.0.0.1:8099")
    with httpx.Client(base_url=base, headers=headers, timeout=360, verify=not chosen.insecure) as http:
        questions = []
        for file in chosen.files:
            content = yaml.safe_load(file.read_text(encoding="utf-8"))
            names = look_up(http, content["names"])
            for question in content["questions"]:
                try:
                    questions.append(fill(question, names))
                except KeyError as missing:
                    print(f"skipped, the platform has no {missing}: {question['ask']}")
        questions = [question for question in questions if chosen.only in question["ask"]]
        with ThreadPoolExecutor(chosen.at_once) as pool:
            runs = list(pool.map(lambda question: ask(http, question), questions * chosen.times))
    by_question = defaultdict(list)
    for run in runs:
        by_question[run["ask"]].append(run)
    for words, asked in by_question.items():
        right = sum(not run["wrong"] for run in asked)
        print(f"{right}/{len(asked)}  {max(run['seconds'] for run in asked):4.0f} s  {words}")
        for run in asked:
            if run["wrong"]:
                print(f"       {run['wrong'][:400]}\n       conversation {run['thread']}")
    right = sum(not run["wrong"] for run in runs)
    used = {key: sum(run["usage"].get(key) or 0 for run in runs) for key in ("input_tokens", "cached_tokens", "output_tokens")}
    print(f"{right} of {len(runs)} right;", ", ".join(f"{key} {count:,}" for key, count in used.items()))
    return right < len(runs) or not runs


if __name__ == "__main__":
    sys.exit(main())
