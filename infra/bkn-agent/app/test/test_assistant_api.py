# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The platform APIs the assistant calls as their documents describe them."""

import json
import re

import pytest
import yaml
import yarl

from app.assistant import api_tools, apis, registry, tools
from app.assistant.pages import DESTINATIONS
from app.commons import locale
from app.config import config
from app.test.test_assistant import AUTH, assistant_test, calls, last_results
from scripts import build_api_catalog as builder

PAGE = {"id": "kn.overview", "title": "Overview", "kn_id": "network-1"}
NETWORK = "/api/bkn-backend/v1/knowledge-networks/{kn_id}"
RISKS = f"{NETWORK}/risk-types"
VALUE_TYPE = f"PUT {NETWORK}/value-types/{{vt_id}}"
VALUES = {"base_type": "decimal"}


class Platform:
    """Answers by method and path, and keeps what was asked."""

    def __init__(self, client, monkeypatch, versioned=False):
        self.client, self.asked = client, []
        self.answers = {
            "/knowledge-networks/network-1": {"id": "network-1", "name": "Sales"},
            "/knowledge-networks/network-1/versioning": {"enabled": versioned, "draft": {"revision": 128}},
        }

        async def call_(_, method, url, *, params=None, json=None, internal=False, extra=None):
            yarl.URL(url).with_query(params)
            self.asked.append((method, url, params, json, extra))
            assert not internal, "as the user, on the public route"
            path = re.sub(r"^.*?/v1", "", url)
            answer = self.answers.get(f"{method} {path}", self.answers.get(path))
            if answer is None:
                raise registry.CallFailed(404, "NotFound", "There is no such thing.")
            if isinstance(answer, Exception):
                raise answer
            return answer(dict(params or {})) if callable(answer) else answer

        monkeypatch.setattr(registry.TaskContext, "call", call_)
        monkeypatch.setattr(config, "BKN_NOTIFY_URL", "http://notify")
        self.language = "en-US"

    async def use(self, tool, **args):
        self.asked.clear()
        self.client.script(calls({"name": tool, "args": args, "id": "call-1"}), "Done.")
        await self.client.say("Do it", page=PAGE)
        return last_results(self.client)["call-1"]

    async def card(self, **args):
        self.asked.clear()
        self.client.script(calls({"name": "call_api", "args": args, "id": "call-1"}))
        self.paused = await self.client.say("Do it", page=PAGE, headers=AUTH | {"Accept-Language": self.language})
        assert self.paused.outcome == "paused", self.paused.response.text
        assert not self.written(), "nothing is sent before the user confirms"
        return self.paused["interrupt"]["items"][0]

    async def approve(self):
        self.client.script("Done.")
        return await self.client.resume(
            self.paused.run_id, approval_id=self.paused["interrupt"]["approval_id"], decisions={"call-1": {"type": "approve"}}
        )

    def written(self):
        return [one for one in self.asked if one[0] != "GET"]


# ---- The catalogue ----


def test_the_catalogue_is_what_the_documents_say():
    """After a change of a document or the selection, run scripts/build_api_catalog.py."""
    made = builder.build(yaml.safe_load(builder.SELECTION.read_text(encoding="utf-8")), builder.DOCS)
    assert builder.written(made) == builder.CATALOG.read_text(encoding="utf-8")


def test_an_operation_without_words_of_the_users_does_not_get_in():
    selection = yaml.safe_load(builder.SELECTION.read_text(encoding="utf-8"))
    for key, said in ((f"GET {RISKS}", ["查看风险类列表", "有哪些隐患", "风险清单"]), (f"POST {RISKS}", ["定义一种风险"]), (f"GET {RISKS}/of-today", [])):
        called = {**selection["called"], key: said}
        with pytest.raises(builder.Wrong, match=re.escape(key) + "$"):
            builder.build({**selection, "called": called}, builder.DOCS)


def test_what_the_assistant_must_not_do_is_not_in_the_catalogue():
    for key, one in apis.CORE.operations.items():
        assert not re.search(r"/(in|internal)/|/api/bkn-agent/v1/(?!me/agents/|me/assistant/settings$|networks/)|publish|login|token|app-?key", key), key
        if not one.writes:
            continue
        assert not re.search(r"grant|role|permission|admin|password", key), key
        fields = set(re.findall(r'"([A-Za-z_-]+)": {', json.dumps([one.entry.get("body"), one.defs(one.entry.get("body"))])))
        assert not [name for name in fields if api_tools._SECRET.search(name)], key
        assert all(one.entry["title"][language] for language in ("zh", "en")), key


@pytest.mark.parametrize("said, first", [
    ("新建 风险类 create risk type", f"POST {RISKS}"),
    ("change the default large model 默认大模型", "POST /api/mf-model-manager/v1/llm/default/edit"),
    ("build schedules 索引构建计划 新建", "POST /api/vega-backend/v1/build-schedules"),
    ("mark my notifications read 通知 已读", "POST /api/notify/v1/me/notifications/read"),
    # In words that are in no document.
    ("消红点", "POST /api/notify/v1/me/notifications/read"),
    ("数据源 清单", "GET /api/vega-backend/v1/catalogs"),
    ("以后别每次都问我", "PATCH /api/bkn-agent/v1/me/assistant/settings"),
    ("修改助手设置 change the settings of the assistant", "PATCH /api/bkn-agent/v1/me/assistant/settings"),
    ("给智能问答加附加指令", "PUT /api/bkn-agent/v1/me/agents/{agent_id}/setting"),
])
def test_an_operation_is_found_by_what_it_does(said, first):
    assert apis.look_for(said)[0].key == first


def test_what_reads_a_thing_is_found_with_what_changes_it():
    found = [[one.key for one in group] for group in apis.by_thing("风险类 重命名") if isinstance(group, list)]
    assert found[0][0] == f"PUT {RISKS}/{{rt_id}}" and {f"GET {RISKS}", f"GET {RISKS}/{{rt_ids}}"} <= set(found[0])
    assert len(found) <= 5 and all(len(group) <= most for group, most in zip(found, (8, 8, 4, 4, 4)))
    # Where a thing has more than are shown, the list of them stays: its ids are in no other.
    catalogs = [one.key for one in apis.by_thing("数据连接 测试 健康检查 停用 启用 删除 connection")[0]]
    assert len(catalogs) == 8 and "GET /api/vega-backend/v1/catalogs" in catalogs
    # Without an id in the path it is what the others are under.
    assert {"GET /api/mf-model-manager/v1/llm/list", "POST /api/mf-model-manager/v1/llm/default/edit"} <= {
        one.key for one in apis.by_thing("设置默认大模型")[0]
    }
    assert apis.by_thing("zzz") == []


def test_what_is_left_to_the_user_is_said_with_its_page():
    assert all(one.page in DESTINATIONS for one in apis.CORE.theirs)
    for said, page in (
        ("make limei an administrator 设为管理员 用户 角色", "system.roles"),
        ("change the password of a data source connection 数据连接 密码", "data-connect"),
        ("add a model 新增模型 密钥", "model-resources.models"),
    ):
        assert page in [one.page for one in apis.look_for(said)[:3] if isinstance(one, apis.Theirs)], said


def test_a_call_that_does_not_fit_its_document_is_refused():
    risks = apis.get(f"POST {RISKS}")
    good = {"entries": [{"id": "late", "name": "Late", "comment": "Too late"}]}
    assert risks.request({"kn_id": "network-1"}, good).url.endswith("/knowledge-networks/network-1/risk-types")
    for params, body, said in (
        ({}, good, "needs kn_id"),
        ({"kn_id": "network-1", "force": True}, good, "no parameter force"),
        ({"kn_id": "../../users"}, None, "needs a body"),
        ({"kn_id": ".."}, good, "is no id"),
        ({"kn_id": "network-1"}, {"entries": "late"}, "does not fit"),
        ({"kn_id": "network-1"}, {"entries": [{**good["entries"][0], "colour": "red"}]}, "documents no entries[0].colour"),
    ):
        with pytest.raises(apis.Refused, match=re.escape(said)):
            risks.request(params, body)
    assert risks.request({"kn_id": "a/../b"}, good).url.endswith("/knowledge-networks/a%2F..%2Fb/risk-types")


# ---- The tools ----


@assistant_test
async def test_what_an_api_takes_is_looked_up_before_it_is_called(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    found = json.loads((await platform.use("find_api", words="风险类 risk type")).content)
    assert any(one.startswith(f"POST {RISKS}: ") for one in found[0])
    [told] = json.loads((await platform.use("find_api", operations=[f"POST {RISKS}"])).content)
    assert told["params"]["kn_id"]["required"] and "body" in told and "draft" in told["note"]
    found = json.loads((await platform.use("find_api", words="reset the password of a user")).content)
    assert found[0].startswith("Not for you; the user does it on the page system.users, ")
    result = await platform.use("call_api", operation=f"POST {NETWORK}/risktypes")
    assert result.status == "error" and f"POST {RISKS}" in result.content and not platform.asked
    # A person's settings can make it stricter, never looser.
    assert "call_api" not in tools.can_be_unasked()


@assistant_test
async def test_a_read_runs_at_once_for_the_network_on_screen(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.answers["/knowledge-networks/network-1/risk-types"] = {
        "entries": [{"id": f"r{n}", "name": f"Risk {n}", "comment": "x" * 200, "api_key": "sk-1"} for n in range(90)], "total_count": 90,
    }
    told = json.loads((await platform.use("call_api", operation=f"GET {RISKS}")).content)
    assert told["total_count"] == 90 and 0 < len(told["entries"]) < 90 and "of the 90" in told["note"]
    assert told["entries"][0]["api_key"] == "***"
    told = json.loads((await platform.use("call_api", operation=f"GET {RISKS}", fields=["id", "name"])).content)
    assert len(told["entries"]) == 90 and set(told["entries"][0]) == {"id", "name"}


@assistant_test
async def test_a_change_goes_out_as_the_card_says_and_into_the_draft(client, monkeypatch):
    body = {"entries": [{"id": "late", "name": "Late delivery", "comment": "After the promised date"}]}
    for versioned in (True, False):
        platform = Platform(client, monkeypatch, versioned)
        platform.answers["POST /knowledge-networks/network-1/risk-types"] = [{"id": "late"}]
        card = await platform.card(operation=f"POST {RISKS}", body=body, params={"branch": "main"} if versioned else {})
        assert card["target"] == "Late delivery" and any("Sales" in line for line in card["impact"])
        assert any("After the promised date" in line for line in card["impact"])
        assert any("draft" in line for line in card["impact"]) == versioned
        done = await platform.approve()
        assert done.outcome == "succeeded", done.response.text
        [(method, url, params, sent, _)] = platform.written()
        assert (method, sent) == ("POST", body) and url.endswith("/network-1/risk-types")
        assert dict(params).get("branch") == ("draft" if versioned else None)
        [changed] = done["resource_changed"]["resources"]
        assert (changed["type"], changed["kn_id"]) == ("knowledge_network", "network-1")


@assistant_test
async def test_an_update_shows_what_becomes_different_and_what_was_left_out(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    there = {"id": "v1", "name": "Amount", "comment": "Money", "tags": ["finance"], "update_time": 1, **VALUES}
    platform.answers["/knowledge-networks/network-1/value-types/v1"] = there
    args = {"operation": VALUE_TYPE, "params": {"vt_id": "v1"}, "body": {**VALUES, "name": "Amount", "comment": "Net amount"}}
    card = await platform.card(**args)
    assert card["target"] == "Amount"
    assert any("Money → Net amount" in line for line in card["impact"])
    assert any("Not sent" in line and "tags" in line for line in card["impact"])
    # Somebody changes it while the card is open: what the user confirmed is no longer so.
    platform.answers["/knowledge-networks/network-1/value-types/v1"] = {**there, "comment": "Mine", "update_time": 2}
    await platform.approve()
    assert not platform.written()
    result = await platform.use("call_api", **{**args, "body": {**VALUES, "name": "Amount", "comment": "Mine"}})
    assert result.status == "error" and "nothing to change" in result.content


@assistant_test
async def test_a_card_is_in_the_words_of_the_user(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.language = "zh-CN"
    path = "/knowledge-networks/network-1/value-types/v1"
    values = [{"value": "full", "display": "充足"}, {"value": "none", "display": "缺货"}]
    platform.answers[path] = {"id": "v1", "name": "库存状态", "base_type": "string", "enum": values, "revision": 3, "branch": "main"}
    changed = {"name": "库存状态", "base_type": "string", "enum": [values[0], {"value": "none", "display": "断货"}, {"value": "少量", "display": "少量"}]}
    card = await platform.card(operation=VALUE_TYPE, params={"vt_id": "v1"}, body=changed)
    assert (card["target"], card["impact"]) == ("库存状态", ["位于：Sales", "可选值：新增 少量；修改 断货 (none)", "确认后立即生效。"])

    platform.answers["/resources/r1"] = {"id": "r1", "name": "items"}
    card = await platform.card(operation="POST /api/vega-backend/v1/build-schedules", body={
        "name": "夜间构建", "resource_id": "r1", "cron_expr": "CRON_TZ=Asia/Shanghai 0 2 * * *", "execute_type": "full", "enabled": True,
        "start_time": 1798394400000,
    })
    assert card["impact"] == [
        "名称：夜间构建", "数据资源：items", "执行时间：每天 02:00 (Asia/Shanghai)", "构建方式：全量", "启用：是", "开始时间：2026-12-28 02:00",
    ]
    card = await platform.card(operation=f"POST {NETWORK}/object-types", body={"entries": [{
        "name": "商品", "data_source": {"type": "resource", "id": "r1"}, "primary_keys": ["id"], "display_key": "id",
        "data_properties": [{"name": "id", "display_name": "编号", "type": "string"}],
    }]})
    assert "数据来源：数据资源 items" in card["impact"] and "属性：编号 (id)" in card["impact"]

    platform.answers["/knowledge-networks/network-1/object-types/o1"] = [{"id": "o1", "name": "商品", "concept_groups": []}]
    args = {"kn_id": "network-1", "ob_id": "o1"}
    card = await platform.card(operation=f"PUT {NETWORK}/object-types/{{ob_id}}", params=args, body={
        "name": "商品档案", "primary_keys": ["id"], "display_key": "id", "data_properties": [],
    })
    assert card["target"] == "商品" and "名称：商品 → 商品档案" in card["impact"]


@assistant_test
async def test_a_partial_update_clears_nothing(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.answers["/me"] = {"id": "u1", "name": "Li Mei", "email": "a@example.com", "telephone": "123"}
    card = await platform.card(operation="PUT /api/safe/v1/me", body={"name": "Mei"})
    assert card["impact"] == ["name: Li Mei → Mei"]


@assistant_test
async def test_a_draft_takes_a_change_only_of_what_the_card_was_made_of(client, monkeypatch):
    platform = Platform(client, monkeypatch, versioned=True)
    path = "/knowledge-networks/network-1/value-types/v1"
    platform.answers[path] = {"entries": [{"id": "v1", "name": "Amount", "comment": "Money", "revision": "7", **VALUES}]}
    await platform.card(operation=VALUE_TYPE, params={"vt_id": "v1"}, body={**VALUES, "name": "Amount", "comment": "Net"})
    await platform.approve()
    [(_, _, params, _, headers)] = platform.written()
    assert dict(params)["branch"] == "draft" and headers["If-Match"] == '"7"'
    await platform.card(operation=VALUE_TYPE.replace("PUT", "DELETE"), params={"vt_id": "v1"})
    await platform.approve()
    [(method, _, params, _, _)] = platform.written()
    assert method == "DELETE" and dict(params) == {"branch": "draft", "expected_draft_revision": "128"}


@assistant_test
async def test_of_the_network_itself_only_its_skill_goes_into_the_draft(client, monkeypatch):
    platform = Platform(client, monkeypatch, versioned=True)
    platform.answers["/knowledge-networks/network-1"] = {
        "id": "network-1", "name": "Sales", "comment": "Orders", "tags": ["a"], "skill_content": "Old", "update_time": 1,
    }
    for body, says, revision in (
        ({"name": "Sales", "comment": "All orders", "tags": ["a"]}, "Takes effect at once.", None),
        ({"name": "Sales", "comment": "Orders", "tags": ["a"], "skill_content": "Look at stock first"}, "Goes into the draft", "128"),
        ({"name": "Shop", "comment": "Orders", "tags": ["a"], "skill_content": "New"}, "change at once; the rest goes into the draft", "128"),
        ({"name": "Shop", "comment": "Orders", "tags": ["a"], "skill_content": "Old"}, "Takes effect at once.", "128"),
    ):
        card = await platform.card(operation=f"PUT {NETWORK}", body=body)
        assert says in card["impact"][-1] and not any("Not sent" in line for line in card["impact"]), card
        await platform.approve()
        [(_, _, params, _, _)] = platform.written()
        assert dict(params).get("expected_draft_revision") == revision


@assistant_test
async def test_what_is_deleted_is_called_by_its_name(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.answers["/build-schedules/s1"] = {"id": "s1", "name": "Every night"}
    platform.answers["DELETE /build-schedules/s1"] = {}
    card = await platform.card(operation="DELETE /api/vega-backend/v1/build-schedules/{id}", params={"id": "s1"})
    assert card["target"] == "Every night" and any("cannot bring it back" in line for line in card["impact"])
    done = await platform.approve()
    assert done["resource_changed"]["resources"][0]["id"] == "s1" and not done["result"]["content"]["assistant_result"]["things"]

    platform.answers["/llm/get"] = {"model_id": "m1", "model_name": "Large one"}
    card = await platform.card(operation="POST /api/mf-model-manager/v1/llm/delete", body={"model_ids": ["m1"]})
    assert (card["target"], card["impact"]) == ("Large one", ["model: Large one"])
    assert dict(platform.asked[0][2])["model_id"] == "m1"

    platform.answers["/me/notifications"] = {"items": [{"id": "12", "title": "Build failed"}, {"id": "13", "title": "Other"}]}
    card = await platform.card(operation="POST /api/notify/v1/me/notifications/purge", body={"ids": ["12"]})
    assert card["target"] == "Build failed" and "Other" not in str(card)


@assistant_test
async def test_a_change_of_what_is_not_there_asks_nothing(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    result = await platform.use("call_api", operation="DELETE /api/vega-backend/v1/build-schedules/{id}", params={"id": "s9"})
    assert result.status == "error" and not platform.written()


@assistant_test
async def test_a_change_without_an_answer_is_not_told_as_failed(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.answers["POST /knowledge-networks/network-1/risk-types"] = registry.CallTimeout("slow")
    await platform.card(operation=f"POST {RISKS}", body={"entries": [{"id": "late", "name": "Late", "comment": "Too late"}]})
    done = await platform.approve()
    assert len(platform.written()) == 1
    assert "unknown" in done.response.text or "not known" in last_results(client)["call-1"].content


@assistant_test
async def test_a_refusal_of_the_service_reaches_the_model(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.answers["POST /knowledge-networks/network-1/risk-types"] = registry.CallFailed(409, "Exists", "Taken.", "late is there")
    await platform.card(operation=f"POST {RISKS}", body={"entries": [{"id": "late", "name": "Late", "comment": "Too late"}]})
    await platform.approve()
    result = last_results(client)["call-1"]
    assert result.status == "error" and "late is there" in result.content


# ---- One change to each entry of a list ----


BUILDS = "/api/vega-backend/v1/build-schedules"


def _paged(platform, path, entries, total=None):
    """A list that gives no more than was asked for."""
    platform.answers[path] = lambda params: {
        "entries": entries[int(params.get("offset", 0)):][: int(params.get("limit", 20))], "total_count": total or len(entries),
    }


@assistant_test
async def test_one_confirmation_reaches_every_entry_of_a_list(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    them = [{"id": f"s{n}", "name": f"Plan {n % 50}"} for n in range(1, 251)]
    _paged(platform, "/build-schedules", them)
    platform.answers["/build-schedules/s1"] = them[0]
    platform.answers |= {f"DELETE /build-schedules/{one['id']}": {} for one in them[:-2]}
    platform.answers["DELETE /build-schedules/s249"] = registry.CallFailed(409, "Running", "It is running.")
    platform.answers["DELETE /build-schedules/s250"] = registry.CallTimeout("slow")
    every = {"operation": f"GET {BUILDS}", "params": {}}
    card = await platform.card(operation=f"DELETE {BUILDS}/{{id}}", every=every)
    assert card["target"] == "250 in all" and "Plan 1 × 5" in card["impact"]
    assert "cannot bring it back" in card["impact"][0] and card["impact"][-1] == "50 more."
    await platform.approve()
    assert sorted(url.rsplit("/", 1)[-1] for _, url, *_ in platform.written()) == sorted(one["id"] for one in them)
    result = last_results(client)["call-1"]
    told = json.loads(result.content)
    assert result.status == "success" and (told["succeeded"], told["failed"]) == (248, 2)
    assert "It is running." in str(told["why"]) and "not known" in str(told["why"])


@assistant_test
async def test_a_list_that_changed_since_the_card_is_asked_about_again(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    them = [{"id": "s1", "creator_name": "Li Mei", "catalog_name": "Shop"}, {"id": "s2", "catalog_name": "Shop"}, {"id": "s3"}]
    _paged(platform, "/build-schedules", them)
    platform.answers["/build-schedules/s1"] = them[0]
    card = await platform.card(operation=f"DELETE {BUILDS}/{{id}}", every={"operation": f"GET {BUILDS}"})
    # What has no name goes by what it belongs to, never by its id.
    assert card["impact"][1:] == ["Shop × 2", "1 more."]
    them.append({"id": "s4", "name": "Just made"})
    await platform.approve()
    assert not platform.written()


@assistant_test
async def test_what_cannot_be_done_to_a_whole_list_is_refused(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    _paged(platform, "/build-schedules", [{"id": "s1", "name": "Nightly"}], total=3)
    delete, every = f"DELETE {BUILDS}/{{id}}", {"operation": f"GET {BUILDS}"}
    for args, says in (
        ({"operation": delete, "every": every}, "has 3 entries"),
        ({"operation": delete, "every": {"operation": "GET /api/notify/v1/me/notifications"}}, "cannot be read whole"),
        ({"operation": delete, "every": {"operation": f"POST {BUILDS}"}}, "what a GET lists"),
        ({"operation": f"POST {BUILDS}", "every": every}, "what a GET lists"),
    ):
        result = await platform.use("call_api", **args)
        assert result.status == "error" and says in result.content, result.content
    _paged(platform, "/build-schedules", [])
    assert "is empty" in (await platform.use("call_api", operation=delete, every=every)).content
    _paged(platform, "/build-schedules", [{"id": f"s{n}"} for n in range(1001)])
    assert "Narrow it" in (await platform.use("call_api", operation=delete, every=every)).content
    # What is run has to be read first, one by one.
    monkeypatch.setitem(apis.get(delete).entry, "tells", ["name"])
    assert "one thing at a time" in (await platform.use("call_api", operation=delete, every=every)).content
    assert not platform.written()


# ---- How the assistant and the Agents work for the user ----


@assistant_test
async def test_settings_are_changed_by_saying_so(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.language = "zh-CN"
    now = {"follow_navigation": False, "auto_memory": True, "show_usage": True, "unasked": [], "can_be_unasked": ["remember"]}
    platform.answers["/me/assistant/settings"] = now
    card = await platform.card(
        operation="PATCH /api/bkn-agent/v1/me/assistant/settings", body={"unasked": ["remember", "send_message"], "show_usage": False}
    )
    assert card["title"] == "修改助手设置"
    assert card["impact"] == ["可直接执行的操作：（空） → 记录记忆、给自己发消息", "显示用量：是 → 否"]
    platform.answers["PATCH /me/assistant/settings"] = now | {"unasked": ["remember", "send_message"], "show_usage": False}
    done = await platform.approve()
    [(method, url, *_)] = platform.written()
    assert (method, url) == ("PATCH", f"http://127.0.0.1:{config.PORT}/api/bkn-agent/v1/me/assistant/settings")
    assert done.outcome == "succeeded" and "assistant_settings" in done.response.text

    # An update leaves out nothing without a word.
    platform.answers["/me/agents/studio_smart_qa/setting"] = {
        "agent_id": "studio_smart_qa", "version": 3, "setting": {"instruction": "先给结论", "allowed_tools": ["run_cypher"], "limits": None},
    }
    card = await platform.card(
        operation="PUT /api/bkn-agent/v1/me/agents/{agent_id}/setting", params={"agent_id": "studio_smart_qa"},
        body={"instruction": "先给结论，再列数据"},
    )
    assert card["title"] == "修改 Agent 的个人设置" and "附加指令：先给结论 → 先给结论，再列数据" in card["impact"]
    assert "未提交、可能被清空：可用工具" in card["impact"] and "Agent：智能问答" in card["impact"]
