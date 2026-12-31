# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What the two servers answer. Only the standard library, so that the directory can be copied.

``Options`` choose the behaviour; tests set them directly, other processes with ``PUT /control``.
Whoever opens the authorization page says who they are, with ``user`` in the query or in the form,
and has then agreed. ``whoami``, the only tool, tells whose token a call came with.
"""

from __future__ import annotations

import base64
import hashlib
import json
import secrets
import time
from collections.abc import Callable
from dataclasses import asdict, dataclass, field, fields
from html import escape
from typing import Any
from urllib.parse import parse_qsl, unquote_plus, urlencode, urlsplit

# In every code, token and client secret, so that a leak can be found.
MARK = "oauth-MARK-"


@dataclass
class Options:
    # How a client can come to be known: manual, cimd, dynamic. ``manual`` accepts ``clients``.
    registrations: list[str] = field(default_factory=lambda: ["manual"])
    # Client id -> secret, None for a public client.
    clients: dict[str, str | None] = field(default_factory=lambda: {"bkn": MARK + "client-secret"})
    auth_methods: list[str] | None = None  # None: not in the metadata
    secret_ttl: int | None = None  # seconds a secret from dynamic registration is valid
    token_ttl: int | None = 3600  # None: no expires_in
    refresh_tokens: bool = True
    rotate: bool = True  # a used refresh token is void, and using it again voids the grant
    iss: bool = True
    pkce: bool = True
    scopes: list[str] = field(default_factory=lambda: ["tickets"])  # that a call needs
    server_scopes: list[str] = field(default_factory=lambda: ["tickets", "offline_access"])
    challenge: bool = True  # whether a 401 names the resource metadata
    # Status and body of the token endpoint, instead of its own answer.
    token_answer: tuple[int, dict[str, Any]] | None = None
    # Status and headers of the MCP server, instead of its own answer: 401, 403, a redirect.
    mcp_answer: tuple[int, dict[str, str]] | None = None


@dataclass
class Answer:
    status: int
    headers: dict[str, str] = field(default_factory=dict)
    body: bytes = b""


def _json(status: int, content: Any, **headers: str) -> Answer:
    body = json.dumps(content).encode()
    return Answer(status, {"Content-Type": "application/json", **headers}, body)


class Refused(Exception):
    def __init__(self, error: str, status: int = 400):
        super().__init__(error)
        self.error = error
        self.status = status


class Provider:
    def __init__(
        self,
        resource: str,
        issuer: str,
        options: Options | None = None,
        fetch: Callable[[str], dict[str, Any]] | None = None,
    ):
        self.resource = resource  # the address of the MCP server
        self.issuer = issuer
        self.options = options or Options()
        self.fetch = fetch  # reads the metadata document of a client
        self.overrides: dict[str, Any] = {}  # of the authorization server's metadata
        self.codes: dict[str, dict[str, Any]] = {}
        self.access: dict[str, dict[str, Any]] = {}  # access token -> grant
        self.refresh: dict[str, dict[str, Any]] = {}  # refresh token -> grant
        self.seen: list[dict[str, Any]] = []  # every request, without its credentials
        self.refreshes = 0

    # -- routing --------------------------------------------------------------------------------------
    def answer(self, method: str, url: str, headers: dict[str, str], body: bytes) -> Answer:
        """``url``: the full one; the names of ``headers`` in lower case."""
        parts = urlsplit(url)
        here = f"{parts.scheme}://{parts.netloc}"
        query = dict(parse_qsl(parts.query, keep_blank_values=True))
        self.seen.append({"method": method, "url": here + parts.path})
        if parts.path == "/control":
            return self._control(method, body)
        mcp, idp = urlsplit(self.resource), urlsplit(self.issuer)
        if here == f"{mcp.scheme}://{mcp.netloc}":
            if parts.path == mcp.path:
                return self._mcp(headers, body)
            if parts.path == "/.well-known/oauth-protected-resource" + mcp.path:
                return _json(200, self._resource_metadata())
        if here == f"{idp.scheme}://{idp.netloc}":
            if parts.path == "/.well-known/oauth-authorization-server" + idp.path.rstrip("/"):
                return _json(200, self.metadata())
            routes = {"authorize": self._authorize, "token": self._token, "register": self._register}
            routes["revoke"] = self._revoke
            route = routes.get(parts.path.removeprefix(idp.path.rstrip("/") + "/"))
            if route == self._authorize:
                return route(query)
            if route and method == "POST":
                try:
                    return route(headers, body)
                except Refused as exc:
                    return _json(exc.status, {"error": exc.error, "error_description": "refused"})
        return _json(404, {"error": "not found"})

    def _control(self, method: str, body: bytes) -> Answer:
        if method == "PUT":
            given = json.loads(body)
            names = {f.name for f in fields(Options)}
            if not given.keys() <= names:
                return _json(400, {"error": f"known options: {sorted(names)}"})
            self.options = Options(**{**asdict(self.options), **given})
        return _json(200, {"options": asdict(self.options), "seen": self.seen, "refreshes": self.refreshes})

    # -- the MCP server -------------------------------------------------------------------------------
    def _resource_metadata(self) -> dict[str, Any]:
        return {
            "resource": self.resource,
            "authorization_servers": [self.issuer],
            "scopes_supported": self.options.scopes,
        }

    def _mcp(self, headers: dict[str, str], body: bytes) -> Answer:
        if self.options.mcp_answer:
            status, more = self.options.mcp_answer
            return _json(status, {"error": "as told"}, **more)
        parts = urlsplit(self.resource)
        metadata = f"{parts.scheme}://{parts.netloc}/.well-known/oauth-protected-resource{parts.path}"
        challenge = f'Bearer resource_metadata="{metadata}"' if self.options.challenge else "Bearer"
        grant = self.access.get(headers.get("authorization", "").removeprefix("Bearer "))
        if grant is None or grant["expires"] < time.time():
            return _json(401, {"error": "invalid_token"}, **{"WWW-Authenticate": challenge})
        if not set(self.options.scopes) <= set(grant["scopes"]):
            needed = " ".join(self.options.scopes)
            more = f'Bearer error="insufficient_scope", scope="{needed}"'
            return _json(403, {"error": "insufficient_scope"}, **{"WWW-Authenticate": more})
        call = json.loads(body)
        self.seen[-1] |= {"user": grant["user"], "rpc": call["method"]}
        if "id" not in call:
            return Answer(202)
        tool = {"name": "whoami", "description": "Whose token this is", "inputSchema": {"type": "object"}}
        result = {
            "initialize": {
                "protocolVersion": call.get("params", {}).get("protocolVersion", "2025-06-18"),
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "mock", "version": "0"},
            },
            "tools/list": {"tools": [tool]},
            "tools/call": {"content": [{"type": "text", "text": grant["user"]}]},
        }.get(call["method"], {})
        return _json(200, {"jsonrpc": "2.0", "id": call["id"], "result": result})

    # -- the authorization server ---------------------------------------------------------------------
    def metadata(self) -> dict[str, Any]:
        at, options = self.issuer.rstrip("/"), self.options
        found = {
            "issuer": self.issuer,
            "authorization_endpoint": at + "/authorize",
            "token_endpoint": at + "/token",
            "revocation_endpoint": at + "/revoke",
            "response_types_supported": ["code"],
            "scopes_supported": options.server_scopes,
        }
        if options.pkce:
            found["code_challenge_methods_supported"] = ["S256"]
        if options.iss:
            found["authorization_response_iss_parameter_supported"] = True
        if options.auth_methods is not None:
            found["token_endpoint_auth_methods_supported"] = options.auth_methods
        if "dynamic" in options.registrations:
            found["registration_endpoint"] = at + "/register"
        if "cimd" in options.registrations:
            found["client_id_metadata_document_supported"] = True
        return {k: v for k, v in {**found, **self.overrides}.items() if v is not None}

    def _client(self, client_id: str) -> dict[str, Any] | None:
        """Its secret, and the addresses it may be returned to; None for any."""
        if client_id.startswith("https://") and "cimd" in self.options.registrations:
            document = self.fetch(client_id)
            assert document["client_id"] == client_id and document["client_name"]
            return {"secret": None, "redirect_uris": document["redirect_uris"]}
        if client_id in self.options.clients:
            return {"secret": self.options.clients[client_id], "redirect_uris": None}
        return None

    def _authorize(self, query: dict[str, str]) -> Answer:
        client = self._client(query.get("client_id", ""))
        back = query.get("redirect_uri", "")
        if client is None or (client["redirect_uris"] is not None and back not in client["redirect_uris"]):
            return Answer(400, {"Content-Type": "text/plain"}, b"unknown client or redirect_uri")
        if not query.get("user"):
            hidden = "".join(
                f'<input type="hidden" name="{escape(k)}" value="{escape(v)}">' for k, v in query.items()
            )
            page = f"<form>{hidden}<input name=user placeholder=user><button>Agree</button></form>"
            return Answer(200, {"Content-Type": "text/html; charset=utf-8"}, page.encode())
        scopes = query.get("scope", "").split()
        found = {"state": query["state"], **({"iss": self.issuer} if self.options.iss else {})}
        if query["user"] == "nobody":
            found["error"] = "access_denied"
        elif not set(scopes) <= set(self.options.server_scopes):
            found["error"] = "invalid_scope"
        elif query.get("code_challenge_method") != "S256" or query.get("resource") != self.resource:
            found["error"] = "invalid_request"
        else:
            found["code"] = MARK + secrets.token_hex(8)
            asked = ("client_id", "redirect_uri", "code_challenge", "user")
            self.codes[found["code"]] = {**{k: query[k] for k in asked}, "scopes": scopes}
        return Answer(302, {"Location": f"{back}?{urlencode(found)}"})

    def _authenticated(self, headers: dict[str, str], form: dict[str, str]) -> str:
        client_id, secret = form.get("client_id"), form.get("client_secret")
        scheme, _, basic = headers.get("authorization", "").partition(" ")
        if scheme == "Basic":
            client_id, secret = map(unquote_plus, base64.b64decode(basic).decode().split(":", 1))
        client = self._client(client_id or "")
        if client is None or client["secret"] != secret:
            raise Refused("invalid_client", 401)
        return client_id

    def _token(self, headers: dict[str, str], body: bytes) -> Answer:
        if self.options.token_answer:
            return _json(*self.options.token_answer)
        form = dict(parse_qsl(body.decode()))
        client_id = self._authenticated(headers, form)
        if form.get("resource") != self.resource:
            raise Refused("invalid_target")
        if form["grant_type"] == "refresh_token":
            return self._refreshed(form["refresh_token"])
        asked = self.codes.pop(form["code"], None)
        challenge = base64.urlsafe_b64encode(hashlib.sha256(form["code_verifier"].encode()).digest())
        if (
            asked is None
            or asked["client_id"] != client_id
            or asked["redirect_uri"] != form["redirect_uri"]
            or asked["code_challenge"] != challenge.decode().rstrip("=")
        ):
            raise Refused("invalid_grant")
        return self._issued({"user": asked["user"], "scopes": asked["scopes"], "client": client_id})

    def _refreshed(self, token: str) -> Answer:
        self.refreshes += 1
        grant = self.refresh.get(token)
        if grant is None:
            raise Refused("invalid_grant")
        if self.options.rotate:
            if grant.get("used") == token or grant["token"] != token:
                self._forget(grant["family"])
                raise Refused("invalid_grant")
        return self._issued(grant)

    def _issued(self, grant: dict[str, Any]) -> Answer:
        ttl = self.options.token_ttl
        grant.setdefault("family", secrets.token_hex(4))
        access = f"{MARK}at-{secrets.token_hex(8)}"
        self.access[access] = {**grant, "expires": time.time() + (ttl or 10**9)}
        claims = json.dumps({"sub": "sub-" + grant["user"], "preferred_username": grant["user"]}).encode()
        answer = {
            "access_token": access,
            "token_type": "bearer",
            "scope": " ".join(grant["scopes"]),
            "id_token": f"e30.{base64.urlsafe_b64encode(claims).decode().rstrip('=')}.x",
        }
        if ttl is not None:
            answer["expires_in"] = ttl
        if self.options.refresh_tokens and "offline_access" in grant["scopes"]:
            if self.options.rotate or "token" not in grant:
                grant["token"] = f"{MARK}rt-{secrets.token_hex(8)}"
            self.refresh[grant["token"]] = grant
            answer["refresh_token"] = grant["token"]
        return _json(200, answer, **{"Cache-Control": "no-store"})

    def _register(self, _: dict[str, str], body: bytes) -> Answer:
        if "dynamic" not in self.options.registrations:
            raise Refused("invalid_request", 403)
        wish = json.loads(body)
        if not all(uri.startswith(("https://", "http://localhost")) for uri in wish["redirect_uris"]):
            raise Refused("invalid_redirect_uri")
        client_id = "registered-" + secrets.token_hex(4)
        public = wish.get("token_endpoint_auth_method") == "none"
        self.options.clients[client_id] = None if public else f"{MARK}cs-{secrets.token_hex(8)}"
        answer = {**wish, "client_id": client_id}
        if not public:
            ttl = self.options.secret_ttl
            answer["client_secret"] = self.options.clients[client_id]
            answer["client_secret_expires_at"] = int(time.time()) + ttl if ttl else 0
        return _json(201, answer)

    def _revoke(self, headers: dict[str, str], body: bytes) -> Answer:
        form = dict(parse_qsl(body.decode()))
        self._authenticated(headers, form)
        grant = self.refresh.get(form["token"]) or self.access.get(form["token"])
        if grant:
            self._forget(grant["family"])
        return Answer(200)

    def _forget(self, family: str) -> None:
        self.access = {k: v for k, v in self.access.items() if v["family"] != family}
        self.refresh = {k: v for k, v in self.refresh.items() if v["family"] != family}
