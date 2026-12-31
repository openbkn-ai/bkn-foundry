# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What can use a connection. A new kind of resource is an entry here, not a branch elsewhere."""

from __future__ import annotations

from dataclasses import dataclass

# Set by the platform on its own calls, whatever the resource; the names are the ones the execution
# factory never forwards (server/utils/external_headers.go).
_PLATFORM_HEADERS = frozenset(
    {
        "x-account-id",
        "x-account-type",
        "x-proxy-account-id",
        "x-proxy-account-type",
        "user_id",
        "x-authorization",
        "traceparent",
        "tracestate",
    }
)
_PLATFORM_PREFIXES = ("bkn-", "x-bkn-")
# Set by the HTTP client from the request itself.
_HTTP_HEADERS = frozenset(
    {
        "host",
        "connection",
        "content-length",
        "content-type",
        "accept",
        "accept-encoding",
        "keep-alive",
        "te",
        "trailer",
        "transfer-encoding",
        "upgrade",
    }
)


@dataclass(frozen=True)
class ResourceType:
    # The versions of a resource that can use different connections.
    slots: frozenset[str]
    # Its type in bkn-safe, and what one has to be allowed there to see and to change its connection.
    safe_type: str
    view: str
    modify: str
    # Its place in the platform's audit.
    audit_module: str
    # Header names its client sets, in lower case, besides the general ones.
    client_headers: frozenset[str] = frozenset()

    def reserves(self, header: str) -> bool:
        header = header.lower()
        return header in _PLATFORM_HEADERS | _HTTP_HEADERS | self.client_headers or header.startswith(
            _PLATFORM_PREFIXES
        )

    def allows(self, target: str, address: str) -> bool:
        """Whether a credential for ``address`` may be sent to ``target``."""
        return target == address


RESOURCE_TYPES = {
    "mcp": ResourceType(
        slots=frozenset({"draft", "release"}),
        safe_type="mcp",
        view="view",
        modify="modify",
        audit_module="execution_factory",
        client_headers=frozenset({"mcp-session-id", "mcp-protocol-version", "last-event-id"}),
    ),
}
