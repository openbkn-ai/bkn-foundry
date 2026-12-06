"""The check a what-if model passes before it is kept, with a scripted sandbox."""

import asyncio

from app.core.whatif.check import check_problems, swap_problems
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


class Swap:
    """The Cypher and the sandbox a model is tried for other objects with, and what they were asked."""

    def __init__(self, found=None, rows=None, result=None):
        self.queries = []
        self.runs = []
        self.found = found if found is not None else {TURNED: [{"pc": "B1", "q": 1}, {"pc": "B1", "q": 2}, {"pc": "B2"}, {"pc": "B3"}, {"pc": "B4"}]}
        self.rows = rows or {}
        self.result = result if result is not None else run_of(1_200)

    async def cypher(self, query, parameters):
        self.queries.append((query, parameters))
        answer = self.found.get(query) if query in self.found else self.rows.get(query, ([{"pc": "B1"}], False))
        if isinstance(answer, Exception):
            raise answer
        return (answer, False) if isinstance(answer, list) else answer

    async def run(self, data, values):
        self.runs.append((data, values))
        if isinstance(self.result, Exception):
            raise self.result
        return self.result

    def __call__(self, params=SWAP_PARAMS, queries=SWAP_QUERIES):
        return asyncio.run(swap_problems(params, queries, self.cypher, self.run))


def test_a_model_for_objects_is_read_and_run_for_the_first_others_its_own_query_turned_round_finds():
    swap = Swap()
    assert swap() == ([], [])
    # The first query that names $objects, its filter turned round, for the column its RETURN gives it as.
    assert swap.queries[0] == (TURNED, {"objects": ["A1", "A2"]})
    # Its queries read again for the first three others, and the script run on what they read for them.
    others = {"objects": ["B1", "B2", "B3"]}
    assert sorted(swap.queries[1:]) == sorted([
        ("MATCH (m:part) RETURN m.code AS code, m.price AS price LIMIT 10000", others),
        (SWAP_QUERIES["so"] + " LIMIT 10000", others),
    ])
    assert swap.runs == [({"price": [{"pc": "B1"}], "so": [{"pc": "B1"}]}, {"share": 1, "objects": ["B1", "B2", "B3"]})]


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


def test_with_no_other_objects_or_no_objects_parameter_nothing_is_tried():
    none = Swap(found={TURNED: [{"pc": "A1"}], FALLBACK: []})
    assert none() == ([], [])
    assert len(none.queries) == 2 and none.runs == []
    plain = Swap()
    assert plain(params=[PARAMS[0]]) == ([], [])
    assert plain.queries == [] and plain.runs == []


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
    assert notes == [] and "运行出错：查询 so 失败：unknown property pc" in problems[0] and read.runs == []


def test_a_query_that_reads_as_much_as_it_may_for_other_objects_goes_back():
    cut = Swap(rows={SWAP_QUERIES["so"] + " LIMIT 10000": ([{"pc": "B1"}] * 10_000, False)})
    problems, notes = cut()
    assert notes == [] and cut.runs == []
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
