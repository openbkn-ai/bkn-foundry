# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Assembly, start-up checks and health probes. ``python -m app.main`` runs the service."""

from __future__ import annotations

import logging
import sys

import uvicorn
from fastapi import FastAPI
from sqlalchemy import text
from sqlalchemy.engine import Engine
from sqlalchemy.exc import SQLAlchemyError

from . import config, db, errors, tracing
from .routes import internal

log = logging.getLogger("bkn_connect")


def create_app(settings: config.Settings, engine: Engine) -> FastAPI:
    # No interactive documentation: the contract is docs/api/bkn-connect.
    app = FastAPI(title="bkn-connect", openapi_url=None)
    app.state.settings = settings
    app.state.engine = engine
    errors.install(app)
    tracing.install(app)
    app.include_router(internal.router())

    @app.get("/health/alive")
    def alive() -> dict[str, str]:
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
    # tracing writes the request log; uvicorn's own would include query strings.
    uvicorn.run(create_app(settings, engine), host=settings.host, port=settings.port, access_log=False)


if __name__ == "__main__":
    main()
