# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Requests to addresses that an administrator, or an external server, has named.

They leave from inside the platform's network, so somebody could name an address only the platform
can reach and learn something from the answer. Refused are this machine, link-local addresses, where
clouds keep their metadata, and the platform's own services, which the deployment names. Private
networks are allowed: that is where most companies have their servers.

What counts is the address a name resolves to, and exactly that address is then connected to:
resolving the name a second time could give another one.
"""

from __future__ import annotations

import asyncio
import ipaddress
import json
import logging
import re
import socket
import ssl
import time
from collections.abc import Callable, Iterable
from dataclasses import dataclass, field
from functools import cached_property
from typing import Any

import httpx

log = logging.getLogger("bkn_connect")

TIMEOUT = httpx.Timeout(8, connect=5)
DEADLINE = 15.0  # seconds for a request as a whole
MAX_BYTES = 1 << 20

ADDRESS_NOT_ALLOWED = "address_not_allowed"
UNREACHABLE = "unreachable"
CERTIFICATE_INVALID = "certificate_invalid"
UNUSABLE_ANSWER = "unusable_answer"

# Of clouds that do not use a link-local address: Alibaba, Azure, Oracle, AWS over IPv6.
_METADATA = [
    ipaddress.ip_network(n)
    for n in ("100.100.100.200/32", "168.63.129.16/32", "192.0.0.192/32", "fd00:ec2::254/128")
]
_NAME = re.compile(r"[a-z0-9]([a-z0-9._-]*[a-z0-9])?")


class OutboundError(Exception):
    """There is no answer. ``reason`` is one of the constants above."""

    def __init__(self, reason: str):
        super().__init__(reason)
        self.reason = reason


@dataclass(frozen=True)
class Internal:
    """The platform's own services: names, all names under a domain, networks."""

    names: frozenset[str] = frozenset()
    domains: tuple[str, ...] = ()
    networks: tuple[ipaddress.IPv4Network | ipaddress.IPv6Network, ...] = ()

    @classmethod
    def parse(cls, text: str) -> Internal:
        """Separated by commas: ``bkn-safe``, ``*.cluster.local``, ``10.43.0.0/16``."""
        names, domains, networks = set(), [], []
        for entry in filter(None, (e.strip().lower() for e in text.split(","))):
            try:
                networks.append(ipaddress.ip_network(entry))
                continue
            except ValueError:
                pass
            if not _NAME.fullmatch(entry.removeprefix("*.")):
                raise ValueError(entry)
            if entry.startswith("*."):
                domains.append(entry[1:])
            else:
                names.add(entry)
        return cls(frozenset(names), tuple(domains), tuple(networks))

    def named(self, name: str) -> bool:
        name = name.lower().rstrip(".")
        return name in self.names or name.endswith(self.domains)


@dataclass(frozen=True)
class Answer:
    status: int
    headers: httpx.Headers = field(repr=False)
    body: bytes = field(default=b"", repr=False)

    def object(self) -> dict[str, Any] | None:
        """The JSON object in the body, or None."""
        try:
            found = json.loads(self.body)
        except ValueError:
            return None
        return found if isinstance(found, dict) else None


class Outbound:
    def __init__(
        self,
        internal: Internal,
        resolve: Callable[..., list] = socket.getaddrinfo,
        transport: httpx.AsyncBaseTransport | None = None,
    ):
        self._internal = internal
        self._resolve = resolve
        self._transport = transport

    def send(
        self,
        method: str,
        url: str,
        *,
        verify: bool,
        headers: dict[str, str] | None = None,
        form: dict[str, str] | None = None,
        json: Any = None,
        read: bool = True,
    ) -> Answer:
        """One request. Redirects are not followed. ``read``: whether the body is wanted; one that
        is an event stream may never end."""
        deadline = time.monotonic() + DEADLINE
        try:
            target = httpx.URL(url)
            host = target.raw_host.decode("ascii")
            port = target.port or {"http": 80, "https": 443}[target.scheme]
        except (httpx.InvalidURL, KeyError, ValueError):
            raise OutboundError(ADDRESS_NOT_ALLOWED) from None
        addresses = self._addresses(host, port)

        def request(address: str) -> httpx.Request:
            return httpx.Request(
                method,
                target.copy_with(host=address),
                headers={"Accept-Encoding": "identity", **(headers or {}), "Host": target.netloc.decode()},
                data=form,
                json=json,
                # Names the server in the handshake, and is what its certificate is checked for.
                extensions={"sni_hostname": host, "timeout": TIMEOUT.as_dict()},
            )

        try:
            # Only asynchronous code can be given a limit for the whole: a server that sends a byte
            # now and then never exceeds the limits of the single steps.
            return asyncio.run(self._first(map(request, addresses), verify, read, deadline))
        except (httpx.HTTPError, httpx.InvalidURL, TimeoutError) as exc:
            reason = CERTIFICATE_INVALID if _is_certificate(exc) else UNREACHABLE
            log.warning("%s %s: %s (%s)", method, host, reason, type(exc).__name__)
            raise OutboundError(reason) from None

    async def _first(
        self, requests: Iterable[httpx.Request], verify: bool, read: bool, deadline: float
    ) -> Answer:
        """The answer of the first address that a connection can be made to."""
        problem: Exception | None = None
        left = deadline - time.monotonic()
        if left <= 0:
            # To find the address has taken all the time. Nothing may be sent any more: whoever holds a
            # lock for this request counts on it.
            raise TimeoutError
        # No proxy: it would resolve the name itself. A client for this request only: an open
        # connection is known by its address, and could then serve another name at the same address,
        # whose certificate nobody has checked.
        async with (
            asyncio.timeout(left),
            httpx.AsyncClient(verify=self._tls[verify], trust_env=False, transport=self._transport) as client,
        ):
            for request in requests:
                try:
                    return await _answer(await client.send(request, stream=True), read)
                except (httpx.ConnectError, httpx.ConnectTimeout) as exc:
                    problem = exc
        raise problem

    @cached_property
    def _tls(self) -> dict[bool, ssl.SSLContext]:
        # An authority of the company's own can be added with SSL_CERT_FILE.
        return {verify: httpx.create_ssl_context(verify) for verify in (True, False)}

    def _addresses(self, host: str, port: int) -> list[str]:
        try:
            found = self._resolve(host, port, type=socket.SOCK_STREAM, flags=socket.AI_CANONNAME)
        except (OSError, UnicodeError):
            log.warning("%s: %s (no address)", host, UNREACHABLE)
            raise OutboundError(UNREACHABLE) from None
        # The short name of a service in the cluster, and any alias of it, has its full name here.
        names = {host, *(entry[3] for entry in found if entry[3])}
        addresses = list(dict.fromkeys(entry[4][0] for entry in found))
        if any(map(self._internal.named, names)) or not all(map(self._allowed, addresses)):
            log.warning("%s: %s", host, ADDRESS_NOT_ALLOWED)
            raise OutboundError(ADDRESS_NOT_ALLOWED)
        return addresses

    def _allowed(self, address: str) -> bool:
        ip = ipaddress.ip_address(address.partition("%")[0])
        ip = getattr(ip, "ipv4_mapped", None) or ip
        return not (
            ip.is_loopback
            or ip.is_link_local
            or ip.is_unspecified
            or ip.is_multicast
            or ip.is_reserved
            or any(ip in network for network in (*_METADATA, *self._internal.networks))
        )


async def _answer(response: httpx.Response, read: bool) -> Answer:
    try:
        body = b""
        if read:
            async for chunk in response.aiter_bytes():
                body += chunk
                if len(body) > MAX_BYTES:
                    raise OutboundError(UNUSABLE_ANSWER)
        return Answer(response.status_code, response.headers, body)
    finally:
        await response.aclose()


def _is_certificate(exc: BaseException | None) -> bool:
    while exc is not None:
        if isinstance(exc, ssl.SSLCertVerificationError):
            return True
        exc = exc.__cause__ or exc.__context__
    return False
