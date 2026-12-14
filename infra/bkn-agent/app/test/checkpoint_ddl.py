# Copyright openbkn.ai
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The checkpointer's tables as the newest migration creates them, for the MariaDB tests."""
import re
from pathlib import Path

MIGRATIONS = Path(__file__).resolve().parents[4] / "migrations" / "bkn-agent" / "mariadb"


def _latest_init_sql() -> str:
    versions = sorted(
        (path for path in MIGRATIONS.iterdir() if (path / "init.sql").exists()),
        key=lambda path: tuple(int(part) for part in path.name.split(".")),
    )
    return (versions[-1] / "init.sql").read_text(encoding="utf-8")


def checkpoint_ddl() -> list[str]:
    statements = re.findall(
        r"create table if not exists checkpoint\w*\s*\(.*?\)[^;]*;",
        _latest_init_sql(),
        flags=re.S | re.I,
    )
    assert len(statements) == 4, statements
    return statements
