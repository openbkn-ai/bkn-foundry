"""The shapes and checks of a what-if's generation: the path, the parameters, the queries and the result."""

import pytest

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
