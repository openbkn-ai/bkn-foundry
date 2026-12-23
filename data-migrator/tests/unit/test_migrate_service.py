#!/usr/bin/env python3
# -*- coding: utf-8 -*-
# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.
"""MigrationExecutor 高层流程单元测试

覆盖：_migrate_service 路由、_install_service、_upgrade_service、按清单筛选迁移项、失败中断与恢复
"""
import logging
import pytest
from unittest.mock import MagicMock, patch, call

from server.config.loader import load_config
from server.migrate.executor import MigrationExecutor
from server.migrate.script_selector import ScriptSelector
from server.migrate.task_manager import TaskStatus


def make_executor():
    executor = MigrationExecutor.__new__(MigrationExecutor)
    executor.logger = MagicMock()
    executor.task_mgr = MagicMock()
    executor.history_mgr = MagicMock()
    executor.script_selector = MagicMock()
    executor._execute_sql_list_with_idempotency = MagicMock()
    executor._execute_upgrade_files = MagicMock()
    return executor


# ──────────────────────────────────────────────
# _migrate_service 路由
# ──────────────────────────────────────────────

class TestMigrateServiceRouting:
    def test_no_task_record_calls_install(self):
        executor = make_executor()
        executor.task_mgr.select_task.return_value = None
        executor._install_service = MagicMock()
        executor._upgrade_service = MagicMock()

        executor._migrate_service("svc")

        executor._install_service.assert_called_once_with("svc")
        executor._upgrade_service.assert_not_called()

    def test_existing_task_record_calls_upgrade(self):
        executor = make_executor()
        executor.task_mgr.select_task.return_value = {
            "f_installed_version": "1.0.0",
            "f_script_file_name": "1.0.0/init.sql",
        }
        executor._install_service = MagicMock()
        executor._upgrade_service = MagicMock()

        executor._migrate_service("svc")

        executor._upgrade_service.assert_called_once()
        executor._install_service.assert_not_called()

    def test_upgrade_receives_task_record(self):
        task_record = {"f_installed_version": "1.1.0", "f_script_file_name": "1.1.0/02-x.sql"}
        executor = make_executor()
        executor.task_mgr.select_task.return_value = task_record
        executor._install_service = MagicMock()
        executor._upgrade_service = MagicMock()

        executor._migrate_service("svc")

        executor._upgrade_service.assert_called_once_with("svc", task_record)


# ──────────────────────────────────────────────
# _install_service
# ──────────────────────────────────────────────

class TestInstallService:
    def test_no_init_sql_fails_without_checkpoint(self):
        executor = make_executor()
        executor.script_selector.find_init_sql.side_effect = FileNotFoundError("svc/mariadb/1.0.0/init.sql")

        with pytest.raises(FileNotFoundError, match="svc/mariadb/1.0.0/init.sql"):
            executor._install_service("svc")

        executor.task_mgr.insert_task.assert_not_called()
        executor.history_mgr.record.assert_not_called()

    def test_success_inserts_task_with_correct_args(self, tmp_path):
        init_path = str(tmp_path / "init.sql")
        open(init_path, "w").close()
        executor = make_executor()
        executor.script_selector.find_init_sql.return_value = (init_path, "1.0.0")
        executor.script_selector.find_latest_script.return_value = None

        with patch("server.migrate.executor.parse_sql_file", return_value=["CREATE TABLE..."]):
            executor._install_service("svc")

        executor.task_mgr.insert_task.assert_called_once_with(
            service_name="svc",
            installed_version="1.0.0",
            target_version="1.0.0",
            script_file_name="1.0.0/init.sql",
        )

    def test_checkpoint_is_latest_script_init_sql_holds(self, tmp_path):
        """init.sql 已含本版本全部脚本：断点记到编号最大的脚本，之后追加的脚本升级时才会执行"""
        init_path = str(tmp_path / "init.sql")
        open(init_path, "w").close()
        executor = make_executor()
        executor.script_selector.find_init_sql.return_value = (init_path, "1.0.0")
        executor.script_selector.find_latest_script.return_value = "02-b.sql"

        with patch("server.migrate.executor.parse_sql_file", return_value=["CREATE TABLE..."]):
            executor._install_service("svc")

        executor.script_selector.find_latest_script.assert_called_once_with("svc", "1.0.0")
        assert executor.task_mgr.insert_task.call_args.kwargs["script_file_name"] == "1.0.0/02-b.sql"
        # 历史表记的仍是实际执行的 init.sql
        assert executor.history_mgr.record.call_args.kwargs["script_file_name"] == "1.0.0/init.sql"

    def test_success_records_history_success(self, tmp_path):
        init_path = str(tmp_path / "init.sql")
        open(init_path, "w").close()
        executor = make_executor()
        executor.script_selector.find_init_sql.return_value = (init_path, "1.0.0")

        with patch("server.migrate.executor.parse_sql_file", return_value=[]):
            executor._install_service("svc")

        success_calls = [
            c for c in executor.history_mgr.record.call_args_list
            if c.kwargs.get("status") == TaskStatus.SUCCESS
        ]
        assert len(success_calls) == 1
        assert success_calls[0].kwargs["script_file_name"] == "1.0.0/init.sql"

    def test_failure_does_not_insert_task(self, tmp_path):
        init_path = str(tmp_path / "init.sql")
        open(init_path, "w").close()
        executor = make_executor()
        executor.script_selector.find_init_sql.return_value = (init_path, "1.0.0")
        executor._execute_sql_list_with_idempotency.side_effect = Exception("syntax error")

        with patch("server.migrate.executor.parse_sql_file", return_value=["BAD SQL"]):
            with pytest.raises(Exception):
                executor._install_service("svc")

        executor.task_mgr.insert_task.assert_not_called()

    def test_failure_records_history_failed(self, tmp_path):
        init_path = str(tmp_path / "init.sql")
        open(init_path, "w").close()
        executor = make_executor()
        executor.script_selector.find_init_sql.return_value = (init_path, "1.0.0")
        executor._execute_sql_list_with_idempotency.side_effect = Exception("fail")

        with patch("server.migrate.executor.parse_sql_file", return_value=[]):
            with pytest.raises(Exception):
                executor._install_service("svc")

        call_kwargs = executor.history_mgr.record.call_args.kwargs
        assert call_kwargs["status"] == TaskStatus.FAILED
        assert call_kwargs["script_file_name"] == "1.0.0/init.sql"

    def test_failure_reraises_exception(self, tmp_path):
        init_path = str(tmp_path / "init.sql")
        open(init_path, "w").close()
        executor = make_executor()
        executor.script_selector.find_init_sql.return_value = (init_path, "1.0.0")
        executor._execute_sql_list_with_idempotency.side_effect = Exception("conn lost")

        with patch("server.migrate.executor.parse_sql_file", return_value=[]):
            with pytest.raises(Exception, match="init.sql"):
                executor._install_service("svc")


# ──────────────────────────────────────────────
# _upgrade_service
# ──────────────────────────────────────────────

class TestUpgradeService:
    def _task_record(self, installed="1.0.0", last_script="1.0.0/init.sql"):
        return {"f_installed_version": installed, "f_script_file_name": last_script}

    def test_no_scripts_skips_execute(self):
        executor = make_executor()
        executor.script_selector.select_upgrade_scripts.return_value = ([], "1.0.0", False)

        executor._upgrade_service("svc", self._task_record())

        executor._execute_upgrade_files.assert_not_called()

    def test_has_scripts_calls_execute_upgrade_files(self):
        upgrade_files = [("1.1.0", ["/path/01-a.sql"])]
        executor = make_executor()
        executor.script_selector.select_upgrade_scripts.return_value = (upgrade_files, "1.1.0", True)

        executor._upgrade_service("svc", self._task_record("1.0.0", "1.0.0/init.sql"))

        executor._execute_upgrade_files.assert_called_once_with(
            "svc", upgrade_files, "1.1.0", "1.0.0/init.sql"
        )

    def test_passes_installed_version_and_checkpoint_to_selector(self):
        executor = make_executor()
        executor.script_selector.select_upgrade_scripts.return_value = ([], "1.1.0", False)

        executor._upgrade_service("svc", self._task_record(installed="1.1.0", last_script="1.1.0/02-b.sql"))

        executor.script_selector.select_upgrade_scripts.assert_called_once_with(
            "svc", "1.1.0", "1.1.0/02-b.sql"
        )


def make_core_ee_executor(tmp_path, selected):
    config_path = tmp_path / "config.yaml"
    config_path.write_text("services:\n  core: {}\n  ee: {}\n")
    executor = MigrationExecutor.__new__(MigrationExecutor)
    executor.logger = MagicMock()
    executor.app_config = load_config(str(config_path), selected, logging.getLogger(__name__))
    executor.app_config.repo_path = str(tmp_path)
    executor.script_selector = ScriptSelector(executor.app_config, executor.logger)
    executor.task_mgr = MagicMock()
    executor.history_mgr = MagicMock()
    executor._ensure_deploy_tables = MagicMock()
    executor._handle_renamed_services = MagicMock()
    executor._ensure_databases_exist = MagicMock()
    return executor


@pytest.mark.parametrize("prior_checkpoint", [None, {
    "f_installed_version": "0.2.1", "f_script_file_name": "0.2.1/init.sql",
}])
def test_missing_directory_stops_remaining_services(tmp_path, prior_checkpoint):
    executor = make_core_ee_executor(tmp_path, None)
    executor.task_mgr.select_task.return_value = prior_checkpoint

    with pytest.raises(SystemExit) as failure:
        executor.run()

    assert failure.value.code == 1
    assert str(tmp_path / "core" / "mariadb") in executor.logger.error.call_args.args[0]
    executor.task_mgr.select_task.assert_called_once_with("core")
    executor.task_mgr.insert_task.assert_not_called()
    executor.task_mgr.record_script_done.assert_not_called()
    executor.task_mgr.record_version_done.assert_not_called()


@pytest.mark.parametrize("first_selection, first_services, remaining_services", [
    (None, ["core", "ee"], []),
    ([], ["core", "ee"], []),
    (["core"], ["core"], ["ee"]),
    (["ee"], ["ee"], ["core"]),
    (["ee", "core"], ["core", "ee"], []),
])
def test_manifest_order_and_independent_upgrade_checkpoints(
    tmp_path, first_selection, first_services, remaining_services,
):
    checkpoints = {}
    for name in ["core", "ee"]:
        checkpoints[name] = {"f_installed_version": "0.2.0", "f_script_file_name": "0.2.0/init.sql"}
        for version in ["0.2.1", "0.2.2"]:
            directory = tmp_path / name / "mariadb" / version
            directory.mkdir(parents=True)
            (directory / "01-add.sql").touch()

    def record_script(name, script):
        checkpoints[name]["f_script_file_name"] = script

    def record_version(name, version, target):
        checkpoints[name]["f_installed_version"] = version

    runs = []
    for selected in [first_selection, None]:
        executor = make_core_ee_executor(tmp_path, selected)
        executor.task_mgr.select_task.side_effect = checkpoints.get
        executor.task_mgr.record_script_done.side_effect = record_script
        executor.task_mgr.record_version_done.side_effect = record_version
        executor._run_script = MagicMock()
        executor.run()
        runs.append(executor.task_mgr.record_script_done.call_args_list)

    for calls, expected_services in zip(runs, [first_services, remaining_services]):
        assert calls == [
            call(name, f"{version}/01-add.sql")
            for name in expected_services
            for version in ["0.2.1", "0.2.2"]
        ]


def test_legacy_init_recovery_checks_existing_steps_and_resumes(tmp_path):
    executor = make_core_ee_executor(tmp_path, None)
    config_path = tmp_path / "config.yaml"
    config_path.write_text("""
services:
  svc:
    legacy_init_recovery:
      "0.3.0":
        01-applied.sql: SELECT 1 AS applied
        02-missing.sql: SELECT 0 AS applied
""")
    executor.app_config = load_config(str(config_path), None, logging.getLogger(__name__))
    executor.app_config.repo_path = str(tmp_path)
    executor.script_selector = ScriptSelector(executor.app_config, executor.logger)
    directory = tmp_path / "svc" / "mariadb" / "0.3.0"
    directory.mkdir(parents=True)
    for name in ["init.sql", "01-applied.sql", "02-missing.sql"]:
        (directory / name).touch()
    checkpoint = {"f_installed_version": "0.3.0", "f_script_file_name": "0.3.0/init.sql"}
    executor.task_mgr.record_script_done.side_effect = lambda _, script: checkpoint.update(f_script_file_name=script)
    executor.operate_db = MagicMock()
    executor.operate_db.fetch_one.side_effect = [{"applied": 1}, {"applied": 0}, {"applied": 0}]
    executor._run_script = MagicMock(side_effect=[RuntimeError("interrupted"), None])

    with pytest.raises(Exception, match="interrupted"):
        executor._upgrade_service("svc", checkpoint)
    assert checkpoint["f_script_file_name"] == "0.3.0/01-applied.sql"
    assert executor.history_mgr.record.call_args_list[0].kwargs["message"] == "Already applied (verified)"
    assert executor.history_mgr.record.call_args_list[1].kwargs["status"] == TaskStatus.FAILED

    executor._upgrade_service("svc", checkpoint)
    executor._upgrade_service("svc", checkpoint)
    assert checkpoint["f_script_file_name"] == "0.3.0/02-missing.sql"
    assert executor._run_script.call_args_list == [call(str(directory / "02-missing.sql"))] * 2
    assert executor.operate_db.fetch_one.call_count == 3


def test_legacy_recovery_rejects_undeclared_script(tmp_path):
    config_path = tmp_path / "config.yaml"
    config_path.write_text("""
services:
  svc:
    legacy_init_recovery:
      "0.3.0":
        01-known.sql: SELECT 1 AS applied
""")
    config = load_config(str(config_path), None, logging.getLogger(__name__))
    config.repo_path = str(tmp_path)
    directory = tmp_path / "svc" / "mariadb" / "0.3.0"
    directory.mkdir(parents=True)
    for name in ["init.sql", "01-known.sql", "02-unknown.sql"]:
        (directory / name).touch()
    selector = ScriptSelector(config, logging.getLogger(__name__))
    with pytest.raises(ValueError, match="02-unknown.sql"):
        selector.select_upgrade_scripts("svc", "0.3.0", "0.3.0/init.sql")
