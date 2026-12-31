# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Reading ``WWW-Authenticate`` (RFC 9110, section 11.6.1)."""

from __future__ import annotations

import re
from collections.abc import Iterable

_TOKEN = r"[!#$%&'*+\-.^_`|~0-9A-Za-z]+"
_PART = re.compile(
    rf'[\s,]*(?:(?P<name>{_TOKEN})\s*=\s*(?:"(?P<quoted>(?:[^"\\]|\\.)*)"|(?P<plain>{_TOKEN}))'
    rf"|(?P<scheme>{_TOKEN})(?:[ \t]+[0-9A-Za-z\-._~+/]+=*(?=\s*(?:,|$)))?)(?=[\s,]|$)"
)


def bearer(headers: Iterable[str]) -> dict[str, str]:
    """The parameters of the first challenge for a bearer token, names in lower case."""
    for header in headers:
        found: dict[str, str] | None = None
        position = 0
        while part := _PART.match(header, position):
            position = part.end()
            if part["scheme"]:
                if found is not None:
                    break
                if part["scheme"].lower() == "bearer":
                    found = {}
            elif found is not None:
                quoted = part["quoted"]
                value = part["plain"] if quoted is None else re.sub(r"\\(.)", r"\1", quoted)
                found.setdefault(part["name"].lower(), value)
        if found is not None:
            return found
    return {}
