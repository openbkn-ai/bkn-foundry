"""The CI guard that keeps an enterprise package out of the Community image."""

import importlib.util
import pathlib
import shutil

ROOT = pathlib.Path(__file__).resolve().parents[2]


def _load():
    spec = importlib.util.spec_from_file_location("check_no_ee_package", ROOT / "scripts" / "check_no_ee_package.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_the_service_tree_is_clean():
    assert _load().static_problems() == []


def test_the_guard_catches_an_enterprise_requirement_and_a_foreign_copy(tmp_path):
    module = _load()
    (tmp_path / "app").mkdir()
    shutil.copy(ROOT / "Dockerfile", tmp_path / "Dockerfile")
    (tmp_path / "requirements.txt").write_text("fastapi\nopenbkn-ee-bkn-agent==1\n")
    (tmp_path / "requirements.lock").write_text("fastapi==1\n")
    module.ROOT = tmp_path
    assert any("requirements.txt" in p for p in module.static_problems())

    (tmp_path / "requirements.txt").write_text("fastapi\n")
    (tmp_path / "Dockerfile").write_text("FROM python:3.12-slim\nCOPY ee-pkg ./ee-pkg\n")
    assert any("ee-pkg" in p for p in module.static_problems())

    (tmp_path / "Dockerfile").write_text("FROM python:3.12-slim\nCOPY app ./app\n")
    (tmp_path / "app" / "x.py").write_text("import openbkn_ee_bkn_agent\n")
    assert any("x.py" in p for p in module.static_problems())
