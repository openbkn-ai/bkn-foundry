# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The what-if text catalog: placeholders resolve and the language fallback works."""

import ast
import string
from pathlib import Path

import pytest

from app.commons.i18n import whatif as catalog
from app.commons.locale import ENGLISH_LOCALE, reset_effective_locale, set_effective_locale

APP = Path(__file__).resolve().parents[1]


def _placeholders(template: str) -> set[str]:
    return {name for _, name, _, _ in string.Formatter().parse(template) if name is not None}


def _sources():
    yield from (APP / "core" / "whatif").rglob("*.py")
    yield APP / "routers" / "whatif.py"
    yield APP / "core" / "graph_explorer_tools.py"


def _text_calls():
    for path in _sources():
        for node in ast.walk(ast.parse(path.read_text(encoding="utf-8"))):
            if (
                isinstance(node, ast.Call)
                and isinstance(node.func, ast.Attribute)
                and node.func.attr == "text"
                and isinstance(node.func.value, ast.Name)
                and node.func.value.id == "wi"
            ):
                yield path, node


def test_placeholders_are_identifiers():
    # Templates read without parameters are never formatted and keep literal braces.
    formatted = {node.args[0].value for _, node in _text_calls() if node.keywords}
    assert formatted
    for key in formatted:
        for name in _placeholders(catalog.ZH[key]):
            assert name.isidentifier(), (key, name)


def test_every_call_site_passes_exactly_the_placeholders():
    seen = 0
    for path, node in _text_calls():
        assert isinstance(node.args[0], ast.Constant), (path, node.lineno)
        key = node.args[0].value
        assert key in catalog.ZH, (path, node.lineno, key)
        passed = {kw.arg for kw in node.keywords}
        needed = _placeholders(catalog.ZH[key]) if passed else set()
        assert passed == needed, (path.name, node.lineno, key)
        seen += 1
    assert seen > 100


def test_templates_without_params_keep_literal_braces(monkeypatch):
    monkeypatch.setitem(catalog.ZH, "t.braces", 'a {"k": 1}')
    assert catalog.text("t.braces") == 'a {"k": 1}'


def test_missing_key_raises():
    with pytest.raises(KeyError):
        catalog.text("no.such.key")


def test_english_falls_back_to_chinese_when_missing(monkeypatch):
    monkeypatch.setitem(catalog.ZH, "t.one", "你好 {name}")
    token = set_effective_locale(ENGLISH_LOCALE)
    try:
        assert catalog.text("t.one", name="x") == "你好 x"
    finally:
        reset_effective_locale(token)


def test_english_is_used_when_present(monkeypatch):
    monkeypatch.setitem(catalog.ZH, "t.one", "你好 {name}")
    monkeypatch.setitem(catalog.EN, "t.one", "hello {name}")
    assert catalog.text("t.one", name="x") == "你好 x"
    token = set_effective_locale(ENGLISH_LOCALE)
    try:
        assert catalog.text("t.one", name="x") == "hello x"
    finally:
        reset_effective_locale(token)


# Keys left Chinese on purpose: the page compares this word as is (investigation/whatif/runs.ts STOPPED).
PROTOCOL_KEYS = {"run.STOPPED.1"}


def _formatted_keys():
    return {node.args[0].value for _, node in _text_calls() if node.keywords}


def _shape(key: str, template: str):
    # A template read with parameters is formatted, so compare its placeholders and
    # format specs; one read without keeps its braces literal, so compare those.
    if key in _formatted_keys():
        return sorted((name, spec) for _, name, spec, _ in string.Formatter().parse(template) if name is not None)
    return (template.count("{"), template.count("}"))


def test_english_keys_exist_in_chinese_and_cover_all_but_the_protocol_words():
    assert set(catalog.EN) <= set(catalog.ZH)
    assert set(catalog.ZH) - set(catalog.EN) == PROTOCOL_KEYS


def test_english_has_the_placeholders_of_the_chinese():
    for key, template in catalog.EN.items():
        assert _shape(key, template) == _shape(key, catalog.ZH[key]), key
        # No Chinese is left in an English text, except the words the AI and the page exchange as is.
        leftover = [c for c in template if "一" <= c <= "鿿"]
        assert not leftover or key in {
            "plan.STEP_SCHEMA.2", "game.param_text.6", "game.play_game.14", "game.grow.done",
        } or key.startswith("graph."), (key, template)


def test_english_keeps_the_markers_the_english_prompts_rely_on():
    assert catalog.EN["game.param_text.6"].lstrip(". ").startswith("【口径开关")
    assert catalog.EN["spec.describe_path.4"].strip() == "(optional)"
    assert "adjustable object by object" in catalog.EN["spec.describe_path.6"]
    assert "不改" in catalog.EN["plan.STEP_SCHEMA.2"]


def test_the_stopped_word_is_a_plain_constant_the_page_compares():
    assert catalog.STOPPED == catalog.ZH["run.STOPPED.1"] == "已停止"


def test_texts_that_used_to_be_fixed_at_import_follow_the_request_language():
    from app.core.whatif import build, loop, plan, spec
    from app.core.whatif.game import engine

    def read():
        return (
            loop.stalled(), loop.overthought(), loop.cut_call(), build.no_assumptions(),
            spec.path_shape(), spec.steps_shape(),
            _step_description(plan._step_schema()),
            engine._roles_schema()["properties"]["basis"]["description"],
            engine._round_schema()["properties"]["cards"]["items"]["properties"]["title"]["description"],
        )

    def _step_description(schema):
        return schema["properties"]["optional"]["description"]

    zh = read()
    assert all(any("一" <= c <= "鿿" for c in item) for item in zh)
    token = set_effective_locale(ENGLISH_LOCALE)
    try:
        en = read()
    finally:
        reset_effective_locale(token)
    assert not any("一" <= c <= "鿿" for item in en for c in item)
    assert en[0] == "The model did not respond for 5 minutes and was stopped. Please try again."


def test_user_visible_failures_are_english_for_an_english_request():
    from app.core.whatif import spec

    token = set_effective_locale(ENGLISH_LOCALE)
    try:
        assert catalog.text("run.execute.1", v=15) == "The run did not finish within 15 minutes and was stopped. Please try again."
        assert catalog.text("rules.round_problems.21", total=0.9) == "The likelihoods of the cards of this round add up to 0.90; they must add up to 1"
        assert catalog.text("game.play_game.2", round=2) == "Round 2"
        assert spec.path_shape().startswith("path must be")
    finally:
        reset_effective_locale(token)
