"""Building a what-if model along a path, with a scripted model, data and sandbox, and no network."""

import asyncio
import json
from copy import deepcopy

import pytest

from app.core.whatif import build, spec
from app.core.whatif.build import CHECK_ROUNDS, LOOKS_MAX, QUERY_FIXES, READ_ROUNDS, build_model, values_of
from app.core.whatif.compute import Caller, SandboxError, _QueryFailed
from app.core.whatif.loop import LoopResult, LoopStopped, Refused
from app.core.whatif.spec import QUERIES_MAX
from app.core.whatif.stage import Progress, Stage, StageFailed

KN = {
    "id": "kn-1",
    "name": "供应链",
    "objectTypes": {"so": {"id": "so", "name": "销售订单", "properties": []}},
    "relations": [],
}

PATH = {
    "steps": [
        {"id": "s1", "label": "取消的订单行", "does": "找出未交付的订单行", "types": ["so"], "relations": [], "after": []},
        {"id": "s2", "label": "可减金额", "does": "按标准价计价", "types": [], "relations": [], "after": ["s1"]},
    ]
}

SO = {"name": "so", "step": "s1", "purpose": "未交付的订单行", "query": "MATCH (s:so) RETURN s.id AS id"}
SHARE = {"name": "share", "label": "取消比例", "type": "number", "default": 1}

RESULT = {
    "output": "",
    "result": {
        "summary": "最多可少买 326 元",
        "headline": {"label": "可减金额", "value": 326, "unit": "元"},
        "figures": [],
        "factors": {"label": "可减金额", "rows": []},
        "steps": {"s1": {"value": 100, "unit": "台"}, "s2": {"value": 326, "unit": "元"}},
    },
}
INPUT = {"params": [{**SHARE, "at": "s1"}], "assumptions": ["只算未交付部分"], "code": "result = {}"}


def with_steps(steps):
    run = deepcopy(RESULT)
    run["result"]["steps"] = steps
    return run


class Env:
    """What the stage runs against: the scripted data, sandbox and checks, and what they were asked."""

    def __init__(self):
        self.cypher_calls = []
        self.cypher_parameters = []
        self.read_calls = []
        self.read_parameters = []
        self.script_calls = []
        self.check_calls = []
        self.check_told = []
        self.check_actual = []
        self.cypher_answer = lambda query: ([{"n": 1}], False)
        self.read_answer = {"rows": {"so": 1}, "data": {"so": []}}
        self.script_answers = [RESULT]
        self.check_answers = [[]]
        self.states = []
        self.seen = []


@pytest.fixture
def env(monkeypatch):
    e = Env()

    async def cypher(caller, kn_id, query, parameters=None):
        e.cypher_calls.append(query)
        e.cypher_parameters.append(parameters)
        answer = e.cypher_answer(query)
        if isinstance(answer, Exception):
            raise answer
        return answer

    async def read_data(caller, kn_id, queries, parameters=None):
        e.read_calls.append((kn_id, queries))
        e.read_parameters.append(parameters)
        if isinstance(e.read_answer, Exception):
            raise e.read_answer
        return e.read_answer

    async def run_script(caller, code, data, values):
        e.script_calls.append((code, data, values))
        answers = e.script_answers
        answer = answers[min(len(e.script_calls), len(answers)) - 1]
        if isinstance(answer, Exception):
            raise answer
        return answer

    async def check_problems(params, path, run, run_with, told=(), actual=None):
        e.check_calls.append((params, path, run, run_with))
        e.check_told.append(set(told))
        e.check_actual.append(actual)
        answers = e.check_answers
        return answers[min(len(e.check_calls), len(answers)) - 1]

    monkeypatch.setattr(build, "cypher", cypher)
    monkeypatch.setattr(build, "read_data", read_data)
    monkeypatch.setattr(build, "run_script", run_script)
    monkeypatch.setattr(build, "check_problems", check_problems)
    return e


def make_stage(env):
    stage = Stage("m", "BUILD RULES", 40, 16_000, Caller("u1", "user", "tok"))
    stage.progress = Progress(publish=lambda state: env.states.append(json.loads(json.dumps(state, default=str))))
    return stage


class Turn:
    """The tools and hooks of a model turn, called as the loop calls them."""

    def __init__(self, tools, hooks, done):
        self.tools = {tool.name: tool for tool in tools}
        self.hooks = hooks
        self.done = done

    async def call(self, name, args):
        """The tool's answer text; a refusal is the answer, as in the loop."""
        tool = self.tools[name]
        if tool.on_start:
            tool.on_start()
        try:
            return await tool.run(args)
        except Refused as refusal:
            return str(refusal)

    async def read(self, queries, findings=None):
        text = await self.call("read_data", {"queries": queries, **({"findings": findings} if findings else {})})
        return json.loads(text)

    async def try_model(self, args):
        return await self.call("try_model", args)


def build_with(monkeypatch, env, script, path=PATH, stage=None, kn=KN, **more):
    """Runs build_model with `script(turn)` standing for the model; `more` are build_model's
    base_model, objects and capabilities."""

    async def fake(*, model_name, system, user, tools, max_steps, max_output_tokens, done, hooks=None):
        env.seen.append({"model": model_name, "system": system, "user": user})
        await script(Turn(tools, hooks, done))
        return LoopResult()

    monkeypatch.setattr(build, "run_loop", fake)
    return asyncio.run(build_model(stage or make_stage(env), kn, "取消订单", path, **more))


def fails(monkeypatch, env, script, message=None, path=PATH, **more):
    with pytest.raises(StageFailed) as raised:
        build_with(monkeypatch, env, script, path=path, **more)
    if message:
        assert message in str(raised.value)
    return raised.value


# ---- reading the data -------------------------------------------------------------


def test_a_query_is_not_run_past_its_fixes(monkeypatch, env):
    answers = []

    async def script(turn):
        for _ in range(QUERY_FIXES + 2):
            answers.append(await turn.read([SO]))

    fails(monkeypatch, env, script)
    # Once, then fixed as many times as it may be.
    assert len(env.cypher_calls) == QUERY_FIXES + 1
    assert answers[-1] == [{"name": "so", "refused": answers[-1][0]["refused"]}]
    assert f"已修改 {QUERY_FIXES} 次" in answers[-1][0]["refused"]


def test_the_model_reads_at_most_the_read_rounds_then_is_told_to_write_with_what_read(monkeypatch, env):
    answers = []

    async def script(turn):
        for round_ in range(READ_ROUNDS + 1):
            answers.append(json.loads(await turn.call("read_data", {"queries": [{**SO, "name": f"q{round_}"}]})))

    fails(monkeypatch, env, script)
    assert len(env.cypher_calls) == READ_ROUNDS
    assert list(answers[-1]) == ["refused"] and "try_model" in answers[-1]["refused"]


def test_each_query_answers_with_its_count_a_few_rows_and_the_values_of_a_column_with_few(monkeypatch, env):
    rows = [{"id": f"SO-{i}", "st": "已关闭" if i % 4 == 0 else "执行中"} for i in range(40)]

    def answer(query):
        if "LIKE" in query:
            return RuntimeError("LIKE is not supported")
        if "bom" in query:
            return [{"n": 1}] * 10_000, False
        return rows, False

    env.cypher_answer = answer
    answers = []

    async def script(turn):
        answers.extend(
            await turn.read(
                [
                    SO,
                    {"name": "bad", "step": "s2", "purpose": "标准价", "query": "MATCH (p:price) WHERE p.n LIKE 'a' RETURN p.v AS v"},
                    {"name": "none", "step": "s2", "purpose": "没有 RETURN", "query": "MATCH (p:price)"},
                    {"name": "whole", "step": "s2", "purpose": "整张物料清单", "query": "MATCH (b:bom) RETURN b.qty AS q"},
                ]
            )
        )

    fails(monkeypatch, env, script)
    assert answers[0]["name"] == "so" and answers[0]["total"] == 40
    assert answers[0]["values"] == {"st": {"已关闭": 10, "执行中": 30}}
    assert len(answers[0]["rows"]) == 10
    # Every id is different: no values for it.
    assert "id" not in answers[0]["values"]


def test_a_query_that_fails_gives_the_platforms_reason(monkeypatch, env):
    env.cypher_answer = lambda query: RuntimeError("LIKE is not supported")
    answers = []

    async def script(turn):
        answers.extend(await turn.read([SO]))

    fails(monkeypatch, env, script)
    assert answers == [{"name": "so", "error": "LIKE is not supported"}]


def test_each_read_says_which_query_it_was_and_people_get_the_platforms_reason_in_short(monkeypatch, env):
    said = "请求参数无效。请检查请求参数后重试。：Cypher 查询使用了本接口不支持的语法。请改写为受支持的只读子集。：line 1:37: ..."
    reason = "Cypher 查询使用了本接口不支持的语法"
    bad = {"name": "coal", "step": "s2", "purpose": "起点是煤炭的论断", "query": "MATCH (c:claim) RETURN c.id AS id"}
    env.cypher_answer = lambda query: _QueryFailed(said, reason) if "claim" in query else ([{"n": 1}, {"n": 2}], False)
    answers = []

    async def script(turn):
        answers.extend(await turn.read([SO, bad]))

    fails(monkeypatch, env, script)
    # The AI fixes the query by all the platform said.
    assert {"name": "coal", "error": said} in answers
    steps = env.states[-1]["steps"]
    assert {"tool": "read_data", "ok": True, "note": "", "name": "so", "purpose": "未交付的订单行", "rows": 2} in steps
    assert {"tool": "read_data", "ok": False, "note": reason, "name": "coal", "purpose": "起点是煤炭的论断"} in steps
    assert next(p for p in env.states[-1]["probes"] if p["name"] == "coal")["error"] == reason


def test_a_query_with_no_return_is_refused_without_being_sent(monkeypatch, env):
    answers = []

    async def script(turn):
        answers.extend(await turn.read([{**SO, "query": "MATCH (p:price)"}]))

    fails(monkeypatch, env, script)
    assert "RETURN" in answers[0]["error"]
    assert env.cypher_calls == []


def test_a_whole_large_type_is_read_along_the_paths_relations_instead(monkeypatch, env):
    env.cypher_answer = lambda query: ([{"n": 1}] * 10_000, False)
    answers = []

    async def script(turn):
        answers.extend(await turn.read([SO]))

    fails(monkeypatch, env, script)
    assert "沿路径上的关系" in answers[0]["error"]


def test_a_query_the_platform_says_it_cut_is_an_error(monkeypatch, env):
    env.cypher_answer = lambda query: ([{"n": 1}], True)
    answers = []

    async def script(turn):
        answers.extend(await turn.read([{**SO, "query": "MATCH (s:so) RETURN s.id AS id LIMIT 5"}]))

    fails(monkeypatch, env, script)
    assert "已达单条查询上限" in answers[0]["error"]


def test_the_models_queries_and_the_ones_to_look_with_are_taken_a_query_sent_again_replacing_the_one_before(monkeypatch, env):
    answers, errors = [], []

    async def script(turn):
        queries = [{**SO, "name": f"q{i}"} for i in range(QUERIES_MAX + LOOKS_MAX)]
        await turn.read(queries)
        answers.extend(await turn.read([{**SO, "name": "q0"}, {**SO, "name": "more"}]))
        # The model reads no more than its own.
        code = "\n".join(f'data["{q["name"]}"]' for q in queries[: QUERIES_MAX + 1])
        errors.append(await turn.try_model({"params": [SHARE], "assumptions": ["a"], "code": code}))

    fails(monkeypatch, env, script)
    assert answers[0]["name"] == "q0" and answers[0]["total"] == 1
    assert answers[1] == {"name": "more", "refused": answers[1]["refused"]}
    assert f"最多 {QUERIES_MAX + LOOKS_MAX} 条" in answers[1]["refused"]
    assert f"模型最多 {QUERIES_MAX} 条" in errors[0]
    assert env.read_calls == []


def test_values_are_counted_only_for_a_column_with_few():
    assert values_of([]) == {}
    assert values_of([{"a": 1}]) == {}
    assert values_of([{"a": None}, {"a": None}, {"a": [1]}]) == {"a": {"null": 2, "[1]": 1}}
    assert values_of([{"a": i % 13} for i in range(30)]) == {}


# ---- building a model --------------------------------------------------------------


def test_it_ends_at_the_first_try_with_a_summary_and_every_steps_figure(monkeypatch, env):
    env.script_answers = [with_steps({"s1": {"value": 1, "unit": "行"}, "s2": {"value": 1, "unit": "元"}})]
    stops = []

    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)
        stops.append(turn.done())

    built = build_with(monkeypatch, env, script)
    assert stops == [True]
    assert built["run"]["result"]["summary"] == "最多可少买 326 元"
    # The path goes along with the model, and the queries are the ones read.
    assert built["model"]["path"] == PATH
    assert built["model"]["queries"] == {"so": "MATCH (s:so) RETURN s.id AS id LIMIT 10000"}
    assert built["model"]["question"] == "取消订单"
    assert built["rows"] == {"so": 1}


def test_the_stage_prompt_is_the_system_and_the_network_path_and_question_are_in_the_message(monkeypatch, env):
    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)

    build_with(monkeypatch, env, script)
    assert env.seen[0]["system"] == "BUILD RULES" and env.seen[0]["model"] == "m"
    user = env.seen[0]["user"]
    assert "## 知识网络 供应链（kn-1）" in user
    assert "- s2「可减金额」：按标准价计价；来自 s1" in user
    assert user.endswith("## 用户的问题\n取消订单")


def test_it_runs_the_queries_the_script_names_as_last_read_and_sends_back_one_it_names_that_has_not_read(monkeypatch, env):
    def answer(query):
        return RuntimeError("unknown property") if "s.bad" in query else ([{"n": 1}], False)

    env.cypher_answer = answer
    errors = []

    async def script(turn):
        params = [SHARE]
        errors.append(await turn.try_model({"params": params, "assumptions": ["a"], "code": "result = {}"}))
        await turn.read(
            [
                {**SO, "query": "MATCH (s:so) RETURN s.bad AS id"},
                {"name": "price", "step": "s2", "purpose": "标准价", "query": "MATCH (p:price) RETURN p.v AS v"},
                {"name": "spare", "step": "s2", "purpose": "备用", "query": "MATCH (p:price) RETURN p.id AS id"},
            ]
        )
        code = 'so = data["so"]\nprice = data.get("price", [])\nresult = {}'
        errors.append(await turn.try_model({"params": params, "assumptions": ["a"], "code": f'{code}\nx = data["gone"]'}))
        # Fixed: read again under its name.
        await turn.read([SO])
        await turn.try_model({"params": params, "assumptions": ["a"], "code": code})

    built = build_with(monkeypatch, env, script)
    assert "先用 read_data" in errors[0]
    assert 'data["gone"] 对应的查询不存在' in errors[1]
    assert "查询 so 尚未读取成功" in errors[1]
    # What it names, and nothing it does not.
    assert len(env.read_calls) == 1
    assert env.read_calls[0] == (
        "kn-1",
        {"so": "MATCH (s:so) RETURN s.id AS id", "price": "MATCH (p:price) RETURN p.v AS v"},
    )
    assert list(built["model"]["queries"]) == ["so", "price"]


def test_each_query_is_a_card_under_its_step_and_what_the_ai_made_of_the_data_under_the_step_it_names(monkeypatch, env):
    env.script_answers = [with_steps({"s1": {"value": 39, "unit": "行"}, "s2": {"value": 1, "unit": "元"}})]
    env.cypher_answer = lambda query: RuntimeError("unknown property") if "s.bad" in query else ([{"n": 1}], False)

    async def script(turn):
        await turn.read(
            [
                {**SO, "query": "MATCH (s:so) RETURN s.bad AS id"},
                # A step the path has not goes to the first step.
                {"name": "st", "step": "s9", "purpose": "订单状态", "query": "MATCH (s:so) RETURN s.st AS st"},
            ]
        )
        # A finding naming no step is the step of the last query; one naming a step is that step's;
        # a step's findings said again replace what was said of it before.
        await turn.read([SO], [{"text": "未交付 39 行"}])
        await turn.read(
            [{"name": "price", "step": "s2", "purpose": "标准价", "query": "MATCH (p:price) RETURN 1"}],
            [{"step": "s1", "text": "未交付 39 行"}],
        )
        await turn.try_model(
            {
                "findings": [{"step": "s2", "text": "外购件都有标准价"}, {"step": "s1", "text": "订单都在执行中"}],
                "params": [SHARE],
                "assumptions": [],
                "code": "result = {}",
            }
        )

    built = build_with(monkeypatch, env, script)

    def cards(state):
        return ",".join(f"{p['step']}:{p['status']}" for p in state["probes"])

    seen = [cards(s) for s in env.states if "probes" in s]
    assert seen[0] == "s1:running"
    assert "s1:failed,s1:done" in seen
    # A query sent again takes its card's place.
    assert seen[-1] == "s1:done,s1:done,s2:done"
    assert [(f["step"], f["text"]) for f in env.states[-1]["findings"]] == [
        ("s2", "外购件都有标准价"),
        ("s1", "订单都在执行中"),
    ]
    # s1 said by the first read, again by the second, again by the try: one line, the last.
    assert any({"step": "s1", "text": "未交付 39 行"} in s.get("findings", []) for s in env.states)
    assert env.states[-1]["tried"]["result"]["steps"]["s1"]["value"] == 39
    # Each kept with its name and the query as last sent, to see again what it reads.
    assert built["model"]["evidence"] == [
        {"step": "s1", "purpose": "未交付的订单行", "rows": 1, "name": "so", "query": SO["query"]},
        {"step": "s1", "purpose": "订单状态", "rows": 1, "name": "st", "query": "MATCH (s:so) RETURN s.st AS st"},
        {"step": "s2", "purpose": "标准价", "rows": 1, "name": "price", "query": "MATCH (p:price) RETURN 1"},
    ]
    assert built["model"]["findings"] == [
        {"step": "s2", "text": "外购件都有标准价"},
        {"step": "s1", "text": "订单都在执行中"},
    ]


def test_progress_says_where_it_is_reading_writing_with_the_lines_written_trying_checking(monkeypatch, env):
    env.cypher_answer = lambda query: ([{"n": 1}], False)

    async def script(turn):
        turn.tools["read_data"].on_start()
        await turn.read([SO])
        # The tokens the AI has written so far go along with where it is.
        turn.hooks.on_tokens(100)
        turn.hooks.on_tokens(200)
        tokens = env.states[-1]["tokens"]
        writing = turn.tools["try_model"]
        writing.on_start()
        # The input arrives written so far; a line break may come cut in two.
        for written in ['{"code":"a = 1\\', '{"code":"a = 1\\nb = 2', '{"code":"a = 1\\nb = 2\\nc', '{"code":"a = 1\\nb = 2\\nc = 3"}']:
            writing.on_input(written)
        assert tokens == 200
        await turn.try_model(INPUT)

    build_with(monkeypatch, env, script)
    steps = [(s.get("phase"), s.get("lines"), s.get("round")) for s in env.states if "phase" in s]
    assert steps[0] == ("reading", None, None)
    assert ("writing", None, None) in steps
    # Lines are told as they grow, once each.
    assert [s for s in steps if s[1]] == [("writing", 1, None), ("writing", 2, None)]
    assert steps.index(("trying", None, None)) < steps.index(("checking", None, 1))
    assert steps[-1] == ("checking", None, 1)
    # They count on across the phases: nothing starts them over.
    assert next(s["tokens"] for s in env.states if s.get("phase") == "trying") == 200


# ---- checking a model before it is kept -----------------------------------------------


def test_it_sends_the_model_back_with_what_the_checks_found_and_keeps_it_once_they_pass(monkeypatch, env):
    inert = "开关「先用库存抵减」启用后，结论和各步骤的数都没变"
    env.check_answers = [[inert], []]
    reports, done = [], []

    async def script(turn):
        await turn.read([SO])
        reports.append(json.loads(await turn.try_model(INPUT)))
        done.append(turn.done())
        reports.append(json.loads(await turn.try_model({**INPUT, "code": "result = {} # fixed"})))
        done.append(turn.done())

    built = build_with(monkeypatch, env, script)
    assert "先用库存抵减" in reports[0]["checks"]
    assert "checks" not in reports[1]
    assert done == [False, True]
    assert built["model"]["code"] == "result = {} # fixed"
    assert "checks" not in built["model"]
    # Each round of checks says which it is.
    phases = [(s["phase"], s["round"]) for s in env.states if s.get("phase") == "checking"]
    assert ("checking", 1) in phases and ("checking", 2) in phases
    notes = [f"{n['tool']}:{n['ok']}" for n in env.states[-1]["steps"]]
    assert notes == ["read_data:True", "try_model:True", "check:False", "try_model:True", "check:True"]


def test_the_checks_hear_what_went_back_before_so_what_is_said_once_is_not_said_again(monkeypatch, env):
    emptied = "开关「只保留机构来源」启用后，步骤 s2「可减金额」由 86000元 变为 0：……"
    env.check_answers = [[emptied], []]

    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)
        await turn.try_model(INPUT)

    build_with(monkeypatch, env, script)
    assert env.check_told == [set(), {emptied}]


def test_the_checks_try_the_parameters_on_the_rows_the_model_read_against_its_run_with_the_defaults(monkeypatch, env):
    async def script(turn):
        await turn.read([SO])
        await turn.try_model({**INPUT, "code": "result = {} # fixed"})

    build_with(monkeypatch, env, script)
    params, path, run, run_with = env.check_calls[-1]
    assert params == INPUT["params"] and path == PATH and run == RESULT
    asyncio.run(run_with({"share": 0.5}))
    assert env.script_calls[-1] == ("result = {} # fixed", {"so": []}, {"share": 0.5})


OBJECTS = {
    "name": "objects", "label": "变更的产品", "type": "objects", "object_type": "so", "key": "id",
    "default": ["SO-1", "SO-2"],
}


def _schemas(turn):
    """What the tools offer: the parameter's properties of try_model, a query's of read_data."""
    params = turn.tools["try_model"].parameters["properties"]["params"]["items"]["properties"]
    query = turn.tools["read_data"].parameters["properties"]["queries"]["items"]["properties"]
    return params, query


@pytest.mark.parametrize("more", [{}, {"capabilities": ["something else"]}])
def test_the_builder_is_neither_offered_objects_nor_keeps_a_model_with_them(monkeypatch, env, more):
    """Unless the page says it takes a model for objects (a page that says nothing of it, or
    something else), a model built reads and runs as before: the type is not offered to the AI
    nor asked for, and a model that has it anyway is sent back without being read."""
    answers = []

    async def script(turn):
        params, query = _schemas(turn)
        answers.append((params["type"]["enum"], "object_type" in params, "objects" in query))
        await turn.read([SO])
        answers.append(await turn.try_model({**INPUT, "params": [*INPUT["params"], OBJECTS]}))

    fails(monkeypatch, env, script, **more)
    assert answers[0] == (["number", "boolean", "choice", "text", "per_object"], False, False)
    assert "参数 objects 的 type 只能为 number、boolean、choice、text、per_object。" in answers[1]
    assert env.read_calls == []
    # A query is read as before: no parameters; and the message does not ask for objects.
    assert env.cypher_parameters == [None]
    assert "变更对象" not in env.seen[0]["user"]
    assert env.seen[0]["user"].endswith("## 用户的问题\n取消订单")


@pytest.mark.parametrize(
    "item",
    [
        {**SO, "query": "MATCH (s:so) WHERE s.id IN $objects RETURN s.id AS id", "objects": ["SO-1"]},
        {**SO, "query": "MATCH (s:so) WHERE s.id IN $objects RETURN s.id AS id"},
        {**SO, "objects": ["SO-1"]},
    ],
)
def test_a_query_for_objects_is_sent_back_at_once_when_the_page_takes_no_model_for_them(monkeypatch, env, item):
    """Unless the page takes a model for objects, no run gives a query $objects: one that names
    it, or objects the AI gives, is sent back when read (nothing is run), so the AI can fix it
    while it can still read, rather than its model failing on every try after."""
    answers = []

    async def script(turn):
        answers.append(await turn.read([item]))

    fails(monkeypatch, env, script)
    assert env.cypher_calls == []
    assert answers[0][0]["error"].startswith("本次建模不能使用变更对象参数")


def test_a_page_that_takes_objects_has_the_builder_offered_them_and_asked_for_those_the_question_names(monkeypatch, env):
    answers = []

    async def script(turn):
        params, query = _schemas(turn)
        answers.append((params["type"]["enum"], "object_type" in params and "key" in params, "objects" in query))
        await turn.read([SO])
        await turn.try_model(INPUT)

    build_with(monkeypatch, env, script, capabilities=["objects"])
    assert answers == [(["number", "boolean", "choice", "text", "per_object", "objects"], True, True)]
    user = env.seen[0]["user"]
    assert "## 用户的问题\n取消订单\n\n## 变更对象\n问题中点名的变更对象（如几个型号、几张订单）请定义为一个 objects 参数" in user
    assert "最多 500 个" in user and "`<属性> IN $objects`" in user and 'params["objects"]' in user


def test_a_model_for_objects_reads_and_runs_with_its_default_and_a_query_with_those_the_ai_gives(monkeypatch, env):
    with_objects = {**SO, "query": "MATCH (s:so) WHERE s.id IN $objects RETURN s.id AS id", "objects": ["SO-1"]}

    async def script(turn):
        await turn.read([with_objects])
        await turn.try_model({**INPUT, "params": [*INPUT["params"], OBJECTS]})

    built = build_with(monkeypatch, env, script, capabilities=["objects"])
    assert env.cypher_parameters[0] == {"objects": ["SO-1"]}
    assert env.read_parameters == [{"objects": ["SO-1", "SO-2"]}]
    assert env.script_calls[0][2] == {"share": 1, "objects": ["SO-1", "SO-2"]}
    assert built["model"]["params"][-1] == OBJECTS


def test_objects_bound_to_the_build_are_the_ones_it_reads_runs_and_keeps_as_the_default(monkeypatch, env):
    with_objects = {**SO, "query": "MATCH (s:so) WHERE s.id IN $objects RETURN s.id AS id", "objects": ["SO-1"]}

    async def script(turn):
        params, _ = _schemas(turn)
        assert "objects" in params["type"]["enum"]
        await turn.read([with_objects])
        await turn.try_model({**INPUT, "params": [*INPUT["params"], OBJECTS]})

    built = build_with(monkeypatch, env, script, objects=["382-000005", "382-000006"])
    # Bound, the objects are those read and run with, whatever the AI gave.
    assert env.cypher_parameters[0] == {"objects": ["382-000005", "382-000006"]}
    assert env.read_parameters == [{"objects": ["382-000005", "382-000006"]}]
    assert env.script_calls[0][2] == {"share": 1, "objects": ["382-000005", "382-000006"]}
    assert built["model"]["params"][-1] == {**OBJECTS, "default": ["382-000005", "382-000006"]}
    assert "## 变更对象\n变更对象：382-000005、382-000006（共 2 个）" in env.seen[0]["user"]


def test_a_model_that_writes_the_codes_of_its_objects_into_its_script_or_queries_is_sent_back(monkeypatch, env):
    answers = []
    literal = {**SO, "name": "so2", "query": "MATCH (s:so) WHERE s.id IN ['382-000005'] RETURN s.id AS id"}

    async def script(turn):
        await turn.read([SO, literal])
        answers.append(await turn.try_model({**INPUT, "params": [OBJECTS], "code": "TOPS=['382-000005']\nresult = {}"}))
        answers.append(await turn.try_model({**INPUT, "params": [OBJECTS], "code": "data['so']; data['so2']"}))

    fails(monkeypatch, env, script, objects=["382-000005"])
    assert "脚本中写死了变更对象的编码（382-000005）" in answers[0]
    assert "查询 so2中写死了变更对象的编码（382-000005）" in answers[1]
    assert 'params["objects"]' in answers[0]
    # Neither is read nor run.
    assert env.read_calls == []


def test_the_objects_parameter_names_an_object_type_of_the_network_and_a_text_property_of_it(monkeypatch, env):
    kn = {
        **KN,
        "objectTypes": {
            "so": {"id": "so", "name": "销售订单", "properties": [
                {"name": "id", "type": "string", "label": "编号"}, {"name": "qty", "type": "integer", "label": "数量"},
            ]},
            "bare": {"id": "bare", "name": "未给属性", "properties": []},
        },
    }
    answers = []

    async def script(turn):
        await turn.read([SO])
        for objects in ({**OBJECTS, "object_type": "product"}, {**OBJECTS, "key": "code"}, {**OBJECTS, "key": "qty"}):
            answers.append(await turn.try_model({**INPUT, "params": [objects]}))
        # A type whose properties the page did not send is not held to them.
        await turn.try_model({**INPUT, "params": [{**OBJECTS, "object_type": "bare", "key": "code"}]})

    build_with(monkeypatch, env, script, kn=kn, capabilities=["objects"])
    assert "object_type「product」不是网络中的对象类 id" in answers[0]
    assert "key「code」不是对象类 so 的属性" in answers[1]
    assert "key「qty」为 integer 类型" in answers[2]
    assert env.read_calls == [("kn-1", {"so": SO["query"]})]


def test_a_model_built_on_says_what_it_starts_from_in_the_message(monkeypatch, env):
    base = spec.base_model_of(
        {
            "question": "取消 526-000001 的订单",
            "queries": {"so": "MATCH (s:so) WHERE s.id IN $objects RETURN s.id AS id LIMIT 10000"},
            "code": "TOPS = params['objects']\nresult = {}",
            "params": [OBJECTS],
            "assumptions": ["只算未交付部分"],
            "path": PATH,
        }
    )

    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)

    build_with(monkeypatch, env, script, base_model=base, objects=["382-000005"])
    user = env.seen[0]["user"]
    # The objects bound are named with their type as the model built on reads them.
    assert "变更对象：销售订单 382-000005（共 1 个）" in user
    section = user[user.index("## 可沿用的模型"):]
    assert "（原问题：取消 526-000001 的订单）" in section and "只修改与本问题不同的部分" in section
    assert "- so: MATCH (s:so) WHERE s.id IN $objects RETURN s.id AS id LIMIT 10000" in section
    assert '"type":"objects"' in section and "- 只算未交付部分" in section
    assert "```python\nTOPS = params['objects']\nresult = {}\n```" in section


def test_a_model_to_build_on_that_does_not_hold_is_not_one():
    model = {"queries": {"so": "MATCH (s:so) RETURN s.id AS id"}, "code": "result = {}", "params": [SHARE]}
    assert spec.base_model_of(model) == {**model, "assumptions": []}
    for wrong in (
        {**model, "queries": {f"q{i}": "MATCH (s:so) RETURN s" for i in range(QUERIES_MAX + 1)}},
        {**model, "queries": {"so": "x" * (spec.QUERY_CHARS + 1)}},
        {**model, "queries": {}},
        {**model, "code": "x" * (spec.CODE_CHARS + 1)},
        {**model, "code": " "},
        {**model, "params": [{**SHARE, "default": "half"}]},
        "model",
        None,
    ):
        assert spec.base_model_of(wrong) is None


def test_without_a_model_to_build_on_the_message_has_none(monkeypatch, env):
    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)

    build_with(monkeypatch, env, script, base_model=None, capabilities=["objects"])
    assert "## 可沿用的模型" not in env.seen[0]["user"]


def _swaps(monkeypatch, answers):
    """swap_problems answering in turn, with what it was asked."""
    calls = []

    async def swap(params, queries, cypher, run):
        calls.append((params, queries))
        return answers[min(len(calls), len(answers)) - 1]

    monkeypatch.setattr(build, "swap_problems", swap)
    return calls


def test_only_a_model_for_objects_that_passed_the_checks_is_tried_for_other_objects(monkeypatch, env):
    calls = _swaps(monkeypatch, [([], [])])

    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)

    build_with(monkeypatch, env, script, capabilities=["objects"])
    assert calls == []
    # One the checks send back is not tried until it passes them.
    env.check_answers = [["开关「先用库存抵减」停用后，结论与各步骤数值均未变化"], []]

    async def with_objects(turn):
        await turn.read([SO])
        while not turn.done():
            await turn.try_model({**INPUT, "params": [*INPUT["params"], OBJECTS]})

    build_with(monkeypatch, env, with_objects, capabilities=["objects"])
    assert calls == [([*INPUT["params"], OBJECTS], {"so": SO["query"]})]


def test_a_model_that_fails_for_other_objects_goes_back_and_one_that_comes_to_nothing_for_them_is_kept_saying_so(
    monkeypatch, env
):
    failed = build.spec.Problem("将变更对象换为 SO-7 试算时运行出错：KeyError", "换为 SO-7 试算时模型运行出错")
    zero = "换为 SO-7 试算，结果全为 0，请核对是否符合预期"
    calls = _swaps(monkeypatch, [([failed], []), ([], [zero])])
    tries = []

    async def script(turn):
        await turn.read([SO])
        while not turn.done() and len(tries) < 5:
            tries.append(await turn.try_model({**INPUT, "params": [*INPUT["params"], OBJECTS]}))

    built = build_with(monkeypatch, env, script, capabilities=["objects"])
    # What fails goes back as the checks' findings do; what comes to 0 is only said with the model.
    assert len(tries) == 2 and len(calls) == 2
    assert "将变更对象换为 SO-7 试算时运行出错：KeyError" in json.loads(tries[0])["checks"]
    assert "checks" not in json.loads(tries[1])
    assert built["model"]["checks"] == [zero]
    assert failed in env.check_told[-1]


def test_a_model_for_objects_is_read_again_and_run_for_others_found_by_its_own_query_turned_round(monkeypatch, env):
    zero = with_steps({"s1": {"value": 0, "unit": "台"}, "s2": {"value": 0, "unit": "元"}})
    zero["result"]["headline"]["value"] = 0
    env.script_answers = [RESULT, zero]
    query = "MATCH (s:so) WHERE s.id IN $objects RETURN s.id AS id"

    def answer(text):
        return ([{"id": "SO-7"}, {"id": "SO-8"}], False) if "NOT s.id IN $objects" in text else ([{"id": "SO-7"}], False)

    env.cypher_answer = answer

    async def script(turn):
        await turn.read([{**SO, "query": query}])
        await turn.try_model({**INPUT, "params": [*INPUT["params"], OBJECTS]})

    built = build_with(monkeypatch, env, script, capabilities=["objects"])
    assert env.cypher_calls[1:] == ["MATCH (s:so) WHERE NOT s.id IN $objects RETURN s.id AS id LIMIT 10000", f"{query} LIMIT 10000"]
    assert env.cypher_parameters[1:] == [{"objects": ["SO-1", "SO-2"]}, {"objects": ["SO-7", "SO-8"]}]
    assert env.script_calls[1][1:] == ({"so": [{"id": "SO-7"}]}, {"share": 1, "objects": ["SO-7", "SO-8"]})
    assert built["model"]["checks"] == ["换为 SO-7、SO-8 试算，结果全为 0，请核对是否符合预期"]


def test_what_actually_happened_goes_to_the_checks_and_one_that_names_no_setting_goes_back(monkeypatch, env):
    actual = {"values": {"share": 0}, "value": 0, "source": "订单台账"}
    answers = []

    async def script(turn):
        await turn.read([SO])
        answers.append(await turn.try_model({**INPUT, "actual": {**actual, "values": {"ratio": 0}}}))
        await turn.try_model({**INPUT, "actual": actual})

    build_with(monkeypatch, env, script)
    assert "actual.values 中的 ratio 不是模型的参数" in answers[0]
    assert env.check_actual == [actual]


def test_the_model_is_kept_with_what_the_checks_still_find_after_the_check_rounds(monkeypatch, env):
    problem = "「哪些物料保留不减」将 406电机 设为「保留不减」后，结论和各步骤的数都没变"
    env.check_answers = [[problem]]
    tries = []

    async def script(turn):
        await turn.read([SO])
        while not turn.done() and len(tries) < 10:
            tries.append(await turn.try_model(INPUT))

    built = build_with(monkeypatch, env, script)
    assert len(tries) == CHECK_ROUNDS + 1
    assert built["model"]["checks"] == [problem]


def test_it_keeps_the_last_model_that_ran_with_what_it_lacks_when_the_ai_gets_no_further(monkeypatch, env):
    env.script_answers = [with_steps({"s1": {"value": 100}})]

    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)

    built = build_with(monkeypatch, env, script)
    assert built["model"]["checks"] == ["第 02 步「可减金额」没有结果"]
    # Not checked until it is whole.
    assert env.check_calls == []


ADJUST_PATH = {"steps": [PATH["steps"][0], {**PATH["steps"][1], "adjust": ["不改", "保留不减"]}]}
KEEP = {"name": "keep", "label": "哪些物料保留不减", "type": "per_object", "default": {}, "at": "s2", "options": ["不改", "保留不减"]}


def test_a_step_decided_object_by_object_wants_its_per_object_parameter(monkeypatch, env):
    answers = []

    async def script(turn):
        await turn.read([SO])
        answers.append(await turn.try_model(INPUT))

    fails(monkeypatch, env, script, path=ADJUST_PATH)
    assert '步骤 s2 标注为可逐个调，须有一个 per_object 参数：at 为 s2，options 为 ["不改","保留不减"]' in answers[0]


def test_a_parameter_acting_on_a_step_not_on_the_path_is_refused(monkeypatch, env):
    answers = []

    async def script(turn):
        await turn.read([SO])
        answers.append(await turn.try_model({**INPUT, "params": [{**KEEP, "at": "s7"}]}))

    fails(monkeypatch, env, script, path=ADJUST_PATH)
    assert "at「s7」不是路径上的步骤" in answers[0]


def test_a_per_object_step_that_lists_no_object_with_a_code_is_told_to_list_them(monkeypatch, env):
    answers = []

    async def script(turn):
        await turn.read([SO])
        answers.append(json.loads(await turn.try_model({**INPUT, "params": [KEEP]})))

    build_with(monkeypatch, env, script, path=ADJUST_PATH)
    assert "s2 的 items 须列出可逐项调整的对象" in answers[0]["adjustable"]


def test_the_objects_to_set_one_by_one_are_wanted_in_the_headlines_unit_the_largest_first(monkeypatch, env):
    def listed(items):
        return with_steps({"s1": {"value": 100, "unit": "台"}, "s2": {"value": 326, "unit": "元", "items": items}})

    # By pieces, the motor worth the most is left at the bottom.
    env.script_answers = [
        listed([{"name": "电阻", "key": "e1", "value": 900, "unit": "件"}, {"name": "406电机", "key": "791-000001", "value": 1, "unit": "件"}]),
        listed([{"name": "电阻", "key": "e1", "value": 26}, {"name": "406电机", "key": "791-000001", "value": 300}]),
    ]
    answers = []

    async def script(turn):
        await turn.read([SO])
        answers.append(json.loads(await turn.try_model({**INPUT, "params": [KEEP]})))
        answers.append(json.loads(await turn.try_model({**INPUT, "params": [KEEP]})))

    built = build_with(monkeypatch, env, script, path=ADJUST_PATH)
    assert "须使用结论的单位（元），当前为件" in answers[0]["adjustable"]
    assert answers[1]["adjustable"] == "步骤 s2 的 items 须按对结论的影响由大到小排序"
    # The AI is told what to change; the person reads only what is wrong.
    assert built["model"]["checks"] == ["第 02 步可逐项调整的对象未按影响大小排列"]
    assert env.check_calls == []


def test_a_model_with_no_assumptions_is_sent_back(monkeypatch, env):
    reports = []

    async def script(turn):
        await turn.read([SO])
        reports.append(json.loads(await turn.try_model({**INPUT, "assumptions": []})))

    built = build_with(monkeypatch, env, script)
    assert "缺少口径" in reports[0]["assumptions"]
    assert len(built["model"]["checks"]) == 1 and "缺少口径" in built["model"]["checks"][0]
    assert env.check_calls == []


def test_a_column_the_script_read_that_its_query_does_not_return_is_sent_back_with_the_columns_there(monkeypatch, env):
    # The rows carry the claim and where it goes; the type was filtered for in the query, not returned.
    env.read_answer = {"rows": {"so": 2}, "data": {"so": [{"cid": "c1", "dst": "火电"}, {"cid": "c2", "dst": None}]}}
    env.script_answers = [{**RESULT, "absent": {"so": ["itype"]}}, RESULT]
    reports = []

    async def script(turn):
        await turn.read([SO])
        reports.append(json.loads(await turn.try_model(INPUT)))
        reports.append(json.loads(await turn.try_model(INPUT)))

    built = build_with(monkeypatch, env, script)
    told = "脚本读取了查询 so 未返回的列 itype（该查询返回的列：cid、dst），读到的都是空值"
    assert reports[0]["absent"].startswith(told)
    assert "absent" not in reports[1]
    assert "checks" not in built["model"]
    # Not checked until it reads what is there.
    assert len(env.check_calls) == 1


def test_a_model_without_a_summary_is_sent_back_and_the_report_says_so(monkeypatch, env):
    run = deepcopy(RESULT)
    del run["result"]["summary"]
    env.script_answers = [run]
    reports = []

    async def script(turn):
        await turn.read([SO])
        reports.append(json.loads(await turn.try_model(INPUT)))

    built = build_with(monkeypatch, env, script)
    assert "缺少 summary" in reports[0]["summary"]
    assert built["model"]["checks"] == ["缺少结论摘要"]


def test_a_try_that_fails_in_its_script_goes_back_to_the_ai_to_fix(monkeypatch, env):
    # As the sandbox gives it: a traceback that ends with a line break.
    env.script_answers = [SandboxError("Traceback\nKeyError: 'x'\n", "script"), RESULT]
    answers = []

    async def script(turn):
        await turn.read([SO])
        answers.append(await turn.try_model(INPUT))
        answers.append(await turn.try_model(INPUT))

    built = build_with(monkeypatch, env, script)
    assert "KeyError" in answers[0]
    assert built["run"] == RESULT
    # The page's log says why the try failed: the error's last line, not the empty one after it.
    tries = [step for step in env.states[-1]["steps"] if step["tool"] == "try_model"]
    assert tries[0] == {"tool": "try_model", "ok": False, "note": "KeyError: 'x'"}


def test_a_try_the_account_may_not_run_ends_the_stage_instead_of_going_back_to_the_ai(monkeypatch, env):
    env.read_answer = SandboxError("没有权限读这个网络", "access")

    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)

    fails(monkeypatch, env, script, "没有权限")


def test_a_model_that_ran_and_then_went_silent_is_kept_with_what_it_lacked_and_that_the_model_stopped(monkeypatch, env):
    env.script_answers = [with_steps({"s1": {"value": 100}})]

    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)
        raise LoopStopped("模型 5 分钟没有响应，已停止。")

    built = build_with(monkeypatch, env, script)
    assert built["model"]["checks"] == ["第 02 步「可减金额」没有结果", "模型 5 分钟没有响应，已停止。"]


def timed(env, seconds=0.1):
    stage = make_stage(env)
    stage.timeout_s = seconds
    return stage


def test_out_of_time_the_model_last_tried_is_kept_and_said_to_be_unfinished(monkeypatch, env):
    env.check_answers = [["开关「先用库存抵减」启用后，结论与各步骤数值均未变化"]]

    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)
        await asyncio.sleep(5)

    built = build_with(monkeypatch, env, script, stage=timed(env))
    assert built["model"]["code"] == INPUT["code"]
    assert built["model"]["checks"][0].startswith("开关「先用库存抵减」")
    assert built["model"]["checks"][-1].startswith("构建未在 1 分钟内完成，现保留的是最后一次试算成功的模型")


def test_out_of_time_while_it_is_checked_the_model_is_kept_as_unchecked(monkeypatch, env):
    async def slow(params, path, run, run_with, told=(), actual=None):
        await asyncio.sleep(5)

    async def script(turn):
        await turn.read([SO])
        monkeypatch.setattr(build, "check_problems", slow)
        await turn.try_model(INPUT)

    built = build_with(monkeypatch, env, script, stage=timed(env))
    assert built["model"]["checks"] == [
        "构建未在 1 分钟内完成，现保留的是最后一次试算成功的模型，自动校验尚未全部完成或通过，请核对后使用，或重新构建。"
    ]


def test_out_of_time_before_any_run_the_stage_fails_for_the_time(monkeypatch, env):
    async def script(turn):
        await asyncio.sleep(5)

    with pytest.raises(StageFailed) as raised:
        build_with(monkeypatch, env, script, stage=timed(env))
    assert str(raised.value) == "超过 1 分钟未完成，已停止，请重试。"


def test_a_model_that_went_silent_before_any_run_stops_the_stage(monkeypatch, env):
    async def script(turn):
        raise LoopStopped("模型 5 分钟没有响应，已停止。")

    fails(monkeypatch, env, script, "模型 5 分钟没有响应")


def test_no_model_at_all_says_what_the_last_refusal_was(monkeypatch, env):
    async def script(turn):
        await turn.try_model(INPUT)

    fails(monkeypatch, env, script, "模型未能运行：尚未读取数据")


def test_no_try_at_all_says_it_may_have_been_cut_short(monkeypatch, env):
    async def script(turn):
        return None

    fails(monkeypatch, env, script, "未提交模型")


def test_the_models_words_are_kept_with_the_built_model(monkeypatch, env):
    async def script(turn):
        turn.hooks.on_text("已按口径建好")
        await turn.read([SO])
        await turn.try_model(INPUT)

    built = build_with(monkeypatch, env, script)
    assert built["note"] == "已按口径建好"
    # Not shown as it goes: the AI says it in whatever language it picks.
    assert not any("text" in state for state in env.states)
