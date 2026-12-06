"""The checks and figures of a what-if game, port of the page's rules.test.ts."""

import re

from app.core.whatif.game.rules import (
    Expect,
    branch_at,
    changed_objects,
    extend_path,
    factor_key,
    fees_at,
    figs_of,
    joint_p,
    leaves_of,
    limits_at,
    needs_of,
    net_of,
    objects_of,
    role_at_of,
    planned_theme,
    roles_problems,
    round_problems,
    rounds_of,
    scenario_fees_at,
    setup_of,
    stack_values,
)

# Mode 1 as the supply-chain example has it: a cut ratio, an optional stock switch, and which
# materials' purchase orders are kept, object by object, on step s5.
MODEL = {
    "question": "取消三个型号的订单",
    "queries": {"po": "MATCH (p) RETURN p"},
    "code": "",
    "params": [
        {"name": "ratio", "label": "取消比例", "type": "number", "default": 100, "min": 0, "max": 100, "at": "s1"},
        {"name": "use_stock", "label": "先用库存", "type": "boolean", "default": False, "at": "s4"},
        {"name": "keep", "label": "保留不减", "type": "per_object", "default": {}, "options": ["不改", "保留不减", "减一半"], "at": "s5"},
    ],
    "assumptions": [],
    "path": {
        "steps": [
            {"id": "s1", "label": "取消订单", "does": "", "types": [], "relations": [], "after": []},
            {"id": "s4", "label": "库存抵减", "does": "", "types": [], "relations": [], "after": ["s1"], "optional": True},
            {"id": "s5", "label": "可减在途", "does": "", "types": [], "relations": [], "after": ["s4"]},
        ]
    },
    "builtAt": 1,
}


def result(ky, qx):
    return {
        "headline": {"label": "可减金额", "value": ky + qx, "unit": "元"},
        "figures": [],
        "factors": {"label": "物料", "unit": "元", "rows": [{"name": "791-000001 406电机", "value": ky}]},
        "steps": {
            "s5": {
                "value": ky + qx,
                "unit": "元",
                "items": [
                    {"key": "791-000001", "name": "406电机", "value": ky},
                    {"key": "972-000859", "name": "定位模块", "value": qx},
                ],
            }
        },
    }


DATA = {"po": [{"supplier": "SUP-JJ", "name": "济佶科亚"}, {"supplier": "SUP-QX"}]}


def setup():
    return setup_of(MODEL, {"ratio": 100, "use_stock": False, "keep": {}}, result(50_000, 9_240), DATA)


ROLES = {
    "basis": "按可减金额挑供应商",
    "roles": [
        {"id": "me", "name": "我方", "kind": "self", "goal": "多减", "levers": [{"param": "ratio"}]},
        {
            "id": "jj",
            "name": "济佶科亚",
            "kind": "party",
            "object": {"key": "SUP-JJ"},
            "covers": [{"step": "s5", "key": "791-000001"}],
            "levers": [{"param": "keep", "keys": ["791-000001"]}],
            "goal": "保住订单",
        },
    ],
}


def card(cid, parent, p, changes=None, rnd=1):
    return {
        "id": cid,
        "round": rnd,
        "parent": parent,
        "title": cid,
        "p": p,
        "moves": [{"role": "jj", "text": "…"}],
        "changes": changes or {},
        "needs": [],
        "why": [{"ai": "-"}],
        "values": {},
    }


def record(cards=()):
    return {
        "question": "",
        "modelName": "m",
        "status": "running",
        "startedAt": 0,
        "elapsedMs": 0,
        "today": "2026-11-30",
        "base": {"label": "可减金额", "value": 59_240, "unit": "元"},
        "roles": ROLES,
        "roleAt": {},
        "baseFigs": {},
        "rounds": [
            {
                "round": n,
                "label": "",
                "theme": "",
                "from": "",
                "to": "",
                "parent": next((c["parent"] for c in cards if c["round"] == n), ""),
                "cards": [c["id"] for c in cards if c["round"] == n],
            }
            for n in (1, 2, 3)
            if any(c["round"] == n for c in cards)
        ],
        "cards": {c["id"]: c for c in cards},
        "names": {},
        "stats": {"calls": 0, "inputTokens": 0, "outputTokens": 0, "reads": 0},
        "rejects": [],
        "log": [],
    }


ROUND1 = Expect(1, "root", "2026-11-30")


def submit(cards):
    return {"round": 1, "parent": "root", "from": "2026-12-01", "to": "2026-12-14", "label": "第 1 轮", "theme": "", "cards": cards}


def problems_text(items):
    return "\n".join(items)


def test_objects_of_and_factor_key():
    objects = objects_of(result(50_000, 9_240))
    assert objects["s5"]["972-000859"] == {"name": "定位模块", "value": 9_240, "unit": "元"}
    assert objects["factors"]["791-000001"]["value"] == 50_000
    assert factor_key({"name": "定位模块（972-000859）", "value": 1}) == "972-000859"
    assert factor_key({"name": "定位模块", "value": 1}) is None


def test_roles_pass_when_objects_were_read_and_levers_exist():
    assert roles_problems(setup(), ROLES) == []


def test_roles_refuse_a_way_of_counting_an_unread_object_and_covers_outside_the_result():
    text = problems_text(
        roles_problems(
            setup(),
            {
                "basis": "x",
                "roles": [
                    {
                        "id": "jj",
                        "name": "济佶科亚",
                        "kind": "party",
                        "object": {"key": "SUP-NOPE"},
                        "covers": [{"step": "s5", "key": "000-000000"}],
                        "levers": [{"param": "use_stock"}],
                    }
                ],
            },
        )
    )
    assert "SUP-NOPE」未读取过" in text
    assert re.search(r"covers .* 不在方案结果", text)
    assert "口径开关" in text


def test_rounds_set_out_by_the_question_are_played_and_held_to_their_limits():
    assert roles_problems(setup(), {**ROLES, "rounds": ["小组赛", "16 强", "1/4 决赛", "半决赛"]}) == []
    record = {"roles": {**ROLES, "rounds": ["小组赛", "淘汰赛"]}}
    assert rounds_of(record) == 2
    assert planned_theme(record, 2) == "淘汰赛" and planned_theme(record, 3) is None
    # Not set out: the default number of rounds, with no theme asked for.
    assert rounds_of({"roles": ROLES}) == 3 and planned_theme({"roles": ROLES}, 1) is None
    assert problems_text(roles_problems(setup(), {**ROLES, "rounds": ["第 1 阶段"] * 7})) == "rounds 须为 1 到 6 个主题"
    assert problems_text(roles_problems(setup(), {**ROLES, "rounds": []})) == "rounds 须为 1 到 6 个主题"
    assert "不超过 20 个字" in problems_text(roles_problems(setup(), {**ROLES, "rounds": ["小组赛", " "]}))


def test_limits_on_the_figure_or_a_fee_pass_and_unusable_ones_are_sent_back():
    limits = [{"label": "实减底线", "of": "figure", "min": 75_000}, {"label": "取消费上限", "of": "fee", "max": 20}]
    assert roles_problems(setup(), {**ROLES, "limits": limits}) == []
    text = problems_text(
        roles_problems(
            setup(),
            {
                **ROLES,
                "limits": [
                    {"label": "", "of": "figure", "min": 1},
                    {"label": "x", "of": "margin", "max": 1},
                    {"label": "y", "of": "figure"},
                    {"label": "z", "of": "figure", "min": 10, "max": 5},
                ],
            },
        )
    )
    assert "第 1 条 须包含 label" in text
    assert "第 2 条 的 of 只能为 figure" in text
    assert "第 3 条 须填写 min 或 max" in text
    assert "第 4 条 的 min 不能大于 max" in text


def test_limits_at_checks_the_figure_net_of_fees_and_the_highest_rate_paid():
    def fee(rate):
        return [{"role": "jj", "rate": rate, "label": "取消费"}]

    r = {
        **record(
            [
                {**card("a", "root", 0.5), "fees": fee(25), "value": 80_000, "figs": {"jj": 40_000}},
                {**card("b", "root", 0.5), "value": 70_000, "figs": {"jj": 20_000}},
            ]
        ),
        "roleAt": {"jj": {"step": "s5", "keys": ["791-000001"], "unit": "元"}},
        "roles": {
            **ROLES,
            "limits": [{"label": "实减底线", "of": "figure", "min": 75_000}, {"label": "取消费上限", "of": "fee", "max": 20}],
        },
    }

    def view(checks):
        return [{k: c[k] for k in ("held", "side", "by", "value")} for c in checks]

    # a: 80,000 − 25 % of 40,000 = 70,000, 5,000 short; its rate is over the cap.
    assert view(limits_at(r, "a")) == [
        {"held": False, "side": "min", "by": 5_000, "value": 70_000},
        {"held": False, "side": "max", "by": 5, "value": 25},
    ]
    assert [c["held"] for c in limits_at(r, "b")] == [False, True]
    # The start keeps to both, with what it has to spare.
    start = limits_at({**r, "base": {**r["base"], "value": 85_000}}, "root")
    assert [(c["held"], c["by"] if i == 0 else c["value"]) for i, c in enumerate(start)] == [(True, 10_000), (True, 0)]
    # None asked for, none checked.
    assert limits_at(record(), "root") == []


def test_round_passes_when_cards_change_only_what_their_movers_may():
    ok = submit(
        [
            {**card("a", "root", 0.6, {"keep": {"791-000001": "保留不减"}}), "moves": [{"role": "jj", "text": "不同意"}]},
            {**card("b", "root", 0.4, {"ratio": 50}), "moves": [{"role": "me", "text": "只取消一半"}]},
        ]
    )
    assert round_problems(setup(), record(), ROUND1, ok) == []


def test_round_sent_back_for_odds_money_a_switch_and_another_sides_setting():
    bad = submit([{**card("a", "root", 0.5, {"use_stock": True}), "title": "实减 ¥80,000"}, card("b", "root", 0.3, {"ratio": 50})])
    text = problems_text(round_problems(setup(), record(), ROUND1, bad))
    assert "可能性之和为 0.80" in text
    assert "标题不得写金额" in text
    assert "use_stock 是口径开关" in text
    assert "ratio 不在本卡片中采取应对举措的角色" in text


OBJECTS = {
    "name": "objects", "label": "变更的产品", "type": "objects", "object_type": "product", "key": "code",
    "default": ["382-000001"], "at": "s4",
}


def objects_setup():
    model = {**MODEL, "params": [*MODEL["params"], OBJECTS]}
    values = {"ratio": 100, "use_stock": False, "keep": {}, "objects": ["382-000001", "382-000002"]}
    return setup_of(model, values, result(50_000, 9_240), DATA)


def test_the_objects_a_game_is_played_for_are_fixed_and_said_to_be_not_a_switch():
    setup = objects_setup()
    # Even on an optional step, the objects are fixed, not a way of counting.
    assert setup.fixed == {"objects"} and setup.locked == {"use_stock"}
    roles = {**ROLES, "roles": [{**ROLES["roles"][0], "levers": [{"param": "ratio"}, {"param": "objects"}]}, ROLES["roles"][1]]}
    said = problems_text(roles_problems(setup, roles))
    assert said == "角色 me 的 levers 不得包含 objects：变更对象在本次推演中固定，任何一方都不能改"
    changed = submit(
        [
            {**card("a", "root", 0.5, {"objects": ["382-000009"]}), "moves": [{"role": "me", "text": "换一批"}]},
            card("b", "root", 0.5),
        ]
    )
    said = problems_text(round_problems(setup, record(), ROUND1, changed))
    assert said == "卡片 a：参数 objects 为变更对象：变更对象在本次推演中固定，任何一方都不能改"
    assert "口径开关" not in said


def test_round_refuses_a_per_object_change_on_an_object_the_mover_cannot_touch():
    bad = submit([card("a", "root", 0.5, {"keep": {"972-000859": "保留不减"}}), card("b", "root", 0.5)])
    assert re.search(r"972-000859.*不在本卡片中采取应对举措的角色可调整的范围内", problems_text(round_problems(setup(), record(), ROUND1, bad)))


def test_round_is_held_to_the_round_and_parent_the_page_waits_for_after_the_last_one():
    text = problems_text(
        round_problems(
            setup(), record(), Expect(2, "a", "2026-12-14"), submit([card("x", "root", 0.5), card("y", "root", 0.5)])
        )
    )
    assert "round 须为 2" in text
    assert "parent 须为 a" in text
    assert "from 须在 2026-12-14 之后" in text


def test_round_needs_between_two_and_four_cards_and_a_reason_for_each():
    assert round_problems(setup(), record(), ROUND1, submit([card("a", "root", 1)]))[-1] == "每轮须有 2–4 张卡片"
    nowhy = {**card("a", "root", 0.5), "why": []}
    assert "卡片 a 须至少包含一条理由（why）" in round_problems(setup(), record(), ROUND1, submit([nowhy, card("b", "root", 0.5)]))
    unread = {**card("a", "root", 0.5), "why": [{"ref": "NOPE-1", "text": "x"}]}
    assert "未读取过的「NOPE-1」" in problems_text(round_problems(setup(), record(), ROUND1, submit([unread, card("b", "root", 0.5)])))


def need(**extra):
    return {"name": "cancel_fee_rate", "label": "取消费比例", "type": "number", "step": "s5", "value": 10, "what": "按取消金额收取消费", **extra}


def with_needs(needs):
    return submit([{**card("a", "root", 0.5), "needs": needs}, card("b", "root", 0.5)])


def test_a_need_named_as_a_setting_mode_1_lacks_passes():
    assert round_problems(setup(), record(), ROUND1, with_needs([need()])) == []


def test_needs_sent_back_for_no_name_an_existing_one_unknown_kind_or_step_and_unread_objects():
    text = problems_text(
        round_problems(
            setup(),
            record(),
            ROUND1,
            with_needs(
                [
                    need(name="取消费"),
                    need(name="ratio"),
                    need(name="fee_kind", type="text"),
                    need(name="fee_at", step="s9", keys=["000-NOPE"]),
                    need(name="fee_label", label=""),
                ]
            ),
        )
    )
    assert "name 须为英文小写加下划线" in text
    assert "ratio 为模型已有的参数，请通过 changes 调整" in text
    assert "type 只能为" in text
    assert "step 须为分析路径中的步骤" in text
    assert 'keys ["000-NOPE"] 未读取过' in text
    assert "须填写 label" in text


def test_a_setting_named_before_keeps_the_kind_it_was_named_with():
    before = record([{**card("a", "root", 1), "needs": [need(type="number")]}])
    nxt = Expect(2, "a", "2026-12-14")
    data = {
        **submit([{**card("x", "a", 0.5), "needs": [need(type="boolean")]}, card("y", "a", 0.5)]),
        "round": 2,
        "parent": "a",
        "from": "2026-12-15",
        "to": "2026-12-31",
    }
    assert "此前为 number，同一参数的 type 须保持一致" in problems_text(round_problems(setup(), before, nxt, data))


def test_needs_of_gathers_by_setting_the_most_asked_for_first_with_each_cards_value():
    fee = {"name": "cancel_fee_rate", "label": "取消费比例", "type": "number", "what": "收取消费"}
    delay = {"name": "delay_days", "label": "延期天数", "type": "number", "what": "改期", "keys": ["791-000001"]}
    r = record(
        [
            {**card("a", "root", 0.5), "needs": [{**fee, "value": 10}, delay]},
            {**card("b", "root", 0.5), "needs": [{**fee, "value": 20, "what": "要补偿"}]},
        ]
    )
    listed = needs_of(r)
    assert [item["name"] for item in listed] == ["cancel_fee_rate", "delay_days"]
    assert listed[0]["cards"] == [
        {"id": "a", "what": "收取消费", "value": 10},
        {"id": "b", "what": "要补偿", "value": 20},
    ]
    assert listed[1]["keys"] == ["791-000001"]


def test_stack_values_stacks_a_paths_changes_object_by_object_for_a_per_object_setting():
    cards = {
        "a": card("a", "root", 1, {"keep": {"791-000001": "保留不减"}}),
        "b": card("b", "a", 1, {"keep": {"972-000859": "减一半"}, "ratio": 80}, 2),
    }
    s = setup()
    assert stack_values(s, cards, ["a", "b"], {"keep": {"791-000001": "不改"}}) == {
        "ratio": 80,
        "use_stock": False,
        "keep": {"791-000001": "不改", "972-000859": "减一半"},
    }
    # The scenario's own values are not touched.
    assert s.values["keep"] == {}


def test_changed_objects_role_at_and_figs_tell_the_objects_that_moved_and_each_sides_figure():
    s = setup()
    assert changed_objects(s, result(0, 9_240)) == [
        {"key": "791-000001", "name": "406电机", "step": "s5", "before": 50_000, "after": 0, "unit": "元"}
    ]
    at = role_at_of(s, ROLES["roles"])
    assert at == {"jj": {"step": "s5", "keys": ["791-000001"], "unit": "元"}}
    assert figs_of(at, objects_of(result(25_000, 9_240))) == {"jj": 25_000}


TREE = [
    card("a", "root", 0.6),
    card("b", "root", 0.4),
    card("c", "a", 0.7, {}, 2),
    card("d", "a", 0.3, {}, 2),
    card("e", "b", 1, {}, 2),
]


def test_tree_follows_the_cards_played_further_else_the_likeliest():
    r = record(TREE)
    assert extend_path(r, []) == ["a", "c"]
    assert extend_path(r, ["b"]) == ["b", "e"]
    assert abs(joint_p(r["cards"], "d") - 0.18) < 1e-9
    assert [leaf["id"] for leaf in leaves_of(r)] == ["c", "e", "d"]


def test_tree_shows_a_rounds_cards_on_the_paths_branch_and_folds_the_others():
    r = record(TREE)
    assert branch_at(r, ["a", "c"], 1) == {"after": "root", "ids": ["a", "b"], "folded": [], "open": None}
    assert branch_at(r, ["a", "c"], 2) == {"after": "a", "ids": ["c", "d"], "folded": ["e"], "open": "e"}
    # Picking b shows what follows it; of the folded, the likeliest whole path opens.
    assert branch_at(r, ["b", "e"], 2) == {"after": "b", "ids": ["e"], "folded": ["c", "d"], "open": "c"}
    # A branch played no further than the path: nothing shown, nothing folded.
    assert branch_at(r, ["a", "c"], 3) == {"after": "c", "ids": [], "folded": [], "open": None}


def sides(cards=(), unit="元"):
    return {
        **record(list(cards)),
        "roleAt": {"jj": {"step": "s5", "keys": ["791-000001"], "unit": unit}},
        "baseFigs": {"jj": 50_000},
    }


def fee(rate):
    return [{"role": "jj", "rate": rate, "label": "取消费"}]


def test_a_fee_paid_to_a_side_making_a_move_passes():
    ok = submit(
        [{**card("a", "root", 0.6), "moves": [{"role": "jj", "text": "按被减金额收取消费"}], "fees": fee(20)}, card("b", "root", 0.4)]
    )
    assert round_problems(setup(), sides(), ROUND1, ok) == []


def test_a_fee_to_a_side_with_no_figure_or_not_moving_out_of_range_or_unnamed_is_sent_back():
    bad = submit(
        [
            {
                **card("a", "root", 0.5),
                "moves": [{"role": "me", "text": "付费"}],
                "fees": [{"role": "me", "rate": 20, "label": "取消费"}, {"role": "jj", "rate": 120, "label": ""}],
            },
            card("b", "root", 0.5),
        ]
    )
    text = problems_text(round_problems(setup(), sides(), ROUND1, bad))
    assert "fees「me」：role 须为具有「各方的数」的 party 角色（jj）" in text
    assert "fees「jj」：收取费用的一方须在本卡片中采取应对举措" in text
    assert "fees「jj」：rate 为该方数值的百分比" in text
    assert "fees「jj」：须填写 label" in text


def test_a_fee_on_a_side_whose_figure_is_not_money_as_the_head_figure_is_refused():
    bad = submit([{**card("a", "root", 0.5), "fees": fee(10)}, card("b", "root", 0.5)])
    assert "单位不同，不能另付" in problems_text(round_problems(setup(), sides([], "件"), ROUND1, bad))


def test_fees_at_takes_the_paths_last_rate_of_the_sides_figure_on_the_card_off_its_figure():
    r = sides(
        [
            {**card("a", "root", 1), "fees": fee(10), "value": 59_240, "figs": {"jj": 50_000}},
            {**card("b", "a", 0.5, {}, 2), "fees": fee(5), "value": 59_240, "figs": {"jj": 50_000}},
            {**card("c", "a", 0.5, {}, 2), "value": 34_240, "figs": {"jj": 25_000}},
            {**card("d", "c", 1, {}, 3), "fees": fee(0), "value": 34_240, "figs": {"jj": 25_000}},
        ]
    )
    a = fees_at(r, "a")
    assert (a["total"], a["net"]) == (5_000, 54_240)
    # A later card sets the side's rate again; one that keeps it is charged on its own figure.
    b = fees_at(r, "b")
    assert (b["total"], b["net"]) == (2_500, 56_740)
    c = fees_at(r, "c")
    assert (c["total"], c["net"]) == (2_500, 31_740)
    # 0 stops it.
    assert fees_at(r, "d") == {"fees": [], "total": 0, "net": 34_240}
    assert net_of(r, "root") == 59_240


def test_a_scenarios_fee_is_worked_out_again_from_what_the_scenario_comes_to():
    fees = [{"label": "取消费", "who": "济佶科亚", "rate": 20, "step": "s5", "keys": ["791-000001"], "from": 16}]
    assert scenario_fees_at(fees, result(50_000, 9_240))["total"] == 10_000
    assert scenario_fees_at(fees, result(25_000, 9_240))["total"] == 5_000
