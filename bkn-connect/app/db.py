# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The tables, and what the service needs from the database at start.

They are created by data-migrator from ``migrations/bkn-connect``; this module only describes them.
Times are UTC without a time zone.
"""

from __future__ import annotations

from collections.abc import Callable
from datetime import UTC, datetime

from sqlalchemy import (
    BigInteger,
    Boolean,
    Column,
    Connection,
    DateTime,
    Index,
    MetaData,
    String,
    Table,
    Text,
    UniqueConstraint,
    create_engine,
    func,
    inspect,
)
from sqlalchemy.dialects import mysql
from sqlalchemy.engine import URL, Engine
from sqlalchemy.exc import OperationalError
from sqlalchemy.sql import ColumnElement

metadata = MetaData()

# Microseconds, as the columns have; the plain type would round to seconds.
Time = DateTime().with_variant(mysql.DATETIME(fsp=6), "mysql", "mariadb")
PROD = "prod"


def utcnow() -> datetime:
    return datetime.now(UTC).replace(tzinfo=None)


def rejected() -> ColumnElement:
    """For ``f_rejected_at``, which tells since when it is rejected: now, unless it is already."""
    return func.coalesce(connection_env.c.f_rejected_at, utcnow())


def time_text(value: datetime | None) -> str | None:
    """Always with three decimals, so that the texts sort like the times."""
    return value and value.replace(tzinfo=UTC).isoformat(timespec="milliseconds").replace("+00:00", "Z")


connection = Table(
    "t_connection",
    metadata,
    Column("f_connection_id", String(40), primary_key=True),
    Column("f_type", String(16), nullable=False),
    Column("f_name", String(255), nullable=False),
    Column("f_auth_type", String(32), nullable=False),
    Column("f_idempotency_key", String(128), nullable=False),
    Column("f_created_by", String(128), nullable=False),
    Column("f_created_at", Time, nullable=False),
    Column("f_updated_by", String(128), nullable=False),
    Column("f_updated_at", Time, nullable=False),
    UniqueConstraint("f_idempotency_key", name="uq_connection_idempotency"),
)

connection_env = Table(
    "t_connection_env",
    metadata,
    Column("f_connection_id", String(40), primary_key=True),
    Column("f_env", String(16), primary_key=True, default=PROD),
    Column("f_address", String(2048), nullable=False),
    Column("f_verify_tls", Boolean, nullable=False, default=True),
    Column("f_oauth", Text),
    Column("f_static_items", Text),
    Column("f_secret", Text),
    Column("f_key_id", String(32)),
    Column("f_generation", BigInteger, nullable=False, default=0),
    Column("f_rejected_at", Time),
    Column("f_tested_at", Time),
    Column("f_test_error", String(32)),
    Column("f_updated_by", String(128), nullable=False),
    Column("f_updated_at", Time, nullable=False),
)

connection_grant = Table(
    "t_connection_grant",
    metadata,
    Column("f_grant_id", String(40), primary_key=True),
    Column("f_connection_id", String(40), nullable=False),
    Column("f_env", String(16), nullable=False, default=PROD),
    Column("f_holder", String(140), nullable=False),
    Column("f_status", String(16), nullable=False),
    Column("f_reason", String(32)),
    Column("f_generation", BigInteger, nullable=False),
    Column("f_secret", Text),
    Column("f_key_id", String(32)),
    Column("f_scopes", Text),
    Column("f_needed_scopes", Text),
    Column("f_account", String(255)),
    Column("f_expires_at", Time),
    Column("f_lock_until", Time),
    Column("f_authorized_by", String(128), nullable=False),
    Column("f_authorized_at", Time, nullable=False),
    Column("f_last_used_at", Time),
    UniqueConstraint("f_connection_id", "f_env", "f_holder", name="uq_connection_grant"),
    Index("idx_connection_grant_holder", "f_holder"),
)

connection_ref = Table(
    "t_connection_ref",
    metadata,
    Column("f_connection_id", String(40), primary_key=True),
    Column("f_env", String(16), primary_key=True, default=PROD),
    Column("f_service", String(64), primary_key=True),
    Column("f_resource_type", String(32), primary_key=True),
    Column("f_resource_id", String(128), primary_key=True),
    Column("f_slot", String(16), primary_key=True),
    Column("f_created_at", Time, nullable=False),
    Index("idx_connection_ref_resource", "f_service", "f_resource_type", "f_resource_id"),
)

connection_notice = Table(
    "t_connection_notice",
    metadata,
    Column("f_dedup_key", String(191), primary_key=True),
    Column("f_connection_id", String(40), nullable=False),
    Column("f_env", String(16), nullable=False, default=PROD),
    Column("f_holder", String(140), nullable=False),
    Column("f_created_at", Time, nullable=False),
    Column("f_published_at", Time),
    Index("idx_connection_notice_holder", "f_connection_id", "f_env", "f_holder"),
)


def connect(url: URL) -> Engine:
    # Parameters stay out of error messages: they carry ciphertext and account names.
    return create_engine(url, pool_pre_ping=True, pool_recycle=1800, hide_parameters=True)


# Lock wait timeout, deadlock: the transaction was rolled back and can be run again.
_TRY_AGAIN = (1205, 1213)


def transaction[T](engine: Engine, work: Callable[[Connection], T]) -> T:
    for retry in (True, True, False):
        try:
            with engine.begin() as c:
                return work(c)
        except OperationalError as exc:
            code = exc.orig.args[0] if exc.orig and exc.orig.args else None
            if not retry or code not in _TRY_AGAIN:
                raise


def missing_tables(engine: Engine) -> list[str]:
    existing = set(inspect(engine).get_table_names())
    return [name for name in metadata.tables if name not in existing]
