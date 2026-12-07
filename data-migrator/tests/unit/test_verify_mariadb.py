# Copyright openbkn.ai
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.
import logging
from unittest.mock import Mock, call, patch

import pytest
import yaml

from server.config.models import AppConfig, RDSConfig, ServiceConfig
from server.verify.executor import VerifyExecutor


@pytest.fixture
def app_config(tmp_path):
    return AppConfig(
        rds=RDSConfig("localhost", 3306, "test", "", "mariadb", "internal"),
        repo_path=str(tmp_path),
        services={"sample": ServiceConfig()},
        databases=["testdb"],
    )


def make_executor(tmp_path, app_config, primary, secondary):
    config = tmp_path / "verify.yaml"
    config.write_text(yaml.safe_dump({"mariadb": {"primary": primary, "secondary": secondary}}))
    return VerifyExecutor(app_config, logging.getLogger(__name__), str(config))


@pytest.mark.parametrize(("db_type", "port"), [
    ("mariadb", 3306), ("mysql", 3306), ("dm8", 5236), ("kdb9", 54321),
])
def test_same_target_fails_before_reset(tmp_path, app_config, db_type, port):
    config = tmp_path / "verify.yaml"
    config.write_text(yaml.safe_dump({
        "mariadb": {"primary": {"host": "primary"}, "secondary": {"host": "secondary"}},
        db_type: {
            "primary": {"host": "localhost", "port": port, "user": "a"},
            "secondary": {"host": "localhost", "port": str(port), "user": "b"},
        },
    }))
    app_config.db_types = ["mariadb"] if db_type == "mariadb" else ["mariadb", db_type]
    with patch.object(VerifyExecutor, "_reset_schema") as reset:
        with pytest.raises(ValueError, match=rf"(?i){db_type}.*primary.*secondary"):
            VerifyExecutor(app_config, logging.getLogger(__name__), str(config)).run()
        reset.assert_not_called()


def test_different_ports_on_same_host_are_allowed(tmp_path, app_config):
    config = tmp_path / "verify.yaml"
    config.write_text(yaml.safe_dump({
        "mariadb": {"primary": {"host": "primary"}, "secondary": {"host": "secondary"}},
        "dm8": {"primary": {"host": "localhost", "port": 5237}, "secondary": {"host": "localhost", "port": 5238}},
    }))
    app_config.db_types = ["mariadb", "dm8"]
    VerifyExecutor(app_config, logging.getLogger(__name__), str(config))


@pytest.mark.parametrize("db_types", [[], ["dm8"]])
def test_db_types_must_include_mariadb_before_reset(tmp_path, app_config, db_types):
    app_config.db_types = db_types
    config = tmp_path / "verify.yaml"
    config.write_text(yaml.safe_dump({
        "mariadb": {"primary": {"host": "primary"}, "secondary": {"host": "secondary"}},
        "dm8": {"primary": {"host": "dm-primary"}, "secondary": {"host": "dm-secondary"}},
    }))
    with patch.object(VerifyExecutor, "_reset_schema") as reset:
        with pytest.raises(ValueError, match="db_types must include mariadb"):
            VerifyExecutor(app_config, logging.getLogger(__name__), str(config)).run()
        reset.assert_not_called()


def test_reset_schema_includes_configured_databases(tmp_path, app_config):
    app_config.db_types = ["mariadb", "dm8"]
    config = tmp_path / "verify.yaml"
    config.write_text(yaml.safe_dump({
        "mariadb": {"primary": {"host": "primary"}, "secondary": {"host": "secondary"}},
        "dm8": {"primary": {"host": "dm-primary"}, "secondary": {"host": "dm-secondary"}},
    }))
    executor = VerifyExecutor(app_config, logging.getLogger(__name__), str(config))
    connections = [Mock() for _ in range(4)]
    with patch.object(executor, "_create_verify_rds", side_effect=connections) as create:
        executor._reset_schema()

    assert create.call_args_list == [
        call("mariadb", is_primary=True),
        call("mariadb", is_primary=False),
        call("dm8", is_primary=True),
        call("dm8", is_primary=False),
    ]
    for connection in connections:
        connection.reset_schema.assert_called_once_with(["testdb"])


TABLE = "t_policy"
COLUMN = "policy"


@pytest.mark.parametrize(("upgrade", "fresh", "error"), [
    ({}, {TABLE: {}}, "Upgrade database is missing tables: testdb.t_policy"),
    ({TABLE: {}}, {}, "Fresh-install database is missing tables: testdb.t_policy"),
    ({TABLE: {}}, {TABLE: {COLUMN: {}}}, "Upgrade database is missing columns in table testdb.t_policy: policy"),
    ({TABLE: {COLUMN: {}}}, {TABLE: {}}, "Fresh-install database is missing columns in table testdb.t_policy: policy"),
    ({TABLE: {COLUMN: {"COLUMN_TYPE": "int(11)"}}}, {TABLE: {COLUMN: {"COLUMN_TYPE": "bigint(20)"}}},
     "testdb.t_policy column policy.*COLUMN_TYPE"),
    ({TABLE: {COLUMN: {"IS_NULLABLE": "YES", "COLUMN_DEFAULT": "1"}}},
     {TABLE: {COLUMN: {"IS_NULLABLE": "NO", "COLUMN_DEFAULT": None}}},
     "testdb.t_policy column policy.*IS_NULLABLE, COLUMN_DEFAULT"),
    ({TABLE: {COLUMN: {"ORDINAL_POSITION": 1}}}, {TABLE: {COLUMN: {"ORDINAL_POSITION": 2}}}, None),
])
def test_verify_compares_mariadb_upgrade_with_fresh_install(tmp_path, app_config, upgrade, fresh, error):
    executor = make_executor(tmp_path, app_config, {"host": "primary"}, {"host": "secondary"})
    service = tmp_path / "sample" / "mariadb"
    sql_files = [("0.2.0", "init.sql", "SELECT 1;"),
                 ("0.2.1", "01-upgrade.sql", "SELECT 2;"),
                 ("0.2.1", "init.sql", "SELECT 3;")]
    for version, name, sql in sql_files:
        directory = service / version
        directory.mkdir(parents=True, exist_ok=True)
        (directory / name).write_text(sql)

    primary = Mock()
    secondary = Mock()
    for db, tables in [(primary, upgrade), (secondary, fresh)]:
        db.list_tables_by_db.return_value = list(tables)
        db.get_table_columns.side_effect = lambda _, table, tables=tables: tables[table]
    with patch.object(executor, "_create_verify_rds", side_effect=lambda _, is_primary: primary if is_primary else secondary):
        if error:
            with pytest.raises(ValueError, match=error):
                executor.run()
        else:
            executor.run()

    assert [c.args[0] for c in primary.run_sql.call_args_list] == [["SELECT 1;"], ["SELECT 2;"]]
    secondary.run_sql.assert_called_once_with(["SELECT 3;"])
    primary.list_tables_by_db.assert_called_once_with("testdb")
    secondary.list_tables_by_db.assert_called_once_with("testdb")
