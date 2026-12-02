"""The check a what-if model passes before it is kept, with a scripted sandbox."""

import asyncio

from app.core.whatif.check import check_problems
from app.core.whatif.compute import SandboxError


def run_of(value, s2=None):
    s2 = value if s2 is None else s2
    return {
        "output": "",
        "result": {
            "headline": {"label": "可减金额", "value": value, "unit": "元"},
            "figures": [],
            "factors": {"label": "可减金额", "rows": []},
            "steps": {
                "s1": {"value": 100, "unit": "台"},
                "s2": {
                    "value": s2,
                    "unit": "元",
                    "items": [
                        {"name": "电阻", "value": 1},
                        {"name": "406电机", "key": "791-000001", "value": 50_000},
                        {"name": "定位模块", "key": "972-000859", "value": 9_240},
                    ],
                },
            },
        },
    }


def step(sid, label, **more):
    return {"id": sid, "label": label, "does": "", "types": [], "relations": [], "after": [], **more}


PATH = {"steps": [step("s1", "取消数量"), step("s2", "可减金额")]}

PARAMS = [
    {"name": "share", "label": "取消比例", "type": "number", "default": 1, "at": "s1"},
    {"name": "use_stock", "label": "先用库存抵减", "type": "boolean", "default": False, "at": "s2"},
    {"name": "deep", "label": "展开到全部层级", "type": "boolean", "default": True, "at": "s2"},
    {
        "name": "keep",
        "label": "哪些物料保留不减",
        "type": "per_object",
        "default": {},
        "options": ["不改", "保留不减", "减一半"],
        "at": "s2",
    },
]


def check(params, path, base, run):
    return asyncio.run(check_problems(params, path, base, run))


def test_names_the_ways_that_change_nothing_and_leaves_those_that_move_a_figure():
    calls = []

    async def run(values):
        calls.append(values)
        # Keeping stock moves only a step's figure; keeping the motor moves the headline;
        # going one level and halving the motor are left out of the script.
        if values["use_stock"] is True:
            return run_of(86_000, 18_000)
        if values["keep"].get("791-000001") == "保留不减":
            return run_of(36_000)
        return run_of(86_000)

    problems = check(PARAMS, PATH, run_of(86_000), run)
    assert problems == [
        "开关「展开到全部层级」停用后，结论与各步骤数值均未变化：请在脚本中实现该参数的含义，或删除该参数。",
        "「哪些物料保留不减」将 406电机 设为「减一半」后，结论与各步骤数值均未变化：请在脚本中实现该参数的含义，或删除该参数。",
    ]
    assert len(calls) == 4


def test_every_value_goes_into_each_try_and_the_object_is_the_first_listed_with_a_code():
    calls = []

    async def run(values):
        calls.append(values)
        return run_of(86_000)

    check(PARAMS, PATH, run_of(86_000), run)
    assert {"share": 1, "use_stock": False, "deep": True, "keep": {"791-000001": "减一半"}} in calls


def test_a_way_that_fails_to_run_is_said_with_the_end_of_the_error():
    async def run(values):
        raise SandboxError("Traceback\n  line 3\nKeyError: '791-000001'", "script")

    problems = check([PARAMS[3]], PATH, run_of(86_000), run)
    assert len(problems) == 2
    assert "运行出错" in problems[0]
    assert "KeyError" in problems[0]


def test_a_model_without_switches_or_per_object_parameters_has_nothing_to_try():
    async def run(values):
        raise AssertionError("not called")

    assert check([PARAMS[0]], PATH, run_of(86_000), run) == []


def test_a_per_object_parameter_with_no_listed_object_with_a_code_is_not_tried():
    base = run_of(86_000)
    base["result"]["steps"]["s2"]["items"] = [{"name": "电阻", "value": 1}]

    async def run(values):
        raise AssertionError("not called")

    assert check([PARAMS[3]], PATH, base, run) == []


ZERO_PATH = {"steps": [step("s1", "受波及环节"), step("s2", "受波及公司"), step("s3", "下游再传导", optional=True)]}
ZERO_PARAMS = [
    {"name": "only_cost", "label": "只算价格成本类影响", "type": "boolean", "default": True, "at": "s1"},
    {"name": "include_down", "label": "算上下游再传导", "type": "boolean", "default": False, "at": "s3"},
]


def zero_run(companies, headline=6):
    return {
        "output": "",
        "result": {
            "headline": {"label": "受波及环节", "value": headline, "unit": "个"},
            "figures": [],
            "factors": {"label": "受波及环节", "rows": []},
            "steps": {
                "s1": {"value": 6, "unit": "个"},
                "s2": {"value": companies, "unit": "家"},
                "s3": {"value": 0, "unit": "家"},
            },
        },
    }


def test_a_step_the_defaults_sift_everything_out_of_names_the_step_and_the_way_that_gives_it_a_figure():
    async def run(values):
        return zero_run(7) if values["only_cost"] is False else zero_run(0, headline=9)

    problems = check(ZERO_PARAMS, ZERO_PATH, zero_run(0), run)
    assert len(problems) == 1
    assert problems[0].startswith("步骤 s2「受波及公司」按默认取值的计算结果为 0，而开关「只算价格成本类影响」停用后为 7家：")
    assert "默认取值已将该步骤的数据全部筛除" in problems[0]


def test_a_step_that_is_zero_however_it_is_set_and_a_way_of_counting_off_as_set_are_left_alone():
    # Turning on the optional step gives it and the companies a figure: that is not the defaults' fault.
    async def run(values):
        if values["include_down"] is True:
            lit = zero_run(3)
            lit["result"]["steps"]["s3"] = {"value": 4}
            return lit
        return zero_run(0, headline=9)

    assert check(ZERO_PARAMS, ZERO_PATH, zero_run(0), run) == []


def test_an_optional_step_that_is_zero_is_never_reported():
    async def run(values):
        lit = zero_run(0, headline=9)
        lit["result"]["steps"]["s3"] = {"value": 5, "unit": "家"}
        return lit

    problems = check(ZERO_PARAMS[:1], ZERO_PATH, zero_run(0), run)
    assert not any("s3" in p for p in problems)
