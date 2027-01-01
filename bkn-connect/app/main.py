# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Assembly, start-up checks and health probes. ``python -m app.main`` runs the service."""

from __future__ import annotations

import logging
import sys
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager

import uvicorn
from fastapi import FastAPI
from sqlalchemy import text
from sqlalchemy.engine import Engine
from sqlalchemy.exc import SQLAlchemyError

from . import audit, config, daily, db, errors, notices, tracing
from .outbound import Outbound
from .peers import Peers
from .routes import internal, oauth, public

log = logging.getLogger("bkn_connect")


def create_app(
    settings: config.Settings,
    engine: Engine,
    peers: Peers,
    auditor: audit.Audit,
    outbound: Outbound,
    notifier: notices.Notices,
) -> FastAPI:
    @asynccontextmanager
    async def running(_: FastAPI) -> AsyncIterator[None]:
        end_daily = daily.start(engine, peers, notifier)
        yield
        notifier.close()
        end_daily()
        auditor.close()
        peers.close()

    # No interactive documentation: the contract is docs/api/bkn-connect.
    app = FastAPI(title="bkn-connect", openapi_url=None, lifespan=running)
    app.state.settings = settings
    app.state.engine = engine
    app.state.peers = peers
    app.state.audit = auditor
    app.state.outbound = outbound
    app.state.notices = notifier
    errors.install(app)
    tracing.install(app)
    app.include_router(internal.router())
    app.include_router(public.router())
    app.include_router(oauth.router())
    app.include_router(oauth.open_router())

    @app.get("/health/alive")
    async def alive() -> dict[str, str]:
        # Asynchronous: it needs no thread. All of them may be waiting for a slow authorization server,
        # and to restart the process would not help.
        return {"status": "ok"}

    @app.get("/health/ready")
    def ready() -> dict[str, str]:
        try:
            with engine.connect() as c:
                c.execute(text("SELECT 1"))
        except SQLAlchemyError:
            raise errors.RequestError(
                503, "DATABASE_UNAVAILABLE", "The database cannot be reached."
            ) from None
        return {"status": "ok"}

    return app


def check_tables(engine: Engine) -> None:
    """Refuse to start without the tables.

    data-migrator skips a service name it does not know without an error, so an old migrator image
    or an old list of services would otherwise show up only as failing requests.
    """
    try:
        missing = db.missing_tables(engine)
    except SQLAlchemyError as exc:
        raise config.ConfigError(f"the database cannot be read: {type(exc).__name__}") from None
    if missing:
        raise config.ConfigError(
            f"tables are missing: {', '.join(missing)}. They are created by data-migrator's service "
            "'bkn-connect': run the data-migrator of this release with that service in its list"
        )


def main() -> None:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    try:
        settings = config.load()
        engine = db.connect(settings.database)
        check_tables(engine)
    except config.ConfigError as exc:
        log.error("bkn-connect cannot start: %s", exc)
        sys.exit(1)
    log.setLevel(settings.log_level)
    # One line for each request to Hydra, bkn-safe and bkn-notify, otherwise.
    logging.getLogger("httpx").setLevel(logging.WARNING)
    peers = Peers(settings.hydra_admin_url, settings.safe_url)
    auditor = audit.connect(settings.audit, peers)
    notifier = notices.connect(engine, peers, settings.notify_url)
    app = create_app(settings, engine, peers, auditor, Outbound(settings.internal_hosts), notifier)
    # tracing writes the request log; uvicorn's own would include query strings.
    uvicorn.run(app, host=settings.host, port=settings.port, access_log=False)


if __name__ == "__main__":
    main()
