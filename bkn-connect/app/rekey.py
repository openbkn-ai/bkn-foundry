# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""``python -m app.rekey``: encrypt every stored credential with the first key.

To be run while the service runs, after the new key has been put first. Each row is handled in its own
transaction, so the command can be stopped and started again, and a credential that is replaced
meanwhile is kept. Ends with the rows that still use another key: as long as there are any, that key
has to stay.
"""

from __future__ import annotations

import logging
import sys
from collections.abc import Callable

from sqlalchemy import Connection, Table, func, select, update
from sqlalchemy.engine import Engine, Row

from . import config, db
from .crypto import KeyRing, SecretKeyError, env_aad, grant_aad

log = logging.getLogger("bkn_connect")

AAD: dict[Table, Callable[[Row], str]] = {
    db.connection_env: lambda r: env_aad(r.f_connection_id, r.f_env),
    db.connection_grant: lambda r: grant_aad(r.f_connection_id, r.f_env, r.f_holder),
}


def rekey(engine: Engine, keys: KeyRing) -> tuple[int, dict[str, int]]:
    """How many rows were encrypted again, and how many are left for each other key id."""
    done = 0
    for table, aad in AAD.items():
        other_key = (table.c.f_secret.is_not(None), table.c.f_key_id != keys.current)
        with engine.connect() as c:
            rows = c.execute(select(*table.primary_key).where(*other_key)).all()
        for row in rows:
            this = [column == value for column, value in zip(table.primary_key, row, strict=True)]
            done += db.transaction(engine, lambda c, t=table, a=aad, w=this: _rekey_row(c, t, a, w, keys))
    left: dict[str, int] = {}
    with engine.connect() as c:
        for table in AAD:
            count = select(table.c.f_key_id, func.count()).where(
                table.c.f_secret.is_not(None), table.c.f_key_id != keys.current
            )
            for kid, rows_left in c.execute(count.group_by(table.c.f_key_id)):
                left[kid] = left.get(kid, 0) + rows_left
    return done, left


def _rekey_row(c: Connection, table: Table, aad: Callable[[Row], str], this: list, keys: KeyRing) -> int:
    # Locked: a replacement saved in between must not be overwritten with the old credential.
    row = c.execute(select(table).where(*this).with_for_update()).one_or_none()
    if row is None or row.f_secret is None or row.f_key_id == keys.current:
        return 0
    try:
        values = keys.decrypt(row.f_key_id, row.f_secret, aad(row))
    except SecretKeyError as exc:
        log.error("connection %s in %s is left as it is: %s", row.f_connection_id, table.name, exc)
        return 0
    kid, secret = keys.encrypt(values, aad(row))
    c.execute(update(table).where(*this).values(f_key_id=kid, f_secret=secret))
    return 1


def main() -> None:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    try:
        settings = config.load()
    except config.ConfigError as exc:
        log.error("%s", exc)
        sys.exit(1)
    keys = settings.secret_keys
    done, left = rekey(db.connect(settings.database), keys)
    log.info("%d credentials encrypted with key %s", done, keys.current)
    for kid, count in sorted(left.items()):
        hint = "keep it" if kid in keys else "it is not configured"
        log.error("%d credentials still use key %s: %s", count, kid, hint)
    sys.exit(1 if left else 0)


if __name__ == "__main__":
    main()
