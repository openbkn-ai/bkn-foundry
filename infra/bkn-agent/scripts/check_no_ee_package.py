#!/usr/bin/env python3
"""Fail when the Community bkn-agent could carry an enterprise package.

The Community image must not contain the Professional tool mounts (toolbox,
external MCP, Skills): they ship as a separate distribution in the enterprise
repository and are discovered through the `openbkn.ee` entry point group.

Two modes:

    check_no_ee_package.py                 static: requirements, locks, Dockerfile, tree
    check_no_ee_package.py --image <ref>   also inspect a built image

Run from infra/bkn-agent.
"""

from __future__ import annotations

import argparse
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
FORBIDDEN = re.compile(r"openbkn[-_.]ee", re.IGNORECASE)
# In source the group name `openbkn.ee` is the legitimate socket; a package name is not.
SOURCE_FORBIDDEN = re.compile(r"openbkn[-_]ee", re.IGNORECASE)
REQUIREMENT_FILES = (
    "requirements.txt",
    "requirements.lock",
    "test-requirements.txt",
    "test-requirements.lock",
)
# What the Dockerfile may copy into the image: nothing from an enterprise tree.
ALLOWED_COPY = {"requirements.lock", "VERSION", "main.py", "app"}

IMAGE_PROBE = """
import importlib.metadata as m, importlib.util as u, sys
bad = []
if list(m.entry_points(group="openbkn.ee")):
    bad.append("an openbkn.ee entry point is installed")
for d in m.distributions():
    name = (d.metadata["Name"] or "").lower().replace("_", "-")
    if name.startswith("openbkn-ee"):
        bad.append("distribution " + name)
for mod in ("openbkn_ee_bkn_agent", "app.core.toolbox", "app.core.skills"):
    if u.find_spec(mod) is not None:
        bad.append("module " + mod)
print("\\n".join(bad))
sys.exit(1 if bad else 0)
"""


def static_problems() -> list[str]:
    problems: list[str] = []
    for name in REQUIREMENT_FILES:
        path = ROOT / name
        if path.exists() and FORBIDDEN.search(path.read_text(encoding="utf-8")):
            problems.append(f"{name} names an enterprise package")
    dockerfile = (ROOT / "Dockerfile").read_text(encoding="utf-8")
    if FORBIDDEN.search(dockerfile) or "openbkn.ee" in dockerfile:
        problems.append("Dockerfile references an enterprise package")
    for line in dockerfile.splitlines():
        parts = line.split()
        if parts and parts[0].upper() == "COPY" and "--from" not in line:
            for source in parts[1:-1]:
                if source.rstrip("/").removeprefix("./") not in ALLOWED_COPY:
                    problems.append(f"Dockerfile copies {source!r}, which is not part of the Community service")
    for path in ROOT.rglob("*"):
        if "__pycache__" in path.parts or not path.is_relative_to(ROOT):
            continue
        if FORBIDDEN.search(path.name):
            problems.append(f"{path.relative_to(ROOT)} looks like an enterprise package")
    for path in (ROOT / "app").rglob("*.py"):
        if "test" in path.relative_to(ROOT).parts:
            continue  # tests assert the package is absent, so they name it
        if SOURCE_FORBIDDEN.search(path.read_text(encoding="utf-8")):
            problems.append(f"{path.relative_to(ROOT)} imports or names an enterprise package")
    return problems


def image_problems(image: str) -> list[str]:
    result = subprocess.run(
        ["docker", "run", "--rm", "--entrypoint", "python", image, "-c", IMAGE_PROBE],
        capture_output=True,
        text=True,
    )
    if result.returncode == 0:
        return []
    return [f"image {image}: {line}" for line in (result.stdout + result.stderr).strip().splitlines()]


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--image", help="also inspect this built image")
    args = parser.parse_args()
    problems = static_problems()
    if args.image:
        problems += image_problems(args.image)
    for problem in problems:
        print(f"ERROR: {problem}")
    if problems:
        return 1
    print("OK: the Community bkn-agent carries no enterprise package")
    return 0


if __name__ == "__main__":
    sys.exit(main())
