# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Hydra and bkn-safe: whose token this is, what that user may do, what users are called."""

from __future__ import annotations

import logging
from collections.abc import Collection
from typing import Any

import httpx

from .errors import IDENTITY_UNAVAILABLE, RequestError

log = logging.getLogger("bkn_connect")

TIMEOUT = 5.0


class Peers:
    def __init__(self, hydra_admin_url: str, safe_url: str, transport: httpx.BaseTransport | None = None):
        self._hydra = hydra_admin_url
        self._safe = safe_url
        # They are in the cluster: a proxy set for the way out must not see the tokens.
        self._http = httpx.Client(timeout=TIMEOUT, trust_env=False, transport=transport)

    def introspect(self, token: str) -> dict[str, Any]:
        return self._post(f"{self._hydra}/admin/oauth2/introspect", data={"token": token})

    def operations(
        self, account: str, resources: Collection[tuple[str, str]]
    ) -> dict[tuple[str, str], frozenset[str]]:
        """What ``account`` may do with each resource (type and id in bkn-safe). One it may do nothing
        with can be missing; for a disabled account all are."""
        if not resources:
            return {}
        answer = self._post(
            f"{self._safe}/api/safe/v1/authz/resource-filter",
            json={
                "accessor_id": account,
                "resources": [{"type": kind, "id": resource_id} for kind, resource_id in resources],
                "include_operations": True,
            },
        )
        return {
            (entry["resource_type"], entry["resource_id"]): frozenset(entry["operations"])
            for entry in answer["resources"]
        }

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
