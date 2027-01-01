# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Hydra and bkn-safe: whose token this is, what that user may do, what users are called."""

from __future__ import annotations

import logging
from collections.abc import Collection, Sequence
from typing import Any

import httpx

from .errors import IDENTITY_UNAVAILABLE, RequestError

log = logging.getLogger("bkn_connect")

TIMEOUT = 5.0
MAX_CONTACTS = 200  # that bkn-safe takes at a time


class Peers:
    def __init__(self, hydra_admin_url: str, safe_url: str, transport: httpx.BaseTransport | None = None):
        self._hydra = hydra_admin_url
        self._safe = safe_url
        # They are in the cluster: a proxy set for the way out must not see the tokens.
        self._http = httpx.Client(timeout=TIMEOUT, trust_env=False, transport=transport)

    def introspect(self, token: str) -> dict[str, Any]:
        return self._post(f"{self._hydra}/admin/oauth2/introspect", data={"token": token})

    def introspect_key(self, token: str) -> dict[str, Any]:
        """An AppKey, ``bak_…``."""
        return self._post(f"{self._safe}/api/safe/v1/api-keys/introspect", json={"token": token})

    def introspect_execution(self, token: str) -> dict[str, Any]:
        """The credential of a background run, ``bex_…``."""
        return self._post(f"{self._safe}/api/safe/v1/execution-grants/introspect", json={"token": token})

    def enabled(self, accounts: Sequence[str]) -> dict[str, bool]:
        """Whether each of the accounts may be used. One that does not exist is left out."""
        found = {}
        for i in range(0, len(accounts), MAX_CONTACTS):
            ids = accounts[i : i + MAX_CONTACTS]
            answer = self._post(f"{self._safe}/api/safe/in/v1/users/contacts", json={"ids": ids})
            found |= {entry["id"]: entry["enabled"] is True for entry in answer["entries"]}
        return found

    def allowed(self, account: str, operation: str, resource_type: str, ids: Collection[str]) -> set[str]:
        """Those of ``ids`` with which ``account`` may do ``operation``; none for a disabled account.
        Type and operation are named as in bkn-safe.

        It could tell all operations at once, but that takes it about nine times as long: 1.8 instead
        of 0.2 seconds for 1000 resources."""
        answer = self._post(
            f"{self._safe}/api/safe/v1/authz/resource-filter",
            json={
                "accessor_id": account,
                "resource_type": resource_type,
                "resource_ids": list(ids),
                "visibility_operations": [operation],
            },
        )
        return {entry["resource_id"] for entry in answer["resources"]}

    def names(self, accounts: Collection[str]) -> dict[str, str]:
        answer = self._post(f"{self._safe}/api/safe/v1/directory/names", json={"user_ids": list(accounts)})
        return {entry["id"]: entry["name"] for entry in answer["user_names"] if entry["name"]}

    def close(self) -> None:
        self._http.close()

    def _post(self, url: str, **body: Any) -> dict[str, Any]:
        try:
            answer = self._http.post(url, **body)
            answer.raise_for_status()
            found = answer.json()
            if isinstance(found, dict):
                return found
            problem = "not an object"
        except (httpx.HTTPError, ValueError) as exc:
            problem = type(exc).__name__
        log.error("%s cannot be used: %s", url, problem)
        raise RequestError(503, IDENTITY_UNAVAILABLE, "Users and permissions cannot be checked right now.")
