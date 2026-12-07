"""The shapes and checks of a what-if's generation: the path, the parameters, the queries and the result."""

import json

import pytest

from app.commons.i18n import whatif as wi
from app.core.whatif import spec
from app.core.whatif.compute import plain_value

RESULT = {
    "headline": {"label": "可减金额", "value": 85565, "unit": "元"},
    "figures": [{"label": "物料", "value": 68, "unit": "种"}],
    "factors": {"label": "可减金额", "unit": "元", "rows": [{"name": "406电机", "value": 50000}]},
}


def kn_type(type_id, name):
    return {"id": type_id, "name": name, "properties": []}


KN = {
    "id": "kn",
    "name": "供应链",
    "objectTypes": {
        "so": kn_type("so", "销售订单"),
        "bom": kn_type("bom", "BOM"),
        "mat": kn_type("mat", "物料"),
        "po": kn_type("po", "采购订单"),
        "stock": kn_type("stock", "库存"),
    },
    "relations": [
        {"id": "so_bom", "name": "订单用到", "source": "so", "target": "bom"},
        {"id": "bom_mat", "name": "BOM 物料", "source": "bom", "target": "mat"},
        # Stored from the purchase order to the material: the path goes the other way.
        {"id": "po_mat", "name": "采购物料", "source": "po", "target": "mat"},
        {"id": "stock_mat", "name": "库存物料", "source": "stock", "target": "mat"},
    ],
}


def step(sid, after, types, relations=()):
    return {"id": sid, "label": f"步骤 {sid}", "does": f"算 {sid}", "kind": "count", "types": list(types), "relations": list(relations), "after": list(after)}


PATH = {
    "steps": [
        step("s1", [], ["so"]),
        step("s2", ["s1"], ["bom", "mat"], ["so_bom", "bom_mat"]),
        step("s3", ["s2"], ["po"], ["po_mat"]),
        step("s4", ["s2"], ["stock"], ["stock_mat"]),
        step("s5", ["s3", "s4"], []),
    ]
}


# ---- the path ----------------------------------------------------------------


def test_no_path_is_none():
    assert spec.path_of(None) is None


def test_a_well_formed_path_is_read_as_it_is():
    assert spec.path_of(PATH) == PATH


def test_a_path_of_the_wrong_shape_says_what_a_path_is():
    assert "path 须为" in spec.path_of({"steps": [{"id": "s1"}]})
    assert "path 须为" in spec.path_of({"nope": 1})


def test_a_step_the_ai_added_is_marked_optional_and_only_true_marks_it():
    marked = spec.path_of({"steps": [step("s1", [], ["so"]), {**step("s2", ["s1"], []), "optional": True}]})
    assert marked == {"steps": [step("s1", [], ["so"]), {**step("s2", ["s1"], []), "optional": True}]}
    assert spec.path_of({"steps": [{**step("s1", [], ["so"]), "optional": False}]}) == {"steps": [step("s1", [], ["so"])]}
    assert "path 须为" in spec.path_of({"steps": [{**step("s1", [], ["so"]), "optional": "yes"}]})


def test_adjust_ways_keep_unchanged_first_and_say_each_once():
    read = spec.path_of({"steps": [{**step("s1", [], ["so"]), "adjust": [" 保留不减", "不改", "保留不减", "", "一半改用替代料"]}]})
    assert read == {"steps": [{**step("s1", [], ["so"]), "adjust": ["不改", "保留不减", "一半改用替代料"]}]}


def test_unchanged_alone_is_no_way_of_deciding():
    assert spec.path_of({"steps": [{**step("s1", [], ["so"]), "adjust": ["不改"]}]}) == {"steps": [step("s1", [], ["so"])]}


def test_adjust_that_is_not_a_list_is_a_wrong_shape():
    assert "path 须为" in spec.path_of({"steps": [{**step("s1", [], ["so"]), "adjust": "保留不减"}]})


def test_the_change_and_the_conclusion_cannot_be_optional():
    steps = [{**item, "optional": True} for item in PATH["steps"]]
    assert spec.path_problems({"steps": steps}, KN) == [
        "步骤 s1 为变更本身或结论，不得设为可选口径",
        "步骤 s5 为变更本身或结论，不得设为可选口径",
    ]


def test_a_path_resting_on_the_network_has_no_problems():
    assert spec.path_problems(PATH, KN) == []


def test_a_path_off_the_network_lists_each_problem_in_step_order():
    wrong = {
        "steps": [
            step("s1", [], ["so"]),
            # Straight from the order to the purchase order: the relation joins neither.
            step("s2", ["s1"], ["po"], ["po_mat"]),
            step("s3", ["s9"], ["plant"], ["made_up"]),
            step("s4", [], []),
        ]
    }
    assert spec.path_problems(wrong, KN) == [
        "步骤 s2 的关系 po_mat 连接 po 与 mat，二者须都在该步或其前一步的 types 中",
        "步骤 s3 的 after 中的 s9 须为排在其前面的步骤",
        "步骤 s3 的对象类「plant」不是网络中的对象类 id",
        "步骤 s3 的关系「made_up」不是网络中的关系 id",
        "步骤 s4 须在 after 中写明其来源步骤",
    ]


def test_a_path_needs_two_steps():
    assert "路径须为 2 到" in spec.path_problems({"steps": [step("s1", [], ["so"])]}, KN)[0]


def test_a_step_id_must_be_short_and_unique():
    steps = [step("s1", [], ["so"]), step("s 2", ["s1"], []), step("s1", ["s1"], [])]
    problems = spec.path_problems({"steps": steps}, KN)
    assert any("须为简短的标识符" in p for p in problems)
    assert "步骤 id s1 重复" in problems


def test_describe_path_names_each_step_with_what_it_rests_on():
    text = spec.describe_path(PATH, KN)
    assert "- s2「步骤 s2」（数量）：算 s2；来自 s1；读 BOM（bom）、物料（mat）；经过关系 订单用到（so_bom）、BOM 物料（bom_mat）" in text
    marked = spec.describe_path({"steps": [{**step("s1", [], []), "optional": True, "adjust": ["不改", "减半"]}]}, KN)
    assert "（可选口径）（可逐个调：不改、减半）" in marked


# ---- the step figures ------------------------------------------------------------


def test_each_steps_figure_is_read_from_the_result_and_a_note_alone_answers_a_step():
    results = spec.step_results_of(
        {
            "s1": {"value": 8, "unit": "行", "items": [{"name": "SO-1", "value": 100, "unit": "元"}]},
            "s2": {"note": "BOM 数据不全，算不了"},
            "s3": {"value": 5},
        }
    )
    assert results == {
        "s1": {"value": 8, "unit": "行", "items": [{"name": "SO-1", "value": 100, "unit": "元"}]},
        "s2": {"note": "BOM 数据不全，算不了"},
        "s3": {"value": 5},
    }
    # s4 and s5 have no figure and no note.
    assert spec.steps_missing(PATH, results) == ["s4", "s5"]


def test_a_step_figure_of_the_wrong_type_says_the_steps_shape():
    assert "result[\"steps\"]" in spec.step_results_of({"s1": {"value": "8"}})
    assert spec.step_results_of(None) is None


def test_an_object_keeps_its_code_for_a_per_object_parameter_and_a_wrong_key_is_a_wrong_shape():
    assert spec.step_results_of({"s1": {"items": [{"name": "406电机", "key": "791-000001", "value": 5}]}}) == {
        "s1": {"items": [{"name": "406电机", "key": "791-000001", "value": 5}]}
    }
    assert "result[\"steps\"]" in spec.step_results_of({"s1": {"items": [{"name": "406电机", "key": 791}]}})


def test_an_object_keeps_the_rows_it_comes_from_and_a_wrong_source_is_left_out_not_the_figures():
    results = spec.step_results_of(
        {
            "s1": {
                "items": [
                    {
                        "name": "406电机",
                        "key": "791-000001",
                        "value": 5,
                        "src": {"po": {"mat": "791-000001", "open": True}, "bom": {"parent": ["A", "B", {"x": 1}]}},
                    },
                    {"name": "定位模块", "value": 3, "src": {"po": {"mat": {"bad": 1}}, "so": "all"}},
                    {"name": "GPS", "value": 2, "src": "po"},
                ]
            }
        }
    )
    assert results == {
        "s1": {
            "items": [
                {
                    "name": "406电机",
                    "key": "791-000001",
                    "value": 5,
                    "src": {"po": {"mat": "791-000001", "open": True}, "bom": {"parent": ["A", "B"]}},
                },
                {"name": "定位模块", "value": 3},
                {"name": "GPS", "value": 2},
            ]
        }
    }


def test_a_step_and_an_object_keep_their_calculation_cut_to_its_length_and_a_wrong_one_is_left_out():
    long = "取消 120 台 × 单耗 2 × 标准价 35 元 = 8,400 元" + "。" * spec.CALC_CHARS
    results = spec.step_results_of(
        {
            "s1": {
                "value": 8400,
                "unit": "元",
                "calc": " 取消 120 台 × 单耗 2 × 标准价 35 元 = 8,400 元 ",
                "items": [
                    {"name": "406电机", "key": "791-000001", "value": 8400, "calc": long},
                    {"name": "定位模块", "value": 3, "calc": 3},
                ],
            },
            "s2": {"value": 5, "calc": {"x": 1}},
            "s3": {"value": 6, "calc": "  "},
        }
    )
    assert results["s1"]["calc"] == "取消 120 台 × 单耗 2 × 标准价 35 元 = 8,400 元"
    assert results["s1"]["items"][0]["calc"] == long[: spec.CALC_CHARS]
    # Not text, or nothing in it: left out, and the figures are shown all the same.
    assert results["s1"]["items"][1] == {"name": "定位模块", "value": 3}
    assert results["s2"] == {"value": 5} and results["s3"] == {"value": 6}


def test_a_step_lists_at_most_the_items_it_keeps():
    items = [{"name": f"o{i}", "value": i} for i in range(spec.STEP_ITEMS_MAX + 5)]
    assert len(spec.step_results_of({"s1": {"items": items}})["s1"]["items"]) == spec.STEP_ITEMS_MAX


# ---- evidence and findings ------------------------------------------------------------


def test_evidence_keeps_each_query_with_its_purpose_cutting_a_text_past_its_length():
    long = f"MATCH (s:so) RETURN {'s.x, ' * 1000}s.id"
    assert spec.evidence_of(
        [
            {"step": "s1", "purpose": "未交付的订单行", "rows": 39, "name": "so", "query": "MATCH (s:so) RETURN s.id AS id"},
            {"step": "s2", "purpose": "看一眼", "query": long},
            {"step": "s2", "purpose": "名字不对", "name": 3},
        ]
    ) == [
        {"step": "s1", "purpose": "未交付的订单行", "rows": 39, "name": "so", "query": "MATCH (s:so) RETURN s.id AS id"},
        {"step": "s2", "purpose": "看一眼", "query": long[:4000]},
    ]


def test_evidence_that_is_not_a_list_is_empty():
    assert spec.evidence_of("x") == []


def test_findings_keep_the_ones_with_a_step_and_a_text():
    assert spec.findings_of([{"step": "s1", "text": " 未交付 39 行 "}, {"step": "s2", "text": " "}, {"text": "x"}, 3]) == [
        {"step": "s1", "text": "未交付 39 行"}
    ]


# ---- queries and rows --------------------------------------------------------------


def test_a_query_without_limit_gets_the_platforms_largest_and_one_with_it_keeps_it():
    assert spec.limited("MATCH (o:order) RETURN o.qty AS q;") == (f"MATCH (o:order) RETURN o.qty AS q LIMIT {spec.ROW_CAP}", True)
    assert spec.limited("MATCH (o:order) RETURN o.qty AS q LIMIT 50") == ("MATCH (o:order) RETURN o.qty AS q LIMIT 50", False)


def test_queries_are_checked_for_names_and_return_before_anything_is_read():
    assert "简短的标识符" in spec.query_problems({"my orders": "MATCH (o) RETURN o"})[0]
    assert "没有 RETURN" in spec.query_problems({"orders": "MATCH (o:order)"})[0]
    assert spec.query_problems({"orders": "MATCH (o) RETURN o"}) == []


def test_there_must_be_a_query_and_not_too_many():
    assert "至少须提供一条查询" in spec.query_problems({})[0]
    many = {f"q{i}": "RETURN 1" for i in range(spec.QUERIES_MAX + 1)}
    assert f"最多 {spec.QUERIES_MAX} 条查询" in spec.query_problems(many)[0]


def test_decimals_sent_as_text_become_numbers_even_in_a_column_typed_as_text():
    assert plain_value("1.250000", "decimal") == 1.25
    assert plain_value("7", "integer") == 7
    assert plain_value("1.000000", "string") == 1


def test_a_code_stays_a_code():
    assert plain_value("526-000005", "string") == "526-000005"
    assert plain_value("000123", "string") == "000123"


def test_an_instance_is_its_type_and_key():
    assert plain_value(
        {"kind": "object", "object_type_id": "bom", "key": {"seq_no": {"type": "integer", "value": "2"}, "code": {"type": "string", "value": "A"}}}
    ) == {"type": "bom", "seq_no": 2, "code": "A"}


# ---- the script's result -------------------------------------------------------------


def test_a_whole_result_is_read_as_it_is():
    assert spec.result_of(RESULT) == RESULT


def test_a_result_with_a_wrong_headline_says_so():
    assert "headline" in spec.result_of({"headline": {"label": "x", "value": "1"}})


def test_a_result_with_a_factor_row_without_a_number_says_rows():
    assert "rows" in spec.result_of({**RESULT, "factors": {"label": "x", "rows": [{"name": "a", "value": None}]}})


def test_a_result_that_is_not_a_dict_is_refused():
    assert "result 须为字典" in spec.result_of([1, 2])


def test_a_summary_is_trimmed_and_kept_with_the_steps():
    kept = spec.result_of({**RESULT, "summary": " 最多可少买 1 元 ", "steps": {"s1": {"value": 1}}})
    assert kept["summary"] == "最多可少买 1 元" and kept["steps"] == {"s1": {"value": 1}}


def test_a_steps_shape_error_is_the_results_error():
    assert "result[\"steps\"]" in spec.result_of({**RESULT, "steps": {"s1": {"value": "x"}}})


# ---- parameters ----------------------------------------------------------------------


PARAMS = [
    {"name": "share", "label": "取消比例", "type": "number", "default": 1, "min": 0, "max": 1},
    {"name": "alt", "label": "替代料", "type": "choice", "default": "不算", "options": ["不算", "算"]},
]


def test_good_parameters_have_no_problems():
    assert spec.param_problems(PARAMS) == []


def test_a_choice_default_must_be_one_of_the_options():
    assert spec.param_problems([{"name": "x", "label": "X", "type": "choice", "default": "c", "options": ["a", "b"]}]) == [
        "参数 x 的默认值须为 options 之一。"
    ]


def test_a_number_default_must_be_a_number():
    assert spec.param_problems([{"name": "x", "label": "X", "type": "number", "default": "1"}]) == ["参数 x 为数字类型，默认值须为数字。"]


def test_a_boolean_is_not_a_number():
    assert spec.param_problems([{"name": "x", "label": "X", "type": "number", "default": True}]) == ["参数 x 为数字类型，默认值须为数字。"]


def test_params_must_be_a_list_with_unique_names_and_at_most_the_limit():
    assert spec.param_problems({}) == ["params 须为列表。"]
    assert "参数 share 重复。" in spec.param_problems([PARAMS[0], PARAMS[0]])
    many = [{"name": f"p{i}", "label": "x", "type": "text", "default": ""} for i in range(spec.PARAMS_MAX + 1)]
    assert f"最多 {spec.PARAMS_MAX} 个参数。" in spec.param_problems(many)


def test_a_per_object_parameter_needs_options_a_default_of_options_and_a_step():
    ok = {"name": "keep", "label": "保留", "type": "per_object", "default": {"A": "减半"}, "options": ["不改", "减半"], "at": "s2"}
    assert spec.param_problems([ok]) == []
    assert "须提供 2 个以上 options" in spec.param_problems([{**ok, "options": ["不改"]}])[0]
    assert "默认值须为 {对象编码: options 之一}" in spec.param_problems([{**ok, "default": {"A": "没有"}}])[0]
    assert "须填写 at" in spec.param_problems([{k: v for k, v in ok.items() if k != "at"}])[0]


def test_an_unknown_parameter_type_lists_the_types():
    assert "type 只能为" in spec.param_problems([{"name": "x", "label": "X", "type": "date", "default": 1}])[0]


def test_values_for_takes_the_scenarios_value_else_the_default():
    assert spec.values_for(PARAMS, {"share": 0.5}) == {"share": 0.5, "alt": "不算"}
    assert spec.values_for(PARAMS, None) == {"share": 1, "alt": "不算"}


OBJECTS = {
    "name": "objects",
    "label": "变更的产品",
    "type": "objects",
    "object_type": "product",
    "key": "code",
    "default": ["382-000001", "382-000002", "382-000003"],
}


def test_an_objects_parameter_names_its_type_and_key_and_lists_its_codes():
    assert spec.param_problems([*PARAMS, OBJECTS]) == []
    assert spec.param_problems([{**OBJECTS, "default": [1, 2], "at": "s1"}]) == []


@pytest.mark.parametrize(
    "change, said",
    [
        ({"name": "models"}, "name 须为 objects"),
        ({"object_type": ""}, "须填写 object_type"),
        ({"key": None}, "须填写 object_type"),
        ({"default": []}, "1 到 500 个互不重复的对象编码"),
        ({"default": ["382-000001", 2]}, "全部为文本或全部为数字"),
        ({"default": ["382-000001", "382-000001"]}, "互不重复"),
        ({"default": [f"c{i}" for i in range(spec.OBJECTS_MAX + 1)]}, "1 到 500 个"),
        ({"default": "382-000001"}, "1 到 500 个"),
        ({"default": [True]}, "全部为文本或全部为数字"),
    ],
)
def test_an_objects_parameter_that_does_not_hold_is_sent_back(change, said):
    problems = spec.param_problems([{**OBJECTS, **change}])
    assert len(problems) == 1 and said in problems[0], problems


def test_a_model_has_one_objects_parameter_counted_among_the_parameters():
    assert "变更对象参数（type 为 objects）最多 1 个。" in spec.param_problems([OBJECTS, {**OBJECTS, "label": "又一组"}])
    many = [*({**PARAMS[0], "name": f"p{i}"} for i in range(spec.PARAMS_MAX)), OBJECTS]
    assert f"最多 {spec.PARAMS_MAX} 个参数。" in spec.param_problems(many)


def test_the_builder_is_not_offered_objects_and_is_told_the_types_it_may_use():
    assert "objects" in spec.PARAM_TYPES and "objects" not in spec.BUILD_PARAM_TYPES
    assert spec.param_problems([OBJECTS], spec.BUILD_PARAM_TYPES) == [
        "参数 objects 的 type 只能为 number、boolean、choice、text、per_object。"
    ]


def test_objects_bound_to_a_run_are_codes_each_once():
    assert spec.objects_binding(["B", "A", "B"]) == ["B", "A"]
    assert spec.objects_binding([3, 1.5]) == [3, 1.5]
    for bad in (None, [], "A", ["A", 1], [True], [""], [["A"]], [f"c{i}" for i in range(spec.OBJECTS_MAX + 1)]):
        assert spec.objects_binding(bad) is None, bad


def test_bound_values_take_the_runs_objects_else_the_default_and_never_the_scenarios():
    params = [*PARAMS, OBJECTS]
    scenario = {"share": 0.5, "objects": ["X"]}
    assert spec.bound_values(params, scenario, ["382-000005"]) == {"share": 0.5, "alt": "不算", "objects": ["382-000005"]}
    assert spec.bound_values(params, scenario) == {"share": 0.5, "alt": "不算", "objects": OBJECTS["default"]}
    # A model without objects takes the values as values_for gives them.
    assert spec.bound_values(PARAMS, {"share": 0.5}) == spec.values_for(PARAMS, {"share": 0.5})


# ---- the network ---------------------------------------------------------------------


def test_the_network_is_read_with_names_defaulting_to_ids():
    kn = spec.kn_of(
        {
            "id": "k",
            "name": " ",
            "objectTypes": {"a": {"properties": [{"name": "x", "type": "int"}, {"nope": 1}]}},
            "relations": [{"id": "r", "source": "a", "target": "a"}, {"id": "bad"}],
        }
    )
    assert kn == {
        "id": "k",
        "name": "k",
        "objectTypes": {"a": {"id": "a", "name": "a", "properties": [{"name": "x", "type": "int", "label": "x"}]}},
        "relations": [{"id": "r", "name": "r", "source": "a", "target": "a"}],
    }


def test_something_that_is_not_a_network_is_none():
    assert spec.kn_of({"id": "k"}) is None
    assert spec.kn_of(None) is None


def test_the_network_is_described_with_types_properties_and_relations():
    text = spec.describe_kn(KN)
    assert "## 知识网络 供应链（kn）" in text
    assert "- po_mat：采购物料，po → mat" in text


@pytest.mark.parametrize("bad", [{"id": "s1"}, [], "x"])
def test_a_path_that_is_not_a_record_with_steps_is_a_wrong_shape(bad):
    assert "path 须为" in spec.path_of(bad)


# ---- the kind of a result -------------------------------------------------------


def test_a_step_keeps_its_kind_and_a_kind_not_known_is_the_wrong_shape():
    read = spec.path_of({"steps": [{**step("s1", [], ["so"]), "kind": "boolean"}]})
    assert read["steps"][0]["kind"] == "boolean"
    assert "path 须为" in spec.path_of({"steps": [{**step("s1", [], ["so"]), "kind": "yes"}]})
    # A path kept before kinds were asked for is still read.
    old = {k: v for k, v in step("s1", [], ["so"]).items() if k != "kind"}
    assert "kind" not in spec.path_of({"steps": [old]})["steps"][0]


def test_a_path_laid_out_without_kinds_is_asked_for_them():
    without = {"steps": [{k: v for k, v in s.items() if k != "kind"} for s in PATH["steps"]]}
    problems = spec.path_problems(without, KN)
    assert problems[0].startswith("步骤 s1 须用 kind 写明结果的类型")


def test_a_yes_or_no_is_a_result_and_reads_as_yes_or_no():
    kept = spec.result_of({**RESULT, "headline": {"label": "阿根廷无法夺冠", "value": True}, "steps": {"s1": {"value": False}}})
    assert kept["headline"]["value"] is True and kept["steps"]["s1"]["value"] is False
    assert spec.value_text(True) == "是" and spec.value_text(False) == "否"
    assert spec.value_text(86000, "元") == "86,000 元" and spec.value_text(0.5, "%") == "0.5 %"


def test_a_figure_not_of_its_steps_kind_is_sent_back_and_the_person_reads_the_steps_number():
    path = {
        "steps": [
            {**step("s1", [], ["so"]), "label": "梅西少进的球数"},
            {**step("s2", ["s1"], []), "label": "阿根廷无法夺冠", "kind": "boolean"},
        ]
    }
    # The conclusion a yes or no put as 1 of a count, its objects with 0 each.
    result = {
        "headline": {"label": "阿根廷无法夺冠", "value": 1, "unit": "个"},
        "steps": {"s1": {"value": True}, "s2": {"value": 1, "unit": "个", "items": [{"name": "决赛", "value": 0}]}},
    }
    problems = spec.kind_problems(path, result)
    assert [p.split("，")[0] for p in problems] == [
        "步骤 s1「梅西少进的球数」在路径中为数量",
        "步骤 s2「阿根廷无法夺冠」在路径中为是否判断",
        "步骤 s2 为是否判断",
        "headline 即最后一步 s2 的结果",
    ]
    assert problems[1].said == "第 02 步「阿根廷无法夺冠」的结果不是路径约定的是否"
    right = {"headline": {"label": "阿根廷无法夺冠", "value": True}, "steps": {"s1": {"value": 5}, "s2": {"value": True, "items": [{"name": "决赛"}]}}}
    assert spec.kind_problems(path, right) == []


def test_what_actually_happened_names_the_models_settings_and_where_it_is_recorded():
    params = [{"name": "cut", "label": "梅西少进的球数", "type": "number", "default": 5, "at": "s1"}]
    assert spec.actual_problems(params, None) == []
    assert spec.actual_problems(params, {"values": {"cut": 0}, "value": True, "source": "赛事记录"}) == []
    assert spec.actual_problems(params, {"values": {"cut": 0}, "value": "是", "source": "x"}) == [
        "actual 须包含 values（对象）、value（数字或 true/false）和 source"
    ]
    assert spec.actual_problems(params, {"values": {"goals": 0}, "value": 1, "source": " "}) == [
        "actual.values 中的 goals 不是模型的参数",
        "actual.source 须用业务用语写明数据中记录实际结论的依据",
    ]


# ---- words that hold for any objects ---------------------------------------------------
#
# Two networks: a supply chain whose products are coded 382-000005 and named by the run's items,
# and a World Cup whose teams are coded ARG/FRA and players by number, asked in either language.

SUPPLY_QUESTION = "如果 382-000005 北斗导航农机驾驶仪还没交付的销售订单取消 50%，在途采购最多能少买多少？"
SUPPLY_GENERIC = "如果{objects}还没交付的销售订单取消 50%，在途采购最多能少买多少？"
SUPPLY_WORDS = spec.old_words(["382-000005"], ["北斗导航农机驾驶仪"])
CUP_QUESTION = "如果阿根廷和法国这 2 支球队各少打 3 场小组赛，进球数会少多少？"
CUP_GENERIC = "如果{objects}各少打 3 场小组赛，进球数会少多少？"
CUP_WORDS = spec.old_words(["ARG", "FRA"], ["阿根廷", "法国"])
TEXT_PATH = {
    "steps": [
        {"id": "s1", "label": "取消的订单行", "does": "找出所选产品未交付的订单行，按 50% 取消", "kind": "count", "types": ["so"], "relations": [], "after": []},
        {"id": "s2", "label": "可减金额", "does": "按标准价计价", "kind": "amount", "types": [], "relations": [], "after": ["s1"]},
    ]
}


def texts(generic, question=SUPPLY_QUESTION, words=SUPPLY_WORDS, path=TEXT_PATH, params=(), assumptions=(), more=()):
    return spec.texts_problems(generic, path, list(params), list(assumptions), [question, *more], words)


@pytest.mark.parametrize(
    "question, generic, words",
    [
        (SUPPLY_QUESTION, SUPPLY_GENERIC, SUPPLY_WORDS),
        (CUP_QUESTION, CUP_GENERIC, CUP_WORDS),
        # Players by number, asked in English: the count ("two") and their names go with them.
        (
            "If players 10 and 158023 (Lionel Messi) miss the 2 group matches, how many fewer goals?",
            "If {objects} miss the 2 group matches, how many fewer goals?",
            spec.old_words(["158023"], ["Lionel Messi"]),
        ),
        # Picked out by what they are, not named: the year that picks them goes with them.
        ("2024 年签约的 3 家客户如果流失 10%，营收少多少？", "{objects}如果流失 10%，营收少多少？", spec.old_words(["C-001"], [])),
    ],
)
def test_a_generic_that_leaves_the_objects_open_once_and_keeps_the_rest_is_kept(question, generic, words):
    held = texts(generic, question=question, words=words)
    assert held.generic == generic and held.problems == []


def test_a_generic_without_the_token_once_is_sent_back_and_said_as_not_kept():
    for generic, told in (
        (None, "须在 try_model 的 generic 中写出问题的通用写法"),
        ("  ", "须在 try_model 的 generic 中写出问题的通用写法"),
        ("如果所选产品还没交付的销售订单取消 50%，在途采购最多能少买多少？", "generic 须恰好含一个 {objects}，现有 0 个"),
        ("如果{objects}还没交付的{objects}订单取消 50%？", "generic 须恰好含一个 {objects}，现有 2 个"),
        ("{objects}" + "取" * spec.GENERIC_CHARS, f"generic 不能超过 {spec.GENERIC_CHARS} 个字"),
    ):
        held = texts(generic)
        assert held.generic is None
        assert len(held.problems) == 1 and told in held.problems[0], generic
        assert held.problems[0].said == "未能生成与对象无关的问题写法；换用其他对象时，卡片仍显示原问题"


@pytest.mark.parametrize(
    "generic, words, named",
    [
        # Its code in another case, its name, or one of those of the model built on.
        ("如果{objects}即 382-000005 还没交付的销售订单取消 50%？", SUPPLY_WORDS, "382-000005"),
        ("如果{objects}还没交付的 P61-000328 订单取消 50%？", spec.old_words(["382-000005", "p61-000328"], []), "p61-000328"),
        ("如果{objects}（北斗导航农机驾驶仪）还没交付的销售订单取消 50%？", SUPPLY_WORDS, "北斗导航农机驾驶仪"),
        ("如果{objects}和阿根廷各少打 3 场小组赛？", CUP_WORDS, "阿根廷"),
        # A code of letters alone kept in lower case by the data, written in capitals.
        ("如果{objects}和 ARG 各少打 3 场小组赛？", spec.old_words(["arg", "fra"], ["阿根廷"]), "arg"),
        ("If {objects} and lionel messi miss the 2 group matches?", spec.old_words(["158023"], ["Lionel Messi"]), "Lionel Messi"),
    ],
)
def test_a_generic_that_still_names_the_objects_is_sent_back(generic, words, named):
    held = texts(generic, question=f"{SUPPLY_QUESTION} {CUP_QUESTION} 2", words=words)
    assert held.generic is None
    assert [p for p in held.problems if f"generic 仍写着这批对象（{named}）" in p]


def test_a_code_is_found_only_as_itself_and_a_name_wherever_it_is():
    words = spec.old_words(["59202002", "ARG"], ["五轴机1号"])
    assert spec.mentioned("如果59202002停产", words) == ["59202002"]
    assert spec.mentioned("如果 159202002 停产，或 5920200 停产", words) == []
    assert spec.mentioned("ARGENTINA 与 ARG 队", words) == ["ARG"]
    assert spec.mentioned("把五轴机1号停下", words) == ["五轴机1号"]


def test_a_code_of_letters_alone_is_found_as_written_or_in_capitals_and_a_name_in_any_case():
    """World Cup teams coded CAN and PER, asked in English: can, per and Per are words, not them."""
    words = spec.old_words(["CAN", "PER", "p61-000328"], ["Canada", "Peru"])
    assert spec.mentioned("Can Mexico still get the points per match it needs, as canada and peru did?", words) == ["Canada", "Peru"]
    assert spec.mentioned("CAN、PER 与 P61-000328", words) == ["CAN", "PER", "p61-000328"]
    question = "If CAN and PER are both knocked out, how many points can Mexico still get?"
    generic = "If {objects} are both knocked out, how many points can Mexico still get?"
    path = {
        "steps": [
            {**TEXT_PATH["steps"][0], "label": "Teams that can still advance", "does": "Count the points each team can still get"},
            {**TEXT_PATH["steps"][1], "label": "Goals per match", "does": "Per match, the goals each scores"},
        ]
    }
    held = spec.texts_problems(generic, path, [], ["Points per win are 3"], [question], words)
    assert held.generic == generic and held.problems == []
    _, rejected, _ = spec.path_with_text(path, path, {"s1": {"label": "Teams that can go through"}}, words)
    assert rejected == []
    # Still written in, the codes go back as they did.
    held = spec.texts_problems("If {objects} and CAN are both knocked out, how many points can Mexico still get?", path, [], [], [question], words)
    assert held.generic is None and "generic 仍写着这批对象（CAN）" in held.problems[0]


def test_a_code_of_digits_is_not_part_of_a_number_written_with_a_separator():
    """Stores coded 200 and 001: an amount of 1,200 or 3.200 is not one of them."""
    words = spec.old_words(["200", "001"], [])
    assert spec.mentioned("可少卖 1,200 元，合 3.200 万元，或 1,001 台", words) == []
    assert spec.mentioned("门店 200 停业，001.", words) == ["200", "001"]
    assert spec.mentioned("If store 200, closed, sells 1.5 less", words) == ["200"]


def test_a_question_longer_than_a_generic_may_be_is_not_asked_for_one():
    question = "如果 382-000005 北斗导航农机驾驶仪还没交付的销售订单取消 50%，" + "在途采购、库存和产能都按当前计划计算，" * 20 + "最多能少买多少？"
    generic = question.replace("382-000005 北斗导航农机驾驶仪", "{objects}")
    assert len(generic) > spec.GENERIC_CHARS
    for given in (None, generic, "如果{objects}（382-000005）取消 50%？"):
        held = texts(given, question=question)
        assert held.generic is None and held.problems == [], given
    # One that holds is kept all the same, and the path still goes back when it names the objects.
    assert texts(SUPPLY_GENERIC, question=question).generic == SUPPLY_GENERIC
    path = {"steps": [{**TEXT_PATH["steps"][0], "label": "382-000005 的订单行"}, TEXT_PATH["steps"][1]]}
    assert len(texts(generic, question=question, path=path).problems) == 1


def test_what_names_the_objects_leaves_out_short_words_and_those_for_the_set():
    words = spec.old_words(["382-000005", "P1", "382-000005", 59202002], ["北", "Al", "产品", "北斗导航农机驾驶仪", "382-000005"], ["产品"])
    assert words == ["382-000005", "59202002", "北斗导航农机驾驶仪"]


def test_a_generic_that_adds_or_changes_a_number_is_sent_back_and_one_that_drops_the_count_is_not():
    changed = texts("如果{objects}还没交付的销售订单取消 30%，在途采购最多能少买多少？")
    assert changed.generic is None and "generic 中的数字 30 不在用户问题中" in changed.problems[0]
    added = texts("如果{objects}还没交付的销售订单取消 50%，在途采购 7 天内最多能少买多少？")
    assert added.generic is None and "数字 7" in added.problems[0]
    # The count of the objects went with them; a number written twice is one more than once.
    assert texts(CUP_GENERIC, question=CUP_QUESTION, words=CUP_WORDS).generic == CUP_GENERIC
    twice = texts("如果{objects}各少打 3 场、3 场小组赛？", question=CUP_QUESTION, words=CUP_WORDS)
    assert twice.generic is None and "数字 3 不在" in twice.problems[0]


def test_a_generic_may_take_its_numbers_from_the_model_built_on_and_a_card_number_is_none():
    question = "沿用 #27，对 526-000005 做同样的推演，取消比例改成 30%"
    base = ["如果{objects}还没交付的销售订单取消 50%，在途采购最多能少买多少？", SUPPLY_QUESTION]
    generic = "如果{objects}还没交付的销售订单取消 30%，在途采购最多能少买多少？"
    words = spec.old_words(["526-000005", "382-000005"], [])
    assert texts(generic, question=question, words=words, more=base).generic == generic
    # 27 is the card's number, not one of the question's.
    assert texts("沿用 27 号{objects}", question=question, words=words, more=base).generic is None
    assert spec.numbers_of("沿用 ＃27，取消 １,000 台中的 50% 和 0.5") == {"1000": 1, "50": 1, "0.5": 1}


def test_the_path_parameters_and_definitions_that_still_name_the_objects_go_back_once():
    path = {"steps": [TEXT_PATH["steps"][0], {**TEXT_PATH["steps"][1], "does": "按 382-000005 的标准价计价"}]}
    params = [
        {"name": "share", "label": "取消比例", "type": "number", "default": 50, "hint": "100 表示北斗导航农机驾驶仪全部取消"},
        {"name": "objects", "label": "变更的产品", "type": "objects", "default": ["382-000005"]},
    ]
    held = texts(SUPPLY_GENERIC, path=path, params=params, assumptions=["只算未交付部分", "382-000005 按 BOM 展开"])
    # The generic holds all the same, and is kept.
    assert held.generic == SUPPLY_GENERIC and len(held.problems) == 1
    assert held.problems[0].startswith("第 02 步「可减金额」、参数 share、口径第 2 条仍写着这批对象（382-000005、北斗导航农机驾驶仪）")
    assert held.problems[0].said == "说明文字仍写着建模时的对象（382-000005、北斗导航农机驾驶仪），换用其他对象时不会随之改变"
    assert texts(SUPPLY_GENERIC, params=params[1:], assumptions=["只算未交付部分"]).problems == []


def test_steps_written_again_for_any_objects_change_only_their_words():
    first = {"steps": [{**TEXT_PATH["steps"][0], "does": "找出 382-000005 未交付的订单行，按 50% 取消", "adjust": ["不改", "保留"]}, TEXT_PATH["steps"][1]]}
    texted, rejected, taken = spec.path_with_text(first, first, {"s1": {"label": "所选产品的取消订单行", "does": "找出所选产品未交付的订单行，按 50% 取消", "kind": "amount", "types": []}}, SUPPLY_WORDS)
    assert rejected == []
    assert texted["steps"][0] == {**first["steps"][0], "label": "所选产品的取消订单行", "does": "找出所选产品未交付的订单行，按 50% 取消"}
    assert texted["steps"][1] == first["steps"][1]
    # What was taken is said as written, for the fields given.
    assert taken == {"s1": {"label": "所选产品的取消订单行", "does": "找出所选产品未交付的订单行，按 50% 取消"}}
    # Written again later, a step keeps what was taken before; only what is given changes.
    again, rejected, _ = spec.path_with_text(texted, first, {"s1": {"label": "取消的订单行"}}, SUPPLY_WORDS)
    assert rejected == [] and again["steps"][0]["label"] == "取消的订单行" and again["steps"][0]["does"] == texted["steps"][0]["does"]
    assert spec.path_with_text(first, first, None) == (first, [], {})


@pytest.mark.parametrize(
    "value, why",
    [
        ({"s9": {"label": "所选产品"}}, "路径中没有这一步"),
        ({"s1": "所选产品"}, "值须为 label、does 中要改的字段"),
        ({"s1": {"label": " "}}, "值须为 label、does 中要改的字段"),
        ({"s1": {"kind": "amount"}}, "值须为 label、does 中要改的字段"),
        ({"s1": {"label": "取" * (spec.PATH_LABEL_CHARS + 1)}}, f"label 不能超过 {spec.PATH_LABEL_CHARS} 个字"),
        ({"s1": {"does": "取" * (spec.PATH_DOES_CHARS + 1)}}, f"does 不能超过 {spec.PATH_DOES_CHARS} 个字"),
        ({"s1": {"does": "找出所选产品未交付的订单行，按 30% 取消"}}, "数字 30 不在该步原文中"),
        ({"s1": {"label": "取消的 2 种订单行"}}, "数字 2 不在该步原文中"),
        ({"s1": {"does": "找出 382-000005 等所选产品未交付的订单行，按 50% 取消"}}, "仍写着这批对象（382-000005）"),
        ({"s1": {"label": "北斗导航农机驾驶仪的取消订单行"}}, "仍写着这批对象（北斗导航农机驾驶仪）"),
    ],
)
def test_a_step_written_again_that_does_not_hold_is_not_taken_and_keeps_its_words(value, why):
    # The step as laid out names its object, as a path for one product does.
    first = {"steps": [{**TEXT_PATH["steps"][0], "label": "北斗导航农机驾驶仪的订单行", "does": "找出 382-000005 未交付的订单行，按 50% 取消"}, TEXT_PATH["steps"][1]]}
    texted, rejected, taken = spec.path_with_text(first, first, value, SUPPLY_WORDS)
    assert texted == first and taken == {}
    sid = next(iter(value))
    assert rejected == [f"path_text 中步骤 {sid} 的改写未采用，该步保留原文：{rejected[0].split('：', 1)[1]}"]
    assert why in rejected[0]


def test_a_step_may_drop_a_number_that_named_its_objects():
    first = {"steps": [{**TEXT_PATH["steps"][0], "label": "这 3 个型号的订单行"}, TEXT_PATH["steps"][1]]}
    texted, rejected, _ = spec.path_with_text(first, first, {"s1": {"label": "所选型号的订单行"}}, SUPPLY_WORDS)
    assert rejected == [] and texted["steps"][0]["label"] == "所选型号的订单行"


def test_the_names_a_run_gives_the_objects_are_those_of_its_items_keyed_by_their_codes():
    result = {
        **RESULT,
        "steps": {
            "s1": {"items": [{"name": "北斗导航农机驾驶仪", "key": "382-000005"}, {"name": "406电机", "key": "M-406"}, {"name": "无编码"}]},
            "s2": {"items": [{"name": "北斗导航农机驾驶仪", "key": "382-000005"}, {"name": "阿根廷", "key": "arg"}]},
        },
    }
    assert spec.object_names(result, ["382-000005", "ARG"]) == ["北斗导航农机驾驶仪", "阿根廷"]
    assert spec.object_names(RESULT, ["382-000005"]) == []


def test_a_model_built_on_keeps_its_generic_only_when_it_holds():
    model = {"queries": {"so": "MATCH (s:so) RETURN s.id AS id"}, "code": "result = {}", "params": [{"name": "share", "label": "比例", "type": "number", "default": 1}]}
    assert spec.base_model_of({**model, "generic": f"  {SUPPLY_GENERIC} "})["generic"] == SUPPLY_GENERIC
    for wrong in (None, 3, "如果所选产品取消", "{objects}和{objects}", "{objects}" + "x" * spec.GENERIC_CHARS):
        assert "generic" not in spec.base_model_of({**model, "generic": wrong})
        assert spec.generic_of(wrong) is None


def test_words_for_any_objects_are_checked_and_told_in_the_requests_language():
    from app.commons.locale import ENGLISH_LOCALE, reset_effective_locale, set_effective_locale

    token = set_effective_locale(ENGLISH_LOCALE)
    try:
        words = spec.old_words(["158023"], ["Lionel Messi"])
        question = "If player 158023 (Lionel Messi) misses 2 matches, how many fewer goals?"
        held = spec.texts_problems("If {objects} misses 2 matches, how many fewer goals?", TEXT_PATH, [], [], [question], words)
        assert held.generic and held.problems == []
        held = spec.texts_problems("If Lionel Messi misses 3 matches?", TEXT_PATH, [], [], [question], words)
        assert held.generic is None
        assert [str(p).split(":")[0] for p in held.problems] == [
            "generic must have exactly one {objects}; it has 0",
            "generic still names these objects (Lionel Messi)",
            "The numbers 3 in generic are not in the user's question",
        ]
        assert held.problems[0].said.startswith("No wording of the question that holds for any objects")
        _, rejected, _ = spec.path_with_text(TEXT_PATH, TEXT_PATH, {"s1": {"label": "Lionel Messi's matches"}}, words)
        assert rejected == ["The path_text of step s1 was not taken, and the step keeps its text: it still names these objects (Lionel Messi)"]
    finally:
        reset_effective_locale(token)


@pytest.mark.parametrize(
    "question, generic, called",
    [
        # Called by a name the data may not give (the run names him Lionel Messi); his team is said by
        # how it relates, so the words after the token need not be the question's to the end.
        ("如果梅西少进2个球，阿根廷是否还能夺冠", "如果{objects}少进2个球，其所在球队是否还能夺冠", "梅西"),
        ("If Messi had scored 2 fewer goals, would Argentina still win?", "If {objects} had scored 2 fewer goals, would their team still win?", "Messi"),
        # Codes with their count, and a short name, are what the token stands for.
        ("如果 382-000005、526-000001 这两个产品取消订单，少买多少？", "如果{objects}取消订单，少买多少？", "382-000005、526-000001 这两个产品"),
        ("如果五轴加工中心 1 号和 2 号停机 5 天，哪些工单会延期？", "如果{objects}停机 5 天，哪些工单会延期？", "五轴加工中心 1 号和 2 号"),
        # At the end of the question, all that is left.
        ("受影响最大的是不是铜？", "受影响最大的是不是{objects}？", "铜"),
        # A question that does not start as its generic does (one asked as 沿用 #2) says nothing.
        ("沿用 #2，对 C 罗做同样的推演", "如果{objects}少进2个球，其所在球队是否还能夺冠", None),
        ("如果梅西少进2个球", "如果{objects}少进2个球，{objects}", None),
        ("如果梅西少进2个球", None, None),
    ],
)
def test_what_a_question_calls_its_objects_is_read_against_its_generic(question, generic, called):
    assert spec.called_in(question, generic) == called


def test_what_a_question_calls_its_objects_is_not_taken_when_it_is_more_than_a_name():
    question = "如果" + "很长的条件" * 10 + "，会怎样？"
    assert spec.called_in(question, "如果{objects}，会怎样？") is None


# ---- objects put in as the page puts them, and where a result names them -----------------


def english():
    """The request's language set to English while a test reads texts."""
    from contextlib import contextmanager

    from app.commons.locale import ENGLISH_LOCALE, reset_effective_locale, set_effective_locale

    @contextmanager
    def scope():
        token = set_effective_locale(ENGLISH_LOCALE)
        try:
            yield
        finally:
            reset_effective_locale(token)

    return scope()


def test_objects_are_put_into_a_generic_as_the_page_puts_them():
    """The cases of objectsPhrase in the page's whatif/question.test.ts, read here the same."""
    beidou = {"526-000001": "北斗导航农机驾驶仪"}
    assert spec.objects_phrase(["526-000001"], beidou) == "526-000001（北斗导航农机驾驶仪）"
    with english():
        assert spec.objects_phrase(["526-000001"], beidou) == "526-000001 (北斗导航农机驾驶仪)"
    # A name the runs do not give, or one that is the code itself, leaves the code alone.
    assert spec.objects_phrase(["526-000009"], beidou) == "526-000009"
    assert spec.objects_phrase(["MACH-MILL-01"], {"MACH-MILL-01": "MACH-MILL-01"}) == "MACH-MILL-01"
    # A name the runs write with the code in front names it once.
    assert spec.objects_phrase(["382-000005"], {"382-000005": "382-000005 北斗导航农机驾驶仪"}) == "382-000005（北斗导航农机驾驶仪）"
    # A name that has the code as a word of its own is the name alone; one where it is only part of
    # a longer code or number is not.
    assert spec.objects_phrase(["P-64077"], {"P-64077": "Lionel Messi (P-64077)"}) == "Lionel Messi (P-64077)"
    with english():
        assert spec.objects_phrase(["P-64077"], {"P-64077": "2026 世界杯 P-64077"}) == "2026 世界杯 P-64077"
    assert spec.objects_phrase(["1"], {"1": "MACH-01"}) == "1（MACH-01）"
    assert spec.objects_phrase(["7"], {"7": "7号线"}) == "7（7号线）"
    # Up to three, and the rest counted: all of them in Chinese, those left in English.
    codes = [f"SO-{no:03d}" for no in range(1, 501)]
    assert spec.objects_phrase(codes[:1], {}) == "SO-001"
    assert spec.objects_phrase(codes[:3], {}) == "SO-001、SO-002、SO-003"
    assert spec.objects_phrase(codes[:4], {}) == "SO-001、SO-002、SO-003 等 4 个"
    assert spec.objects_phrase(codes, {}) == "SO-001、SO-002、SO-003 等 500 个"
    with english():
        assert spec.objects_phrase(codes[:3], {}) == "SO-001, SO-002, SO-003"
        assert spec.objects_phrase(codes[:4], {}) == "SO-001, SO-002, SO-003 and 1 more"
        assert spec.objects_phrase(codes, {}) == "SO-001, SO-002, SO-003 and 497 more"
        # Objects known by a number, as the runs key them.
        assert spec.objects_phrase([10, 7], {"10": "Messi"}) == "10 (Messi), 7"
    # Put in for the one {objects}, taking nothing in the names for a pattern.
    assert spec.fill("取消{objects}的订单 ", "A$&B（$1）") == "取消A$&B（$1）的订单"
    # The names are those a run's items first give them, by the code as String() writes it.
    result = {
        **RESULT,
        "steps": {
            "s1": {"items": [{"name": "北斗导航农机驾驶仪", "key": "382-000005"}, {"name": "Messi", "key": "10"}]},
            "s2": {"items": [{"name": "北斗", "key": "382-000005"}, {"name": "阿根廷", "key": "arg"}]},
        },
    }
    assert spec.object_name_map(result, ["382-000005", 10, "ARG", "X"]) == {"382-000005": "北斗导航农机驾驶仪", "10": "Messi", "ARG": "阿根廷"}
    assert spec.object_names(result, ["382-000005"]) == ["北斗导航农机驾驶仪", "北斗"]


def test_the_words_of_a_result_say_where_the_script_writes_them():
    result = {
        **RESULT,
        "summary": "梅西少进 2 球后仍夺冠",
        "factors": {**RESULT["factors"], "rows": [{"name": "406电机", "value": 1, "detail": "梅西所在队"}]},
        "steps": {"s1": {"note": "梅西进 8 球", "calc": "8 - 2", "items": [{"name": "梅西", "key": "P-1", "calc": "按场次"}]}},
    }
    assert [(text.where, text.field, text.step, text.text) for text in spec.result_texts(result)] == [
        ("summary", "summary", None, "梅西少进 2 球后仍夺冠"),
        ("headline.label", "headline", None, "可减金额"),
        ("figures[0].label", "figure", None, "物料"),
        ("factors.label", "factors", None, "可减金额"),
        ("factors.rows[0].name", "factors", None, "406电机"),
        ("factors.rows[0].detail", "factors", None, "梅西所在队"),
        ("steps.s1.note", "note", "s1", "梅西进 8 球"),
        ("steps.s1.calc", "calc", "s1", "8 - 2"),
        ("steps.s1.items[0].name", "item", "s1", "梅西"),
        ("steps.s1.items[0].calc", "item", "s1", "按场次"),
    ]
    # The lines of a script that write what names them, by number from 1: the first few.
    code = 'name = "梅西"\nwho = params["objects"]\n# 梅西 scores\nresult = {}'
    assert spec.lines_naming(code, ["梅西"]) == [1, 3]
    assert spec.lines_naming("\n".join(["x = 'ARG'"] * 8), spec.old_words(["ARG"], [])) == [1, 2, 3, 4, 5]
    assert spec.lines_naming("argv = 1", spec.old_words(["ARG"], [])) == []
    # Quoted where it names one: a long text is cut on either side of it.
    long = "甲" * 100 + "梅西" + "乙" * 100
    assert spec.excerpt(long, "梅西") == "…" + "甲" * 60 + "梅西" + "乙" * 60 + "…"
    assert spec.excerpt("梅西" + "乙" * 200, "梅西") == "梅西" + "乙" * 60 + "…"
    assert spec.excerpt("本届梅西共进球 8 个", "梅西") == "本届梅西共进球 8 个"


def test_objects_not_found_go_back_when_none_are_or_the_ai_chose_them_and_are_said_with_the_model():
    param = {**OBJECTS, "default": ["铜", "铝"]}
    back, notes = spec.missing_problems(param, ["铜", "铝"], "产品", bound=False)
    assert back[0].startswith("变更对象 铜、铝 在对象类 产品（product）的 code 中一个也没有找到，查询按 `code IN $objects` 读不到它们的数据")
    assert back[0].endswith("请先用 read_data 查到它们的 code，把 default 改为查到的取值；或修改 object_type 和 key。")
    assert back[0].said == notes[0] == "变更对象 铜、铝 在产品中未找到，结果不含它们的数据"
    back, _ = spec.missing_problems(param, ["铜", "铝"], None, bound=True)
    assert "（product）" in back[0] and "这批对象由提问时给定，不能更换" in back[0]
    # Some found: the AI's own go back; those given with the question are only said.
    back, notes = spec.missing_problems(param, ["铜"], "产品", bound=False)
    assert back[0].startswith("变更对象中的 铜 在对象类 产品（product）的 code 中没有找到") and notes == ["变更对象 铜 在产品中未找到，结果不含它们的数据"]
    assert spec.missing_problems(param, ["铜"], "产品", bound=True) == ([], ["变更对象 铜 在产品中未找到，结果不含它们的数据"])
    assert spec.missing_problems(param, [], "产品", bound=True) == ([], [])
    assert spec.code_key("7") == spec.code_key(7) == spec.code_key(7.0) and spec.code_key("1,200") != spec.code_key(1200)


# ---- values that change with the scenario ---------------------------------------------
# A what-if about the oil price (HTF: no objects), one about a loan rate written to two decimals,
# and the World Cup one about a player's goals, whose objects are left open as well.

HTF_QUESTION = "如果原油价格上涨 20%，下游化工企业利润会下降多少？"
HTF_TEMPLATE = "如果原油价格上涨 {oil_rise}%，下游化工企业利润会下降多少？"
OIL = {"name": "oil_rise", "label": "原油涨幅", "type": "number", "default": 20, "unit": "%"}
VALUE_PARAMS = [
    OIL,
    {"name": "scope", "label": "统计范围", "type": "choice", "default": "全部", "options": ["全部", "上市公司"]},
    {"name": "basis", "label": "测算口径", "type": "text", "default": "按成本占比"},
    {"name": "hedge", "label": "计入套保", "type": "boolean", "default": True},
    {"name": "keep", "label": "逐家处理", "type": "per_object", "default": {}, "options": ["不改", "保留"], "at": "s1"},
    {**OBJECTS, "default": ["C-1"]},
]
HTF_PATH = {
    "steps": [
        {"id": "s1", "label": "原油价格上涨20%", "does": "原油价格上涨 20%，推高原料成本", "kind": "ratio", "types": [], "relations": [], "after": []},
        {"id": "s2", "label": "利润下降", "does": "按成本占比传导到利润", "kind": "amount", "types": [], "relations": [], "after": ["s1"]},
    ]
}
GOALS = {"name": "goals", "label": "少进球数", "type": "number", "default": 2}
MESSI_QUESTION = "如果梅西少进2个球，阿根廷是否还能夺冠"
MESSI_GENERIC = "如果{objects}少进{goals}个球，其所在球队是否还能夺冠"


# The same table as SLOT_TEXTS in the page's model.test.ts: both sides write a value alike.
SLOT_TEXTS = [
    (20, "20"),
    (20.5, "20.5"),
    (0.1 + 0.2, "0.3"),
    (1200, "1200"),
    (20.0, "20"),
    (0.001, "0.001"),
    (0.00005, "0.00005"),
    (1e-5, "0.00001"),
    (1234567890123, "1234567890123"),
    (-3.5, "-3.5"),
    (-5, "-5"),
    ("现货", "现货"),
    ("上市公司", "上市公司"),
    (True, "true"),
]


def test_values_are_filled_as_the_page_fills_them():
    assert [spec.slot_text(value) for value, _ in SLOT_TEXTS] == [text for _, text in SLOT_TEXTS]
    # A whole number is written as it is, given as an int or a float.
    assert spec.slot_text(1234567890123.0) == "1234567890123"
    assert spec.slot_text(10**15) == "1000000000000000"
    assert list(spec.value_params(VALUE_PARAMS)) == ["oil_rise", "scope", "basis"]
    text = "上涨 {oil_rise}%，{scope}，{basis}，{hedge}，{keep}，{objects}，{oil_rse}，{oil_rise}"
    # Only a value parameter's placeholder is filled: the default, or the scenario's value when it gives one.
    assert spec.fill_values(text, VALUE_PARAMS) == "上涨 20%，全部，按成本占比，{hedge}，{keep}，{objects}，{oil_rse}，20"
    assert spec.fill_values(text, VALUE_PARAMS, {"oil_rise": 54.0, "scope": None, "basis": "按产量"}).startswith("上涨 54%，全部，按产量，")
    # A value put in is not read again, even one that writes a placeholder.
    assert spec.fill_values("{basis}{scope}", VALUE_PARAMS, {"basis": "{scope}"}) == "{scope}全部"
    assert spec.blanked(text, VALUE_PARAMS) == "上涨  %， ， ，{hedge}，{keep}，{objects}，{oil_rse}， "
    assert spec.slots_of(text, VALUE_PARAMS) == ["oil_rise", "scope", "basis", "oil_rise"]
    assert spec.bad_slots(text, VALUE_PARAMS, True) == ["hedge", "keep", "oil_rse"]
    assert spec.bad_slots(text, VALUE_PARAMS, False) == ["hedge", "keep", "objects", "oil_rse"]


# The same table as SAME_TEXTS in the page's model.test.ts: both sides compare texts alike.
SAME_TEXTS = [
    ("3.70%", "3.7%", True),
    ("利率 3.70%", "利率3.7%", True),
    ("0.50", "0.5", True),
    ("上调 0.50 个百分点", "上调 0.5 个百分点", True),
    ("20.0", "20", True),
    ("上涨 20.0%", "上涨 20%", True),
    ("1,200", "1200", True),
    ("少卖 1,200 元", "少卖 1200 元", True),
    ("上涨 20％", "上涨 20%", True),
    ("上涨 20 ％", "上涨20%", True),
    ("If oil rises 20 %", "If oil rises 20%", True),
    ("1,200.50 元", "1200.5元", True),
    ("100", "1", False),
    ("100 元", "1 元", False),
    ("3.07", "3.7", False),
    ("上涨 20%", "上涨 30%", False),
    ("上涨 20%", "涨 20%", False),
    ("上涨 20%", "下跌 20%", False),
]


def test_texts_are_the_same_whatever_their_spaces_thousands_and_trailing_zeros():
    assert [spec.same_text(a, b) for a, b, _ in SAME_TEXTS] == [same for _, _, same in SAME_TEXTS]
    # As the page reads them: digits are ASCII ones, and spaces JavaScript's \s.
    assert not spec.same_text("١,٢٠٠ 元", "١٢٠٠ 元")
    assert not spec.same_text("٣.٧٠ 元", "٣.٧ 元")
    assert spec.same_text("上涨\ufeff20%", "上涨20%") and spec.same_text("上涨\u2028 20%", "上涨20%")
    assert not spec.same_text("上涨\x8520%", "上涨20%") and not spec.same_text("上涨\x1f20%", "上涨20%")
    # Numbers are counted the same way.
    assert spec.numbers_of("3.70 与 20.0、1,200 和 100") == {"3.7": 1, "20": 1, "1200": 1, "100": 1}


def test_a_question_template_is_the_question_with_its_values_left_open():
    assert spec.question_template_of(HTF_TEMPLATE, HTF_QUESTION, VALUE_PARAMS) == (HTF_TEMPLATE, [])
    question = "If the price of crude oil rises 20%, how much will the profits of downstream chemical companies fall?"
    template = "If the price of crude oil rises {oil_rise}%, how much will the profits of downstream chemical companies fall?"
    assert spec.question_template_of(f" {template} ", question, VALUE_PARAMS) == (template, [])
    # A rate written to two decimals is the default written to one.
    rate = {"name": "new_rate", "label": "新利率", "type": "number", "default": 3.7, "unit": "%"}
    loan = "如果一年期贷款利率从 3.45% 上调到 3.70%，利息收入增加多少？"
    assert spec.question_template_of("如果一年期贷款利率从 3.45% 上调到 {new_rate}%，利息收入增加多少？", loan, [rate])[1] == []
    # None given, or one that leaves nothing open, is none.
    for given in (None, 3, " ", HTF_QUESTION):
        assert spec.question_template_of(given, HTF_QUESTION, VALUE_PARAMS) == (None, [])


@pytest.mark.parametrize(
    "template, params, said",
    [
        # A share of 0.2 is not the 20% the question writes.
        (HTF_TEMPLATE.replace("oil_rise", "rise"), [{**OIL, "name": "rise", "default": 0.2}], "按默认值填回后为「如果原油价格上涨 0.2%，"),
        (HTF_TEMPLATE.replace("上涨", "涨了"), VALUE_PARAMS, "按默认值填回后为「如果原油价格涨了 20%，"),
        (HTF_TEMPLATE.replace("上涨 {oil_rise}", "上涨 2{oil_rise}"), VALUE_PARAMS, "question_template 中的 {oil_rise} 与数字"),
        (HTF_TEMPLATE.replace("oil_rise", "oil_rse"), VALUE_PARAMS, "question_template 中的 {oil_rse} 不是取值参数的占位符"),
        ("如果原油价格上涨 {oil_rise}%，{hedge}下游化工企业利润会下降多少？", VALUE_PARAMS, "中的 {hedge} 不是取值参数的占位符"),
        ("如果原油价格上涨 {oil_rise}%，{keep}下游化工企业利润会下降多少？", VALUE_PARAMS, "中的 {keep} 不是取值参数的占位符"),
        ("如果原油价格上涨 {oil_rise}%，{objects}利润会下降多少？", VALUE_PARAMS, "中的 {objects} 不是取值参数的占位符"),
    ],
)
def test_a_question_template_that_does_not_give_the_question_back_is_said(template, params, said):
    kept, problems = spec.question_template_of(template, HTF_QUESTION, params)
    assert kept is None and len(problems) == 1 and said in problems[0]
    # Said as a doubt to look at, not a problem held against the model.
    assert not isinstance(problems[0], spec.Problem)


def test_a_number_written_and_left_unmarked_is_a_doubt():
    doubts, ride = spec.value_doubts(HTF_QUESTION, None, HTF_PATH, {}, None, VALUE_PARAMS)
    assert doubts == [
        "用户问题写着 20，是参数「原油涨幅」（oil_rise）的默认值，但没有写成 {oil_rise}：切换到其他方案时，这里不会随之改变。"
        "若这个数就是该参数的取值，请在 question_template 中把它写成 {oil_rise}；若只是数值相同（如编码、序号或另一个量），不必修改。",
        "第 01 步「原油价格上涨20%」写着 20，是参数「原油涨幅」（oil_rise）的默认值，但没有写成 {oil_rise}：切换到其他方案时，这里不会随之改变。"
        "若这个数就是该参数的取值，请在 path_text 中把它写成 {oil_rise}；若只是数值相同（如编码、序号或另一个量），不必修改。",
    ]
    assert ride == []
    # Marked in the question and both fields of the step, nothing is doubted.
    opened = {"s1": {"label": "原油价格上涨{oil_rise}%", "does": "原油价格上涨 {oil_rise}%，推高原料成本"}}
    assert spec.value_doubts(HTF_QUESTION, HTF_TEMPLATE, HTF_PATH, opened, None, VALUE_PARAMS) == ([], [])
    # Only the field marked is: the other still writes it.
    doubts, _ = spec.value_doubts(HTF_QUESTION, HTF_TEMPLATE, HTF_PATH, {"s1": {"label": opened["s1"]["label"]}}, None, VALUE_PARAMS)
    assert len(doubts) == 1 and doubts[0].startswith("第 01 步「原油价格上涨20%」写着 20")
    # The numbers of codes are not values: SO-1 and P-64077 with defaults 1 and 64077.
    codes = [{"name": "delay", "label": "延期", "type": "number", "default": 1}, {"name": "line", "label": "产线", "type": "number", "default": 64077}]
    assert spec.value_doubts("如果 SO-1 改到 P-64077 生产，交付会晚几天？", None, HTF_PATH, {}, None, codes) == ([], [])
    # A choice or a text is never doubted.
    scope = "如果全部企业的原油成本按成本占比计算，利润会下降多少？"
    assert spec.value_doubts(scope, None, {"steps": HTF_PATH["steps"][1:]}, {}, None, VALUE_PARAMS[1:3]) == ([], [])
    # Line 7 stopped for 7 days: the same number twice only goes with a try that goes back anyway.
    days = {"name": "days", "label": "停产天数", "type": "number", "default": 7}
    question = "如果 7 号产线停产 7 天，交付会少多少？"
    doubts, ride = spec.value_doubts(question, "如果 7 号产线停产 {days} 天，交付会少多少？", {"steps": []}, {}, None, [days])
    assert doubts == [] and len(ride) == 1 and ride[0].startswith("用户问题中的 7 是参数 days 的默认值")
    # So do two parameters marked with the same default.
    both = [days, {**days, "name": "repair", "label": "检修天数"}]
    _, ride = spec.value_doubts("如果停产 7 天、检修 7 天，交付会少多少？", "如果停产 {days} 天、检修 {repair} 天，交付会少多少？", {"steps": []}, {}, None, both)
    assert len(ride) == 1 and "参数 days、repair 的默认值" in ride[0]


def test_a_generic_with_values_is_checked_with_its_defaults_filled_in():
    words = spec.old_words(["P-14758"], ["Lionel Messi", "梅西"])

    def held(generic, params=(GOALS,), question=MESSI_QUESTION, words=words, values=True):
        return spec.texts_problems(generic, TEXT_PATH, list(params), [], [question], words, values=values)

    assert held(MESSI_GENERIC).generic == MESSI_GENERIC and held(MESSI_GENERIC).problems == []
    # A default the question does not write goes back as a number it does not.
    wrong = held(MESSI_GENERIC, [{**GOALS, "default": 3}])
    assert wrong.generic is None and "generic 中的数字 3 不在用户问题中" in wrong.problems[0]
    # The digits of a placeholder's name are no number of it.
    rise = {"name": "rise_2025", "label": "涨幅", "type": "number", "default": 10}
    assert held("如果{objects}涨价 {rise_2025}%，利润少多少？", [rise], "如果 A1 涨价 10%，利润少多少？", []).problems == []
    # A line coded 120 stopped for 120 days: the value put in is not the code.
    days = {"name": "days", "label": "停产天数", "type": "number", "default": 120}
    line = held("如果{objects}停产{days}天，交付会少多少？", [days], "如果 120 号产线停产 120 天，交付会少多少？", spec.old_words(["120"], []))
    assert line.generic and line.problems == []
    # What the question calls the objects is read against it with its values put in.
    assert spec.called_in(MESSI_QUESTION, spec.fill_values(MESSI_GENERIC, [GOALS])) == "梅西"
    # A rate the question writes as 3.70 is the default 3.7, no number added.
    rate = {"name": "new_rate", "label": "新利率", "type": "number", "default": 3.7}
    loan = "如果 A 银行的一年期贷款利率从 3.45% 上调到 3.70%，利息收入增加多少？"
    assert held("如果{objects}的一年期贷款利率从 3.45% 上调到 {new_rate}%，利息收入增加多少？", [rate], loan, []).problems == []
    # A generic whose placeholders are not the question template's is kept, with one doubt.
    plain = "如果{objects}少进2个球，其所在球队是否还能夺冠"
    assert held(plain).generic == plain
    doubts, _ = spec.value_doubts(MESSI_QUESTION, "如果梅西少进{goals}个球，阿根廷是否还能夺冠", TEXT_PATH, {}, plain, [GOALS])
    assert doubts == ["generic 写的参数占位符（无）与 question_template（{goals}）不同。若缺少的取值正是圈定变更对象的条件（如「前 10 名客户」中的 10），保持原样即可；否则请在 generic 中写成同样的占位符。"]
    # A placeholder of no value parameter goes back; without values, any but {objects} does.
    assert "generic 中的 {goal} 不是取值参数的占位符" in held(MESSI_GENERIC.replace("goals", "goal")).problems[0]
    off = held(MESSI_GENERIC, values=False)
    assert off.generic is None and len(off.problems) == 1 and off.problems[0].startswith("generic 中的 {goals} 页面不会填入，会原样显示")


def test_steps_written_again_may_leave_their_values_open():
    label = "原油价格上涨{oil_rise}%"
    # Without objects, only fields with placeholders are taken, and the path keeps its words.
    texted, rejected, taken = spec.path_with_text(HTF_PATH, HTF_PATH, {"s1": {"label": label, "does": "原料成本随之上升"}}, (), [OIL], exact=True)
    assert rejected == [] and texted == HTF_PATH and taken == {"s1": {"label": label}}
    # Words changed with the values are not taken.
    _, rejected, taken = spec.path_with_text(HTF_PATH, HTF_PATH, {"s1": {"label": "油价涨{oil_rise}%"}}, (), [OIL], exact=True)
    assert taken == {} and rejected == ["path_text 中步骤 s1 的改写未采用，该步保留原文：模型没有 objects 参数，path_text 只把参数取值写成 {参数名}，按默认值填回后须与该步原文一致（比较时忽略空白、千分位和小数末尾的 0）"]
    for wrong, why in (("原油价格上涨2{oil_rise}%", "与数字"), ("原油价格上涨{oil_rse}%", "不是取值参数的占位符"), ("原油价格上涨{objects}", "不写 {objects}")):
        _, rejected, taken = spec.path_with_text(HTF_PATH, HTF_PATH, {"s1": {"label": wrong}}, (), [OIL], exact=True)
        assert taken == {} and why in rejected[0], wrong
    # The templates: the path as shown with the defaults, and the fields left open.
    written = {"s1": {"label": label}}
    assert spec.path_templates(HTF_PATH, HTF_PATH, written, [OIL], True) == (HTF_PATH, {"s1": {"label": label}})
    # A parameter renamed leaves the field as it was first, and it is forgotten.
    assert spec.path_templates(HTF_PATH, HTF_PATH, written, [{**OIL, "name": "crude_rise"}], True) == (HTF_PATH, {})
    assert written == {}
    # With objects, a step written for any of them leaves its value open as well.
    for_any = "所选企业的原油成本上涨{oil_rise}%"
    words = spec.old_words(["C-1"], ["中石化"])
    texted, rejected, taken = spec.path_with_text(HTF_PATH, HTF_PATH, {"s1": {"label": for_any}}, words, [OIL])
    assert rejected == [] and texted["steps"][0]["label"] == "所选企业的原油成本上涨20%"
    shown, templates = spec.path_templates(texted, HTF_PATH, taken, [OIL], False)
    assert shown["steps"][0]["label"] == "所选企业的原油成本上涨20%" and templates == {"s1": {"label": for_any}}
    # Its objects parameter dropped later, that wording is not the step's: dropped as well.
    shown, templates = spec.path_templates(texted, HTF_PATH, taken, [OIL], True)
    assert shown["steps"][0]["label"] == "原油价格上涨20%" and templates == {} and taken == {}
    # Its default changed later, the step would write a number it did not: dropped as well.
    written = {"s1": {"label": for_any}}
    shown, templates = spec.path_templates(texted, HTF_PATH, written, [{**OIL, "default": 30}], False)
    assert shown["steps"][0]["label"] == "原油价格上涨20%" and templates == {} and written == {}
    # A value written for one that names the objects built for is not taken.
    _, rejected, _ = spec.path_with_text(HTF_PATH, HTF_PATH, {"s1": {"label": "中石化的原油成本上涨{oil_rise}%"}}, words, [OIL])
    assert "仍写着这批对象（中石化）" in rejected[0]
    # Where the page fills in no value, one is written out, whatever parameter it is of.
    _, rejected, taken = spec.path_with_text(HTF_PATH, HTF_PATH, {"s1": {"label": for_any}}, words)
    assert taken == {} and rejected == [
        "path_text 中步骤 s1 的改写未采用，该步保留原文：{oil_rise} 页面不会填入，会原样显示：参数取值照该步原文写出，不写花括号标记"
    ]


def test_value_placeholders_in_labels_hints_and_definitions_go_back():
    params = [{**OIL, "hint": "{oil_rise} 表示上涨幅度"}, VALUE_PARAMS[1]]
    held = spec.texts_problems(None, HTF_PATH, params, ["按 {oil_rise}% 计算", "只算上市公司"], [HTF_QUESTION], [], objects=False, values=True)
    assert held.generic is None and len(held.problems) == 1
    assert held.problems[0].startswith("参数 oil_rise、口径第 1 条写了取值占位符（{oil_rise}）：参数的 label、hint 和口径对每个方案都成立")
    assert held.problems[0].said == "参数 oil_rise、口径第 1 条写着取值占位符，页面会原样显示"
    # Without values the page is not asked for them, and nothing of the generic is read without objects.
    assert spec.texts_problems("x", HTF_PATH, params, ["按 {oil_rise}% 计算"], [HTF_QUESTION], [], objects=False).problems == []


# ---- asked again of a model without a question for any objects ----------------------------------

OIL_ASKED = "如果原油价格上涨 20%，哪些产业环节受影响最大？"
AGAIN = "沿用 #2，对铜做同样的推演"


def test_a_generic_writes_no_card_number_the_question_it_is_written_from_does_not():
    card = wi.text("spec.texts.generic_card", cards="#2")
    # Written from the words asking again, it is the instruction, not a question.
    assert card in spec.generic_problems("沿用 #2，对{objects}做同样的推演", [], [AGAIN, "", OIL_ASKED], [], cards=[OIL_ASKED])
    for written in ("沿用 ＃２，对{objects}做同样的推演", "沿用 # 2，对{objects}做同样的推演"):
        assert card in spec.generic_problems(written, [], [AGAIN], [], cards=[OIL_ASKED])
    # One its own question writes is part of it (#3 产线); one it adds is not.
    assert spec.generic_problems("如果{objects}改由 #3 产线生产，交付会少多少？", [], ["如果 A1 改由 #3 产线生产，交付会少多少？"], []) == []
    assert spec.generic_problems("如果{objects}停产 30 天（#27），交付会少多少？", [], ["如果 A1 停产 30 天，交付会少多少？"], []) == [
        wi.text("spec.texts.generic_card", cards="#27")
    ]


def test_the_literals_a_model_built_on_picked_its_objects_by_and_its_question_writes_are_those_the_new_queries_drop():
    before = [
        "MATCH (c:commodity) WHERE c.name CONTAINS '原油' OR c.aliases CONTAINS \"原油\" RETURN c.id AS id",
        "MATCH (o:orders) WHERE o.state = 'Open' AND t.team = 'ARG' AND o.status <> '已交付' AND o.year = '2024' RETURN o.id AS id",
    ]
    now = ["MATCH (c:commodity) WHERE c.id IN $objects RETURN c.id AS id", "MATCH (o:orders) WHERE o.state = 'open' AND o.year = 2024 RETURN o.id"]
    question = "如果原油价格上涨 20%，2024 年还没交付的 open orders 会少多少？"
    # 原油 (in either quote) only; Open and 2024 the new queries still write, in any case or unquoted;
    # ARG the question does not write, nor 已交付 (还没交付 is not it).
    assert spec.literals_dropped(before, now, question, "orders") == []
    assert spec.literals_dropped(before, ["result = {}"], question, "orders") == ["2024", "Open"]
    assert spec.literals_dropped(before, now, question, "commodity") == ["原油"]
    # A value moved into a parameter of the new model has not been dropped.
    assert spec.literals_dropped(before, ["result = {}"], question, "orders", [2024, "OPEN"]) == []
    # In English, a name is found in any case; a code of digits the question lists, each.
    oil = ["MATCH (c:commodity) WHERE c.name = 'Crude Oil' RETURN c"]
    assert spec.literals_dropped(oil, [], "If crude oil prices rise 20%?", "commodity") == ["Crude Oil"]
    codes = ["MATCH (p:product) WHERE p.code IN ['382-000005', '526-000001'] RETURN p"]
    assert spec.literals_dropped(codes, [], "如果 382-000005、526-000001 这两个产品取消？", "product") == ["382-000005", "526-000001"]


@pytest.mark.parametrize(
    "query, object_type, question, literals",
    [
        # A condition on other nodes the question sets is no word for its objects, however the new
        # model writes it: the sales order's status, the order's channel.
        (
            "MATCH (p:product)<-[:of]-(s:so) WHERE p.code = '382-000005' AND s.status = '未交付' RETURN p.code",
            "product",
            "如果 382-000005 未交付的订单全部取消，在途采购最多能少买多少？",
            ["382-000005"],
        ),
        (
            "MATCH (o:order)-[:at]->(s:store) WHERE o.channel = '线上' AND s.region='华东' RETURN o",
            "store",
            "如果华东区的门店停业7天，线上订单会增加多少？",
            ["华东"],
        ),
        (
            "MATCH (p:product)<-[:of]-(o:orders) WHERE o.status = 'Open' AND p.code = 'P-100' RETURN o",
            "product",
            "What if the open orders for P-100 were all cancelled?",
            ["P-100"],
        ),
        # The properties a node of the type is matched with, a label in backticks, a condition in
        # parentheses with an OR, and one written the other way round are its objects' as well.
        ("MATCH (c:commodity {name:'原油'})-[:into]->(s:segment) RETURN s", "commodity", "如果原油价格上涨 20%？", ["原油"]),
        (
            "MATCH (c:`commodity`) WHERE (c.name CONTAINS '原油' OR c.aliases CONTAINS '原油') RETURN c",
            "commodity",
            "如果原油价格上涨 20%？",
            ["原油"],
        ),
        ("MATCH (c:commodity) WHERE 'Crude Oil' = c.name RETURN c", "commodity", "If crude oil prices rose 20%?", ["Crude Oil"]),
        # Not of a type no node of the query is, nor without one.
        ("MATCH (c:commodity) WHERE c.name = '原油' RETURN c", "commodity_link", "如果原油价格上涨 20%？", []),
        ("MATCH (c:commodity) WHERE c.name = '原油' RETURN c", None, "如果原油价格上涨 20%？", []),
    ],
    ids=["status_of_orders", "channel_of_orders", "open_orders_en", "matched_with", "backticks_or", "other_way_round", "other_type", "no_type"],
)
def test_only_what_a_query_built_on_compares_a_property_of_its_objects_type_with_is_a_word_for_them(query, object_type, question, literals):
    now = ["MATCH (n) WHERE n.id IN $objects RETURN n", "result = {}"]
    assert spec.literals_dropped([query], now, question, object_type) == literals


def test_a_generic_writing_a_values_default_without_its_placeholder_is_a_doubt_when_asked_again():
    rise = {"name": "rise", "label": "价格上涨幅度", "type": "number", "default": 20}
    generic = "如果{objects}价格上涨 20%，哪些产业环节受影响最大？"
    unmarked = wi.text("spec.values.unmarked", where=wi.text("spec.values.generic"), value="20", label="价格上涨幅度", name="rise", field="generic")
    # Asked again, the person's words have no value to leave open: the generic is the question.
    assert spec.value_doubts(AGAIN, None, {"steps": []}, {}, generic, [rise], reused=True) == ([unmarked], [])
    assert spec.value_doubts(AGAIN, None, {"steps": []}, {}, generic.replace("20", "{rise}"), [rise], reused=True) == ([], [])
    # Asked afresh, or with its question's template, the question's own doubt says it.
    assert spec.value_doubts(AGAIN, None, {"steps": []}, {}, generic, [rise]) == ([], [])
    template = "如果铜价格上涨 {rise}%，哪些产业环节受影响最大？"
    assert unmarked not in spec.value_doubts(AGAIN, template, {"steps": []}, {}, generic, [rise], reused=True)[0]


def test_params_sent_as_json_text_are_read_back():
    as_text = json.dumps(PARAMS, ensure_ascii=False)
    assert spec.params_of(as_text) == PARAMS
    assert spec.params_of([json.dumps(PARAMS[0], ensure_ascii=False), *PARAMS[1:]]) == PARAMS
    assert spec.param_problems(spec.params_of(as_text)) == []
    # Anything else is left for param_problems to say.
    assert spec.params_of("不是 JSON") == "不是 JSON"
    assert spec.params_of("[不完整") == "[不完整"
    assert spec.params_of(None) is None


def test_a_param_that_is_no_object_or_names_none_is_said_by_where_it_is():
    assert spec.param_problems([PARAMS[0], "share", {**PARAMS[0], "name": ""}]) == [
        "第 2 个参数须为对象，含 name、label、type、default。",
        "第 3 个参数缺少 name（简短的标识符）。",
    ]
    assert spec.param_problems([{k: v for k, v in PARAMS[0].items() if k != "name"}]) == ["第 1 个参数缺少 name（简短的标识符）。"]


@pytest.mark.parametrize(
    ("said", "why"),
    [
        ({"is_settled": True, "reason": " 比赛已经结束，结果不会再改变 "}, "比赛已经结束，结果不会再改变"),
        ('{"is_settled": true, "reason": "比赛已经结束"}', "比赛已经结束"),
        # Why it is not settled is not taken for why it is.
        ({"is_settled": False, "reason": "订单还没交付，结果未定"}, None),
        ("订单还没交付，结果未定，因此按假设推演", None),
        ({"is_settled": "true", "reason": "比赛已经结束"}, None),
        ({"is_settled": True, "reason": ""}, None),
        (None, None),
    ],
)
def test_a_change_is_taken_as_settled_only_when_a_tool_call_says_so_outright_with_why(said, why):
    assert spec.settled_said(said) == why
