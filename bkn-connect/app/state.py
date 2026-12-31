# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The state of a connection: whether its credential can be used. Derived when asked, never stored."""

from __future__ import annotations

from dataclasses import dataclass

CREDENTIAL_MISSING = "credential_missing"
CREDENTIAL_REJECTED = "credential_rejected"
KEY_MISSING = "key_missing"
CLIENT_MISSING = "client_missing"
CLIENT_REJECTED = "client_rejected"
UNAUTHORIZED = "unauthorized"
GRANT_EXPIRED = "grant_expired"
SCOPE_INSUFFICIENT = "scope_insufficient"
NOT_TESTED = "not_tested"
TEST_FAILED = "test_failed"


@dataclass(frozen=True)
class State:
    state: str
    reason: str | None = None


READY = State("ready")


def incomplete(reason: str) -> State:
    return State("incomplete", reason)


def invalid(reason: str) -> State:
    return State("invalid", reason)
