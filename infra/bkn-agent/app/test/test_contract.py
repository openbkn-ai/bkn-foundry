"""契约漂移守卫（#212）：docs/api/bkn-agent/bkn-agent.yaml 与实现不一致视为 bug。"""
import json
from pathlib import Path

import yaml

from app.contract_spec import PAID_PATHS, PAID_PROPERTIES, PAID_SCHEMAS, community_openapi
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


def _property_names(node, found):
    if isinstance(node, list):
        for item in node:
            _property_names(item, found)
    elif isinstance(node, dict):
        if isinstance(node.get("properties"), dict):
            found.update(node["properties"])
        for value in node.values():
            _property_names(value, found)


def test_community_contract_leaves_out_professional_surface():
    """Each name the filter drops must still exist in the app, or the filter has gone stale."""
    live = json.loads(json.dumps(app.openapi()))
    published = community_openapi(app)
    assert PAID_SCHEMAS <= live["components"]["schemas"].keys()
    assert PAID_PATHS <= live["paths"].keys()
    live_properties = set()
    _property_names(live, live_properties)
    assert PAID_PROPERTIES <= live_properties
    assert "purpose" in live["components"]["schemas"]["ExecutionScope"]["properties"]

    assert not PAID_SCHEMAS & published["components"]["schemas"].keys()
    assert not PAID_PATHS & published["paths"].keys()
    published_properties = set()
    _property_names(published, published_properties)
    assert not PAID_PROPERTIES & published_properties
    assert "purpose" not in published["components"]["schemas"]["ExecutionScope"]["properties"]
    text = json.dumps(published)
    for name in PAID_SCHEMAS:
        assert name not in text
