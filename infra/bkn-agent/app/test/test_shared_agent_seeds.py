"""Execute shared SQL defaults in isolated SQLite; live MariaDB is separate validation."""

import asyncio
import hashlib
import json
import re
import sqlite3
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock

import pytest

from app.assistant import tools as assistant_tools
from app.models import AgentLimits, AgentSpec, PromptSpec
from app.public_auth import BUILTIN_AGENT_IDS, CORE_BUILTIN_AGENT_IDS, EDITION_RESERVED_AGENT_IDS

# The seeded assistant mounts it; the app registers it with the assistant's routes.
assistant_tools.register()
ROOT = Path(__file__).resolve().parents[4]
MIGRATIONS = ROOT / "migrations/bkn-agent/mariadb"
STUDIO = MIGRATIONS / "0.2.1/01-seed-studio-smart-qa.sql"
PROVENANCE = MIGRATIONS / "0.2.1/02-seed-business-provenance.sql"
PROVENANCE_UPGRADE = MIGRATIONS / "0.2.1/03-upgrade-business-provenance-defaults.sql"
SETTINGS = MIGRATIONS / "0.2.1/04-agent-settings.sql"
VERSIONS = MIGRATIONS / "0.2.1/05-agent-versions.sql"
CYPHER = MIGRATIONS / "0.2.1/06-seed-cypher-generation.sql"
METRIC_DESIGN = MIGRATIONS / "0.2.1/07-seed-object-metric-designer.sql"
METRIC_DESIGN_BUDGET = MIGRATIONS / "0.2.1/14-object-metric-designer-output-budget.sql"
SEMANTIC_LANGUAGE = MIGRATIONS / "0.2.1/08-semantic-output-language.sql"
GRAPH_EXPLORER = MIGRATIONS / "0.2.1/09-seed-graph-explorer.sql"
CLAIM_LOCALES = MIGRATIONS / "0.2.1/10-claim-prompt-locales.sql"
PROMPT_INDEX = MIGRATIONS / "0.2.1/11-agent-prompt-index.sql"
RESOURCE_ID_LIMITS = MIGRATIONS / "0.2.1/12-resource-id-limits.sql"
DRAFTER = MIGRATIONS / "0.2.1/13-seed-bkn-project-drafter.sql"
BUILTIN_LOCALES = MIGRATIONS / "0.2.1/16-builtin-prompt-locales.sql"
SOURCE_LANGUAGE = MIGRATIONS / "0.2.1/25-prompt-source-language.sql"
SEMANTIC_API_NAME = MIGRATIONS / "0.2.1/15-semantic-api-name.sql"
SEMANTIC_NAMING = MIGRATIONS / "0.2.1/17-semantic-naming.sql"
REQUIREMENTS = MIGRATIONS / "0.2.1/18-seed-bkn-project-requirements.sql"
ANSWER_JUDGE = MIGRATIONS / "0.2.1/20-seed-bkn-project-answer-judge.sql"
ANSWER_JUDGE_EXPECT = MIGRATIONS / "0.2.1/21-answer-judge-test-expect.sql"
ANSWER_JUDGE_REASON = MIGRATIONS / "0.2.1/26-answer-judge-business-reason.sql"
REQUIREMENTS_V2 = MIGRATIONS / "0.2.1/22-requirements-guidance-v2.sql"
REQUIREMENTS_V3 = MIGRATIONS / "0.2.1/23-requirements-guidance-v3.sql"
REQUIREMENTS_V4 = MIGRATIONS / "0.2.1/24-requirements-guidance-v4.sql"
REQUIREMENTS_V5 = MIGRATIONS / "0.2.1/27-requirements-guidance-v5.sql"
REQUIREMENTS_V6 = MIGRATIONS / "0.2.1/28-requirements-guidance-v6.sql"
REQUIREMENTS_V7 = MIGRATIONS / "0.2.1/33-requirements-from-ontology-v7.sql"
ONTOLOGY_ASK = MIGRATIONS / "0.2.1/29-seed-bkn-project-ontology-ask.sql"
METRIC_DESIGN_LOCALE = MIGRATIONS / "0.2.1/30-object-metric-designer-locale.sql"
ONTOLOGY_ASK_REVISIONS = MIGRATIONS / "0.2.1/31-bkn-project-ontology-ask-revisions.sql"
ONTOLOGY_ASK_V3 = MIGRATIONS / "0.2.1/34-ontology-ask-relation-suggestions-v3.sql"
ONTOLOGY_ASK_V4 = MIGRATIONS / "0.2.1/35-ontology-ask-chosen-ends-v4.sql"
ONTOLOGY_ASK_V5 = MIGRATIONS / "0.2.1/37-ontology-ask-document-models-v5.sql"
EVAL_ASSISTANT = MIGRATIONS / "0.2.2/06-seed-eval-assistant.sql"
RETIRE_DRAFTER = MIGRATIONS / "0.2.1/32-retire-bkn-project-drafter.sql"
DOCUMENT_SEED = MIGRATIONS / "0.2.1/39-seed-bkn-project-document-extraction.sql"
CONCEPT_NATIVE = MIGRATIONS / "0.2.1/40-concept-native-evidence.sql"
PUBLISH_BUILTINS = MIGRATIONS / "0.2.1/41-publish-builtin-agents.sql"
# The knowledge-base Agents' 0.2.1 deltas still run on upgrades from older releases.
CONCEPT_SEED = MIGRATIONS / "0.2.1/36-seed-bkn-project-concept-extraction.sql"
CONCEPT_BUDGET = MIGRATIONS / "0.2.1/38-concept-extraction-execution-budget.sql"
GRAPH_EXPLORER_V2 = MIGRATIONS / "0.2.2/04-graph-explorer-count-first-v2.sql"
ANALYSIS_WRITER = MIGRATIONS / "0.2.2/05-seed-analysis-writer.sql"
SEMANTIC_DROP_API_NAME = MIGRATIONS / "0.2.2/07-semantic-drop-api-name.sql"
# 04 again with its v1 hashes taken after removing CR (bkn-foundry#3295).
GRAPH_EXPLORER_V2_CRLF = MIGRATIONS / "0.2.2/23-graph-explorer-count-first-v2-crlf.sql"
# Studio smart Q&A v2: answers use display names, never property ids or property=value.
SMART_QA_V2 = MIGRATIONS / "0.2.2/24-studio-smart-qa-display-names-v2.sql"
# The task progress column a task Agent's run reports on (the what-if stages, seeded by the
# enterprise edition from 0.3.0 on, as are the other paid Agents).
TASK_PROGRESS = MIGRATIONS / "0.3.0/01-agent-task-progress.sql"
# Studio smart Q&A v3: one query per question, in the most common reading, run without explain first.
SMART_QA_V3 = MIGRATIONS / "0.3.0/02-studio-smart-qa-one-reading-v3.sql"
# Cypher generation v2: the current official body for an install that started on 0.2.1.
CYPHER_GENERATION_V2 = MIGRATIONS / "0.3.0/03-cypher-generation-v2.sql"
# Studio smart Q&A v4: nulls are reported as not recorded, and quantities in different units
# are not added together.
SMART_QA_V4 = MIGRATIONS / "0.3.0/04-studio-smart-qa-nulls-and-units-v4.sql"
# Studio smart Q&A v5: the user's own filter values, a stop on an empty exact check, source
# text for standards, and citations.
SMART_QA_V5 = MIGRATIONS / "0.3.0/05-studio-smart-qa-exact-values-and-sources-v5.sql"
# Studio smart Q&A v6: the English body says a type word is not part of the value.
SMART_QA_V6 = MIGRATIONS / "0.3.0/06-studio-smart-qa-english-literal-values-v6.sql"
# Studio smart Q&A v7: the zh-CN body checks each typed value before the lookup query is sent.
SMART_QA_V7 = MIGRATIONS / "0.3.0/07-studio-smart-qa-typed-value-check-v7.sql"
# Studio smart Q&A v8: a source-text citation writes the block_id it relies on and the full document name.
SMART_QA_V8 = MIGRATIONS / "0.3.0/08-studio-smart-qa-cite-block-ids-v8.sql"
# Studio smart Q&A v9: records limited by a business term count every spelling the glossary gives.
SMART_QA_V9 = MIGRATIONS / "0.3.0/09-studio-smart-qa-all-spellings-v9.sql"
# Studio smart Q&A v10: the standard name is a spelling too, a shared abbreviation is checked against the other term, and a count after dropping comes from the query.
SMART_QA_V10 = MIGRATIONS / "0.3.0/10-studio-smart-qa-shared-spellings-v10.sql"
# The global assistant: its tables and its Agent.
GLOBAL_ASSISTANT = MIGRATIONS / "0.3.1/01-global-assistant.sql"
# The official v6 bodies, which a fresh install no longer seeds.
SMART_QA_V6_BODIES = {
    language: (Path(__file__).parents[1] / "testdata" / f"studio_smart_qa_v6_{language}.txt").read_text(encoding="utf-8").rstrip("\n")
    for language in ("zh-CN", "en-US")
}
# The official v5 bodies.
SMART_QA_V5_BODIES = {
    language: (Path(__file__).parents[1] / "testdata" / f"studio_smart_qa_v5_{language}.txt").read_text(encoding="utf-8").rstrip("\n")
    for language in ("zh-CN", "en-US")
}
# The official v4 bodies.
SMART_QA_V4_BODIES = {
    language: (Path(__file__).parents[1] / "testdata" / f"studio_smart_qa_v4_{language}.txt").read_text(encoding="utf-8").rstrip("\n")
    for language in ("zh-CN", "en-US")
}
# The official v3 bodies.
SMART_QA_V3_BODIES = {
    language: (Path(__file__).parents[1] / "testdata" / f"studio_smart_qa_v3_{language}.txt").read_text(encoding="utf-8").rstrip("\n")
    for language in ("zh-CN", "en-US")
}
# The official v1 bodies early 0.2.1 builds seeded, before v1 was revised in place.
CYPHER_GENERATION_021_BODIES = tuple(
    (Path(__file__).parents[1] / "testdata" / name).read_text(encoding="utf-8").rstrip("\n")
    for name in ("cypher_generation_v1_0.2.1.txt", "cypher_generation_v1_0.2.1_revised.txt")
)
# The Agents the 0.2.2 snapshot already left to an edition: the BKN project ones.
BKN_PROJECT_AGENT_IDS = tuple(agent for agent in EDITION_RESERVED_AGENT_IDS if agent.startswith("bkn-project-"))


def statements(path):
    pending = ""
    for line in path.read_text().splitlines(keepends=True):
        if line.lstrip().startswith("--"):
            continue
        pending += line
        if sqlite3.complete_statement(pending):
            yield pending.strip().replace("\\n", "\n").replace("\\\\", "\\")
            pending = ""
    assert not pending.strip()


def database():
    db = sqlite3.connect(":memory:", isolation_level=None)
    db.row_factory = sqlite3.Row
    db.create_function("concat", -1, lambda *parts: "".join(parts))
    db.create_function("now", 1, lambda _: 1)
    db.create_function("unix_timestamp", 1, lambda _: 1)
    db.create_function(
        "sha2", 2, lambda value, bits: None if value is None else hashlib.sha256(value.encode()).hexdigest()
    )
    # SQLite's json_extract already returns unquoted text.
    db.create_function("json_unquote", 1, lambda value: value)

    # Migrations compare flat limits objects and lists of changed field names.
    def json_contains(document, candidate):
        if document is None or candidate is None:
            return None
        document, candidate = json.loads(document), json.loads(candidate)
        if isinstance(candidate, list):
            return int(
                isinstance(document, list)
                and all(value in document for value in candidate)
            )
        return int(
            isinstance(document, dict)
            and all(document.get(key) == value for key, value in candidate.items())
        )

    db.create_function("json_contains", 2, json_contains)
    db.create_function("json_length", 1, lambda value: len(json.loads(value)) if value is not None else None)
    db.executescript("""
        CREATE TABLE dual(dummy INTEGER); INSERT INTO dual VALUES(1);
        CREATE TABLE t_agent(f_agent_id TEXT PRIMARY KEY, f_name TEXT NOT NULL UNIQUE,
            f_mode TEXT, f_prompt_id TEXT, f_prompt_vars_schema TEXT, f_model TEXT,
            f_tools TEXT, f_skills TEXT, f_limits TEXT, f_status TEXT,
            f_create_user TEXT, f_update_user TEXT, f_create_time INTEGER, f_update_time INTEGER);
        CREATE TABLE t_agent_prompt(f_prompt_id TEXT PRIMARY KEY, f_name TEXT NOT NULL UNIQUE,
            f_current_version INTEGER, f_update_user TEXT, f_update_time INTEGER);
        CREATE TABLE t_agent_prompt_version(f_prompt_id TEXT, f_version INTEGER,
            f_content TEXT, f_vars_schema TEXT, f_create_user TEXT, f_create_time INTEGER,
            PRIMARY KEY(f_prompt_id, f_version));
        CREATE TABLE t_agent_version(f_agent_id TEXT, f_version INTEGER,
            f_model TEXT NOT NULL, f_tools TEXT NOT NULL, f_limits TEXT, f_prompt_version INTEGER, f_changes TEXT,
            f_initial INTEGER, f_current INTEGER, f_deleted INTEGER, f_create_user TEXT,
            f_create_time INTEGER, PRIMARY KEY(f_agent_id, f_version));
    """)
    return db


def apply(db, path, limit=None):
    inserts = [
        s
        for s in statements(path)
        if s.lower().startswith(("insert into t_agent", "update t_agent", "delete from t_agent", "alter table t_agent_prompt_version"))
    ]
    for statement in inserts if limit is None else inserts[:limit]:
        if statement.lower().startswith("alter table t_agent_prompt_version"):
            field = "f_source_language" if "f_source_language" in statement else "f_localized_content"
            if field not in {row[1] for row in db.execute("PRAGMA table_info(t_agent_prompt_version)")}:
                db.execute(f"ALTER TABLE t_agent_prompt_version ADD COLUMN {field} TEXT")
        else:
            db.execute(statement)


def item_from_db(db, agent_id):
    row = dict(
        db.execute("SELECT * FROM t_agent WHERE f_agent_id=?", (agent_id,)).fetchone()
    )
    head = dict(
        db.execute(
            "SELECT * FROM t_agent_prompt WHERE f_prompt_id=?", (row["f_prompt_id"],)
        ).fetchone()
    )
    version = dict(
        db.execute(
            "SELECT * FROM t_agent_prompt_version WHERE f_prompt_id=? AND f_version=?",
            (head["f_prompt_id"], head["f_current_version"]),
        ).fetchone()
    )
    spec = {
        key.removeprefix("f_"): row[key]
        for key in (
            "f_agent_id",
            "f_name",
            "f_mode",
            "f_prompt_id",
            "f_model",
            "f_status",
        )
    }
    for field in ("tools", "skills", "limits"):
        spec[field] = json.loads(row[f"f_{field}"])
    prompt = {
        "prompt_id": head["f_prompt_id"],
        "name": head["f_name"],
        "content": version["f_content"],
    }
    return {
        "agent_id": agent_id,
        "spec": AgentSpec.model_validate(spec).model_dump(exclude_none=True),
        "prompt": PromptSpec.model_validate(prompt).model_dump(exclude_none=True),
    }


def seed_package(agent_id="business_provenance_optimizer"):
    with database() as db:
        apply(db, PROVENANCE)
        return {
            "format": "bkn-agent/v1",
            "exported_at": 0,
            "items": [item_from_db(db, agent_id)],
        }


@pytest.fixture(autouse=True)
def graph_explorer_provider():
    """The 0.2.x seeds mount the graph explorer's builtin provider, which the
    enterprise edition registers; a stand-in lets those Agents validate here."""
    from pydantic import BaseModel

    from app.core import builtin_tools

    if builtin_tools.get("graph_explorer"):
        yield
        return

    class Canvas(BaseModel):
        pass

    builtin_tools.register(
        builtin_tools.Provider(
            name="graph_explorer", tool_names=frozenset(), context_key="canvas", context_model=Canvas,
            factory=lambda run: [], result_key="canvas_result", result=lambda run: None,
        )
    )
    yield
    builtin_tools.unregister("graph_explorer")


def core_rows(rows):
    """Rows of the core's Agents and Prompts, without those an edition seeds."""
    edition = set(EDITION_RESERVED_AGENT_IDS) | {
        agent + suffix for agent in EDITION_RESERVED_AGENT_IDS for suffix in ("-prompt", "_prompt")
    }
    return [row for row in rows if row[0] not in edition]


def snapshot(db):
    return [
        [tuple(row) for row in db.execute(f"SELECT * FROM {table} ORDER BY 1,2")]
        for table in (
            "t_agent",
            "t_agent_prompt",
            "t_agent_prompt_version",
            "t_agent_version",
        )
    ]


def test_new_snapshot_only_adds_the_two_setting_tables():
    old = (MIGRATIONS / "0.2.0/init.sql").read_text()
    new = (MIGRATIONS / "0.2.1/init.sql").read_text()
    old_tables = [
        statement
        for statement in statements(MIGRATIONS / "0.2.0/init.sql")
        if statement.lower().startswith("create table")
    ]
    new_tables = [
        statement
        for statement in statements(MIGRATIONS / "0.2.1/init.sql")
        if statement.lower().startswith("create table")
    ]
    assert new_tables[: len(old_tables)] == old_tables
    tables = re.findall(r"create table if not exists (\w+)", new, re.I)
    # The original ten tables are untouched; network and user settings were
    # added deliberately (#2151 design change, 2026-10-17).
    assert tables == re.findall(r"create table if not exists (\w+)", old, re.I) + [
        "t_agent_network_setting",
        "t_agent_user_setting",
        "t_agent_version",
    ]
    assert re.findall(
        r"create table if not exists (\w+)", VERSIONS.read_text(), re.I
    ) == [
        "t_agent_version",
    ]
    assert re.findall(
        r"create table if not exists (\w+)", SETTINGS.read_text(), re.I
    ) == [
        "t_agent_network_setting",
        "t_agent_user_setting",
    ]
    deltas = (
        STUDIO.read_text()
        + PROVENANCE.read_text()
        + SETTINGS.read_text()
        + VERSIONS.read_text()
        + CYPHER.read_text()
        + METRIC_DESIGN.read_text()
        + GRAPH_EXPLORER.read_text()
        + DRAFTER.read_text()
        + SEMANTIC_API_NAME.read_text()
    )
    assert "alter table" not in deltas.lower()
    assert not (ROOT / "infra/bkn-agent/deploy").exists()


def test_fresh_install_and_upgrade_have_identical_defaults_and_preserve_upgrade_history():
    with database() as fresh, database() as upgraded:
        apply(fresh, Path(selected_migrations("0.0.0")[0][0]))
        apply(upgraded, MIGRATIONS / "0.2.0/init.sql")
        original = snapshot(upgraded)
        apply(upgraded, STUDIO)
        apply(upgraded, PROVENANCE)
        apply(upgraded, PROVENANCE_UPGRADE)
        apply(upgraded, VERSIONS)
        apply(upgraded, CYPHER)
        apply(upgraded, METRIC_DESIGN)
        history = snapshot(upgraded)[3]
        assert history, "Historical Agent snapshots must exist before comparison"
        apply(upgraded, SEMANTIC_LANGUAGE)
        apply(upgraded, GRAPH_EXPLORER)
        apply(upgraded, CLAIM_LOCALES)
        apply(upgraded, DRAFTER)
        apply(upgraded, SEMANTIC_API_NAME)
        apply(upgraded, BUILTIN_LOCALES)
        apply(upgraded, SEMANTIC_NAMING)
        apply(upgraded, REQUIREMENTS)
        apply(upgraded, ANSWER_JUDGE)
        apply(upgraded, ANSWER_JUDGE_EXPECT)
        apply(upgraded, REQUIREMENTS_V2)
        apply(upgraded, REQUIREMENTS_V3)
        apply(upgraded, REQUIREMENTS_V4)
        apply(upgraded, SOURCE_LANGUAGE)
        apply(upgraded, ANSWER_JUDGE_REASON)
        apply(upgraded, REQUIREMENTS_V5)
        apply(upgraded, REQUIREMENTS_V6)
        apply(upgraded, ONTOLOGY_ASK)
        apply(upgraded, METRIC_DESIGN_LOCALE)
        apply(upgraded, ONTOLOGY_ASK_REVISIONS)
        apply(upgraded, RETIRE_DRAFTER)
        apply(upgraded, REQUIREMENTS_V7)
        apply(upgraded, ONTOLOGY_ASK_V3)
        apply(upgraded, ONTOLOGY_ASK_V4)
        apply(upgraded, CONCEPT_SEED)
        apply(upgraded, ONTOLOGY_ASK_V5)
        apply(upgraded, CONCEPT_BUDGET)
        apply(upgraded, DOCUMENT_SEED)
        apply(upgraded, CONCEPT_NATIVE)
        apply(upgraded, PUBLISH_BUILTINS)
        apply(upgraded, GRAPH_EXPLORER_V2)
        apply(upgraded, ANALYSIS_WRITER)
        apply(upgraded, EVAL_ASSISTANT)
        apply(upgraded, SEMANTIC_DROP_API_NAME)
        apply(upgraded, SMART_QA_V2)
        apply(upgraded, TASK_PROGRESS)
        apply(upgraded, SMART_QA_V3)
        apply(upgraded, SMART_QA_V4)
        apply(upgraded, SMART_QA_V5)
        apply(upgraded, SMART_QA_V6)
        apply(upgraded, SMART_QA_V7)
        apply(upgraded, SMART_QA_V8)
        apply(upgraded, SMART_QA_V9)
        apply(upgraded, SMART_QA_V10)
        apply(upgraded, GLOBAL_ASSISTANT)
        # Fresh installs initialize current defaults directly; upgrades retain
        # historical Prompt/Agent versions while resolving the same defaults.
        # An upgrade keeps the Agents an edition now seeds; the core compares without them.
        assert snapshot(fresh)[:2] == [core_rows(rows) for rows in snapshot(upgraded)[:2]]
        for agent in fresh.execute("SELECT f_agent_id FROM t_agent"):
            assert item_from_db(fresh, agent[0]) == item_from_db(upgraded, agent[0])
        # Every seeded Agent is registered as builtin, so System Admin manages it
        # and it cannot be unpublished or deleted.
        assert {row[0] for row in snapshot(fresh)[0]} == set(CORE_BUILTIN_AGENT_IDS)
        updated = snapshot(upgraded)
        assert all(row in updated[0] for row in original[0])
        for row in original[1]:
            match = next(after for after in updated[1] if after[0] == row[0])
            if row[0] == "resource-semantic-understanding-prompt":
                assert row[:2] == match[:2]
                assert match[2] == 7
            else:
                assert row == match
        # Adding the nullable locale column must retain every original value.
        assert all(row == after[:len(row)] for row in original[2] for after in updated[2] if row[:2] == after[:2])
        assert {row[:2] for row in original[2]} <= {row[:2] for row in updated[2]}
        # Only the upgraded Agents may change their historical initial/current markers.
        for row in history:
            match = next(after for after in updated[3] if after[:2] == row[:2])
            if row[0] in {"resource-semantic-understanding", "studio_smart_qa"}:
                assert row[:7] + row[9:] == match[:7] + match[9:]
            else:
                assert row == match
        versions = dict(
            upgraded.execute(
                "SELECT f_prompt_id, f_current_version FROM t_agent_prompt"
            )
        )
        assert versions["resource-semantic-understanding-prompt"] == 7
        assert versions["catalog-semantic-understanding-prompt"] == 2
        assert versions["studio_smart_qa_prompt"] == 10


def test_object_metric_designer_default_is_english_and_respects_user_language():
    with database() as db:
        apply(db, METRIC_DESIGN)
        seeded = item_from_db(db, "object_metric_designer")
        assert seeded["spec"]["name"] == "ObjectMetricDesigner"
        assert seeded["prompt"]["name"] == "Object Metric Designer Default Prompt"
        content = seeded["prompt"]["content"]
        assert content.isascii()
        assert "Respond in the language of the current user message" in content
        assert "Do not query instance data" in content
        assert "changes empty" in content


def test_graph_explorer_mounts_the_provider_without_context_loader_tools():
    with database() as db:
        apply(db, GRAPH_EXPLORER)
        seeded = item_from_db(db, "graph_explorer")
        assert seeded["spec"]["tools"] == [
            {"type": "context_loader", "profile": "full", "allowed_tools": []},
            {"type": "builtin", "provider": "graph_explorer"},
        ]
        assert "expand_neighbours" in seeded["prompt"]["content"]


def test_eval_assistant_is_a_dedicated_safe_workspace_agent():
    with database() as db:
        apply(db, CLAIM_LOCALES)
        apply(db, SOURCE_LANGUAGE)
        apply(db, EVAL_ASSISTANT)
        seeded = item_from_db(db, "eval_assistant")
        assert seeded["spec"]["name"] == "质量评测助手"
        assert seeded["spec"]["status"] == "published"
        assert seeded["spec"]["tools"] == [{"type": "context_loader"}]
        assert "Eval 工作区快照" in seeded["prompt"]["content"]
        assert "不得声称已经新增、修改、删除、启停、运行或回归" in seeded["prompt"]["content"]


@pytest.mark.parametrize("path", [STUDIO, PROVENANCE, CYPHER, METRIC_DESIGN, GRAPH_EXPLORER, DRAFTER, REQUIREMENTS, ANSWER_JUDGE, ONTOLOGY_ASK, EVAL_ASSISTANT])
def test_repeated_seed_preserves_custom_configuration_and_disabled_agents(path):
    with database() as db:
        # 18 also attaches translations, to the column 10 adds.
        apply(db, CLAIM_LOCALES)
        apply(db, SOURCE_LANGUAGE)
        apply(db, path)
        db.execute(
            "UPDATE t_agent SET f_model='custom', f_status='draft', f_tools='[]'"
        )
        db.execute("UPDATE t_agent_prompt_version SET f_content='shared custom prompt'")
        before = snapshot(db)
        apply(db, path)
        assert snapshot(db) == before


@pytest.mark.parametrize("completed", [1, 2])
def test_partial_seed_is_retryable_without_publishing_an_unfinished_agent(completed):
    with database() as db:
        apply(db, STUDIO, limit=completed)
        assert db.execute("SELECT COUNT(*) FROM t_agent").fetchone()[0] == 0
        apply(db, STUDIO)
        assert db.execute("SELECT COUNT(*) FROM t_agent").fetchone()[0] == 1
        assert item_from_db(db, "studio_smart_qa")["spec"]["tools"] == [
            {"type": "context_loader"}
        ]


def test_conflicting_prompt_is_not_taken_over():
    with database() as db:
        db.execute(
            "INSERT INTO t_agent_prompt VALUES('studio_smart_qa_prompt','customer',7,'customer',1)"
        )
        before = snapshot(db)
        with pytest.raises(sqlite3.IntegrityError):
            apply(db, STUDIO)
        assert snapshot(db) == before


def test_name_collision_does_not_change_existing_agent():
    with database() as db:
        db.execute(
            "INSERT INTO t_agent(f_agent_id,f_name) VALUES('customer','Studio智能问答')"
        )
        with pytest.raises(sqlite3.IntegrityError):
            apply(db, STUDIO)
        assert (
            db.execute("SELECT f_agent_id FROM t_agent").fetchall()[0][0] == "customer"
        )
        assert db.execute("SELECT COUNT(*) FROM t_agent").fetchone()[0] == 1


@pytest.mark.parametrize("path", [GLOBAL_ASSISTANT, MIGRATIONS / "0.3.1/init.sql"])
def test_the_assistant_takes_a_free_name_and_its_tables_a_character_set(path):
    with database() as db:
        db.executemany(
            "INSERT INTO t_agent(f_agent_id,f_name) VALUES(?,?)", [("mine-1", "全局助手"), ("mine-2", "助手子Agent")]
        )
        if path == GLOBAL_ASSISTANT:  # An upgraded database has these columns already.
            for column in ("f_source_language", "f_localized_content"):
                db.execute(f"ALTER TABLE t_agent_prompt_version ADD COLUMN {column} TEXT")
        apply(db, path)
        apply(db, path)
        names = dict(db.execute("SELECT f_agent_id, f_name FROM t_agent"))
        assert (names["mine-1"], names["mine-2"]) == ("全局助手", "助手子Agent")
        assert names["global_assistant"] == "全局助手 (global_assistant)"
        assert names["assistant_worker"] == "助手子Agent (assistant_worker)"
        versioned = {row[0] for row in db.execute("SELECT f_agent_id FROM t_agent_version")}
        assert {"global_assistant", "assistant_worker"} <= versioned
    tables = [each for each in statements(path) if each.lower().startswith("create table")]
    assert tables and all("charset = utf8mb4" in each.lower() for each in tables)


def test_sql_defaults_match_the_previous_agent_and_prompt_definitions():
    expected = {
        # Frozen from the former JSON definitions after normal AgentSpec/PromptSpec validation.
        # studio_smart_qa: Prompt revised before the 0.2.1 release with query and
        # answer guidance learned from the first end-to-end run, then with
        # guidance for listing every row in one query instead of pages, then
        # with the run_cypher subset as it stands after #2263 in place of a
        # list of refusals that had stopped being true, then with CASE,
        # coalesce and the comparison of two collected lists, then with
        # nodes passed on to a second MATCH, then with explain for checking a
        # complex query first.
        "studio_smart_qa": "a03cdeb687769096f3efaa3ce108af2c6fbfc41ba5d6aad5dbb5b5dd709fd568",
        "business_provenance_optimizer": "10531cf1bf25a4ac4e52219766f507556e3544f0d9296fc2daff589fe70e7540",
        "business_provenance_claim_attribution": "9dc9e6ad9f118db0c7f890f595584048e9937413c2b60319d57ebf809ee3cb43",
    }
    with database() as db:
        apply(db, STUDIO)
        apply(db, PROVENANCE)
        for agent_id, expected_digest in expected.items():
            item = item_from_db(db, agent_id)
            actual = hashlib.sha256(
                json.dumps(
                    {"spec": item["spec"], "prompt": item["prompt"]},
                    sort_keys=True,
                    ensure_ascii=False,
                    separators=(",", ":"),
                ).encode()
            ).hexdigest()
            assert actual == expected_digest


def selected_migrations(installed_version):
    import subprocess
    import sys

    script = """
import json, logging, sys
from server.config.models import AppConfig, RDSConfig
from server.migrate.script_selector import ScriptSelector
config = AppConfig(rds=RDSConfig('unused',3306,'unused','','mariadb','internal'),repo_path=sys.argv[1])
selector = ScriptSelector(config, logging.getLogger('test'))
print(json.dumps([selector.find_init_sql('bkn-agent'),selector.select_upgrade_scripts('bkn-agent',sys.argv[2])]))
"""
    result = subprocess.run(
        [sys.executable, "-c", script, str(ROOT / "migrations"), installed_version],
        cwd=ROOT / "data-migrator",
        capture_output=True,
        text=True,
        check=True,
    )
    return json.loads(result.stdout)


def test_shared_migrator_selects_new_snapshot_and_all_upgrade_deltas():
    fresh, upgrade = selected_migrations("0.2.0")
    assert fresh == [str(MIGRATIONS / "0.3.1/init.sql"), "0.3.1"]
    assert upgrade == [
        [
            [
                "0.2.1",
                [
                    str(STUDIO),
                    str(PROVENANCE),
                    str(PROVENANCE_UPGRADE),
                    str(SETTINGS),
                    str(VERSIONS),
                    str(CYPHER),
                    str(METRIC_DESIGN),
                    str(SEMANTIC_LANGUAGE),
                    str(GRAPH_EXPLORER),
                    str(CLAIM_LOCALES),
                    str(PROMPT_INDEX),
                    str(RESOURCE_ID_LIMITS),
                    str(DRAFTER),
                    str(METRIC_DESIGN_BUDGET),
                    str(SEMANTIC_API_NAME),
                    str(BUILTIN_LOCALES),
                    str(SEMANTIC_NAMING),
                    str(REQUIREMENTS),
                    str(ANSWER_JUDGE),
                    str(ANSWER_JUDGE_EXPECT),
                    str(REQUIREMENTS_V2),
                    str(REQUIREMENTS_V3),
                    str(REQUIREMENTS_V4),
                    str(SOURCE_LANGUAGE),
                    str(ANSWER_JUDGE_REASON),
                    str(REQUIREMENTS_V5),
                    str(REQUIREMENTS_V6),
                    str(ONTOLOGY_ASK),
                    str(METRIC_DESIGN_LOCALE),
                    str(ONTOLOGY_ASK_REVISIONS),
                    str(RETIRE_DRAFTER),
                    str(REQUIREMENTS_V7),
                    str(ONTOLOGY_ASK_V3),
                    str(ONTOLOGY_ASK_V4),
                    str(CONCEPT_SEED),
                    str(ONTOLOGY_ASK_V5),
                    str(CONCEPT_BUDGET),
                    str(DOCUMENT_SEED),
                    str(CONCEPT_NATIVE),
                    str(PUBLISH_BUILTINS),
                ],
            ],
            ["0.2.2", [str(GRAPH_EXPLORER_V2), str(ANALYSIS_WRITER), str(EVAL_ASSISTANT), str(SEMANTIC_DROP_API_NAME), str(GRAPH_EXPLORER_V2_CRLF), str(SMART_QA_V2)]],
            ["0.3.0", [str(TASK_PROGRESS), str(SMART_QA_V3), str(CYPHER_GENERATION_V2), str(SMART_QA_V4), str(SMART_QA_V5), str(SMART_QA_V6), str(SMART_QA_V7), str(SMART_QA_V8), str(SMART_QA_V9), str(SMART_QA_V10)]],
            ["0.3.1", [str(GLOBAL_ASSISTANT)]],
        ],
        "0.3.1",
        True,
    ]


def test_claim_prompt_translation_is_idempotent_and_preserves_custom_content():
    with database() as db:
        apply(db, PROVENANCE)
        apply(db, VERSIONS)
        prompt_id = "business_provenance_claim_attribution_prompt"
        original = db.execute("SELECT f_content FROM t_agent_prompt_version WHERE f_prompt_id=?", (prompt_id,)).fetchone()[0]
        apply(db, CLAIM_LOCALES)
        translated = db.execute("SELECT f_localized_content FROM t_agent_prompt_version WHERE f_prompt_id=?", (prompt_id,)).fetchone()[0]
        assert json.loads(translated)["en-US"].startswith("You are the OpenBKN business-provenance")
        # The same JSON keys and strict evidence contract appear in both languages.
        for term in ("judgment_text", "display_text", "primary", "supporting", "disclosures", "question_quote", "answer_quote", "occurrence", "result_texts", "subject_text", "predicate_text", "evidence_fact_ids", "support_status"):
            assert term in original and term in translated
        before = snapshot(db)
        apply(db, CLAIM_LOCALES)
        assert snapshot(db) == before
        assert db.execute("SELECT f_content FROM t_agent_prompt_version WHERE f_prompt_id=?", (prompt_id,)).fetchone()[0] == original

    for field, value in (("f_content", "Administrator prompt"), ("f_create_user", "administrator"), ("f_vars_schema", '{"type":"object"}'), ("f_localized_content", '{"en-US":"Existing custom translation"}')):
        with database() as db:
            apply(db, PROVENANCE)
            db.execute("ALTER TABLE t_agent_prompt_version ADD COLUMN f_localized_content TEXT")
            db.execute(f"UPDATE t_agent_prompt_version SET {field}=? WHERE f_prompt_id=?", (value, prompt_id))
            before = snapshot(db)
            apply(db, CLAIM_LOCALES)
            assert snapshot(db) == before


def naming_locales_text():
    """The v6 translation backfill at the end of 17, which the fresh snapshot ends with too."""
    text = SEMANTIC_NAMING.read_text()
    return text[text.index("-- Attach the zh-CN"):]


def requirements_locales_text():
    """The v7 translation backfill at the end of 33, which the fresh snapshot ends with too."""
    text = REQUIREMENTS_V7.read_text()
    return text[text.index("-- Attach the zh-CN"):]


def answer_judge_locales_text():
    """The translation backfill of the judge's v3 at the end of 26, which the fresh snapshot ends with too."""
    text = ANSWER_JUDGE_REASON.read_text()
    return text[text.index("-- Attach the zh-CN"):]


def ontology_ask_locales_text():
    """The translation backfill of v4 at the end of 35, which the fresh snapshot ends with too."""
    text = ONTOLOGY_ASK_V4.read_text()
    return text[text.index("-- Attach the zh-CN"):]


def ontology_ask_v5_locales_text():
    text = ONTOLOGY_ASK_V5.read_text()
    return text[text.index("-- Attach the zh-CN"):]


def native_concept_seed_text():
    text = CONCEPT_NATIVE.read_text()
    return text[text.index("-- Fresh native concept defaults."):text.index("-- Upgrade existing official concept defaults.")].rstrip()+"\n"


def graph_explorer_v2_locales_text():
    text = GRAPH_EXPLORER_V2.read_text()
    return text[text.index("-- Attach the zh-CN"):]


def smart_qa_v2_locales_text():
    text = SMART_QA_V2.read_text()
    return text[text.index("-- Attach the zh-CN"):]


def test_fresh_snapshot_ends_with_the_locale_and_index_upgrades():
    # The fresh-install snapshot applies the same locale backfill and binding index as an upgrade.
    assert (MIGRATIONS / "0.2.1/init.sql").read_text().endswith(
        "\n" + CLAIM_LOCALES.read_text() + "\n" + PROMPT_INDEX.read_text() + "\n" + BUILTIN_LOCALES.read_text()
        + "\n" + naming_locales_text() + "\n" + requirements_locales_text() + "\n" + answer_judge_locales_text()
        + "\n" + ontology_ask_locales_text()
        + "\n" + METRIC_DESIGN_LOCALE.read_text()
        + "\n" + ontology_ask_v5_locales_text() + "\n\n" + DOCUMENT_SEED.read_text()
        + "\n" + native_concept_seed_text()
    )
    assert (MIGRATIONS / "0.2.2/init.sql").read_text().endswith("\n" + EVAL_ASSISTANT.read_text())
    # The seed itself sits with the other seeds, before the locale column is added; a fresh
    # install starts at v6, so its prompt is the body 28 writes.
    init = (MIGRATIONS / "0.2.1/init.sql").read_text()
    assert init.index(SOURCE_LANGUAGE.read_text()) < init.index("insert into t_agent_prompt_version")
    seed = init.index("-- bkn-project-requirements:")
    v7 = [s for s in statements(REQUIREMENTS_V7) if s.startswith("insert into t_agent_prompt_version")][0]
    body = v7[v7.index("select v.f_prompt_id, 7,") + len("select v.f_prompt_id, 7,"):v7.index("v.f_vars_schema,")].strip()
    assert init.index("select 'bkn-project-requirements-prompt', 7, 'en-US',\n    " + body, seed) < init.index(CLAIM_LOCALES.read_text())
    # The judge is seeded at its latest version, after the other seeds and before the locale column.
    assert seed < init.index("-- bkn-project-answer-judge:") < init.index(CLAIM_LOCALES.read_text())
    # Ask AI is seeded after the judge and before the locale column, its source language marked; a
    # fresh install starts at v4, so its prompt is the body 35 writes.
    ask = init.index("-- bkn-project-ontology-ask:")
    assert init.index("-- bkn-project-answer-judge:") < ask < init.index(CLAIM_LOCALES.read_text())
    v5 = [s for s in statements(ONTOLOGY_ASK_V5) if s.startswith("insert into t_agent_prompt_version")][0]
    body = v5[v5.index("select v.f_prompt_id, 5, 'en-US',") + len("select v.f_prompt_id, 5, 'en-US',"):v5.index("v.f_vars_schema,")].strip()
    assert init.index("select 'bkn-project-ontology-ask-prompt', 5, 'en-US',\n    " + body, ask) < init.index(CLAIM_LOCALES.read_text())


def test_fresh_snapshot_seeds_graph_explorer_v2_and_the_analysis_writer():
    init = (MIGRATIONS / "0.2.2/init.sql").read_text()
    # Graph explorer is seeded before the locale column; a fresh install starts at v2, so its
    # prompt is the body 04 writes, and it attaches the same translations as the upgrade.
    explorer = init.index("-- graph_explorer:")
    v2 = [s for s in statements(GRAPH_EXPLORER_V2) if s.startswith("insert into t_agent_prompt_version")][0]
    body = v2[v2.index("select v.f_prompt_id, 2, 'zh-CN',") + len("select v.f_prompt_id, 2, 'zh-CN',"):v2.index("v.f_vars_schema,")].strip()
    assert explorer < init.index("select 'graph_explorer_prompt', 2, 'zh-CN', " + body.replace("\\n", "\n"), explorer) < init.index(CLAIM_LOCALES.read_text())
    assert init.endswith("\n" + smart_qa_v2_locales_text() + "\n" + graph_explorer_v2_locales_text() + "\n" + ANALYSIS_WRITER.read_text() + "\n" + EVAL_ASSISTANT.read_text())
    # Smart Q&A is seeded the same way: a fresh install starts at the body 24 writes.
    qa = init.index("-- studio_smart_qa:")
    v2 = [s for s in statements(SMART_QA_V2) if s.startswith("insert into t_agent_prompt_version")][0]
    body = v2[v2.index("select v.f_prompt_id, 2, 'zh-CN',") + len("select v.f_prompt_id, 2, 'zh-CN',"):v2.index("v.f_vars_schema,")].strip()
    assert qa < init.index("select 'studio_smart_qa_prompt', 2, 'zh-CN', " + body.replace("\\n", "\n"), qa) < init.index(CLAIM_LOCALES.read_text())


def test_030_snapshot_is_the_022_one_with_the_task_progress_column_without_the_agents_an_edition_seeds():
    new = (MIGRATIONS / "0.3.0/init.sql").read_text()
    assert "    f_output           mediumtext   null,\n    f_progress         json         null,\n" in new
    for agent in EDITION_RESERVED_AGENT_IDS:
        assert f"'{agent}'" not in new and f"'{agent}_prompt'" not in new, agent
    with database() as old, database() as fresh:
        apply(old, MIGRATIONS / "0.2.2/init.sql")
        apply(fresh, MIGRATIONS / "0.3.0/init.sql")
        # Apart from smart Q&A, which starts at the v10 body instead of the v2 one.
        v10 = qa_prompt_version(fresh, 10)
        old.execute("UPDATE t_agent_prompt_version SET f_version=10,f_content=?,f_localized_content=? WHERE f_prompt_id='studio_smart_qa_prompt' AND f_version=2",
                    (v10["f_content"], v10["f_localized_content"]))
        old.execute("UPDATE t_agent_prompt SET f_current_version=10 WHERE f_prompt_id='studio_smart_qa_prompt' AND f_current_version=2")
        old.execute("UPDATE t_agent_version SET f_prompt_version=10 WHERE f_agent_id='studio_smart_qa' AND f_prompt_version=2")
        assert snapshot(fresh) == [core_rows(rows) for rows in snapshot(old)]
        # The global assistant comes with 0.3.1.
        assert {row[0] for row in snapshot(fresh)[0]} == set(CORE_BUILTIN_AGENT_IDS) - {"global_assistant", "assistant_worker"}


def test_fresh_snapshot_is_the_021_one_without_the_agents_an_edition_seeds():
    # Apart from graph explorer v2, resource semantic understanding v7 and the two new seeds, the
    # 0.2.2 snapshot is the 0.2.1 one without the Agents an edition now seeds.
    with database() as old, database() as new:
        apply(old, MIGRATIONS / "0.2.1/init.sql")
        apply(new, MIGRATIONS / "0.2.2/init.sql")
        agents = {row[0] for row in new.execute("SELECT f_agent_id FROM t_agent")}
        old_agents = {row[0] for row in old.execute("SELECT f_agent_id FROM t_agent")}
        assert agents == (old_agents - set(BKN_PROJECT_AGENT_IDS)) | {"analysis_writer", "eval_assistant"}
        assert not agents & set(BKN_PROJECT_AGENT_IDS)
        prompts = {row[0] for row in new.execute("SELECT f_prompt_id FROM t_agent_prompt")}
        assert not prompts & {agent + "-prompt" for agent in BKN_PROJECT_AGENT_IDS}
        for agent in agents - {"graph_explorer", "studio_smart_qa", "analysis_writer", "eval_assistant", "resource-semantic-understanding"}:
            assert item_from_db(old, agent) == item_from_db(new, agent)


@pytest.mark.parametrize("release", ["v0.1.4", "v0.1.5"])
def test_older_ee_defaults_receive_timeout_and_prompt_fixes(release):
    with database() as db, database() as defaults:
        apply(defaults, PROVENANCE)
        expected = item_from_db(defaults, "business_provenance_optimizer")
        apply(db, ROOT / f"infra/bkn-agent/fixtures/upgrades/provenance-{release}.sql")
        old_agent = dict(db.execute("SELECT * FROM t_agent").fetchone())
        old_content = db.execute(
            "SELECT f_content FROM t_agent_prompt_version"
        ).fetchone()[0]
        for delta in sorted((MIGRATIONS / "0.2.1").glob("[0-9][0-9]-*.sql")):
            apply(db, delta)
        actual = item_from_db(db, "business_provenance_optimizer")
        assert actual["spec"]["limits"]["timeout_s"] == 600
        assert actual["prompt"]["content"] == expected["prompt"]["content"]
        assert (
            db.execute(
                "SELECT f_current_version FROM t_agent_prompt WHERE f_prompt_id=?",
                (actual["prompt"]["prompt_id"],),
            ).fetchone()[0]
            == 2
        )
        assert (
            db.execute(
                "SELECT f_content FROM t_agent_prompt_version WHERE f_prompt_id=? AND f_version=1",
                (actual["prompt"]["prompt_id"],),
            ).fetchone()[0]
            == old_content
        )
        row = dict(
            db.execute(
                "SELECT * FROM t_agent WHERE f_agent_id='business_provenance_optimizer'"
            ).fetchone()
        )
        for key in old_agent:
            if key not in {"f_limits", "f_update_user", "f_update_time"}:
                assert row[key] == old_agent[key]
        before = snapshot(db)
        apply(db, MIGRATIONS / "0.2.1/03-upgrade-business-provenance-defaults.sql")
        assert snapshot(db) == before


def old_provenance(db):
    apply(db, ROOT / "infra/bkn-agent/fixtures/upgrades/provenance-v0.1.5.sql")


def test_legacy_upgrade_keeps_customer_configuration_and_administrator_rollback():
    with database() as db:
        old_provenance(db)
        db.execute(
            "UPDATE t_agent SET f_model='customer',f_status='draft',f_update_user='administrator'"
        )
        # Even the old official content is preserved after an administrator's rollback.
        db.execute("UPDATE t_agent_prompt SET f_update_user='administrator'")
        before = snapshot(db)
        apply(db, PROVENANCE_UPGRADE)
        assert snapshot(db) == before


def test_custom_prompt_and_limits_are_protected_independently():
    with database() as db:
        old_provenance(db)
        db.execute(
            "UPDATE t_agent_prompt_version SET f_content='customer shared Prompt'"
        )
        apply(db, PROVENANCE_UPGRADE)
        item = item_from_db(db, "business_provenance_optimizer")
        assert item["prompt"]["content"] == "customer shared Prompt"
        assert item["spec"]["limits"]["timeout_s"] == 600
        assert (
            db.execute("SELECT COUNT(*) FROM t_agent_prompt_version").fetchone()[0] == 1
        )
    with database() as db:
        old_provenance(db)
        limits = {
            "max_turns": 3,
            "max_tool_calls": 12,
            "timeout_s": 180,
            "max_output_tokens": 8192,
        }
        db.execute("UPDATE t_agent SET f_limits=?", (json.dumps(limits),))
        apply(db, PROVENANCE_UPGRADE)
        item = item_from_db(db, "business_provenance_optimizer")
        assert item["spec"]["limits"] == limits
        assert (
            db.execute("SELECT COUNT(*) FROM t_agent_prompt_version").fetchone()[0] == 2
        )


@pytest.mark.parametrize(
    "change", ["foreign_owner", "custom_reference", "prompt_variables"]
)
def test_legacy_upgrade_does_not_touch_unrelated_or_custom_prompt_configuration(change):
    with database() as db:
        old_provenance(db)
        if change == "foreign_owner":
            db.execute("UPDATE t_agent SET f_create_user='foreign'")
        elif change == "custom_reference":
            db.execute("UPDATE t_agent SET f_prompt_id='customer_prompt'")
        else:
            db.execute("UPDATE t_agent SET f_update_user='administrator'")
            db.execute("UPDATE t_agent_prompt_version SET f_vars_schema='{}'")
        before = snapshot(db)
        apply(db, PROVENANCE_UPGRADE)
        assert snapshot(db) == before


def test_legacy_upgrade_never_overwrites_or_activates_a_colliding_customer_version():
    with database() as db:
        old_provenance(db)
        db.execute(
            "INSERT INTO t_agent_prompt_version VALUES('business_provenance_optimizer_prompt',2,'customer draft',null,'administrator',2000)"
        )
        before = snapshot(db)
        apply(db, PROVENANCE_UPGRADE)
        after = snapshot(db)
        assert after[1:] == before[1:]
        assert (
            db.execute("SELECT f_current_version FROM t_agent_prompt").fetchone()[0]
            == 1
        )


def test_interrupted_legacy_prompt_upgrade_can_resume_without_duplicate_versions():
    with database() as db:
        old_provenance(db)
        apply(db, PROVENANCE_UPGRADE, limit=2)
        assert (
            db.execute("SELECT f_current_version FROM t_agent_prompt").fetchone()[0]
            == 1
        )
        assert (
            db.execute("SELECT COUNT(*) FROM t_agent_prompt_version").fetchone()[0] == 2
        )
        apply(db, PROVENANCE_UPGRADE)
        assert (
            db.execute("SELECT f_current_version FROM t_agent_prompt").fetchone()[0]
            == 2
        )
        before = snapshot(db)
        apply(db, PROVENANCE_UPGRADE)
        assert snapshot(db) == before


def test_imported_legacy_prompt_with_a_higher_current_version_keeps_its_history():
    with database() as db:
        old_provenance(db)
        db.execute("UPDATE t_agent_prompt_version SET f_version=7")
        db.execute("UPDATE t_agent_prompt SET f_current_version=7")
        apply(db, PROVENANCE_UPGRADE)
        assert (
            db.execute("SELECT f_current_version FROM t_agent_prompt").fetchone()[0]
            == 8
        )
        assert [
            row[0]
            for row in db.execute(
                "SELECT f_version FROM t_agent_prompt_version ORDER BY f_version"
            )
        ] == [7, 8]


def test_legacy_fixture_uses_the_same_json_null_encoding_as_the_original_orm():
    from sqlalchemy.dialects.sqlite import dialect

    from app.models import PromptVersionRow

    encode = PromptVersionRow.__table__.c.f_vars_schema.type.bind_processor(dialect())
    with database() as db:
        old_provenance(db)
        assert (
            db.execute("SELECT f_vars_schema FROM t_agent_prompt_version").fetchone()[0]
            == encode(None)
            == "null"
        )


def test_sql_null_legacy_schema_also_upgrades_and_custom_agent_variables_are_preserved():
    with database() as db:
        old_provenance(db)
        db.execute("UPDATE t_agent_prompt_version SET f_vars_schema=NULL")
        db.execute("UPDATE t_agent SET f_prompt_vars_schema=NULL")
        apply(db, PROVENANCE_UPGRADE)
        assert (
            db.execute("SELECT f_current_version FROM t_agent_prompt").fetchone()[0]
            == 2
        )
    with database() as db:
        old_provenance(db)
        db.execute(
            "UPDATE t_agent SET f_prompt_vars_schema='{}',f_update_user='administrator'"
        )
        before = snapshot(db)
        apply(db, PROVENANCE_UPGRADE)
        assert snapshot(db) == before


def test_already_updated_prompt_does_not_get_a_redundant_history_version():
    with database() as db:
        apply(db, PROVENANCE)
        db.execute(
            "UPDATE t_agent SET f_limits=json_set(f_limits,'$.timeout_s',180) WHERE f_agent_id='business_provenance_optimizer'"
        )
        prompt_before = snapshot(db)[1:]
        apply(db, PROVENANCE_UPGRADE)
        assert (
            item_from_db(db, "business_provenance_optimizer")["spec"]["limits"][
                "timeout_s"
            ]
            == 600
        )
        assert snapshot(db)[1:] == prompt_before


@pytest.mark.parametrize("release", ["0.1.4", "0.1.5"])
def test_real_migrator_selected_cross_version_chain_preserves_semantic_agents(release):
    with database() as db, database() as defaults:
        # Product v0.1.4 shipped the Agent component schema at 0.1.3.
        schema_version = "0.1.3" if release == "0.1.4" else release
        apply(db, MIGRATIONS / schema_version / "init.sql")
        apply(db, ROOT / f"infra/bkn-agent/fixtures/upgrades/provenance-v{release}.sql")
        semantic_before = [
            dict(row)
            for row in db.execute(
                "SELECT * FROM t_agent WHERE f_agent_id IN ('resource-semantic-understanding','catalog-semantic-understanding')"
            )
        ]
        _, upgrade = selected_migrations(schema_version)
        assert upgrade[1] == "0.3.1"
        for _, paths in upgrade[0]:
            for path in paths:
                apply(db, Path(path))
        apply(defaults, PROVENANCE)
        current = item_from_db(db, "business_provenance_optimizer")
        assert current["spec"]["limits"]["timeout_s"] == 600
        assert (
            current["prompt"]["content"]
            == item_from_db(defaults, "business_provenance_optimizer")["prompt"][
                "content"
            ]
        )
        assert [
            dict(row)
            for row in db.execute(
                "SELECT * FROM t_agent WHERE f_agent_id IN ('resource-semantic-understanding','catalog-semantic-understanding')"
            )
        ] == semantic_before
        versions = dict(
            db.execute("SELECT f_prompt_id,f_current_version FROM t_agent_prompt")
        )
        assert versions["resource-semantic-understanding-prompt"] == 7
        assert versions["catalog-semantic-understanding-prompt"] == 2


def test_owner_credential_rollback_is_not_mistaken_for_an_untouched_default():
    with database() as db, database() as defaults:
        old_provenance(db)
        apply(defaults, PROVENANCE)
        new_content = item_from_db(defaults, "business_provenance_optimizer")["prompt"][
            "content"
        ]
        db.execute(
            "INSERT INTO t_agent_prompt_version VALUES('business_provenance_optimizer_prompt',2,?,NULL,'bdd59f76-19c3-58b0-bf5f-082c4c3cbddb',2000)",
            (new_content,),
        )
        # Existing rollback_prompt keeps the creator and changes the head timestamp.
        db.execute("UPDATE t_agent_prompt SET f_current_version=1,f_update_time=3000")
        prompt_before = snapshot(db)[1:]
        apply(db, PROVENANCE_UPGRADE)
        assert snapshot(db)[1:] == prompt_before


def test_every_agent_starts_with_one_current_version():
    with database() as db:
        apply(db, Path(selected_migrations("0.0.0")[0][0]))
        rows = {
            row["f_agent_id"]: dict(row)
            for row in db.execute("SELECT * FROM t_agent_version WHERE f_current=1")
        }
        agents = [
            row["f_agent_id"] for row in db.execute("SELECT f_agent_id FROM t_agent")
        ]
        assert sorted(rows) == sorted(agents)
        assert db.execute(
            "SELECT count(*) FROM t_agent_version WHERE f_current=1"
        ).fetchone()[0] == len(agents)
        assert all(row["f_version"] == 1 for row in rows.values())
        assert all(row["f_current"] == 1 for row in rows.values())
        # A fresh installation restores to its initialized current defaults.
        initial = db.execute(
            "SELECT f_prompt_version FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_initial=1"
        ).fetchone()
        assert initial[0] == 7
        assert all(row["f_initial"] == 1 for row in rows.values())
        qa = db.execute(
            "SELECT f_model, f_tools, f_limits FROM t_agent WHERE f_agent_id='studio_smart_qa'"
        ).fetchone()
        assert (
            rows["studio_smart_qa"]["f_tools"],
            rows["studio_smart_qa"]["f_limits"],
        ) == (
            qa["f_tools"],
            qa["f_limits"],
        )
        assert rows["resource-semantic-understanding"]["f_prompt_version"] == 7

        # Running the delta again adds nothing.
        apply(db, VERSIONS)
        assert db.execute("SELECT count(*) FROM t_agent_version").fetchone()[0] == len(
            rows
        )


def test_version_snapshot_tolerates_null_tools_and_model_in_older_rows():
    with database() as db:
        db.execute(
            "INSERT INTO t_agent(f_agent_id, f_name, f_mode, f_model, f_tools, f_update_user)"
            " VALUES ('legacy', 'Legacy', 'chat', NULL, NULL, 'u')"
        )
        apply(db, VERSIONS)
        row = db.execute(
            "SELECT f_model, f_tools, f_initial FROM t_agent_version WHERE f_agent_id='legacy'"
        ).fetchone()
        assert (row["f_model"], row["f_tools"], row["f_initial"]) == ("", "[]", 0)


def test_cypher_generation_seed_reads_schema_and_runs_cypher_only():
    with database() as db:
        apply(db, CYPHER)
        item = item_from_db(db, "cypher_generation")
        assert item["spec"]["status"] == "draft"
        assert item["spec"]["model"] == ""
        assert item["spec"]["tools"] == [
            {
                "type": "context_loader",
                "profile": "full",
                "allowed_tools": [
                    "get_kn_detail",
                    "search_schema",
                    "get_object_types",
                    "get_relation_types",
                    "search_instance",
                    "run_cypher",
                ],
            }
        ]
        # Callers read the query out of a cypher fence and run it unchanged, so
        # the Prompt asks for complete queries only and names the virtual edge.
        content = item["prompt"]["content"]
        assert "```cypher" in content
        assert "relationType" in content
        assert "始终写完整查询" in content
        # Complete queries draw only what RETURN lists: a node-only answer to
        # a relationship question must not pass the Agent's own check.
        assert "RETURN p, r, m" in content
        assert "只有节点不算通过" in content
        # Any graph of connected nodes needs its relationships, not only relationship questions.
        assert "返回了两个以上相连的节点时" in content
        # Explaining an existing query is the same Agent: it must not rewrite the query
        # or squeeze the explanation into the one-line output rule.
        assert "解释查询" in content
        assert "只解释，不执行" in content
        assert "不写新查询，也不改写原查询" in content
        # The graph dedups nodes itself; the syntax limit lives in run_cypher's description.
        assert "不要为了图上干净而去重" in content
        # An ambiguous question gets the common reading, not minutes of deliberation.
        assert "按最常见的理解直接写，不反复权衡" in content
        # Anonymous relationships return no relation values, so the graph draws no lines.
        assert "MATCH 里的每条关系都起变量名" in content
        # A question the network cannot answer ends early with the reason, not more attempts.
        assert "答不了就尽早停" in content
        assert "片段" not in content
        assert "图探索" not in content and "画布" not in content
        rows = db.execute(
            "SELECT f_version, f_initial, f_current, f_prompt_version FROM t_agent_version"
            " WHERE f_agent_id='cypher_generation'"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(1, 1, 1, 1)]
        # A generation that cannot finish in two minutes is better given up than waited on.
        limits = db.execute(
            "SELECT f_limits FROM t_agent WHERE f_agent_id='cypher_generation'"
        ).fetchone()[0]
        assert json.loads(limits)["timeout_s"] == 120


def drafter_rows(db):
    """The rows of bkn-project-drafter: its Agent, Agent versions, prompt and prompt versions."""
    return [
        db.execute(query, (key,)).fetchone()[0]
        for query, key in (
            ("SELECT COUNT(*) FROM t_agent WHERE f_agent_id=?", "bkn-project-drafter"),
            ("SELECT COUNT(*) FROM t_agent_version WHERE f_agent_id=?", "bkn-project-drafter"),
            ("SELECT COUNT(*) FROM t_agent_prompt WHERE f_prompt_id=?", "bkn-project-drafter-prompt"),
            ("SELECT COUNT(*) FROM t_agent_prompt_version WHERE f_prompt_id=?", "bkn-project-drafter-prompt"),
        )
    ]


def others(db):
    """The snapshot without bkn-project-drafter's rows."""
    return [[row for row in table if "bkn-project-drafter" not in row[0]] for table in snapshot(db)]


def drafter_state(db):
    """bkn-project-drafter as 13 seeds it, with an operator's later prompt and Agent versions."""
    apply(db, CLAIM_LOCALES)
    apply(db, DRAFTER)
    db.execute(
        "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time)"
        " VALUES('bkn-project-drafter-prompt',2,'operator prompt',null,'operator',2000)"
    )
    db.execute(
        "INSERT INTO t_agent_version(f_agent_id,f_version,f_model,f_tools,f_limits,f_prompt_version,f_changes,"
        "f_initial,f_current,f_deleted,f_create_user,f_create_time)"
        " VALUES('bkn-project-drafter',2,'custom','[]',null,2,'[\"model\"]',0,0,0,'operator',2000)"
    )
    apply(db, ANSWER_JUDGE)


def test_fresh_install_does_not_seed_the_project_drafter():
    with database() as db:
        apply(db, Path(selected_migrations("0.0.0")[0][0]))
        assert drafter_rows(db) == [0, 0, 0, 0]
        assert "bkn-project-drafter" not in BUILTIN_AGENT_IDS


def test_retiring_the_project_drafter_removes_its_rows_only_and_can_run_again():
    with database() as db:
        drafter_state(db)
        assert drafter_rows(db) == [1, 2, 1, 2]
        kept = others(db)
        apply(db, RETIRE_DRAFTER)
        assert drafter_rows(db) == [0, 0, 0, 0]
        assert others(db) == kept
        apply(db, RETIRE_DRAFTER)
        assert snapshot(db) == kept


@pytest.mark.parametrize("limit", range(1, 4))
def test_retiring_the_project_drafter_resumes_between_statements(limit):
    with database() as db, database() as expected:
        for connection in (db, expected):
            drafter_state(connection)
        apply(expected, RETIRE_DRAFTER)
        apply(db, RETIRE_DRAFTER, limit=limit)
        apply(db, RETIRE_DRAFTER)
        assert snapshot(db) == snapshot(expected)


def test_retiring_keeps_an_agent_of_that_id_someone_else_created():
    with database() as db:
        drafter_state(db)
        db.execute("UPDATE t_agent SET f_create_user='operator' WHERE f_agent_id='bkn-project-drafter'")
        before = snapshot(db)
        apply(db, RETIRE_DRAFTER)
        assert snapshot(db) == before


def test_retiring_keeps_the_prompt_while_another_agent_uses_it():
    with database() as db:
        drafter_state(db)
        db.execute(
            "UPDATE t_agent SET f_prompt_id='bkn-project-drafter-prompt' WHERE f_agent_id='bkn-project-answer-judge'"
        )
        apply(db, RETIRE_DRAFTER)
        assert drafter_rows(db) == [0, 0, 1, 2]


def test_metric_designer_seed_is_tool_free_and_draft():
    with database() as db:
        apply(db, METRIC_DESIGN)
        item = item_from_db(db, "object_metric_designer")
        assert item["spec"]["status"] == "draft"
        assert item["spec"]["model"] == ""
        assert item["spec"]["tools"] == []
        assert item["spec"]["skills"] == []
        assert item["spec"]["limits"]["max_tool_calls"] == 0
        assert item["spec"]["limits"]["max_output_tokens"] == 8192
        assert "save, publish, delete, or upgrade metrics" in item["prompt"]["content"]
        apply(db, METRIC_DESIGN)
        assert db.execute("SELECT COUNT(*) FROM t_agent WHERE f_agent_id='object_metric_designer'").fetchone()[0] == 1


FORMERLY_DRAFT = ("studio_smart_qa", "cypher_generation", "graph_explorer", "object_metric_designer")


def test_fresh_install_publishes_every_builtin_agent():
    # Platform features call built-in Agents directly; a draft answers as missing.
    with database() as db:
        apply(db, Path(selected_migrations("0.0.0")[0][0]))
        statuses = dict(db.execute("SELECT f_agent_id, f_status FROM t_agent"))
        assert statuses == {agent_id: "published" for agent_id in CORE_BUILTIN_AGENT_IDS}


def test_upgrade_publishes_draft_builtin_seeds_and_nothing_else():
    with database() as db:
        for path in (STUDIO, CYPHER, METRIC_DESIGN, GRAPH_EXPLORER):
            apply(db, path)
        db.execute(
            "INSERT INTO t_agent(f_agent_id,f_name,f_status) VALUES('customer','Customer','draft')"
        )
        db.execute("UPDATE t_agent SET f_model='custom' WHERE f_agent_id='graph_explorer'")
        before = snapshot(db)
        apply(db, PUBLISH_BUILTINS)
        statuses = dict(db.execute("SELECT f_agent_id, f_status FROM t_agent"))
        assert statuses == {**{agent_id: "published" for agent_id in FORMERLY_DRAFT}, "customer": "draft"}
        # Only the status column changes; the administrator's model stays.
        after = snapshot(db)
        status = [row[1] for row in db.execute("PRAGMA table_info(t_agent)")].index("f_status")
        strip = lambda rows: [row[:status] + row[status + 1:] for row in rows]
        assert strip(after[0]) == strip(before[0])
        assert after[1:] == before[1:]
        apply(db, PUBLISH_BUILTINS)
        assert snapshot(db) == after


def test_metric_designer_budget_upgrade_only_changes_untouched_default():
    with database() as db:
        apply(db, METRIC_DESIGN)
        original = {"max_turns": 6, "max_tool_calls": 0, "timeout_s": 120, "max_output_tokens": 4096}
        db.execute("UPDATE t_agent SET f_limits=? WHERE f_agent_id='object_metric_designer'", (json.dumps(original),))
        apply(db, METRIC_DESIGN_BUDGET)
        upgraded = json.loads(db.execute("SELECT f_limits FROM t_agent WHERE f_agent_id='object_metric_designer'").fetchone()[0])
        assert upgraded == {**original, "max_output_tokens": 8192}
        apply(db, METRIC_DESIGN_BUDGET)
        assert json.loads(db.execute("SELECT f_limits FROM t_agent WHERE f_agent_id='object_metric_designer'").fetchone()[0]) == upgraded
        custom = {**original, "max_output_tokens": 5000}
        db.execute("UPDATE t_agent SET f_limits=? WHERE f_agent_id='object_metric_designer'", (json.dumps(custom),))
        apply(db, METRIC_DESIGN_BUDGET)
        assert json.loads(db.execute("SELECT f_limits FROM t_agent WHERE f_agent_id='object_metric_designer'").fetchone()[0]) == custom


@pytest.mark.parametrize("completed", [1, 2])
def test_partial_cypher_seed_is_retryable_without_an_unfinished_agent(completed):
    with database() as db:
        apply(db, CYPHER, limit=completed)
        assert db.execute("SELECT COUNT(*) FROM t_agent").fetchone()[0] == 0
        apply(db, CYPHER)
        assert db.execute("SELECT COUNT(*) FROM t_agent").fetchone()[0] == 1
        assert db.execute("SELECT COUNT(*) FROM t_agent_version").fetchone()[0] == 1


def test_conflicting_cypher_prompt_is_not_taken_over():
    with database() as db:
        db.execute(
            "INSERT INTO t_agent_prompt VALUES('cypher_generation_prompt','customer',7,'customer',1)"
        )
        before = snapshot(db)
        with pytest.raises(sqlite3.IntegrityError):
            apply(db, CYPHER)
        assert snapshot(db) == before


def test_semantic_output_language_prompt_upgrade_preserves_history_and_configuration():
    with database() as db:
        apply(db, MIGRATIONS / "0.2.0/init.sql")
        apply(db, VERSIONS)
        old_prompt = item_from_db(db, "resource-semantic-understanding")["prompt"][
            "content"
        ]
        db.execute(
            "UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='resource-semantic-understanding'"
        )
        apply(db, SEMANTIC_LANGUAGE)
        prompt = item_from_db(db, "resource-semantic-understanding")["prompt"][
            "content"
        ]
        assert prompt.startswith(old_prompt)
        assert "options.language" in prompt and "en-US" in prompt and "zh-CN" in prompt
        assert "display_name、description、自然语言 warnings" in prompt
        assert "技术字段 name、ID、类型" in prompt
        assert "不要仅为翻译而重写已有用户元数据" in prompt
        original = db.execute(
            "SELECT f_content FROM t_agent_prompt_version WHERE f_prompt_id='resource-semantic-understanding-prompt' AND f_version=3"
        ).fetchone()
        assert original[0] == old_prompt
        current = db.execute(
            "SELECT f_model,f_prompt_version FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_current=1"
        ).fetchall()
        assert [tuple(row) for row in current] == [("custom-model", 4)]
        before = snapshot(db)
        apply(db, SEMANTIC_LANGUAGE)
        assert snapshot(db) == before


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback"])
def test_semantic_output_language_upgrade_preserves_operator_prompt_choices(
    customization,
):
    with database() as db:
        apply(db, MIGRATIONS / "0.2.0/init.sql")
        apply(db, VERSIONS)
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt' WHERE f_prompt_id='resource-semantic-understanding-prompt' AND f_version=3"
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version VALUES('resource-semantic-understanding-prompt',4,'custom newer prompt',null,'operator',2000)"
            )
            if customization == "higher-version":
                db.execute(
                    "UPDATE t_agent_prompt SET f_current_version=4 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
                )
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
                )
        before = snapshot(db)
        apply(db, SEMANTIC_LANGUAGE)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 8))
def test_semantic_output_language_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            apply(connection, MIGRATIONS / "0.2.0/init.sql")
            apply(connection, VERSIONS)
            if customized:
                connection.execute(
                    "UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='resource-semantic-understanding'"
                )
        apply(expected, SEMANTIC_LANGUAGE)
        apply(db, SEMANTIC_LANGUAGE, limit=limit)
        apply(db, SEMANTIC_LANGUAGE)
        assert snapshot(db) == snapshot(expected)


def test_semantic_language_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        apply(db, MIGRATIONS / "0.2.0/init.sql")
        apply(db, VERSIONS)
        apply(db, SEMANTIC_LANGUAGE)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=3,f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
        )
        db.execute(
            "UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='resource-semantic-understanding'"
        )
        db.execute(
            "UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='resource-semantic-understanding' AND f_version=1"
        )
        before = snapshot(db)
        apply(db, SEMANTIC_LANGUAGE)
        assert snapshot(db) == before


def test_current_init_only_initializes_the_latest_semantic_defaults():
    init = Path(selected_migrations("0.0.0")[0][0])
    # The optional claim-locale column and guarded translation backfill do not
    # update semantic-understanding versions or their current/initial markers.
    claim_locale_statements = (set(statements(CLAIM_LOCALES)) | set(statements(BUILTIN_LOCALES))
                               | set(statements(SOURCE_LANGUAGE))
                               | {s for s in statements(SEMANTIC_NAMING) if "f_localized_content" in s}
                               | {s for s in statements(SEMANTIC_DROP_API_NAME) if s.startswith("update t_agent_prompt_version") and "f_localized_content" in s}
                               | {s for s in statements(REQUIREMENTS_V7) if "f_localized_content" in s}
                               | {s for s in statements(ANSWER_JUDGE_REASON) if "f_localized_content" in s}
                               | {s for s in statements(ONTOLOGY_ASK_V4) if "f_localized_content" in s}
                               | {s for s in statements(GRAPH_EXPLORER_V2) if s.startswith("update t_agent_prompt_version") and "f_localized_content" in s}
                               | {s for s in statements(SMART_QA_V2) if s.startswith("update t_agent_prompt_version") and "f_localized_content" in s}
                               | {s for s in statements(SMART_QA_V3) if s.startswith("update t_agent_prompt_version") and "f_localized_content" in s}
                               | {s for s in statements(SMART_QA_V4) if s.startswith("update t_agent_prompt_version") and "f_localized_content" in s}
                               | {s for s in statements(SMART_QA_V5) if s.startswith("update t_agent_prompt_version") and "f_localized_content" in s}
                               | {s for s in statements(SMART_QA_V6) if s.startswith("update t_agent_prompt_version") and "f_localized_content" in s}
                               | {s for s in statements(SMART_QA_V7) if s.startswith("update t_agent_prompt_version") and "f_localized_content" in s}
                               | {s for s in statements(SMART_QA_V8) if s.startswith("update t_agent_prompt_version") and "f_localized_content" in s}
                               | {s for s in statements(SMART_QA_V9) if s.startswith("update t_agent_prompt_version") and "f_localized_content" in s}
                               | {s for s in statements(SMART_QA_V10) if s.startswith("update t_agent_prompt_version") and "f_localized_content" in s}
                               | set(statements(METRIC_DESIGN_LOCALE)))
    assert not any(
        re.match(r"(?i)(update|delete|alter)\b", statement)
        for statement in statements(init)
        if statement not in claim_locale_statements
    )
    with database() as db:
        apply(db, init)
        versions = db.execute(
            "SELECT f_version FROM t_agent_prompt_version WHERE f_prompt_id='resource-semantic-understanding-prompt'"
        ).fetchall()
        assert [row[0] for row in versions] == [7]
        agent_versions = db.execute(
            "SELECT f_version,f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding'"
        ).fetchall()
        assert [tuple(row) for row in agent_versions] == [(1, 7, 1, 1)]
        before = snapshot(db)
        apply(db, init)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
def test_semantic_upgrade_advances_restore_baseline_without_replacing_custom_settings(
    customized,
):
    with database() as db:
        apply(db, MIGRATIONS / "0.2.0/init.sql")
        apply(db, VERSIONS)
        initial = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_initial=1"
            ).fetchone()
        )
        if customized:
            db.execute(
                "UPDATE t_agent SET f_model='custom-model',f_tools='[]',f_limits=? WHERE f_agent_id='resource-semantic-understanding'",
                ('{"max_turns":17}',),
            )
        apply(db, SEMANTIC_LANGUAGE)
        baseline = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_initial=1"
            ).fetchone()
        )
        current = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_current=1"
            ).fetchone()
        )
        assert baseline["f_prompt_version"] == 4
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == initial[field]
        assert bool(baseline["f_current"]) is not customized
        assert current["f_prompt_version"] == 4
        if customized:
            assert current["f_model"] == "custom-model"
            assert current["f_tools"] == "[]"
            assert json.loads(current["f_limits"]) == {"max_turns": 17}
        historical = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_version=1"
            ).fetchone()
        )
        for field in (
            "f_model",
            "f_tools",
            "f_limits",
            "f_prompt_version",
            "f_changes",
        ):
            assert historical[field] == initial[field]
        before = snapshot(db)
        apply(db, SEMANTIC_LANGUAGE)
        assert snapshot(db) == before

        async def restore():
            from sqlalchemy.ext.asyncio import async_sessionmaker, create_async_engine

            from app import dao
            from app.models import (
                AgentRow,
                AgentVersionRow,
                Base,
                PromptRow,
                PromptVersionRow,
            )
            from app.routers.agent_settings import _shared_out

            engine = create_async_engine("sqlite+aiosqlite:///:memory:")
            try:
                async with engine.begin() as connection:
                    await connection.run_sync(Base.metadata.create_all)
                async with async_sessionmaker(
                    engine, expire_on_commit=False
                )() as session:
                    for table, model in (
                        ("t_agent", AgentRow),
                        ("t_agent_prompt", PromptRow),
                        ("t_agent_prompt_version", PromptVersionRow),
                        ("t_agent_version", AgentVersionRow),
                    ):
                        for row in db.execute(f"SELECT * FROM {table}"):
                            values = dict(row)
                            for field in (
                                "f_tools",
                                "f_skills",
                                "f_limits",
                                "f_changes",
                                "f_vars_schema",
                                "f_prompt_vars_schema",
                            ):
                                if field in values and values[field] is not None:
                                    values[field] = json.loads(values[field])
                            session.add(model(**values))
                    await session.commit()
                    target = await dao.initial_version(
                        session, "resource-semantic-understanding"
                    )
                    assert target.f_prompt_version == 4
                    restored = await dao.activate_version(
                        session, target.f_agent_id, target.f_version, "operator"
                    )
                    assert restored is not None
                    agent = await dao.get_agent(session, target.f_agent_id)
                    shared = await _shared_out(session, agent, True)
                    assert shared.prompt_version == 4
                    assert shared.modified is False
                    assert shared.version == shared.initial_version
                    assert agent.model == initial["f_model"]
                    assert agent.tools == json.loads(initial["f_tools"])
                    assert agent.limits == AgentLimits.model_validate(
                        json.loads(initial["f_limits"])
                    )
            finally:
                await engine.dispose()

        asyncio.run(restore())


def test_semantic_upgrade_versions_serialize_through_settings_api(monkeypatch):
    from app.routers import agent_settings

    with database() as db:
        apply(db, MIGRATIONS / "0.2.0/init.sql")
        apply(db, VERSIONS)
        apply(db, SEMANTIC_LANGUAGE)
        versions = []
        for row in db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding'"
        ):
            values = dict(row)
            for field in ("f_tools", "f_limits", "f_changes"):
                values[field] = json.loads(values[field]) if values[field] else None
            versions.append(SimpleNamespace(**values))
        monkeypatch.setattr(
            agent_settings.dao, "list_versions", AsyncMock(return_value=versions)
        )
        monkeypatch.setattr(
            agent_settings.dao, "list_prompt_versions", AsyncMock(return_value=[])
        )
        output = asyncio.run(
            agent_settings._versions_out(
                None,
                SimpleNamespace(
                    agent_id="resource-semantic-understanding", prompt_id=None
                ),
            )
        )
        upgraded = [
            version
            for version in output
            if version.prompt_version == 4 and version.current
        ]
        assert upgraded
        assert all(version.changes == ["prompt_version"] for version in upgraded)


def test_installed_021_selects_only_the_022_and_030_deltas():
    _, upgrade = selected_migrations("0.2.1")
    assert upgrade == [[["0.2.2", [str(GRAPH_EXPLORER_V2), str(ANALYSIS_WRITER), str(EVAL_ASSISTANT), str(SEMANTIC_DROP_API_NAME), str(GRAPH_EXPLORER_V2_CRLF), str(SMART_QA_V2)]], ["0.3.0", [str(TASK_PROGRESS), str(SMART_QA_V3), str(CYPHER_GENERATION_V2), str(SMART_QA_V4), str(SMART_QA_V5), str(SMART_QA_V6), str(SMART_QA_V7), str(SMART_QA_V8), str(SMART_QA_V9), str(SMART_QA_V10)]], ["0.3.1", [str(GLOBAL_ASSISTANT)]]], "0.3.1", True]


def test_installed_022_selects_only_the_030_deltas():
    _, upgrade = selected_migrations("0.2.2")
    assert upgrade == [[["0.3.0", [str(TASK_PROGRESS), str(SMART_QA_V3), str(CYPHER_GENERATION_V2), str(SMART_QA_V4), str(SMART_QA_V5), str(SMART_QA_V6), str(SMART_QA_V7), str(SMART_QA_V8), str(SMART_QA_V9), str(SMART_QA_V10)]], ["0.3.1", [str(GLOBAL_ASSISTANT)]]], "0.3.1", True]


def test_installed_030_selects_only_the_global_assistant():
    _, upgrade = selected_migrations("0.3.0")
    assert upgrade == [[["0.3.1", [str(GLOBAL_ASSISTANT)]]], "0.3.1", True]


def test_installed_031_selects_nothing_more():
    _, repeated = selected_migrations("0.3.1")
    assert repeated == [[], "0.3.1", False]


def v4_semantic_prompt():
    with database() as db:
        apply(db, MIGRATIONS / "0.2.0/init.sql")
        apply(db, VERSIONS)
        apply(db, SEMANTIC_LANGUAGE)
        return item_from_db(db, "resource-semantic-understanding")["prompt"]["content"]


def semantic_v4_state(db, start):
    """Agent state just before 15: upgraded from 0.2.0, or installed from the 0.2.1 snapshot at v4."""
    if start == "upgraded":
        apply(db, MIGRATIONS / "0.2.0/init.sql")
        apply(db, VERSIONS)
        apply(db, SEMANTIC_LANGUAGE)
        return
    apply(db, Path(selected_migrations("0.0.0")[0][0]))
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=4,f_content=? WHERE f_prompt_id='resource-semantic-understanding-prompt'",
        (v4_semantic_prompt(),),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=4 WHERE f_prompt_id='resource-semantic-understanding-prompt'")
    db.execute("UPDATE t_agent_version SET f_prompt_version=4 WHERE f_agent_id='resource-semantic-understanding'")


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_semantic_api_name_upgrade_matches_fresh_install_and_keeps_history(start):
    with database() as db, database() as fresh:
        # A fresh install is at v6 now; 15 is compared with an install as it was at v5.
        semantic_v5_state(fresh, "installed")
        semantic_v4_state(db, start)
        old_prompt = item_from_db(db, "resource-semantic-understanding")["prompt"]["content"]
        history = snapshot(db)[3]
        apply(db, SEMANTIC_API_NAME)
        assert item_from_db(db, "resource-semantic-understanding") == item_from_db(fresh, "resource-semantic-understanding")
        prompt = item_from_db(db, "resource-semantic-understanding")["prompt"]["content"]
        assert prompt.startswith(old_prompt)
        added = prompt[len(old_prompt):]
        assert "api_name" in added and "snake_case" in added and "40" in added
        assert "不受 options.language 影响" in added and "拼音" in added
        # Earlier prompt and Agent versions stay; only the initial/current markers move.
        assert db.execute(
            "SELECT f_content FROM t_agent_prompt_version WHERE f_prompt_id='resource-semantic-understanding-prompt' AND f_version=4"
        ).fetchone()[0] == old_prompt
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(5, 1, 1)]
        before = snapshot(db)
        apply(db, SEMANTIC_API_NAME)
        assert snapshot(db) == before


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback"])
def test_semantic_api_name_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        semantic_v4_state(db, "upgraded")
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt' WHERE f_prompt_id='resource-semantic-understanding-prompt' AND f_version=4"
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time) VALUES('resource-semantic-understanding-prompt',5,'custom newer prompt',null,'operator',2000)"
            )
            if customization == "higher-version":
                db.execute(
                    "UPDATE t_agent_prompt SET f_current_version=5 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
                )
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
                )
        before = snapshot(db)
        apply(db, SEMANTIC_API_NAME)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 8))
def test_semantic_api_name_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            semantic_v4_state(connection, "upgraded")
            if customized:
                connection.execute(
                    "UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='resource-semantic-understanding'"
                )
        apply(expected, SEMANTIC_API_NAME)
        apply(db, SEMANTIC_API_NAME, limit=limit)
        apply(db, SEMANTIC_API_NAME)
        assert snapshot(db) == snapshot(expected)


def test_semantic_api_name_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        semantic_v4_state(db, "upgraded")
        apply(db, SEMANTIC_API_NAME)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=4,f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
        )
        db.execute("UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='resource-semantic-understanding'")
        db.execute(
            "UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='resource-semantic-understanding' AND f_prompt_version=4"
        )
        before = snapshot(db)
        apply(db, SEMANTIC_API_NAME)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_semantic_api_name_upgrade_keeps_custom_settings_and_official_baseline(start):
    with database() as db:
        semantic_v4_state(db, start)
        original = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_version=1"
            ).fetchone()
        )
        db.execute(
            "UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='resource-semantic-understanding'",
            ('{"max_turns":17}',),
        )
        apply(db, SEMANTIC_API_NAME)
        baseline = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_initial=1"
            ).fetchone()
        )
        current = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_current=1"
            ).fetchone()
        )
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (5, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (5, "custom-model", '{"max_turns":17}')


def test_semantic_api_name_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        semantic_v4_state(db, "upgraded")
        # Saved before the migration runs (the test clock's now is 1000), so only
        # the updater, not the timestamp, tells this head apart from the seed's.
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, SEMANTIC_API_NAME)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


def semantic_v5_state(db, start):
    """Agent state just before 17: upgraded from 0.2.0 through 15 and 16, or installed from the
    0.2.1 snapshot as it was before 17 was appended."""
    if start == "upgraded":
        apply(db, MIGRATIONS / "0.2.0/init.sql")
        for delta in (VERSIONS, SEMANTIC_LANGUAGE, CLAIM_LOCALES, SEMANTIC_API_NAME, BUILTIN_LOCALES):
            apply(db, delta)
        return
    with database() as upgraded:
        semantic_v5_state(upgraded, "upgraded")
        v5 = semantic_prompt_version(upgraded, 5)
    apply(db, Path(selected_migrations("0.0.0")[0][0]))
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=5,f_content=?,f_localized_content=? WHERE f_prompt_id='resource-semantic-understanding-prompt'",
        (v5["f_content"], v5["f_localized_content"]),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=5 WHERE f_prompt_id='resource-semantic-understanding-prompt'")
    db.execute("UPDATE t_agent_version SET f_prompt_version=5 WHERE f_agent_id='resource-semantic-understanding'")


def semantic_prompt_version(db, version):
    result = dict(db.execute(
        "SELECT * FROM t_agent_prompt_version WHERE f_prompt_id='resource-semantic-understanding-prompt' AND f_version=?",
        (version,),
    ).fetchone())
    # Compare migration 17's payload independently of language metadata from 25.
    # Source-language metadata has its own fresh/upgrade preservation regressions.
    result.pop("f_source_language", None)
    return result


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_semantic_naming_upgrade_matches_fresh_install_and_keeps_history(start):
    with database() as db, database() as fresh:
        # The 0.2.1 snapshot is the fresh install v6 was made for.
        apply(fresh, MIGRATIONS / "0.2.1/init.sql")
        semantic_v5_state(db, start)
        old = semantic_prompt_version(db, 5)
        history = snapshot(db)[3]
        apply(db, SEMANTIC_NAMING)
        assert item_from_db(db, "resource-semantic-understanding") == item_from_db(fresh, "resource-semantic-understanding")
        new = semantic_prompt_version(db, 6)
        assert new == semantic_prompt_version(fresh, 6)
        assert new["f_content"].startswith(old["f_content"] + "\n\n")
        added = new["f_content"][len(old["f_content"]):]
        # The resource is named as the business object; generic field meanings are qualified.
        assert "单数业务名词" in added and "不得写成句子" in added and "40" in added and "加限定" in added
        # Both translations carry the same rules after their v5 text.
        old_locales, new_locales = json.loads(old["f_localized_content"]), json.loads(new["f_localized_content"])
        assert new_locales["zh-CN"].startswith(old_locales["zh-CN"] + "\n\n") and "单数业务名词" in new_locales["zh-CN"]
        assert new_locales["en-US"].startswith(old_locales["en-US"] + "\n\n")
        assert "singular business noun" in new_locales["en-US"] and "qualify generic" in new_locales["en-US"]
        # Earlier prompt and Agent versions stay; only the initial/current markers move.
        assert semantic_prompt_version(db, 5) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(6, 1, 1)]
        before = snapshot(db)
        apply(db, SEMANTIC_NAMING)
        assert snapshot(db) == before


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_semantic_naming_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        semantic_v5_state(db, "upgraded")
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt' WHERE f_prompt_id='resource-semantic-understanding-prompt' AND f_version=5"
            )
        elif customization in ("zh-CN", "en-US"):
            # An administrator's translation of v5 is a customization too: moving to v6 would stop
            # using it, so nothing is upgraded.
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom') WHERE f_prompt_id='resource-semantic-understanding-prompt' AND f_version=5",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time) VALUES('resource-semantic-understanding-prompt',6,'custom newer prompt',null,'operator',2000)"
            )
            if customization == "higher-version":
                db.execute(
                    "UPDATE t_agent_prompt SET f_current_version=6 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
                )
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
                )
        before = snapshot(db)
        apply(db, SEMANTIC_NAMING)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 9))
def test_semantic_naming_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            semantic_v5_state(connection, "upgraded")
            if customized:
                connection.execute(
                    "UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='resource-semantic-understanding'"
                )
        apply(expected, SEMANTIC_NAMING)
        apply(db, SEMANTIC_NAMING, limit=limit)
        apply(db, SEMANTIC_NAMING)
        assert snapshot(db) == snapshot(expected)


def test_semantic_naming_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        semantic_v5_state(db, "upgraded")
        apply(db, SEMANTIC_NAMING)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=5,f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
        )
        db.execute("UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='resource-semantic-understanding'")
        db.execute(
            "UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='resource-semantic-understanding' AND f_prompt_version=5"
        )
        before = snapshot(db)
        apply(db, SEMANTIC_NAMING)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_semantic_naming_upgrade_keeps_custom_settings_and_official_baseline(start):
    with database() as db:
        semantic_v5_state(db, start)
        original = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_version=1"
            ).fetchone()
        )
        db.execute(
            "UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='resource-semantic-understanding'",
            ('{"max_turns":17}',),
        )
        apply(db, SEMANTIC_NAMING)
        baseline = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_initial=1"
            ).fetchone()
        )
        current = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_current=1"
            ).fetchone()
        )
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (6, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (6, "custom-model", '{"max_turns":17}')


def test_semantic_naming_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        semantic_v5_state(db, "upgraded")
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, SEMANTIC_NAMING)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


SEMANTIC_API_NAME_RULES = ("\n\napi_name 规则：", "\n\napi_name rules: ")
SEMANTIC_API_NAME_CLAUSES = ("；api_name 规则不变", "; the api_name rules are unchanged")


def semantic_v6_state(db, start):
    """Agent state just before 0.2.2/06: upgraded from 0.2.0 through 17 and 25 (the source
    language column every 0.2.1 database has), or installed from the 0.2.1 snapshot at v6."""
    if start == "upgraded":
        semantic_v5_state(db, "upgraded")
        apply(db, SEMANTIC_NAMING)
        apply(db, SOURCE_LANGUAGE)
        return
    apply(db, MIGRATIONS / "0.2.1/init.sql")


def without_api_name(text, rules, clause):
    """text with its api_name rules paragraph and the clause keeping them taken out."""
    start = text.index(rules)
    end = text.index("\n\n", start + 2)
    return (text[:start] + text[end:]).replace(clause, "")


def semantic_rows(db):
    return [tuple(row) for row in db.execute(
        "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND (f_initial=1 OR f_current=1)"
    )]


def test_semantic_v7_fresh_snapshot_is_v6_without_the_api_name_rules():
    with database() as db, database() as v6:
        apply(db, MIGRATIONS / "0.2.2/init.sql")
        semantic_v6_state(v6, "installed")
        official_v6 = semantic_prompt_version(v6, 6)
        v7 = semantic_prompt_version(db, 7)
        assert [row[0] for row in db.execute(
            "SELECT f_version FROM t_agent_prompt_version WHERE f_prompt_id='resource-semantic-understanding-prompt'")] == [7]
        assert semantic_rows(db) == [(7, 1, 1)]
        old_locales, locales = json.loads(official_v6["f_localized_content"]), json.loads(v7["f_localized_content"])
        assert set(locales) == {"zh-CN", "en-US"} and locales["zh-CN"] == v7["f_content"]
        # v7 is the official v6 without the api_name rules and the clause keeping them; nothing else changes.
        assert v7["f_content"] == without_api_name(official_v6["f_content"], SEMANTIC_API_NAME_RULES[0], SEMANTIC_API_NAME_CLAUSES[0])
        assert locales["zh-CN"] == without_api_name(old_locales["zh-CN"], SEMANTIC_API_NAME_RULES[0], SEMANTIC_API_NAME_CLAUSES[0])
        assert locales["en-US"] == without_api_name(old_locales["en-US"], SEMANTIC_API_NAME_RULES[1], SEMANTIC_API_NAME_CLAUSES[1])
        for text in (v7["f_content"], locales["zh-CN"], locales["en-US"]):
            assert "api_name" not in text
        # The naming rules stay.
        assert "单数业务名词" in locales["zh-CN"] and "singular business noun" in locales["en-US"]
        assert db.execute(
            "SELECT f_source_language FROM t_agent_prompt_version WHERE f_prompt_id='resource-semantic-understanding-prompt' AND f_version=7"
        ).fetchone()[0] == "zh-CN"


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_semantic_v7_upgrade_matches_fresh_install_and_keeps_history(start):
    with database() as db, database() as fresh:
        apply(fresh, MIGRATIONS / "0.2.2/init.sql")
        semantic_v6_state(db, start)
        old = semantic_prompt_version(db, 6)
        history = [row for row in snapshot(db)[3] if row[0] == "resource-semantic-understanding"]
        apply(db, SEMANTIC_DROP_API_NAME)
        assert item_from_db(db, "resource-semantic-understanding") == item_from_db(fresh, "resource-semantic-understanding")
        new, official = semantic_prompt_version(db, 7), semantic_prompt_version(fresh, 7)
        for field in ("f_content", "f_localized_content", "f_vars_schema", "f_create_user"):
            assert new[field] == official[field], field
        source = "SELECT f_source_language FROM t_agent_prompt_version WHERE f_prompt_id='resource-semantic-understanding-prompt' AND f_version=7"
        assert db.execute(source).fetchone()[0] == fresh.execute(source).fetchone()[0] == "zh-CN"
        # Earlier prompt and Agent versions stay; only the initial/current markers move.
        assert semantic_prompt_version(db, 6) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        assert semantic_rows(db) == [(7, 1, 1)]
        before = snapshot(db)
        apply(db, SEMANTIC_DROP_API_NAME)
        assert snapshot(db) == before


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_semantic_v7_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        semantic_v6_state(db, "upgraded")
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt' WHERE f_prompt_id='resource-semantic-understanding-prompt' AND f_version=6"
            )
        elif customization in ("zh-CN", "en-US"):
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom') WHERE f_prompt_id='resource-semantic-understanding-prompt' AND f_version=6",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time) VALUES('resource-semantic-understanding-prompt',7,'custom newer prompt',null,'operator',2000)"
            )
            if customization == "higher-version":
                db.execute(
                    "UPDATE t_agent_prompt SET f_current_version=7 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
                )
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
                )
        before = snapshot(db)
        apply(db, SEMANTIC_DROP_API_NAME)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 9))
def test_semantic_v7_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            semantic_v6_state(connection, "upgraded")
            if customized:
                connection.execute(
                    "UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='resource-semantic-understanding'"
                )
        apply(expected, SEMANTIC_DROP_API_NAME)
        apply(db, SEMANTIC_DROP_API_NAME, limit=limit)
        apply(db, SEMANTIC_DROP_API_NAME)
        assert snapshot(db) == snapshot(expected)


def test_semantic_v7_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        semantic_v6_state(db, "upgraded")
        apply(db, SEMANTIC_DROP_API_NAME)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=6,f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
        )
        db.execute("UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='resource-semantic-understanding'")
        db.execute(
            "UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='resource-semantic-understanding' AND f_prompt_version=6"
        )
        before = snapshot(db)
        apply(db, SEMANTIC_DROP_API_NAME)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_semantic_v7_upgrade_keeps_custom_settings_and_official_baseline(start):
    with database() as db:
        semantic_v6_state(db, start)
        original = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_version=1"
            ).fetchone()
        )
        db.execute(
            "UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='resource-semantic-understanding'",
            ('{"max_turns":17}',),
        )
        apply(db, SEMANTIC_DROP_API_NAME)
        baseline = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_initial=1"
            ).fetchone()
        )
        current = dict(
            db.execute(
                "SELECT * FROM t_agent_version WHERE f_agent_id='resource-semantic-understanding' AND f_current=1"
            ).fetchone()
        )
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (7, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (7, "custom-model", '{"max_turns":17}')


def test_semantic_v7_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        semantic_v6_state(db, "upgraded")
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, SEMANTIC_DROP_API_NAME)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


def test_semantic_v7_upgrade_does_not_switch_a_head_saved_after_v7_was_written():
    # A replay moves the head only when no one saved it after v7 was written.
    with database() as db, database() as fresh:
        apply(fresh, MIGRATIONS / "0.2.2/init.sql")
        semantic_v6_state(db, "upgraded")
        apply(db, SEMANTIC_DROP_API_NAME, limit=1)
        db.execute(
            "UPDATE t_agent_prompt SET f_update_time=f_update_time+1000000 WHERE f_prompt_id='resource-semantic-understanding-prompt'"
        )
        before = snapshot(db)
        apply(db, SEMANTIC_DROP_API_NAME)
        assert snapshot(db)[1] == before[1]


def requirements_prompt(db):
    return db.execute(
        "SELECT v.f_content, v.f_localized_content FROM t_agent_prompt p JOIN t_agent_prompt_version v"
        " ON v.f_prompt_id = p.f_prompt_id AND v.f_version = p.f_current_version"
        " WHERE p.f_prompt_id='bkn-project-requirements-prompt'"
    ).fetchone()


@pytest.mark.parametrize("completed", [1, 2])
def test_partial_requirements_seed_is_retryable_without_an_unfinished_agent(completed):
    with database() as db:
        apply(db, CLAIM_LOCALES)
        apply(db, REQUIREMENTS, limit=completed)
        assert db.execute("SELECT COUNT(*) FROM t_agent").fetchone()[0] == 0
        apply(db, REQUIREMENTS)
        assert db.execute(
            "SELECT f_name FROM t_agent WHERE f_agent_id='bkn-project-requirements'"
        ).fetchone()[0] == "BKNProjectRequirements"


def test_conflicting_requirements_prompt_is_not_taken_over():
    with database() as db:
        db.execute(
            "INSERT INTO t_agent_prompt VALUES('bkn-project-requirements-prompt','customer',3,'customer',1)"
        )
        apply(db, CLAIM_LOCALES)
        before = snapshot(db)
        # The seed does not adopt someone else's prompt: it fails closed and changes nothing.
        with pytest.raises(sqlite3.IntegrityError):
            apply(db, REQUIREMENTS)
        assert snapshot(db) == before


def test_requirements_translation_skips_a_customized_prompt():
    with database() as db:
        apply(db, CLAIM_LOCALES)
        seed = [s for s in statements(REQUIREMENTS) if s.lower().startswith("insert")]
        for statement in seed:
            db.execute(statement)
        db.execute(
            "UPDATE t_agent_prompt_version SET f_content='Administrator prompt'"
            " WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        apply(db, REQUIREMENTS)
        assert requirements_prompt(db)[1] is None


RQ = "bkn-project-requirements"


def requirements_prompt_version(db, version):
    result = dict(db.execute(
        "SELECT * FROM t_agent_prompt_version WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=?",
        (version,),
    ).fetchone())
    # Compare migrations 22/23 independently of metadata maintained by 24.
    result.pop("f_source_language", None)
    return result


def requirements_v1_state(db, start):
    """The Agent just before 21: seeded by 18, or installed from an earlier 0.2.1 snapshot at v1."""
    if start == "upgraded":
        apply(db, CLAIM_LOCALES)
        apply(db, REQUIREMENTS)
        return
    with database() as seeded:
        requirements_v1_state(seeded, "upgraded")
        v1 = requirements_prompt_version(seeded, 1)
    apply(db, MIGRATIONS / "0.2.1/init.sql")
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=1,f_content=?,f_localized_content=? WHERE f_prompt_id='bkn-project-requirements-prompt'",
        (v1["f_content"], v1["f_localized_content"]),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=1 WHERE f_prompt_id='bkn-project-requirements-prompt'")
    db.execute(f"UPDATE t_agent_version SET f_prompt_version=1 WHERE f_agent_id='{RQ}'")


def requirements_v2_state(db, start):
    """The Agent just before 23: upgraded through 22, or installed from an earlier 0.2.1 snapshot at v2."""
    if start == "upgraded":
        requirements_v1_state(db, "upgraded")
        apply(db, REQUIREMENTS_V2)
        return
    with database() as upgraded:
        requirements_v2_state(upgraded, "upgraded")
        v2 = requirements_prompt_version(upgraded, 2)
    apply(db, MIGRATIONS / "0.2.1/init.sql")
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=2,f_content=?,f_localized_content=? WHERE f_prompt_id='bkn-project-requirements-prompt'",
        (v2["f_content"], v2["f_localized_content"]),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=2 WHERE f_prompt_id='bkn-project-requirements-prompt'")
    db.execute(f"UPDATE t_agent_version SET f_prompt_version=2 WHERE f_agent_id='{RQ}'")


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_requirements_v2_upgrade_matches_fresh_install_and_keeps_history(start):
    with database() as db, database() as fresh:
        # A fresh install is at v3 now; 22 is compared with an install as it was at v2.
        requirements_v2_state(fresh, "installed")
        requirements_v1_state(db, start)
        old = requirements_prompt_version(db, 1)
        history = snapshot(db)[3]
        apply(db, REQUIREMENTS_V2)
        assert item_from_db(db, RQ) == item_from_db(fresh, RQ)
        new = requirements_prompt_version(db, 2)
        assert new == requirements_prompt_version(fresh, 2)
        # Only pass guidance changes: what comes before it is v1's.
        cut = old["f_content"].index("pass guidance, for one scenario question")
        assert new["f_content"][:cut] == old["f_content"][:cut]
        guidance = new["f_content"][cut:]
        for rule in ("write at least one paraphrase", "no_tests_reason", "one of the property names the message lists",
                     "is no slot", "{{slot N}}", "Write no other date, number or code in the text",
                     "never states facts about the data", "the first slot names the record that should not exist"):
            assert rule in guidance
        old_locales, new_locales = json.loads(old["f_localized_content"]), json.loads(new["f_localized_content"])
        assert new_locales["en-US"] == new["f_content"]
        zh_cut = old_locales["zh-CN"].index("pass guidance\uff0c")
        assert new_locales["zh-CN"][:zh_cut] == old_locales["zh-CN"][:zh_cut]
        for rule in ("no_tests_reason", "{{slot N}}", "\u81f3\u5c11\u5199\u4e00\u6761 paraphrase",
                     "\u7edd\u4e0d\u9648\u8ff0\u5173\u4e8e\u6570\u636e\u7684\u4e8b\u5b9e"):
            assert rule in new_locales["zh-CN"][zh_cut:]
        # Earlier prompt and Agent versions stay; only the initial/current markers move.
        assert requirements_prompt_version(db, 1) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            f"SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='{RQ}' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(2, 1, 1)]
        before = snapshot(db)
        apply(db, REQUIREMENTS_V2)
        assert snapshot(db) == before


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_requirements_v2_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        requirements_v1_state(db, "upgraded")
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt' WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=1"
            )
        elif customization in ("zh-CN", "en-US"):
            # An administrator's translation of v1 is a customization too.
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom') WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=1",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time) VALUES('bkn-project-requirements-prompt',2,'custom newer prompt',null,'operator',2000)"
            )
            if customization == "higher-version":
                db.execute("UPDATE t_agent_prompt SET f_current_version=2 WHERE f_prompt_id='bkn-project-requirements-prompt'")
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='bkn-project-requirements-prompt'"
                )
        before = snapshot(db)
        apply(db, REQUIREMENTS_V2)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 9))
def test_requirements_v2_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            requirements_v1_state(connection, "upgraded")
            if customized:
                connection.execute(f"UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='{RQ}'")
        apply(expected, REQUIREMENTS_V2)
        apply(db, REQUIREMENTS_V2, limit=limit)
        apply(db, REQUIREMENTS_V2)
        assert snapshot(db) == snapshot(expected)


def test_requirements_v2_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        requirements_v1_state(db, "upgraded")
        apply(db, REQUIREMENTS_V2)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=1,f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        db.execute(f"UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='{RQ}'")
        db.execute(f"UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='{RQ}' AND f_prompt_version=1")
        before = snapshot(db)
        apply(db, REQUIREMENTS_V2)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_requirements_v2_upgrade_keeps_custom_settings_and_official_baseline(start):
    with database() as db:
        requirements_v1_state(db, start)
        original = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_version=1").fetchone())
        db.execute(
            f"UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='{RQ}'", ('{"max_turns":17}',)
        )
        apply(db, REQUIREMENTS_V2)
        baseline = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_initial=1").fetchone())
        current = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_current=1").fetchone())
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (2, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (2, "custom-model", '{"max_turns":17}')


def test_requirements_v2_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        requirements_v1_state(db, "upgraded")
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500 WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, REQUIREMENTS_V2)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_requirements_v3_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        requirements_v2_state(db, "upgraded")
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt' WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=2"
            )
        elif customization in ("zh-CN", "en-US"):
            # An administrator's translation of v2 is a customization too.
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom') WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=2",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time) VALUES('bkn-project-requirements-prompt',3,'custom newer prompt',null,'operator',2000)"
            )
            if customization == "higher-version":
                db.execute("UPDATE t_agent_prompt SET f_current_version=3 WHERE f_prompt_id='bkn-project-requirements-prompt'")
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='bkn-project-requirements-prompt'"
                )
        before = snapshot(db)
        apply(db, REQUIREMENTS_V3)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 9))
def test_requirements_v3_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            requirements_v2_state(connection, "upgraded")
            if customized:
                connection.execute(f"UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='{RQ}'")
        apply(expected, REQUIREMENTS_V3)
        apply(db, REQUIREMENTS_V3, limit=limit)
        apply(db, REQUIREMENTS_V3)
        assert snapshot(db) == snapshot(expected)


def test_requirements_v3_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        requirements_v2_state(db, "upgraded")
        apply(db, REQUIREMENTS_V3)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=2,f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        db.execute(f"UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='{RQ}'")
        db.execute(f"UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='{RQ}' AND f_prompt_version=2")
        before = snapshot(db)
        apply(db, REQUIREMENTS_V3)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_requirements_v3_upgrade_keeps_custom_settings_and_official_baseline(start):
    with database() as db:
        requirements_v2_state(db, start)
        original = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_version=1").fetchone())
        db.execute(
            f"UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='{RQ}'", ('{"max_turns":17}',)
        )
        apply(db, REQUIREMENTS_V3)
        baseline = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_initial=1").fetchone())
        current = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_current=1").fetchone())
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (3, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (3, "custom-model", '{"max_turns":17}')


def test_requirements_v3_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        requirements_v2_state(db, "upgraded")
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500 WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, REQUIREMENTS_V3)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


def requirements_v3_state(db, start):
    """The Agent just before 24: upgraded through 23, or installed from an earlier 0.2.1 snapshot at v3."""
    if start == "upgraded":
        requirements_v2_state(db, "upgraded")
        apply(db, REQUIREMENTS_V3)
        return
    with database() as upgraded:
        requirements_v3_state(upgraded, "upgraded")
        v3 = requirements_prompt_version(upgraded, 3)
    apply(db, MIGRATIONS / "0.2.1/init.sql")
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=3,f_content=?,f_localized_content=? WHERE f_prompt_id='bkn-project-requirements-prompt'",
        (v3["f_content"], v3["f_localized_content"]),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=3 WHERE f_prompt_id='bkn-project-requirements-prompt'")
    db.execute(f"UPDATE t_agent_version SET f_prompt_version=3 WHERE f_agent_id='{RQ}'")


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_requirements_v3_upgrade_matches_fresh_install_and_keeps_history(start):
    with database() as db, database() as fresh:
        # A fresh install is at v4 now; 23 is compared with an install as it was at v3.
        requirements_v3_state(fresh, "installed")
        requirements_v2_state(db, start)
        old = requirements_prompt_version(db, 2)
        history = snapshot(db)[3]
        apply(db, REQUIREMENTS_V3)
        assert item_from_db(db, RQ) == item_from_db(fresh, RQ)
        new = requirements_prompt_version(db, 3)
        assert new == requirements_prompt_version(fresh, 3)
        # Only the boundary rule changes, in both languages.
        assert "never states, assumes or asks to suppose a fact about the data" in new["f_content"]
        assert "never states facts about the data" in old["f_content"]
        cut = old["f_content"].index("A boundary test")
        assert new["f_content"][:cut] == old["f_content"][:cut]
        assert new["f_content"].endswith(old["f_content"][old["f_content"].index(" In a not_exist test"):])
        old_locales, new_locales = json.loads(old["f_localized_content"]), json.loads(new["f_localized_content"])
        assert new_locales["en-US"] == new["f_content"]
        zh_cut = old_locales["zh-CN"].index("\u8fb9\u754c\u60c5\u51b5")
        assert new_locales["zh-CN"][:zh_cut] == old_locales["zh-CN"][:zh_cut]
        assert "\u7edd\u4e0d\u9648\u8ff0\u3001\u5047\u5b9a" in new_locales["zh-CN"]
        assert requirements_prompt_version(db, 2) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            f"SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='{RQ}' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(3, 1, 1)]
        before = snapshot(db)
        apply(db, REQUIREMENTS_V3)
        assert snapshot(db) == before


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_requirements_v4_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        requirements_v3_state(db, "upgraded")
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt' WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=3"
            )
        elif customization in ("zh-CN", "en-US"):
            # An administrator's translation of v3 is a customization too.
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom') WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=3",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time) VALUES('bkn-project-requirements-prompt',4,'custom newer prompt',null,'operator',2000)"
            )
            if customization == "higher-version":
                db.execute("UPDATE t_agent_prompt SET f_current_version=4 WHERE f_prompt_id='bkn-project-requirements-prompt'")
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='bkn-project-requirements-prompt'"
                )
        before = snapshot(db)
        apply(db, REQUIREMENTS_V4)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 9))
def test_requirements_v4_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            requirements_v3_state(connection, "upgraded")
            if customized:
                connection.execute(f"UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='{RQ}'")
        apply(expected, REQUIREMENTS_V4)
        apply(db, REQUIREMENTS_V4, limit=limit)
        apply(db, REQUIREMENTS_V4)
        assert snapshot(db) == snapshot(expected)


def test_requirements_v4_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        requirements_v3_state(db, "upgraded")
        apply(db, REQUIREMENTS_V4)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=3,f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        db.execute(f"UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='{RQ}'")
        db.execute(f"UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='{RQ}' AND f_prompt_version=3")
        before = snapshot(db)
        apply(db, REQUIREMENTS_V4)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_requirements_v4_upgrade_keeps_custom_settings_and_official_baseline(start):
    with database() as db:
        requirements_v3_state(db, start)
        original = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_version=1").fetchone())
        db.execute(
            f"UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='{RQ}'", ('{"max_turns":17}',)
        )
        apply(db, REQUIREMENTS_V4)
        baseline = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_initial=1").fetchone())
        current = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_current=1").fetchone())
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (4, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (4, "custom-model", '{"max_turns":17}')


def test_requirements_v4_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        requirements_v3_state(db, "upgraded")
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500 WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, REQUIREMENTS_V4)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


def requirements_v4_state(db, start):
    """The Agent just before 27: upgraded through 24 and 25, or installed from an earlier 0.2.1 snapshot at v4."""
    if start == "upgraded":
        requirements_v3_state(db, "upgraded")
        apply(db, REQUIREMENTS_V4)
        apply(db, SOURCE_LANGUAGE)
        return
    with database() as upgraded:
        requirements_v4_state(upgraded, "upgraded")
        v4 = requirements_prompt_version(upgraded, 4)
    apply(db, MIGRATIONS / "0.2.1/init.sql")
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=4,f_content=?,f_localized_content=? WHERE f_prompt_id='bkn-project-requirements-prompt'",
        (v4["f_content"], v4["f_localized_content"]),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=4 WHERE f_prompt_id='bkn-project-requirements-prompt'")
    db.execute(f"UPDATE t_agent_version SET f_prompt_version=4 WHERE f_agent_id='{RQ}'")


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_requirements_v4_upgrade_matches_fresh_install_and_keeps_history(start):
    with database() as db, database() as fresh:
        # A fresh install is at v5 now; 24 is compared with an install as it was at v4.
        requirements_v4_state(fresh, "installed")
        requirements_v3_state(db, start)
        old = requirements_prompt_version(db, 3)
        history = snapshot(db)[3]
        apply(db, REQUIREMENTS_V4)
        assert item_from_db(db, RQ) == item_from_db(fresh, RQ)
        new = requirements_prompt_version(db, 4)
        assert new == requirements_prompt_version(fresh, 4)
        content = new["f_content"]
        # pass draft: a rule's condition or a computed value makes a question capability.
        assert "applies a rule's condition or threshold" in content and "computes a value" in content
        # pass guidance: slots are asked about, of concepts; lists and filters get no tests.
        for rule in ("never what the answer returns", "one of the concept ids the message lists, never an object type id",
                     "such as a list or a filter, gets no tests and a no_tests_reason", "never the reverse question",
                     "expects same_record"):
            assert rule in content
        assert "never states, assumes or asks to suppose a fact about the data" in content
        old_locales, new_locales = json.loads(old["f_localized_content"]), json.loads(new["f_localized_content"])
        assert new_locales["en-US"] == content
        for rule in ("\u6982\u5ff5 id", "\u7edd\u4e0d\u662f\u5bf9\u8c61\u7c7b id", "\u5957\u7528\u89c4\u5219\u7684\u6761\u4ef6\u6216\u9608\u503c"):
            assert rule in new_locales["zh-CN"]
        assert requirements_prompt_version(db, 3) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            f"SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='{RQ}' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(4, 1, 1)]
        before = snapshot(db)
        apply(db, REQUIREMENTS_V4)
        assert snapshot(db) == before


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_requirements_v5_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        requirements_v4_state(db, "upgraded")
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt' WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=4"
            )
        elif customization in ("zh-CN", "en-US"):
            # An administrator's translation of v4 is a customization too.
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom') WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=4",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time) VALUES('bkn-project-requirements-prompt',5,'custom newer prompt',null,'operator',2000)"
            )
            if customization == "higher-version":
                db.execute("UPDATE t_agent_prompt SET f_current_version=5 WHERE f_prompt_id='bkn-project-requirements-prompt'")
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='bkn-project-requirements-prompt'"
                )
        before = snapshot(db)
        apply(db, REQUIREMENTS_V5)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 8))
def test_requirements_v5_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            requirements_v4_state(connection, "upgraded")
            if customized:
                connection.execute(f"UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='{RQ}'")
        apply(expected, REQUIREMENTS_V5)
        apply(db, REQUIREMENTS_V5, limit=limit)
        apply(db, REQUIREMENTS_V5)
        assert snapshot(db) == snapshot(expected)


def test_requirements_v5_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        requirements_v4_state(db, "upgraded")
        apply(db, REQUIREMENTS_V5)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=4,f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        db.execute(f"UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='{RQ}'")
        db.execute(f"UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='{RQ}' AND f_prompt_version=4")
        before = snapshot(db)
        apply(db, REQUIREMENTS_V5)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_requirements_v5_upgrade_keeps_custom_settings_and_official_baseline(start):
    with database() as db:
        requirements_v4_state(db, start)
        original = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_version=1").fetchone())
        db.execute(
            f"UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='{RQ}'", ('{"max_turns":17}',)
        )
        apply(db, REQUIREMENTS_V5)
        baseline = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_initial=1").fetchone())
        current = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_current=1").fetchone())
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (5, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (5, "custom-model", '{"max_turns":17}')


def test_requirements_v5_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        requirements_v4_state(db, "upgraded")
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500 WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, REQUIREMENTS_V5)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_requirements_v5_upgrade_matches_fresh_install_and_keeps_history(start):
    with database() as db, database() as fresh:
        # A fresh install is at v6 now; 27 is compared with an install as it was at v5.
        requirements_v5_state(fresh, "installed")
        requirements_v4_state(db, start)
        old = requirements_prompt_version(db, 4)
        history = snapshot(db)[3]
        apply(db, REQUIREMENTS_V5)
        assert item_from_db(db, RQ) == item_from_db(fresh, RQ)
        new = requirements_prompt_version(db, 5)
        assert new == requirements_prompt_version(fresh, 5)
        content = new["f_content"]
        # A filter on properties is knowledge; a rule, an aggregate or a derived value is capability.
        for rule in ("A filter on properties", "is knowledge and names no function",
                     "Only applying a rule's condition or threshold, an aggregate", "makes the question capability",
                     "A question about what a term means is no scenario question",
                     "Split a term with several meanings into concepts, one per meaning", "nothing they ask for is dropped",
                     # A question about one record keeps saying so, and is tested with that record as its slot.
                     "never turning into a question about all records", "whatever shape the answer has, a list too",
                     "only a question with no value to ask about at all", "by a property that identifies it such as a code or an id, never a name"):
            assert rule in content
        # v4's rule that a list gets no tests is gone; its other rules stay.
        assert "such as a list or a filter, gets no tests" not in content
        assert "never an object type id" in content and "applies a rule's condition or threshold" in content
        old_locales, new_locales = json.loads(old["f_localized_content"]), json.loads(new["f_localized_content"])
        assert new_locales["en-US"] == content
        for rule in ("\u5bf9\u5c5e\u6027\u7684\u7b5b\u9009", "\u4e0d\u662f\u573a\u666f\u95ee\u9898", "\u591a\u4e49\u8bcd\u62c6\u6210\u591a\u4e2a\u6982\u5ff5",
                     "\u5217\u8868\u4e5f\u4e00\u6837", "\u7edd\u4e0d\u7528\u540d\u79f0"):
            assert rule in new_locales["zh-CN"]
        assert requirements_prompt_version(db, 4) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            f"SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='{RQ}' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(5, 1, 1)]
        # Like every upgraded prompt, the source language stays unset (25 marks fresh installs only).
        assert db.execute(
            "SELECT f_source_language FROM t_agent_prompt_version WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=5"
        ).fetchone()[0] is None
        before = snapshot(db)
        apply(db, REQUIREMENTS_V5)
        assert snapshot(db) == before


def requirements_v5_state(db, start):
    """The Agent just before 28: upgraded through 27, or installed from an earlier 0.2.1 snapshot at v5."""
    if start == "upgraded":
        requirements_v4_state(db, "upgraded")
        apply(db, REQUIREMENTS_V5)
        return
    with database() as upgraded:
        requirements_v5_state(upgraded, "upgraded")
        v5 = requirements_prompt_version(upgraded, 5)
    apply(db, MIGRATIONS / "0.2.1/init.sql")
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=5,f_content=?,f_localized_content=? WHERE f_prompt_id='bkn-project-requirements-prompt'",
        (v5["f_content"], v5["f_localized_content"]),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=5 WHERE f_prompt_id='bkn-project-requirements-prompt'")
    db.execute(f"UPDATE t_agent_version SET f_prompt_version=5 WHERE f_agent_id='{RQ}'")


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_requirements_v6_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        requirements_v5_state(db, "upgraded")
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt' WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=5"
            )
        elif customization in ("zh-CN", "en-US"):
            # An administrator's translation of v5 is a customization too.
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom') WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=5",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time) VALUES('bkn-project-requirements-prompt',6,'custom newer prompt',null,'operator',2000)"
            )
            if customization == "higher-version":
                db.execute("UPDATE t_agent_prompt SET f_current_version=6 WHERE f_prompt_id='bkn-project-requirements-prompt'")
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='bkn-project-requirements-prompt'"
                )
        before = snapshot(db)
        apply(db, REQUIREMENTS_V6)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 8))
def test_requirements_v6_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            requirements_v5_state(connection, "upgraded")
            if customized:
                connection.execute(f"UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='{RQ}'")
        apply(expected, REQUIREMENTS_V6)
        apply(db, REQUIREMENTS_V6, limit=limit)
        apply(db, REQUIREMENTS_V6)
        assert snapshot(db) == snapshot(expected)


def test_requirements_v6_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        requirements_v5_state(db, "upgraded")
        apply(db, REQUIREMENTS_V6)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=5,f_update_user='operator',f_update_time=3000 WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        db.execute(f"UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='{RQ}'")
        db.execute(f"UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='{RQ}' AND f_prompt_version=5")
        before = snapshot(db)
        apply(db, REQUIREMENTS_V6)
        assert snapshot(db) == before


def test_requirements_v6_upgrade_leaves_a_prompt_rolled_back_before_it():
    with database() as db:
        requirements_v5_state(db, "upgraded")
        # An operator went back to v4 before 28 runs; the untouched official v5 is no longer the head.
        db.execute("UPDATE t_agent_prompt SET f_current_version=4 WHERE f_prompt_id='bkn-project-requirements-prompt'")
        before = snapshot(db)
        apply(db, REQUIREMENTS_V6)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_requirements_v6_upgrade_keeps_custom_settings_and_official_baseline(start):
    with database() as db:
        requirements_v5_state(db, start)
        original = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_version=1").fetchone())
        db.execute(
            f"UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='{RQ}'", ('{"max_turns":17}',)
        )
        apply(db, REQUIREMENTS_V6)
        baseline = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_initial=1").fetchone())
        current = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_current=1").fetchone())
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (6, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (6, "custom-model", '{"max_turns":17}')


def test_requirements_v6_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        requirements_v5_state(db, "upgraded")
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500 WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, REQUIREMENTS_V6)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_requirements_v6_upgrade_matches_fresh_install_and_keeps_history(start):
    with database() as db, database() as fresh:
        # A fresh install is at v7 now; 28 is compared with an install as it was at v6.
        requirements_v6_state(fresh, "installed")
        requirements_v5_state(db, start)
        old = requirements_prompt_version(db, 5)
        history = snapshot(db)[3]
        apply(db, REQUIREMENTS_V6)
        assert item_from_db(db, RQ) == item_from_db(fresh, RQ)
        new = requirements_prompt_version(db, 6)
        assert new == requirements_prompt_version(fresh, 6)
        content = new["f_content"]
        # pass draft: a question gives its inputs; a period counted back gives its reference time.
        for rule in ("a template with a {name} slot for each of its inputs", "Give its inputs:", "role, record or reference_time",
                     "has no inputs", "set relative_window and give that moment as a reference_time input",
                     "What the answer returns is never an input",
                     "one of the property names the message lists for that concept's object type",
                     "its concept is theirs, never a concept of the moment itself",
                     "naming one never makes a lookup capability",
                     "not judge: a judge applies a rule's condition",
                     "Give at most 10 scenarios and 40 concepts", "cover every question the documents ask",
                     "A question the documents ask about every record stays a list",
                     "names no particular record's value",
                     "an object type also with its properties (name and type) and primary keys",
                     # pass guidance: the slots are the inputs; the server writes the template and not_exist tests
                     # when it says so, and otherwise the Agent writes a not_exist test.
                     "its slots are those inputs",
                     "When the question says server_tests, the server itself writes the question as its template asks it and its not_exist test",
                     "otherwise write a not_exist test too",
                     "A boundary moves a slot's value or the edge of a window and adds no premise",
                     "another property of the same input's concept", "A question whose inputs are empty gets no tests"):
            assert rule in content
        # v5's rules stay.
        for rule in ("A filter on properties", "never turning into a question about all records", "never an object type id",
                     "by a property that identifies it such as a code or an id, never a name"):
            assert rule in content
        old_locales, new_locales = json.loads(old["f_localized_content"]), json.loads(new["f_localized_content"])
        assert new_locales["en-US"] == content
        for rule in ("\u5199\u51fa\u5b83\u7684\u8f93\u5165", "reference_time", "relative_window", "\u7531\u670d\u52a1\u7aef\u81ea\u5df1\u5199",
                     "\u5bf9\u5c5e\u6027\u7684\u7b5b\u9009"):
            assert rule in new_locales["zh-CN"]
        assert requirements_prompt_version(db, 5) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            f"SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='{RQ}' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(6, 1, 1)]
        # Like every upgraded prompt, the source language stays unset (25 marks fresh installs only).
        assert db.execute(
            "SELECT f_source_language FROM t_agent_prompt_version WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=6"
        ).fetchone()[0] is None
        before = snapshot(db)
        apply(db, REQUIREMENTS_V6)
        assert snapshot(db) == before


def requirements_v6_state(db, start):
    """The Agent just before 33: upgraded through 28, or installed from an earlier 0.2.1 snapshot at v6."""
    if start == "upgraded":
        requirements_v5_state(db, "upgraded")
        apply(db, REQUIREMENTS_V6)
        return
    with database() as upgraded:
        requirements_v6_state(upgraded, "upgraded")
        v6 = requirements_prompt_version(upgraded, 6)
    apply(db, MIGRATIONS / "0.2.1/init.sql")
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=6,f_content=?,f_localized_content=? WHERE f_prompt_id='bkn-project-requirements-prompt'",
        (v6["f_content"], v6["f_localized_content"]),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=6 WHERE f_prompt_id='bkn-project-requirements-prompt'")
    db.execute(f"UPDATE t_agent_version SET f_prompt_version=6 WHERE f_agent_id='{RQ}'")


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_requirements_v7_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        requirements_v6_state(db, "upgraded")
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt' WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=6"
            )
        elif customization in ("zh-CN", "en-US"):
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom') WHERE f_prompt_id='bkn-project-requirements-prompt' AND f_version=6",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time) VALUES('bkn-project-requirements-prompt',7,'custom newer prompt',null,'operator',9e15)"
            )
            if customization == "higher-version":
                db.execute("UPDATE t_agent_prompt SET f_current_version=7 WHERE f_prompt_id='bkn-project-requirements-prompt'")
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=9e15 WHERE f_prompt_id='bkn-project-requirements-prompt'"
                )
        before = snapshot(db)
        apply(db, REQUIREMENTS_V7)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 8))
def test_requirements_v7_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            requirements_v6_state(connection, "upgraded")
            if customized:
                connection.execute(f"UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='{RQ}'")
        apply(expected, REQUIREMENTS_V7)
        apply(db, REQUIREMENTS_V7, limit=limit)
        apply(db, REQUIREMENTS_V7)
        assert snapshot(db) == snapshot(expected)


def test_requirements_v7_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        requirements_v6_state(db, "upgraded")
        apply(db, REQUIREMENTS_V7)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=6,f_update_user='operator',f_update_time=9e15 WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        db.execute(f"UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='{RQ}'")
        db.execute(f"UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='{RQ}' AND f_version=("
                   f"SELECT max(f_version) FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_prompt_version=6)")
        before = snapshot(db)
        apply(db, REQUIREMENTS_V7)
        assert snapshot(db) == before


def test_requirements_v7_upgrade_leaves_a_prompt_rolled_back_before_it():
    with database() as db:
        requirements_v6_state(db, "upgraded")
        db.execute("UPDATE t_agent_prompt SET f_current_version=5 WHERE f_prompt_id='bkn-project-requirements-prompt'")
        before = snapshot(db)
        apply(db, REQUIREMENTS_V7)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_requirements_v7_upgrade_keeps_custom_settings_and_official_baseline(start):
    with database() as db:
        requirements_v6_state(db, start)
        original = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_version=1").fetchone())
        db.execute(
            f"UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='{RQ}'", ('{"max_turns":17}',)
        )
        apply(db, REQUIREMENTS_V7)
        baseline = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_initial=1").fetchone())
        current = dict(db.execute(f"SELECT * FROM t_agent_version WHERE f_agent_id='{RQ}' AND f_current=1").fetchone())
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (7, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (7, "custom-model", '{"max_turns":17}')


def test_requirements_v7_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        requirements_v6_state(db, "upgraded")
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500 WHERE f_prompt_id='bkn-project-requirements-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, REQUIREMENTS_V7)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_requirements_v7_upgrade_matches_fresh_install_and_keeps_history(start):
    with database() as db, database() as fresh:
        # 0.2.1 installs started at v7.
        apply(fresh, MIGRATIONS / "0.2.1/init.sql")
        requirements_v6_state(db, start)
        old = requirements_prompt_version(db, 6)
        history = snapshot(db)[3]
        apply(db, REQUIREMENTS_V7)
        assert item_from_db(db, RQ) == item_from_db(fresh, RQ)
        new = requirements_prompt_version(db, 7)
        assert new == requirements_prompt_version(fresh, 7)
        content = new["f_content"]
        # pass draft drafts from the adopted ontology; documents are optional, kept items not repeated.
        for rule in ("from the ontology the owner has adopted", "the adopted object types and relation types",
                     "the project's requirement documents, if any", "without documents, draft from the ontology alone",
                     "Never repeat a kept item", "named by its kept- id", "Give at most 30 questions",
                     "for every concept of category object or relation that one of them is",
                     "Without documents, give no rules, conflicts or choices",
                     "naming the object types and relation types it rests on by their names, never by their ids"):
            assert rule in content
        # v6's rules stay, pass guidance untouched.
        for rule in ("Give its inputs:", "its slots are those inputs", "A filter on properties",
                     "When the question says server_tests"):
            assert rule in content
        guidance = "\n\npass guidance,"
        assert content[content.index(guidance):] == old["f_content"][old["f_content"].index(guidance):]
        new_locales = json.loads(new["f_localized_content"])
        assert new_locales["en-US"] == content
        for rule in ("\u5df2\u91c7\u7eb3\u7684\u672c\u4f53", "kept-", "\u6ca1\u6709\u6587\u6863\u65f6"):
            assert rule in new_locales["zh-CN"]
        assert requirements_prompt_version(db, 6) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            f"SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='{RQ}' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(7, 1, 1)]
        before = snapshot(db)
        apply(db, REQUIREMENTS_V7)
        assert snapshot(db) == before


def answer_judge_prompt(db):
    return db.execute(
        "SELECT v.f_content, v.f_localized_content FROM t_agent_prompt p JOIN t_agent_prompt_version v"
        " ON v.f_prompt_id = p.f_prompt_id AND v.f_version = p.f_current_version"
        " WHERE p.f_prompt_id='bkn-project-answer-judge-prompt'"
    ).fetchone()


@pytest.mark.parametrize("completed", [1, 2])
def test_partial_answer_judge_seed_is_retryable_without_an_unfinished_agent(completed):
    with database() as db:
        apply(db, CLAIM_LOCALES)
        apply(db, ANSWER_JUDGE, limit=completed)
        assert db.execute("SELECT COUNT(*) FROM t_agent").fetchone()[0] == 0
        apply(db, ANSWER_JUDGE)
        assert db.execute(
            "SELECT f_name FROM t_agent WHERE f_agent_id='bkn-project-answer-judge'"
        ).fetchone()[0] == "BKNProjectAnswerJudge"


def test_conflicting_answer_judge_prompt_is_not_taken_over():
    with database() as db:
        db.execute(
            "INSERT INTO t_agent_prompt VALUES('bkn-project-answer-judge-prompt','someone',3,'someone',1)"
        )
        apply(db, CLAIM_LOCALES)
        before = snapshot(db)
        # The seed does not adopt someone else's prompt: it fails closed and changes nothing.
        with pytest.raises(sqlite3.IntegrityError):
            apply(db, ANSWER_JUDGE)
        assert snapshot(db) == before


def test_answer_judge_translation_skips_a_customized_prompt():
    with database() as db:
        apply(db, CLAIM_LOCALES)
        seed = [s for s in statements(ANSWER_JUDGE) if s.lower().startswith("insert")]
        for statement in seed:
            db.execute(statement)
        db.execute(
            "UPDATE t_agent_prompt_version SET f_content='Administrator prompt'"
            " WHERE f_prompt_id='bkn-project-answer-judge-prompt'"
        )
        apply(db, ANSWER_JUDGE)
        assert answer_judge_prompt(db)[1] is None


def judge_v1_state(db):
    """An answer judge as 20 seeds it: the official v1 with its translations."""
    apply(db, CLAIM_LOCALES)
    apply(db, ANSWER_JUDGE)


def judge_prompt_version(db, version):
    return dict(db.execute(
        "SELECT * FROM t_agent_prompt_version WHERE f_prompt_id='bkn-project-answer-judge-prompt' AND f_version=?",
        (version,),
    ).fetchone())


def test_answer_judge_v2_upgrade_keeps_history():
    with database() as db:
        judge_v1_state(db)
        old = judge_prompt_version(db, 1)
        history = snapshot(db)[3]
        apply(db, ANSWER_JUDGE_EXPECT)
        new = judge_prompt_version(db, 2)
        assert new["f_content"].startswith(old["f_content"] + "\n\n")
        assert "not_exists" in new["f_content"][len(old["f_content"]):]
        old_locales, new_locales = json.loads(old["f_localized_content"]), json.loads(new["f_localized_content"])
        assert new_locales["en-US"] == new["f_content"]
        assert new_locales["zh-CN"].startswith(old_locales["zh-CN"] + "\n\n") and "not_exists" in new_locales["zh-CN"]
        assert judge_prompt_version(db, 1) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version"
            " WHERE f_agent_id='bkn-project-answer-judge' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(2, 1, 1)]
        before = snapshot(db)
        apply(db, ANSWER_JUDGE_EXPECT)
        assert snapshot(db) == before


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_answer_judge_v2_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        judge_v1_state(db)
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt'"
                " WHERE f_prompt_id='bkn-project-answer-judge-prompt' AND f_version=1"
            )
        elif customization in ("zh-CN", "en-US"):
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom')"
                " WHERE f_prompt_id='bkn-project-answer-judge-prompt' AND f_version=1",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time)"
                " VALUES('bkn-project-answer-judge-prompt',2,'custom newer prompt',null,'operator',2000)"
            )
            if customization == "higher-version":
                db.execute("UPDATE t_agent_prompt SET f_current_version=2 WHERE f_prompt_id='bkn-project-answer-judge-prompt'")
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=3000"
                    " WHERE f_prompt_id='bkn-project-answer-judge-prompt'"
                )
        before = snapshot(db)
        apply(db, ANSWER_JUDGE_EXPECT)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 9))
def test_answer_judge_v2_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            judge_v1_state(connection)
            if customized:
                connection.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='bkn-project-answer-judge'")
        apply(expected, ANSWER_JUDGE_EXPECT)
        apply(db, ANSWER_JUDGE_EXPECT, limit=limit)
        apply(db, ANSWER_JUDGE_EXPECT)
        assert snapshot(db) == snapshot(expected)


def test_answer_judge_v2_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        judge_v1_state(db)
        apply(db, ANSWER_JUDGE_EXPECT)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=1,f_update_user='operator',f_update_time=3000"
            " WHERE f_prompt_id='bkn-project-answer-judge-prompt'"
        )
        db.execute("UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='bkn-project-answer-judge'")
        db.execute("UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='bkn-project-answer-judge' AND f_prompt_version=1")
        before = snapshot(db)
        apply(db, ANSWER_JUDGE_EXPECT)
        assert snapshot(db) == before


def test_answer_judge_v2_upgrade_keeps_custom_settings_and_official_baseline():
    with database() as db:
        judge_v1_state(db)
        original = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-answer-judge' AND f_version=1").fetchone())
        db.execute(
            "UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='bkn-project-answer-judge'",
            ('{"max_turns":3}',),
        )
        apply(db, ANSWER_JUDGE_EXPECT)
        baseline = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-answer-judge' AND f_initial=1").fetchone())
        current = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-answer-judge' AND f_current=1").fetchone())
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (2, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (2, "custom-model", '{"max_turns":3}')


def test_answer_judge_v2_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        judge_v1_state(db)
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500"
            " WHERE f_prompt_id='bkn-project-answer-judge-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, ANSWER_JUDGE_EXPECT)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


def judge_v2_state(db):
    """An answer judge as 21 leaves it: the official v2 with its translations."""
    judge_v1_state(db)
    apply(db, ANSWER_JUDGE_EXPECT)


def judge_reason_rule(text):
    """The paragraph 26 appends: the reason names things by the names it is given, never by tool,
    function, id or field name."""
    return text[text.rindex("\n\n") + 2:]


def test_answer_judge_v3_upgrade_matches_fresh_install_and_keeps_history():
    with database() as db, database() as fresh:
        apply(fresh, MIGRATIONS / "0.2.1/init.sql")
        judge_v2_state(db)
        old = judge_prompt_version(db, 2)
        history = snapshot(db)[3]
        apply(db, ANSWER_JUDGE_REASON)
        assert item_from_db(db, "bkn-project-answer-judge") == item_from_db(fresh, "bkn-project-answer-judge")
        new = judge_prompt_version(db, 3)
        assert new["f_content"] == judge_prompt_version(fresh, 3)["f_content"]
        assert new["f_localized_content"] == judge_prompt_version(fresh, 3)["f_localized_content"]
        # The verdict rules stay as they were: v3 only appends.
        assert new["f_content"].startswith(old["f_content"] + "\n\n")
        old_locales, new_locales = json.loads(old["f_localized_content"]), json.loads(new["f_localized_content"])
        assert new_locales["en-US"] == new["f_content"]
        assert new_locales["zh-CN"].startswith(old_locales["zh-CN"] + "\n\n")
        assert judge_prompt_version(db, 2) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version"
            " WHERE f_agent_id='bkn-project-answer-judge' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(3, 1, 1)]
        before = snapshot(db)
        apply(db, ANSWER_JUDGE_REASON)
        assert snapshot(db) == before


def test_answer_judge_v3_reason_is_written_for_a_business_reader_in_both_languages():
    with database() as db:
        judge_v2_state(db)
        apply(db, ANSWER_JUDGE_REASON)
        locales = json.loads(judge_prompt_version(db, 3)["f_localized_content"])
    en, zh = judge_reason_rule(locales["en-US"]), judge_reason_rule(locales["zh-CN"])
    # Named by the names the message gives, needs and names alike.
    for term in ("names", "needs", "display names"):
        assert term in en
    for term in ("names", "needs", "显示名"):
        assert term in zh
    # Never by a tool or function name, an id or a field name, in parentheses neither.
    for term in ("Never write a tool or function name", "an id", "field name", "in parentheses"):
        assert term in en
    for term in ("不要写工具名或函数名", "id", "字段名", "括号里也不写"):
        assert term in zh
    # What has no name is described; record values may still be quoted.
    assert "plain words" in en and "may be quoted" in en
    assert "平实的话" in zh and "照引" in zh


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_answer_judge_v3_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        judge_v2_state(db)
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt'"
                " WHERE f_prompt_id='bkn-project-answer-judge-prompt' AND f_version=2"
            )
        elif customization in ("zh-CN", "en-US"):
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom')"
                " WHERE f_prompt_id='bkn-project-answer-judge-prompt' AND f_version=2",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time)"
                " VALUES('bkn-project-answer-judge-prompt',3,'custom newer prompt',null,'operator',9e15)"
            )
            if customization == "higher-version":
                db.execute("UPDATE t_agent_prompt SET f_current_version=3 WHERE f_prompt_id='bkn-project-answer-judge-prompt'")
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=9e15"
                    " WHERE f_prompt_id='bkn-project-answer-judge-prompt'"
                )
        before = snapshot(db)
        apply(db, ANSWER_JUDGE_REASON)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 9))
def test_answer_judge_v3_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            judge_v2_state(connection)
            if customized:
                connection.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='bkn-project-answer-judge'")
        apply(expected, ANSWER_JUDGE_REASON)
        apply(db, ANSWER_JUDGE_REASON, limit=limit)
        apply(db, ANSWER_JUDGE_REASON)
        assert snapshot(db) == snapshot(expected)


def test_answer_judge_v3_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        judge_v2_state(db)
        apply(db, ANSWER_JUDGE_REASON)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=2,f_update_user='operator',f_update_time=9e15"
            " WHERE f_prompt_id='bkn-project-answer-judge-prompt'"
        )
        db.execute("UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='bkn-project-answer-judge'")
        db.execute("UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='bkn-project-answer-judge'"
                   " AND f_version=(SELECT max(f_version) FROM t_agent_version WHERE f_agent_id='bkn-project-answer-judge'"
                   " AND f_prompt_version=2)")
        before = snapshot(db)
        apply(db, ANSWER_JUDGE_REASON)
        assert snapshot(db) == before


def test_answer_judge_v3_upgrade_keeps_custom_settings_and_official_baseline():
    with database() as db:
        judge_v1_state(db)
        original = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-answer-judge' AND f_version=1").fetchone())
        apply(db, ANSWER_JUDGE_EXPECT)
        db.execute(
            "UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='bkn-project-answer-judge'",
            ('{"max_turns":3}',),
        )
        apply(db, ANSWER_JUDGE_REASON)
        baseline = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-answer-judge' AND f_initial=1").fetchone())
        current = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-answer-judge' AND f_current=1").fetchone())
        assert baseline["f_prompt_version"] == 3
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (3, "custom-model", '{"max_turns":3}')


def test_answer_judge_v3_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        judge_v2_state(db)
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500"
            " WHERE f_prompt_id='bkn-project-answer-judge-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, ANSWER_JUDGE_REASON)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


def test_answer_judge_v3_upgrade_does_not_switch_a_head_saved_after_v3_was_written():
    with database() as db:
        judge_v2_state(db)
        # Interrupted after writing v3; the head was then saved again, still at v2.
        apply(db, ANSWER_JUDGE_REASON, limit=1)
        db.execute("UPDATE t_agent_prompt SET f_update_time=9e15 WHERE f_prompt_id='bkn-project-answer-judge-prompt'")
        head_before = snapshot(db)[1]
        apply(db, ANSWER_JUDGE_REASON)
        assert snapshot(db)[1] == head_before


def test_ontology_ask_seed_and_translation_are_idempotent_on_an_upgrade():
    with database() as db:
        apply(db, MIGRATIONS / "0.2.1/init.sql")
        before = snapshot(db)
        for path in (ONTOLOGY_ASK, ONTOLOGY_ASK, ONTOLOGY_ASK_REVISIONS, ONTOLOGY_ASK_REVISIONS, ONTOLOGY_ASK_V3, ONTOLOGY_ASK_V3, ONTOLOGY_ASK_V4, ONTOLOGY_ASK_V4, ONTOLOGY_ASK_V5, ONTOLOGY_ASK_V5):
            apply(db, path)
        assert snapshot(db) == before


def ask_v1_state(db):
    """Ask AI as 29 seeds it: the official v1 with its translations."""
    apply(db, CLAIM_LOCALES)
    apply(db, ONTOLOGY_ASK)


def ask_prompt_version(db, version):
    return dict(db.execute(
        "SELECT * FROM t_agent_prompt_version WHERE f_prompt_id='bkn-project-ontology-ask-prompt' AND f_version=?",
        (version,),
    ).fetchone())


def test_ontology_ask_v2_upgrade_matches_fresh_install_and_keeps_history():
    with database() as db, database() as fresh:
        # A fresh install is at v3 now; 31 is compared with an install as it was at v2.
        ask_v2_state(fresh, "installed")
        ask_v1_state(db)
        old = ask_prompt_version(db, 1)
        history = snapshot(db)[3]
        apply(db, ONTOLOGY_ASK_REVISIONS)
        assert item_from_db(db, "bkn-project-ontology-ask") == item_from_db(fresh, "bkn-project-ontology-ask")
        new = ask_prompt_version(db, 2)
        assert new["f_content"] == ask_prompt_version(fresh, 2)["f_content"]
        assert new["f_localized_content"] == ask_prompt_version(fresh, 2)["f_localized_content"]
        assert json.loads(new["f_localized_content"])["en-US"] == new["f_content"]
        assert ask_prompt_version(db, 1) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version"
            " WHERE f_agent_id='bkn-project-ontology-ask' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(2, 1, 1)]
        before = snapshot(db)
        apply(db, ONTOLOGY_ASK_REVISIONS)
        assert snapshot(db) == before


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_ontology_ask_v2_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        ask_v1_state(db)
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt'"
                " WHERE f_prompt_id='bkn-project-ontology-ask-prompt' AND f_version=1"
            )
        elif customization in ("zh-CN", "en-US"):
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom')"
                " WHERE f_prompt_id='bkn-project-ontology-ask-prompt' AND f_version=1",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time)"
                " VALUES('bkn-project-ontology-ask-prompt',2,'custom newer prompt',null,'operator',9e15)"
            )
            if customization == "higher-version":
                db.execute("UPDATE t_agent_prompt SET f_current_version=2 WHERE f_prompt_id='bkn-project-ontology-ask-prompt'")
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=9e15"
                    " WHERE f_prompt_id='bkn-project-ontology-ask-prompt'"
                )
        before = snapshot(db)
        apply(db, ONTOLOGY_ASK_REVISIONS)
        # Prompts and versions stay as the operator left them; only the mode follows bkn-project.
        assert db.execute("SELECT f_mode FROM t_agent WHERE f_agent_id='bkn-project-ontology-ask'").fetchone()[0] == "chat"
        db.execute("UPDATE t_agent SET f_mode='task' WHERE f_agent_id='bkn-project-ontology-ask'")
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 10))
def test_ontology_ask_v2_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            ask_v1_state(connection)
            if customized:
                connection.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='bkn-project-ontology-ask'")
        apply(expected, ONTOLOGY_ASK_REVISIONS)
        apply(db, ONTOLOGY_ASK_REVISIONS, limit=limit)
        apply(db, ONTOLOGY_ASK_REVISIONS)
        assert snapshot(db) == snapshot(expected)


def test_ontology_ask_v2_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        ask_v1_state(db)
        apply(db, ONTOLOGY_ASK_REVISIONS)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=1,f_update_user='operator',f_update_time=9e15"
            " WHERE f_prompt_id='bkn-project-ontology-ask-prompt'"
        )
        db.execute("UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='bkn-project-ontology-ask'")
        db.execute("UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='bkn-project-ontology-ask' AND f_prompt_version=1")
        before = snapshot(db)
        apply(db, ONTOLOGY_ASK_REVISIONS)
        assert snapshot(db) == before


def test_ontology_ask_v2_upgrade_keeps_custom_settings_and_official_baseline():
    with database() as db:
        ask_v1_state(db)
        original = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-ontology-ask' AND f_version=1").fetchone())
        db.execute(
            "UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='bkn-project-ontology-ask'",
            ('{"max_turns":3}',),
        )
        apply(db, ONTOLOGY_ASK_REVISIONS)
        baseline = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-ontology-ask' AND f_initial=1").fetchone())
        current = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-ontology-ask' AND f_current=1").fetchone())
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (2, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (2, "custom-model", '{"max_turns":3}')


def test_ontology_ask_v2_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        ask_v1_state(db)
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500"
            " WHERE f_prompt_id='bkn-project-ontology-ask-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, ONTOLOGY_ASK_REVISIONS)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


@pytest.mark.parametrize("customized", [False, True])
def test_ontology_ask_v2_upgrade_makes_it_a_chat_agent_whatever_its_prompt(customized):
    with database() as db:
        ask_v1_state(db)
        if customized:
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt'"
                " WHERE f_prompt_id='bkn-project-ontology-ask-prompt' AND f_version=1"
            )
        apply(db, ONTOLOGY_ASK_REVISIONS)
        mode = db.execute("SELECT f_mode FROM t_agent WHERE f_agent_id='bkn-project-ontology-ask'").fetchone()[0]
        assert mode == "chat"


def ask_v2_state(db, start):
    """Ask AI just before 34: upgraded through 31, or installed from an earlier 0.2.1 snapshot at v2."""
    if start == "upgraded":
        ask_v1_state(db)
        apply(db, ONTOLOGY_ASK_REVISIONS)
        return
    with database() as upgraded:
        ask_v2_state(upgraded, "upgraded")
        v2 = ask_prompt_version(upgraded, 2)
    apply(db, MIGRATIONS / "0.2.1/init.sql")
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=2,f_content=?,f_localized_content=? WHERE f_prompt_id='bkn-project-ontology-ask-prompt'",
        (v2["f_content"], v2["f_localized_content"]),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=2 WHERE f_prompt_id='bkn-project-ontology-ask-prompt'")
    db.execute("UPDATE t_agent_version SET f_prompt_version=2 WHERE f_agent_id='bkn-project-ontology-ask'")


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_ontology_ask_v3_upgrade_matches_fresh_install_and_keeps_history(start):
    with database() as db, database() as fresh:
        # A fresh install is at v4 now; 34 is compared with an install as it was at v3.
        ask_v3_state(fresh, "installed")
        ask_v2_state(db, start)
        old = ask_prompt_version(db, 2)
        history = snapshot(db)[3]
        apply(db, ONTOLOGY_ASK_V3)
        assert item_from_db(db, "bkn-project-ontology-ask") == item_from_db(fresh, "bkn-project-ontology-ask")
        new = ask_prompt_version(db, 3)
        assert new["f_content"] == ask_prompt_version(fresh, 3)["f_content"]
        assert new["f_localized_content"] == ask_prompt_version(fresh, 3)["f_localized_content"]
        content = new["f_content"]
        # v3 adds what to do for an object type left unconnected; the rest of v2 stays as it was.
        assert "When kind is relation_suggestions" in content
        assert "at most 3 relations no candidate covers" in content
        assert content.replace(content[content.index("When kind is relation_suggestions"):content.index("You only answer and propose")], "") == old["f_content"]
        locales = json.loads(new["f_localized_content"])
        assert locales["en-US"] == content and "relation_suggestions" in locales["zh-CN"]
        assert ask_prompt_version(db, 2) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version"
            " WHERE f_agent_id='bkn-project-ontology-ask' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(3, 1, 1)]
        before = snapshot(db)
        apply(db, ONTOLOGY_ASK_V3)
        assert snapshot(db) == before


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_ontology_ask_v3_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        ask_v2_state(db, "upgraded")
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt'"
                " WHERE f_prompt_id='bkn-project-ontology-ask-prompt' AND f_version=2"
            )
        elif customization in ("zh-CN", "en-US"):
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom')"
                " WHERE f_prompt_id='bkn-project-ontology-ask-prompt' AND f_version=2",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time)"
                " VALUES('bkn-project-ontology-ask-prompt',3,'custom newer prompt',null,'operator',9e15)"
            )
            if customization == "higher-version":
                db.execute("UPDATE t_agent_prompt SET f_current_version=3 WHERE f_prompt_id='bkn-project-ontology-ask-prompt'")
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=9e15"
                    " WHERE f_prompt_id='bkn-project-ontology-ask-prompt'"
                )
        before = snapshot(db)
        apply(db, ONTOLOGY_ASK_V3)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 8))
def test_ontology_ask_v3_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            ask_v2_state(connection, "upgraded")
            if customized:
                connection.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='bkn-project-ontology-ask'")
        apply(expected, ONTOLOGY_ASK_V3)
        apply(db, ONTOLOGY_ASK_V3, limit=limit)
        apply(db, ONTOLOGY_ASK_V3)
        assert snapshot(db) == snapshot(expected)


def test_ontology_ask_v3_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        ask_v2_state(db, "upgraded")
        apply(db, ONTOLOGY_ASK_V3)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=2,f_update_user='operator',f_update_time=9e15"
            " WHERE f_prompt_id='bkn-project-ontology-ask-prompt'"
        )
        db.execute("UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='bkn-project-ontology-ask'")
        db.execute("UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='bkn-project-ontology-ask' AND f_version=("
                   "SELECT max(f_version) FROM t_agent_version WHERE f_agent_id='bkn-project-ontology-ask' AND f_prompt_version=2)")
        before = snapshot(db)
        apply(db, ONTOLOGY_ASK_V3)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_ontology_ask_v3_upgrade_keeps_custom_settings_and_official_baseline(start):
    with database() as db:
        ask_v2_state(db, start)
        original = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-ontology-ask' AND f_version=1").fetchone())
        db.execute(
            "UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='bkn-project-ontology-ask'",
            ('{"max_turns":3}',),
        )
        apply(db, ONTOLOGY_ASK_V3)
        baseline = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-ontology-ask' AND f_initial=1").fetchone())
        current = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-ontology-ask' AND f_current=1").fetchone())
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (3, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (3, "custom-model", '{"max_turns":3}')


def test_ontology_ask_v3_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        ask_v2_state(db, "upgraded")
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500"
            " WHERE f_prompt_id='bkn-project-ontology-ask-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, ONTOLOGY_ASK_V3)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


def ask_v3_state(db, start):
    """Ask AI just before 35: upgraded through 34, or installed from an earlier 0.2.1 snapshot at v3."""
    if start == "upgraded":
        ask_v2_state(db, "upgraded")
        apply(db, ONTOLOGY_ASK_V3)
        return
    with database() as upgraded:
        ask_v3_state(upgraded, "upgraded")
        v3 = ask_prompt_version(upgraded, 3)
    apply(db, MIGRATIONS / "0.2.1/init.sql")
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=3,f_content=?,f_localized_content=? WHERE f_prompt_id='bkn-project-ontology-ask-prompt'",
        (v3["f_content"], v3["f_localized_content"]),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=3 WHERE f_prompt_id='bkn-project-ontology-ask-prompt'")
    db.execute("UPDATE t_agent_version SET f_prompt_version=3 WHERE f_agent_id='bkn-project-ontology-ask'")


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_ontology_ask_v4_upgrade_matches_its_historical_default_and_keeps_history(start):
    with database() as db, database() as fresh:
        ask_v3_state(fresh, "installed")
        apply(fresh, ONTOLOGY_ASK_V4)
        ask_v3_state(db, start)
        old = ask_prompt_version(db, 3)
        history = snapshot(db)[3]
        apply(db, ONTOLOGY_ASK_V4)
        assert item_from_db(db, "bkn-project-ontology-ask") == item_from_db(fresh, "bkn-project-ontology-ask")
        new = ask_prompt_version(db, 4)
        assert new["f_content"] == ask_prompt_version(fresh, 4)["f_content"]
        assert new["f_localized_content"] == ask_prompt_version(fresh, 4)["f_localized_content"]
        content = new["f_content"]
        # v4 adds how to read the ends chosen for a relation being made; the rest of v3 stays as it was.
        assert "When relation_type has no id" in content
        assert "An ends revision keeps every chosen end" in content
        assert content.replace(content[content.index("When relation_type has no id"):content.index("You only answer and propose")], "") == old["f_content"]
        locales = json.loads(new["f_localized_content"])
        assert locales["en-US"] == content and "chosen_ends" in locales["zh-CN"]
        assert ask_prompt_version(db, 3) == old
        updated = snapshot(db)[3]
        for row in history:
            match = next(after for after in updated if after[:2] == row[:2])
            assert row[:7] + row[9:] == match[:7] + match[9:]
        rows = db.execute(
            "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version"
            " WHERE f_agent_id='bkn-project-ontology-ask' AND (f_initial=1 OR f_current=1)"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(4, 1, 1)]
        before = snapshot(db)
        apply(db, ONTOLOGY_ASK_V4)
        assert snapshot(db) == before


@pytest.mark.parametrize("customization", ["content", "higher-version", "rollback", "zh-CN", "en-US"])
def test_ontology_ask_v4_upgrade_preserves_operator_prompt_choices(customization):
    with database() as db:
        ask_v3_state(db, "upgraded")
        if customization == "content":
            db.execute(
                "UPDATE t_agent_prompt_version SET f_content='custom prompt'"
                " WHERE f_prompt_id='bkn-project-ontology-ask-prompt' AND f_version=3"
            )
        elif customization in ("zh-CN", "en-US"):
            db.execute(
                "UPDATE t_agent_prompt_version SET f_localized_content=json_set(f_localized_content,?,'custom')"
                " WHERE f_prompt_id='bkn-project-ontology-ask-prompt' AND f_version=3",
                (f'$."{customization}"',),
            )
        else:
            db.execute(
                "INSERT INTO t_agent_prompt_version(f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time)"
                " VALUES('bkn-project-ontology-ask-prompt',4,'custom newer prompt',null,'operator',9e15)"
            )
            if customization == "higher-version":
                db.execute("UPDATE t_agent_prompt SET f_current_version=4 WHERE f_prompt_id='bkn-project-ontology-ask-prompt'")
            else:
                db.execute(
                    "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=9e15"
                    " WHERE f_prompt_id='bkn-project-ontology-ask-prompt'"
                )
        before = snapshot(db)
        apply(db, ONTOLOGY_ASK_V4)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 8))
def test_ontology_ask_v4_upgrade_resumes_between_statements(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            ask_v3_state(connection, "upgraded")
            if customized:
                connection.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='bkn-project-ontology-ask'")
        apply(expected, ONTOLOGY_ASK_V4)
        apply(db, ONTOLOGY_ASK_V4, limit=limit)
        apply(db, ONTOLOGY_ASK_V4)
        assert snapshot(db) == snapshot(expected)


def test_ontology_ask_v4_upgrade_does_not_reverse_an_operator_rollback():
    with database() as db:
        ask_v3_state(db, "upgraded")
        apply(db, ONTOLOGY_ASK_V4)
        db.execute(
            "UPDATE t_agent_prompt SET f_current_version=3,f_update_user='operator',f_update_time=9e15"
            " WHERE f_prompt_id='bkn-project-ontology-ask-prompt'"
        )
        db.execute("UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='bkn-project-ontology-ask'")
        db.execute("UPDATE t_agent_version SET f_current=1 WHERE f_agent_id='bkn-project-ontology-ask' AND f_version=("
                   "SELECT max(f_version) FROM t_agent_version WHERE f_agent_id='bkn-project-ontology-ask' AND f_prompt_version=3)")
        before = snapshot(db)
        apply(db, ONTOLOGY_ASK_V4)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_ontology_ask_v4_upgrade_keeps_custom_settings_and_official_baseline(start):
    with database() as db:
        ask_v3_state(db, start)
        original = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-ontology-ask' AND f_version=1").fetchone())
        db.execute(
            "UPDATE t_agent SET f_model='custom-model',f_limits=? WHERE f_agent_id='bkn-project-ontology-ask'",
            ('{"max_turns":3}',),
        )
        apply(db, ONTOLOGY_ASK_V4)
        baseline = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-ontology-ask' AND f_initial=1").fetchone())
        current = dict(db.execute(
            "SELECT * FROM t_agent_version WHERE f_agent_id='bkn-project-ontology-ask' AND f_current=1").fetchone())
        assert (baseline["f_prompt_version"], baseline["f_current"]) == (4, 0)
        for field in ("f_model", "f_tools", "f_limits"):
            assert baseline[field] == original[field]
        assert (current["f_prompt_version"], current["f_model"], current["f_limits"]) == (4, "custom-model", '{"max_turns":3}')


def test_ontology_ask_v4_upgrade_does_not_switch_a_prompt_head_an_operator_saved():
    with database() as db:
        ask_v3_state(db, "upgraded")
        db.execute(
            "UPDATE t_agent_prompt SET f_update_user='operator',f_update_time=500"
            " WHERE f_prompt_id='bkn-project-ontology-ask-prompt'"
        )
        head_before, agent_versions_before = snapshot(db)[1], snapshot(db)[3]
        apply(db, ONTOLOGY_ASK_V4)
        assert snapshot(db)[1] == head_before
        assert snapshot(db)[3] == agent_versions_before


def ask_v4_state(db, start):
    ask_v3_state(db, start)
    apply(db, ONTOLOGY_ASK_V4)
    apply(db, SOURCE_LANGUAGE)


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_ontology_ask_document_models_v5_matches_fresh_and_preserves_history(start):
    with database() as db, database() as fresh:
        ask_v4_state(db, start)
        old = ask_prompt_version(db, 4)
        apply(fresh, MIGRATIONS / "0.2.1/init.sql")
        apply(db, ONTOLOGY_ASK_V5)
        assert item_from_db(db, "bkn-project-ontology-ask") == item_from_db(fresh, "bkn-project-ontology-ask")
        new = ask_prompt_version(db, 5)
        assert new["f_content"] == ask_prompt_version(fresh, 5)["f_content"]
        assert new["f_localized_content"] == ask_prompt_version(fresh, 5)["f_localized_content"]
        assert new["f_source_language"] == "en-US"
        assert "extraction_instruction" in new["f_content"] and "document_mapping" in new["f_content"]
        assert "read_only" in new["f_content"] and "acceptance files are not provided" in new["f_content"]
        assert ask_prompt_version(db, 4) == old
        before = snapshot(db)
        apply(db, ONTOLOGY_ASK_V5)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 8))
def test_ontology_ask_document_models_v5_resumes_interrupted_upgrades(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            ask_v4_state(connection, "upgraded")
            if customized:
                connection.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='bkn-project-ontology-ask'")
        apply(expected, ONTOLOGY_ASK_V5)
        apply(db, ONTOLOGY_ASK_V5, limit=limit)
        apply(db, ONTOLOGY_ASK_V5)
        assert snapshot(db) == snapshot(expected)


@pytest.mark.parametrize("field", ["f_content", "f_localized_content"])
def test_ontology_ask_document_models_v5_keeps_custom_prompts(field):
    with database() as db:
        ask_v4_state(db, "upgraded")
        value = 'custom body' if field == "f_content" else '{"zh-CN":"custom body","en-US":"custom body"}'
        db.execute(f"UPDATE t_agent_prompt_version SET {field}=? WHERE f_prompt_id='bkn-project-ontology-ask-prompt' AND f_version=4", (value,))
        before = snapshot(db)
        apply(db, ONTOLOGY_ASK_V5)
        assert snapshot(db) == before


def test_ontology_ask_document_models_v5_does_not_take_over_an_operator_version():
    with database() as db, database() as fresh:
        ask_v4_state(db, "upgraded")
        apply(fresh, MIGRATIONS / "0.2.1/init.sql")
        official = ask_prompt_version(fresh, 5)
        db.execute("INSERT INTO t_agent_prompt_version (f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time,f_source_language) VALUES (?,?,?,?,?,?,?)", ("bkn-project-ontology-ask-prompt",5,official["f_content"],None,"operator",1000,"en-US"))
        before = snapshot(db)
        apply(db, ONTOLOGY_ASK_V5)
        assert snapshot(db) == before


# The last snapshot that seeds the graph explorer: from 0.3.0 the enterprise edition does.
GRAPH_EXPLORER_FRESH = MIGRATIONS / "0.2.2/init.sql"


def graph_prompt_version(db, version):
    return dict(db.execute(
        "SELECT * FROM t_agent_prompt_version WHERE f_prompt_id='graph_explorer_prompt' AND f_version=?",
        (version,),
    ).fetchone())


def graph_v1_state(db, start):
    """Graph explorer just before 0.2.2/04: upgraded through 0.2.1's 16, 21 and 41, or installed from an earlier snapshot at v1."""
    if start == "upgraded":
        apply(db, GRAPH_EXPLORER)
        apply(db, CLAIM_LOCALES)
        apply(db, BUILTIN_LOCALES)
        apply(db, SOURCE_LANGUAGE)
        apply(db, PUBLISH_BUILTINS)
        return
    with database() as upgraded:
        graph_v1_state(upgraded, "upgraded")
        v1 = graph_prompt_version(upgraded, 1)
    apply(db, GRAPH_EXPLORER_FRESH)
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=1,f_content=?,f_localized_content=?,f_source_language=? WHERE f_prompt_id='graph_explorer_prompt'",
        (v1["f_content"], v1["f_localized_content"], v1["f_source_language"]),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=1 WHERE f_prompt_id='graph_explorer_prompt'")
    db.execute("DELETE FROM t_agent_version WHERE f_agent_id='graph_explorer' AND f_version<>1")
    db.execute("UPDATE t_agent_version SET f_prompt_version=1,f_initial=1,f_current=1 WHERE f_agent_id='graph_explorer'")


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_graph_explorer_count_first_v2_matches_fresh_and_preserves_history(start):
    with database() as db, database() as fresh:
        graph_v1_state(db, start)
        old = graph_prompt_version(db, 1)
        apply(fresh, GRAPH_EXPLORER_FRESH)
        apply(db, GRAPH_EXPLORER_V2)
        assert item_from_db(db, "graph_explorer") == item_from_db(fresh, "graph_explorer")
        new = graph_prompt_version(db, 2)
        assert new["f_content"] == graph_prompt_version(fresh, 2)["f_content"]
        assert new["f_localized_content"] == graph_prompt_version(fresh, 2)["f_localized_content"]
        assert new["f_source_language"] == "zh-CN"
        locales = json.loads(new["f_localized_content"])
        assert locales["zh-CN"] == new["f_content"] and "RETURN count(x)" in locales["en-US"]
        assert "RETURN count(x)" in new["f_content"]
        assert "canvas_state 按对象类读出确切的 id" in new["f_content"]
        # Records are answered as Markdown tables, in both languages.
        assert "用 Markdown 表格" in new["f_content"] and "use a Markdown table" in locales["en-US"]
        assert graph_prompt_version(db, 1) == old
        rows = db.execute(
            "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='graph_explorer' ORDER BY f_version"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(1, 0, 0), (2, 1, 1)]
        before = snapshot(db)
        apply(db, GRAPH_EXPLORER_V2)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 9))
def test_graph_explorer_count_first_v2_resumes_interrupted_upgrades(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            graph_v1_state(connection, "upgraded")
            if customized:
                connection.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='graph_explorer'")
        apply(expected, GRAPH_EXPLORER_V2)
        apply(db, GRAPH_EXPLORER_V2, limit=limit)
        apply(db, GRAPH_EXPLORER_V2)
        assert snapshot(db) == snapshot(expected)


@pytest.mark.parametrize("field", ["f_content", "f_localized_content"])
def test_graph_explorer_count_first_v2_keeps_custom_prompts(field):
    with database() as db:
        graph_v1_state(db, "upgraded")
        value = 'custom body' if field == "f_content" else '{"zh-CN":"custom body","en-US":"custom body"}'
        db.execute(f"UPDATE t_agent_prompt_version SET {field}=? WHERE f_prompt_id='graph_explorer_prompt' AND f_version=1", (value,))
        before = snapshot(db)
        apply(db, GRAPH_EXPLORER_V2)
        assert snapshot(db) == before


def test_graph_explorer_count_first_v2_does_not_take_over_an_operator_version():
    with database() as db, database() as fresh:
        graph_v1_state(db, "upgraded")
        apply(fresh, GRAPH_EXPLORER_FRESH)
        official = graph_prompt_version(fresh, 2)
        db.execute("INSERT INTO t_agent_prompt_version (f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time,f_source_language) VALUES (?,?,?,?,?,?,?)", ("graph_explorer_prompt",2,official["f_content"],None,"operator",1000,"zh-CN"))
        before = snapshot(db)
        apply(db, GRAPH_EXPLORER_V2)
        assert snapshot(db) == before

def with_crlf_graph_v1(db, extra=""):
    """Store graph explorer's v1 body and translations with CRLF line endings, as some
    environments hold the official text (bkn-foundry#3295); extra customizes the body."""
    row = graph_prompt_version(db, 1)
    crlf = lambda text: text.replace("\r\n", "\n").replace("\n", "\r\n")
    locales = row["f_localized_content"]
    if locales:
        locales = json.dumps({k: crlf(v) for k, v in json.loads(locales).items()}, ensure_ascii=False)
    db.execute(
        "UPDATE t_agent_prompt_version SET f_content=?,f_localized_content=? WHERE f_prompt_id='graph_explorer_prompt' AND f_version=1",
        (crlf(row["f_content"]) + extra, locales),
    )
    assert "\r\n" in graph_prompt_version(db, 1)["f_content"]


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_graph_explorer_crlf_v1_is_upgraded_by_23_not_04(start):
    with database() as db, database() as fresh:
        graph_v1_state(db, start)
        with_crlf_graph_v1(db)
        old = graph_prompt_version(db, 1)
        apply(fresh, GRAPH_EXPLORER_FRESH)
        before = snapshot(db)
        apply(db, GRAPH_EXPLORER_V2)
        assert snapshot(db) == before
        apply(db, GRAPH_EXPLORER_V2_CRLF)
        assert item_from_db(db, "graph_explorer") == item_from_db(fresh, "graph_explorer")
        new = graph_prompt_version(db, 2)
        assert new["f_content"] == graph_prompt_version(fresh, 2)["f_content"]
        assert new["f_localized_content"] == graph_prompt_version(fresh, 2)["f_localized_content"]
        assert graph_prompt_version(db, 1) == old
        rows = db.execute(
            "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='graph_explorer' ORDER BY f_version"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(1, 0, 0), (2, 1, 1)]
        before = snapshot(db)
        apply(db, GRAPH_EXPLORER_V2_CRLF)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_graph_explorer_crlf_script_leaves_a_04_upgrade_alone(start):
    with database() as db:
        graph_v1_state(db, start)
        apply(db, GRAPH_EXPLORER_V2)
        before = snapshot(db)
        apply(db, GRAPH_EXPLORER_V2_CRLF)
        assert snapshot(db) == before


def test_graph_explorer_crlf_script_keeps_a_custom_prompt():
    with database() as db:
        graph_v1_state(db, "upgraded")
        with_crlf_graph_v1(db, extra="\r\ncustom rule")
        before = snapshot(db)
        apply(db, GRAPH_EXPLORER_V2_CRLF)
        assert snapshot(db) == before


@pytest.mark.parametrize("limit", range(1, 9))
def test_graph_explorer_crlf_script_resumes_interrupted_upgrades(limit):
    with database() as db, database() as expected:
        for connection in (db, expected):
            graph_v1_state(connection, "upgraded")
            with_crlf_graph_v1(connection)
        apply(expected, GRAPH_EXPLORER_V2_CRLF)
        apply(db, GRAPH_EXPLORER_V2_CRLF, limit=limit)
        apply(db, GRAPH_EXPLORER_V2_CRLF)
        assert snapshot(db) == snapshot(expected)


# The fresh install with smart Q&A at v2, before 0.3.0 seeded v3.
QA_V2_SNAPSHOT = MIGRATIONS / "0.2.2/init.sql"


def qa_prompt_version(db, version):
    return dict(db.execute(
        "SELECT * FROM t_agent_prompt_version WHERE f_prompt_id='studio_smart_qa_prompt' AND f_version=?",
        (version,),
    ).fetchone())


def qa_v1_state(db, start):
    """Smart Q&A just before 0.2.2/24: upgraded to 0.2.1, or installed from the 0.2.2 snapshot before 24."""
    if start == "upgraded":
        apply(db, MIGRATIONS / "0.2.1/init.sql")
        return
    with database() as upgraded:
        qa_v1_state(upgraded, "upgraded")
        v1 = qa_prompt_version(upgraded, 1)
    apply(db, QA_V2_SNAPSHOT)
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=1,f_content=?,f_localized_content=?,f_source_language=? WHERE f_prompt_id='studio_smart_qa_prompt'",
        (v1["f_content"], v1["f_localized_content"], v1["f_source_language"]),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=1 WHERE f_prompt_id='studio_smart_qa_prompt'")
    db.execute("DELETE FROM t_agent_version WHERE f_agent_id='studio_smart_qa' AND f_version<>1")
    db.execute("UPDATE t_agent_version SET f_prompt_version=1,f_initial=1,f_current=1 WHERE f_agent_id='studio_smart_qa'")


def with_crlf_qa_v1(db, extra="", version=1):
    row = qa_prompt_version(db, version)
    crlf = lambda text: text.replace("\r\n", "\n").replace("\n", "\r\n")
    locales = json.dumps({k: crlf(v) for k, v in json.loads(row["f_localized_content"]).items()}, ensure_ascii=False)
    db.execute(
        "UPDATE t_agent_prompt_version SET f_content=?,f_localized_content=? WHERE f_prompt_id='studio_smart_qa_prompt' AND f_version=?",
        (crlf(row["f_content"]) + extra, locales, version),
    )
    assert "\r\n" in qa_prompt_version(db, version)["f_content"]


@pytest.mark.parametrize("crlf", [False, True])
@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_smart_qa_display_names_v2_matches_fresh_and_preserves_history(start, crlf):
    with database() as db, database() as fresh:
        qa_v1_state(db, start)
        assert json.loads(qa_prompt_version(db, 1)["f_localized_content"])["en-US"]
        if crlf:
            with_crlf_qa_v1(db)
        old = qa_prompt_version(db, 1)
        apply(fresh, QA_V2_SNAPSHOT)
        apply(db, SMART_QA_V2)
        assert item_from_db(db, "studio_smart_qa") == item_from_db(fresh, "studio_smart_qa")
        new = qa_prompt_version(db, 2)
        assert new["f_content"] == qa_prompt_version(fresh, 2)["f_content"]
        assert new["f_localized_content"] == qa_prompt_version(fresh, 2)["f_localized_content"]
        assert new["f_source_language"] == "zh-CN"
        locales = json.loads(new["f_localized_content"])
        assert locales["zh-CN"] == new["f_content"]
        # Answers name properties by display name, never by id or as property=value.
        assert "不写属性 ID 或字段名" in new["f_content"] and "“属性=值”" in new["f_content"]
        assert "never property ids or field names" in locales["en-US"] and "never write property=value" in locales["en-US"]
        assert new["f_content"].replace("- 正文和表头里", "\0").split("\0")[0] in old["f_content"].replace("\r", "")
        assert qa_prompt_version(db, 1) == old
        rows = db.execute(
            "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='studio_smart_qa' ORDER BY f_version"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(1, 0, 0), (2, 1, 1)]
        before = snapshot(db)
        apply(db, SMART_QA_V2)
        assert snapshot(db) == before


def test_smart_qa_display_names_v2_leaves_a_fresh_install_alone():
    with database() as db:
        apply(db, QA_V2_SNAPSHOT)
        before = snapshot(db)
        apply(db, SMART_QA_V2)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 9))
def test_smart_qa_display_names_v2_resumes_interrupted_upgrades(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            qa_v1_state(connection, "upgraded")
            if customized:
                connection.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='studio_smart_qa'")
        apply(expected, SMART_QA_V2)
        apply(db, SMART_QA_V2, limit=limit)
        apply(db, SMART_QA_V2)
        assert snapshot(db) == snapshot(expected)


@pytest.mark.parametrize("field", ["f_content", "f_localized_content", "crlf"])
def test_smart_qa_display_names_v2_keeps_custom_prompts(field):
    with database() as db:
        qa_v1_state(db, "upgraded")
        if field == "crlf":
            with_crlf_qa_v1(db, extra="\r\ncustom rule")
        else:
            value = 'custom body' if field == "f_content" else '{"zh-CN":"custom body","en-US":"custom body"}'
            db.execute(f"UPDATE t_agent_prompt_version SET {field}=? WHERE f_prompt_id='studio_smart_qa_prompt' AND f_version=1", (value,))
        before = snapshot(db)
        apply(db, SMART_QA_V2)
        assert snapshot(db) == before


def test_smart_qa_display_names_v2_does_not_take_over_an_operator_version():
    with database() as db, database() as fresh:
        qa_v1_state(db, "upgraded")
        apply(fresh, QA_V2_SNAPSHOT)
        official = qa_prompt_version(fresh, 2)
        db.execute("INSERT INTO t_agent_prompt_version (f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time,f_source_language) VALUES (?,?,?,?,?,?,?)", ("studio_smart_qa_prompt",2,official["f_content"],None,"operator",1000,"zh-CN"))
        before = snapshot(db)
        apply(db, SMART_QA_V2)
        assert snapshot(db) == before


def qa_v2_state(db, start):
    """Smart Q&A just before 0.3.0/02: upgraded through 0.2.2/24, or installed from the 0.2.2 snapshot."""
    if start == "upgraded":
        apply(db, MIGRATIONS / "0.2.1/init.sql")
        apply(db, SMART_QA_V2)
    else:
        apply(db, QA_V2_SNAPSHOT)


@pytest.mark.parametrize("crlf", [False, True])
@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_smart_qa_one_reading_v3_matches_the_official_v3_and_preserves_history(start, crlf):
    with database() as db:
        qa_v2_state(db, start)
        if crlf:
            with_crlf_qa_v1(db, version=2)
        old = qa_prompt_version(db, 2)
        apply(db, SMART_QA_V3)
        new = qa_prompt_version(db, 3)
        assert new["f_content"] == SMART_QA_V3_BODIES["zh-CN"]
        assert json.loads(new["f_localized_content"]) == SMART_QA_V3_BODIES
        assert new["f_source_language"] == "zh-CN"
        assert qa_prompt_version(db, 2) == old
        rows = db.execute(
            "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='studio_smart_qa' ORDER BY f_version"
        ).fetchall()
        assert [tuple(row) for row in rows] == {
            "upgraded": [(1, 0, 0), (2, 0, 0), (3, 1, 1)],
            "installed": [(2, 0, 0), (3, 1, 1)],
        }[start]
        before = snapshot(db)
        apply(db, SMART_QA_V3)
        assert snapshot(db) == before


def test_smart_qa_one_reading_v3_changes_only_the_rules_on_answering_with_fewer_queries():
    with database() as db:
        qa_v2_state(db, "installed")
        apply(db, SMART_QA_V3)
        unnumbered = lambda text: [re.sub(r"^\d+\. ", "", line) for line in text.splitlines()]
        for language, case, groups, explain, once, empty in (
            (
                "zh-CN",
                "CASE 和 coalesce 做条件计数和空值兜底",
                "对 WITH 分组的结果只能再汇总一次",
                "写好的查询直接执行，不必先传 explain: true 校验",
                "按最常见的理解查一次",
                "结果为空、为 0 或多条并列也是查到的结果",
            ),
            (
                "en-US",
                "CASE and coalesce for conditional counts and null fallbacks",
                "A WITH's groups can be aggregated once more",
                "Run the query directly instead of passing explain: true first",
                "query once using the most common reading",
                "An empty, zero, or tied result is still a result",
            ),
        ):
            old = unnumbered(json.loads(qa_prompt_version(db, 2)["f_localized_content"])[language])
            new = unnumbered(json.loads(qa_prompt_version(db, 3)["f_localized_content"])[language])
            removed = [line for line in old if line not in new]
            added = [line for line in new if line not in old]
            # Rule 4 gains the sentence on a WITH's groups and its explain sentence
            # is replaced, and rule 5 is new; the rest only renumbers.
            assert len(removed) == 1 and "explain: true" in removed[0]
            assert len(added) == 2
            assert groups in added[0] and explain in added[0]
            assert once in added[1] and empty in added[1]
            assert removed[0].split(case)[0] + case in added[0]


def test_smart_qa_one_reading_v3_leaves_a_fresh_install_alone():
    with database() as db:
        apply(db, Path(selected_migrations("0.0.0")[0][0]))
        before = snapshot(db)
        apply(db, SMART_QA_V3)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 9))
def test_smart_qa_one_reading_v3_resumes_interrupted_upgrades(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            qa_v2_state(connection, "upgraded")
            if customized:
                connection.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='studio_smart_qa'")
        apply(expected, SMART_QA_V3)
        apply(db, SMART_QA_V3, limit=limit)
        apply(db, SMART_QA_V3)
        assert snapshot(db) == snapshot(expected)


def test_smart_qa_one_reading_v3_takes_the_next_free_agent_version():
    # A later settings change gave the Agent version 3 while the Prompt stayed at v2.
    with database() as db:
        qa_v2_state(db, "upgraded")
        db.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='studio_smart_qa'")
        db.execute("UPDATE t_agent_version SET f_current=0 WHERE f_agent_id='studio_smart_qa'")
        db.execute(
            "INSERT INTO t_agent_version SELECT f_agent_id,3,'custom-model',f_tools,f_limits,f_prompt_version,'[\"model\"]',0,1,0,'operator',1000 "
            "FROM t_agent_version WHERE f_agent_id='studio_smart_qa' AND f_version=2"
        )
        apply(db, SMART_QA_V3)
        rows = db.execute(
            "SELECT f_version,f_model,f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='studio_smart_qa' ORDER BY f_version"
        ).fetchall()
        # The customized settings move to v3 as version 4; restore returns to the official
        # settings with v3, copied as version 5.
        assert [tuple(row) for row in rows][2:] == [(3, "custom-model", 2, 0, 0), (4, "custom-model", 3, 0, 1), (5, "", 3, 1, 0)]
        before = snapshot(db)
        apply(db, SMART_QA_V3)
        assert snapshot(db) == before


@pytest.mark.parametrize("field", ["f_content", "f_localized_content", "crlf"])
def test_smart_qa_one_reading_v3_keeps_custom_prompts(field):
    with database() as db:
        qa_v2_state(db, "upgraded")
        if field == "crlf":
            with_crlf_qa_v1(db, extra="\r\ncustom rule", version=2)
        else:
            value = 'custom body' if field == "f_content" else '{"zh-CN":"custom body","en-US":"custom body"}'
            db.execute(f"UPDATE t_agent_prompt_version SET {field}=? WHERE f_prompt_id='studio_smart_qa_prompt' AND f_version=2", (value,))
        before = snapshot(db)
        apply(db, SMART_QA_V3)
        assert snapshot(db) == before


def test_smart_qa_one_reading_v3_does_not_take_over_an_operator_version():
    with database() as db, database() as fresh:
        qa_v2_state(db, "upgraded")
        db.execute("INSERT INTO t_agent_prompt_version (f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time,f_source_language) VALUES (?,?,?,?,?,?,?)", ("studio_smart_qa_prompt",3,SMART_QA_V3_BODIES["zh-CN"],None,"operator",1000,"zh-CN"))
        before = snapshot(db)
        apply(db, SMART_QA_V3)
        assert snapshot(db) == before


def qa_v4_state(db, start):
    """Smart Q&A just before 0.3.0/05: upgraded through 0.3.0/04, or installed with v4 as its default."""
    if start == "upgraded":
        qa_v2_state(db, "upgraded")
        apply(db, SMART_QA_V3)
        apply(db, SMART_QA_V4)
        return
    apply(db, QA_V2_SNAPSHOT)
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=4,f_content=?,f_localized_content=? WHERE f_prompt_id='studio_smart_qa_prompt'",
        (SMART_QA_V4_BODIES["zh-CN"], json.dumps(SMART_QA_V4_BODIES, ensure_ascii=False)),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=4 WHERE f_prompt_id='studio_smart_qa_prompt'")
    db.execute("UPDATE t_agent_version SET f_prompt_version=4 WHERE f_agent_id='studio_smart_qa'")


# What the default must tell the model. Without the first two rules a tenant code was
# rewritten to a type word plus the code, and an existing record was reported missing.
SMART_QA_DEFAULT_RULES = {
    "zh-CN": (
        "确认结构后（第 1 条）查这条记录的第一次取数查询，就按用户原文做等值过滤",
        "用户明确要求包含或模糊匹配时除外",
        "先按第 2 条取原文，再按本条查记录",
        "命中多条不同记录时分别列出，并说明各按哪种写法命中，不自行选一条",
        "过滤用的对象类和属性已按第 1 条确认、上述精确核对零命中时",
        "过滤值里必须有去掉类别词后的原值 K9",
        "绝不能只用带类别词的写法过滤",
        "类别词照用户原文、不翻译",
        "发这次查询前逐个核对用户用类别词引出的值",
        "名称类属性还必须同时带上照用户原文抄的带类别词写法",
        "就回答“未登记/未找到”并停止",
        "只有统计类问题原因不清楚时最多再查一次",
        "依据只写实际执行过的查询用到的对象和条件",
        "先用 search_instance 检索知识网络中的文档原文块",
        "只写本次工具实际返回过的出处",
        "文档名称照工具返回的写全并放在《》里（可省略扩展名，不要缩写成编号）",
        "原文块带 block_id 属性时，标识就写它的值，照返回值原样写在“原文块”后面",
        "不写成区间（连续几块也逐个写出）",
        "也不和文档名或其他编号用 -、/、.、_ 连成一串",
        "几份文档的原文块 block_id 相同时，每个都写在它的文档名旁边",
        "指标名称、版本和查询的时间范围",
        "先用 search_schema 查这个术语",
        "要查的写法是标准名本身加上 other_spellings 里的每一种（other_spellings 里不含标准名，别漏了它），在同一条查询里用 OR 连起各写法的 CONTAINS",
        "只差一两个字的写法也各写一个，CONTAINS 只认原样的字",
        "CONTAINS 要写 N+1 个，发出查询前数一下",
        "结论报合起来的数，依据里列出查询里实际用到的写法",
        "写法里有字母缩写时，它可能落在别的单词里",
        "再用 search_schema 单独查这个缩写，返回不止一个术语即是",
        "取回命中的记录逐条核对，剔除不是在说这个术语的",
        "缩写是共用的，就在同一字段再查一次别的术语的标准名和其他写法（不含共用的缩写）",
        "对照两个术语的定义（definition）和两边查到的记录，说的更像别的术语的剔除",
        "同时返回命中数和剔除后的数",
        "结论用剔除后的数，不要自己加减；依据里写明剔除了哪些、为什么",
        "不要只把按问题原文写法命中的数作为结论",
        "按编号或名称查找某条记录仍按第 3 条",
        "不属于第 9 条所说的重复核对",
    ),
    "en-US": (
        "after the structure is confirmed (item 1), make the first data query for that record an equality filter (== or in) on the value the user gave",
        "unless the user explicitly asks for a contains or fuzzy match",
        "fetch the source text under item 2 first, then look up the record under this item",
        "list each one and say which spelling it matched; do not pick one yourself",
        "confirmed under item 1 and such an exact check matches nothing",
        "A type word the user puts before a value is not part of the value",
        "even when it is a single letter",
        '== "store K9" on its own is always wrong',
        'in ["K9","store K9","Store K9"]',
        "answer that it is not registered / not found and stop",
        "only for a statistics question whose cause is unclear, query at most once more",
        "names only the objects and conditions of queries you actually ran",
        "first use search_instance to retrieve the source-text blocks",
        "Cite only sources a tool actually returned in this run",
        "the document name in full as the tool returned it, untranslated and in quotation marks (the file extension may be dropped; do not shorten it to a code)",
        'When a source-text block has a block_id property, its identifier is that value, written after the word "block" exactly as returned',
        "do not write a range (write consecutive blocks out one by one)",
        "do not join it to the document name or another code with -, /, . or _",
        "when blocks of different documents share a block_id, write each one next to its document name",
        "state the metric's name, version and the time range queried",
        "first look the term up with search_schema",
        "The spellings to query are the standard name itself plus every entry in other_spellings (other_spellings does not include the standard name, so do not leave it out), one CONTAINS each joined with OR in a single query",
        "spellings that differ by only a character or two each get their own CONTAINS too",
        "so the query needs N+1 CONTAINS: count them before sending it",
        "Headline the combined count and list in the basis the spellings the query actually used",
        "A letter abbreviation may sit inside another word",
        "look the abbreviation up on its own with search_schema: it is shared when more than one term comes back",
        "fetch the matched records and check each, dropping those that are not about this term",
        "when the abbreviation is shared, query the same field again for the other term's standard name and other spellings (without the shared abbreviation)",
        "compare each record matched only by the shared abbreviation with the two terms' definitions (definition) and the records each query found",
        "returning both the matched count and the count after dropping",
        "headline the count after dropping rather than adding or subtracting yourself; say in the basis which were dropped and why",
        "Do not headline only the count that matches the question's own spelling",
        "Looking up one record by its code or name still follows item 3",
        "it is not the repeated checking that item 9 rules out",
    ),
}


@pytest.mark.parametrize("start", ["fresh", "upgraded"])
def test_smart_qa_default_filters_on_the_users_own_values(start):
    with database() as db:
        if start == "fresh":
            apply(db, Path(selected_migrations("0.0.0")[0][0]))
        else:
            qa_v2_state(db, "upgraded")
            for path in selected_migrations("0.2.2")[1][0][0][1]:
                apply(db, Path(path))
        current = db.execute(
            "SELECT f_current_version FROM t_agent_prompt WHERE f_prompt_id='studio_smart_qa_prompt'"
        ).fetchone()[0]
        bodies = json.loads(qa_prompt_version(db, current)["f_localized_content"])
        for language, rules in SMART_QA_DEFAULT_RULES.items():
            assert [rule for rule in rules if rule not in bodies[language]] == []


@pytest.mark.parametrize("crlf", [False, True])
@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_smart_qa_exact_values_v5_publishes_v5_and_preserves_history(start, crlf):
    with database() as db:
        qa_v4_state(db, start)
        if crlf:
            with_crlf_qa_v1(db, version=4)
        old = qa_prompt_version(db, 4)
        apply(db, SMART_QA_V5)
        new = qa_prompt_version(db, 5)
        assert new["f_content"] == SMART_QA_V5_BODIES["zh-CN"]
        assert json.loads(new["f_localized_content"]) == SMART_QA_V5_BODIES
        assert new["f_source_language"] == "zh-CN"
        assert qa_prompt_version(db, 4) == old
        current = db.execute(
            "SELECT f_prompt_version,f_initial FROM t_agent_version WHERE f_agent_id='studio_smart_qa' AND f_current=1"
        ).fetchall()
        assert [tuple(row) for row in current] == [(5, 1)]
        before = snapshot(db)
        apply(db, SMART_QA_V5)
        assert snapshot(db) == before


def test_smart_qa_exact_values_v5_keeps_every_v4_rule():
    zh, en = (SMART_QA_V4_BODIES[language] for language in ("zh-CN", "en-US"))
    with database() as db:
        qa_v4_state(db, "installed")
        apply(db, SMART_QA_V5)
        bodies = json.loads(qa_prompt_version(db, 5)["f_localized_content"])
    unnumbered = lambda text: [re.sub(r"^\d+\. ", "", line) for line in text.splitlines()]
    for old, language in ((zh, "zh-CN"), (en, "en-US")):
        # Only the rule on empty results and the basis line are edited; the rest renumbers.
        removed = [line for line in unnumbered(old) if line not in unnumbered(bodies[language])]
        added = [line for line in unnumbered(bodies[language]) if line not in unnumbered(old)]
        assert len(removed) == 2
        assert len(added) == 7


def test_smart_qa_exact_values_v5_leaves_a_fresh_install_alone():
    with database() as db:
        apply(db, Path(selected_migrations("0.0.0")[0][0]))
        before = snapshot(db)
        apply(db, SMART_QA_V5)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, len(list(statements(SMART_QA_V5)))))
def test_smart_qa_exact_values_v5_resumes_interrupted_upgrades(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            qa_v4_state(connection, "upgraded")
            if customized:
                connection.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='studio_smart_qa'")
        apply(expected, SMART_QA_V5)
        apply(db, SMART_QA_V5, limit=limit)
        apply(db, SMART_QA_V5)
        assert snapshot(db) == snapshot(expected)


@pytest.mark.parametrize("field", ["f_content", "f_localized_content", "crlf"])
def test_smart_qa_exact_values_v5_keeps_custom_prompts(field):
    with database() as db:
        qa_v4_state(db, "upgraded")
        if field == "crlf":
            with_crlf_qa_v1(db, extra="\r\ncustom rule", version=4)
        else:
            value = 'custom body' if field == "f_content" else '{"zh-CN":"custom body","en-US":"custom body"}'
            db.execute(f"UPDATE t_agent_prompt_version SET {field}=? WHERE f_prompt_id='studio_smart_qa_prompt' AND f_version=4", (value,))
        before = snapshot(db)
        apply(db, SMART_QA_V5)
        assert snapshot(db) == before


def test_smart_qa_exact_values_v5_does_not_take_over_an_operator_version():
    with database() as db:
        qa_v4_state(db, "upgraded")
        db.execute("INSERT INTO t_agent_prompt_version (f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time,f_source_language) VALUES (?,?,?,?,?,?,?)", ("studio_smart_qa_prompt",5,SMART_QA_V4_BODIES["zh-CN"],None,"operator",1000,"zh-CN"))
        before = snapshot(db)
        apply(db, SMART_QA_V5)
        assert snapshot(db) == before


def qa_v5_state(db, start):
    """Smart Q&A just before 0.3.0/06: upgraded through 0.3.0/05, or installed with v5 as its default."""
    if start == "upgraded":
        qa_v4_state(db, "upgraded")
        apply(db, SMART_QA_V5)
        return
    apply(db, QA_V2_SNAPSHOT)
    db.execute(
        "UPDATE t_agent_prompt_version SET f_version=5,f_content=?,f_localized_content=? WHERE f_prompt_id='studio_smart_qa_prompt'",
        (SMART_QA_V5_BODIES["zh-CN"], json.dumps(SMART_QA_V5_BODIES, ensure_ascii=False)),
    )
    db.execute("UPDATE t_agent_prompt SET f_current_version=5 WHERE f_prompt_id='studio_smart_qa_prompt'")
    db.execute("UPDATE t_agent_version SET f_prompt_version=5 WHERE f_agent_id='studio_smart_qa'")


@pytest.mark.parametrize("crlf", [False, True])
@pytest.mark.parametrize("start", ["upgraded", "installed"])
def test_smart_qa_english_values_v6_publishes_v6_and_preserves_history(start, crlf):
    with database() as db:
        qa_v5_state(db, start)
        if crlf:
            with_crlf_qa_v1(db, version=5)
        old = qa_prompt_version(db, 5)
        apply(db, SMART_QA_V6)
        new = qa_prompt_version(db, 6)
        assert new["f_content"] == SMART_QA_V6_BODIES["zh-CN"]
        assert json.loads(new["f_localized_content"]) == SMART_QA_V6_BODIES
        assert new["f_source_language"] == "zh-CN"
        assert qa_prompt_version(db, 5) == old
        current = db.execute(
            "SELECT f_prompt_version,f_initial FROM t_agent_version WHERE f_agent_id='studio_smart_qa' AND f_current=1"
        ).fetchall()
        assert [tuple(row) for row in current] == [(6, 1)]
        before = snapshot(db)
        apply(db, SMART_QA_V5)
        apply(db, SMART_QA_V6)
        assert snapshot(db) == before


def test_smart_qa_english_values_v6_changes_only_the_lookup_rule():
    with database() as db:
        qa_v5_state(db, "installed")
        apply(db, SMART_QA_V6)
        row = qa_prompt_version(db, 6)
        bodies = json.loads(row["f_localized_content"])
    assert row["f_content"] == bodies["zh-CN"]
    for language, body in SMART_QA_V5_BODIES.items():
        old, new = body.splitlines(), bodies[language].splitlines()
        assert len(old) == len(new)
        assert [line[:2] for line, changed in zip(old, new) if line != changed] == ["3."]


def test_smart_qa_english_values_v6_leaves_a_fresh_install_alone():
    with database() as db:
        apply(db, Path(selected_migrations("0.0.0")[0][0]))
        before = snapshot(db)
        apply(db, SMART_QA_V6)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, len(list(statements(SMART_QA_V6)))))
def test_smart_qa_english_values_v6_resumes_interrupted_upgrades(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            qa_v5_state(connection, "upgraded")
            if customized:
                connection.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='studio_smart_qa'")
        apply(expected, SMART_QA_V6)
        apply(db, SMART_QA_V6, limit=limit)
        apply(db, SMART_QA_V6)
        assert snapshot(db) == snapshot(expected)


@pytest.mark.parametrize("field", ["f_content", "f_localized_content", "english", "crlf"])
def test_smart_qa_english_values_v6_keeps_custom_prompts(field):
    with database() as db:
        qa_v5_state(db, "upgraded")
        if field == "crlf":
            with_crlf_qa_v1(db, extra="\r\ncustom rule", version=5)
        else:
            column = "f_localized_content" if field == "english" else field
            value = {
                "f_content": "custom body",
                "f_localized_content": '{"zh-CN":"custom body","en-US":"custom body"}',
                # Only the translation was edited; the zh-CN body is still the official one.
                "english": json.dumps({**SMART_QA_V5_BODIES, "en-US": "custom body"}, ensure_ascii=False),
            }[field]
            db.execute(f"UPDATE t_agent_prompt_version SET {column}=? WHERE f_prompt_id='studio_smart_qa_prompt' AND f_version=5", (value,))
        before = snapshot(db)
        apply(db, SMART_QA_V6)
        assert snapshot(db) == before


def test_smart_qa_english_values_v6_does_not_take_over_an_operator_version():
    with database() as db:
        qa_v5_state(db, "upgraded")
        db.execute("INSERT INTO t_agent_prompt_version (f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time,f_source_language) VALUES (?,?,?,?,?,?,?)", ("studio_smart_qa_prompt",6,SMART_QA_V5_BODIES["zh-CN"],None,"operator",1000,"zh-CN"))
        before = snapshot(db)
        apply(db, SMART_QA_V6)
        assert snapshot(db) == before


def test_eval_assistant_delta_preserves_existing_defaults():
    fresh, upgrade = selected_migrations("0.2.1")
    assert fresh == [str(MIGRATIONS / "0.3.1/init.sql"), "0.3.1"]
    assert upgrade == [[["0.2.2", [str(GRAPH_EXPLORER_V2), str(ANALYSIS_WRITER), str(EVAL_ASSISTANT), str(SEMANTIC_DROP_API_NAME), str(GRAPH_EXPLORER_V2_CRLF), str(SMART_QA_V2)]], ["0.3.0", [str(TASK_PROGRESS), str(SMART_QA_V3), str(CYPHER_GENERATION_V2), str(SMART_QA_V4), str(SMART_QA_V5), str(SMART_QA_V6), str(SMART_QA_V7), str(SMART_QA_V8), str(SMART_QA_V9), str(SMART_QA_V10)]], ["0.3.1", [str(GLOBAL_ASSISTANT)]]], "0.3.1", True]
    with database() as db:
        apply(db, MIGRATIONS / "0.2.1/init.sql")
        assert db.execute("SELECT COUNT(*) FROM t_agent WHERE f_agent_id='eval_assistant'").fetchone()[0] == 0
        before = snapshot(db)
        apply(db, EVAL_ASSISTANT)
        after = snapshot(db)
        assert all(row in new_rows for rows, new_rows in zip(before, after) for row in rows)
        assert item_from_db(db, "eval_assistant")["spec"]["status"] == "published"
        apply(db, EVAL_ASSISTANT)
        assert snapshot(db) == after


def cg_prompt_version(db, version):
    row = db.execute(
        "SELECT * FROM t_agent_prompt_version WHERE f_prompt_id='cypher_generation_prompt' AND f_version=?",
        (version,),
    ).fetchone()
    return dict(row) if row else None


def cg_021_state(db, body):
    """Cypher generation as an early 0.2.1 build left it: v1 with an older body, no translations."""
    apply(db, MIGRATIONS / "0.2.1/init.sql")
    db.execute(
        "UPDATE t_agent_prompt_version SET f_content=?,f_localized_content=NULL WHERE f_prompt_id='cypher_generation_prompt' AND f_version=1",
        (body,),
    )


@pytest.mark.parametrize("crlf", [False, True])
@pytest.mark.parametrize("body", CYPHER_GENERATION_021_BODIES)
def test_cypher_generation_v2_brings_an_early_021_prompt_up_to_date(body, crlf):
    with database() as db, database() as fresh:
        cg_021_state(db, body.replace("\n", "\r\n") if crlf else body)
        assert "UNION" in body
        old = cg_prompt_version(db, 1)
        apply(fresh, MIGRATIONS / "0.3.0/init.sql")
        official = cg_prompt_version(fresh, 1)
        apply(db, CYPHER_GENERATION_V2)
        new = cg_prompt_version(db, 2)
        assert new["f_content"] == official["f_content"]
        assert new["f_localized_content"] == official["f_localized_content"]
        assert new["f_source_language"] == "zh-CN"
        assert "UNION 只能合并返回值的几段" in new["f_content"]
        assert cg_prompt_version(db, 1) == old
        assert db.execute(
            "SELECT f_current_version FROM t_agent_prompt WHERE f_prompt_id='cypher_generation_prompt'"
        ).fetchone()[0] == 2
        rows = db.execute(
            "SELECT f_prompt_version,f_initial,f_current FROM t_agent_version WHERE f_agent_id='cypher_generation' ORDER BY f_version"
        ).fetchall()
        assert [tuple(row) for row in rows] == [(1, 0, 0), (2, 1, 1)]
        before = snapshot(db)
        apply(db, CYPHER_GENERATION_V2)
        assert snapshot(db) == before


@pytest.mark.parametrize("start", ["0.2.1/init.sql", "0.3.0/init.sql"])
def test_cypher_generation_v2_leaves_the_current_body_alone(start):
    with database() as db:
        apply(db, MIGRATIONS / start)
        before = snapshot(db)
        apply(db, CYPHER_GENERATION_V2)
        assert snapshot(db) == before


@pytest.mark.parametrize("customized", [False, True])
@pytest.mark.parametrize("limit", range(1, 9))
def test_cypher_generation_v2_resumes_interrupted_upgrades(limit, customized):
    with database() as db, database() as expected:
        for connection in (db, expected):
            cg_021_state(connection, CYPHER_GENERATION_021_BODIES[0])
            if customized:
                connection.execute("UPDATE t_agent SET f_model='custom-model' WHERE f_agent_id='cypher_generation'")
        apply(expected, CYPHER_GENERATION_V2)
        apply(db, CYPHER_GENERATION_V2, limit=limit)
        apply(db, CYPHER_GENERATION_V2)
        assert snapshot(db) == snapshot(expected)


@pytest.mark.parametrize("change", ["custom body", "translations", "operator v2"])
def test_cypher_generation_v2_keeps_what_an_operator_changed(change):
    with database() as db:
        cg_021_state(db, CYPHER_GENERATION_021_BODIES[0])
        if change == "custom body":
            db.execute("UPDATE t_agent_prompt_version SET f_content=? WHERE f_prompt_id='cypher_generation_prompt' AND f_version=1",
                       (CYPHER_GENERATION_021_BODIES[0] + "\ncustom rule",))
        elif change == "translations":
            db.execute("UPDATE t_agent_prompt_version SET f_localized_content=? WHERE f_prompt_id='cypher_generation_prompt' AND f_version=1",
                       ('{"zh-CN":"custom","en-US":"custom"}',))
        else:
            db.execute("INSERT INTO t_agent_prompt_version (f_prompt_id,f_version,f_content,f_vars_schema,f_create_user,f_create_time,f_source_language) VALUES (?,?,?,?,?,?,?)",
                       ("cypher_generation_prompt", 2, "operator body", None, "operator", 1000, "zh-CN"))
        before = snapshot(db)
        apply(db, CYPHER_GENERATION_V2)
        assert snapshot(db) == before

