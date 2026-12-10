"""契约漂移守卫（#212）：docs/api/bkn-agent/bkn-agent.yaml 与实现不一致视为 bug。"""
import json
from pathlib import Path

import yaml

from app.contract_spec import PAID_SCHEMA_PROPERTIES, PAID_SCHEMAS, community_openapi
from app.main import app

SPEC_PATH = (
    Path(__file__).resolve().parents[4] / "docs" / "api" / "bkn-agent" / "bkn-agent.yaml"
)


def test_frozen_spec_matches_app():
    frozen = yaml.safe_load(SPEC_PATH.read_text(encoding="utf-8"))
    live = community_openapi(app)
    assert live == frozen, (
        "契约漂移：spec 先行——先改 docs/api/bkn-agent/bkn-agent.yaml 评审，"
        "实现对齐后运行 `python scripts/export_openapi.py` 重新导出提交。"
    )


def test_spec_is_openapi_31():
    frozen = yaml.safe_load(SPEC_PATH.read_text(encoding="utf-8"))
    assert frozen["openapi"].startswith("3.1")
    assert frozen["info"]["title"] == "bkn-agent"


def test_community_contract_leaves_out_professional_surface():
    """Each name the filter drops must still exist in the app, or the filter has gone stale."""
    live = json.loads(json.dumps(app.openapi()))
    published = community_openapi(app)
    live_schemas = live["components"]["schemas"]
    published_schemas = published["components"]["schemas"]
    assert PAID_SCHEMAS <= live_schemas.keys()
    assert not PAID_SCHEMAS & published_schemas.keys()
    # The paid editions' routes come with the enterprise distribution, not this app.
    for path in live["paths"]:
        assert not path.startswith((
            "/api/bkn-agent/v1/whatif", "/api/bkn-agent/v1/metric-design", "/api/bkn-agent/v1/business-knowledge",
            "/api/bkn-agent/v1/handling-inputs",
        )), path
    for schema, names in PAID_SCHEMA_PROPERTIES.items():
        assert names <= live_schemas[schema]["properties"].keys(), schema
        assert not names & published_schemas[schema]["properties"].keys(), schema
    text = json.dumps(published)
    for name in PAID_SCHEMAS:
        assert name not in text


def test_community_contract_keeps_what_the_service_returns():
    """The agent responses and the export package always carry skills, so the contract keeps it."""
    published = community_openapi(app)
    schemas = published["components"]["schemas"]
    assert "skills" in schemas["AgentOut"]["properties"]
    # POST /export answers ExportPackage, whose items carry an AgentSpec.
    assert schemas["AgentExportItem"]["properties"]["spec"]["$ref"] == "#/components/schemas/AgentSpec"
    assert "BknAgent.Edition.SkillRequired" in schemas["AgentSpec"]["properties"]["skills"]["description"]
