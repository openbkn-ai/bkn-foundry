# Copyright openbkn.ai
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The what-if Agents as a fresh install seeds them: their prompts hold the
limits the stages keep in code, and leave what each run brings to the message."""

import json

import pytest

from app.commons.i18n import whatif as wi
from app.core.whatif import build, chain, runs, spec
from app.core.whatif.game import engine, rules
from app.test import test_shared_agent_seeds as seeds


@pytest.fixture(scope="module")
def seeded():
    db = seeds.database()
    seeds.apply(db, seeds.MIGRATIONS / "0.3.0/init.sql")
    yield db
    db.close()


def agent(db, agent_id):
    row = db.execute(
        """SELECT a.f_name, a.f_mode, a.f_status, a.f_limits, v.f_content, v.f_source_language,
                  v.f_localized_content
           FROM t_agent a
           JOIN t_agent_prompt p ON p.f_prompt_id = a.f_prompt_id
           JOIN t_agent_prompt_version v ON v.f_prompt_id = p.f_prompt_id AND v.f_version = p.f_current_version
           WHERE a.f_agent_id = ?""",
        (agent_id,),
    ).fetchone()
    assert row is not None, agent_id
    return dict(row)


@pytest.mark.parametrize("stage", ["plan", "build", "game"])
def test_each_stage_is_a_published_task_agent_with_the_stage_limits(seeded, stage):
    row = agent(seeded, runs.STAGE_AGENTS[stage])
    assert row["f_name"].startswith("沙盘推演")
    assert (row["f_mode"], row["f_status"]) == ("task", "published")
    assert json.loads(row["f_limits"]) == {
        "max_turns": runs.STAGE_MAX_STEPS[stage],
        "timeout_s": runs.STAGE_TIMEOUT_S[stage],
        "max_output_tokens": runs.STAGE_MAX_OUTPUT[stage],
    }
    variants = json.loads(row["f_localized_content"])
    assert row["f_source_language"] == "zh-CN"
    assert variants["zh-CN"] == row["f_content"]
    assert variants["en-US"] and variants["en-US"] != variants["zh-CN"]


def prompts(db, stage):
    variants = json.loads(agent(db, runs.STAGE_AGENTS[stage])["f_localized_content"])
    return variants["zh-CN"], variants["en-US"]


def test_the_path_prompt_holds_the_path_limit(seeded):
    zh, en = prompts(seeded, "plan")
    assert f"最多 {spec.PATH_STEPS_MAX} 步" in zh
    assert f"at most {spec.PATH_STEPS_MAX}." in en
    for text in (zh, en):
        assert "propose_path" in text
    # A change shared out over objects, where which ones matters, is decided object by object.
    assert "即使用户未要求，也在这些对象所在的步骤中填写 adjust" in zh
    assert "write adjust on the step of those objects even if the user did not ask" in en


def test_the_model_prompt_holds_the_read_and_model_limits(seeded):
    zh, en = prompts(seeded, "build")
    for part in (
        f"最多 {build.LOOKS_MAX} 条；脚本不读取探查查询",
        f"前 {build.SAMPLE_ROWS} 行",
        f"每条最多修改 {build.QUERY_FIXES} 次",
        f"共计最多提交 {build.READ_ROUNDS} 次",
        "与实际核对",
        "不再另设总数参数",
        "在 try_model 的 actual 中给出",
        f"总计最多 {spec.QUERIES_MAX + build.LOOKS_MAX} 条，其中供脚本读取（进入模型）的最多 {spec.QUERIES_MAX} 条",
        f"自动最多读取 {spec.ROW_CAP} 行",
        f"1 到 {spec.PARAMS_MAX} 个",
        f"从大到小列出最多 {spec.STEP_ITEMS_MAX} 个",
        f"“{spec.UNCHANGED}”",
    ):
        assert part in zh, part
    for part in (
        f"at most {build.LOOKS_MAX}; the script does not read exploratory queries",
        f"its first {build.SAMPLE_ROWS} rows",
        f"at most {build.QUERY_FIXES} fixes each",
        f"at most {build.READ_ROUNDS} hand-ins",
        "Checking against what happened",
        "with no separate total parameter",
        "in the actual of try_model",
        f"At most {spec.QUERIES_MAX + build.LOOKS_MAX} in all, of which those the script reads (that go into the model) at most {spec.QUERIES_MAX}",
        f"at most {spec.ROW_CAP} rows",
        f"1 to {spec.PARAMS_MAX} parameters",
        f"list at most {spec.STEP_ITEMS_MAX}",
        f'"{spec.UNCHANGED}"',
    ):
        assert part in en, part


def test_the_model_prompt_names_the_objects_changed_as_a_parameter_and_asks_how_each_figure_is_worked_out(seeded):
    zh, en = prompts(seeded, "build")
    for text in (zh, en):
        assert "`<" in text and "> IN $objects`" in text and 'params["objects"]' in text
        assert "len(params[\"objects\"])" in text and '"calc":' in text
    assert f"最多 {spec.OBJECTS_MAX} 个" in zh and f"不超过 {spec.CALC_CHARS} 字" in zh
    assert f"at most {spec.OBJECTS_MAX})" in en and f"at most {spec.CALC_CHARS} characters" in en
    # The $parameters of a query are the changed objects and the values another query read (chain),
    # written as the service reads them; the others are still filtered by in the script.
    assert "查询不能带 $参数" not in zh and "查询不带 $参数" not in zh
    assert "查询只能再带一种 $参数：$查询名__列名" in zh and "IN $links__sid" in zh
    assert "按变更对象以外的参数筛选在脚本中进行" in zh and "其他参数页面不为其传入取值" in zh
    assert "Queries cannot take $parameters" not in en and "queries take no $parameters" not in en
    assert "a query may take one other kind of $parameter: $<query>__<column>" in en and "IN $links__sid" in en
    assert "filter by the parameters other than the changed objects in the script" in en
    assert chain.ref_of("links__sid", {"links"}) == chain.Ref("links__sid", "links", "sid")
    # The sections the prompt speaks of are the ones the build writes into the message.
    assert wi.ZH["build.objects.bound"].startswith("## 变更对象\n") and "「## 变更对象」一节时" in zh
    assert wi.ZH["build.base_model.1"].startswith("## 可沿用的模型\n") and "「## 可沿用的模型」一节时" in zh
    assert wi.EN["build.objects.asked"].startswith("## Changed objects\n") and 'a "## Changed objects" section' in en
    assert wi.EN["build.base_model.1"].startswith("## Model to build on\n") and 'a "## Model to build on" section' in en


def test_the_game_prompt_holds_the_round_and_read_limits(seeded):
    zh, en = prompts(seeded, "game")
    assert f"默认共 {rules.ROUNDS} 轮" in zh and f"最多 {rules.ROUNDS_MAX} 轮" in zh
    assert f"每次最多返回 {engine.READ_ROWS} 行，全程最多 {engine.READS_MAX} 次" in zh
    assert f"{rules.ROUNDS} rounds by default" in en and f"at most {rules.ROUNDS_MAX})" in en
    assert f"at most {engine.READ_ROWS} rows each time, at most {engine.READS_MAX} times in all" in en
    # The model, the scenario and the business day come in the message; the rules say where.
    assert "业务日期见消息开头" in zh and "The business date is at the start of the message" in en
    assert "【口径开关】" in zh and "【口径开关】" in en


@pytest.mark.parametrize("stage", ["plan", "build", "game"])
def test_the_prompts_carry_no_run_of_their_own(seeded, stage):
    # What a run brings (the network, the path, the model, the day) goes in the message; the
    # prompt declares no variables, so it reaches the model exactly as written.
    for text in prompts(seeded, stage):
        assert "${" not in text
        assert "# 推演的模型" not in text
        assert "## 分析路径" not in text


def test_a_fresh_install_has_the_progress_column_and_an_upgrade_adds_it():
    init = (seeds.MIGRATIONS / "0.3.0/init.sql").read_text()
    table = init[init.index("create table if not exists t_agent_task"):]
    assert "f_progress         json         null," in table[: table.index(") engine")]
    assert "alter table t_agent_task\n    add column if not exists f_progress json null after f_output;" in (
        seeds.WHATIF.read_text()
    )
