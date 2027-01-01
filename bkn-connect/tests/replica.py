# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""``python -m tests.replica <port>``: the service as a process of its own.

It uses the schema named by ``BKN_CONNECT_TEST_DSN``. All that goes out ends at ``<port>`` of this
machine, whatever its address was. Prints the port it listens on.
"""

import logging
import os
import socket
import sys

import httpx
import uvicorn

from app import audit, config, db
from app.main import create_app
from app.notices import Notices
from app.outbound import Outbound
from app.peers import Peers

from .conftest import DSN


class Local(httpx.AsyncHTTPTransport):
    def __init__(self, port: int):
        super().__init__()
        self.port = port

    async def handle_async_request(self, request):
        request.url = request.url.copy_with(scheme="http", host="127.0.0.1", port=self.port)
        return await super().handle_async_request(request)


def resolve(host, port, **_):
    return [(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("203.0.113.7", port))]


def main() -> None:
    logging.basicConfig(level=logging.DEBUG)
    settings = config.load()
    peers = Peers(settings.hydra_admin_url, settings.safe_url)
    outbound = Outbound(settings.internal_hosts, resolve, Local(int(sys.argv[1])))
    engine = db.connect(os.environ[DSN])
    notices = Notices(engine, peers, settings.notify_url)
    app = create_app(settings, engine, peers, audit.connect(settings.audit, peers), outbound, notices)
    listening = socket.create_server(("127.0.0.1", 0))
    print(listening.getsockname()[1], flush=True)
    uvicorn.Server(uvicorn.Config(app, access_log=False)).run(sockets=[listening])


if __name__ == "__main__":
    main()
