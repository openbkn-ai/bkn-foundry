# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.
"""Eval tables must be available on fresh installs and upgrades."""

import logging
import os
from pathlib import Path
import re

import pytest

from server.config.models import AppConfig, RDSConfig, ServiceConfig
from server.migrate.script_selector import ScriptSelector


ROOT = Path(__file__).resolve().parents[2]
SNAPSHOT = ROOT / "migrations/bkn-backend/mariadb/0.2.2/init.sql"
UPGRADE = SNAPSHOT.with_name("06-eval-tables.sql")
# AFTER_EVAL are the upgrade scripts of the version after the eval tables; the
# last of them ends an upgrade.
AFTER_EVAL = [
    SNAPSHOT.with_name("07-kn-event-classes.sql"),
    SNAPSHOT.with_name("08-kn-event-recognition-actions.sql"),
    SNAPSHOT.with_name("09-kn-event-handling.sql"),
    SNAPSHOT.with_name("10-kn-event-handlings-escalation.sql"),
]
BACKEND = ROOT / "migrations/bkn-backend/mariadb"


def _version_key(path):
    return tuple(int(part) for part in path.name.split("."))


VERSIONS = sorted(
    (path for path in BACKEND.iterdir() if path.is_dir() and re.fullmatch(r"\d+\.\d+\.\d+", path.name)),
    key=_version_key,
)
# NEWEST is the version a fresh install and a finished upgrade end at; versions
# after the eval tables only add scripts of their own.
NEWEST = VERSIONS[-1]
LATER_SCRIPTS = [
    script
    for version in VERSIONS if _version_key(version) > _version_key(SNAPSHOT.parent)
    for script in sorted(version.glob("[0-9][0-9]-*.sql"))
]
LATEST = (LATER_SCRIPTS or AFTER_EVAL)[-1]
EVAL_TABLES = {
    "t_bkn_eval_trial_request",
    "t_bkn_eval_suite",
    "t_bkn_eval_suite_version",
    "t_bkn_eval_case",
    "t_bkn_eval_case_version",
    "t_bkn_eval_run",
    "t_bkn_eval_run_credential",
    "t_bkn_eval_case_run",
    "t_bkn_eval_assertion_result",
    "t_bkn_eval_finding",
    "t_bkn_eval_job",
    "t_bkn_eval_case_draft",
    "t_bkn_eval_gold_access_audit",
    "t_bkn_eval_template_config",
    "t_bkn_eval_template_config_version",
    "t_bkn_eval_run_result_revision",
    "t_bkn_eval_target_scan",
    "t_bkn_eval_generation_plan",
    "t_bkn_eval_generation_job",
    "t_bkn_eval_case_candidate",
    "t_bkn_eval_template_grant",
    "t_bkn_eval_template_origin",
    "t_bkn_eval_case_state",
    "t_bkn_eval_run_plan",
    "t_bkn_eval_run_plan_authorization",
    "t_bkn_eval_overview_scope",
    "t_bkn_eval_root_cause_analysis",
}


@pytest.mark.parametrize("installed_version,last_script", [
    ("0.2.1", ""),
    ("0.2.2", "0.2.2/05-kn-event-rule-checks.sql"),
])
def test_backend_upgrade_selects_eval_tables(installed_version, last_script):
    config = AppConfig(
        rds=RDSConfig("", 3306, "", "", "mariadb", "internal"),
        repo_path=str(ROOT / "migrations"),
    )
    scripts, version, pending = ScriptSelector(config, logging.getLogger(__name__)).select_upgrade_scripts(
        "bkn-backend", installed_version, last_script,
    )
    assert pending
    assert version == NEWEST.name
    selected = [Path(path) for _, paths in scripts for path in paths]
    assert UPGRADE in selected
    assert SNAPSHOT not in selected
    if installed_version == "0.2.2":
        assert selected == [UPGRADE, *AFTER_EVAL, *LATER_SCRIPTS]
    completed, _, pending = ScriptSelector(config, logging.getLogger(__name__)).select_upgrade_scripts(
        "bkn-backend", NEWEST.name, f"{LATEST.parent.name}/{LATEST.name}",
    )
    assert completed == []
    assert not pending


def test_eval_upgrade_matches_snapshot_and_preserves_existing_tables():
    pattern = r"CREATE TABLE IF NOT EXISTS t_bkn_eval_\w+\s*\(.*?\) ENGINE[^;]+;"
    expected = re.findall(pattern, SNAPSHOT.read_text(), re.S)
    upgrade = UPGRADE.read_text()
    assert len(expected) == len(EVAL_TABLES)
    assert re.findall(pattern, upgrade, re.S) == expected
    # Only additive, retry-safe DDL may run against manually repaired databases.
    statements = re.sub(r"--[^\n]*", "", upgrade).split(";")
    assert [statement.strip() for statement in statements if statement.strip()] == [
        "USE openbkn", *[statement.removesuffix(";") for statement in expected],
    ]


def test_backend_fresh_install_selects_snapshot_with_all_eval_tables():
    config = AppConfig(
        rds=RDSConfig("", 3306, "", "", "mariadb", "internal"),
        services={"bkn-backend": ServiceConfig()},
        repo_path=str(ROOT / "migrations"),
    )
    path, version = ScriptSelector(config, logging.getLogger(__name__)).find_init_sql("bkn-backend")
    assert Path(path) == NEWEST / "init.sql"
    assert version == NEWEST.name
    tables = set(re.findall(r"CREATE TABLE(?: IF NOT EXISTS)? (t_bkn_eval_\w+)", Path(path).read_text()))
    assert tables == EVAL_TABLES


def test_eval_initialization_is_schema_only_without_private_initializer_marker():
    snapshot = SNAPSHOT.read_text()
    assert "USE openbkn;" in snapshot
    assert "t_bkn_eval_schema" not in snapshot
    assert not re.search(r"INSERT\s+INTO\s+t_bkn_eval_", snapshot, re.I)
    assert "t_bkn_eval_run_plan_authorization" in snapshot
    assert "description_snapshot VARCHAR(1000) NOT NULL" in snapshot


@pytest.mark.parametrize("schema", [SNAPSHOT, UPGRADE])
def test_eval_foreign_keys_reference_tables_created_earlier(schema):
    snapshot = schema.read_text()
    created = set()
    for table, body in re.findall(
        r"CREATE TABLE(?: IF NOT EXISTS)? (t_bkn_eval_\w+)\s*\((.*?)\) ENGINE[^;]+;",
        snapshot, re.S,
    ):
        references = set(re.findall(r"REFERENCES (t_bkn_eval_\w+)", body))
        assert references <= created, f"{table} references tables not yet initialized"
        assert "PRIMARY KEY" in body
        created.add(table)
    assert created == EVAL_TABLES


def test_eval_table_collations_do_not_depend_on_server_defaults():
    definitions = re.findall(
        r"CREATE TABLE(?: IF NOT EXISTS)? (t_bkn_eval_\w+)\s*\(.*?\) ENGINE([^;]+);",
        SNAPSHOT.read_text(), re.S,
    )
    assert {table for table, _ in definitions} == EVAL_TABLES
    for table, options in definitions:
        assert re.search(r"\bCOLLATE\s*=\s*utf8mb4_bin\b", options, re.I), table


def test_community_migrator_initializes_eval_in_fresh_mariadb():
    """Opt in only against a disposable, empty MariaDB service (as in CI)."""
    host = os.environ.get("EVAL_FRESH_INSTALL_DB_HOST")
    if not host:
        pytest.skip("EVAL_FRESH_INSTALL_DB_HOST is not configured")

    import rdsdriver
    from server.migrate.executor import MigrationExecutor

    rds = RDSConfig(
        host, int(os.environ.get("EVAL_FRESH_INSTALL_DB_PORT", "3306")),
        os.environ["EVAL_FRESH_INSTALL_DB_USER"], os.environ["EVAL_FRESH_INSTALL_DB_PASSWORD"],
        "mariadb", "internal",
    )
    connection = rdsdriver.connect(
        host=rds.host, port=rds.port, user=rds.user, password=rds.password,
        connect_timeout=5, autocommit=True, cursorclass=rdsdriver.DictCursor,
    )
    try:
        with connection.cursor() as cursor:
            cursor.execute("SELECT table_name FROM information_schema.tables WHERE table_schema = 'openbkn'")
            assert not cursor.fetchall(), "This test requires an empty disposable database"

        config = AppConfig(
            rds=rds, services={"bkn-backend": ServiceConfig()}, databases=["openbkn"],
            repo_path=str(ROOT / "migrations"),
        )
        MigrationExecutor(config, logging.getLogger(__name__)).run()

        with connection.cursor() as cursor:
            cursor.execute("SELECT table_name AS name FROM information_schema.tables "
                           "WHERE table_schema = 'openbkn' AND LEFT(table_name, 11) = 't_bkn_eval_'")
            assert {row["name"] for row in cursor.fetchall()} == EVAL_TABLES
            cursor.execute("SELECT table_name AS name, table_collation AS collation "
                           "FROM information_schema.tables WHERE table_schema = 'openbkn' "
                           "AND LEFT(table_name, 11) = 't_bkn_eval_'")
            assert {row["name"]: row["collation"] for row in cursor.fetchall()} == {
                table: "utf8mb4_bin" for table in EVAL_TABLES
            }
            for table in sorted(EVAL_TABLES):
                cursor.execute(f"SELECT COUNT(*) AS rows_count FROM openbkn.`{table}`")
                assert cursor.fetchone()["rows_count"] == 0
            cursor.execute("SELECT f_installed_version AS version FROM deploy.t_schema_migration_task "
                           "WHERE f_service_name = 'bkn-backend'")
            assert cursor.fetchone()["version"] == NEWEST.name
    finally:
        connection.close()
