# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Finding out where to sign in for an address, and whether that can be done safely.

Two steps. The resource itself says which authorization servers it trusts (RFC 9728). Such a server
describes itself (RFC 8414 or OpenID Connect Discovery). Nothing is read from a server on another
host before an administrator has named it: otherwise an external server could have the platform
send requests wherever it likes.
"""

from __future__ import annotations

import re
from collections.abc import Collection, Iterable
from dataclasses import dataclass
from typing import Any
from urllib.parse import SplitResult, urlsplit

from .. import outbound
from ..errors import DISCOVERY_FAILED, RequestError
from ..outbound import Outbound, OutboundError
from . import challenge

RESOURCE = "resource"
AUTHORIZATION_SERVER = "authorization_server"

# Besides the reasons of ``outbound``.
NOT_FOUND = "not_found"
NOT_HTTPS = "not_https"
RESOURCE_MISMATCH = "resource_mismatch"
ISSUER_MISMATCH = "issuer_mismatch"
NO_PKCE = "no_pkce"
INVALID_METADATA = "invalid_metadata"

OFFLINE = "offline_access"
_SCOPE = re.compile(r"[\x21\x23-\x5b\x5d-\x7e]{1,255}")
_JSON = {"Accept": "application/json"}


def failed(stage: str, reason: str) -> RequestError:
    return RequestError(
        502, DISCOVERY_FAILED, f"The {stage.replace('_', ' ')} cannot be used.", stage=stage, reason=reason
    )


@dataclass(frozen=True)
class ProtectedResource:
    """What is to be signed in for."""

    resource: str  # to be named in every request for a token
    authorization_servers: tuple[str, ...] = ()
    scopes: tuple[str, ...] = ()


@dataclass(frozen=True)
class AuthorizationServer:
    issuer: str
    authorization_endpoint: str
    token_endpoint: str
    registration_endpoint: str | None
    revocation_endpoint: str | None
    scopes: tuple[str, ...]
    token_auth_methods: tuple[str, ...]
    names_itself: bool  # with ``iss`` in every answer to an authorization request
    reads_client_documents: bool

    def other_hosts(self, address: str) -> list[str]:
        """The hosts of its endpoints, besides its own and that of ``address``."""
        endpoints = (self.authorization_endpoint, self.token_endpoint)
        endpoints += (self.registration_endpoint, self.revocation_endpoint)
        known = {host_of(self.issuer), host_of(address)}
        return sorted({host_of(endpoint) for endpoint in endpoints if endpoint} - known)


def host_of(url: str) -> str:
    return urlsplit(url).hostname or ""


def scopes_in(text: Any) -> tuple[str, ...]:
    """Without what cannot be a scope, each one once, and not more than have room in a column."""
    listed = text.split() if isinstance(text, str) else text if isinstance(text, list) else ()
    return tuple(dict.fromkeys(s for s in listed if isinstance(s, str) and _SCOPE.fullmatch(s)))[:200]


def resource_of(client: Outbound, address: str, probe: dict[str, Any], verify: bool) -> ProtectedResource:
    """``probe``: a request that needs a sign-in, to be refused with directions."""
    at = urlsplit(address)
    headers = {"Accept": "application/json, text/event-stream"}
    try:
        answer = client.send("POST", address, verify=verify, headers=headers, json=probe, read=False)
    except OutboundError as exc:
        raise failed(RESOURCE, exc.reason) from None
    asked = challenge.bearer(answer.headers.get_list("www-authenticate"))
    root = f"{at.scheme}://{at.netloc}/.well-known/oauth-protected-resource"
    places = [root + at.path, root] if at.path.strip("/") else [root]
    named = asked.get("resource_metadata")
    if named and _origin(named) == _origin(address):
        places.insert(0, named)
    for document in _documents(client, places, verify, RESOURCE):
        resource = document.get("resource")
        if not isinstance(resource, str):
            continue
        if not _covers(resource, address):
            raise failed(RESOURCE, RESOURCE_MISMATCH)
        servers = document.get("authorization_servers")
        return ProtectedResource(
            resource,
            tuple(dict.fromkeys(s for s in _listed(servers) if _url(s))),
            scopes_in(asked.get("scope")) or scopes_in(document.get("scopes_supported")),
        )
    raise failed(RESOURCE, NOT_FOUND)


def undescribed(address: str) -> ProtectedResource:
    """For a resource that does not say, or says it wrongly, where to sign in."""
    return ProtectedResource(urlsplit(address)._replace(query="").geturl())


def server_of(client: Outbound, issuer: str, verify: bool) -> AuthorizationServer:
    at = _url(issuer)
    if at is None or at.query or at.fragment:
        raise failed(AUTHORIZATION_SERVER, INVALID_METADATA)
    if at.scheme != "https":
        raise failed(AUTHORIZATION_SERVER, NOT_HTTPS)
    root, path = f"https://{at.netloc}/.well-known", at.path.rstrip("/")
    places = [f"{root}/oauth-authorization-server{path}", f"{root}/openid-configuration{path}"]
    if path:
        places.append(f"https://{at.netloc}{path}/.well-known/openid-configuration")
    reason = NOT_FOUND
    for document in _documents(client, places, verify, AUTHORIZATION_SERVER):
        # One that describes another server could send the users to that one.
        if document.get("issuer") == issuer:
            return _described(document)
        reason = ISSUER_MISMATCH
    raise failed(AUTHORIZATION_SERVER, reason)


def _described(document: dict[str, Any]) -> AuthorizationServer:
    if "S256" not in _listed(document.get("code_challenge_methods_supported")):
        raise failed(AUTHORIZATION_SERVER, NO_PKCE)
    endpoints = {}
    for name in ("authorization", "token", "registration", "revocation"):
        endpoint = document.get(f"{name}_endpoint")
        if endpoint is None and name in ("registration", "revocation"):
            endpoints[f"{name}_endpoint"] = None
            continue
        if not isinstance(endpoint, str) or not (at := _url(endpoint)) or at.fragment:
            raise failed(AUTHORIZATION_SERVER, INVALID_METADATA)
        if at.scheme != "https":
            raise failed(AUTHORIZATION_SERVER, NOT_HTTPS)
        endpoints[f"{name}_endpoint"] = endpoint
    return AuthorizationServer(
        issuer=document["issuer"],
        scopes=scopes_in(document.get("scopes_supported")),
        token_auth_methods=_listed(document.get("token_endpoint_auth_methods_supported")),
        names_itself=document.get("authorization_response_iss_parameter_supported") is True,
        reads_client_documents=document.get("client_id_metadata_document_supported") is True,
        **endpoints,
    )


def proposed_scopes(resource: ProtectedResource, server: AuthorizationServer | None) -> list[str]:
    scopes = list(resource.scopes)
    # For a refresh token. On its own it would be a request for nothing else.
    if scopes and server and OFFLINE in server.scopes and OFFLINE not in scopes:
        scopes.append(OFFLINE)
    return scopes


def _documents(client: Outbound, places: Iterable[str], verify: bool, stage: str) -> Iterable[dict[str, Any]]:
    for place in dict.fromkeys(places):
        try:
            answer = client.send("GET", place, verify=verify, headers=_JSON)
        except OutboundError as exc:
            if exc.reason == outbound.UNUSABLE_ANSWER:
                continue
            # They are all on the same server.
            raise failed(stage, exc.reason) from None
        document = answer.object() if answer.status == 200 else None
        if document is not None:
            yield document


def _listed(value: Any) -> Collection[str]:
    return tuple(v for v in value if isinstance(v, str)) if isinstance(value, list) else ()


def _url(text: str) -> SplitResult | None:
    try:
        url = urlsplit(text)
        usable = url.hostname and url.port != 0 and "@" not in url.netloc and len(text) <= 2048
        return url if usable else None
    except ValueError:
        return None


def _origin(url: str) -> tuple[str, str, int | None] | None:
    if not (at := _url(url)):
        return None
    return at.scheme, at.hostname, at.port or {"http": 80, "https": 443}.get(at.scheme)


def _covers(resource: str, address: str) -> bool:
    if _origin(resource) != _origin(address) or "#" in resource:
        return False
    whole, part = (urlsplit(url).path.rstrip("/") + "/" for url in (address, resource))
    return whole.startswith(part)
