# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""In-app notifications and reminders, through bkn-notify.

Publishing never waits and never fails the caller: what happened is in the tables
whether or not the notification arrives. The body follows
docs/api/bkn-notify/internal.yaml. BKN_NOTIFY_URL empty turns it off.
"""

import asyncio
import logging

import aiohttp

from app import observability
from app.assistant import registry
from app.auth import Account
from app.config import config

logger = logging.getLogger("bkn-agent.notify")

SOURCE = "bkn-agent"
GROUP_FINISHED = "bkn-agent.subagent_group.finished"
APPROVAL_PENDING = "bkn-agent.approval.pending"
OPTIMIZATION_FINISHED = "bkn-agent.ontology_optimization.finished"
SCHEDULE_FINISHED = "bkn-agent.schedule.finished"
SCHEDULE_REMINDER = "bkn-agent.schedule.reminder"
SCHEDULE_PAUSED = "bkn-agent.schedule.paused"
MESSAGE_RECEIVED = "bkn-agent.message.received"

# Why a channel cannot reach the user, by the reason bkn-notify gives.
_NOT_REACHED = {
    "not_configured": "the administrator has not set it up",
    "no_address": "the user's account has no address for it",
    "no_mapping": "the user's account is not linked to it",
    "lookup_failed": "the user's contact details could not be read just now",
}

# Held so that a send is not collected while it runs.
_sending: set[asyncio.Task] = set()


def _cut(text: str, limit: int) -> str:
    return text if len(text) <= limit else text[: limit - 1] + "…"


def publish(
    kind: str,
    dedup_key: str,
    recipients: list[str],
    title: str,
    *,
    params: dict[str, str] | None = None,
    link: str = "",
    action: tuple[str, str] | None = None,
    todo: bool = False,
    channels: list[str] | None = None,
) -> None:
    """`title` is shown where Studio has no template, and is all that leaves the platform.
    `action` is a button (id, label) to `link`. `channels` names what the user asked to be
    reminded on (email, feishu); it reaches only channels they turned on. `todo`: it waits for
    the user, so it also goes to the channels they turned on for todos only. It is not a
    todo_reminder of bkn-notify, which the bell leaves out: nothing else in the top bar counts it."""
    body = {
        "source": SOURCE,
        "kind": kind,
        "dedup_key": dedup_key,
        "recipients": recipients,
        "fallback_title": _cut(title, 200),
    }
    if params:
        body["params"] = {key: _cut(value, 512) for key, value in params.items() if value}
    if link:
        body["link"] = link
        if action:
            body["actions"] = [{"id": action[0], "fallback_label": _cut(action[1], 20), "link": link}]
    if todo:
        channels = ["email", "feishu"]
    if channels:
        body["channels"] = channels
    _later("/notifications", body)


async def off_channels(account: Account, channels: list[str] | None) -> str | None:
    """What to tell the user of those channels that a reminder does not reach them on now;
    None when it reaches all of them or that cannot be read."""
    if not channels:
        return None
    base, off = config.BKN_NOTIFY_URL.rstrip("/"), []
    if base:
        try:
            answer = await registry.TaskContext.of_request(account, 5).call("GET", f"{base}/api/notify/v1/settings/channels")
            of = {one["channel"]: one for one in answer["entries"]}
        except (registry.CallFailed, registry.CallTimeout, KeyError, TypeError) as exc:
            logger.warning("[Notify] channel settings were not read: %s", type(exc).__name__)
            return None
        for name in channels:
            held = of.get(name) or {"reason": "not_configured"}
            if why := _NOT_REACHED.get(held.get("reason")) or (
                "the user has it turned off" if held.get("mode", "off") == "off" else None
            ):
                off.append(f"{name}: {why}")
    else:
        off = [f"{name}: {_NOT_REACHED['not_configured']}" for name in channels]
    if not off:
        return None
    return (
        f"These reminders arrive in the platform only, not on {'; '.join(off)}. Tell the user, and that they turn a "
        "channel on in the notification settings, under the bell at the top right."
    )


def close(dedup_key: str) -> None:
    """The item behind a reminder is over."""
    _later("/notifications/close", {"source": SOURCE, "dedup_key": dedup_key})


def _later(path: str, body: dict) -> None:
    base = config.BKN_NOTIFY_URL.rstrip("/")
    if not base:
        return
    # Headers now: the caller's trace context is gone when the send runs.
    task = asyncio.get_running_loop().create_task(
        _send(f"{base}/api/notify/in/v1{path}", body, observability.outbound_headers())
    )
    _sending.add(task)
    task.add_done_callback(_sending.discard)


async def _send(url: str, body: dict, headers: dict[str, str]) -> None:
    reason = ""
    try:
        async with aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=2)) as client:
            for attempt in range(3):
                if attempt:
                    await asyncio.sleep(0.2 * 2 ** (attempt - 1))
                try:
                    async with client.post(url, json=body, headers=headers, allow_redirects=False) as response:
                        if response.status < 300:
                            return
                        reason = f"status {response.status}"
                        if response.status != 429 and response.status < 500:
                            break
                except (aiohttp.ClientError, TimeoutError) as exc:
                    reason = type(exc).__name__
    except Exception as exc:
        reason = type(exc).__name__
    logger.warning("[Notify] dropped %s %s: %s", body.get("kind", "close"), body["dedup_key"], reason)
