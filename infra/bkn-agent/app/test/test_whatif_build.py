"""Building a what-if model along a path, with a scripted model, data and sandbox, and no network."""

import asyncio
import json
from copy import deepcopy

import pytest

from app.core.whatif import build, spec
from app.core.whatif.build import CHECK_ROUNDS, LOOKS_MAX, QUERY_FIXES, READ_ROUNDS, build_model, values_of
from app.core.whatif.compute import Caller, SandboxError, _QueryFailed
from app.commons.i18n import whatif as wi
from app.core.whatif.loop import LoopResult, LoopStopped, Refused
from app.core.whatif.readback import Heard, Line, Misread
from app.core.whatif.spec import QUERIES_MAX
from app.core.whatif.stage import Progress, Stage, StageFailed
from app.test.test_whatif_check import MBAPPE_GOALS, MESSI_GOALS, OTHER_GOALS, VM_QUERIES, VM_SCRIPT, VM_TURNED, goal_rows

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
        # A model reading a generic back answers None (it could not be had) unless told; what it
        # was asked is noted. The objects a key does not find are none unless told.
        self.heard = lambda generic, shown: None
        self.read_backs = []
        self.read_back_questions = []
        self.read_back_again = []
        self.missing = lambda param: []
        self.missing_calls = []
        # A model reading a model's lines back for another count answers None (it could not be had)
        # unless told (`lines_heard`, given the lines, answers a verdict for each); the lines it was
        # given are noted, a reading each.
        self.lines_heard = lambda lines: None
        self.lines_read = []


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
        # Answered in turn, or by the values a run is given (the objects it is tried for).
        answer = answers(values) if callable(answers) else answers[min(len(e.script_calls), len(answers)) - 1]
        if isinstance(answer, Exception):
            raise answer
        return answer

    async def check_problems(params, path, run, run_with, told=(), actual=None):
        e.check_calls.append((params, path, run, run_with))
        e.check_told.append(set(told))
        e.check_actual.append(actual)
        answers = e.check_answers
        return answers[min(len(e.check_calls), len(answers)) - 1]

    async def read_back(model_name, question, generic, shown, again=False):
        e.read_backs.append((generic, shown))
        e.read_back_again.append(again)
        e.read_back_questions.append(question)
        return e.heard(generic, shown)

    async def missing_objects(param, cypher):
        e.missing_calls.append(list(param.get("default") or []))
        return e.missing(param)

    async def read_lines(model_name, question, label, lines):
        e.lines_read.append(list(lines))
        return e.lines_heard(lines)

    monkeypatch.setattr(build, "read_back", read_back)
    monkeypatch.setattr(build, "read_lines", read_lines)
    monkeypatch.setattr(build, "missing_objects", missing_objects)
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


def build_with(monkeypatch, env, script, path=PATH, stage=None, kn=KN, question="取消订单", **more):
    """Runs build_model with `script(turn)` standing for the model; `more` are build_model's
    base_model, objects and capabilities."""

    async def fake(*, model_name, system, user, tools, max_steps, max_output_tokens, done, hooks=None, remind=None):
        env.seen.append({"model": model_name, "system": system, "user": user, "remind": remind})
        await script(Turn(tools, hooks, done))
        return LoopResult()

    monkeypatch.setattr(build, "run_loop", fake)
    return asyncio.run(build_model(stage or make_stage(env), kn, question, path, **more))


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
# A model for objects as the builder hands it in: with its question for any objects.
GENERIC = "取消{objects}的订单"
FOR_OBJECTS = {**INPUT, "params": [*INPUT["params"], OBJECTS], "generic": GENERIC}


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
        await turn.try_model(FOR_OBJECTS)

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
        await turn.try_model(FOR_OBJECTS)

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
    # One built on without a question for any objects has none to start from.
    assert "原问题的通用写法" not in section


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

    async def swap(params, queries, cypher, run, old=(), **_):
        calls.append((params, queries))
        return answers[min(len(calls), len(answers)) - 1]

    monkeypatch.setattr(build, "swap_problems", swap)
    return calls


def test_a_model_for_objects_is_tried_for_other_objects_with_every_whole_try_and_one_without_is_not(monkeypatch, env):
    calls = _swaps(monkeypatch, [([], [])])

    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)

    build_with(monkeypatch, env, script, capabilities=["objects"])
    assert calls == []
    # Tried with the checks, not after them: one the checks send back has been tried as well.
    env.check_answers = [["开关「先用库存抵减」停用后，结论与各步骤数值均未变化"], []]
    env.check_calls.clear()

    async def with_objects(turn):
        await turn.read([SO])
        while not turn.done():
            await turn.try_model(FOR_OBJECTS)

    build_with(monkeypatch, env, with_objects, capabilities=["objects"])
    assert calls == [([*INPUT["params"], OBJECTS], {"so": SO["query"]})] * 2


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
            tries.append(await turn.try_model(FOR_OBJECTS))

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
    env.script_answers = lambda values: zero if values["objects"] == ["SO-7", "SO-8"] else RESULT
    query = "MATCH (s:so) WHERE s.id IN $objects RETURN s.id AS id"

    def answer(text):
        return ([{"id": "SO-7"}, {"id": "SO-8"}], False) if "NOT s.id IN $objects" in text else ([{"id": "SO-7"}], False)

    env.cypher_answer = answer

    async def script(turn):
        await turn.read([{**SO, "query": query}])
        await turn.try_model(FOR_OBJECTS)

    built = build_with(monkeypatch, env, script, capabilities=["objects"])
    # Before it is run, its query is read for its objects and turned round for every other; read
    # again for the first others those rows are of, and for a code no object has.
    assert env.cypher_calls[1:] == [
        f"{query} LIMIT 10000",
        "MATCH (s:so) WHERE NOT s.id IN $objects RETURN s.id AS id LIMIT 10000",
        f"{query} LIMIT 10000",
        f"{query} LIMIT 10000",
    ]
    assert env.cypher_parameters[1:] == [
        {"objects": ["SO-1", "SO-2"]},
        {"objects": ["SO-1", "SO-2"]},
        {"objects": ["SO-7", "SO-8"]},
        {"objects": ["__no_object__"]},
    ]
    assert sorted((call[2]["objects"], call[1]) for call in env.script_calls[1:]) == [
        (["SO-7", "SO-8"], {"so": [{"id": "SO-7"}]}),
        (["__no_object__"], {"so": [{"id": "SO-7"}]}),
    ]
    assert env.script_calls[1][2]["share"] == 1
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


def test_an_ai_that_answers_in_words_before_any_try_is_told_to_try_and_after_one_is_not(monkeypatch, env):
    env.script_answers = [with_steps({"s1": {"value": 100}})]
    told = []

    async def script(turn):
        told.append(env.seen[-1]["remind"]())
        await turn.read([SO])
        await turn.try_model(INPUT)
        # A model tried is kept, with what it lacks, when the AI goes no further.
        told.append(env.seen[-1]["remind"]())

    build_with(monkeypatch, env, script)
    assert told == ["你还没有调用 try_model 试算模型。请用 read_data 读取所需数据，再调用 try_model 提交模型，不要只用文字描述。", None]


def test_params_written_as_json_text_are_taken_as_the_list_they_are(monkeypatch, env):
    env.script_answers = [with_steps({"s1": {"value": 1, "unit": "行"}, "s2": {"value": 1, "unit": "元"}})]

    async def script(turn):
        await turn.read([SO])
        await turn.try_model({**INPUT, "params": json.dumps(INPUT["params"], ensure_ascii=False)})

    built = build_with(monkeypatch, env, script)
    assert built["model"]["params"] == INPUT["params"]


def test_the_models_words_are_kept_with_the_built_model(monkeypatch, env):
    async def script(turn):
        turn.hooks.on_text("已按口径建好")
        await turn.read([SO])
        await turn.try_model(INPUT)

    built = build_with(monkeypatch, env, script)
    assert built["note"] == "已按口径建好"
    # Not shown as it goes: the AI says it in whatever language it picks.
    assert not any("text" in state for state in env.states)


# ---- words that hold for any objects ------------------------------------------------------
#
# A model for objects is run for others than it was built for: its question with them left open
# (generic) and its path, parameters and definitions are to name none of those. Two networks: a
# supply chain's products by code and a World Cup's teams, whose names come from the run's items.

SUPPLY_KN = {
    "id": "kn-1",
    "name": "供应链",
    "objectTypes": {"product": {"id": "product", "name": "产品", "properties": []}, "so": KN["objectTypes"]["so"]},
    "relations": [],
}
SUPPLY_QUESTION = "如果 382-000005 北斗导航农机驾驶仪还没交付的销售订单取消 50%，在途采购最多能少买多少？"
SUPPLY_GENERIC = "如果{objects}还没交付的销售订单取消 50%，在途采购最多能少买多少？"
# The path as laid out for the question: its first step names the product.
NAMED_PATH = {
    "steps": [
        {**PATH["steps"][0], "label": "382-000005 的取消订单行", "does": "找出北斗导航农机驾驶仪未交付的订单行，按 50% 取消"},
        PATH["steps"][1],
    ]
}
FOR_ANY = {"s1": {"label": "所选产品的取消订单行", "does": "找出所选产品未交付的订单行，按 50% 取消"}}
PRODUCTS = {**OBJECTS, "label": "变更的产品", "object_type": "product", "key": "code", "default": ["382-000005"]}
PRODUCT_QUERY = {**SO, "query": "MATCH (p:product)<-[:of]-(s:so) WHERE p.code IN $objects RETURN p.code AS code, s.qty AS q"}


def named_result(key="382-000005", name="北斗导航农机驾驶仪", summary="最多可少买 326 元"):
    """The run as the default reads it: its first step lists the object by its code, with its name."""
    run = with_steps({"s1": {"value": 100, "unit": "台", "items": [{"name": name, "key": key, "value": 100}]}, "s2": {"value": 326, "unit": "元"}})
    run["result"]["summary"] = summary
    return run


def supply_build(monkeypatch, env, script, **more):
    env.script_answers = [named_result()]
    return build_with(
        monkeypatch, env, script, path=NAMED_PATH, kn=SUPPLY_KN, question=SUPPLY_QUESTION, objects=["382-000005"], **more
    )


def for_any(**more):
    return {**INPUT, "params": [*INPUT["params"], PRODUCTS], "generic": SUPPLY_GENERIC, "path_text": FOR_ANY, **more}


def test_a_model_for_objects_keeps_its_question_for_any_and_its_path_written_for_any(monkeypatch, env):
    answers = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        answers.append(await turn.try_model(for_any()))

    built = supply_build(monkeypatch, env, script)
    model = built["model"]
    # The question is the user's as asked; the one for any objects is kept beside it.
    assert model["question"] == SUPPLY_QUESTION and model["generic"] == SUPPLY_GENERIC
    # Only the words of the step written again change.
    assert model["path"] == {"steps": [{**NAMED_PATH["steps"][0], **FOR_ANY["s1"]}, NAMED_PATH["steps"][1]]}
    assert "checks" not in model and "texts" not in json.loads(answers[0])
    # The checks read the path as written for any objects.
    assert env.check_calls[0][1] == model["path"]


def test_a_question_for_any_objects_that_does_not_hold_goes_back_and_past_the_rounds_is_not_kept(monkeypatch, env):
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        for generic in (None, "如果{objects}（北斗导航农机驾驶仪）还没交付的销售订单取消 30%？"):
            tries.append(await turn.try_model(for_any(generic=generic)))
        while not turn.done() and len(tries) < 5:
            tries.append(await turn.try_model(for_any(generic="如果所选产品还没交付的销售订单取消 50%？")))

    built = supply_build(monkeypatch, env, script)
    assert len(tries) == CHECK_ROUNDS + 1
    checks = [json.loads(answer).get("checks") for answer in tries]
    assert "须在 try_model 的 generic 中写出问题的通用写法" in checks[0]
    # The name the run gives the product, and a number the question does not have, go back.
    assert "generic 仍写着这批对象（北斗导航农机驾驶仪）" in checks[1] and "generic 中的数字 30 不在用户问题中" in checks[1]
    # Past the rounds the model is kept, without it, and that is said with it.
    assert checks[2] is None
    assert "generic" not in built["model"] and built["model"]["path"]["steps"][0]["label"] == "所选产品的取消订单行"
    assert built["model"]["checks"] == ["未能生成与对象无关的问题写法；换用其他对象时，卡片仍显示原问题"]


def test_a_path_that_still_names_the_objects_goes_back_and_a_step_written_again_that_does_not_hold_keeps_its_words(monkeypatch, env):
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        tries.append(await turn.try_model(for_any(path_text={"s1": {"does": "找出所选产品未交付的订单行，按 30% 取消"}})))
        tries.append(await turn.try_model(for_any()))

    built = supply_build(monkeypatch, env, script)
    first = json.loads(tries[0])
    assert first["texts"] == "path_text 中步骤 s1 的改写未采用，该步保留原文：数字 30 不在该步原文中，只改对象指代，数字不变"
    assert "第 01 步「382-000005 的取消订单行」仍写着这批对象（382-000005、北斗导航农机驾驶仪）" in first["checks"]
    # Written again as asked, it is taken and the model kept.
    assert "checks" not in json.loads(tries[1]) and "checks" not in built["model"]
    assert built["model"]["path"]["steps"][0]["does"] == "找出所选产品未交付的订单行，按 50% 取消"


def test_a_model_still_lacking_has_what_its_words_lack_said_with_what_it_lacks(monkeypatch, env):
    answers = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        answers.append(await turn.try_model(for_any(generic=None)))

    env_result = named_result(summary="")
    env.script_answers = [env_result]
    built = build_with(
        monkeypatch, env, script, path=NAMED_PATH, kn=SUPPLY_KN, question=SUPPLY_QUESTION, objects=["382-000005"]
    )
    report = json.loads(answers[0])
    assert "须在 try_model 的 generic 中写出问题的通用写法" in report["texts"] and "checks" not in report
    assert env.check_calls == []
    assert "未能生成与对象无关的问题写法；换用其他对象时，卡片仍显示原问题" in built["model"]["checks"]


CUP_KN = {
    "id": "kn-cup",
    "name": "世界杯",
    "objectTypes": {"team": {"id": "team", "name": "球队", "properties": [{"name": "code", "type": "string", "label": "代码"}]}},
    "relations": [],
}
CUP_QUESTION = "如果阿根廷队少打 3 场小组赛，进球数会少多少？"
CUP_GENERIC = "如果{objects}少打 3 场小组赛，进球数会少多少？"
TEAMS = {"name": "objects", "label": "少打比赛的球队", "type": "objects", "object_type": "team", "key": "code", "default": ["ARG"]}
GOALS = {"name": "goals", "step": "s1", "purpose": "各队进球", "query": "MATCH (t:team) WHERE t.code IN $objects RETURN t.code AS code, t.goals AS g"}


def test_a_result_for_other_objects_that_still_names_those_built_for_goes_back(monkeypatch, env):
    """Built for 阿根廷 (ARG), the model is tried for FRA: a summary its script wrote 阿根廷 into is
    the same whichever team it is run for, and goes back as the checks' findings do."""
    path = {"steps": [{**PATH["steps"][0], "label": "少打的比赛", "does": "所选球队少打的小组赛", "types": ["team"]}, PATH["steps"][1]]}
    argentina = named_result(key="ARG", name="阿根廷", summary="少进 5 球")
    france = named_result(key="FRA", name="法国", summary="阿根廷少进 5 球")
    for_france = [france, named_result(key="FRA", name="法国", summary="少进 4 球")]
    env.script_answers = lambda values: (for_france.pop(0) if len(for_france) > 1 else for_france[0]) if values["objects"] == ["FRA"] else argentina
    env.cypher_answer = lambda query: ([{"code": "FRA"}], False) if "NOT t.code IN $objects" in query else ([{"code": "ARG"}], False)
    tries = []

    async def script(turn):
        await turn.read([GOALS])
        while not turn.done() and len(tries) < 5:
            tries.append(await turn.try_model({**INPUT, "params": [*INPUT["params"], TEAMS], "generic": CUP_GENERIC}))

    built = build_with(monkeypatch, env, script, path=path, kn=CUP_KN, question=CUP_QUESTION, objects=["ARG"])
    assert len(tries) == 2
    assert "将变更对象换为 FRA 试算，以下结果文字仍写着建模时的对象（阿根廷），换了对象也不变，说明是脚本写死的：\n- summary：「阿根廷少进 5 球」\n" in json.loads(tries[0])["checks"]
    assert built["model"]["generic"] == CUP_GENERIC and "checks" not in built["model"]


PLAYERS_KN = {
    "id": "kn-cup",
    "name": "世界杯",
    "objectTypes": {"player": {"id": "player", "name": "球员", "properties": [{"name": "code", "type": "string", "label": "编号"}]}},
    "relations": [],
}
MESSI_QUESTION = "如果梅西少进2个球，阿根廷是否还能夺冠"
# His team is the one he decides: said by how it relates, not by its name.
MESSI_GENERIC = "如果{objects}少进2个球，其所在球队是否还能夺冠"
PLAYERS = {"name": "objects", "label": "少进球的球员", "type": "objects", "object_type": "player", "key": "code", "default": ["P-14758"]}
PLAYER_GOALS = {"name": "goals", "step": "s1", "purpose": "球员进球", "query": "MATCH (t:player) WHERE t.code IN $objects RETURN t.code AS code"}


def test_what_the_question_calls_the_objects_is_looked_for_in_the_path_as_their_names_are(monkeypatch, env):
    """The run names him Lionel Messi; the question calls him 梅西, and so does a step the AI did not
    write again: that step names him whichever player the model is run for, and goes back."""
    path = {
        "steps": [
            {**PATH["steps"][0], "label": "梅西的进球", "does": "找出梅西的全部进球，其中 2 个不计", "types": ["player"]},
            {**PATH["steps"][1], "label": "阿根廷能否夺冠", "does": "由梅西少进的球所处场次，判断阿根廷是否仍能夺冠"},
        ]
    }
    messi = named_result(key="P-14758", name="Lionel Messi", summary="少进 2 球后仍夺冠")
    mbappe = named_result(key="P-64077", name="Kylian Mbappé", summary="少进 2 球后仍夺冠")
    env.script_answers = [messi, mbappe, messi, mbappe]
    env.cypher_answer = lambda query: ([{"k": "P-64077"}], False) if "NOT " in query else ([{"code": "P-14758"}], False)
    first_text = {"s1": {"label": "所选球员的进球", "does": "找出所选球员的全部进球，其中 2 个不计"}}
    all_text = {**first_text, "s2": {"label": "其所在球队能否夺冠", "does": "由所选球员少进的球所处场次，判断其所在球队是否仍能夺冠"}}
    tries = []

    async def script(turn):
        await turn.read([PLAYER_GOALS])
        for text in (first_text, all_text):
            tries.append(await turn.try_model({**INPUT, "params": [*INPUT["params"], PLAYERS], "generic": MESSI_GENERIC, "path_text": text}))

    built = build_with(monkeypatch, env, script, path=path, kn=PLAYERS_KN, question=MESSI_QUESTION, objects=["P-14758"])
    assert "第 02 步「阿根廷能否夺冠」仍写着这批对象（梅西）" in json.loads(tries[0])["checks"]
    # Written again for any player, it is kept, his team said by how it relates.
    assert "checks" not in json.loads(tries[1]) and "checks" not in built["model"]
    assert built["model"]["generic"] == MESSI_GENERIC
    assert [step["label"] for step in built["model"]["path"]["steps"]] == ["所选球员的进球", "其所在球队能否夺冠"]


def test_a_path_parameter_or_definition_that_writes_the_objects_token_goes_back(monkeypatch, env):
    """Only the question is filled in with the objects: {objects} written into a step, a parameter's
    label or a definition is shown as it is, and goes back."""
    tries = []
    filled = {"s1": {"label": "{objects}的取消订单行", "does": "找出{objects}未交付的订单行，按 50% 取消"}}

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        tries.append(await turn.try_model(for_any(path_text=filled, assumptions=["只计{objects}的订单"])))
        tries.append(await turn.try_model(for_any()))

    built = supply_build(monkeypatch, env, script)
    first = json.loads(tries[0])
    assert first["texts"] == "path_text 中步骤 s1 的改写未采用，该步保留原文：路径不填入对象，不写 {objects}，改用与 objects 参数 label 一致的集合说法"
    assert "口径第 1 条写了 {objects}：只有 generic 填入对象" in first["checks"]
    assert "checks" not in json.loads(tries[1]) and "checks" not in built["model"]
    assert built["model"]["path"]["steps"][0]["label"] == "所选产品的取消订单行"


def test_a_model_built_on_hands_its_question_for_any_objects_on(monkeypatch, env):
    """Asked again for other objects as `沿用 #27`, the generic starts from the one built on: its
    numbers are the question's, and the objects of either are named in neither."""
    base = spec.base_model_of(
        {
            "question": SUPPLY_QUESTION,
            "generic": SUPPLY_GENERIC,
            "queries": {"so": PRODUCT_QUERY["query"]},
            "code": "result = {}",
            "params": [{**PRODUCTS, "default": ["382-000005"]}],
            "assumptions": ["只算未交付部分"],
        }
    )
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        tries.append(await turn.try_model(for_any(generic="如果{objects}和 382-000005 还没交付的销售订单取消 50%，在途采购最多能少买多少？")))
        tries.append(await turn.try_model(for_any(path_text={})))

    env.script_answers = [named_result(key="526-000005", name="北斗导航农机驾驶仪 Pro")]
    path = {"steps": [{**PATH["steps"][0], "label": "所选产品的取消订单行"}, PATH["steps"][1]]}
    built = build_with(
        monkeypatch, env, script, path=path, kn=SUPPLY_KN, question="沿用 #27，对 526-000005 做同样的推演",
        objects=["526-000005"], base_model=base,
    )
    # The code of the model built on is one of those named.
    assert "generic 仍写着这批对象（382-000005）" in json.loads(tries[0])["checks"]
    assert built["model"]["generic"] == SUPPLY_GENERIC and built["model"]["question"] == "沿用 #27，对 526-000005 做同样的推演"
    section = env.seen[0]["user"][env.seen[0]["user"].index("## 可沿用的模型"):]
    assert f"\n原问题的通用写法：{SUPPLY_GENERIC}\n本次问题若只是沿用原问题" in section


def _try_schema(turn):
    return turn.tools["try_model"].parameters["properties"]


def test_the_builder_is_asked_for_words_for_any_objects_only_when_the_page_takes_a_model_for_them(monkeypatch, env):
    base = spec.base_model_of(
        {"generic": SUPPLY_GENERIC, "queries": {"so": SO["query"]}, "code": "result = {}", "params": [SHARE]}
    )
    seen = []

    async def script(turn):
        seen.append(_try_schema(turn))
        await turn.read([SO])
        await turn.try_model(INPUT)

    build_with(monkeypatch, env, script, base_model=base)
    build_with(monkeypatch, env, script, base_model=base, capabilities=["objects"])
    off, on = env.seen[0]["user"], env.seen[1]["user"]
    assert "generic" not in seen[0] and "path_text" not in seen[0]
    assert "## 与具体对象无关的文字" not in off and "原问题的通用写法" not in off
    assert seen[1]["generic"]["type"] == "string" and "{objects}" in seen[1]["generic"]["description"]
    assert list(seen[1]["path_text"]["properties"]) == ["s1", "s2"] and seen[1]["path_text"]["additionalProperties"] is False
    # Asked after the objects, with how the question is written for any of them.
    texts = on[on.index("## 变更对象"):on.index("## 可沿用的模型")]
    assert "\n\n## 与具体对象无关的文字\n" in texts
    assert "换成恰好一个 {objects}" in texts and "path_text" in texts and "findings 记录建模时读到的数据" in texts
    assert f"原问题的通用写法：{SUPPLY_GENERIC}" in on


@pytest.mark.parametrize("more", [{}, {"capabilities": ["objects"]}])
def test_a_model_without_an_objects_parameter_keeps_no_question_for_any_and_its_path_as_laid_out(monkeypatch, env, more):
    async def script(turn):
        await turn.read([SO])
        await turn.try_model({**INPUT, "generic": "取消{objects}的订单", "path_text": {"s1": {"label": "所选订单行"}}})

    built = build_with(monkeypatch, env, script, **more)
    assert "generic" not in built["model"] and built["model"]["path"] == PATH and "checks" not in built["model"]


def test_a_question_for_any_objects_that_held_is_kept_when_a_later_try_leaves_it_out(monkeypatch, env):
    """It holds, but the trial for other objects sends the model back; the AI fixes the script and
    sends it again without generic or path_text, as path_text is given once. Both are kept."""
    _swaps(monkeypatch, [([spec.Problem("将变更对象换为 B1 试算失败", "换为 B1 试算失败")], []), ([], [])])
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        tries.append(await turn.try_model(for_any()))
        while not turn.done() and len(tries) < 5:
            tries.append(await turn.try_model(for_any(generic=None, path_text=None)))

    built = supply_build(monkeypatch, env, script)
    assert len(tries) == 2 and "checks" not in json.loads(tries[1])
    assert built["model"]["generic"] == SUPPLY_GENERIC and "checks" not in built["model"]
    assert built["model"]["path"]["steps"][0]["label"] == "所选产品的取消订单行"


def test_a_question_longer_than_a_generic_may_be_is_not_sent_back_for_one(monkeypatch, env):
    question = SUPPLY_QUESTION[:-len("在途采购最多能少买多少？")] + "在途采购、库存和产能都按当前计划计算，" * 20 + "最多能少买多少？"
    generic = question.replace("382-000005 北斗导航农机驾驶仪", "{objects}")
    assert len(generic) > spec.GENERIC_CHARS
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        while not turn.done() and len(tries) < 5:
            tries.append(await turn.try_model(for_any(generic=generic)))

    env.script_answers = [named_result()]
    built = build_with(
        monkeypatch, env, script, path=NAMED_PATH, kn=SUPPLY_KN, question=question, objects=["382-000005"]
    )
    # Kept at the first try, without it and without a word of it.
    assert len(tries) == 1 and "checks" not in json.loads(tries[0])
    assert "generic" not in built["model"] and "checks" not in built["model"] and built["model"]["question"] == question


def test_a_model_for_objects_has_its_checks_and_its_trials_for_other_and_no_objects_go_back_in_one_round(monkeypatch, env):
    """A switch that changes nothing, a result for another player that still names 梅西, and a script
    that fails for a player with no data are all found with the first whole try, and go back in one
    round: the trials run with the checks, not after them."""
    inert = spec.Problem("开关「只计小组赛」启用后，结论与各步骤数值均未变化", "开关「只计小组赛」启用后，结论与各步骤数值均未变化")
    env.check_answers = [[inert], []]
    path = {
        "steps": [
            {**PATH["steps"][0], "label": "所选球员的进球", "does": "找出所选球员的全部进球，其中 2 个不计", "types": ["player"]},
            {**PATH["steps"][1], "label": "其所在球队能否夺冠", "does": "判断其所在球队是否仍能夺冠"},
        ]
    }
    messi = named_result(key="P-14758", name="Lionel Messi", summary="少进 2 球后仍夺冠")
    mbappe = named_result(key="P-64077", name="Kylian Mbappé", summary="少进 2 球后仍夺冠")
    mbappe["result"]["steps"]["s1"]["calc"] = "本届梅西共进球 8 个"
    failed = SandboxError(
        "Traceback (most recent call last):\nValueError: Cannot set a DataFrame with multiple columns to the single column delay_days\n",
        "script",
    )

    def answer(values):
        fixed = env.script_calls[-1][0].endswith("# fixed")
        if values["objects"] == ["P-64077"]:
            return named_result(key="P-64077", name="Kylian Mbappé") if fixed else mbappe
        if values["objects"] == ["__no_object__"] and not fixed:
            return failed
        return messi

    env.script_answers = answer
    env.cypher_answer = lambda query: ([{"k": "P-64077"}], False) if "NOT " in query else ([{"code": "P-14758"}], False)
    tries = []
    code = 'name = "梅西"\nresult = {}'

    async def script(turn):
        await turn.read([PLAYER_GOALS])
        for written in (code, f"{code}\n# fixed"):
            tries.append(await turn.try_model({**INPUT, "params": [*INPUT["params"], PLAYERS], "generic": MESSI_GENERIC, "code": written}))

    built = build_with(monkeypatch, env, script, path=path, kn=PLAYERS_KN, question=MESSI_QUESTION, objects=["P-14758"])
    checks = json.loads(tries[0])["checks"]
    assert inert in checks
    assert "以下结果文字仍写着建模时的对象（梅西）" in checks and "脚本第 1 行写着这些词" in checks
    assert "以变更对象在数据中没有记录的情况试算（换为任何对象都没有的编码 __no_object__" in checks
    assert "ValueError: Cannot set a DataFrame with multiple columns to the single column delay_days" in checks
    # One round: the second try is checked as the second round, and kept.
    assert {s["round"] for s in env.states if s.get("phase") == "checking"} == {1, 2}
    assert "checks" not in json.loads(tries[1]) and "checks" not in built["model"]
    assert {"objects": ["__no_object__"]} in env.cypher_parameters


# ---- reading a question for any objects back --------------------------------------------------
#
# A generic is read back with one object and several put in, as the page puts them: what does not
# read well for another number of them (这两个产品 with one) is corrected when the correction holds,
# else goes back. Each generic is read once.

TWO_QUESTION = "如果 623-000034、623-000035 这两个产品停产 30 天，交付会少多少？"
TWO_GENERIC = "如果{objects}这两个产品停产 30 天，交付会少多少？"
TWO_FIXED = "如果{objects}停产 30 天，交付会少多少？"
TWO = ["623-000034", "623-000035"]
TWO_PROBLEM = "填入 1 个对象时仍写着「这两个产品」"


def two_build(monkeypatch, env, script, objects=TWO, **more):
    return build_with(monkeypatch, env, script, kn=SUPPLY_KN, question=TWO_QUESTION, objects=objects, **more)


def two_try(**more):
    return {**INPUT, "params": [*INPUT["params"], PRODUCTS], "generic": TWO_GENERIC, **more}


def test_a_question_for_any_objects_that_reads_wrong_for_another_count_is_taken_as_read_back_and_read_once(monkeypatch, env):
    env.heard = lambda generic, shown: Heard(False, TWO_PROBLEM, TWO_FIXED, "shown") if generic == TWO_GENERIC else Heard(True)
    inert = "开关「先用库存抵减」停用后，结论与各步骤数值均未变化"
    env.check_answers = [[inert], [inert], []]
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        # The correction given back, and the generic sent again as it was, are not read again.
        for generic in (TWO_GENERIC, TWO_FIXED, TWO_GENERIC):
            tries.append(json.loads(await turn.try_model(two_try(generic=generic))))

    built = two_build(monkeypatch, env, script)
    # Put in as the page puts it: one object, and the two.
    assert env.read_backs == [
        (TWO_GENERIC, [(1, "如果623-000034这两个产品停产 30 天，交付会少多少？"), (2, "如果623-000034、623-000035这两个产品停产 30 天，交付会少多少？")])
    ]
    # Taken at once, taking no round; the AI is told what it is now.
    assert tries[0]["generic"] == wi.text("build.readback.fixed", problem=TWO_PROBLEM, generic=TWO_FIXED)
    assert "generic" not in tries[0]["checks"] and "generic" not in tries[1]
    assert built["model"]["generic"] == TWO_FIXED and "checks" not in built["model"]


def test_a_read_back_correction_may_drop_the_count_of_the_objects_built_for_or_on(monkeypatch, env):
    # A count in digits names the objects as well: dropped from the generic, it is not a number lost.
    env.heard = lambda generic, shown: Heard(False, TWO_PROBLEM, TWO_FIXED, "shown")
    tries = []

    def script(generic):
        async def run(turn):
            await turn.read([PRODUCT_QUERY])
            tries.append(json.loads(await turn.try_model(two_try(generic=generic))))

        return run

    question = "如果 623-000034、623-000035 这2个产品停产 30 天，交付会少多少？"
    built = build_with(
        monkeypatch, env, script("如果{objects}这2个产品停产 30 天，交付会少多少？"),
        kn=SUPPLY_KN, question=question, objects=TWO,
    )
    assert tries[0]["generic"] == wi.text("build.readback.fixed", problem=TWO_PROBLEM, generic=TWO_FIXED)
    assert built["model"]["generic"] == TWO_FIXED and "checks" not in built["model"]
    # Built on a model for 4 whose generic still counts them: that count is dropped as well.
    base = spec.base_model_of(
        {
            "question": "如果 A-1、A-2、A-3、A-4 这4个产品停产 30 天，交付会少多少？",
            "generic": "如果{objects}这4个产品停产 30 天，交付会少多少？",
            "queries": {"so": PRODUCT_QUERY["query"]},
            "code": "result = {}",
            "params": [{**PRODUCTS, "default": ["A-1", "A-2", "A-3", "A-4"]}],
            "assumptions": ["只算未交付部分"],
        }
    )
    built = build_with(
        monkeypatch, env, script("如果{objects}这4个产品停产 30 天，交付会少多少？"),
        kn=SUPPLY_KN, question="沿用 #27，对 623-000034、623-000035 做同样的推演", objects=TWO, base_model=base,
    )
    assert built["model"]["generic"] == TWO_FIXED and "checks" not in built["model"]


def test_a_generic_read_wrong_goes_back_once_and_handed_in_again_as_it_was_is_kept(monkeypatch, env):
    # The correction names one of the objects: it does not hold, and what reads wrong goes back.
    # The AI hands the same generic in again: the reader may be wrong (HTF, 1207c: 「如果{objects}的
    # 价格上涨…」 read as not reading well, sent back each round and dropped), so it is kept.
    env.heard = lambda generic, shown: Heard(False, TWO_PROBLEM, "如果{objects}（623-000034）停产 30 天，交付会少多少？", "- 填入 1 个对象：…")
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        while not turn.done() and len(tries) < 5:
            tries.append(json.loads(await turn.try_model(two_try())))

    built = two_build(monkeypatch, env, script)
    told = wi.text("build.readback.told", problem=TWO_PROBLEM, examples="- 填入 1 个对象：…")
    assert told in tries[0]["checks"]
    assert len(tries) == 2 and "checks" not in tries[1] and len(env.read_backs) == 1
    assert built["model"]["generic"] == TWO_GENERIC and "checks" not in built["model"]


def test_generics_each_read_wrong_go_back_and_past_the_rounds_none_is_kept(monkeypatch, env):
    # What is shown is the generic put in, so what goes back of each is its own.
    env.heard = lambda generic, shown: Heard(False, TWO_PROBLEM, None, f"- 填入 1 个对象：{generic}")
    generics = [
        TWO_GENERIC,
        "如果{objects}这两种产品停产 30 天，交付会少多少？",
        "如果{objects}两个产品停产 30 天，交付会少多少？",
        "如果{objects}这一对产品停产 30 天，交付会少多少？",
        "如果{objects}这双产品停产 30 天，交付会少多少？",
    ]
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        while not turn.done() and len(tries) < 5:
            tries.append(json.loads(await turn.try_model(two_try(generic=generics[len(tries)]))))

    built = two_build(monkeypatch, env, script)
    for generic, tried in zip(generics, tries[:CHECK_ROUNDS]):
        assert wi.text("build.readback.told", problem=TWO_PROBLEM, examples=f"- 填入 1 个对象：{generic}") in tried["checks"]
    assert len(tries) == CHECK_ROUNDS + 1 and len(env.read_backs) == CHECK_ROUNDS + 1
    # Past the rounds the model is kept, without it, and that is said with it.
    assert "generic" not in built["model"]
    assert built["model"]["checks"] == ["未能生成与对象无关的问题写法；换用其他对象时，卡片仍显示原问题"]


def test_a_read_back_that_could_not_be_had_keeps_the_generic(monkeypatch, env):
    env.check_answers = [["开关「先用库存抵减」停用后，结论与各步骤数值均未变化"], []]
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        while not turn.done() and len(tries) < 5:
            tries.append(json.loads(await turn.try_model(two_try())))

    built = two_build(monkeypatch, env, script)
    assert len(tries) == 2 and len(env.read_backs) == 1
    assert built["model"]["generic"] == TWO_GENERIC and "checks" not in built["model"]
    # Nor are its lines read again when their reading could not be had.
    assert len(env.lines_read) == 1


def test_no_read_back_without_another_count_to_show_or_without_objects(monkeypatch, env):
    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        await turn.try_model(two_try())

    async def plain(turn):
        await turn.read([SO])
        await turn.try_model({**INPUT, "generic": TWO_GENERIC})

    async def lacking(turn):
        await turn.read([PRODUCT_QUERY])
        await turn.try_model(two_try(assumptions=[]))

    # Built for one object and no others found: one reads as the question did.
    built = two_build(monkeypatch, env, script, objects=["623-000034"])
    assert built["model"]["generic"] == TWO_GENERIC
    # Its path, parameters and definitions are read for 4 all the same; with no run for a count but
    # 1 (the one for no objects), none of its result.
    assert [{(line.part, line.count) for line in lines} for lines in env.lines_read] == [{("fixed", 4)}]
    # A model without objects, and a try still lacking, are not read.
    two_build(monkeypatch, env, plain, objects=None, capabilities=["objects"])
    two_build(monkeypatch, env, lacking)
    assert env.read_backs == [] and len(env.lines_read) == 1


# ---- objects the key finds none of ------------------------------------------------------------

COPPER_QUESTION = "如果铜还没交付的销售订单取消 50%，在途采购最多能少买多少？"
COPPER_GENERIC = "如果{objects}还没交付的销售订单取消 50%，在途采购最多能少买多少？"


def copper_try(default=None, **more):
    products = {**PRODUCTS, "default": default} if default else PRODUCTS
    return {**INPUT, "params": [*INPUT["params"], products], "generic": COPPER_GENERIC, **more}


def copper_build(monkeypatch, env, script, **more):
    return build_with(monkeypatch, env, script, kn=SUPPLY_KN, question=COPPER_QUESTION, **more)


def test_objects_the_ai_chose_that_its_key_finds_none_of_go_back_until_found(monkeypatch, env):
    env.missing = lambda param: [code for code in param["default"] if code == "铜"]
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        for default in (["铜"], ["CU-1"]):
            tries.append(json.loads(await turn.try_model(copper_try(default))))

    built = copper_build(monkeypatch, env, script, capabilities=["objects"])
    told = tries[0]["checks"]
    assert "变更对象 铜 在对象类 产品（product）的 code 中一个也没有找到" in told
    assert "请先用 read_data 查到它们的 code，把 default 改为查到的取值" in told
    assert "checks" not in tries[1] and "checks" not in built["model"]
    assert env.missing_calls == [["铜"], ["CU-1"]]


def test_objects_not_found_go_back_with_a_run_they_make_fail(monkeypatch, env):
    # Names given as codes read nothing, and a script may fail on that: the codes are what to fix.
    env.missing = lambda param: [code for code in param["default"] if code == "铜"]
    env.script_answers = [SandboxError("Traceback\nValueError: Cannot set a DataFrame with multiple columns\n", "script"), RESULT]
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        for default in (["铜"], ["CU-1"]):
            tries.append(await turn.try_model(copper_try(default)))

    built = copper_build(monkeypatch, env, script, capabilities=["objects"])
    assert "变更对象 铜 在对象类 产品（product）的 code 中一个也没有找到" in tries[0]
    assert tries[0].endswith("ValueError: Cannot set a DataFrame with multiple columns\n")
    assert "checks" not in built["model"] and env.missing_calls == [["铜"], ["CU-1"]]


def test_bound_objects_not_found_go_back_once_then_are_said(monkeypatch, env):
    env.missing = lambda param: list(param["default"])
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        while not turn.done() and len(tries) < 5:
            tries.append(json.loads(await turn.try_model(copper_try())))

    built = copper_build(monkeypatch, env, script, objects=["铜"])
    assert "这批对象由提问时给定，不能更换" in tries[0]["checks"]
    # The network may have none of them: told once, then only said with the model.
    assert len(tries) == 2 and "checks" not in tries[1]
    assert built["model"]["checks"] == ["变更对象 铜 在产品中未找到，结果不含它们的数据"]


def test_objects_partly_found_are_only_said_unless_the_ai_chose_them(monkeypatch, env):
    env.missing = lambda param: ["B-200"]
    question = "如果 A-100、B-200 还没交付的销售订单取消 50%，在途采购最多能少买多少？"
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        tries.append(json.loads(await turn.try_model(copper_try(["A-100", "B-200"]))))

    built = build_with(monkeypatch, env, script, kn=SUPPLY_KN, question=question, objects=["A-100", "B-200"])
    assert "checks" not in tries[0]
    assert built["model"]["checks"] == ["变更对象 B-200 在产品中未找到，结果不含它们的数据"]
    tries.clear()
    build_with(monkeypatch, env, script, kn=SUPPLY_KN, question=question, capabilities=["objects"])
    assert "变更对象中的 B-200 在对象类 产品（product）的 code 中没有找到" in tries[0]["checks"]


def test_objects_are_looked_for_once_a_build(monkeypatch, env):
    env.check_answers = [["开关「先用库存抵减」停用后，结论与各步骤数值均未变化"], ["开关「先用库存抵减」启用后，结论与各步骤数值均未变化"], []]
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        while not turn.done() and len(tries) < 5:
            tries.append(await turn.try_model(copper_try()))

    copper_build(monkeypatch, env, script, objects=["CU-1"])
    assert len(tries) == 3 and env.missing_calls == [["CU-1"]]


def test_objects_not_found_in_a_try_still_lacking_do_not_keep_it_lacking(monkeypatch, env):
    env.missing = lambda param: list(param["default"])
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        tries.append(json.loads(await turn.try_model(copper_try(assumptions=[]))))
        while not turn.done() and len(tries) < 5:
            tries.append(json.loads(await turn.try_model(copper_try())))

    built = copper_build(monkeypatch, env, script, objects=["铜"])
    # Said with what the try lacks, not taken as told: once whole, it goes back.
    assert "一个也没有找到" in tries[0]["texts"] and "checks" not in tries[0]
    assert "一个也没有找到" in tries[1]["checks"]
    assert len(tries) == 3 and built["model"]["checks"] == ["变更对象 铜 在产品中未找到，结果不含它们的数据"]


# ---- values that change with the scenario -----------------------------------------------------
#
# Where the page fills in the values of the scenario shown ("values"), the question and the steps
# that write a parameter's value leave it open as {name} (templates); the path stays as written with
# the defaults. Doubts about what is left open go back once, the model kept meanwhile.

VALUES = ["objects", "values"]
HTF_QUESTION = "如果原油价格上涨 20%，下游化工企业利润会下降多少？"
HTF_TEMPLATE = "如果原油价格上涨 {oil_rise}%，下游化工企业利润会下降多少？"
HTF_PATH = {
    "steps": [
        {"id": "s1", "label": "原油价格上涨20%", "does": "原油价格按上涨 20% 计", "types": [], "relations": [], "after": []},
        {"id": "s2", "label": "下游企业利润下降", "does": "按成本占比推算利润下降", "types": [], "relations": [], "after": ["s1"]},
    ]
}
HTF_PATH_TEXT = {"s1": {"label": "原油价格上涨{oil_rise}%", "does": "原油价格按上涨 {oil_rise}% 计"}}
OIL = {"name": "oil_rise", "label": "原油涨幅", "type": "number", "default": 20, "unit": "%", "at": "s1"}


def htf_try(**more):
    return {"params": [OIL], "assumptions": ["只算直接成本"], "code": "result = {}", **more}


def opened(**more):
    return htf_try(question_template=HTF_TEMPLATE, path_text=HTF_PATH_TEXT, **more)


def htf_build(monkeypatch, env, script, **more):
    return build_with(monkeypatch, env, script, path=HTF_PATH, question=HTF_QUESTION, capabilities=VALUES, **more)


def holds(model):
    """The model's templates are its words with the defaults put in, and its path has none."""
    templates, params = model.get("templates") or {}, model["params"]
    if templates.get("question"):
        assert spec.same_text(spec.fill_values(templates["question"], params), model["question"])
    steps = {step["id"]: step for step in model["path"]["steps"]}
    for sid, fields in (templates.get("steps") or {}).items():
        for name, text in fields.items():
            assert spec.same_text(spec.fill_values(text, params), steps[sid][name])
    assert not any("{" in step["label"] + step["does"] for step in model["path"]["steps"])


def test_the_texts_of_a_model_without_objects_follow_its_settings(monkeypatch, env):
    tries = []

    async def script(turn):
        await turn.read([SO])
        tries.append(json.loads(await turn.try_model(htf_try())))
        tries.append(json.loads(await turn.try_model(opened())))

    built = htf_build(monkeypatch, env, script)
    # Passed but writing 20 where it leaves nothing open: back once, taking no round.
    doubts = tries[0]["checks"]
    assert doubts.startswith(wi.text("build.values.soft_head"))
    assert "用户问题写着 20，是参数「原油涨幅」（oil_rise）的默认值，但没有写成 {oil_rise}" in doubts
    assert "第 01 步「原油价格上涨20%」写着 20" in doubts
    assert {s["round"] for s in env.states if s.get("phase") == "checking"} == {1}
    model = built["model"]
    assert model["templates"] == {"question": HTF_TEMPLATE, "steps": HTF_PATH_TEXT}
    assert model["path"] == HTF_PATH and model["question"] == HTF_QUESTION
    holds(model)
    assert "checks" not in tries[1] and "checks" not in model


def test_a_passed_model_sent_back_for_doubts_is_kept_when_the_next_try_is_worse_or_never_comes(monkeypatch, env):
    monkeypatch.setattr(build, "CHECK_ROUNDS", 0)
    env.check_answers = [[], ["开关「先用库存抵减」停用后，结论与各步骤数值均未变化"]]

    async def worse(turn):
        await turn.read([SO])
        await turn.try_model(htf_try(code="result = {} # passed"))
        await turn.try_model(opened(code="result = {} # worse"))

    built = htf_build(monkeypatch, env, worse)
    assert built["model"]["code"] == "result = {} # passed"
    assert "checks" not in built["model"] and "templates" not in built["model"]
    # The AI answers in words instead, or runs out of time: the one that passed is kept.
    env.check_answers = [[]]

    async def gone(turn):
        await turn.read([SO])
        await turn.try_model(htf_try(code="result = {} # passed"))

    async def slow(turn):
        await gone(turn)
        await asyncio.sleep(5)

    for script, stage in ((gone, None), (slow, timed(env))):
        built = htf_build(monkeypatch, env, script, stage=stage)
        assert built["model"]["code"] == "result = {} # passed" and "checks" not in built["model"]


def test_doubts_send_back_at_most_once_a_build_and_never_reach_the_checks(monkeypatch, env):
    tries = []

    async def script(turn):
        await turn.read([SO])
        tries.append(json.loads(await turn.try_model(htf_try())))
        # A question_template that does not give the question back is a doubt of its own.
        tries.append(json.loads(await turn.try_model(htf_try(question_template="如果原油价格上调 {oil_rise}%，利润会降多少？"))))

    built = htf_build(monkeypatch, env, script)
    assert tries[0]["checks"].startswith(wi.text("build.values.soft_head"))
    assert len(tries) == 2 and "checks" not in tries[1]
    assert "checks" not in built["model"] and "templates" not in built["model"]


def test_a_doubt_said_only_with_a_lacking_try_is_said_again_when_whole(monkeypatch, env):
    tries = []

    async def script(turn):
        await turn.read([SO])
        tries.append(json.loads(await turn.try_model(htf_try(assumptions=[]))))
        tries.append(json.loads(await turn.try_model(htf_try())))

    htf_build(monkeypatch, env, script)
    unmarked = "用户问题写着 20，是参数「原油涨幅」（oil_rise）的默认值"
    assert unmarked in tries[0]["texts"] and "checks" not in tries[0]
    assert tries[1]["checks"].startswith(wi.text("build.values.soft_head")) and unmarked in tries[1]["checks"]


def test_a_reused_question_template_that_no_longer_holds_is_dropped_silently(monkeypatch, env):
    env.check_answers = [["开关「先用库存抵减」停用后，结论与各步骤数值均未变化"], []]
    rise = {**OIL, "name": "rise"}
    tries = []

    async def script(turn):
        await turn.read([SO])
        tries.append(json.loads(await turn.try_model(opened())))
        # The parameter renamed, the template given before no longer holds and is not given again.
        tries.append(json.loads(await turn.try_model(htf_try(params=[rise]))))

    built = htf_build(monkeypatch, env, script)
    said = tries[1]["checks"]
    assert "按默认值填回后为" not in said and wi.text("spec.values.slot", where="question_template", name="oil_rise") not in said
    assert "没有写成 {rise}" in said
    assert "templates" not in built["model"] and built["model"]["path"] == HTF_PATH
    # Left out while it still holds, it is kept.
    env.check_calls.clear()

    async def again(turn):
        await turn.read([SO])
        await turn.try_model(opened())
        await turn.try_model(htf_try())

    assert htf_build(monkeypatch, env, again)["model"]["templates"] == {"question": HTF_TEMPLATE, "steps": HTF_PATH_TEXT}


def test_a_model_for_objects_keeps_its_values_open_in_the_question_and_generic(monkeypatch, env):
    goals = {"name": "goals", "label": "少进球数", "type": "number", "default": 2, "at": "s1"}
    path = {
        "steps": [
            {**PATH["steps"][0], "label": "梅西的进球", "does": "找出梅西的全部进球，其中 2 个不计", "types": ["player"]},
            {**PATH["steps"][1], "label": "阿根廷能否夺冠", "does": "由梅西少进的球所处场次，判断阿根廷是否仍能夺冠"},
        ]
    }
    path_text = {
        "s1": {"label": "所选球员的进球", "does": "找出所选球员的全部进球，其中 {goals} 个不计"},
        "s2": {"label": "其所在球队能否夺冠", "does": "由所选球员少进的球所处场次，判断其所在球队是否仍能夺冠"},
    }
    generic = "如果{objects}少进{goals}个球，其所在球队是否还能夺冠"
    template = "如果梅西少进{goals}个球，阿根廷是否还能夺冠"
    env.script_answers = [named_result(key="P-14758", name="Lionel Messi", summary="少进 2 球后仍夺冠")]
    tries = []

    async def script(turn):
        await turn.read([PLAYER_GOALS])
        for written in ({"s1": path_text["s1"]}, path_text):
            tries.append(json.loads(await turn.try_model(
                {**INPUT, "params": [goals, PLAYERS], "generic": generic, "question_template": template, "path_text": written}
            )))

    built = build_with(
        monkeypatch, env, script, path=path, kn=PLAYERS_KN, question=MESSI_QUESTION, objects=["P-14758"], capabilities=VALUES
    )
    model = built["model"]
    # 梅西 is what the question calls him where the generic, its values put in, has {objects}.
    assert "第 02 步「阿根廷能否夺冠」仍写着这批对象（梅西）" in tries[0]["checks"]
    assert "checks" not in tries[1] and "checks" not in model
    assert model["generic"] == generic and model["question"] == MESSI_QUESTION
    assert model["templates"] == {"question": template, "steps": {"s1": {"does": path_text["s1"]["does"]}}}
    assert [step["does"] for step in model["path"]["steps"]] == ["找出所选球员的全部进球，其中 2 个不计", path_text["s2"]["does"]]
    holds(model)


def test_value_placeholders_are_asked_for_only_when_the_page_fills_them(monkeypatch, env):
    seen, tries = [], []

    async def script(turn):
        seen.append(_try_schema(turn))
        await turn.read([SO])
        tries.append(json.loads(await turn.try_model(htf_try(path_text=HTF_PATH_TEXT, question_template=HTF_TEMPLATE))))

    built = [
        build_with(monkeypatch, env, script, path=HTF_PATH, question=HTF_QUESTION, capabilities=capabilities)["model"]
        for capabilities in (["objects"], VALUES, ["values"])
    ]
    off, on, alone = seen
    users = [entry["user"] for entry in env.seen]
    # Not filled in by the page: not asked for, and nothing of it is taken.
    assert "question_template" not in off and "## 随方案变化的文字" not in users[0]
    assert built[0]["path"] == HTF_PATH and "templates" not in built[0]
    # Filled in: asked for in the message, try_model's question_template, path_text and generic.
    assert "## 随方案变化的文字" in users[1] and "question_template" in on
    assert wi.text("build.TRY_SCHEMA.generic_values") in on["generic"]["description"]
    assert on["path_text"]["description"] == wi.text("spec.describe_kn.1").join(
        [wi.text("build.TRY_SCHEMA.path_text"), wi.text("build.TRY_SCHEMA.path_text_values")]
    )
    assert "generic" not in alone and alone["path_text"]["description"] == wi.text("build.TRY_SCHEMA.path_text_values")
    assert built[1]["templates"] == built[2]["templates"] == {"question": HTF_TEMPLATE, "steps": HTF_PATH_TEXT}


def test_a_generic_or_step_that_leaves_values_open_is_not_taken_unless_the_page_fills_them(monkeypatch, env):
    goals = {"name": "goals", "label": "少进球数", "type": "number", "default": 2}
    generic = "如果{objects}少进{goals}个球，其所在球队是否还能夺冠"
    path = {"steps": [{**PATH["steps"][0], "does": "找出所选球员的全部进球，其中 2 个不计"}, PATH["steps"][1]]}
    env.script_answers = [named_result(key="P-14758", name="Lionel Messi", summary="少进 2 球后仍夺冠")]
    tries = []

    async def script(turn):
        await turn.read([PLAYER_GOALS])
        path_text = {"s1": {"does": "找出所选球员的全部进球，其中 {goals} 个不计"}}
        tries.append(json.loads(await turn.try_model({**INPUT, "params": [goals, PLAYERS], "generic": generic, "path_text": path_text})))

    built = build_with(monkeypatch, env, script, path=path, kn=PLAYERS_KN, question=MESSI_QUESTION, objects=["P-14758"])
    assert "generic 中的 {goals} 页面不会填入，会原样显示" in tries[0]["checks"]
    # Not as a value placeholder that is wrong: the page fills in none, so the value is written out.
    assert tries[0]["texts"].startswith("path_text 中步骤 s1 的改写未采用，该步保留原文：{goals} 页面不会填入，会原样显示：参数取值照该步原文写出")
    assert "templates" not in built["model"] and built["model"]["path"] == path


def test_a_step_written_for_objects_is_as_laid_out_once_the_model_has_none(monkeypatch, env):
    """Words for any objects are only for a model for objects: written in a try that had one, they
    are not kept by a later try without one, which leaves only its values open."""
    env.check_answers = [["开关「先用库存抵减」停用后，结论与各步骤数值均未变化"], []]

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        await turn.try_model(for_any())
        await turn.try_model(INPUT)

    built = supply_build(monkeypatch, env, script, capabilities=VALUES)
    assert built["model"]["path"] == NAMED_PATH and "generic" not in built["model"]


def test_a_model_built_on_hands_its_values_left_open_on_only_where_the_page_fills_them(monkeypatch, env):
    goals = {"name": "goals", "label": "少进球数", "type": "number", "default": 2}
    generic = "如果{objects}少进{goals}个球，其所在球队是否还能夺冠"
    base = spec.base_model_of(
        {"generic": generic, "queries": {"goals": PLAYER_GOALS["query"]}, "code": "result = {}", "params": [goals, PLAYERS]}
    )
    env.script_answers = [named_result(key="P-1", name="C 罗", summary="少进 2 球后仍夺冠")]
    tries = []

    async def script(turn):
        await turn.read([PLAYER_GOALS])
        tries.append(json.loads(await turn.try_model({**INPUT, "params": [goals, PLAYERS], "generic": generic})))

    question = "沿用 #5，对 P-1 做同样的推演"
    for capabilities in (None, VALUES):
        build_with(
            monkeypatch, env, script, kn=PLAYERS_KN, question=question, objects=["P-1"], base_model=base, capabilities=capabilities
        )
    off, on = (entry["user"] for entry in env.seen)
    # Not filled in by the page, it is handed on with its values written out.
    assert "原问题的通用写法：如果{objects}少进2个球，其所在球队是否还能夺冠" in off
    assert "形式的标记是参数取值的占位符" not in off
    assert f"原问题的通用写法：{generic}" in on and "{参数名} 形式的标记是参数取值的占位符" in on
    # The number its value puts in is one of the question built on: the generic holds.
    assert "checks" not in tries[1]


# ---- queries that pick the objects out by what only they have -----------------------------------
#
# World Cup #2 read 梅西's goals by `p.family_name = 'Messi'`: a card for other players read his all
# the same. A query writing a value only the objects built for have goes back before the model is
# run, once, the query given one more read; after that it is only said with the model.

NAMED_PLAYERS_KN = {
    **PLAYERS_KN,
    "objectTypes": {
        "player": {
            "id": "player",
            "name": "球员",
            "properties": [
                {"name": "code", "type": "string", "label": "编号"},
                {"name": "family_name", "type": "string", "label": "姓"},
                {"name": "caps", "type": "integer", "label": "出场"},
            ],
        }
    },
}
BY_NAME = {"name": "goals", "step": "s1", "purpose": "球员进球", "query": "MATCH (g:goal)-[:by]->(p:player) WHERE p.family_name = 'Messi' RETURN g.id AS id, p.code AS code"}
BY_CODE = {**BY_NAME, "query": "MATCH (g:goal)-[:by]->(p:player) WHERE p.code IN $objects RETURN g.id AS id, p.code AS code"}
VALUES_QUERY = "MATCH (n:`player`) WHERE n.`code` IN $objects RETURN n.`code` AS k, n.`family_name` AS v0 LIMIT 10000"
PICKED = wi.text("check.said.objects_picked", names="goals", values="Messi")


def players_answer(others=()):
    """The players' family names, and those other players have as well (`others`)."""

    def answer(query):
        if "IN $values" in query:
            return [{"v": value} for value in others], False
        if query == VALUES_QUERY:
            return [{"k": "P-14758", "v0": "Messi"}, {"k": "P-64077", "v0": "Mbappé"}], False
        return ([{"k": "P-35894"}], False) if "NOT " in query else ([{"code": "P-14758"}], False)

    return answer


def players_try(**more):
    return {**INPUT, "params": [*INPUT["params"], PLAYERS], "generic": MESSI_GENERIC, **more}


def players_run(values):
    """The run for the first object it is given, named as the data names it."""
    code = values["objects"][0]
    return named_result(key=code, name={"P-14758": "Lionel Messi", "P-64077": "Kylian Mbappé"}.get(code, "Antoine Griezmann"))


def test_a_model_for_objects_that_picks_them_out_by_another_property_goes_back_once_before_it_runs_then_is_said(monkeypatch, env):
    env.cypher_answer = players_answer()
    env.script_answers = players_run
    tries = []

    async def script(turn):
        await turn.read([BY_NAME])
        while not turn.done() and len(tries) < 5:
            tries.append(await turn.try_model(players_try()))

    built = build_with(monkeypatch, env, script, kn=NAMED_PLAYERS_KN, question=MESSI_QUESTION, objects=["P-14758"])
    # Sent back before it is read or run, with where and what to do instead.
    assert "- 查询 goals：「Messi」（P-14758 的 family_name）" in tries[0] and "`<属性> IN $objects`" in tries[0]
    assert len(env.read_calls) == len(tries) - 1
    # Kept as it is the second time (the name may be a condition of the question), and said.
    assert len(tries) == 2 and "checks" not in json.loads(tries[1])
    assert built["model"]["checks"] == [PICKED]
    # Looked for once for the same queries, for the objects built for, among the type's text properties.
    assert env.cypher_calls.count(VALUES_QUERY) == 1
    assert env.cypher_parameters[env.cypher_calls.index(VALUES_QUERY)] == {"objects": ["P-14758"]}
    # Another player of that name: a condition, not him. Read through $objects: nothing to say.
    for answer, item in ((players_answer(others=["Messi"]), BY_NAME), (players_answer(), BY_CODE)):
        env.cypher_answer, tries[:] = answer, []

        async def again(turn, item=item):
            await turn.read([item])
            tries.append(await turn.try_model(players_try()))

        built = build_with(monkeypatch, env, again, kn=NAMED_PLAYERS_KN, question=MESSI_QUESTION, objects=["P-14758"])
        assert "checks" not in json.loads(tries[0]) and "checks" not in built["model"]


def test_a_query_sent_back_for_what_picks_its_objects_out_is_read_once_more_past_the_reads_and_fixes(monkeypatch, env):
    env.cypher_answer = players_answer()
    env.script_answers = players_run
    reads, tries = [], []

    async def script(turn):
        for _ in range(QUERY_FIXES + 1):
            await turn.read([BY_NAME])
        reads.append(await turn.read([BY_NAME]))  # past its fixes
        reads.append(await turn.read([BY_NAME]))  # past the reads
        tries.append(await turn.try_model(players_try()))
        reads.append(await turn.read([BY_CODE]))  # sent back: once more, the round not counted
        reads.append(await turn.read([BY_CODE]))
        tries.append(await turn.try_model(players_try()))

    built = build_with(monkeypatch, env, script, kn=NAMED_PLAYERS_KN, question=MESSI_QUESTION, objects=["P-14758"])
    assert "refused" in reads[0][0] and "refused" in reads[1]
    assert "「Messi」（P-14758 的 family_name）" in tries[0]
    assert reads[2][0]["total"] == 1 and "refused" in reads[3]
    assert "checks" not in json.loads(tries[1]) and "checks" not in built["model"]
    assert built["model"]["queries"]["goals"] == spec.limited(BY_CODE["query"])[0]


def test_a_query_sent_back_read_with_another_takes_a_round_and_is_still_read_once_more_alone(monkeypatch, env):
    env.cypher_answer = players_answer()
    env.script_answers = players_run
    reads, tries = [], []
    teams = {"name": "teams", "step": "s1", "purpose": "球员所属球队", "query": "MATCH (p:player)-[:of]->(t:team) RETURN t.id AS tid"}

    async def script(turn):
        for _ in range(READ_ROUNDS):
            await turn.read([BY_NAME])
        tries.append(await turn.try_model(players_try()))
        reads.append(await turn.read([BY_CODE, teams]))  # a new query with it: the round counts
        reads.append(await turn.read([BY_CODE]))  # alone: once more, not counted
        tries.append(await turn.try_model(players_try()))

    built = build_with(monkeypatch, env, script, kn=NAMED_PLAYERS_KN, question=MESSI_QUESTION, objects=["P-14758"])
    assert "「Messi」（P-14758 的 family_name）" in tries[0]
    assert "refused" in reads[0] and reads[1][0]["total"] == 1
    assert built["model"]["queries"]["goals"] == spec.limited(BY_CODE["query"])[0]


def test_a_model_rebuilt_on_one_that_picked_its_objects_out_is_sent_back_for_the_values_and_codes_of_those(monkeypatch, env):
    """Built on the model for 梅西 for 姆巴佩: a query copied with 'Messi' still reads 梅西, and so does
    one that writes his code."""
    env.cypher_answer = players_answer()
    env.script_answers = players_run
    base = spec.base_model_of(
        {
            "question": MESSI_QUESTION,
            "generic": MESSI_GENERIC,
            "queries": {"goals": BY_NAME["query"]},
            "code": "result = {}",
            "params": [PLAYERS],
            "assumptions": ["只计正式比赛"],
        }
    )
    tries = []
    by_code = {**BY_NAME, "query": "MATCH (g:goal)-[:by]->(p:player) WHERE p.code = 'P-14758' RETURN g.id AS id, p.code AS code"}

    async def script(turn):
        await turn.read([BY_NAME])
        tries.append(await turn.try_model(players_try()))
        await turn.read([by_code])
        tries.append(await turn.try_model(players_try()))

    fails(
        monkeypatch, env, script, kn=NAMED_PLAYERS_KN, question="沿用 #2，对 P-64077 做同样的推演", objects=["P-64077"], base_model=base
    )
    assert "- 查询 goals：「Messi」（P-14758 的 family_name）" in tries[0]
    assert env.cypher_parameters[env.cypher_calls.index(VALUES_QUERY)] == {"objects": ["P-64077", "P-14758"]}
    # His code is that of the model built on, not of the changed objects.
    assert wi.text("spec.hardcoded.earlier", where="查询 goals", codes="P-14758") in tries[1]
    assert "变更对象的编码" not in tries[1]


def test_a_model_rebuilt_to_compare_with_the_objects_of_the_one_built_on_writes_their_codes_after_it_is_told_once(monkeypatch, env):
    """Asked again for C罗 and to compare with 梅西 (P-14758), the model built on's object: a query that
    reads him by his code goes back once, saying he is the earlier model's object; kept as it is, the
    model is built and says so. The changed objects' own codes still never are."""
    env.cypher_answer = players_answer()
    env.script_answers = players_run
    base = spec.base_model_of(
        {
            "question": MESSI_QUESTION,
            "generic": MESSI_GENERIC,
            "queries": {"goals": BY_CODE["query"]},
            "code": "result = {}",
            "params": [PLAYERS],
            "assumptions": ["只计正式比赛"],
        }
    )
    ref = {**BY_NAME, "name": "ref", "query": "MATCH (g:goal)-[:by]->(p:player) WHERE p.code = 'P-14758' RETURN g.id AS id"}
    tries = []

    async def script(turn):
        await turn.read([BY_CODE, ref])
        while not turn.done() and len(tries) < 3:
            tries.append(await turn.try_model(players_try(params=[*INPUT["params"], {**PLAYERS, "default": ["P-70442"]}])))

    question = "沿用 #2，对 C罗做同样的推演，并与梅西（P-14758）的结果对比"
    built = build_with(monkeypatch, env, script, kn=NAMED_PLAYERS_KN, question=question, objects=["P-70442"], base_model=base)
    told = wi.text("spec.hardcoded.earlier", where="查询 ref", codes="P-14758")
    assert told in tries[0] and "变更对象的编码" not in tries[0]
    assert len(tries) == 2 and "checks" not in json.loads(tries[1])
    assert built["model"]["checks"] == [wi.text("spec.hardcoded.said_earlier", where="查询 ref", codes="P-14758")]
    # Its own objects' codes are refused every time.
    tries.clear()
    own = {**ref, "query": "MATCH (g:goal)-[:by]->(p:player) WHERE p.code = 'P-70442' RETURN g.id AS id"}

    async def own_code(turn):
        await turn.read([BY_CODE, own])
        for _ in range(2):
            tries.append(await turn.try_model(players_try(params=[*INPUT["params"], {**PLAYERS, "default": ["P-70442"]}])))

    fails(monkeypatch, env, own_code, kn=NAMED_PLAYERS_KN, question=question, objects=["P-70442"], base_model=base)
    assert all("查询 ref中写死了变更对象的编码（P-70442）" in t for t in tries)


def test_the_builder_is_told_to_pick_its_objects_only_through_objects_and_to_read_what_they_decide_from_them(monkeypatch, env):
    from app.commons.locale import ENGLISH_LOCALE, reset_effective_locale, set_effective_locale

    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)

    for more in ({"capabilities": ["objects"]}, {"objects": ["SO-1"]}):
        build_with(monkeypatch, env, script, **more)
    token = set_effective_locale(ENGLISH_LOCALE)
    try:
        build_with(monkeypatch, env, script, objects=["SO-1"])
    finally:
        reset_effective_locale(token)
    asked, bound, english = (entry["user"] for entry in env.seen)
    for user in (asked, bound):
        # A sentence of its own after the script's, and the codes not written in are the objects' own.
        assert '脚本读取 params["objects"]。变更对象就是 params["objects"] 中的对象：' in user
        # The changed objects are exactly those: no others by a name fragment, alias or category (V3).
        assert "不按名称片段、别名、类别或相似程度把其他对象当作变更对象一并计算" in user
        assert "也不用其他对象代替在数据中没有记录的变更对象" in user
        assert "由其记录得出的数值照实按没有记录计算（如个数为 0）" in user and "设定的变化幅度等输入值不变" in user
        assert "查询不按名称、简称或其他属性的取值圈定变更对象；" in user
        assert "从变更对象出发沿关系或按属性关联读取，或读出全部后在脚本中按 params[\"objects\"] 筛选" in user
        assert "查询和脚本中不写死变更对象的编码" in user and "不写死这些编码" not in user
    assert "Queries never pick the changed objects by their names, short names or the value of another property" in english
    assert "The changed objects are exactly the objects in params[\"objects\"]" in english
    assert "by a name fragment, alias, category or likeness" in english
    assert "Write none of the changed objects' codes into the queries" in english



# ---- asked again for other objects of a model without its question for any --------------------
#
# HTF #2 was built for 原油 without objects; "沿用 #2，对铜做同样的推演" rebuilt it for 铜 with the
# instruction as its question. The generic is written from the question built on, the path's words for
# 原油 go back, a card number is no part of a question, and the reading back is against that question.

HTF_KN = {
    "id": "kn-htf",
    "name": "产业链",
    "objectTypes": {"commodity": {"id": "commodity", "name": "大宗商品", "properties": []}},
    "relations": [],
}
OIL_Q = "如果原油价格上涨 20%，哪些产业环节受影响最大？"
RISE = {"name": "price_rise", "label": "价格上涨幅度", "type": "number", "default": 20, "unit": "%", "at": "s1"}
OIL_PATH = {
    "steps": [
        {"id": "s1", "label": "原油涨价20%", "does": "假设原油价格整体上涨 20%", "types": ["commodity"], "relations": [], "after": []},
        {"id": "s2", "label": "直接受冲击的环节", "does": "找出把原油作为投入品的环节", "types": [], "relations": [], "after": ["s1"]},
    ]
}
COMMODITIES = {"name": "objects", "label": "涨价的商品", "type": "objects", "object_type": "commodity", "key": "commodity_id", "default": ["cmd_cu"]}
BY_COMMODITY = {"name": "oil", "step": "s1", "purpose": "所选商品", "query": "MATCH (c:commodity) WHERE c.commodity_id IN $objects RETURN c.commodity_id AS id"}
SET_TEXT = {"s1": {"label": "所选商品涨价20%", "does": "假设所选商品价格整体上涨 20%"}, "s2": {"does": "找出把所选商品作为投入品的环节"}}
REUSE = "沿用 #2，对铜做同样的推演"


def oil_base(**more):
    """The model of HTF #2: for 原油, picked out by its name, without objects."""
    return spec.base_model_of(
        {
            "question": OIL_Q,
            "queries": {"oil": "MATCH (c:commodity) WHERE c.name CONTAINS '原油' OR c.aliases CONTAINS '原油' RETURN c.commodity_id AS id"},
            "code": "result = {}",
            "params": [RISE],
            "assumptions": ["只算直接成本"],
            **more,
        }
    )


def commodity_try(generic, objects=("cmd_cu",), **more):
    return {"params": [RISE, {**COMMODITIES, "default": list(objects)}], "assumptions": ["只算直接成本"], "code": "result = {}", "generic": generic, **more}


@pytest.mark.parametrize(
    "case",
    [
        {
            # Its queries picked 原油 out by name; what the generic leaves open is not where the question named it.
            "question": REUSE, "base": oil_base(), "path": OIL_PATH, "kn": HTF_KN, "objects": ["cmd_cu"], "name": "铜",
            "read": BY_COMMODITY, "generic": "如果{objects}的价格上涨 20%，哪些产业环节受影响最大？", "text": SET_TEXT,
            "named": "（原油）", "step": "第 01 步「原油涨价20%」",
        },
        {
            # A model from before objects for two products by code, rebuilt for one: each code is one of them.
            "question": "沿用 #3，对 367-000061 做同样的推演",
            "base": spec.base_model_of(
                {
                    "question": "如果 382-000005、526-000001 这两个产品还没交付的销售订单全部取消，在途采购最多能少买多少？",
                    "queries": {"so": "MATCH (p:product)<-[:of]-(s:so) WHERE p.code IN ['382-000005', '526-000001'] AND s.status <> '已交付' RETURN p.code AS code, s.qty AS q"},
                    "code": "result = {}", "params": [SHARE], "assumptions": ["只算未交付部分"],
                }
            ),
            "path": {"steps": [{**PATH["steps"][0], "label": "取消的订单行", "does": "找出 382-000005、526-000001 尚未交付的销售订单"}, PATH["steps"][1]]},
            "kn": SUPPLY_KN, "objects": ["367-000061"], "name": "测绘仪",
            "read": {**SO, "query": "MATCH (p:product)<-[:of]-(s:so) WHERE p.code IN $objects AND s.status <> '已交付' RETURN p.code AS code, s.qty AS q"},
            "generic": "如果{objects}还没交付的销售订单全部取消，在途采购最多能少买多少？",
            "text": {"s1": {"does": "找出所选产品尚未交付的销售订单"}},
            "named": "（382-000005、526-000001）", "step": "第 01 步「取消的订单行」",
            "params": [SHARE, PRODUCTS],
        },
        {
            # In English, for four: the question's words are not where the generic leaves its objects open.
            "question": "Same as #2, for copper, zinc, nickel and tin",
            "base": oil_base(question="If crude oil prices rise 20%, which industry segments are hit hardest?",
                             queries={"oil": "MATCH (c:commodity) WHERE c.name = 'Crude Oil' RETURN c.commodity_id AS id"}),
            "path": {"steps": [{**OIL_PATH["steps"][0], "label": "Crude oil up 20%", "does": "Crude oil prices taken as 20% up"}, OIL_PATH["steps"][1]]},
            "kn": HTF_KN, "objects": ["cmd_cu", "cmd_zn", "cmd_ni", "cmd_sn"], "name": "Copper",
            "read": BY_COMMODITY, "generic": "If the price of {objects} rises 20%, which industry segments are hit hardest?",
            "text": {"s1": {"label": "The chosen commodities up 20%", "does": "Their prices taken as 20% up"}},
            "named": "（Crude Oil）", "step": "第 01 步「Crude oil up 20%」",
        },
    ],
    ids=["htf_zh", "old_codes_2_to_1", "htf_en_1_to_4"],
)
def test_a_model_built_for_objects_on_one_without_them_has_the_steps_naming_what_its_queries_picked_out_sent_back(monkeypatch, env, case):
    env.script_answers = lambda values: named_result(key=values["objects"][0], name=case["name"])
    params = case.get("params")
    tries = []

    def attempt(**more):
        given = commodity_try(case["generic"], case["objects"], **more)
        if params:
            given["params"] = [*params[:-1], {**params[-1], "default": case["objects"]}]
        return given

    async def script(turn):
        await turn.read([case["read"]])
        tries.append(json.loads(await turn.try_model(attempt())))
        tries.append(json.loads(await turn.try_model(attempt(path_text=case["text"]))))

    built = build_with(
        monkeypatch, env, script, path=case["path"], kn=case["kn"], question=case["question"], objects=case["objects"], base_model=case["base"]
    )
    assert case["step"] in tries[0]["checks"] and f"仍写着这批对象{case['named']}" in tries[0]["checks"]
    assert "已交付" not in tries[0]["checks"]
    # Written for the set, it is kept with its question as the person's words and the generic as written.
    assert "checks" not in tries[1] and "checks" not in built["model"]
    assert built["model"]["question"] == case["question"] and built["model"]["generic"] == case["generic"]


def test_what_the_question_built_on_called_its_objects_is_looked_for_in_the_path(monkeypatch, env):
    """Built on the model for 梅西 picked out by 'Messi' (no word of the question), for 姆巴佩: 梅西 is
    what that question calls him where its generic, or this one, leaves the objects open."""
    path = {"steps": [{**PATH["steps"][0], "label": "梅西的进球", "does": "找出全部进球", "types": ["player"]}, PATH["steps"][1]]}
    env.script_answers = players_run
    env.cypher_answer = lambda query: ([{"k": "P-35894"}], False) if "NOT " in query else ([{"code": "P-64077"}], False)
    without = spec.base_model_of(
        {"question": MESSI_QUESTION, "queries": {"goals": BY_NAME["query"]}, "code": "result = {}", "params": [SHARE], "assumptions": ["只计正式比赛"]}
    )
    # One for objects of numbers, which the page builds again, whose generic this one words otherwise.
    numbered = spec.base_model_of(
        {**without, "generic": MESSI_GENERIC, "params": [SHARE, {**PLAYERS, "default": ["158023"]}]}
    )
    for base, generic in ((without, MESSI_GENERIC), (numbered, "如果{objects}都少进2个球，其所在球队是否还能夺冠")):
        tries = []

        async def script(turn, generic=generic):
            await turn.read([PLAYER_GOALS])
            tries.append(json.loads(await turn.try_model(players_try(generic=generic))))

        build_with(
            monkeypatch, env, script, path=path, kn=PLAYERS_KN, question="沿用 #2，对姆巴佩做同样的推演", objects=["P-64077"], base_model=base
        )
        assert "第 01 步「梅西的进球」仍写着这批对象（梅西）" in tries[0]["checks"]


def test_a_question_for_any_objects_written_from_the_words_asking_for_a_what_if_again_goes_back(monkeypatch, env):
    env.script_answers = lambda values: named_result(key=values["objects"][0], name="铜")
    tries = []
    good = "如果{objects}价格上涨 20%，哪些产业环节受影响最大？"

    async def script(turn):
        await turn.read([BY_COMMODITY])
        tries.append(json.loads(await turn.try_model(commodity_try("沿用 #2，对{objects}做同样的推演", path_text=SET_TEXT))))
        tries.append(json.loads(await turn.try_model(commodity_try(good, path_text=SET_TEXT))))

    built = build_with(monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question=REUSE, objects=["cmd_cu"], base_model=oil_base())
    assert wi.text("spec.texts.generic_card", cards="#2") in tries[0]["checks"]
    assert "checks" not in tries[1] and built["model"]["generic"] == good
    # Asked again of one built on the same way, whose generic holds: its card number is not that one's.
    reused = spec.base_model_of(
        {**oil_base(), "question": REUSE, "generic": good, "params": [RISE, COMMODITIES]}
    )
    tries.clear()
    build_with(
        monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question="沿用 #4，对锌做同样的推演", objects=["cmd_zn"], base_model=reused
    )
    assert wi.text("spec.texts.generic_card", cards="#2") in tries[0]["checks"]


def test_a_question_for_any_objects_asked_again_of_one_built_on_is_read_back_against_that_ones_question(monkeypatch, env):
    """The person's words only ask it again: the reader judges the generic against the question
    built on as they change it, other objects (and what those decide) and any value they set."""
    env.script_answers = lambda values: named_result(key=values["objects"][0], name="铜")
    good = "如果{objects}价格上涨 20%，哪些产业环节受影响最大？"

    async def script(turn):
        await turn.read([BY_COMMODITY])
        await turn.try_model(commodity_try(good, ("cmd_cu", "cmd_zn"), path_text=SET_TEXT))

    question = "沿用 #2，看铜和锌价格下跌 10% 时哪些产业环节受影响最大"
    build_with(monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question=question, objects=["cmd_cu", "cmd_zn"], base_model=oil_base())
    assert env.read_back_questions == [wi.text("build.readback.again", question=OIL_Q, request=question)]
    assert "由对象决定的其他对象用关系说法" in env.read_back_questions[0] and "并按本次的话另作修改" in env.read_back_questions[0]
    # Of one built on with its generic, that generic as its card asks it, with its objects and values.
    reused = spec.base_model_of({**oil_base(), "question": REUSE, "generic": good, "params": [RISE, COMMODITIES]})
    build_with(monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question=question, objects=["cmd_cu", "cmd_zn"], base_model=reused)
    assert env.read_back_questions[-1] == wi.text(
        "build.readback.again", question="如果cmd_cu价格上涨 20%，哪些产业环节受影响最大？", request=question
    )
    # Built afresh, or on a question the person's words are, it is read against those words.
    env.read_back_questions.clear()
    for base in (None, oil_base(question="如果铜和锌价格上涨 20%，哪些产业环节受影响最大？")):
        asked = "如果铜和锌价格上涨 20%，哪些产业环节受影响最大？"
        build_with(monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question=asked, objects=["cmd_cu", "cmd_zn"], base_model=base)
    assert env.read_back_questions == [asked, asked]


def test_a_question_for_any_objects_asked_again_writing_a_values_default_without_its_placeholder_goes_back(monkeypatch, env):
    """Asked again, the person's words leave no value open: the generic is where a default written
    without its placeholder is looked for."""
    env.script_answers = lambda values: named_result(key=values["objects"][0], name="铜")
    unmarked = wi.text(
        "spec.values.unmarked", where=wi.text("spec.values.generic"), value="20", label=RISE["label"], name=RISE["name"], field="generic"
    )
    tries = []

    async def script(turn):
        await turn.read([BY_COMMODITY])
        tries.append(json.loads(await turn.try_model(commodity_try("如果{objects}价格上涨 20%，哪些产业环节受影响最大？", path_text=SET_TEXT))))

    build_with(monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question=REUSE, objects=["cmd_cu"], capabilities=VALUES, base_model=oil_base())
    assert unmarked in tries[0]["checks"]
    # Asked afresh, the question's own doubt says it.
    asked = "如果铜价格上涨 20%，哪些产业环节受影响最大？"
    build_with(monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question=asked, objects=["cmd_cu"], capabilities=VALUES)
    assert unmarked not in tries[1].get("checks", "")


def test_a_model_built_on_one_without_a_question_for_any_objects_is_told_to_write_it_from_that_ones_question(monkeypatch, env):
    async def script(turn):
        await turn.read([SO])
        await turn.try_model(INPUT)

    with_generic = oil_base(generic="如果{objects}价格上涨 {price_rise}%，哪些产业环节受影响最大？", params=[RISE, COMMODITIES])
    for more in (
        {"objects": ["cmd_cu"], "capabilities": VALUES, "base_model": oil_base()},
        {"objects": ["cmd_cu"], "base_model": oil_base()},
        {"objects": ["cmd_cu"], "capabilities": VALUES, "base_model": with_generic},
        {"capabilities": ["values"], "base_model": oil_base()},
    ):
        build_with(monkeypatch, env, script, question=REUSE, **more)
    values, plain, generic, off = (entry["user"][entry["user"].index("## 可沿用的模型"):] for entry in env.seen)
    told, valued = wi.text("build.base_model.from_question"), wi.text("build.base_model.question_values")
    assert told in values and valued in values
    assert told in plain and valued not in plain
    assert told not in generic and "原问题的通用写法" in generic
    assert told not in off and valued not in off
    # The card shows the generic without the what-if built on: said whenever a generic is written from one.
    alone = wi.text("build.base_model.alone")
    assert alone in values and alone in plain and alone in generic and alone not in off


def test_a_word_the_question_built_on_picked_its_objects_by_that_the_types_name_has_is_not_one_of_them(monkeypatch, env):
    kn = {**HTF_KN, "objectTypes": {"commodity": {"id": "commodity", "name": "商品与能源价格", "properties": []}}}
    base = oil_base(
        question="如果能源类商品价格上涨 20%，哪些产业环节受影响最大？",
        queries={"oil": "MATCH (c:commodity) WHERE c.category = '能源' RETURN c.commodity_id AS id"},
    )
    path = {"steps": [{**OIL_PATH["steps"][0], "label": "所选商品与能源价格对象涨价", "does": "价格整体上涨 20%"}, OIL_PATH["steps"][1]]}
    env.script_answers = lambda values: named_result(key=values["objects"][0], name="铜")
    tries = []

    async def script(turn):
        await turn.read([BY_COMMODITY])
        tries.append(json.loads(await turn.try_model(commodity_try("如果{objects}价格上涨 20%，哪些产业环节受影响最大？"))))

    built = build_with(monkeypatch, env, script, path=path, kn=kn, question=REUSE, objects=["cmd_cu"], base_model=base)
    assert "checks" not in tries[0] and "checks" not in built["model"]


def test_a_condition_on_other_nodes_the_question_built_on_sets_is_no_word_for_its_objects_however_it_is_written_now(monkeypatch, env):
    """Built on the model for 382-000005 picked out by its code with its orders 未交付 by status, for
    367-000061 with those orders read by their quantities: 未交付 is a condition the question sets for
    any product, and the generic and definitions that keep it hold."""
    env.script_answers = lambda values: named_result(key=values["objects"][0], name="测绘仪")
    base = spec.base_model_of(
        {
            "question": "如果 382-000005 未交付的订单全部取消，在途采购最多能少买多少？",
            "queries": {"so": "MATCH (p:product)<-[:of]-(s:so) WHERE p.code = '382-000005' AND s.status = '未交付' RETURN p.code AS code, s.qty AS q"},
            "code": "result = {}", "params": [SHARE], "assumptions": ["只算未交付部分"],
        }
    )
    path = {"steps": [{**PATH["steps"][0], "label": "未交付的订单行", "does": "找出 382-000005 未交付的订单行"}, PATH["steps"][1]]}
    read = {**SO, "query": "MATCH (p:product)<-[:of]-(s:so) WHERE p.code IN $objects AND s.signing_quantity > s.shipping_quantity RETURN p.code AS code"}
    generic = "如果{objects}未交付的订单全部取消，在途采购最多能少买多少？"
    tries = []

    async def script(turn):
        await turn.read([read])
        given = {**INPUT, "params": [SHARE, {**PRODUCTS, "default": ["367-000061"]}], "generic": generic}
        tries.append(json.loads(await turn.try_model({**given, "path_text": {"s1": {"does": "找出所选产品未交付的订单行"}}})))

    built = build_with(
        monkeypatch, env, script, path=path, kn=SUPPLY_KN, question="沿用 #2，对 367-000061 做同样的推演", objects=["367-000061"], base_model=base
    )
    assert "checks" not in tries[0] and "checks" not in built["model"]
    assert built["model"]["generic"] == generic


def test_what_a_question_built_on_without_objects_called_the_whole_type_is_no_word_for_its_objects(monkeypatch, env):
    """Asked of suppliers, every one, then again for SUP-001: suppliers is the type's name in the plural,
    which the steps and the objects parameter's label word the set by."""
    from app.commons.locale import ENGLISH_LOCALE, reset_effective_locale, set_effective_locale

    kn = {"id": "kn-s", "name": "Supply", "objectTypes": {"supplier": {"id": "supplier", "name": "Supplier", "properties": []}}, "relations": []}
    rise = {**RISE, "default": 10, "label": "Price rise"}
    env.script_answers = lambda values: named_result(key=values["objects"][0], name="Acme Metals")
    base = spec.base_model_of(
        {
            "question": "What if suppliers raised prices by 10%, how much would product costs rise?",
            "queries": {"sup": "MATCH (s:supplier) RETURN s.code AS code"},
            "code": "result = {}", "params": [rise], "assumptions": ["Direct materials only"],
        }
    )
    path = {
        "steps": [
            {**OIL_PATH["steps"][0], "label": "Suppliers raise prices 10%", "does": "Prices from suppliers taken as 10% up"},
            {**OIL_PATH["steps"][1], "label": "Product cost", "does": "Roll the BOM up"},
        ]
    }
    suppliers = {"name": "objects", "label": "Suppliers raising prices", "type": "objects", "object_type": "supplier", "key": "code", "default": ["SUP-001"]}
    read = {"name": "sup", "step": "s1", "purpose": "chosen suppliers", "query": "MATCH (s:supplier) WHERE s.code IN $objects RETURN s.code AS code"}
    tries = []

    async def script(turn):
        await turn.read([read])
        given = {
            "params": [rise, suppliers], "assumptions": ["Direct materials only"], "code": "result = {}",
            "generic": "What if {objects} raised prices by 10%, how much would product costs rise?",
            "path_text": {"s1": {"label": "The chosen suppliers raise prices 10%", "does": "Prices from the chosen suppliers taken as 10% up"}},
        }
        tries.append(json.loads(await turn.try_model(given)))

    token = set_effective_locale(ENGLISH_LOCALE)
    try:
        built = build_with(monkeypatch, env, script, path=path, kn=kn, question="Same as #2, for SUP-001", objects=["SUP-001"], base_model=base)
    finally:
        reset_effective_locale(token)
    assert "checks" not in tries[0] and "texts" not in tries[0] and "checks" not in built["model"]
    assert built["model"]["path"]["steps"][0]["label"] == "The chosen suppliers raise prices 10%"


def test_a_question_built_on_that_only_asked_another_again_is_no_question_to_write_one_from(monkeypatch, env):
    """HTF #4 as kept before generics were checked for card numbers: its question and generic are the
    words asking #2 again. Asked again for 锌, neither is offered to write the generic from, and one
    copying them goes back for its card number."""
    env.script_answers = lambda values: named_result(key=values["objects"][0], name="锌")
    old = spec.base_model_of(
        {
            "question": REUSE,
            "generic": "沿用 #2，对{objects}做同样的推演",
            "queries": {"oil": BY_COMMODITY["query"]},
            "code": "result = {}",
            "params": [RISE, {**COMMODITIES, "default": ["cmd_7afdc47ca4"]}],
            "assumptions": ["只算直接成本"],
        }
    )
    assert "question" not in old and "generic" not in old
    tries = []

    async def script(turn):
        await turn.read([BY_COMMODITY])
        tries.append(json.loads(await turn.try_model(commodity_try("沿用 #2，对{objects}做同样的推演", ("cmd_zn",), path_text=SET_TEXT))))

    build_with(monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question="沿用 #4，对锌做同样的推演", objects=["cmd_zn"], base_model=old)
    assert wi.text("spec.texts.generic_card", cards="#2") in tries[0]["checks"]
    shown = env.seen[0]["user"]
    assert "沿用 #2" not in shown and wi.text("build.base_model.from_question") not in shown
    # Copying the words asking this one again goes back as well.
    tries.clear()
    build_with(monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question="沿用 #2，对锌做同样的推演", objects=["cmd_zn"], base_model=old)
    assert wi.text("spec.texts.generic_card", cards="#2") in tries[0]["checks"]



ALONE_PROBLEM = "要看原推演才知道变更什么、问什么"
ASKS_AGAIN = "沿用原推演，对{objects}做同样的推演"
ASKS_GOOD = "如果{objects}价格上涨 20%，哪些产业环节受影响最大？"


def alone_heard(generic, shown):
    return Heard(True, "", None, "- 填入 1 个对象：…", ALONE_PROBLEM) if generic == ASKS_AGAIN else Heard(True)


def test_a_question_that_only_asks_the_one_built_on_again_goes_back_as_no_question_on_its_own_once(monkeypatch, env):
    """HTF #6: \"沿用 #2，对天然气做同样的推演\" on a base with no generic kept the instruction (沿用原推演…)
    as the card's question. Read on its own, it goes back to be written anew, once for that text."""
    env.script_answers = lambda v: named_result(key=v["objects"][0], name="天然气")
    env.heard = alone_heard
    told = wi.text("build.readback.alone_told", problem=ALONE_PROBLEM, examples="- 填入 1 个对象：…")
    tries = []

    async def script(turn):
        await turn.read([BY_COMMODITY])
        for generic in (ASKS_AGAIN, ASKS_GOOD):
            tries.append(json.loads(await turn.try_model(commodity_try(generic, ("cmd_gas",), path_text=SET_TEXT))))

    built = build_with(monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question=REUSE, objects=["cmd_gas"], base_model=oil_base())
    # Read although no other count was found to show, and as the card shows it on its own.
    assert env.read_backs[0] == (ASKS_AGAIN, [(1, "沿用原推演，对cmd_gas（天然气）做同样的推演")])
    assert env.read_back_again == [True, True]
    assert told in tries[0]["checks"] and "checks" not in tries[1]
    assert built["model"]["generic"] == ASKS_GOOD and built["model"]["question"] == REUSE

    # The same text handed in again is kept, with no line (said once; the reader may be wrong).
    tries.clear()

    async def again(turn):
        await turn.read([BY_COMMODITY])
        while not turn.done() and len(tries) < 5:
            tries.append(json.loads(await turn.try_model(commodity_try(ASKS_AGAIN, ("cmd_gas",), path_text=SET_TEXT))))

    env.read_backs.clear()
    built = build_with(monkeypatch, env, again, path=OIL_PATH, kn=HTF_KN, question=REUSE, objects=["cmd_gas"], base_model=oil_base())
    assert told in tries[0]["checks"] and len(tries) == 2 and "checks" not in tries[1]
    assert len(env.read_backs) == 1
    assert built["model"]["generic"] == ASKS_AGAIN and "checks" not in built["model"]


def test_a_new_question_that_only_reuses_the_method_keeps_its_generic_from_the_request(monkeypatch, env):
    env.script_answers = lambda v: named_result(key=v["objects"][0], name="天然气")
    env.heard = lambda generic, shown: Heard(True)
    drop = "如果{objects}价格下跌 10%，哪些环节受益最大？"
    tries = []

    async def script(turn):
        await turn.read([BY_COMMODITY])
        tries.append(json.loads(await turn.try_model(commodity_try(drop, ("cmd_gas",), path_text=SET_TEXT))))

    built = build_with(
        monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, objects=["cmd_gas"], base_model=oil_base(),
        question="沿用 #2 的方法，看看如果天然气价格下跌 10%，哪些环节受益最大",
    )
    assert "checks" not in tries[0] and built["model"]["generic"] == drop


def test_only_a_question_built_on_another_in_other_words_is_read_on_its_own(monkeypatch, env):
    env.script_answers = lambda v: named_result(key=v["objects"][0], name="铜")
    env.heard = lambda generic, shown: Heard(True)
    good = "如果{objects}价格上涨 20%，哪些产业环节受影响最大？"

    async def script(turn):
        await turn.read([BY_COMMODITY])
        await turn.try_model(commodity_try(good, ("cmd_cu", "cmd_zn"), path_text=SET_TEXT))

    cases = [
        ("如果铜、锌价格上涨 20%，哪些产业环节受影响最大？", ["cmd_cu", "cmd_zn"], None),  # asked afresh
        (OIL_Q, ["cmd_cu", "cmd_zn"], oil_base()),  # the same question again
        ("沿用 #2，对铜、锌做同样的推演", ["cmd_cu", "cmd_zn"], oil_base()),
    ]
    for question, objects, base in cases:
        build_with(monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question=question, objects=objects, base_model=base)
    assert env.read_back_again == [False, False, True]


def test_a_base_with_an_objects_param_is_read_on_its_own_only_for_other_objects_than_its_own(monkeypatch, env):
    """A base that has the objects param keeps its generic (no rebuild): the request that is its own
    question again is not read on its own; for other objects it is, and a generic that stands alone
    passes with nothing said."""
    env.script_answers = lambda v: named_result(key=v["objects"][0], name="铜")
    env.heard = lambda generic, shown: Heard(True)
    base = oil_base(generic=ASKS_GOOD, params=[RISE, {**COMMODITIES, "default": ["cmd_cu", "cmd_zn"]}])
    tries = []

    async def script(turn):
        await turn.read([BY_COMMODITY])
        tries.append(json.loads(await turn.try_model(commodity_try(ASKS_GOOD, ("cmd_cu", "cmd_zn"), path_text=SET_TEXT))))

    same = "如果cmd_cu、cmd_zn价格上涨 20%，哪些产业环节受影响最大？"
    build_with(monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question=same, objects=["cmd_cu", "cmd_zn"], base_model=base)
    assert env.read_back_again == [False]
    build_with(monkeypatch, env, script, path=OIL_PATH, kn=HTF_KN, question="沿用 #2，对铜、锌做同样的推演", objects=["cmd_cu", "cmd_zn"], base_model=base)
    assert env.read_back_again == [False, True] and all("checks" not in t for t in tries)


# ---- values the objects decide written in ------------------------------------------------------
#
# World Cup #2 on the VM wrote 梅西's team, 'ARG', into three queries and its script besides the one
# reading his goals through $objects: for any other player it still worked out Argentina. Before it
# is run, that query read for him and for every other player shows the team is his alone; where it
# is written goes back once for each place and value, the queries read once more under their names.

VM_KN = {
    "id": "kn-cup",
    "name": "世界杯",
    "objectTypes": {
        "players": {"id": "players", "name": "球员", "properties": [{"name": "player_id", "type": "string", "label": "球员编号"}]},
        "teams": {"id": "teams", "name": "球队", "properties": [{"name": "team_code", "type": "string", "label": "球队代码"}]},
    },
    "relations": [],
}
VM_PLAYERS = {"name": "objects", "label": "变更的球员", "type": "objects", "object_type": "players", "key": "player_id", "default": ["P-14758"]}
VM_USED = ("goals_messi", "team_goals", "matches_ar", "team_apps")
VM_READS = [{"name": name, "step": "s1", "purpose": name, "query": VM_QUERIES[name]} for name in VM_USED]
VM_CODE = 'goals, team, apps = data["goals_messi"], data["team_goals"], data["team_apps"]\n' + VM_SCRIPT
# Read from his own goals by relation: no team written in.
BY_TEAM = (
    "MATCH (p:players)<-[:rel_goals_player]-(g0:goals)-[:rel_goals_team]->(t:teams)<-[:rel_goals_team]-(g:goals) "
    "WHERE p.player_id IN $objects AND g.tournament_id='WC-2022' RETURN DISTINCT g.goal_id AS gid, g.match_id AS mid LIMIT 10000"
)
RONALDO_GOALS = goal_rows(("P-70442", "G-3500", "group stage", "PRT", "Portugal", "1"))


def vm_answer(mine=MESSI_GOALS, theirs=OTHER_GOALS):
    """The network: the query for objects read for them (with the column of each row's object) and
    turned round for every other; the type looked in for others; any other query a row."""

    def answer(query):
        if "__object" in query:
            return (theirs if "NOT " in query else mine), False
        return ([{"k": "P-35894"}] if "NOT " in query else [{"gid": "G-1"}]), False

    return answer


def vm_try(**more):
    return {**INPUT, "params": [*INPUT["params"], VM_PLAYERS], "generic": MESSI_GENERIC, "code": VM_CODE, **more}


def vm_told(*places, source="goals_messi", code="P-14758"):
    return "\n".join(f"- {place}：「ARG」（查询 {source} 的 tcode 列中 {code} 的取值）" for place in places)


def test_a_model_writing_in_a_value_its_objects_decide_goes_back_before_it_is_run_once_for_each_place(monkeypatch, env):
    env.cypher_answer = vm_answer()
    looks = [
        {"name": f"look{i}", "step": "s1", "purpose": "看数据", "query": "MATCH (n:goals) RETURN n.goal_id AS id"}
        for i in range(QUERIES_MAX + LOOKS_MAX - len(VM_READS))
    ]
    tries, reads, before = [], [], []

    async def script(turn):
        await turn.read([*VM_READS, *looks])  # every name a build may read
        for _ in range(READ_ROUNDS - 1):
            await turn.read([looks[0]])
        tries.append(await turn.try_model(vm_try()))
        before.append((len(env.read_calls), len(env.script_calls)))
        # Fixed under its own name past the reads and the names; a new name is refused.
        reads.append(await turn.read([{**VM_READS[1], "query": BY_TEAM}]))
        reads.append(await turn.read([{**VM_READS[1], "name": "team_goals_2", "query": BY_TEAM}]))
        # The other places kept: told once, they do not go back again.
        tries.append(await turn.try_model(vm_try()))

    built = build_with(monkeypatch, env, script, kn=VM_KN, question=MESSI_QUESTION, objects=["P-14758"])
    # Sent back before it is read or run, with where, whose value it is, and what to do instead.
    assert vm_told("查询 team_goals", "查询 matches_ar", "查询 team_apps", "脚本") in tries[0]
    assert "WHERE a.player_id IN $objects" in tries[0] and before == [(0, 0)]
    failed = [step for state in env.states for step in state.get("steps") or [] if step["tool"] == "try_model" and not step["ok"]]
    assert failed and failed[0]["note"].startswith("以下各处把由建模时对象决定的取值写成了固定值")
    assert reads[0][0]["total"] == 1 and "refused" in reads[1]
    # Run and kept; what is still written in is said with it, the place fixed not.
    assert "checks" not in json.loads(tries[1])
    assert built["model"]["checks"] == [wi.text("check.said.objects_tied", where="查询 matches_ar、查询 team_apps、脚本", values="ARG")]
    assert built["model"]["queries"]["team_goals"] == BY_TEAM


def test_a_script_that_alone_wrote_in_what_its_objects_decide_is_kept_without_a_word_once_fixed(monkeypatch, env):
    """The queries read the team from his goals by relation; the script still compares with 'ARG'.
    It goes back, and once the script alone is changed, nothing is said: what is written in is
    worked out from the script each try, not kept from the first."""
    env.cypher_answer = vm_answer()
    fixed = [VM_READS[0], *({**item, "query": BY_TEAM} for item in VM_READS[1:])]
    tries = []

    async def script(turn):
        await turn.read(fixed)
        tries.append(await turn.try_model(vm_try()))
        tries.append(await turn.try_model(vm_try(code=VM_CODE.replace('"ARG"', 'goals[0]["tcode"]'))))

    built = build_with(monkeypatch, env, script, kn=VM_KN, question=MESSI_QUESTION, objects=["P-14758"])
    assert f"：\n{vm_told('脚本')}\n" in tries[0]
    assert "checks" not in json.loads(tries[1]) and "checks" not in built["model"]


@pytest.mark.parametrize("assumptions, said", [(["欧洲球队按 UEFA 会员计"], False), (["只计正式比赛"], True)], ids=["written_out", "not_written_out"])
def test_a_condition_the_question_sets_that_the_objects_happen_to_decide_is_kept_said_only_unless_written_out(monkeypatch, env, assumptions, said):
    """如果法国队少进 3 个球，欧洲球队的总进球会少多少: UEFA is France's alone among most teams, and
    what the question sets for any team. Told once, kept, it is a definition when written out as one."""
    teams = {"name": "objects", "label": "少进球的球队", "type": "objects", "object_type": "teams", "key": "team_code", "default": ["FRA"]}
    node = {"name": "t", "step": "s1", "purpose": "球队", "query": "MATCH (t:teams) WHERE t.team_code IN $objects RETURN t.team_code AS code, t.confederation_code AS conf"}
    europe = {"name": "eu_goals", "step": "s1", "purpose": "欧洲球队进球", "query": "MATCH (g:goals)-[:rel_goals_team]->(t:teams) WHERE t.confederation_code = 'UEFA' RETURN g.goal_id AS gid"}
    confs = {"ARG": "CONMEBOL", "BRA": "CONMEBOL", "MAR": "CAF", "JPN": "AFC", "USA": "CONCACAF", "DEU": "UEFA", "ENG": "UEFA", "AUS": "AFC"}
    theirs = [{"code": code, "conf": conf} for code, conf in confs.items()]
    env.cypher_answer = lambda query: (([{"code": "FRA", "conf": "UEFA"}] if "NOT " not in query else theirs), False) if "AS code" in query else ([{"gid": "G-1"}], False)
    tries = []

    async def script(turn):
        await turn.read([node, europe])
        for _ in range(2):
            tries.append(await turn.try_model({**INPUT, "params": [*INPUT["params"], teams], "assumptions": assumptions, "generic": "如果{objects}少进 3 个球，欧洲球队的总进球会少多少？"}))

    built = build_with(monkeypatch, env, script, kn=VM_KN, question="如果法国队少进 3 个球，欧洲球队的总进球会少多少？", objects=["FRA"])
    assert "- 查询 eu_goals：「UEFA」（查询 t 的 conf 列中 FRA 的取值）" in tries[0]
    assert "checks" not in json.loads(tries[1])
    line = wi.text("check.said.objects_tied", where="查询 eu_goals", values="UEFA")
    assert (built["model"].get("checks") == [line]) is said


def test_a_model_rebuilt_for_other_objects_has_the_values_those_it_was_built_on_decide_sent_back(monkeypatch, env):
    """沿用 #2 for C罗 (P-70442): the queries copied from the model for 梅西 still write his team."""
    env.cypher_answer = vm_answer(mine=[*MESSI_GOALS, *RONALDO_GOALS])
    base = spec.base_model_of(
        {
            "question": MESSI_QUESTION,
            "generic": MESSI_GENERIC,
            "queries": {name: VM_QUERIES[name] for name in VM_USED},
            "code": VM_CODE,
            "params": [VM_PLAYERS],
            "assumptions": ["只计正式比赛"],
        }
    )
    tries = []

    async def script(turn):
        await turn.read(VM_READS)
        tries.append(await turn.try_model(vm_try(params=[*INPUT["params"], {**VM_PLAYERS, "default": ["P-70442"]}])))

    fails(monkeypatch, env, script, kn=VM_KN, question="沿用 #2，对 C罗做同样的推演", objects=["P-70442"], base_model=base)
    assert vm_told("查询 team_goals", "查询 matches_ar", "查询 team_apps", "脚本") in tries[0]
    keyed = next(i for i, query in enumerate(env.cypher_calls) if "__object" in query)
    assert env.cypher_parameters[keyed] == {"objects": ["P-70442", "P-14758"]}


def test_the_rows_read_for_what_the_objects_decide_are_read_once_and_give_the_others_tried(monkeypatch, env):
    env.check_answers = [["开关「只计小组赛」启用后，结论与各步骤数值均未变化"], []]
    fixed = [VM_READS[0], *({**item, "query": BY_TEAM} for item in VM_READS[1:])]
    code = VM_CODE.replace('"ARG"', 'goals[0]["tcode"]')

    def build(answer):
        env.cypher_calls.clear()
        env.script_calls.clear()
        env.cypher_answer = answer
        tries = []

        async def script(turn):
            await turn.read(fixed)
            while not turn.done() and len(tries) < 3:
                tries.append(await turn.try_model(vm_try(code=code)))

        env.check_calls.clear()
        build_with(monkeypatch, env, script, kn=VM_KN, question=MESSI_QUESTION, objects=["P-14758"])
        return tries

    # Tried twice with the same queries: its first query for objects read once for him and once
    # turned round, and no other, for it reads his goals; the others tried are those rows' first,
    # and nothing else is read to find them.
    assert len(build(vm_answer())) == 2
    assert [query for query in env.cypher_calls if "__object" in query] == [
        spec.limited(VM_QUERIES["goals_messi"])[0].replace("RETURN g.goal_id", "RETURN p.player_id AS __object, g.goal_id"),
        spec.limited(VM_QUERIES["goals_messi"])[0].replace("RETURN g.goal_id", "RETURN p.player_id AS __object, g.goal_id").replace("WHERE p.player_id", "WHERE NOT p.player_id"),
    ]
    assert not any("MATCH (n:`players`)" in query for query in env.cypher_calls)
    assert [values["objects"] for _, _, values in env.script_calls if values["objects"][0] != "__no_object__"][-1] == ["P-64077", "P-89750", "P-41647"]

    # A read that fails is not tried again, the next query for objects read instead (all four
    # fail here): the type is looked in for others each try.
    def failing(query):
        if "__object" in query:
            raise RuntimeError("Variable `p` not defined")
        return vm_answer()(query)

    assert len(build(failing)) == 2
    assert sum("__object" in query for query in env.cypher_calls) == 2 * len(VM_READS)
    assert sum("MATCH (n:`players`)" in query for query in env.cypher_calls) == 2



def test_places_of_what_the_objects_decide_past_those_told_at_once_go_back_the_next_try(monkeypatch, env):
    """Built for 梅西 and 姆巴佩, both teams written in three queries and the script: eight places,
    as many as PLACES_TOLD told a try, the rest the next; none twice."""
    both = ["P-14758", "P-64077"]
    queries = {name: VM_QUERIES[name].replace("'ARG'", "'ARG' OR g.team_code = 'FRA'") for name in VM_USED}
    reads = [{"name": name, "step": "s1", "purpose": name, "query": queries[name]} for name in VM_USED]
    code = VM_CODE + 'rival = "FRA"\n'
    env.cypher_answer = vm_answer(mine=[*MESSI_GOALS, *MBAPPE_GOALS], theirs=[row for row in OTHER_GOALS if row["__object"] not in both])
    tries = []

    async def script(turn):
        await turn.read(reads)
        for _ in range(3):
            tries.append(await turn.try_model(vm_try(code=code, params=[*INPUT["params"], {**VM_PLAYERS, "default": both}])))

    built = build_with(monkeypatch, env, script, kn=VM_KN, question="如果梅西和姆巴佩各少进2个球，各自的球队是否还能夺冠", objects=both)
    arg, fra = "（查询 goals_messi 的 tcode 列中 P-14758 的取值）", "（查询 goals_messi 的 tcode 列中 P-64077 的取值）"
    first = [f"- 查询 team_goals：「ARG」{arg}", f"- 查询 team_goals：「FRA」{fra}", f"- 查询 matches_ar：「ARG」{arg}", f"- 查询 matches_ar：「FRA」{fra}", f"- 查询 team_apps：「ARG」{arg}"]
    rest = [f"- 查询 team_apps：「FRA」{fra}", f"- 脚本：「ARG」{arg}", f"- 脚本：「FRA」{fra}"]
    assert "\n".join(first) in tries[0] and not any(place in tries[0] for place in rest)
    assert "\n".join(rest) in tries[1] and not any(place in tries[1] for place in first)
    # Each told once, the model is run and kept, every place said with it.
    assert "checks" not in json.loads(tries[2])
    assert built["model"]["checks"] == [
        wi.text("check.said.objects_tied", where="查询 team_goals、查询 matches_ar、查询 team_apps、脚本", values="ARG、FRA")
    ]


def test_others_are_read_from_the_turned_query_once_the_model_is_run_when_its_rows_were_too_slow_before(monkeypatch, env):
    """Too slow to wait for before the model is run, its query for objects is read turned round
    with the checks, given the time any read has: the others tried have data, not the type's."""

    async def too_slow(queries, codes, cypher):
        return None

    monkeypatch.setattr(build, "objects_rows", too_slow)
    env.cypher_answer = vm_answer()
    fixed = [VM_READS[0], *({**item, "query": BY_TEAM} for item in VM_READS[1:])]

    async def script(turn):
        await turn.read(fixed)
        await turn.try_model(vm_try(code=VM_CODE.replace('"ARG"', 'goals[0]["tcode"]')))

    build_with(monkeypatch, env, script, kn=VM_KN, question=MESSI_QUESTION, objects=["P-14758"])
    turned = spec.limited(VM_TURNED)[0]
    assert turned in env.cypher_calls and not any("MATCH (n:`players`)" in query for query in env.cypher_calls)
    assert [values["objects"] for _, _, values in env.script_calls if values["objects"][0] != "__no_object__"][-1] == ["P-64077", "P-89750", "P-41647"]


# ---- words that fix the count of the objects ----------------------------------------------------
#
# Supply chain #2 (2 products) kept "得到两个产品各自减少的成品需求" in its path, and manufacturing #2's
# script wrote "这两台设备计划机台上共 34 道…" whatever machines it was run for. What the page shows
# as it is is read for a count the objects built for are not, and what the script wrote when tried
# for others for as many as were tried: a line that does not fit goes back once, as a doubt does.

COUNTED_PATH = {"steps": [{**PATH["steps"][0], "does": "找出两个产品各自未交付的订单行"}, PATH["steps"][1]]}
COUNTED_DOES = "第 01 步「取消的订单行」的做法"


def flagging(word):
    """A reader finding `word` in a line wrong for the count it is read for."""
    return lambda lines: tuple(Misread(word, f"按 {line.count} 个对象读写着「{word}」") if word in line.text else None for line in lines)


def test_count_words_in_the_path_go_back_once_as_a_doubt_taking_no_round(monkeypatch, env):
    env.lines_heard = flagging("两个产品各自")
    tries = []

    def script(*more):
        async def run(turn):
            await turn.read([PRODUCT_QUERY])
            for given in more:
                tries.append(json.loads(await turn.try_model(two_try(generic=TWO_FIXED, **given))))

        return run

    built = two_build(monkeypatch, env, script({}, {"path_text": {"s1": {"does": "找出所选产品未交付的订单行"}}}), path=COUNTED_PATH)
    # Built for 2: what the page shows as it is is read for 1.
    assert Line("fixed", 1, COUNTED_DOES, "找出两个产品各自未交付的订单行") in env.lines_read[0]
    assert {line.count for line in env.lines_read[0] if line.part == "fixed"} == {1}
    told = wi.text(
        "build.readback.fixed_told",
        count=1,
        places=f"- {COUNTED_DOES}：「找出两个产品各自未交付的订单行」（按 1 个对象读写着「两个产品各自」）",
    )
    # Kept, it goes back as a doubt: no round taken.
    assert tries[0]["checks"] == wi.text("build.values.soft_head") + f"- {told}"
    # Lines read well are not read again: only the step written again is.
    assert env.lines_read[1] == [Line("fixed", 1, COUNTED_DOES, "找出所选产品未交付的订单行")]
    assert built["model"]["path"]["steps"][0]["does"] == "找出所选产品未交付的订单行" and "checks" not in built["model"]
    # A step's label written again: only that is read, not its words read before, wherever they are.
    env.lines_read.clear()
    two_build(monkeypatch, env, script({}, {"path_text": {"s1": {"label": "所选产品的订单行"}}}), path=COUNTED_PATH)
    assert env.lines_read[1] == [Line("fixed", 1, "第 01 步的名称", "所选产品的订单行")]
    # Sent again as it was, it is kept as it is: not read or told again, and never said with it.
    env.lines_read.clear()
    tries.clear()
    built = two_build(monkeypatch, env, script({}, {}), path=COUNTED_PATH)
    assert len(env.lines_read) == 1 and "checks" not in tries[1] and "checks" not in built["model"]
    assert built["model"]["path"]["steps"][0]["does"] == "找出两个产品各自未交付的订单行"
    # Never tried again, the model that passed is kept, and what was read wrong is not said with it.
    built = two_build(monkeypatch, env, script({}), path=COUNTED_PATH)
    assert "checks" in tries[-1] and "checks" not in built["model"]


def other_products(query):
    """The products other than those built for, from their query turned round."""
    if "NOT " in query:
        return [{"code": code} for code in ("623-000036", "623-000037", "623-000038")], False
    return [{"code": "623-000034"}], False


def test_count_words_the_script_writes_for_other_objects_go_back_with_where(monkeypatch, env):
    env.cypher_answer = other_products

    def run_for(values):
        orders = 5 if values["objects"] == ["623-000036", "623-000037", "623-000038"] else 9
        return with_steps({"s1": {"value": orders, "unit": "张", "note": f"这两个产品共有 {orders} 张订单"}, "s2": {"value": 326, "unit": "元"}})

    env.script_answers = run_for
    env.lines_heard = flagging("这两个产品")
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        tries.append(json.loads(await turn.try_model(two_try(generic=TWO_FIXED))))

    two_build(monkeypatch, env, script)
    note = "第 01 步「取消的订单行」的说明"
    # Read for the 3 others it was tried for: what it wrote for them, not for those built for.
    assert Line("result", 3, note, "这两个产品共有 5 张订单") in env.lines_read[0]
    assert not any("9 张" in line.text for line in env.lines_read[0])
    told = wi.text(
        "build.readback.result_told",
        codes="623-000036、623-000037、623-000038",
        count=3,
        places=f"- {note}：「这两个产品共有 5 张订单」（按 3 个对象读写着「这两个产品」）",
    )
    assert told in tries[0]["checks"]


def test_the_run_for_no_object_is_read_when_the_others_are_as_many_as_built_for(monkeypatch, env):
    env.cypher_answer = other_products

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        await turn.try_model(two_try(generic=TWO_FIXED))

    # Built for 3 and tried for 3 others: the result is read for 1, from the run for no object.
    env.script_answers = lambda values: named_result(key=values["objects"][0], summary=f"{values['objects'][0]} 等少买 326 元")
    two_build(monkeypatch, env, script, objects=["623-000034", "623-000035", "623-000039"])
    results = [line for line in env.lines_read[0] if line.part == "result"]
    assert results and {line.count for line in results} == {1}
    assert Line("result", 1, "结论说明", "__no_object__ 等少买 326 元") in results
    # Built for 1, with 1 other: no result to read for another count; the path is read for 4.
    env.lines_read.clear()
    env.cypher_answer = lambda query: ([{"code": "623-000036"}], False)
    two_build(monkeypatch, env, script, objects=["623-000034"])
    assert {(line.part, line.count) for line in env.lines_read[0]} == {("fixed", 4)}


def test_words_written_for_the_count_of_the_model_built_on_are_read_for_both_counts(monkeypatch, env):
    """沿用 the model for 梅西 for three players, tried for three others: no run is for a count none of
    them was for, so both runs are read; the script's 该球员, written for one, is read for 3."""
    env.cypher_answer = lambda query: ([{"code": code} for code in ("P-1", "P-2", "P-3")] if "NOT " in query else [{"code": "P-64077"}], False)
    env.script_answers = lambda values: named_result(key=values["objects"][0], summary="该球员本届共 8 个进球")
    env.lines_heard = lambda lines: tuple(Misread("该球员", "按 3 个对象读写着「该球员」") if line.count == 3 and "该球员" in line.text else None for line in lines)
    base = spec.base_model_of(
        {
            "question": MESSI_QUESTION,
            "generic": MESSI_GENERIC,
            "queries": {"goals": PLAYER_GOALS["query"]},
            "code": "result = {}",
            "params": [PLAYERS],
            "assumptions": ["只计正式比赛"],
        }
    )
    tries = []
    three = ["P-64077", "P-90908", "P-70442"]

    async def script(turn):
        await turn.read([PLAYER_GOALS])
        tries.append(json.loads(await turn.try_model({**INPUT, "params": [*INPUT["params"], {**PLAYERS, "default": three}], "generic": MESSI_GENERIC})))

    build_with(monkeypatch, env, script, kn=PLAYERS_KN, question="沿用 #2，对这三名球员做同样的推演", objects=three, base_model=base)
    assert {(line.part, line.count) for line in env.lines_read[0] if line.part == "result"} == {("result", 3), ("result", 1)}
    assert {line.count for line in env.lines_read[0] if line.part == "fixed"} == {4}
    told = wi.text("build.readback.result_told", codes="P-1、P-2、P-3", count=3, places="- 结论说明：「该球员本届共 8 个进球」（按 3 个对象读写着「该球员」）")
    assert told in tries[0]["checks"]


def test_count_words_ride_with_findings_that_go_back_and_are_not_told_twice(monkeypatch, env):
    inert = "开关「先用库存抵减」停用后，结论与各步骤数值均未变化"
    env.check_answers = [[inert], []]
    env.lines_heard = flagging("两个产品各自")
    tries = []

    async def script(turn):
        await turn.read([PRODUCT_QUERY])
        for _ in range(2):
            tries.append(json.loads(await turn.try_model(two_try(generic=TWO_FIXED))))

    built = two_build(monkeypatch, env, script, path=COUNTED_PATH)
    checks = tries[0]["checks"]
    assert checks.startswith(wi.text("build.build_model.16")) and inert in checks
    assert "（按 1 个对象读写着「两个产品各自」）" in checks
    # Kept as it is the second time: the line is neither read nor told again, nor said with it.
    assert len(env.lines_read) == 1 and "checks" not in tries[1] and "checks" not in built["model"]


def test_the_builder_is_asked_not_to_write_words_that_fit_one_count_of_the_objects():
    from app.commons.locale import ENGLISH_LOCALE, reset_effective_locale, set_effective_locale

    zh = wi.text("build.objects.texts")
    assert "不写其个数，也不写只适用于一个对象或某个个数的说法（如「该球员」「这两个产品」「两者」），数字不变（这批对象的个数除外）" in zh
    assert "或「该商品」「这些设备」这类指代词" in zh
    assert "不写死这批对象的编码、名称或个数，也不写死只适用于一个对象或某个个数的说法（如「该球员」「这两台设备」）" in zh
    token = set_effective_locale(ENGLISH_LOCALE)
    try:
        en = wi.text("build.objects.texts")
    finally:
        reset_effective_locale(token)
    assert "no count of them and no words that fit only one or only a certain number of them" in en
    assert "keep the numbers (but for how many of these objects there are)" in en


def test_a_value_a_query_picks_its_objects_out_by_is_told_once_not_again_as_one_they_decide(monkeypatch, env):
    """'Messi' in a query that reads goals by name is his family name (check.picked_problems); his
    query for objects returns it as well, one for each player, but it is told only as what picks him out."""
    names = {"P-14758": "Messi", "P-64077": "Mbappé", "P-90908": "Griezmann", "P-70442": "Ronaldo", "P-19776": "Alvarez"}
    by_code = {**BY_CODE, "name": "by_code", "query": "MATCH (g:goal)-[:by]->(p:player) WHERE p.code IN $objects RETURN p.code AS code, p.family_name AS fname"}

    def answer(query):
        if "IN $values" in query:
            return [], False
        if query == VALUES_QUERY:
            return [{"k": "P-14758", "v0": "Messi"}], False
        if "AS fname" in query:
            chosen = [code for code in names if ("NOT " in query) != (code == "P-14758")]
            return [{"code": code, "fname": names[code]} for code in chosen], False
        return [{"code": "P-14758"}], False

    env.cypher_answer = answer
    env.script_answers = players_run
    tries = []

    async def script(turn):
        await turn.read([by_code, BY_NAME])
        while not turn.done() and len(tries) < 5:
            tries.append(await turn.try_model(players_try()))

    built = build_with(monkeypatch, env, script, kn=NAMED_PLAYERS_KN, question=MESSI_QUESTION, objects=["P-14758"])
    assert "- 查询 goals：「Messi」（P-14758 的 family_name）" in tries[0]
    assert "的 fname 列中 P-14758 的取值" not in tries[0]
    assert len(tries) == 2 and built["model"]["checks"] == [PICKED]


# ---- queries that read on from what another read ---------------------------------------------

SEGS = {"name": "segs", "step": "s1", "purpose": "直接投入的环节", "query": "MATCH (c:so)-[:r]->(s:seg) RETURN s.id AS sid"}
DOWN = {"name": "down", "step": "s2", "purpose": "下游环节", "query": "MATCH (u:seg)-[:up]->(d:seg) WHERE u.id IN $segs__sid RETURN d.id AS did"}


def test_a_query_handed_in_before_the_one_it_names_is_read_after_it_with_its_values(monkeypatch, env):
    env.cypher_answer = lambda query: ([{"sid": "seg_1"}, {"sid": "seg_2"}], False) if ":r]" in query else ([{"did": "seg_9"}], False)
    answers = []

    async def script(turn):
        answers.append(await turn.read([DOWN, SEGS]))
        # Read again on its own, it takes the values as the other last read them.
        answers.append(await turn.read([DOWN]))
        answers.append(await turn.read([{**DOWN, "name": "far", "query": "MATCH (d:seg) WHERE d.id IN $gone__x RETURN d.id AS id"}]))

    fails(monkeypatch, env, script)
    assert [call.split(" LIMIT")[0] for call in env.cypher_calls[:2]] == [SEGS["query"], DOWN["query"]]
    assert env.cypher_parameters[1] == {"segs__sid": ["seg_1", "seg_2"]}
    assert [answer["name"] for answer in answers[0]] == ["down", "segs"] and answers[0][0]["total"] == 1
    assert env.cypher_parameters[2] == {"segs__sid": ["seg_1", "seg_2"]}
    assert "$gone__x" in answers[2][0]["error"]


def test_the_model_keeps_a_query_whose_values_another_names_though_the_script_reads_only_that_one(monkeypatch, env):
    env.cypher_answer = lambda query: ([{"sid": "seg_1"}], False) if ":r]" in query else ([{"did": "seg_9"}], False)
    env.read_answer = {"rows": {"segs": 1, "down": 1}, "data": {"segs": [], "down": []}}

    async def script(turn):
        await turn.read([SEGS, DOWN])
        await turn.try_model({"params": [{**SHARE, "at": "s1"}], "assumptions": ["a"], "code": 'rows = data["down"]\nresult = {}'})

    built = build_with(monkeypatch, env, script)
    assert set(env.read_calls[0][1]) == {"segs", "down"}
    assert set(built["model"]["queries"]) == {"segs", "down"}


def test_values_another_query_read_written_into_a_query_go_back_once_with_what_to_name(monkeypatch, env):
    many = [{"sid": f"seg_{i}"} for i in range(12)]
    written = {**DOWN, "query": "MATCH (u:seg)-[:up]->(d:seg) WHERE u.id IN ['seg_1', 'seg_2', 'seg_3'] RETURN d.id AS did"}
    env.cypher_answer = lambda query: (many, False) if ":r]" in query else ([{"did": "seg_9"}], False)
    env.read_answer = {"rows": {"segs": 12, "down": 1}, "data": {"segs": [], "down": []}}
    tries = []

    async def script(turn):
        await turn.read([SEGS, written])
        args = {"params": [{**SHARE, "at": "s1"}], "assumptions": ["a"], "code": 'a = data["segs"]\nb = data["down"]\nresult = {}'}
        tries.append(await turn.try_model(args))
        # Handed in again as it was, it is kept: told once.
        tries.append(await turn.try_model(args))

    built = build_with(monkeypatch, env, script)
    assert "$segs__sid" in tries[0] and "seg_1" in tries[0]
    assert built["model"]["queries"]["down"].startswith(written["query"])


# ---- a change to facts already settled ----------------------------------------------------


SETTLED = "2022 年世界杯已经结束，比赛结果不会再改变"


def test_a_change_to_facts_already_settled_is_asked_about_and_kept_only_when_the_page_tells_it_apart(monkeypatch, env):
    offered = []

    async def script(turn):
        offered.append("settled" in turn.tools["try_model"].parameters["properties"])
        await turn.read([SO])
        await turn.try_model({**INPUT, "settled": {"is_settled": True, "reason": f"  {SETTLED}  "}})

    built = [build_with(monkeypatch, env, script, capabilities=capabilities)["model"] for capabilities in (VALUES, ["settled"])]
    users = [entry["user"] for entry in env.seen]
    # Not told apart by the page: neither asked about nor kept, whatever the AI sends.
    assert offered == [False, True]
    assert "## 变更是否已成定局" not in users[0] and "settled" not in built[0]
    assert "## 变更是否已成定局" in users[1] and built[1]["settled"] == SETTLED


@pytest.mark.parametrize(
    ("second", "kept"),
    [
        ({}, SETTLED),
        ({"settled": {"is_settled": False, "reason": "订单还没交付，各方仍能调整，结果未定"}}, None),
        ({"settled": {"is_settled": True, "reason": " "}}, None),
    ],
)
def test_a_try_that_leaves_settled_out_keeps_it_and_one_that_says_it_is_not_takes_it_away(monkeypatch, env, second, kept):
    env.check_answers = [["s2 的数不对"], []]

    async def script(turn):
        await turn.read([SO])
        await turn.try_model({**INPUT, "settled": {"is_settled": True, "reason": SETTLED}})
        await turn.try_model({**INPUT, "code": "result = {} # fixed", **second})

    model = build_with(monkeypatch, env, script, capabilities=["settled"])["model"]
    assert model["code"] == "result = {} # fixed"
    assert model.get("settled") == kept
