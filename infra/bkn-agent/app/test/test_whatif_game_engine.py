"""The loop that plays a what-if game, with a scripted model and no network."""

import asyncio

import pytest

from app.core.whatif.compute import Caller, SandboxError
from app.core.whatif.game import engine, rules
from app.core.whatif.game.engine import play_game
from app.core.whatif.loop import LoopResult, LoopStopped, Refused
from app.core.whatif.stage import Progress, Stage, StageFailed
from app.test.test_whatif_game_rules import DATA, MODEL, ROLES, card, result

CALLER = Caller("u1", "user", "tok")
KN = {
    "id": "kn1",
    "name": "供应链",
    "objectTypes": {"po": {"id": "po", "name": "采购订单", "properties": [{"name": "id", "type": "string", "label": "编号"}]}},
    "relations": [],
}
BASE = {"output": "", "result": result(50_000, 9_240)}
VALUES = {"ratio": 100, "use_stock": False, "keep": {}}


def make_stage(published=None):
    stage = Stage("m", "RULES", 40, 16_000, CALLER)
    if published is not None:
        stage.progress = Progress(publish=lambda state: published.append(state["record"]["status"]))
    return stage


def scripted(attempts, seen):
    """A run_loop that makes the calls of each attempt in turn, as the real one does: a refusal is
    the tool's answer, and it stops when `done` holds after a call."""

    async def fake(*, model_name, system, user, tools, max_steps, max_output_tokens, done, hooks=None):
        seen.append({"system": system, "user": user})
        calls = attempts[len(seen) - 1]
        if isinstance(calls, Exception):
            raise calls
        by_name = {tool.name: tool for tool in tools}
        answers = []
        for name, args in calls:
            hooks.on_call(name)
            try:
                answers.append(await by_name[name].run(args))
            except Refused as refusal:
                answers.append(str(refusal))
            if done():
                break
        loop_result = LoopResult(steps=len(calls))
        loop_result.text = "\n".join(answers)
        return loop_result

    return fake


@pytest.fixture
def sandbox(monkeypatch):
    runs = []

    async def run_script(caller, code, data, values):
        runs.append(values)
        if values.get("boom"):
            raise SandboxError("脚本出错：boom", "script")
        return {"output": "", "result": result(50_000 * values["ratio"] / 100, 9_240)}

    async def cypher(caller, kn_id, query, parameters=None):
        return [{"supplier": "SUP-QX"}] * 40, False

    monkeypatch.setattr(engine, "run_script", run_script)
    monkeypatch.setattr(engine, "cypher", cypher)
    return runs


def play(attempts, seen, stage=None, **extra):
    args = dict(kn=KN, model=MODEL, values=VALUES, base=BASE, data=DATA, question="取消订单会怎样", today="2026-12-01")
    args.update(extra)
    return asyncio.run(play_game(stage or make_stage(), **args))


def round_args(n, parent, start, end, cards):
    return {"round": n, "label": f"第 {n} 轮", "theme": "应对", "parent": parent, "from": start, "to": end, "cards": cards}


def new_card(cid, p, **changes):
    c = card(cid, "root", p, changes)
    return {k: c[k] for k in ("id", "title", "p", "moves", "changes", "why")}


def whole_game():
    return [
        ("read_data", {"query": "MATCH (p) RETURN p", "purpose": "看供应商"}),
        ("set_roles", ROLES),
        ("submit_round", round_args(1, "root", "2026-12-02", "2026-12-14", [new_card("a", 0.6), new_card("b", 0.4)])),
        ("submit_round", round_args(2, "a", "2026-12-15", "2026-12-31", [new_card("c", 0.5), new_card("d", 0.5)])),
        ("submit_round", round_args(3, "c", "2027-01-01", "2027-01-15", [new_card("e", 0.5), new_card("f", 0.5)])),
    ]


def test_a_whole_game_is_played_and_worked_out_card_by_card(monkeypatch, sandbox):
    seen, published = [], []
    monkeypatch.setattr(engine, "run_loop", scripted([whole_game()], seen))
    record = play(None, seen, stage=make_stage(published))
    assert record["status"] == "done"
    assert "stuck" not in record and "error" not in record and "next" not in record
    assert sorted(record["cards"]) == ["a", "b", "c", "d", "e", "f"]
    assert [r["round"] for r in record["rounds"]] == [1, 2, 3]
    assert record["stats"]["reads"] == 1 and record["stats"]["calls"] == 5
    assert record["cards"]["a"]["value"] == 59_240
    assert record["roleAt"] == {"jj": {"step": "s5", "keys": ["791-000001"], "unit": "元"}}
    assert record["baseFigs"] == {"jj": 50_000}
    assert [e["kind"] for e in record["log"]] == ["read", "roles", "round", "round", "round"]
    # Each card is worked out with the path's settings stacked on the scenario's.
    assert len(sandbox) == 6 and all(v["ratio"] == 100 for v in sandbox)
    # The page is told after every change, ending on the finished record.
    assert published[0] == "running" and published[-1] == "done"
    assert len(published) > 8
    # The message carries the day, the model and the question; the rules stay in the system prompt.
    assert seen[0]["system"] == "RULES"
    user = seen[0]["user"]
    assert user.startswith("业务日期：2026-12-01")
    assert "# 推演的模型" in user and "问题：取消三个型号的订单" in user
    # The starting scenario is told by the settings' labels, not as the parameters' JSON.
    assert "出发的方案：\n- 取消比例：100\n- 先用库存：否\n- 保留不减：无\n\n出发的方案的结果：" in user
    assert '{"ratio"' not in user
    assert user.endswith("取消订单会怎样")


def test_a_change_no_side_can_answer_any_more_ends_the_game_with_why_and_nothing_played(monkeypatch, sandbox):
    seen = []
    why = "2022 年世界杯已经结束，比赛结果不会再改变"
    calls = [
        ("set_roles", {"basis": "", "roles": [], "rest": "", "settled": {"is_settled": True, "reason": why}}),
        ("submit_round", round_args(1, "root", "2026-12-02", "2026-12-14", [new_card("a", 0.6), new_card("b", 0.4)])),
    ]
    monkeypatch.setattr(engine, "run_loop", scripted([calls, calls], seen))
    with pytest.raises(StageFailed) as raised:
        play(None, seen)
    assert str(raised.value) == engine.wi.text("game.play_game.settled", reason=why)
    # It ends there: no round is asked for again, and no card is worked out.
    assert len(seen) == 1 and sandbox == []
    assert "settled" in engine._roles_schema()["properties"]
    # Asked first, before any side is set.
    assert "## 先判断变更是否已成定局" in seen[0]["user"]


def test_rounds_set_out_by_the_question_are_asked_for_by_theme_and_end_the_game(monkeypatch, sandbox):
    seen = []
    calls = [
        ("set_roles", {**ROLES, "rounds": ["小组赛", "淘汰赛"]}),
        ("submit_round", round_args(1, "root", "2026-12-02", "2026-12-14", [new_card("a", 0.6), new_card("b", 0.4)])),
        ("submit_round", round_args(2, "a", "2026-12-15", "2026-12-31", [new_card("c", 0.5), new_card("d", 0.5)])),
    ]
    answers = []
    real = scripted([calls], seen)

    async def fake(**kwargs):
        loop_result = await real(**kwargs)
        answers.extend(loop_result.text.split("\n"))
        return loop_result

    monkeypatch.setattr(engine, "run_loop", fake)
    record = play(None, seen)
    assert record["status"] == "done"
    assert record["roles"]["rounds"] == ["小组赛", "淘汰赛"]
    assert [r["round"] for r in record["rounds"]] == [1, 2]
    text = "\n".join(answers)
    assert "第 1 轮的主题为「小组赛」" in text and "第 2 轮的主题为「淘汰赛」" in text
    assert "2 轮推完了" in text


def test_a_round_is_worked_out_with_the_changes_and_the_next_round_follows_the_likeliest(monkeypatch, sandbox):
    seen = []
    cut = new_card("b", 0.4)
    cut["moves"] = [{"role": "me", "text": "砍一半"}]
    cut["changes"] = {"ratio": 50}
    calls = [
        ("set_roles", ROLES),
        ("submit_round", round_args(1, "root", "2026-12-02", "2026-12-14", [new_card("a", 0.6), cut])),
    ]
    monkeypatch.setattr(engine, "run_loop", scripted([calls, [], []], seen))
    record = play(None, seen)
    assert record["status"] == "failed" and record["stuck"] == "unfinished"
    assert record["cards"]["b"]["value"] == 34_240
    assert record["cards"]["b"]["changed"][0]["key"] == "791-000001"
    # Unfinished, the next round is told to a new conversation: the likeliest card of the round.
    assert "next" not in record
    assert "接着交第 2 轮：parent = a" in seen[1]["user"]
    assert record["log"][-1]["kind"] == "stalled"


def test_a_stopped_game_is_started_again_with_where_it_got_to(monkeypatch, sandbox):
    seen = []
    first = whole_game()[:3]
    second = whole_game()[3:]
    monkeypatch.setattr(engine, "run_loop", scripted([first, second], seen))
    record = play(None, seen)
    assert record["status"] == "done"
    assert len(seen) == 2
    again = seen[1]["user"]
    assert "推演进行到这里了：" in again
    assert "已定的角色（set_roles 已收下，不用再交）" in again
    assert "各方的数（fees 的费率按它算）：jj 50,000 元（第 s5 步 1 个对象）" in again
    assert "- a「a」p=0.6，招：jj …，changes={}，算出 可减金额 59,240" in again
    assert "接着交第 2 轮：parent = a（a），时间窗在 2026-12-14 之后。" in again
    assert "先 set_roles" not in again


def test_the_loop_is_started_again_twice_at_most(monkeypatch, sandbox):
    seen = []
    monkeypatch.setattr(engine, "run_loop", scripted([[], [], [], []], seen))
    record = play(None, seen)
    assert len(seen) == engine.RESTARTS_MAX + 1
    assert record["status"] == "failed" and record["stuck"] == "unfinished"
    assert [e["kind"] for e in record["log"]] == ["stalled"] * 3
    assert "先 set_roles 定角色。只用工具继续。" in seen[1]["user"]


def test_too_many_rejects_stop_the_game_without_another_start(monkeypatch, sandbox):
    seen = []
    bad = ("set_roles", {"basis": "x", "roles": []})
    monkeypatch.setattr(engine, "run_loop", scripted([[bad] * 20, [bad]], seen))
    record = play(None, seen)
    assert len(seen) == 1
    assert len(record["rejects"]) == engine.REJECTS_MAX
    assert record["status"] == "failed" and record["stuck"] == "rejects"
    assert record["rejects"][0] == {"tool": "set_roles", "problems": ["roles 不能为空"]}
    assert record["log"][0] == {**record["log"][0], "kind": "roles", "ok": False, "note": "roles 不能为空"}


def test_a_refusal_goes_back_to_the_model_as_the_tools_answer(monkeypatch, sandbox):
    seen = []
    answers = []

    async def fake(*, tools, done, hooks=None, **kwargs):
        seen.append(kwargs)
        by_name = {tool.name: tool for tool in tools}
        with pytest.raises(Refused) as refusal:
            await by_name["set_roles"].run({"basis": "x", "roles": []})
        answers.append(str(refusal.value))
        assert await by_name["submit_round"].run({}) == "先用 set_roles 定角色。"
        return LoopResult()

    monkeypatch.setattr(engine, "run_loop", fake)
    play(None, seen)
    assert answers[0] == "退回，请改好重交：\n- roles 不能为空"


def test_a_model_gone_silent_ends_the_record_with_why(monkeypatch, sandbox):
    seen = []
    monkeypatch.setattr(engine, "run_loop", scripted([whole_game()[:2], LoopStopped("模型 5 分钟没有响应，已停止。可以再试一次。")], seen))
    record = play(None, seen)
    assert record["status"] == "failed"
    assert record["error"] == "模型 5 分钟没有响应，已停止。可以再试一次。"
    assert "stuck" not in record
    assert len(record["roleAt"]) == 1  # what was played so far is kept


def test_a_card_the_model_cannot_work_out_shows_why_and_the_round_goes_on(monkeypatch, sandbox):
    seen = []
    calls = [
        ("set_roles", ROLES),
        ("submit_round", round_args(1, "root", "2026-12-02", "2026-12-14", [new_card("a", 0.5), new_card("b", 0.5)])),
    ]
    monkeypatch.setattr(engine, "run_loop", scripted([calls, []], seen))

    async def failing(caller, code, data, values):
        raise SandboxError("脚本出错：boom", "script")

    monkeypatch.setattr(engine, "run_script", failing)
    record = play(None, seen)
    assert record["cards"]["a"]["error"] == "脚本出错：boom"
    assert "value" not in record["cards"]["a"]
    assert "没算出来（脚本出错：boom）" in seen[1]["user"] or "（没算出）" in seen[1]["user"]
    assert "接着交第 2 轮：parent = a" in seen[1]["user"]


def test_read_data_shows_a_few_rows_and_stops_at_its_limit(monkeypatch, sandbox):
    seen, answers = [], []

    async def fake(*, tools, done, hooks=None, **kwargs):
        read = {t.name: t for t in tools}["read_data"]
        for _ in range(engine.READS_MAX + 1):
            answers.append(await read.run({"query": "MATCH (p) RETURN p", "purpose": "看"}))
        return LoopResult()

    monkeypatch.setattr(engine, "run_loop", fake)
    record = play(None, seen)
    assert answers[0].startswith("40 行（只给你看前 30 行）：[")
    assert answers[-1] == "read_data 已达 8 次上限，请使用已读取的数据继续。"
    assert record["stats"]["reads"] == engine.READS_MAX
    # What was read may be named by a reason or a role afterwards.
    assert record["log"][0] == {**record["log"][0], "kind": "read", "ok": True, "text": "看", "count": 40}


def test_a_failed_read_is_told_to_the_model_not_raised(monkeypatch, sandbox):
    seen, answers = [], []

    async def broken(caller, kn_id, query, parameters=None):
        raise ValueError("语法错误")

    monkeypatch.setattr(engine, "cypher", broken)

    async def fake(*, tools, done, hooks=None, **kwargs):
        answers.append(await {t.name: t for t in tools}["read_data"].run({"query": "x", "purpose": "看"}))
        return LoopResult()

    monkeypatch.setattr(engine, "run_loop", fake)
    record = play(None, seen)
    assert answers[0] == "查询失败：语法错误"
    assert record["log"][0]["ok"] is False


def test_a_game_with_nothing_to_play_with_fails_before_the_model_is_asked(monkeypatch, sandbox):
    seen = []
    monkeypatch.setattr(engine, "run_loop", scripted([[]], seen))
    empty = {"output": "", "result": {"headline": {"label": "x", "value": 0}, "figures": [], "factors": {"label": "f", "rows": []}}}
    with pytest.raises(StageFailed):
        play(None, seen, base=empty)
    assert seen == []


def test_a_conclusion_that_is_a_yes_or_no_is_played_and_a_card_says_whether_it_turns_it_over(monkeypatch, sandbox):
    async def run_script(caller, code, data, values):
        worked = result(50_000 * values["ratio"] / 100, 9_240)
        return {"output": "", "result": {**worked, "headline": {"label": "仍能夺冠", "value": values["ratio"] >= 100}}}

    monkeypatch.setattr(engine, "run_script", run_script)
    base = {"output": "", "result": {**result(50_000, 9_240), "headline": {"label": "仍能夺冠", "value": True}}}
    cut = new_card("b", 0.4)
    cut["moves"] = [{"role": "me", "text": "砍一半"}]
    cut["changes"] = {"ratio": 50}
    calls = [
        ("set_roles", ROLES),
        ("submit_round", round_args(1, "root", "2026-12-02", "2026-12-14", [new_card("a", 0.6), cut])),
    ]
    seen, answers = [], []
    real = scripted([calls, [], []], seen)

    async def fake(**kwargs):
        loop_result = await real(**kwargs)
        answers.extend(loop_result.text.split("\n"))
        return loop_result

    monkeypatch.setattr(engine, "run_loop", fake)
    record = play(None, seen, base=base)
    assert "本推演的结论为是否判断" in seen[0]["user"]
    assert record["cards"]["a"]["value"] is True and record["cards"]["b"]["value"] is False
    text = "\n".join(answers)
    assert "仍能夺冠 是 （同出发的方案）" in text
    assert "仍能夺冠 否 （与出发的方案相反，出发的方案为是）" in text
    # Nothing paid is taken off a yes or no.
    assert rules.net_of(record, "b") is False


def test_a_record_is_carried_on_from_where_it_got_to(monkeypatch, sandbox):
    seen = []
    monkeypatch.setattr(engine, "run_loop", scripted([whole_game()[:3]], seen))
    first = play(None, seen)
    # The first game was cut off; carry on from its record.
    seen.clear()
    monkeypatch.setattr(engine, "run_loop", scripted([whole_game()[3:]], seen))
    again = play(None, seen, record=first)
    assert again["status"] == "done"
    assert "已定的角色" in seen[0]["user"] and "接着交第 2 轮：parent = a" in seen[0]["user"]
    assert again["question"] == "取消订单会怎样"
    assert sorted(again["cards"]) == ["a", "b", "c", "d", "e", "f"]
    # The record handed in is not changed.
    assert sorted(first["cards"]) == ["a", "b"]


def test_a_finished_record_is_not_played_again(monkeypatch, sandbox):
    seen = []
    monkeypatch.setattr(engine, "run_loop", scripted([whole_game()], seen))
    done = play(None, seen)
    seen.clear()
    monkeypatch.setattr(engine, "run_loop", scripted([[]], seen))
    again = play(None, seen, record=done)
    assert again["status"] == "done" and seen == []


def test_grow_plays_one_round_on_from_the_card_asked_for(monkeypatch, sandbox):
    seen = []
    monkeypatch.setattr(engine, "run_loop", scripted([whole_game()], seen))
    done = play(None, seen)
    seen.clear()
    # d is in round 2 but off the likeliest path; the person asks for a round from it.
    grown_round = round_args(3, "d", "2027-01-01", "2027-01-15", [new_card("g", 0.7), new_card("h", 0.3)])
    monkeypatch.setattr(engine, "run_loop", scripted([[("submit_round", grown_round)]], seen))
    grown = play(None, seen, record=done, grow="d")
    assert grown["status"] == "done"
    assert "接着交第 3 轮：parent = d" in seen[0]["user"]
    assert {"g", "h"} <= set(grown["cards"]) and grown["cards"]["g"]["parent"] == "d"
    assert "next" not in grown


def test_grow_from_a_card_in_the_last_round_is_refused(monkeypatch, sandbox):
    seen = []
    monkeypatch.setattr(engine, "run_loop", scripted([whole_game()], seen))
    done = play(None, seen)
    seen.clear()
    with pytest.raises(StageFailed, match="最后一轮"):
        play(None, seen, record=done, grow="e")
    with pytest.raises(StageFailed, match="最后一轮"):
        play(None, seen, record=done, grow="nope")
    assert seen == []


OBJECTS = {
    "name": "objects", "label": "变更的产品", "type": "objects", "object_type": "product", "key": "code",
    "default": ["382-000001"],
}


def test_the_objects_are_a_line_of_their_own_and_the_scenario_names_each_object_by_name():
    model = {
        **MODEL,
        "params": [{**MODEL["params"][0], "unit": "%"}, *MODEL["params"][1:], OBJECTS],
    }
    values = {"ratio": 50, "use_stock": True, "keep": {"791-000001": "保留不减"}, "objects": ["A", "B", "C"]}
    text = engine.model_text(rules.setup_of(model, values, BASE["result"], DATA), KN)
    params = text.split("参数：\n")[1].split("\n\n")[0].splitlines()
    # The objects are no setting a side may change: not listed with the settings, nor in the scenario.
    assert not any(line.startswith("- objects") for line in params)
    assert params[-1] == "- 变更对象：变更的产品 共 3 个（本次推演固定）"
    setting = text.split("出发的方案：\n")[1].split("\n\n")[0]
    assert setting == "- 取消比例：50 %\n- 先用库存：是\n- 保留不减：406电机（791-000001）：保留不减"


def test_the_models_reads_and_the_ais_go_with_the_objects_the_game_is_played_for(monkeypatch, sandbox):
    sent = []

    async def cypher(caller, kn_id, query, parameters=None):
        sent.append(parameters)
        return [{"supplier": "SUP-QX"}], False

    monkeypatch.setattr(engine, "cypher", cypher)

    async def fake(*, tools, done, hooks=None, **kwargs):
        await {t.name: t for t in tools}["read_data"].run({"query": "MATCH (p) WHERE p.code IN $objects RETURN p", "purpose": "看"})
        return LoopResult()

    monkeypatch.setattr(engine, "run_loop", fake)
    stage = make_stage()
    stage.parameters = {"objects": ["382-000001"]}
    play(None, [], stage=stage)
    # Unfinished, the loop is started again and reads each time: every read goes with the objects.
    assert sent == [{"objects": ["382-000001"]}] * (engine.RESTARTS_MAX + 1)


def test_fees_and_limits_are_told_back_to_the_model(monkeypatch, sandbox):
    seen, answers = [], []
    roles = {**ROLES, "limits": [{"label": "取消费上限", "of": "fee", "max": 20}]}
    paid = {**new_card("a", 0.6), "fees": [{"role": "jj", "rate": 25, "label": "取消费"}]}

    async def fake(*, tools, done, hooks=None, **kwargs):
        by_name = {t.name: t for t in tools}
        answers.append(await by_name["set_roles"].run(roles))
        answers.append(
            await by_name["submit_round"].run(round_args(1, "root", "2026-12-02", "2026-12-14", [paid, new_card("b", 0.4)]))
        )
        return LoopResult()

    monkeypatch.setattr(engine, "run_loop", fake)
    record = play(None, seen)
    assert "各方的数（fees 的费率按它算）：jj 50,000 元（第 s5 步 1 个对象）" in answers[0]
    line = next(l for l in answers[1].splitlines() if l.startswith("- a"))
    assert "另付 取消费 12,500（jj 25% × 50,000），共 12,500，扣掉后 46,740" in line
    assert "没守住：取消费上限（费率到了 25%）" in line
    assert record["cards"]["a"]["fees"] == [{"role": "jj", "rate": 25, "label": "取消费"}]
