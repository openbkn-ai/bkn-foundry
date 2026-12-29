# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Credentials for work done while the user is away, issued by bkn-safe.

A background run acts with an execution credential (bex_) bound to the user, one
network, one Agent and one part of the run. A schedule holds a standing grant, which
bkn-safe turns into such a credential at each run after checking the user again.
Credentials stay in memory; only grant ids are stored.
"""

import logging
import time
import uuid
from dataclasses import dataclass, field

import aiohttp

from app import observability
from app.auth import Account
from app.commons import locale
from app.config import config
from app.errors import err

logger = logging.getLogger("bkn-agent.grants")

# What bkn-safe files the assistant's grants under.
PROJECT = "assistant"
RUN_TTL_S = 3600
_CHECKED_FOR_S = 60


class Refused(Exception):
    """The user is disabled, may no longer view the network, or the grant ended."""


@dataclass
class Grant:
    grant_id: str
    run_id: str
    credential: str = field(repr=False)
    expires_at: float
    _checked: float = 0.0

    @property
    def authorization(self) -> str:
        return f"Bearer {self.credential}"

    async def check(self) -> None:
        """Raise Refused unless bkn-safe still stands behind it; asked once a minute."""
        if time.monotonic() - self._checked < _CHECKED_FOR_S:
            return
        status, body = await _call(
            "POST", f"{config.BKN_SAFE_BASE}/execution-grants/introspect", {"token": self.credential}
        )
        if status == 429 or status >= 500:  # Says nothing about the grant.
            raise err(503, "BknAgent.Execution.Unavailable")
        if status != 200 or not body.get("active"):
            raise Refused()
        self._checked = time.monotonic()


def _internal(path: str) -> str:
    return config.BKN_SAFE_BASE.removesuffix("/v1") + "/in/v1" + path


async def _call(method: str, url: str, body: dict) -> tuple[int, dict]:
    try:
        async with aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=10)) as client:
            async with client.request(
                method, url, json=body, allow_redirects=False,
                headers=locale.internal_request_headers(observability.outbound_headers()),
            ) as response:
                if response.status == 204:
                    return 204, {}
                try:
                    told = await response.json(content_type=None)
                except ValueError:
                    told = None
                return response.status, told if isinstance(told, dict) else {}
    except (aiohttp.ClientError, TimeoutError) as exc:
        raise err(503, "BknAgent.Execution.Unavailable") from exc


def _granted(status: int, body: dict, run_id: str, ttl_s: int) -> Grant:
    if status in (403, 404):
        raise Refused()
    if status != 201 or not body.get("credential"):
        raise err(503, "BknAgent.Execution.Unavailable")
    return Grant(body["id"], run_id, body["credential"], time.time() + ttl_s)


async def issue(account: Account, kn_id: str, agent_id: str, task_id: str, ttl_s: int = RUN_TTL_S) -> Grant:
    """For one part of a run, while the user is signed in. A run gets a new one each
    time it goes on: bkn-safe gives a run id one grant."""
    grant_id = str(uuid.uuid4())
    run_id = f"{task_id}:{grant_id[:8]}"
    status, body = await _call(
        "POST",
        _internal("/execution-grants"),
        {
            "id": grant_id, "project_id": PROJECT, "run_id": run_id, "delegator_id": account.account_id,
            "kn_id": kn_id, "agent_id": agent_id, "ttl_seconds": ttl_s,
        },
    )
    return _granted(status, body, run_id, ttl_s)


async def exchange(standing_id: str, task_id: str, ttl_s: int = RUN_TTL_S) -> Grant:
    """A run's credential out of a schedule's standing grant."""
    grant_id = str(uuid.uuid4())
    run_id = f"{task_id}:{grant_id[:8]}"
    status, body = await _call(
        "POST",
        _internal(f"/standing-grants/{standing_id}/execution-grants"),
        {"id": grant_id, "project_id": PROJECT, "run_id": run_id, "ttl_seconds": ttl_s},
    )
    return _granted(status, body, run_id, ttl_s)


async def revoke(grant: Grant) -> None:
    """Best effort: the credential also ends by itself within the hour."""
    try:
        status, _ = await _call(
            "DELETE", _internal(f"/execution-grants/{grant.grant_id}"), {"project_id": PROJECT, "run_id": grant.run_id}
        )
        if status not in (204, 404):  # 404: it ended or was withdrawn before.
            logger.warning("execution grant %s was not revoked: status %s", grant.grant_id, status)
    except Exception as exc:
        logger.warning("execution grant %s was not revoked: %s", grant.grant_id, type(exc).__name__)


async def issue_standing(account: Account, kn_id: str, agent_id: str, schedule_id: str, ttl_s: int) -> str:
    """For a schedule, while the user is signed in. Returns its id; it holds no secret."""
    standing_id = str(uuid.uuid4())
    status, _ = await _call(
        "POST",
        _internal("/standing-grants"),
        {
            "id": standing_id, "delegator_id": account.account_id, "kn_id": kn_id, "agent_id": agent_id,
            "purpose_id": schedule_id, "ttl_seconds": ttl_s,
        },
    )
    if status in (403, 404):
        raise Refused()
    if status != 201:
        raise err(503, "BknAgent.Execution.Unavailable")
    return standing_id


async def revoke_standing(standing_id: str) -> None:
    """Raises when bkn-safe cannot be reached: a schedule must not look stopped while it can still act."""
    status, _ = await _call("DELETE", _internal(f"/standing-grants/{standing_id}"), {})
    if status not in (204, 404):
        raise err(503, "BknAgent.Execution.Unavailable")
