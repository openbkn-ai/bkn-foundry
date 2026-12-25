# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Check that every place describing run_cypher states the same rules.

run_cypher is described in six places: the two manuals, the two API
definitions and the Context Loader text agents read, once per language. A rule
changed in some of them and not the others has reached agents wrong twice. Each
fact names a rule as a pattern per language; every place must match it, except
that the text for agents, which is sent with every model call, only has to state
the facts marked for it.

Add a fact when a rule is added or changes; this script does not judge
wording, only that the rule is stated everywhere.
"""

from __future__ import annotations

import json
import re
import sys
from dataclasses import dataclass, field
from pathlib import Path


REPOSITORY_ROOT = Path(__file__).resolve().parents[1]
SCHEMAS = "adp/context-loader/agent-retrieval/server/driveradapters/mcp/schemas"


@dataclass(frozen=True)
class Place:
    path: str
    language: str
    # For the text agents read: the JSON files that make it up together, each
    # with the top-level key holding run_cypher's texts, if there is one.
    agent_files: tuple[tuple[str, str | None], ...] = ()

    @property
    def files(self) -> tuple[str, ...]:
        return tuple(path for path, _ in self.agent_files) or (self.path,)


PLACES = (
    Place("help/zh/manual/cypher.md", "zh"),
    Place("help/en/manual/cypher.md", "en"),
    Place("docs/api/bkn/cypher-queries.yaml", "en"),
    Place("docs/api/context-loader/cypher.yaml", "zh"),
    Place(
        f"{SCHEMAS}/tools_meta.json",
        "zh",
        ((f"{SCHEMAS}/tools_meta.json", "run_cypher"), (f"{SCHEMAS}/run_cypher.json", None)),
    ),
    Place(
        f"{SCHEMAS}/locales/en-US/tools_meta.json",
        "en",
        (
            (f"{SCHEMAS}/locales/en-US/tools_meta.json", "run_cypher"),
            (f"{SCHEMAS}/locales/en-US/schema_descriptions.json", "run_cypher"),
        ),
    ),
)


@dataclass(frozen=True)
class Fact:
    name: str
    zh: str
    en: str
    # What the text for agents must match, by language; empty when agents need
    # not be told.
    agents: dict[str, str] = field(default_factory=dict)

    def pattern(self, place: Place) -> str | None:
        if place.agent_files:
            return self.agents.get(place.language)
        return self.zh if place.language == "zh" else self.en


FACTS_FILE = REPOSITORY_ROOT / "tools/cypher_doc_facts.json"


def load_facts(path: Path = FACTS_FILE) -> tuple[Fact, ...]:
    """The rules to check, kept in JSON beside this script."""
    data = json.loads(path.read_text(encoding="utf-8"))
    facts = []
    for item in data["facts"]:
        patterns = {"zh": item["zh"], "en": item["en"]}
        agents = item.get("agents", {})
        facts.append(Fact(item["name"], **patterns, agents=patterns if agents is True else agents))
    return tuple(facts)


FACTS = load_facts()


def strings(value: object) -> list[str]:
    """Every string inside a JSON value."""
    if isinstance(value, str):
        return [value]
    if isinstance(value, dict):
        return [s for item in value.values() for s in strings(item)]
    if isinstance(value, list):
        return [s for item in value for s in strings(item)]
    return []


def read(place: Place, root: Path) -> str:
    if not place.agent_files:
        return (root / place.path).read_text(encoding="utf-8")
    texts = []
    for path, key in place.agent_files:
        value = json.loads((root / path).read_text(encoding="utf-8"))
        texts += strings(value if key is None else value[key])
    return "\n".join(texts)


def missing(root: Path = REPOSITORY_ROOT) -> list[str]:
    """The facts each place does not state, as readable lines."""
    problems = []
    for place in PLACES:
        text = read(place, root)
        for fact in FACTS:
            pattern = fact.pattern(place)
            if pattern and not re.search(pattern, text, re.IGNORECASE | re.DOTALL):
                problems.append(f"{place.path}: does not state {fact.name!r} (pattern {pattern!r})")
    return problems


def main() -> int:
    problems = missing()
    for problem in problems:
        print(problem)
    if problems:
        print(
            f"\n{len(problems)} gap(s). A run_cypher rule must be stated in every place listed "
            "in tools/check_cypher_docs.py; update the ones named above."
        )
        return 1
    print(f"run_cypher texts agree: {len(FACTS)} facts in {len(PLACES)} places.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
