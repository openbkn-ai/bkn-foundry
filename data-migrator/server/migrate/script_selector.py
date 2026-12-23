#!/usr/bin/env python3
# -*- coding: utf-8 -*-
# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.
"""脚本选择器 - 版本扫描、init.sql 查找、脚本排序

新目录结构：脚本直接放在 <version>/ 下，无 pre/ 子目录。
"""
import os
import re
from logging import Logger
from typing import List, Optional, Tuple

from server.config.models import AppConfig, DEFAULT_DB_TYPE_FALLBACK
from server.utils.version import (
    compare_version, sort_versions, extract_number, is_version_dir
)


class ScriptSelector:
    def __init__(self, app_config: AppConfig, logger: Logger):
        self.app_config = app_config
        self.logger = logger

    def get_service_db_type_path(self, service_name: str) -> str:
        """获取 <script_dir>/<service>/<db_type>/ 路径，目录不存在时 fallback 到 mariadb"""
        path = os.path.join(
            self.app_config.repo_path,
            service_name,
            self.app_config.rds.type.lower(),
        )
        if self.app_config.rds.type.lower() != DEFAULT_DB_TYPE_FALLBACK and not os.path.isdir(path):
            fallback = os.path.join(self.app_config.repo_path, service_name, DEFAULT_DB_TYPE_FALLBACK)
            self.logger.warning(
                f"目录 {path} 不存在，fallback 到 mariadb 目录: {fallback}"
            )
            return fallback
        return path

    def get_all_versions(self, service_name: str) -> List[str]:
        """按升序返回版本；配置的迁移项必须交付至少一个有效版本目录。"""
        db_type_path = self.get_service_db_type_path(service_name)
        if not os.path.isdir(db_type_path):
            raise FileNotFoundError(f"[{service_name}] Migration script directory does not exist: {db_type_path}")
        versions = [
            name for name in os.listdir(db_type_path)
            if os.path.isdir(os.path.join(db_type_path, name)) and is_version_dir(name)
        ]
        if not versions:
            raise ValueError(f"[{service_name}] No valid migration version directory found: {db_type_path}")
        return sort_versions(versions)

    def get_max_version(self, service_name: str) -> str:
        """获取服务的最大版本号"""
        return self.get_all_versions(service_name)[-1]

    def find_init_sql(self, service_name: str) -> Tuple[str, str]:
        """取最大版本下的 init.sql，缺失时报告具体路径。"""
        max_version = self.get_max_version(service_name)
        db_type_path = self.get_service_db_type_path(service_name)
        init_path = os.path.join(db_type_path, max_version, "init.sql")
        if not os.path.isfile(init_path):
            raise FileNotFoundError(f"[{service_name}] Initial schema snapshot does not exist: {init_path}")
        return init_path, max_version

    def select_upgrade_scripts(self, service_name: str, installed_version: str,
                               last_script: str = "") -> Tuple[List[Tuple[str, List[str]]], str, bool]:
        """
        选择 installed_version 之后待执行的升级脚本。

        last_script 是 task 表的断点（"<version>/<filename>"）。断点是已装版本下带编号的脚本时，
        该版本中编号更大的脚本也会选出。旧 init.sql 断点无法确定已包含的脚本，
        仅当服务声明该版本的完整兼容检查时才选出同版本脚本。

        返回: (upgrade_files_list, max_version, has_scripts)
          - upgrade_files_list: [(version, [scripts]), ...]
          - max_version: 最大版本号
          - has_scripts: 是否有脚本需要执行
        """
        versions = self.get_all_versions(service_name)
        max_version = versions[-1]
        db_type_path = self.get_service_db_type_path(service_name)
        resume_after = self._resume_number(installed_version, last_script)

        upgrade_files_list = []

        for version in versions:
            cmp = compare_version(version, installed_version)
            if cmp < 0:
                continue
            recovering_init = cmp == 0 and last_script == f"{version}/init.sql"
            recovery = self.get_legacy_init_recovery(service_name, version) if recovering_init else {}
            version_path = os.path.join(db_type_path, version)
            scripts = self._collect_scripts_from_dir(version_path)
            if cmp == 0 and resume_after is None and not recovery:
                if recovering_init and scripts:
                    self.logger.warning(f"[{service_name}] {version}/init.sql cannot identify included scripts; no legacy recovery checks declared")
                continue
            if recovery:
                names = {os.path.basename(s) for s in scripts}
                if names != set(recovery):
                    raise ValueError(
                        f"[{service_name}] {version} legacy init recovery must cover every numbered script; "
                        f"undeclared={sorted(names - set(recovery))}, missing={sorted(set(recovery) - names)}"
                    )
            elif cmp == 0:
                scripts = [s for s in scripts if extract_number(s) > resume_after]

            if scripts:
                upgrade_files_list.append((version, scripts))

        has_scripts = len(upgrade_files_list) > 0
        return upgrade_files_list, max_version, has_scripts

    def get_legacy_init_recovery(self, service_name: str, version: str) -> dict:
        """Read opt-in checks from the service's shipped migration manifest."""
        service = self.app_config.services.get(service_name)
        checks = service.legacy_init_recovery.get(version, {}) if service else {}
        if not isinstance(checks, dict):
            raise ValueError(f"[{service_name}] {version} legacy init recovery must be a script-to-check mapping")
        if not checks:
            return checks
        # The selector is also imported by tools that only scan migration
        # paths. Load the SQL parser only for configured recovery checks.
        import sqlparse

        for filename, query in checks.items():
            statements = sqlparse.parse(query) if isinstance(query, str) else ()
            if len(statements) != 1 or statements[0].get_type() != "SELECT":
                raise ValueError(f"[{service_name}] {version}/{filename} requires a single SELECT recovery check")
        return checks

    @staticmethod
    def _resume_number(installed_version: str, last_script: str) -> Optional[int]:
        """断点是已装版本下带编号的脚本时返回其编号，否则返回 None。"""
        version, _, filename = (last_script or "").partition("/")
        if version != installed_version or not re.match(r"^\d+-.*\.(sql|py|json)$", filename):
            return None
        return extract_number(filename)

    def find_latest_script(self, service_name: str, version: str) -> Optional[str]:
        """返回版本目录下编号最大的升级脚本文件名，没有时返回 None。

        init.sql 是该版本当时全部脚本的快照，首次安装以此作为断点。
        """
        version_path = os.path.join(self.get_service_db_type_path(service_name), version)
        scripts = self._collect_scripts_from_dir(version_path)
        return os.path.basename(scripts[-1]) if scripts else None

    def _collect_scripts_from_dir(self, version_path: str) -> List[str]:
        """
        收集版本目录下的升级脚本（NN-xxx.sql/py，跳过 init.sql）。
        .json 文件输出警告并跳过。
        """
        if not os.path.isdir(version_path):
            return []

        scripts = []
        for filename in os.listdir(version_path):
            filepath = os.path.join(version_path, filename)
            if not os.path.isfile(filepath):
                continue

            # 跳过 init.sql
            if filename == "init.sql":
                continue

            # 匹配 NN-xxx.sql、NN-xxx.py 或 NN-xxx.json
            if re.match(r"^\d+-.*\.(sql|py|json)$", filename):
                scripts.append(filepath)

        if scripts:
            scripts.sort(key=extract_number)
        return scripts
