# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""``python -m tests.mock_provider``: the two servers as one process, for other services to use.

The MCP server is at ``<address>/mcp``, the authorization server at ``<address>/idp``. OAuth needs
HTTPS: give a certificate with ``--cert`` and ``--key``, or ``--http`` behind something that adds it.
"""

from __future__ import annotations

import argparse
import json
import ssl
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Lock

from .provider import Provider


def _fetch(url: str) -> dict:
    # The platform's certificate may be self-signed as well.
    context = ssl._create_unverified_context()
    with urllib.request.urlopen(url, timeout=10, context=context) as answer:
        return json.load(answer)


def serve(provider: Provider, address: str, port: int, bind: str = "0.0.0.0") -> ThreadingHTTPServer:
    lock = Lock()

    class Handler(BaseHTTPRequestHandler):
        def handle_any(self) -> None:
            body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
            headers = {name.lower(): value for name, value in self.headers.items()}
            with lock:
                answer = provider.answer(self.command, address + self.path, headers, body)
            self.send_response(answer.status)
            for name, value in answer.headers.items():
                self.send_header(name, value)
            self.send_header("Content-Length", str(len(answer.body)))
            self.end_headers()
            self.wfile.write(answer.body)

        do_GET = do_POST = do_PUT = do_DELETE = handle_any

        def log_request(self, code="-", size="-") -> None:
            # Without the query: it can have a code or a state.
            self.log_message("%s %s %s", self.command, self.path.partition("?")[0], code)

    return ThreadingHTTPServer((bind, port), Handler)


def main() -> None:
    options = argparse.ArgumentParser(prog="python -m tests.mock_provider")
    options.add_argument("--address", required=True, help="as others reach it: https://mock.example.com:9443")
    options.add_argument("--port", type=int, default=9443)
    options.add_argument("--cert")
    options.add_argument("--key")
    options.add_argument("--http", action="store_true", help="serve without TLS")
    given = options.parse_args()
    if not given.http and not (given.cert and given.key):
        options.error("--cert and --key, or --http")
    address = given.address.rstrip("/")
    server = serve(Provider(f"{address}/mcp", f"{address}/idp", fetch=_fetch), address, given.port)
    if not given.http:
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(given.cert, given.key)
        server.socket = context.wrap_socket(server.socket, server_side=True)
    print(f"MCP server {address}/mcp, options at {address}/control", flush=True)
    server.serve_forever()


if __name__ == "__main__":
    main()
