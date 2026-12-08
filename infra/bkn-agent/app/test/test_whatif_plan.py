"""Laying out the analysis path, with a scripted model and no network."""

import asyncio

import pytest

from app.core.whatif import plan
from app.core.whatif.compute import Caller
from app.core.whatif.loop import LoopResult, LoopStopped, Refused
from app.core.whatif.stage import Progress, Stage, StageFailed

KN = {
    "id": "kn-1",
    "name": "供应链",
    "objectTypes": {
        "so": {"id": "so", "name": "销售订单", "properties": []},
        "mat": {"id": "mat", "name": "物料", "properties": []},
    },
    "relations": [{"id": "so_mat", "name": "订单物料", "source": "so", "target": "mat"}],
}

STEPS = [
    {"id": "s1", "label": "取消的订单行", "does": "找出未交付的订单行", "kind": "count", "types": ["so"], "relations": [], "after": []},
    {"id": "s2", "label": "少掉的物料需求", "does": "沿订单物料展开", "kind": "count", "types": ["mat"], "relations": ["so_mat"], "after": ["s1"]},
]


def make_stage():
    return Stage("m", "PLAN RULES", 10, 4_000, Caller("u1", "user", "tok"))


def scripted(script, seen):
    """A run_loop that hands the tools to `script`, as the real one would call them: a refusal is
    the tool's answer, and the loop stops when `done` holds."""

    async def fake(*, model_name, system, user, tools, max_steps, max_output_tokens, done, hooks=None, remind=None):
        seen.append({"model": model_name, "system": system, "user": user, "done": done, "hooks": hooks, "remind": remind})
        by_name = {tool.name: tool for tool in tools}

        async def call(args):
            try:
                return await by_name["propose_path"].run(args)
            except Refused as refusal:
                return str(refusal)

        await script(call)
        return LoopResult()

    return fake


def lay_out(monkeypatch, script, stage=None, **extra):
    seen = []
    monkeypatch.setattr(plan, "run_loop", scripted(script, seen))
    path = asyncio.run(plan.plan_path(stage or make_stage(), KN, "取消订单", **extra))
    return path, seen


def test_the_ai_is_told_what_does_not_hold_and_the_first_path_that_does_is_kept(monkeypatch):
    answers = []

    async def script(call):
        answers.append(await call({"steps": [STEPS[0], {**STEPS[1], "relations": ["made_up"]}]}))
        answers.append(await call({"steps": STEPS}))

    path, seen = lay_out(monkeypatch, script)
    assert "made_up" in answers[0]
    assert answers[1] == "路径已收到。"
    assert [s["label"] for s in path["steps"]] == ["取消的订单行", "少掉的物料需求"]
    # The loop is stopped by the path being kept.
    assert seen[0]["done"]() is True


def test_the_loop_is_not_done_while_the_path_is_refused(monkeypatch):
    done_after_refusal = []

    async def script(call):
        await call({"steps": [STEPS[0]]})
        done_after_refusal.append(seen[0]["done"]())

    seen = []
    monkeypatch.setattr(plan, "run_loop", scripted(script, seen))
    with pytest.raises(StageFailed):
        asyncio.run(plan.plan_path(make_stage(), KN, "取消订单"))
    assert done_after_refusal == [False]


def test_a_path_of_the_wrong_shape_is_refused_with_what_a_path_is(monkeypatch):
    answers = []

    async def script(call):
        answers.append(await call({"steps": [{"id": "s1"}]}))
        answers.append(await call({"steps": STEPS}))

    lay_out(monkeypatch, script)
    assert "path 须为" in answers[0]


def test_the_stage_prompt_is_the_system_and_the_network_and_question_are_in_the_message(monkeypatch):
    async def script(call):
        await call({"steps": STEPS})

    _, seen = lay_out(monkeypatch, script)
    assert seen[0]["system"] == "PLAN RULES"
    assert seen[0]["model"] == "m"
    assert "## 知识网络 供应链（kn-1）" in seen[0]["user"]
    assert seen[0]["user"].endswith("## 用户的问题\n取消订单")


def test_it_lays_out_again_with_what_the_person_said_to_change(monkeypatch):
    async def script(call):
        await call({"steps": STEPS})

    _, seen = lay_out(monkeypatch, script, previous={"steps": STEPS}, feedback="再算上库存")
    assert "上一版路径" in seen[0]["user"]
    assert "再算上库存" in seen[0]["user"]


def test_feedback_without_a_previous_path_is_not_asked_as_a_change(monkeypatch):
    async def script(call):
        await call({"steps": STEPS})

    _, seen = lay_out(monkeypatch, script, feedback="再算上库存")
    assert "上一版路径" not in seen[0]["user"]


def test_it_says_so_when_no_path_came(monkeypatch):
    async def script(call):
        return None

    with pytest.raises(StageFailed, match="未提交分析路径"):
        lay_out(monkeypatch, script)


def test_when_every_path_was_refused_the_last_problem_is_the_failure(monkeypatch):
    async def script(call):
        await call({"steps": [STEPS[0], {**STEPS[1], "relations": ["made_up"]}]})

    with pytest.raises(StageFailed, match="AI 规划的路径未通过校验.*made_up"):
        lay_out(monkeypatch, script)


def test_a_model_that_went_silent_stops_the_stage(monkeypatch):
    async def fake(**kwargs):
        raise LoopStopped("模型 5 分钟没有响应，已停止。")

    monkeypatch.setattr(plan, "run_loop", fake)
    with pytest.raises(LoopStopped, match="模型 5 分钟没有响应"):
        asyncio.run(plan.plan_path(make_stage(), KN, "取消订单"))


def test_progress_says_planning_and_the_tokens_the_ai_has_written(monkeypatch):
    states = []
    stage = make_stage()
    stage.progress = Progress(publish=lambda state: states.append(dict(state)))

    async def script(call):
        seen[0]["hooks"].on_tokens(120)
        await call({"steps": STEPS})

    seen = []
    monkeypatch.setattr(plan, "run_loop", scripted(script, seen))
    asyncio.run(plan.plan_path(stage, KN, "取消订单"))
    assert states[0] == {"phase": "planning"}
    assert states[-1]["tokens"] == 120


def test_an_ai_that_answers_in_words_is_told_to_hand_in_the_path(monkeypatch):
    async def script(call):
        # What the loop tells an AI that answers in words while no path is kept.
        told.append(seen[0]["remind"]())
        await call({"steps": STEPS})

    told, seen = [], []
    monkeypatch.setattr(plan, "run_loop", scripted(script, seen))
    asyncio.run(plan.plan_path(make_stage(), KN, "取消订单"))
    assert told == ["你还没有调用 propose_path 提交分析路径。请直接调用 propose_path 提交，不要只用文字描述路径。"]
