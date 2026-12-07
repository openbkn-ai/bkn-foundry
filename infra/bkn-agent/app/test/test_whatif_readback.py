"""Reading a model's question for any objects back with other objects put in."""

import asyncio

import pytest

from app.commons.i18n import whatif as wi
from app.core import llm
from app.core.whatif import readback, spec
from app.core.whatif.loop import LoopStopped, Refused
from app.core.whatif.check import PLACES_TOLD
from app.core.whatif.readback import (
    Heard,
    Line,
    Misread,
    chosen_runs,
    examples,
    fixed_lines,
    miscounted,
    other_count,
    read_back,
    read_lines,
    result_lines,
    settle,
)

GOALS = {"name": "goals", "label": "少进球数", "type": "number", "default": 2}
MESSI = "如果{objects}少进{goals}个球，其所在球队是否还能夺冠"
SHOWN = [(1, "If production at P-100 stops for 7 days, how many orders will be late?")]


def test_examples_put_one_object_and_four_in_as_the_page_does():
    names = {"P-14758": "梅西", "P-1": "C 罗"}
    assert examples(MESSI, [GOALS], ["P-14758"], ["P-1", "P-2", "P-3", "P-4"], names) == [
        (1, "如果P-14758（梅西）少进2个球，其所在球队是否还能夺冠"),
        (4, "如果P-14758（梅西）、P-1（C 罗）、P-2 等 4 个少进2个球，其所在球队是否还能夺冠"),
    ]
    # Built for two and no others found: one object and the two.
    assert [count for count, _ in examples(MESSI, [GOALS], ["A", "B"], [], {})] == [1, 2]
    # Built for many: one and the first four of them.
    assert [count for count, _ in examples(MESSI, [GOALS], ["A", "B", "C", "D", "E"], [], {})] == [1, 4]
    # Built for one and no others found, every one reads as the question did: nothing to read.
    assert examples(MESSI, [GOALS], ["P-14758"], [], names) == []
    assert examples(MESSI, [GOALS], [], ["P-1"], names) == []
    # Read whole, as the card shows it on its own, the first is shown all the same.
    assert examples(MESSI, [GOALS], ["P-14758"], [], names, whole=True) == [(1, "如果P-14758（梅西）少进2个球，其所在球队是否还能夺冠")]
    assert examples(MESSI, [GOALS], [], ["P-1"], names, whole=True) == []


def answering(*answers, seen=None, refused=None):
    """A model that hands in `answers` to the reading's tool one after another until it is done,
    noting what it was run with (`seen`) and what it was told back (`refused`)."""

    async def run_loop(**kwargs):
        if seen is not None:
            seen.append({**kwargs, "thinking": llm.current_thinking_mode()})
        tool = kwargs["tools"][0]
        for args in answers:
            try:
                await tool.run(args)
            except Refused as error:
                if refused is not None:
                    refused.append(str(error))
                continue
            if kwargs["done"]():
                break

    return run_loop


def read(*verdicts, generic=None):
    """A reading handed in: for each sentence shown, its count, the words pointing to its objects,
    and whether it reads well (with what does not, when it does not)."""
    readings = [
        {"count": count, "pointing": pointing, "reads_well": well, **({"problem": problem} if problem else {})}
        for count, pointing, well, problem in verdicts
    ]
    return {"readings": readings, **({"generic": generic} if generic is not None else {})}


def test_read_back_takes_the_verdict_and_refuses_one_without_what_reads_wrong(monkeypatch):
    seen, refused = [], []
    fixed = " If production at {objects} stops for {days} days, how many orders will be late? "
    monkeypatch.setattr(
        readback,
        "run_loop",
        answering(
            read((1, "the two plants", False, "")),
            read((1, "the two plants", False, " 'the two plants' with one "), generic=fixed),
            seen=seen,
            refused=refused,
        ),
    )
    generic = "If production at the two plants {objects} stops for {days} days, how many orders will be late?"
    heard = asyncio.run(read_back("m1", "the question", generic, SHOWN))
    shown = "- 填入 1 个对象：If production at P-100 stops for 7 days, how many orders will be late?"
    assert heard == Heard(False, wi.text("build.readback.wrong", count=1, problem="'the two plants' with one"), fixed.strip(), shown)
    assert refused == [wi.text("build.readback.refused")]
    run = seen[0]
    assert (run["model_name"], run["max_steps"], run["max_output_tokens"]) == ("m1", 2, 4096)
    tool = run["tools"][0]
    assert tool.name == "read_back" and tool.parameters["required"] == ["readings"]
    # Beside the readings, the generic corrected.
    assert tool.parameters["properties"]["generic"] == {"type": "string", "description": wi.text("build.readback.generic")}
    # A sentence's count and the words pointing to its objects come before the verdict on them.
    item = tool.parameters["properties"]["readings"]["items"]
    assert list(item["properties"]) == ["count", "pointing", "reads_well", "problem"]
    assert item["required"] == ["count", "pointing", "reads_well"]
    assert run["system"] == wi.text("build.readback.system")
    assert generic in run["user"] and shown in run["user"] and "{objects}" in run["user"]
    # Read well, a correction handed in all the same is no correction.
    monkeypatch.setattr(readback, "run_loop", answering(read((1, "", True, ""), generic=fixed)))
    assert asyncio.run(read_back("m1", "q", generic, SHOWN)) == Heard(True, "", None, shown)
    # Read wrong with none, there is only what reads wrong.
    monkeypatch.setattr(readback, "run_loop", answering(read((1, "", False, "x"), generic=" ")))
    assert asyncio.run(read_back("m1", "q", generic, SHOWN)).generic is None


# Built for one player, its question asks of 他们各自: with one object put in that reads wrong,
# however well it reads with four.
PLAYERS = [
    (1, "如果P-14758（Messi Lionel）少进2个球，他们各自所属的国家队是否还能夺冠"),
    (4, "如果P-14758（Messi Lionel）、P-35894（Mbappé Kylian）、P-29915（Griezmann Antoine） 等 4 个少进2个球，他们各自所属的国家队是否还能夺冠"),
]


def test_each_sentence_is_read_on_its_own_and_one_that_reads_wrong_makes_the_generic_read_wrong(monkeypatch):
    fixed = "如果{objects}少进2个球，其所属的国家队是否还能夺冠"
    seen = []
    monkeypatch.setattr(
        readback,
        "run_loop",
        answering(read((1, "他们各自", False, "只填入 1 个对象，「他们各自」指多个"), (4, "他们各自", True, ""), generic=fixed), seen=seen),
    )
    heard = asyncio.run(read_back("m1", "如果梅西少进2个球，阿根廷是否还能夺冠", "如果{objects}少进2个球，他们各自所属的国家队是否还能夺冠", PLAYERS))
    assert heard.reads_well is False and heard.generic == fixed
    assert heard.problem == "填入 1 个对象时：只填入 1 个对象，「他们各自」指多个"
    # Told to read each on its own, leaving the objects the page put in to the page.
    assert "逐句单独通读" in seen[0]["user"] and "「等 N 个」）由页面写出，不作判断" in seen[0]["user"]
    # Both wrong, both are said, each with its count.
    monkeypatch.setattr(readback, "run_loop", answering(read((1, "他们各自", False, "a"), (4, "他们各自", False, "b"))))
    assert asyncio.run(read_back("m1", "q", "g {objects}", PLAYERS)).problem == "填入 1 个对象时：a；填入 4 个对象时：b"


def test_a_reading_that_leaves_out_a_sentence_or_a_verdict_is_refused(monkeypatch):
    refused = []
    monkeypatch.setattr(
        readback,
        "run_loop",
        answering(
            {"reads_well": True},  # one verdict for all
            read((1, "他们各自", True, "")),  # a sentence left out
            read((1, "他们各自", "true", ""), (4, "他们各自", True, "")),  # no yes or no
            read((1, "他们各自", False, " "), (4, "他们各自", True, "")),  # wrong, saying no problem
            # The count is the reader's own: its verdict is taken for the sentence in its place.
            read((1, "他们各自", False, "a"), (3, "他们各自", True, "")),
            refused=refused,
        ),
    )
    heard = asyncio.run(read_back("m1", "q", "g {objects}", PLAYERS))
    assert refused == [wi.text("build.readback.refused")] * 4
    assert heard.problem == "填入 1 个对象时：a"


@pytest.mark.parametrize(
    "fails",
    [LoopStopped("silent"), RuntimeError("model factory 500"), None, "slow"],
    ids=["stopped", "failed", "no_answer", "too_slow"],
)
def test_read_back_gives_nothing_when_the_model_fails_stops_or_is_too_slow(monkeypatch, fails):
    async def run_loop(**kwargs):
        if fails == "slow":  # an answer that comes too late is not taken
            await asyncio.sleep(0.5)
            await kwargs["tools"][0].run(read((1, "", True, "")))
        elif fails is not None:
            raise fails

    monkeypatch.setattr(readback, "run_loop", run_loop)
    monkeypatch.setattr(readback, "READ_BACK_TIMEOUT_S", 0.01)
    assert asyncio.run(read_back("m1", "q", MESSI, SHOWN)) is None
    assert llm.current_thinking_mode() == ""


def test_read_back_is_cancelled_with_the_build(monkeypatch):
    async def run_loop(**_):
        raise asyncio.CancelledError

    monkeypatch.setattr(readback, "run_loop", run_loop)
    with pytest.raises(asyncio.CancelledError):
        asyncio.run(read_back("m1", "q", MESSI, SHOWN))


def test_read_back_runs_with_thinking_off(monkeypatch):
    seen = []
    monkeypatch.setattr(readback, "run_loop", answering(read((1, "", True, "")), seen=seen))

    async def main():
        token = llm.set_thinking_mode("enabled")
        try:
            heard = await read_back("m1", "q", MESSI, SHOWN)
            return heard, llm.current_thinking_mode()
        finally:
            llm.reset_thinking_mode(token)

    heard, after = asyncio.run(main())
    assert heard.reads_well and seen[0]["thinking"] == "disabled" and after == "enabled"


DAYS = {"name": "days", "label": "Days stopped", "type": "number", "default": 7}
PLANTS = "If production at the two plants P-100 and P-200 stops for 7 days, how many of the 40 orders will be late?"
TWO = "If production at the two plants {objects} stops for {days} days, how many of the 40 orders will be late?"


def checked(text):
    return spec.generic_problems(text, [DAYS], [PLANTS], spec.old_words(["P-100", "P-200"], []), values=True)


def heard_with(correction):
    return Heard(False, "'the two plants' does not fit one object", correction, "- With 1 put in: If production at the two plants P-100 stops")


def test_a_correction_is_taken_only_when_it_keeps_every_rule_and_the_value_placeholders():
    fixed = "If production at {objects} stops for {days} days, how many of the 40 orders will be late?"
    generic, back, told = settle(TWO, heard_with(fixed), checked, True, [DAYS])
    assert (generic, back) == (fixed, [])
    assert told == wi.text("build.readback.fixed", problem="'the two plants' does not fit one object", generic=fixed)
    # Read well, or not read at all, the generic is kept; with none, there is nothing to settle.
    for heard in (None, Heard(True)):
        assert settle(TWO, heard, checked, True, [DAYS]) == (TWO, [], None)
    assert settle(None, heard_with(fixed), checked, True, [DAYS]) == (None, [], None)
    for wrong in (
        # A value written out, as it is or in words, is no longer left open.
        "If production at {objects} stops for 7 days, how many of the 40 orders will be late?",
        "If production at {objects} stops for thirty days, how many of the 40 orders will be late?",
        "If production at {objects} stops for {days} days, or {days} days, how many of the 40 orders will be late?",
        # A number dropped or added.
        "If production at {objects} stops for {days} days, how many orders will be late?",
        "If production at {objects} stops for {days} days, how many of the 30 orders will be late?",
        # What a generic keeps: its objects left open, by {objects} once, and no other placeholder.
        "If production at {objects} or P-100 stops for {days} days, how many of the 40 orders will be late?",
        "If production at these plants stops for {days} days, how many of the 40 orders will be late?",
        "If production at {objects} stops for {dayz} days, how many of the 40 orders will be late?",
        TWO,
        None,
    ):
        generic, back, told = settle(TWO, heard_with(wrong), checked, True, [DAYS])
        assert generic is None and told is None, wrong
        assert back == [wi.text("build.readback.told", problem="'the two plants' does not fit one object", examples="- With 1 put in: If production at the two plants P-100 stops")]
        assert back[0].said == wi.text("spec.texts.generic_said")
    # Not asked for a generic, what reads wrong does not go back; none is kept all the same.
    assert settle(TWO, heard_with(None), checked, False, [DAYS]) == (None, [], None)
    # A number the question writes, not a setting: the correction keeps it as it is, not in words.
    question = "If production at these two plants P-100 and P-200 stops for 30 days, how many orders will be late?"
    generic = "If production at these two plants {objects} stops for 30 days, how many orders will be late?"

    def check(text):
        return spec.generic_problems(text, [], [question], spec.old_words(["P-100", "P-200"], []))

    fixed = "If production at {objects} stops for 30 days, how many orders will be late?"
    assert settle(generic, heard_with(fixed), check, True, [])[0] == fixed
    assert settle(generic, heard_with(fixed.replace("30", "thirty")), check, True, [])[0] is None


@pytest.mark.parametrize(
    "question, generic, fixed, dropped",
    [
        (
            "如果623-000034、623-000035这2个产品停产30天，40 小时内要交付的订单会延误多少？",
            "如果{objects}这2个产品停产{days}天，40 小时内要交付的订单会延误多少？",
            "如果{objects}停产{days}天，40 小时内要交付的订单会延误多少？",
            "如果{objects}这2个产品停产{days}天，订单会延误多少？",
        ),
        (
            "If production at these 2 plants P-100 and P-200 stops for 30 days, how many orders due in 40 hours will be late?",
            "If production at these 2 plants {objects} stops for {days} days, how many orders due in 40 hours will be late?",
            "If production at {objects} stops for {days} days, how many orders due in 40 hours will be late?",
            "If production at these 2 plants {objects} stops for {days} days, how many orders will be late?",
        ),
    ],
)
def test_a_correction_may_drop_a_count_of_the_objects_written_in_digits_and_no_other_number(question, generic, fixed, dropped):
    days = {**DAYS, "default": 30}

    def check(text):
        codes = ["623-000034", "623-000035", "P-100", "P-200"]
        return spec.generic_problems(text, [days], [question], spec.old_words(codes, []), values=True)

    heard = Heard(False, "the count does not fit one object", fixed, "")
    # Built for 2, the 2 that counts them is part of what names them.
    assert settle(generic, heard, check, True, [days], [2]) == (
        fixed,
        [],
        wi.text("build.readback.fixed", problem="the count does not fit one object", generic=fixed),
    )
    # Built for 3 (or not said), it is a number of the question, and so is the 40 of the hours.
    assert settle(generic, heard, check, True, [days], [3])[0] is None
    assert settle(generic, heard, check, True, [days])[0] is None
    assert settle(generic, Heard(False, "the count does not fit one object", dropped, ""), check, True, [days], [2])[0] is None
    # A number changed is no count dropped.
    changed = fixed.replace("40", "2")
    assert settle(generic, Heard(False, "the count does not fit one object", changed, ""), check, True, [days], [2])[0] is None



# ---- reading a model's lines back for another count ---------------------------------------------
#
# Supply chain #2 (2 products) kept "得到两个产品各自减少的成品需求" in its path, and manufacturing #2's
# script wrote "这两台设备计划机台上共 34 道制造工序" whatever machines it ran for: the page showed them
# for 1 product and for 3 machines. What the page shows as it is, and what the script wrote when
# tried for others, are read for a count they were not written for.

DEMAND = {"id": "s1", "label": "减少的成品需求", "does": "按产品汇总，得到两个产品各自减少的成品需求"}
DEMAND_PATH = {"steps": [DEMAND]}
PRODUCTS = {"name": "objects", "label": "变更的产品", "type": "objects", "default": ["382-000005", "526-000001"]}
CANCEL = {"name": "share", "label": "取消比例", "type": "number", "default": 50, "hint": "两个产品统一按此比例取消"}


def test_lines_are_read_for_a_count_none_of_them_was_written_for():
    assert [other_count(counts) for counts in ([2], [1], [1, 4], [4, 2])] == [1, 4, 2, 1]
    # Shown as they are: each step's label and what it does, each parameter's label and hint, each
    # definition; each text once, read for a count the objects built for are not.
    assert fixed_lines(DEMAND_PATH, [PRODUCTS, CANCEL], ["只算未交付部分", "减少的成品需求"], [2]) == [
        Line("fixed", 1, "第 01 步的名称", "减少的成品需求"),
        Line("fixed", 1, "第 01 步「减少的成品需求」的做法", "按产品汇总，得到两个产品各自减少的成品需求"),
        Line("fixed", 1, "参数 objects 的 label", "变更的产品"),
        Line("fixed", 1, "参数 share 的 label", "取消比例"),
        Line("fixed", 1, "参数 share 的 hint", "两个产品统一按此比例取消"),
        Line("fixed", 1, "第 1 条口径", "只算未交付部分"),
    ]
    # Written by the script: what may speak of all of them, not what lists each item or factor.
    result = {
        "summary": "这两台设备上共 34 道工序",
        "headline": {"label": "延期工单", "value": 3},
        "figures": [{"label": "这两台设备的停机损失", "value": 1}],
        "factors": {"label": "延期工单", "rows": [{"name": "该设备的工单 W-1", "value": 1}]},
        "steps": {
            "s1": {
                "value": 34,
                "note": "这两台设备计划机台上共 34 道制造工序",
                "calc": "34 道 × 5 天",
                "items": [{"name": "该设备 A", "note": "这台设备停机"}, {"name": "B", "calc": "1 + 1"}],
            }
        },
    }
    path = {"steps": [{"id": "s1", "label": "停机设备的工序"}]}
    assert result_lines(result, 3, path) == [
        Line("result", 3, "结论说明", "这两台设备上共 34 道工序"),
        Line("result", 3, "结论名称", "延期工单"),
        Line("result", 3, "指标名称", "这两台设备的停机损失"),
        Line("result", 3, "第 01 步「停机设备的工序」的说明", "这两台设备计划机台上共 34 道制造工序"),
        Line("result", 3, "第 01 步「停机设备的工序」的算式", "34 道 × 5 天"),
    ]
    # The run read: one for a count the objects built for (and those built on) are not, the others'
    # first; else, with two such counts, one for each.
    others, none = (["M-3", "M-4", "M-5"], {"r": 3}), (["__no_object__"], {"r": 1})
    assert chosen_runs([others, none], [2]) == {3: others}
    assert chosen_runs([others, none], [3]) == {1: none}
    assert chosen_runs([others, none], [3, 1]) == {3: others, 1: none}
    assert chosen_runs([(["M-3"], {"r": 2}), none], [1]) == {}


LINES = [
    Line("fixed", 1, "第 01 步的名称", "减少的成品需求"),
    Line("result", 3, "第 01 步「取消订单」的说明", "这两个产品共有 5 张订单"),
]


def test_read_lines_says_each_line_with_what_reads_wrong_and_refuses_one_left_out_or_out_of_order(monkeypatch):
    seen, refused = [], []
    monkeypatch.setattr(
        readback,
        "run_loop",
        answering(
            read((1, "", True, "")),  # a line left out
            read((3, "这两个产品", False, "a"), (1, "", True, "")),  # out of order: the counts are not the lines'
            read((1, "", True, ""), (3, "两者 | 这两个产品", False, " 按 3 个对象读写着「这两个产品」 ")),
            seen=seen,
            refused=refused,
        ),
    )
    verdicts = asyncio.run(read_lines("m1", "如果这两个产品的订单取消一半？", "变更的产品", LINES))
    assert verdicts == (None, Misread("这两个产品", "按 3 个对象读写着「这两个产品」"))
    assert refused == [wi.text("build.readback.lines_refused")] * 2
    run = seen[0]
    assert run["system"] == wi.text("build.readback.lines_system") and run["thinking"] == "disabled"
    assert (run["max_steps"], run["max_output_tokens"]) == (readback.READ_BACK_STEPS, readback.READ_BACK_OUTPUT)
    user = run["user"]
    assert "变更对象：变更的产品，个数不定" in user
    assert "1. 按 1 个对象读，第 01 步的名称：减少的成品需求" in user
    assert "2. 按 3 个对象读，第 01 步「取消订单」的说明：这两个产品共有 5 张订单" in user
    assert "其中表示这批对象个数的数字也要判断" in user and "其中的数字由脚本按数据算出，不作判断" in user
    tool = run["tools"][0]
    assert tool.parameters["required"] == ["readings"] and "generic" not in tool.parameters["properties"]
    item = tool.parameters["properties"]["readings"]["items"]
    assert [item["properties"][name]["description"] for name in ("count", "pointing", "reads_well", "problem")] == [
        wi.text(f"build.readback.lines_{name}") for name in ("count", "pointing", "reads_well", "problem")
    ]
    # A verdict whose words are not in its line is another line's: it is dropped.
    monkeypatch.setattr(readback, "run_loop", answering(read((1, "该球员", False, "x"), (3, "", False, "y"))))
    assert asyncio.run(read_lines("m1", "q", "l", LINES)) == (None, None)


@pytest.mark.parametrize(
    "fails",
    [LoopStopped("silent"), RuntimeError("model factory 500"), None, "slow"],
    ids=["stopped", "failed", "no_answer", "too_slow"],
)
def test_read_lines_gives_nothing_when_the_model_fails_stops_or_is_too_slow(monkeypatch, fails):
    async def run_loop(**kwargs):
        if fails == "slow":
            await asyncio.sleep(0.5)
            await kwargs["tools"][0].run(read((1, "", True, ""), (3, "", True, "")))
        elif fails is not None:
            raise fails

    monkeypatch.setattr(readback, "run_loop", run_loop)
    monkeypatch.setattr(readback, "READ_BACK_TIMEOUT_S", 0.01)
    assert asyncio.run(read_lines("m1", "q", "l", LINES)) is None
    assert llm.current_thinking_mode() == ""


def test_miscounted_tells_the_words_shown_as_they_are_and_each_runs_apart_with_where():
    lines = [
        Line("fixed", 1, "第 01 步「减少的成品需求」的做法", "按产品汇总，得到两个产品各自减少的成品需求"),
        Line("fixed", 1, "第 01 步的名称", "减少的成品需求"),
        Line("result", 3, "第 01 步「停机设备」的说明", "这两台设备计划机台上共 43 道制造工序"),
        Line("result", 1, "结论说明", "这两台设备上没有计划工序"),
    ]
    verdicts = (
        Misread("两个产品", "按 1 个对象读写着「两个产品」"),
        None,
        Misread("这两台设备", "按 3 个对象读写着「这两台设备」"),
        Misread("这两台设备", "按 1 个对象读写着「这两台设备」"),
    )
    texts, covered = miscounted(lines, verdicts, {3: "M-3、M-4、M-5", 1: "__no_object__"})
    assert texts == [
        wi.text(
            "build.readback.fixed_told",
            count=1,
            places="- 第 01 步「减少的成品需求」的做法：「按产品汇总，得到两个产品各自减少的成品需求」（按 1 个对象读写着「两个产品」）",
        ),
        wi.text(
            "build.readback.result_told",
            codes="M-3、M-4、M-5",
            count=3,
            places="- 第 01 步「停机设备」的说明：「这两台设备计划机台上共 43 道制造工序」（按 3 个对象读写着「这两台设备」）",
        ),
        wi.text(
            "build.readback.result_told",
            codes="__no_object__",
            count=1,
            places="- 结论说明：「这两台设备上没有计划工序」（按 1 个对象读写着「这两台设备」）",
        ),
    ]
    assert covered == [lines[0], lines[2], lines[3]]
    # Places told are as many as other checks tell, and only those are covered: the rest are read
    # again, and told, the next round.
    many = [Line("fixed", 4, f"第 {i} 条口径", f"该球员第 {i} 条") for i in range(1, 8)]
    texts, covered = miscounted(many, tuple(Misread("该球员", "x") for _ in many), {})
    assert texts[0].count("\n- 第 ") == PLACES_TOLD and covered == many[:PLACES_TOLD]
    runs = [Line("result", 3, f"第 {i} 步的说明", f"这两台设备第 {i} 道") for i in range(1, 8)]
    texts, covered = miscounted([*many, *runs], tuple(Misread("这两台设备" if "设备" in line.text else "该球员", "x") for line in [*many, *runs]), {3: "M-3"})
    assert covered == [*many[:PLACES_TOLD], *runs[:PLACES_TOLD]]


# ---- the generic read on its own, as the card shows it ----------------------------------------

GAS = [
    (1, "沿用原推演，对cmd_gas（天然气）做同样的推演"),
    (4, "沿用原推演，对cmd_gas（天然气）、cmd_a、cmd_b 等 4 个做同样的推演"),
]
GAS_GENERIC = "沿用原推演，对{objects}做同样的推演"
ALONE_WHY = "要看原推演才知道变更什么、问什么"


def with_alone(alone):
    return {**read((1, "", True, ""), (4, "", True, "")), **({"alone": alone} if alone is not None else {})}


def test_a_generic_built_on_another_in_other_words_is_also_read_on_its_own_as_the_card_shows_it(monkeypatch):
    seen, refused = [], []
    monkeypatch.setattr(readback, "READ_BACK_STEPS", 4)
    monkeypatch.setattr(
        readback,
        "run_loop",
        answering(
            with_alone(None),
            with_alone({"stands_alone": False, "problem": " "}),
            with_alone({"stands_alone": "no"}),
            with_alone({"refers": "沿用原推演、做同样的推演", "stands_alone": False, "problem": f" {ALONE_WHY} "}),
            seen=seen,
            refused=refused,
        ),
    )
    heard = asyncio.run(read_back("m1", "q", GAS_GENERIC, GAS, again=True))
    assert refused == [wi.text("build.readback.alone_refused")] * 3
    assert heard.reads_well is True and heard.alone == ALONE_WHY and heard.generic is None
    tool = seen[0]["tools"][0]
    assert tool.parameters["required"] == ["readings", "alone"]
    assert list(tool.parameters["properties"]) == ["readings", "alone", "generic"]
    alone = tool.parameters["properties"]["alone"]
    assert list(alone["properties"]) == ["refers", "stands_alone", "problem"] and alone["required"] == ["refers", "stands_alone"]
    assert seen[0]["user"].endswith(wi.text("build.readback.alone"))
    # One that stands alone leaves nothing said.
    monkeypatch.setattr(readback, "run_loop", answering(with_alone({"refers": "", "stands_alone": True, "problem": "x"})))
    assert asyncio.run(read_back("m1", "q", GAS_GENERIC, GAS, again=True)).alone == ""
    # Not read that way, none is asked, and one handed in is ignored.
    seen.clear()
    monkeypatch.setattr(readback, "run_loop", answering(with_alone({"stands_alone": False, "problem": "x"}), seen=seen))
    heard = asyncio.run(read_back("m1", "q", GAS_GENERIC, GAS))
    assert heard == Heard(True, "", None, heard.shown) and heard.alone == ""
    assert "alone" not in seen[0]["tools"][0].parameters["properties"]
    assert wi.text("build.readback.alone") not in seen[0]["user"]


def test_a_generic_that_is_no_question_on_its_own_goes_back_written_anew_never_corrected():
    shown = "- 填入 1 个对象：沿用原推演，对cmd_gas做同样的推演"
    heard = Heard(True, "", None, shown, ALONE_WHY)
    told = wi.text("build.readback.alone_told", problem=ALONE_WHY, examples=shown)
    generic, back, fixed = settle(GAS_GENERIC, heard, checked, True, [])
    assert (generic, back, fixed) == (None, [told], None) and back[0].said == wi.text("spec.texts.generic_said")
    # Wrong for a count as well, with a correction that would hold: it is not taken, only this is said.
    both = Heard(False, "填入 1 个对象时读不通", "对{objects}做同样的推演", shown, ALONE_WHY)
    assert settle(GAS_GENERIC, both, checked, True, []) == (None, [told], None)
    # Not asked for a generic, nothing goes back; it is none all the same.
    assert settle(GAS_GENERIC, heard, checked, False, []) == (None, [], None)
