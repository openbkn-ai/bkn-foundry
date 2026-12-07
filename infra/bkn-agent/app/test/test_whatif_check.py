"""The check a what-if model passes before it is kept, with a scripted sandbox."""

import asyncio

import pytest

from app.commons.i18n import whatif as wi
from app.core.whatif import spec
from app.core.whatif import check as checking
from app.core.whatif.check import (
    check_problems,
    missing_objects,
    objects_rows,
    other_objects,
    picked_problems,
    swap_problems,
    tied_problem,
    tied_values,
    unmatched_codes,
)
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


def check(params, path, base, run, told=()):
    return asyncio.run(check_problems(params, path, base, run, told))


SWITCH_INERT = (
    "开关「展开到全部层级」停用后，结论与各步骤数值均未变化。请核对脚本是否实现了该开关的含义，未实现则补上。"
    "若已实现而数据本身没有差别可供区分（如各条记录在该项上的取值全部相同），保持开关不变，"
    "并在该步骤的 note 中用业务用语写明启用后为何没有变化（如“全部来源的可信度相同，启用后结果不变”），此项不会再次提示。"
)


def test_a_switch_that_changes_nothing_is_said_once_and_a_way_on_an_object_every_time():
    async def run(values):
        return run_of(36_000) if values["use_stock"] is True else run_of(86_000)

    # The data may give a switch nothing to tell apart; a way left out of the script is a fault each time.
    problems = check(PARAMS, PATH, run_of(86_000), run, told={SWITCH_INERT})
    assert len(problems) == 2 and all("哪些物料保留不减" in problem for problem in problems)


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
        SWITCH_INERT,
        "「哪些物料保留不减」将 406电机 设为「减一半」后，结论与各步骤数值均未变化：请在脚本中实现该参数的含义，或删除该参数。",
    ]
    # Halving changes nothing on the motor, so it is tried on the next object listed as well.
    assert len(calls) == 5
    assert calls[-1]["keep"] == {"972-000859": "减一半"}


def test_a_way_that_changes_nothing_on_the_first_object_but_does_on_the_next_is_not_said():
    # The first object is one the data gives no difference for (a product with nothing scheduled,
    # for "only what is not scheduled"), or one another parameter changes already: on the next
    # object listed, the way moves the headline.
    async def run(values):
        return run_of(36_000) if values["keep"].get("972-000859") == "减一半" else run_of(86_000)

    problems = check([PARAMS[3]], PATH, run_of(86_000), run)
    assert problems == [
        "「哪些物料保留不减」将 406电机 设为「保留不减」后，结论与各步骤数值均未变化：请在脚本中实现该参数的含义，或删除该参数。"
    ]


def test_the_next_objects_are_tried_only_for_a_way_that_changes_nothing_and_at_most_so_many():
    calls = []
    items = [{"name": f"物料{i}", "key": f"M-{i}", "value": 10 - i} for i in range(6)]
    base = run_of(86_000)
    base["result"]["steps"]["s2"]["items"] = items

    async def run(values):
        calls.append(values["keep"])
        return run_of(36_000) if values["keep"].get("M-0") == "保留不减" else base

    problems = check([PARAMS[3]], PATH, base, run)
    assert len(problems) == 1 and "减一半" in problems[0]
    # Keeping the first moves a figure: tried once. Halving moves nothing: on the first three.
    assert calls == [
        {"M-0": "保留不减"},
        {"M-0": "减一半"},
        {"M-1": "减一半"},
        {"M-2": "减一半"},
    ]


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


# A switch whose filter, turned, leaves steps with nothing: the case of a source filter that named
# a prefix the data's sources did not have.
SIFT_PATH = {
    "steps": [
        step("s1", "涨幅"),
        step("s2", "一跳受冲击环节"),
        step("s3", "按来源过筛", optional=True),
        step("s4", "冲击最大的环节"),
    ]
}
SIFT_PARAMS = [
    {"name": "inst_only", "label": "只保留机构来源", "type": "boolean", "default": False, "at": "s3"},
    {"name": "keep", "label": "哪些环节不计", "type": "per_object", "default": {}, "options": ["计入", "不计"], "at": "s2"},
]


def sift_run(segments, claims, top):
    return {
        "output": "",
        "result": {
            "headline": {"label": "冲击最大的环节", "value": top, "unit": "%"},
            "figures": [],
            "factors": {"label": "冲击", "rows": []},
            "steps": {
                "s1": {"value": 70, "unit": "%"},
                "s2": {"value": segments, "unit": "个", "items": [{"name": "火电", "key": "seg_power", "value": 280}]},
                "s3": {"value": claims, "unit": "条"},
                "s4": {"value": top, "unit": "%"},
            },
        },
    }


def test_a_switch_that_leaves_steps_with_nothing_names_them_and_asks_to_check_the_filter_against_the_data():
    async def run(values):
        if values["inst_only"] is True:
            return sift_run(0, 0, 0)
        # Not counting the top segment leaves nothing either: that is what it asks for.
        return sift_run(0, 12, 0)

    problems = check(SIFT_PARAMS, SIFT_PATH, sift_run(3, 12, 280), run)
    assert problems == [
        "开关「只保留机构来源」启用后，步骤 s2「一跳受冲击环节」由 3个 变为 0，步骤 s4「冲击最大的环节」由 280% 变为 0："
        "该开关的筛选条件把这些步骤的数据全部筛除了。请核对脚本中的筛选条件与读取到的数据是否一致：按查询结果中实际出现的取值筛选"
        "（所需字段在查询中一并返回），不要根据编号的格式或前缀推测类别。若核对后数据中确实没有符合条件的记录，保持不变即可，此项不会再次提示。"
    ]
    # The person reads only what is wrong, by the steps' numbers on the page.
    assert [problem.said for problem in problems] == [
        "开关「只保留机构来源」启用后，第 02 步「一跳受冲击环节」由 3个 变为 0，第 04 步「冲击最大的环节」由 280% 变为 0，"
        "该开关可能把这些步骤的数据全部筛除了"
    ]


def yes_no_run(changed, lost):
    return {
        "output": "",
        "result": {
            "headline": {"label": "阿根廷无法夺冠", "value": lost},
            "figures": [],
            "factors": {"label": "改写的场次", "rows": []},
            "steps": {"s1": {"value": 5, "unit": "粒"}, "s2": {"value": changed, "unit": "场"}, "s3": {"value": lost}},
        },
    }


def test_a_no_is_not_a_step_sifted_out_and_a_yes_or_no_is_said_as_one():
    path = {"steps": [step("s1", "梅西少进的球数"), step("s2", "被改写的场次"), step("s3", "阿根廷无法夺冠", kind="boolean")]}
    params = [{"name": "penalties", "label": "点球计入梅西的进球", "type": "boolean", "default": True, "at": "s1"}]

    async def run(values):
        return yes_no_run(1, True) if values["penalties"] else yes_no_run(0, False)

    # Turned off, the count of matches comes to 0 and the yes becomes a no: only the count is said.
    problems = check(params, path, yes_no_run(1, True), run)
    assert len(problems) == 1
    assert "第 02 步「被改写的场次」由 1场 变为 0" in problems[0].said
    assert "阿根廷无法夺冠" not in problems[0]

    async def flips(values):
        return yes_no_run(1, True) if values["penalties"] else yes_no_run(1, False)

    # Only the yes turning to no: the switch moves the conclusion, nothing is wrong.
    assert check(params, path, yes_no_run(1, True), flips) == []


def test_a_switch_the_ai_was_told_of_is_not_raised_again_and_one_that_leaves_a_figure_never_is():
    async def run(values):
        return sift_run(0, 0, 0) if values["inst_only"] is True else sift_run(3, 12, 140)

    first = check(SIFT_PARAMS[:1], SIFT_PATH, sift_run(3, 12, 280), run)
    assert len(first) == 1
    assert check(SIFT_PARAMS[:1], SIFT_PATH, sift_run(3, 12, 280), run, told=set(first)) == []

    async def narrower(values):
        return sift_run(1, 6, 140) if values["inst_only"] is True else sift_run(3, 12, 280)

    assert check(SIFT_PARAMS[:1], SIFT_PATH, sift_run(3, 12, 280), narrower) == []


def test_with_nothing_changed_the_conclusion_must_be_what_the_data_records_it_was():
    path = {"steps": [step("s1", "梅西少进的球数"), step("s2", "阿根廷仍能夺冠", kind="boolean")]}
    params = [{"name": "cut", "label": "梅西少进的球数", "type": "number", "default": 5, "at": "s1"}]
    actual = {"values": {"cut": 0}, "value": True, "source": "赛事记录中阿根廷为冠军"}
    seen = []

    def won(value):
        return {"output": "", "result": {"headline": {"label": "阿根廷仍能夺冠", "value": value}, "steps": {"s2": {"value": value}}}}

    async def every_match_won(values):
        # Decided as winning every match: the group-stage loss makes it no even with nothing changed.
        seen.append(values)
        return won(False)

    problems = asyncio.run(check_problems(params, path, won(False), every_match_won, actual=actual))
    assert {"cut": 0} in seen
    assert len(problems) == 1
    assert "结论为 否，与数据记录的实际结论 是（赛事记录中阿根廷为冠军）不一致" in problems[0]
    assert problems[0].said == "参数不变时结论为 否，与实际结果 是 不一致（赛事记录中阿根廷为冠军），判定口径可能有误"

    async def as_it_was(values):
        return won(values["cut"] == 0)

    assert asyncio.run(check_problems(params, path, won(False), as_it_was, actual=actual)) == []


def test_the_actual_conclusion_is_worked_out_for_the_objects_the_data_was_read_for():
    """What the AI sets for the objects as the actual settings is not taken: the data was read
    for the model's default, and the script must get the same objects."""
    params = [
        {"name": "share", "label": "取消比例", "type": "number", "default": 1, "at": "s1"},
        {"name": "objects", "label": "变更的产品", "type": "objects", "object_type": "product", "key": "code", "default": ["A", "B"]},
    ]
    seen = []

    async def run(values):
        seen.append(values)
        return run_of(59_100)

    actual = {"values": {"share": 0, "objects": ["X"]}, "value": 59_100, "source": "财务台账"}
    assert asyncio.run(check_problems(params, PATH, run_of(59_100), run, actual=actual)) == []
    assert {"share": 0, "objects": ["A", "B"]} in seen
    assert all(values["objects"] == ["A", "B"] for values in seen)


def test_a_recorded_figure_may_be_rounded_but_not_otherwise_different():
    params = [{"name": "share", "label": "取消比例", "type": "number", "default": 1, "at": "s1"}]

    async def run(values):
        return run_of(59_100)

    near = {"values": {"share": 0}, "value": 59_000, "source": "财务台账"}
    far = {"values": {"share": 0}, "value": 50_000, "source": "财务台账"}
    assert asyncio.run(check_problems(params, PATH, run_of(59_100), run, actual=near)) == []
    assert "实际结论 50,000 元" in asyncio.run(check_problems(params, PATH, run_of(59_100), run, actual=far))[0]


# ---- other objects of the type -----------------------------------------------------

OBJECTS = {"name": "objects", "label": "变更的产品", "type": "objects", "object_type": "product", "key": "code", "default": ["A1", "A2"]}
SWAP_PARAMS = [PARAMS[0], OBJECTS]
SWAP_QUERIES = {
    "price": "MATCH (m:part) RETURN m.code AS code, m.price AS price",
    "so": "MATCH (p:product)<-[:of]-(s:so) WHERE p.code IN $objects AND s.open = 1 RETURN p.code AS pc, s.qty AS q",
}
TURNED = "MATCH (p:product)<-[:of]-(s:so) WHERE NOT p.code IN $objects AND s.open = 1 RETURN p.code AS pc, s.qty AS q LIMIT 10000"
FALLBACK = "MATCH (n:`product`) WHERE NOT n.`code` IN $objects RETURN n.`code` AS k LIMIT 3"


# The code a model for objects is tried for as objects the data has nothing for.
NO_OBJECT = ["__no_object__"]


class Swap:
    """The Cypher and the sandbox a model is tried for other objects and for no objects with, and
    what they were asked. Each answers by the objects it is asked for: for no objects, a query
    that names $objects reads nothing (`none` says otherwise), and the script comes to `empty`."""

    def __init__(self, found=None, rows=None, result=None, none=None, empty=None):
        self.queries = []
        self.runs = []
        self.found = found if found is not None else {TURNED: [{"pc": "B1", "q": 1}, {"pc": "B1", "q": 2}, {"pc": "B2"}, {"pc": "B3"}, {"pc": "B4"}]}
        self.rows = rows or {}
        self.none = none or {}
        self.result = result if result is not None else run_of(1_200)
        self.empty = empty if empty is not None else run_of(0, 0)

    async def cypher(self, query, parameters):
        self.queries.append((query, parameters))
        if parameters["objects"] == NO_OBJECT and "$objects" in query:
            answer = self.none.get(query, [])
        else:
            answer = self.found.get(query) if query in self.found else self.rows.get(query, ([{"pc": "B1"}], False))
        if isinstance(answer, Exception):
            raise answer
        return (answer, False) if isinstance(answer, list) else answer

    async def run(self, data, values):
        self.runs.append((data, values))
        answer = self.empty if values["objects"] == NO_OBJECT else self.result
        if callable(answer):
            answer = answer(data, values)
        if isinstance(answer, Exception):
            raise answer
        return answer

    def read_for(self, objects):
        """The queries read for these objects."""
        return [query for query, parameters in self.queries if parameters == {"objects": objects}]

    def runs_for(self, objects):
        return [(data, values) for data, values in self.runs if values["objects"] == objects]

    def __call__(self, params=SWAP_PARAMS, queries=SWAP_QUERIES, old=(), **more):
        return asyncio.run(swap_problems(params, queries, self.cypher, self.run, old=old, **{"path": PATH, **more}))


def test_a_model_for_objects_is_read_and_run_for_the_first_others_its_own_query_turned_round_finds():
    swap = Swap()
    assert swap() == ([], [])
    # The first query that names $objects, its filter turned round, for the column its RETURN gives it as.
    assert swap.queries[0] == (TURNED, {"objects": ["A1", "A2"]})
    # Its queries read again for the first three others, and the script run on what they read for them.
    others = ["B1", "B2", "B3"]
    assert sorted(swap.read_for(others)) == sorted([
        "MATCH (m:part) RETURN m.code AS code, m.price AS price LIMIT 10000",
        SWAP_QUERIES["so"] + " LIMIT 10000",
    ])
    assert swap.runs_for(others) == [({"price": [{"pc": "B1"}], "so": [{"pc": "B1"}]}, {"share": 1, "objects": others})]


def test_a_query_naming_the_values_another_read_is_read_after_it_with_them_for_the_others_and_for_no_object():
    queries = {**SWAP_QUERIES, "stock": "MATCH (m:part) WHERE m.code IN $so__pc RETURN m.code AS mc"}
    swap = Swap()
    assert swap(queries=queries) == ([], [])
    others = ["B1", "B2", "B3"]
    # For the others, once so has read, with the codes so read; for no object, so reads none, so neither does it.
    chained = [(query, parameters) for query, parameters in swap.queries if "$so__pc" in query]
    assert chained == [(queries["stock"] + " LIMIT 10000", {"objects": others, "so__pc": ["B1"]})]
    assert swap.runs_for(others)[0][0]["stock"] == [{"pc": "B1"}]
    assert swap.runs_for(NO_OBJECT)[0][0]["stock"] == []


def test_others_are_found_in_the_object_type_when_the_models_query_finds_none_or_cannot_be_turned_round():
    found = Swap(found={TURNED: [], FALLBACK: [{"k": "C1"}, {"k": 7}, {"k": ""}]})
    assert found() == ([], [])
    assert [query for query, _ in found.queries[:2]] == [TURNED, FALLBACK]
    assert found.runs[0][1]["objects"] == ["C1"]
    # A query that names $objects otherwise than `<property> IN $objects` is not turned round.
    queries = {"so": "MATCH (s:so) WHERE NOT s.pc IN $objects RETURN s.pc AS pc"}
    other = Swap(found={FALLBACK: [{"k": "C1"}]})
    other(queries=queries)
    assert other.queries[0] == (FALLBACK, {"objects": ["A1", "A2"]})
    # A turned query that fails leaves the type to find them in.
    failing = Swap(found={TURNED: RuntimeError("NOT is not supported"), FALLBACK: [{"k": "C1"}]})
    failing()
    assert [query for query, _ in failing.queries[:2]] == [TURNED, FALLBACK]


def test_the_column_the_others_are_taken_from_is_the_one_its_return_gives_the_filtered_expression_as():
    # `cp.code` (a part of the product) ends with `p.code`: its column is not the one filtered on.
    bom = {"bom": "MATCH (p:product)-[:has]->(cp:product) WHERE p.code IN $objects RETURN cp.code AS child, p.code AS top"}
    turned = "MATCH (p:product)-[:has]->(cp:product) WHERE NOT p.code IN $objects RETURN cp.code AS child, p.code AS top LIMIT 10000"
    swap = Swap(found={turned: [{"child": "M-9", "top": "P2"}, {"child": "M-8", "top": "P3"}]})
    swap(queries=bom)
    assert swap.queries[0] == (turned, {"objects": ["A1", "A2"]})
    assert swap.runs[0][1]["objects"] == ["P2", "P3"]


def test_without_an_objects_parameter_nothing_is_tried():
    plain = Swap()
    assert plain(params=[PARAMS[0]]) == ([], [])
    assert plain.queries == [] and plain.runs == []


def test_the_empty_trial_runs_even_when_no_other_objects_are_found():
    none = Swap(found={TURNED: [{"pc": "A1"}], FALLBACK: []})
    assert none() == ([], [])
    # Both ways of finding others find none: only the trial for no objects reads and runs.
    assert [query for query, _ in none.queries[:2]] == [TURNED, FALLBACK]
    assert len(none.queries) == 4 and len(none.read_for(NO_OBJECT)) == 2
    assert none.runs == [({"price": [{"pc": "B1"}], "so": []}, {"share": 1, "objects": NO_OBJECT})]
    # Given no others to try, none are looked for; the trial for no objects runs all the same.
    given = Swap()
    assert given(others=[]) == ([], [])
    assert len(given.queries) == 2 and len(given.read_for(NO_OBJECT)) == 2 and len(given.runs_for(NO_OBJECT)) == 1
    # Others given are tried as they are, with none looked for.
    chosen = Swap()
    assert chosen(others=["C7"]) == ([], [])
    assert TURNED not in [query for query, _ in chosen.queries] and chosen.runs_for(["C7"])


def test_a_model_that_fails_for_other_objects_goes_back_with_why():
    script = Swap(result=SandboxError("Traceback\n  line 3\nKeyError: 'B1'", "script"))
    problems, notes = script()
    assert notes == [] and len(problems) == 1
    assert problems[0].startswith("将变更对象换为 B1、B2、B3 试算时运行出错：Traceback   line 3 KeyError: 'B1'。")
    assert 'params["objects"]' in problems[0]
    assert problems[0].said == "换为 B1、B2、B3 试算时模型运行出错"
    # A query that does not read for them is the same, said with its name.
    read = Swap(rows={SWAP_QUERIES["so"] + " LIMIT 10000": RuntimeError("unknown property pc")})
    problems, notes = read()
    assert notes == [] and len(problems) == 1 and "运行出错：查询 so 失败：unknown property pc" in problems[0]
    assert read.runs_for(["B1", "B2", "B3"]) == []


def test_a_query_that_reads_as_much_as_it_may_for_other_objects_goes_back():
    cut = Swap(rows={SWAP_QUERIES["so"] + " LIMIT 10000": ([{"pc": "B1"}] * 10_000, False)})
    problems, notes = cut()
    assert notes == [] and len(problems) == 1 and cut.runs_for(["B1", "B2", "B3"]) == []
    assert "查询 so 读取 10000 行，已达单条查询上限" in problems[0]
    assert problems[0].said == "换为 B1、B2、B3 试算时，查询 so 读取的行数已达上限，数据可能不完整"
    # The platform saying it cut the rows is the same.
    said = Swap(rows={SWAP_QUERIES["price"] + " LIMIT 10000": ([{"code": "x"}], True)})
    assert "查询 price 读取 1 行" in said()[0][0]


def test_every_figure_0_for_other_objects_is_only_said_with_the_model():
    nothing = run_of(0, 0)
    nothing["result"]["steps"]["s1"]["value"] = 0
    assert Swap(result=nothing)() == ([], ["换为 B1、B2、B3 试算，结果全为 0，请核对是否符合预期"])
    # A step with a figure is something.
    assert Swap(result=run_of(0, 0))() == ([], [])


def named_run(summary="", note="", item=None, value=1_200):
    """A run for the others whose words a script wrote: its summary, a step's note and an item."""
    run = run_of(value)
    run["result"]["summary"] = summary
    if note:
        run["result"]["steps"]["s1"]["note"] = note
    if item:
        run["result"]["steps"]["s2"]["items"].append(item)
    return run


def test_a_result_for_other_objects_that_still_names_those_built_for_goes_back():
    # Built for products A-100 (北斗导航农机驾驶仪) and a-200: the script wrote them into its words.
    old = ["A-100", "a-200", "北斗导航农机驾驶仪"]
    swap = Swap(result=named_run(summary="a-100 的订单取消后可少买 1,200 元", note="北斗导航农机驾驶仪未交付 26 台"))
    problems, notes = swap(old=old)
    assert notes == [] and len(problems) == 1
    assert problems[0].startswith(
        "将变更对象换为 B1、B2、B3 试算，以下结果文字仍写着建模时的对象（A-100、北斗导航农机驾驶仪），换了对象也不变，说明是脚本写死的：\n"
        "- summary：「a-100 的订单取消后可少买 1,200 元」\n"
        "- steps.s1.note（第 01 步「取消数量」）：「北斗导航农机驾驶仪未交付 26 台」\n"
        "请修改脚本中生成这些文字的代码："
    )
    assert problems[0].said == "换为 B1、B2、B3 试算时，结论说明、第 01 步「取消数量」的说明仍写着建模时的对象（A-100、北斗导航农机驾驶仪）"
    # An item's words as well; with every figure 0, that is still said with the model.
    zero = named_run(item={"name": "北斗导航农机驾驶仪", "key": "Z9", "calc": "按 A-100 的单价"}, value=0)
    zero["result"]["steps"]["s1"]["value"] = 0
    for item in zero["result"]["steps"]["s2"]["items"]:
        item["value"] = 0
    zero["result"]["steps"]["s2"]["value"] = 0
    problems, notes = Swap(result=zero)(old=old)
    assert "- steps.s2.items[3].name（第 02 步「可减金额」）：「北斗导航农机驾驶仪」\n- steps.s2.items[3].calc（第 02 步「可减金额」）：「按 A-100 的单价」" in problems[0]
    assert problems[0].said.startswith("换为 B1、B2、B3 试算时，第 02 步「可减金额」的对象明细仍写着")
    assert notes == ["换为 B1、B2、B3 试算，结果全为 0，请核对是否符合预期"]


def test_words_the_other_objects_share_with_those_built_for_are_theirs():
    # World Cup teams: B1 is named 阿根廷 too, and FRA (built for) is one of the others found.
    found = {TURNED: [{"pc": "B1"}, {"pc": "FRA"}]}
    run = named_run(summary="阿根廷、FRA 少打 3 场", item={"name": "阿根廷", "key": "b1"})
    assert Swap(found=found, result=run)(old=["ARG", "FRA", "阿根廷"]) == ([], [])
    # Nothing is looked for without what names those built for, as before.
    assert Swap(result=named_run(summary="A-100 少买 1,200 元"))() == ([], [])


SO_AGAIN = SWAP_QUERIES["so"] + " LIMIT 10000"


def test_objects_built_for_that_the_data_read_for_the_others_writes_are_not_written_in():
    """Built for product 382-000005 (北斗导航农机驾驶仪) and tried for B1–B3: words of the result the
    data read for them writes come from it, not from the script."""
    old = spec.old_words(["382-000005"], ["北斗导航农机驾驶仪"])
    # The products that share parts with them, as read: 382-000005 is one, by the name the data gives it.
    shares = [{"pc": "B1", "shares_with": "382-000005", "shares_name": "北斗导航农机驾驶仪"}]
    run = named_run(item={"name": "北斗导航农机驾驶仪", "key": "382-000005", "note": "与 B1 共用 12 种物料", "value": 3})
    assert Swap(result=run, rows={SO_AGAIN: shares})(old=old) == ([], [])
    # An order named after a product of the same name (as in the supply chain sample), the product
    # itself not listed; and a variant of it, with a part named after that.
    orders = [{"pc": "B1", "so": "SO0000033", "so_name": "SO0000033 北斗导航农机驾驶仪"}]
    run = named_run(item={"name": "SO0000033 北斗导航农机驾驶仪", "key": "SO0000033", "value": 26})
    assert Swap(result=run, rows={SO_AGAIN: orders})(old=old) == ([], [])
    variant = [{"pc": "B1", "name": "北斗导航农机驾驶仪 Pro", "parts": [{"code": "P-77", "name": "北斗导航农机驾驶仪外壳"}]}]
    run = named_run(summary="北斗导航农机驾驶仪 Pro 的订单取消后可少买 120 元", item={"name": "北斗导航农机驾驶仪外壳", "key": "P-77"})
    assert Swap(result=run, rows={SO_AGAIN: variant})(old=old) == ([], [])
    # Not in the data read for them, the same words are the script's and go back.
    problems, _ = Swap(result=run)(old=old)
    assert "结果文字仍写着建模时的对象（北斗导航农机驾驶仪）" in problems[0]
    assert "\n- summary：「北斗导航农机驾驶仪 Pro 的订单取消后可少买 120 元」\n- steps.s2.items[3].name（第 02 步「可减金额」）：「北斗导航农机驾驶仪外壳」\n" in problems[0]


def test_a_code_of_digits_in_an_amount_of_the_result_is_not_one_built_for():
    # Stores coded 200 and 001: the result for others says an amount, not those stores.
    old = spec.old_words(["200", "001"], [])
    assert Swap(result=named_run(summary="停业后少卖 1,200 元，合 1,001 单"))(old=old) == ([], [])
    problems, _ = Swap(result=named_run(summary="门店 200 停业后少卖 1,200 元"))(old=old)
    assert "（200），换了对象也不变" in problems[0] and "\n- summary：「门店 200 停业后少卖 1,200 元」\n" in problems[0]


def test_a_result_for_other_objects_that_still_names_those_built_for_says_the_step_the_field_its_words_and_the_script_lines():
    """Built for 梅西 (P-14758): the script wrote his name in, so the calculation of step 01 names him
    whichever player it is run for. Said with the step, the field, its words and the script's line."""
    run = run_of(1_200)
    run["result"]["steps"]["s1"]["calc"] = "本届梅西共进球 8 个"
    code = 'name = "梅西"\nresult = {"steps": {"s1": {"calc": f"本届{name}共进球 8 个"}}}'
    problems, _ = Swap(result=run)(old=spec.old_words(["P-14758"], ["梅西"]), code=code)
    assert len(problems) == 1
    assert "\n- steps.s1.calc（第 01 步「取消数量」）：「本届梅西共进球 8 个」\n" in problems[0]
    assert "\n脚本第 1 行写着这些词。\n请修改脚本中生成这些文字的代码" in problems[0]
    assert problems[0].said == "换为 B1、B2、B3 试算时，第 01 步「取消数量」的算式仍写着建模时的对象（梅西）"
    # A long text is quoted where it names him; with no script, no lines are said.
    run["result"]["steps"]["s1"]["calc"] = "甲" * 100 + "梅西" + "乙" * 100
    problems, _ = Swap(result=run)(old=spec.old_words([], ["梅西"]))
    assert "：「…" + "甲" * 60 + "梅西" + "乙" * 60 + "…」\n请修改" in problems[0]


def test_a_result_for_other_objects_says_where_it_names_those_built_for_in_the_requests_language():
    from app.commons.locale import ENGLISH_LOCALE, reset_effective_locale, set_effective_locale

    run = named_run(summary="Messi scores 8")
    run["result"]["steps"]["s2"]["items"].append({"name": "Messi", "key": "M-1"})
    token = set_effective_locale(ENGLISH_LOCALE)
    try:
        problems, _ = Swap(result=run)(old=spec.old_words([], ["Messi"]), code='who = "Messi"')
    finally:
        reset_effective_locale(token)
    assert '\n- summary: "Messi scores 8"\n- steps.s2.items[3].name (step 02 "可减金额"): "Messi"\nScript lines 1 write these words.\n' in problems[0]
    assert problems[0].said == "Tried for B1, B2, B3, the summary, the objects listed in step 02 \"可减金额\" still names the objects the model was built for (Messi)"


# A pandas error the supply chain sample's model met for a machine with no open operations.
FRAME_ERROR = (
    "Traceback (most recent call last):\n  File \"script.py\", line 41\n"
    "ValueError: Cannot set a DataFrame with multiple columns to the single column delay_days"
)


def test_a_model_for_objects_is_also_run_for_objects_with_no_data_and_an_error_there_goes_back():
    swap = Swap(empty=SandboxError(FRAME_ERROR, "script"))
    problems, notes = swap()
    assert notes == [] and len(problems) == 1
    # Every query read again for a code no object has, at once with those for the others.
    assert sorted(swap.read_for(NO_OBJECT)) == sorted(f"{query} LIMIT 10000" for query in SWAP_QUERIES.values())
    assert swap.runs_for(NO_OBJECT) == [({"price": [{"pc": "B1"}], "so": []}, {"share": 1, "objects": NO_OBJECT})]
    assert problems[0].startswith(
        "以变更对象在数据中没有记录的情况试算（换为任何对象都没有的编码 __no_object__，查询 so 读到 0 行）时运行出错："
        "Traceback (most recent call last):   File \"script.py\", line 41 "
        "ValueError: Cannot set a DataFrame with multiple columns to the single column delay_days。"
    )
    assert "每条查询都可能单独读到 0 行" in problems[0] and "结论为是否判断时按无变化给出" in problems[0]
    assert problems[0].said == "变更对象在数据中没有记录时，模型运行出错"
    # A query that cannot be read for it goes back as well, with what the platform said.
    unread = Swap(none={SWAP_QUERIES["so"] + " LIMIT 10000": RuntimeError("Type mismatch")})
    problems, _ = unread()
    assert len(problems) == 1 and "运行出错：查询 so 失败：Type mismatch" in problems[0] and unread.runs_for(NO_OBJECT) == []
    # What goes back for the others goes back with it, in the same round.
    both = Swap(result=SandboxError("KeyError: 'B1'", "script"), empty=SandboxError(FRAME_ERROR, "script"))
    problems, _ = both()
    assert [problem.said for problem in problems] == ["换为 B1、B2、B3 试算时模型运行出错", "变更对象在数据中没有记录时，模型运行出错"]


def test_an_error_goes_back_with_its_own_last_lines_not_the_output_printed_before_it():
    # The sandbox's message ends with what the script printed: the supply chain model's empty
    # trial went back twice quoting only that, and the AI could not tell what to fix.
    from app.commons.i18n import whatif as wi

    printed = "s4 可削减物料数 0 可削减合计 0\ns5 在途最多可少买 0\n"
    message = wi.text("compute.run_script.12", error=FRAME_ERROR, before=wi.text("compute.run_script.11", item=printed))
    failure = SandboxError(message, "script", FRAME_ERROR)
    for problem in (*Swap(empty=failure)()[0], *Swap(result=failure)()[0]):
        assert "ValueError: Cannot set a DataFrame with multiple columns" in problem and "s5" not in problem

    async def run(values):
        raise failure

    problems = check([PARAMS[3]], PATH, run_of(86_000), run)
    assert "ValueError: Cannot set a DataFrame" in problems[0] and "s5" not in problems[0]


def test_objects_with_no_data_that_come_to_nothing_are_fine_and_a_platform_failure_is_not_the_models():
    # Every figure 0, no figure at all, or a query that reads as much as it may: theirs to come to.
    assert Swap(empty=run_of(0, 0))() == ([], [])
    nothing = run_of(0)
    nothing["result"]["steps"] = {}
    assert Swap(empty=nothing)() == ([], [])
    assert Swap(none={SWAP_QUERIES["so"] + " LIMIT 10000": ([{"pc": "x"}] * 10_000, False)})() == ([], [])
    # The sandbox or the account failing is the platform's, not the model's to fix.
    for kind in ("access", "sandbox"):
        assert Swap(empty=SandboxError("沙箱未能运行脚本：timeout", kind))() == ([], [])
    # A result the page cannot read, NaN among it, is the model's.
    problems, _ = Swap(empty=SandboxError("result 中的数值须为有限数（NaN）", "result"))()
    assert len(problems) == 1 and "NaN" in problems[0]


def test_the_code_that_matches_nothing_is_of_the_defaults_kind():
    assert unmatched_codes({**OBJECTS, "default": ["7"]}) == ["__no_object__"]
    assert unmatched_codes({**OBJECTS, "default": [7, 1200]}) == [-1]
    assert unmatched_codes({**OBJECTS, "default": [-3]}) == [-4]
    assert unmatched_codes({**OBJECTS, "default": [2.5]}) == [-1]
    # Never one of the default.
    assert unmatched_codes({**OBJECTS, "default": ["__no_object__", "__no_object___"]}) == ["__no_object____"]


def test_trials_for_other_and_no_objects_leave_out_what_is_set_on_others():
    """Built for a player, with his matches set one by one (keyed by match): for another player, or
    for none, those matches are not theirs, and the page starts them with nothing set."""
    per_match = {
        "name": "per_match",
        "label": "各场比赛的处理",
        "type": "per_object",
        "default": {"M-2022-58": "少进1球", "b2": "少进1球"},
        "options": ["不改", "少进1球"],
        "at": "s2",
    }

    def script(data, values):
        # As the script reads it: each match set is looked up among the rows read.
        by_match = {row["pc"]: row for rows in data.values() for row in rows}
        missing = [match for match in values["per_match"] if match not in by_match and match.upper() not in by_match]
        return SandboxError(f"KeyError: {missing[0]!r}", "script") if missing else run_of(1_200)

    swap = Swap(result=script, empty=script, rows={SWAP_QUERIES["so"] + " LIMIT 10000": [{"pc": "B2"}]})
    assert swap(params=[*SWAP_PARAMS, per_match]) == ([], [])
    # What is set on one of the others (in any case) stays; on the objects built for, it does not.
    assert swap.runs_for(["B1", "B2", "B3"])[0][1]["per_match"] == {"b2": "少进1球"}
    assert swap.runs_for(NO_OBJECT)[0][1]["per_match"] == {}
    assert spec.trial_values([*SWAP_PARAMS, per_match], ["M-2022-58"])["per_match"] == {"M-2022-58": "少进1球"}


def test_the_way_the_question_sets_every_object_to_is_set_on_the_others_tried():
    # "If all open orders of A1 and A2 were cancelled": every object built for is set to one way,
    # which is the change asked of the objects; tried for others, it is set on each of them.
    mode = {
        "name": "mode",
        "label": "各产品的取消方式",
        "type": "per_object",
        "default": {"a1": "全部取消", "A2": "全部取消"},
        "options": ["不改", "全部取消", "只取消逾期的"],
        "at": "s1",
    }
    params = [*SWAP_PARAMS, mode]
    assert spec.trial_values(params, ["B1", "B2"])["mode"] == {"B1": "全部取消", "B2": "全部取消"}
    assert spec.trial_values(params, NO_OBJECT)["mode"] == {"__no_object__": "全部取消"}
    # Set in more than one way, or on only some of them, or on others too: what is set is of
    # those objects alone, and only what is set on the others tried stays.
    for default in (
        {"A1": "全部取消", "A2": "只取消逾期的"},
        {"A1": "全部取消"},
        {"A1": "全部取消", "A2": "全部取消", "B2": "只取消逾期的"},
        {"A1": "全部取消", "A2": "全部取消", "C9": "全部取消"},
    ):
        tried = spec.trial_values([*SWAP_PARAMS, {**mode, "default": default}], ["B1", "B2"])["mode"]
        assert tried == {code: way for code, way in default.items() if code in ("B1", "B2")}
    # Unchanged, as the first way or as 不改, sets nothing.
    assert spec.carried(mode, {"A1": "不改", "A2": "不改"}, ["A1", "A2"], ["B1"]) == {}


def test_the_objects_its_key_does_not_find_are_told_by_the_code_as_written():
    asked = []

    def look(default, rows, param=OBJECTS):
        async def cypher(query, parameters):
            asked.append((query, parameters))
            if isinstance(rows, Exception):
                raise rows
            return rows, False

        return asyncio.run(missing_objects({**param, "default": default}, cypher))

    assert look(["A1", "铜"], [{"k": "A1"}]) == ["铜"]
    assert asked == [("MATCH (n:`product`) WHERE n.`code` IN $objects RETURN DISTINCT n.`code` AS k LIMIT 10000", {"objects": ["A1", "铜"]})]
    assert look(["A1", "A2"], [{"k": "A2"}, {"k": "A1"}]) == []
    # "7" is 7 as the network gives it back; "1,200" is not 1200.
    assert look(["7", "1,200"], [{"k": 7}, {"k": 1200}]) == ["1,200"]
    assert look([7, 8], [{"k": "7"}, {"k": 8.0}]) == []
    # Not known: a backtick in its type or key, no type or key, or a query that fails.
    asked.clear()
    assert look(["A1"], [], {**OBJECTS, "key": "co`de"}) is None
    assert look(["A1"], [], {**OBJECTS, "object_type": None}) is None
    assert asked == []
    assert look(["A1"], RuntimeError("Unknown label product")) is None


# ---- a per-object parameter set by its defaults -------------------------------------------------
#
# The default may already set the object a trial is on (少进 2 球 for the player asked about): that
# way is the run as set, so it is not tried; unchanged is, as the page sets it, the object left out.


def test_a_way_an_object_is_already_set_to_is_not_tried_and_unchanged_is_tried_with_the_object_left_out():
    calls = []

    async def run(values):
        calls.append(values["keep"])
        way = values["keep"].get("791-000001", "不改")
        return {"减一半": run_of(86_000), "保留不减": run_of(36_000), "不改": run_of(50_000)}[way]

    keep = {**PARAMS[3], "default": {"791-000001": "减一半"}}
    assert check([keep], PATH, run_of(86_000), run) == []
    assert calls == [{}, {"791-000001": "保留不减"}]
    # By its code as the page matches it: a code of digits the default writes as text.
    base = run_of(86_000)
    base["result"]["steps"]["s2"]["items"] = [{"name": "电机", "key": 7, "value": 1}]
    calls.clear()

    async def run7(values):
        calls.append(values["keep"])
        return run_of(86_000) if values["keep"].get("7") == "减一半" else run_of(36_000)

    assert check([{**keep, "default": {"7": "减一半"}}], PATH, base, run7) == []
    assert calls == [{}, {"7": "保留不减"}]


STOP_PATH = {"steps": [step("s1", "停机设备"), step("s2", "停机期间产量"), step("s3", "延期工单")]}
STOP = {
    "name": "stop",
    "label": "各设备的停机安排",
    "type": "per_object",
    "default": {"MACH-MILL-01": "停机 5 天"},
    "options": ["不改", "停机 5 天"],
    "at": "s1",
}


def stop_run(stopped):
    return {
        "output": "",
        "result": {
            "headline": {"label": "延期工单", "value": 4 if stopped else 0, "unit": "张"},
            "figures": [],
            "factors": {"label": "延期工单", "rows": []},
            "steps": {
                "s1": {"value": 1 if stopped else 0, "unit": "台", "items": [{"name": "五轴加工中心 1 号", "key": "MACH-MILL-01", "value": 5}]},
                "s2": {"value": 0 if stopped else 120, "unit": "件"},
                "s3": {"value": 4 if stopped else 0, "unit": "张"},
            },
        },
    }


def test_a_step_the_change_itself_brings_to_0_is_not_said_to_be_sifted_out_when_the_object_is_set_back_unchanged():
    calls = []

    async def run(values):
        calls.append(values["stop"])
        return stop_run(values["stop"].get("MACH-MILL-01") == "停机 5 天")

    assert check([STOP], STOP_PATH, stop_run(True), run) == []
    assert calls == [{}]


MILLS = {
    "name": "per_machine",
    "label": "各设备的停机安排",
    "type": "per_object",
    "default": {"MACH-MILL-01": "从业务日期起停机5天"},
    "options": ["不改", "按原计划日期停机5天", "从业务日期起停机5天"],
    "at": "s1",
}
MILLS_PATH = {"steps": [step("s1", "延期工单")]}


def mill_run(late):
    return {
        "output": "",
        "result": {
            "headline": {"label": "延期工单", "value": late, "unit": "张"},
            "figures": [],
            "factors": {"label": "延期工单", "rows": []},
            "steps": {"s1": {"value": late, "unit": "张", "items": [{"name": "1号", "key": "MACH-MILL-01", "value": late}]}},
        },
    }


def test_a_script_that_takes_every_object_listed_as_changed_works_as_the_page_runs_it():
    """The page leaves an object set back to unchanged out of what is set: a script that changes
    every object listed is right there, and is not said to leave the parameter out."""

    async def run(values):
        return mill_run(sum(1 if way == "按原计划日期停机5天" else 4 for way in values["per_machine"].values()))

    assert check([MILLS], MILLS_PATH, mill_run(4), run) == []


def test_a_script_that_takes_an_object_left_out_as_changed_has_unchanged_said_to_change_nothing():
    """As the page sets it, unchanged leaves the object out; a script that reads one left out as the
    change asked for changes nothing when a person sets it back."""

    async def run(values):
        way = values["per_machine"].get("MACH-MILL-01", "从业务日期起停机5天")
        return mill_run({"不改": 0, "按原计划日期停机5天": 1, "从业务日期起停机5天": 4}[way])

    said = wi.text("check.trials.4", label="各设备的停机安排", name="1号", way="不改")
    assert check([MILLS], MILLS_PATH, mill_run(4), run) == [wi.text("check.check_problems.2", said=said)]


# ---- queries that pick the objects out by what only they have ----------------------------------
#
# The World Cup model built for 梅西 read his goals by `p.family_name = 'Messi'`: run for any other
# player, it still reads Messi's. A literal that is a value of a text property only the objects built
# for have picks them out; one other objects of the type have as well is a condition.

PLAYER = {"name": "objects", "label": "少进球的球员", "type": "objects", "object_type": "players", "key": "player_id", "default": ["P-14758"]}
CUP_QUERIES = {
    "messi_goals": "MATCH (g:goals)-[:by]->(p:players) WHERE p.family_name = 'Messi' RETURN g.goal_id AS id, g.player_id AS player_id",
    "match_info": "MATCH (m:matches)<-[:in]-(g:goals)-[:by]->(p:players) WHERE p.family_name = 'Messi' RETURN m.match_id AS id",
    "arg_apps": "MATCH (t:team_appearances) WHERE t.team_code = 'ARG' RETURN t.match_id AS id",
    "tournaments_info": "MATCH (t:tournaments) RETURN t.tournament_id AS id",
    "by_foot": "MATCH (p:players) WHERE p.foot = '右脚' RETURN p.player_id AS id",
}
CUP_PROPERTIES = ["family_name", "given_name", "foot", "birth_date"]
MESSI_ROW = {"k": "P-14758", "v0": "Messi", "v1": "Lionel", "v2": "右脚", "v3": "1987-06-24"}


def picked(rows, others=(), queries=CUP_QUERIES, properties=CUP_PROPERTIES, codes=("P-14758",), param=PLAYER, pairs=None):
    """What picked_problems finds, with the queries it sent: the objects built for read as `rows`,
    and `others` the values other objects of the type have as well. The queries with the values
    they write go into `pairs` when given."""
    calls = []

    async def cypher(query, parameters):
        calls.append((query, parameters))
        if isinstance(rows, Exception):
            raise rows
        if "NOT n." in query:
            return [{"v": value} for value in parameters["values"] if value in others], False
        return rows, False

    problems, names, written = asyncio.run(picked_problems(param, list(properties), list(codes), queries, cypher))
    if pairs is not None:
        pairs.extend(written)
    return (problems, names), calls


def test_a_query_that_picks_the_objects_out_by_a_value_only_they_have_goes_back_with_where():
    pairs = []
    (problems, names), calls = picked([MESSI_ROW], others={"右脚"}, pairs=pairs)
    # Each query with the value it picks them out by, for what they decide not to be told again.
    assert pairs == [("messi_goals", "Messi"), ("match_info", "Messi")]
    assert calls[0] == (
        "MATCH (n:`players`) WHERE n.`player_id` IN $objects RETURN n.`player_id` AS k, n.`family_name` AS v0, "
        "n.`given_name` AS v1, n.`foot` AS v2, n.`birth_date` AS v3 LIMIT 10000",
        {"objects": ["P-14758"]},
    )
    # Whether others have them is asked for the values the queries write, property by property.
    assert sorted((query, parameters["values"]) for query, parameters in calls[1:]) == [
        ("MATCH (n:`players`) WHERE NOT n.`player_id` IN $objects AND n.`family_name` IN $values RETURN DISTINCT n.`family_name` AS v LIMIT 10000", ["Messi"]),
        ("MATCH (n:`players`) WHERE NOT n.`player_id` IN $objects AND n.`foot` IN $values RETURN DISTINCT n.`foot` AS v LIMIT 10000", ["右脚"]),
    ]
    assert names == ["messi_goals", "match_info"] and len(problems) == 1
    told = problems[0]
    # 右脚 other players have as well, and ARG is no value of a player: neither picks him out.
    assert "\n- 查询 messi_goals：「Messi」（P-14758 的 family_name）\n- 查询 match_info：「Messi」（P-14758 的 family_name）\n" in told
    assert "右脚" not in told and "ARG" not in told and "`<属性> IN $objects`" in told
    assert told.said == "查询 messi_goals、match_info 按建模时对象的取值（Messi）读取，换为其他对象时仍按这些取值读取"


def test_what_picks_the_objects_out_is_found_in_any_case_and_quote_and_counted_as_a_code_is():
    queries = {"goals": 'MATCH (p:players) WHERE toLower(p.family_name) = "messi" RETURN p.player_id AS id'}
    (problems, names), _ = picked([MESSI_ROW], queries=queries)
    assert names == ["goals"] and "「Messi」（P-14758 的 family_name）" in problems[0]
    # Another player of the name: a condition, not him.
    assert picked([MESSI_ROW], others={"Messi"}, queries=queries)[0] == ([], [])
    # A short value of ASCII alone is no more what picks them out than a short code is; one character
    # of a language written without spaces is a name (铜).
    short = {"k": "P-14758", "v0": "AR", "v1": "铜"}
    queries = {"a": "MATCH (p:players) WHERE p.family_name = 'AR' RETURN p.player_id AS id", "b": "MATCH (c) WHERE c.name = '铜' RETURN c.id AS id"}
    (problems, names), _ = picked([short], queries=queries, properties=["family_name", "given_name"])
    assert names == ["b"] and "「铜」（P-14758 的 given_name）" in problems[0]


@pytest.mark.parametrize(
    "query, row, properties",
    [
        # Key parts' 是, a claim's confidence and a goal's stage: conditions on other nodes of a query
        # that reads its objects as $objects, though the objects' own flag, risk or stage is that value.
        (
            "MATCH (p:product)-[:prod2bom]->(b:bom) WHERE p.material_number IN $objects AND b.is_key_part = '是' RETURN b.material_code AS m",
            {"k": "382-000005", "v0": "北斗导航农机驾驶仪", "v1": "是"},
            ["material_name", "is_export"],
        ),
        (
            "MATCH (c:commodity)<-[:about]-(l:claim) WHERE c.commodity_id IN $objects AND l.confidence = 'high' RETURN l.id AS id",
            {"k": "cmd_cu", "v0": "Copper", "v1": "High"},
            ["name", "risk_level"],
        ),
        (
            "MATCH (g:goals)-[:by]->(p:players) WHERE p.player_id IN $objects AND g.stage_name = 'Final' RETURN g.goal_id AS id",
            {"k": "P-14758", "v0": "Messi", "v1": "final"},
            ["family_name", "last_stage"],
        ),
    ],
    ids=["flag_zh", "risk_en", "stage_en"],
)
def test_a_value_of_the_objects_a_query_reading_them_as_objects_compares_another_property_with_picks_nothing_out(query, row, properties):
    assert picked([row], queries={"q": query}, properties=properties)[0] == ([], [])
    # Where it reads that property of theirs, it picks them out by it all the same.
    name = properties[1]
    picking = query.replace(" RETURN", f" OR p.`{name}` = '{row['v1']}' RETURN")
    (problems, names), _ = picked([row], queries={"q": picking}, properties=properties)
    assert names == ["q"] and f"（{row['k']} 的 {name}）" in problems[0]


def test_queries_that_read_everything_or_cannot_be_looked_at_pick_nothing_out():
    # Read in full and filtered in the script by params["objects"]: no value written in, nothing asked.
    plain = {"orders": "MATCH (w:work_orders) RETURN w.id AS id, w.machine AS machine"}
    found, calls = picked([MESSI_ROW], queries=plain)
    assert found == ([], []) and len(calls) == 1
    # A type or key with a backtick, no property or object to read by, or a failed read: nothing told.
    for more in ({"param": {**PLAYER, "object_type": "pla`yers"}}, {"properties": []}, {"codes": ()}):
        assert picked([MESSI_ROW], **more) == (([], []), [])
    assert picked(RuntimeError("Unknown label players"))[0] == ([], [])


def test_what_picks_the_objects_out_is_said_in_the_requests_language():
    from app.commons.locale import ENGLISH_LOCALE, reset_effective_locale, set_effective_locale

    token = set_effective_locale(ENGLISH_LOCALE)
    try:
        (problems, _), _ = picked([MESSI_ROW], others={"右脚"})
    finally:
        reset_effective_locale(token)
    assert '\n- query messi_goals: "Messi" (the family_name of P-14758)\n' in problems[0]
    assert problems[0].said == "Queries messi_goals, match_info read by values of the objects the model was built for (Messi) and still do for other objects"



# ---- values the objects built for decide written in ---------------------------------------------
#
# World Cup #2 on the VM ("如果梅西少进2个球，阿根廷是否还能夺冠") read 梅西's goals through $objects, but
# wrote his team, 'ARG', into three other queries and the script: run for 姆巴佩 or C罗, it still
# worked out Argentina's matches. Its query for objects, read for him and turned round for every
# other player, shows the team is his alone among theirs; what the question sets for any player
# ('WC-2022', 'final') is not. The rows are those the VM's network gives (a few of the others').

VM_QUERIES = {
    "goals_messi": "MATCH (g:goals)-[:rel_goals_player]->(p:players) WHERE p.player_id IN $objects AND g.tournament_id='WC-2022' RETURN g.goal_id AS gid, g.match_id AS mid, g.stage_name AS stage, g.team_code AS tcode, g.team_name AS tname, g.player_id AS pid, g.penalty AS pen LIMIT 10000",
    "team_goals": "MATCH (g:goals)-[:rel_goals_team]->(t:teams) WHERE g.team_code='ARG' AND g.tournament_id='WC-2022' RETURN g.goal_id AS gid, g.match_id AS mid, g.stage_name AS stage LIMIT 10000",
    "matches_ar": "MATCH (m:matches)-[:rel_matches_tournament]->(tw:tournaments) WHERE m.tournament_id='WC-2022' AND (m.home_team_code='ARG' OR m.away_team_code='ARG') RETURN m.match_id AS mid, m.home_team_code AS hcode, m.away_team_code AS acode, m.knockout_stage AS ks LIMIT 10000",
    "team_apps": "MATCH (ta:team_appearances)-[:rel_team_appearances_team]->(t:teams) WHERE ta.team_code='ARG' RETURN ta.tournament_id AS tid, ta.match_id AS mid, ta.win AS win LIMIT 10000",
    "award_winners_wc": "MATCH (aw:award_winners)-[:rel_award_winners_tournament]->(tw:tournaments) RETURN aw.award_name AS aname, aw.tournament_id AS tid, aw.team_code AS tcode LIMIT 10000",
    "tournaments_all": "MATCH (tw:tournaments) WHERE tw.tournament_id='WC-2022' RETURN tw.tournament_id AS tid, tw.winner AS winner LIMIT 10000",
}
VM_SCRIPT = (
    'for m in data["matches_ar"]:\n    if m["hcode"] == "ARG":\n        ours = m["hscore"]\n'
    'final = [m for m in data["matches_ar"] if m["ks"] == "final"]\n'
)
VM_KEYED = VM_QUERIES["goals_messi"].replace("RETURN g.goal_id", "RETURN p.player_id AS __object, g.goal_id")
VM_TURNED = VM_KEYED.replace("WHERE p.player_id IN", "WHERE NOT p.player_id IN")


# The match of each goal, as the VM's network gives it.
MATCH_OF = {
    "G-3469": "M-2022-02", "G-3476": "M-2022-03", "G-3480": "M-2022-05", "G-3485": "M-2022-08", "G-3486": "M-2022-08",
    "G-3497": "M-2022-11", "G-3500": "M-2022-15", "G-3505": "M-2022-16", "G-3513": "M-2022-19", "G-3518": "M-2022-23",
    "G-3521": "M-2022-24", "G-3531": "M-2022-28", "G-3537": "M-2022-29", "G-3559": "M-2022-39", "G-3564": "M-2022-41",
    "G-3580": "M-2022-47", "G-3590": "M-2022-50", "G-3591": "M-2022-50", "G-3593": "M-2022-51", "G-3594": "M-2022-51",
    "G-3599": "M-2022-52", "G-3604": "M-2022-54", "G-3607": "M-2022-56", "G-3609": "M-2022-56", "G-3612": "M-2022-56",
    "G-3617": "M-2022-58", "G-3620": "M-2022-59", "G-3623": "M-2022-60", "G-3624": "M-2022-61", "G-3625": "M-2022-61",
    "G-3632": "M-2022-64", "G-3633": "M-2022-64", "G-3634": "M-2022-64", "G-3636": "M-2022-64", "G-3637": "M-2022-64",
}


def goal_rows(*rows):
    return [
        {"__object": pid, "gid": gid, "mid": MATCH_OF[gid], "stage": stage, "tcode": tcode, "tname": tname, "pid": pid, "pen": pen}
        for pid, gid, stage, tcode, tname, pen in rows
    ]


MESSI_GOALS = goal_rows(
    ("P-14758", "G-3636", "final", "ARG", "Argentina", "0"),
    ("P-14758", "G-3632", "final", "ARG", "Argentina", "1"),
    ("P-14758", "G-3624", "semi-finals", "ARG", "Argentina", "1"),
    ("P-14758", "G-3617", "quarter-finals", "ARG", "Argentina", "1"),
    ("P-14758", "G-3590", "round of 16", "ARG", "Argentina", "0"),
    ("P-14758", "G-3521", "group stage", "ARG", "Argentina", "0"),
    ("P-14758", "G-3480", "group stage", "ARG", "Argentina", "1"),
)
MBAPPE_GOALS = goal_rows(
    ("P-64077", "G-3486", "group stage", "FRA", "France", "0"),
    ("P-64077", "G-3518", "group stage", "FRA", "France", "0"),
    ("P-64077", "G-3594", "round of 16", "FRA", "France", "0"),
    ("P-64077", "G-3634", "final", "FRA", "France", "1"),
    ("P-64077", "G-3637", "final", "FRA", "France", "1"),
)
RAMOS_GOALS = goal_rows(
    ("P-41647", "G-3607", "round of 16", "PRT", "Portugal", "0"),
    ("P-41647", "G-3609", "round of 16", "PRT", "Portugal", "0"),
    ("P-41647", "G-3612", "round of 16", "PRT", "Portugal", "0"),
)
ABOUBAKAR_GOALS = goal_rows(
    ("P-53452", "G-3537", "group stage", "CMR", "Cameroon", "0"),
    ("P-53452", "G-3580", "group stage", "CMR", "Cameroon", "0"),
)
OTHER_GOALS = [
    *MBAPPE_GOALS,
    *goal_rows(
        ("P-89750", "G-3485", "group stage", "FRA", "France", "0"),
        ("P-89750", "G-3593", "round of 16", "FRA", "France", "0"),
        ("P-89750", "G-3623", "quarter-finals", "FRA", "France", "0"),
    ),
    *RAMOS_GOALS,
    *ABOUBAKAR_GOALS,
    *goal_rows(
        ("P-42517", "G-3564", "group stage", "MAR", "Morocco", "0"),
        ("P-42517", "G-3620", "quarter-finals", "MAR", "Morocco", "0"),
        ("P-19776", "G-3559", "group stage", "ARG", "Argentina", "0"),
        ("P-19776", "G-3591", "round of 16", "ARG", "Argentina", "0"),
        ("P-19776", "G-3625", "semi-finals", "ARG", "Argentina", "0"),
        ("P-76842", "G-3469", "group stage", "ENG", "England", "0"),
        ("P-76842", "G-3599", "round of 16", "ENG", "England", "0"),
        ("P-28911", "G-3476", "group stage", "NLD", "Netherlands", "0"),
        ("P-28911", "G-3513", "group stage", "NLD", "Netherlands", "0"),
        ("P-68016", "G-3505", "group stage", "BRA", "Brazil", "0"),
        ("P-68016", "G-3604", "round of 16", "BRA", "Brazil", "0"),
        ("P-29274", "G-3497", "group stage", "ESP", "Spain", "0"),
        ("P-29274", "G-3531", "group stage", "ESP", "Spain", "0"),
    ),
]


def tied_of(queries, code, codes, mine, theirs, fails=None):
    """The rows of the first query for objects read as `mine` for the objects built for and
    `theirs` turned round, what tied_values finds with them, and the queries sent."""
    calls = []

    async def cypher(query, parameters):
        calls.append((query, parameters))
        if fails is not None:
            raise fails
        return (theirs if "NOT " in query else mine), False

    rows = asyncio.run(objects_rows(queries, list(codes), cypher))
    return rows, tied_values(rows, queries, code, codes), calls


def test_a_value_the_objects_built_for_decide_written_in_another_query_or_the_script_goes_back_with_where():
    rows, tied, calls = tied_of(VM_QUERIES, VM_SCRIPT, ["P-14758"], MESSI_GOALS, OTHER_GOALS)
    # Its query read for him and turned round for every other player, each row with whose it is.
    assert calls == [(VM_KEYED, {"objects": ["P-14758"]}), (VM_TURNED, {"objects": ["P-14758"]})]
    assert [(source.name, source.column) for source in rows] == [("goals_messi", "__object")]
    # His team, written in three other queries and the script, each place once, the script last;
    # not 'WC-2022', which his own query reads by, nor 'final', a stage he scored in among others.
    assert [tuple(hit) for hit in tied] == [
        ("查询 team_goals", "team_goals", "ARG", "tcode", "P-14758", "goals_messi"),
        ("查询 matches_ar", "matches_ar", "ARG", "tcode", "P-14758", "goals_messi"),
        ("查询 team_apps", "team_apps", "ARG", "tcode", "P-14758", "goals_messi"),
        ("脚本", None, "ARG", "tcode", "P-14758", "goals_messi"),
    ]
    told = tied_problem(tied, "player_id")
    assert (
        "\n- 查询 team_goals：「ARG」（查询 goals_messi 的 tcode 列中 P-14758 的取值）"
        "\n- 查询 matches_ar：「ARG」（查询 goals_messi 的 tcode 列中 P-14758 的取值）"
        "\n- 查询 team_apps：「ARG」（查询 goals_messi 的 tcode 列中 P-14758 的取值）"
        "\n- 脚本：「ARG」（查询 goals_messi 的 tcode 列中 P-14758 的取值）\n"
    ) in told
    assert "「WC-2022」" not in told and "「final」" not in told
    # What to do instead, under the same names, and when a value may stay.
    assert "WHERE a.player_id IN $objects" in told and "不改名，也不新增查询" in told and "须在 assumptions 中写明这个取值" in told
    assert told.said == "查询 team_goals、查询 matches_ar、查询 team_apps、脚本写着由建模时对象决定的取值（ARG），换为其他对象时仍按这些取值读取或计算"


SUPPLY_SO = "MATCH (s:salesorder)-[:so2prod]->(p:product) WHERE p.material_number IN $objects RETURN p.material_number AS pc, s.order_status AS status, s.sales_order_id AS so"
COPPER = "MATCH (c:commodity) WHERE c.commodity_id IN $objects RETURN c.commodity_id AS cid, c.name AS cname, c.category AS category"
MACHINES = "MATCH (m:production_machines) WHERE m.machine_id IN $objects RETURN m.machine_id AS mid, m.work_center_id AS wc, m.status AS status"


def rows_of(column, *rows):
    """Rows of a query for objects: each a code with its columns as given."""
    return [{column: code, **more} for code, more in rows]


@pytest.mark.parametrize(
    "queries, code, codes, mine, theirs",
    [
        # Supply chain: the orders' status the question sets for any product ('正常', '已确认'),
        # which most other products' orders have as well.
        (
            {"so": SUPPLY_SO, "po": "MATCH (po:po) WHERE po.rowclosestatus_title = '正常' RETURN po.billno AS b"},
            'x = [r for r in data["so"] if r["status"] == "已确认"]',
            ["382-000005", "526-000001"],
            rows_of("pc", ("382-000005", {"status": "正常", "so": "SO-1"}), ("526-000001", {"status": "正常", "so": "SO-2"})),
            rows_of(
                "pc",
                *((code, {"status": "正常", "so": f"SO-{code}"}) for code in ("382-000006", "526-000005", "526-000006", "623-000034", "623-000035")),
                ("623-000036", {"status": "已确认", "so": "SO-9"}),
            ),
        ),
        # World Cup: 迪马利亚 scored once, in the final; other players' goals are of several stages.
        (
            {"g": VM_QUERIES["goals_messi"], "m": "MATCH (m:matches) WHERE m.tournament_id='WC-2022' AND m.stage_name='final' RETURN m.match_id AS mid"},
            "",
            ["P-42113"],
            goal_rows(("P-42113", "G-3633", "final", "ARG", "Argentina", "0")),
            OTHER_GOALS,
        ),
        # The final, by its match, set for any player: 迪马利亚's one goal is in it, but a match goes
        # with the goal, not the player, as other players' goals are in matches of their own each.
        (
            {"g": VM_QUERIES["goals_messi"], "m": "MATCH (g:goals) WHERE g.match_id = 'M-2022-64' RETURN g.goal_id AS gid"},
            "",
            ["P-42113"],
            goal_rows(("P-42113", "G-3633", "final", "ARG", "Argentina", "0")),
            OTHER_GOALS,
        ),
        # 阿尔瓦雷斯's goals read over every tournament all are in WC-2022; other players' are not.
        (
            {
                "g": "MATCH (g:goals)-[:rel_goals_player]->(p:players) WHERE p.player_id IN $objects RETURN g.goal_id AS gid, g.tournament_id AS tid",
                "m": "MATCH (m:matches) WHERE m.tournament_id='WC-2022' RETURN m.match_id AS mid",
            },
            "",
            ["P-19776"],
            rows_of("__object", *(("P-19776", {"gid": f"G-{i}", "tid": "WC-2022"}) for i in range(4))),
            rows_of(
                "__object",
                *((player, {"gid": f"G-{player}-{tid}", "tid": tid}) for player in ("P-64077", "P-89750", "P-41647", "P-70442") for tid in ("WC-2018", "WC-2022")),
            ),
        ),
        # A yes or no most other objects have one way.
        (
            {"p": "MATCH (p:product) WHERE p.code IN $objects RETURN p.code AS code, p.is_export AS export", "q": "MATCH (p:product) WHERE p.is_export = '是' RETURN p.code AS code"},
            "",
            ["382-000005"],
            rows_of("code", ("382-000005", {"export": "是"})),
            rows_of("code", *((f"P-{i}", {"export": "否" if i < 4 else "是"}) for i in range(6))),
        ),
        # A value the query for objects writes itself is a condition of what it reads.
        (
            {"g": VM_QUERIES["goals_messi"].replace("RETURN", "RETURN g.team_code = 'ARG' AS home_side,"), "t": "MATCH (g:goals) WHERE g.team_code = 'ARG' RETURN g.goal_id AS gid"},
            "",
            ["P-14758"],
            MESSI_GOALS,
            OTHER_GOALS,
        ),
        # Their own code is told as one, not as what they decide (spec.hardcoded_problems).
        (
            {"g": VM_QUERIES["goals_messi"], "t": "MATCH (g:goals) WHERE g.player_id = 'P-14758' RETURN g.goal_id AS gid"},
            "",
            ["P-14758"],
            MESSI_GOALS,
            OTHER_GOALS,
        ),
        # Short ASCII is no more a team than a short code is an object.
        (
            {"g": VM_QUERIES["goals_messi"], "t": "MATCH (g:goals) WHERE g.team_code = 'AR' RETURN g.goal_id AS gid"},
            "",
            ["P-14758"],
            [{**row, "tcode": "AR"} for row in MESSI_GOALS],
            OTHER_GOALS,
        ),
        # Two other objects tell nothing apart.
        (VM_QUERIES, VM_SCRIPT, ["P-14758"], MESSI_GOALS, OTHER_GOALS[:8]),
        # HTF: a table of rates by category written out for any commodity, 铜's 金属 among them.
        (
            {"cu": COPPER},
            'PASS = {"能源": 0.8, "金属": 0.5, "化工及其他": 0.3, "元器件": 0.2, "运价": 0.4, "农产品": 0.1}\nrate = PASS[row["category"]]',
            ["cmd_7afdc47ca4"],
            rows_of("cid", ("cmd_7afdc47ca4", {"cname": "铜", "category": "金属"})),
            rows_of(
                "cid",
                *((f"cmd_{i}", {"cname": f"商品{i}", "category": category}) for i, category in enumerate(["能源", "能源", "化工及其他", "元器件", "运价", "农产品"])),
            ),
        ),
        # Manufacturing: a lathe, and the work center of the five-axis machines written in.
        (
            {"m": MACHINES, "ops": "MATCH (m:production_machines) WHERE m.work_center_id = 'WC-SZ-CNC' AND m.status = '可用' RETURN m.machine_id AS id"},
            "",
            ["MACH-TURN-01"],
            rows_of("mid", ("MACH-TURN-01", {"wc": "WC-SZ-TURN", "status": "可用"})),
            rows_of(
                "mid",
                *((machine, {"wc": wc, "status": "可用"}) for machine, wc in [("MACH-MILL-01", "WC-SZ-CNC"), ("MACH-MILL-02", "WC-SZ-CNC"), ("MACH-CMM-01", "WC-SZ-QC"), ("MACH-LSR-01", "WC-SZ-LSR"), ("MACH-TURN-02", "WC-SZ-TURN")]),
                ("MACH-CMM-02", {"wc": "WC-SZ-QC", "status": "维修"}),
            ),
        ),
    ],
    ids=["status_common", "stage_per_row", "match_per_row", "tournament_per_row", "flag_two_values", "in_its_own_query", "own_code", "short_ascii", "too_few_others", "rate_table", "not_its_work_center"],
)
def test_a_condition_the_question_sets_for_any_objects_is_not_a_value_the_objects_decide(queries, code, codes, mine, theirs):
    rows, tied, _ = tied_of(queries, code, codes, mine, theirs)
    assert rows is not None and tied == []


@pytest.mark.parametrize(
    "codes, written, told",
    [
        (["P-14758"], "'ARG'", [("ARG", "P-14758")]),
        (["P-14758", "P-64077"], "['ARG', 'FRA']", [("ARG", "P-14758"), ("FRA", "P-64077")]),
        (
            ["P-14758", "P-64077", "P-41647", "P-53452"],
            "['ARG', 'FRA', 'PRT', 'CMR']",
            [("ARG", "P-14758"), ("FRA", "P-64077"), ("PRT", "P-41647"), ("CMR", "P-53452")],
        ),
    ],
    ids=["one", "two", "four"],
)
def test_each_object_built_for_decides_its_own_values_whatever_their_number(codes, written, told):
    queries = {"g": VM_QUERIES["goals_messi"], "t": f"MATCH (g:goals) WHERE g.team_code IN {written} RETURN g.goal_id AS gid"}
    built = [row for row in [*MESSI_GOALS, *MBAPPE_GOALS, *RAMOS_GOALS, *ABOUBAKAR_GOALS] if row["__object"] in codes]
    others = [row for row in OTHER_GOALS if row["__object"] not in codes]
    rows, tied, _ = tied_of(queries, "", codes, built, others)
    assert [(hit.value, hit.code) for hit in tied] == told
    assert all(f"（查询 g 的 tcode 列中 {code} 的取值）" in tied_problem(tied, "player_id") for _, code in told)
    # One whose rows have more than one value decides none of them.
    torn = [*MESSI_GOALS, *({**row, "tcode": "ESP"} if row["gid"] == "G-3486" else row for row in MBAPPE_GOALS)]
    _, tied, _ = tied_of({**queries, "t": "MATCH (g:goals) WHERE g.team_code IN ['ARG', 'FRA'] RETURN g.goal_id AS gid"}, "", ["P-14758", "P-64077"], torn, others)
    assert [(hit.value, hit.code) for hit in tied] == [("ARG", "P-14758")]


def test_a_number_the_objects_decide_is_found_compared_or_listed_but_not_as_a_limit_or_bound():
    queries = {
        "p": "MATCH (p:players)-[:of]->(t:teams) WHERE p.pid IN $objects RETURN p.pid AS pid, t.team_id AS team_id",
        "eq": "MATCH (t:teams) WHERE t.team_id = 7001 RETURN t.name AS n",
        "listed": "MATCH (t:teams) WHERE t.team_id IN [7001, 8001] RETURN t.name AS n",
        "bound": "MATCH (t:teams) WHERE t.size > 7001 AND t.rank >= 7001 RETURN t.name AS n LIMIT 7001",
    }
    mine = rows_of("pid", (101, {"team_id": 7001}), (101, {"team_id": 7001.0}))
    theirs = rows_of("pid", *((code, {"team_id": 6900 + code}) for code in range(102, 107) for _ in range(2)))
    rows, tied, _ = tied_of(queries, "team = 7001", [101], mine, theirs)
    assert [(hit.where, hit.value, hit.code) for hit in tied] == [("查询 eq", "7001", "101"), ("查询 listed", "7001", "101")]
    assert spec.written_values("WHERE a = 7001 AND b <> 'x7' AND c IN [7001, 12, 'abc'] AND d >= 7001 LIMIT 7001", True) == ["7001", "7001", "abc"]
    assert spec.written_values("x = 7001", False) == []
    # Others tried are of those rows, numbers as their codes are.
    assert asyncio.run(other_objects({"default": [101], "object_type": "players", "key": "pid"}, queries, None, rows=rows)) == [102, 103, 104]


def test_nothing_is_told_when_the_objects_query_cannot_be_read_both_ways(monkeypatch):
    # Not written as `<property> IN $objects`: nothing is read.
    rows, tied, calls = tied_of({"so": "MATCH (s:so) WHERE NOT s.pc IN $objects RETURN s.pc AS pc"}, "", ["A1"], [], [])
    assert (rows, tied, calls) == ([], [], [])
    # A read that fails, as one that drops the variable it filters on in a WITH does.
    rows, tied, calls = tied_of(VM_QUERIES, VM_SCRIPT, ["P-14758"], [], [], fails=RuntimeError("p is not visible after the WITH"))
    assert (rows, tied, len(calls)) == ([], [], 2)
    # A read that takes too long: not known to fail.
    monkeypatch.setattr(checking, "OBJECT_ROWS_TIMEOUT_S", 0.01)

    async def slow(query, parameters):
        await asyncio.sleep(0.5)
        return [], False

    assert asyncio.run(objects_rows(VM_QUERIES, ["P-14758"], slow)) is None
    # The objects built for with no rows, or no other with any: nothing they decide; others to try
    # are taken from what there is.
    rows, tied, _ = tied_of(VM_QUERIES, VM_SCRIPT, ["P-14758"], [], OTHER_GOALS)
    assert rows[0].mine == [] and tied == []
    assert asyncio.run(other_objects({"default": ["P-14758"]}, VM_QUERIES, None, rows=rows)) == ["P-64077", "P-89750", "P-41647"]
    assert tied_of(VM_QUERIES, VM_SCRIPT, ["P-14758"], MESSI_GOALS, [])[1] == []


def test_others_are_read_from_the_models_query_with_the_filtered_expression_added_when_its_return_does_not_give_it():
    queries = {"so": "MATCH (p:product)<-[:of]-(s:so) WHERE p.code IN $objects RETURN DISTINCT s.pc AS pc, s.qty AS q"}
    turned = "MATCH (p:product)<-[:of]-(s:so) WHERE NOT p.code IN $objects RETURN DISTINCT p.code AS __object, s.pc AS pc, s.qty AS q LIMIT 10000"
    swap = Swap(found={turned: [{"__object": "B7", "pc": "x"}, {"__object": "B7"}, {"__object": "B8", "pc": "A1"}]})
    swap(queries=queries)
    assert swap.queries[0] == (turned, {"objects": ["A1", "A2"]})
    assert FALLBACK not in [query for query, _ in swap.queries]
    assert swap.runs[0][1]["objects"] == ["B7", "B8"]
    # Read before the model was run, the rows are not read again; that read failing, only the type is looked in.
    other = Swap(found={FALLBACK: [{"k": "C1"}]})
    assert asyncio.run(other_objects(OBJECTS, queries, other.cypher, rows=[])) == ["C1"]
    assert [query for query, _ in other.queries] == [FALLBACK]


def test_what_the_objects_decide_is_said_in_the_requests_language():
    from app.commons.locale import ENGLISH_LOCALE, reset_effective_locale, set_effective_locale

    token = set_effective_locale(ENGLISH_LOCALE)
    try:
        rows, tied, _ = tied_of(VM_QUERIES, VM_SCRIPT, ["P-14758"], MESSI_GOALS, OTHER_GOALS)
        told = tied_problem(tied, "player_id")
    finally:
        reset_effective_locale(token)
    assert '\n- query team_goals: "ARG" (the value of P-14758 in column tcode of query goals_messi)\n' in told
    assert '\n- the script: "ARG" (the value of P-14758 in column tcode of query goals_messi)\n' in told
    assert told.said == (
        "Values the objects the model was built for decide (ARG) are written into query team_goals, query matches_ar, "
        "query team_apps, the script, which stay the same for other objects"
    )



def test_a_value_a_query_is_told_to_pick_its_objects_out_by_is_not_told_again_as_one_they_decide():
    rows, _, _ = tied_of(VM_QUERIES, VM_SCRIPT, ["P-14758"], MESSI_GOALS, OTHER_GOALS)
    tied = tied_values(rows, VM_QUERIES, VM_SCRIPT, ["P-14758"], [("team_goals", "arg")])
    assert [hit.where for hit in tied] == ["查询 matches_ar", "查询 team_apps", "脚本"]


def test_a_column_goes_with_the_object_when_too_few_others_have_rows_enough_to_tell():
    """Teams read one row each, but Germany two (Germany, West Germany): one object is too few to
    say the name goes with the row."""
    node = "MATCH (t:teams) WHERE t.team_code IN $objects RETURN t.team_code AS code, t.team_name AS name"
    queries = {"t": node, "g": "MATCH (g:goals) WHERE g.team_name = 'France' RETURN g.goal_id AS gid"}
    names = [("ARG", "Argentina"), ("BRA", "Brazil"), ("MAR", "Morocco"), ("JPN", "Japan"), ("USA", "United States"), ("DEU", "Germany"), ("DEU", "West Germany")]
    theirs = [{"code": code, "name": name} for code, name in names]
    _, tied, _ = tied_of(queries, "", ["FRA"], [{"code": "FRA", "name": "France"}], theirs)
    assert [(hit.where, hit.value, hit.column, hit.code) for hit in tied] == [("查询 g", "France", "name", "FRA")]


# The player himself read first, by his key: one row for each player, with no team in it.
PLAYER_NODE = "MATCH (p:players) WHERE p.player_id IN $objects RETURN p.player_id AS pid, p.family_name AS fam, p.list_tournaments AS lt"


# A query for him read by relation, after his goals.
BY_TEAM_LATER = "MATCH (p:players)<-[:rel_goals_player]-(g0:goals)-[:rel_goals_team]->(t:teams) WHERE p.player_id IN $objects RETURN t.team_code AS tc"


def node_first(theirs_goals=OTHER_GOALS, calls=None):
    """The Cypher of a model that reads the player first and his goals after: each query for
    objects answered for him or turned round."""
    players = [{"pid": f"P-{i:05d}", "fam": f"F{i}", "lt": lt} for i, lt in enumerate(["2014", "2018", "2022", "2010, 2014", "2006"] * 4)]

    async def cypher(query, parameters):
        if calls is not None:
            calls.append(query)
        if "MATCH (p:players) WHERE" in query:
            return (players if "NOT " in query else [{"pid": "P-14758", "fam": "Messi", "lt": "2006, 2010, 2014, 2018, 2022"}]), False
        return (theirs_goals if "NOT " in query else MESSI_GOALS), False

    return cypher


def test_every_query_for_the_objects_is_read_for_what_they_decide_and_the_others_tried_have_data():
    """梅西's node read first gives no team; his goals, read after, do. Read so, no query for him
    after them is read."""
    calls = []
    queries = {"player": PLAYER_NODE, **VM_QUERIES, "later": BY_TEAM_LATER}
    cypher = node_first(calls=calls)
    rows = asyncio.run(objects_rows(queries, ["P-14758"], cypher))
    assert [(source.name, source.column) for source in rows] == [("player", "pid"), ("goals_messi", "__object")]
    assert len(calls) == 4 and not any("rel_goals_team" in query for query in calls)
    tied = tied_values(rows, queries, VM_SCRIPT, ["P-14758"])
    assert [(hit.where, hit.value, hit.source) for hit in tied] == [
        ("查询 team_goals", "ARG", "goals_messi"),
        ("查询 matches_ar", "ARG", "goals_messi"),
        ("查询 team_apps", "ARG", "goals_messi"),
        ("脚本", "ARG", "goals_messi"),
    ]
    assert "（查询 goals_messi 的 tcode 列中 P-14758 的取值）" in tied_problem(tied, "player_id")
    # The others tried are those with goals, not any player of the node.
    param = {"default": ["P-14758"], "object_type": "players", "key": "player_id"}
    assert asyncio.run(other_objects(param, queries, cypher, rows=rows)) == ["P-64077", "P-89750", "P-41647"]
    # With only the node, its players are tried.
    alone = asyncio.run(objects_rows({"player": PLAYER_NODE}, ["P-14758"], cypher))
    assert asyncio.run(other_objects(param, {"player": PLAYER_NODE}, cypher, rows=alone)) == ["P-00000", "P-00001", "P-00002"]


def test_a_number_written_stands_for_a_number_and_a_quoted_value_for_text():
    """阿尔瓦雷斯 played one World Cup, which his node lists as the text '2022': the year a query
    compares with as a number is not that text, the same text quoted is; a year read as a number
    is the number compared with."""
    final = "MATCH (t:tournaments) WHERE t.year = 2022 RETURN t.winner AS winner"
    queries = {"p": PLAYER_NODE, "final": final}
    mine = [{"pid": "P-19776", "fam": "Álvarez", "lt": "2022"}]
    theirs = [{"pid": f"P-{i}", "fam": f"F{i}", "lt": lt} for i, lt in enumerate(["2006, 2010", "2014", "2018, 2022", "1998", "2010, 2014, 2018", "2002"])]
    assert tied_of(queries, "", ["P-19776"], mine, theirs)[1] == []
    listed = {**queries, "same": "MATCH (p:players) WHERE p.list_tournaments = '2022' RETURN p.player_id AS pid"}
    assert [(hit.where, hit.value) for hit in tied_of(listed, "", ["P-19776"], mine, theirs)[1]] == [("查询 same", "2022")]
    years = [{"pid": row["pid"], "year": year} for row, year in zip(theirs, [2006, 2014, 2018, 1998, 2010, 2002])]
    read = {"p": PLAYER_NODE.replace("p.list_tournaments AS lt", "p.last_year AS year"), "final": final, "same": listed["same"]}
    # A script may write a number as text, as it compares str(year).
    code = 'last = str(row["year"]) == "2022"'
    tied = tied_of(read, code, ["P-19776"], [{"pid": "P-19776", "year": 2022}], years)[1]
    assert [(hit.where, hit.value) for hit in tied] == [("查询 final", "2022"), ("脚本", "2022")]


def test_a_place_that_writes_the_value_with_another_objects_is_no_table():
    """Argentina against France in the final: France is one of the teams other players have, not
    the column's values written out; 'ARG' still goes back."""
    final = "MATCH (m:matches) WHERE m.tournament_id='WC-2022' AND m.home_team_code = 'ARG' AND m.away_team_code = 'FRA' RETURN m.match_id AS mid"
    apps = "MATCH (ta:team_appearances) WHERE ta.team_code IN ['ARG', 'FRA'] RETURN ta.match_id AS mid"
    queries = {"goals": VM_QUERIES["goals_messi"], "final": final, "apps": apps}
    _, tied, _ = tied_of(queries, "", ["P-14758"], MESSI_GOALS, OTHER_GOALS)
    assert [(hit.where, hit.value) for hit in tied] == [("查询 final", "ARG"), ("查询 apps", "ARG")]


@pytest.mark.parametrize(
    "query, keyed",
    [
        # Summed by team: the player is carried through the WITH.
        (
            "MATCH (g:goals)-[:of]->(p:players) WHERE p.player_id IN $objects WITH g.team_code AS tc, count(g) AS n RETURN tc, n",
            "MATCH (g:goals)-[:of]->(p:players) WHERE p.player_id IN $objects WITH p.player_id AS __object, g.team_code AS tc, count(g) AS n RETURN __object, tc, n",
        ),
        # Through two, the second given what the first gave; not the operator STARTS WITH, nor a WITH quoted.
        (
            "MATCH (p:players)<-[:of]-(g:goals) WHERE p.player_id IN $objects AND g.team_code STARTS WITH 'A' AND g.note <> 'WITH x' "
            "WITH DISTINCT g.match_id AS mid WITH mid, 1 AS one RETURN mid",
            "MATCH (p:players)<-[:of]-(g:goals) WHERE p.player_id IN $objects AND g.team_code STARTS WITH 'A' AND g.note <> 'WITH x' "
            "WITH DISTINCT p.player_id AS __object, g.match_id AS mid WITH __object AS __object, mid, 1 AS one RETURN __object, mid",
        ),
        # WITH * passes the player on, and a WITH before the filter is not after it.
        (
            "MATCH (p:players) WITH p MATCH (p)<-[:of]-(g:goals) WHERE p.player_id IN $objects WITH * RETURN g.goal_id AS gid",
            "MATCH (p:players) WITH p MATCH (p)<-[:of]-(g:goals) WHERE p.player_id IN $objects WITH * RETURN p.player_id AS __object, g.goal_id AS gid",
        ),
    ],
    ids=["summed", "two_withs", "with_all"],
)
def test_a_query_for_objects_that_sums_in_a_with_carries_the_object_through_it(query, keyed):
    assert checking._keyed(query) == (keyed, "__object", query.index("p.player_id IN"))
