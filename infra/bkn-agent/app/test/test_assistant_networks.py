# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What the assistant looks up itself: a network, its data, and which networks there are."""

import json

import yarl

from app.assistant import memory, registry
from app.config import config
from app.test.test_assistant import account, assistant_test, calls, last_results

PAGE = {"id": "kn.overview", "title": "Overview", "kn_id": "network-1"}
ORDER = {"id": "o1", "name": "Order", "properties": "id*:string, amount:float"}
CUSTOMER = {"id": "o2", "name": "Customer", "properties": "id*:string"}


class Platform:
    """The other services: they answer by the end of the path, and keep what was asked."""

    def __init__(self, client, monkeypatch):
        self.client, self.asked = client, []
        self.answers = {"versioning": {"enabled": False}}

        async def call_(_, method, url, *, params=None, json=None, internal=False, extra=None):
            yarl.URL(url).with_query(params)  # Refuses what aiohttp would.
            self.asked.append((method, url, params, json, internal))
            self.extra = extra
            answer = self.answers[url.rsplit("/", 1)[1]]
            if isinstance(answer, Exception):
                raise answer
            return answer

        monkeypatch.setattr(registry.TaskContext, "call", call_)
        monkeypatch.setattr(config, "CONTEXT_LOADER_MCP_URL", "http://loader/api/agent-retrieval/v1/mcp")

    async def use(self, tool, page=PAGE, **args):
        """The result as the model sees it."""
        self.asked.clear()
        self.client.script(calls({"name": tool, "args": args, "id": "call-1"}), "Done.")
        await self.client.say("Tell me", page=page)
        return last_results(self.client)["call-1"]


@assistant_test
async def test_a_network_is_read_whole_when_it_is_small(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.answers["get_kn_detail"] = {
        "id": "network-1", "name": "Sales", "object_types": [ORDER, CUSTOMER], "relation_types": ["Order-[placed_by]->Customer"],
    }
    told = json.loads((await platform.use("read_network")).content)
    assert told == {
        "name": "Sales",
        "object_types": [{k: one[k] for k in ("id", "name", "properties")} for one in (ORDER, CUSTOMER)],
        "relations": ["Order-[placed_by]->Customer"],
    }
    # Where the answer writes one of these names on its own, the page makes a link of it.
    client.script(calls({"name": "read_network", "args": {}, "id": "call-1"}), "Order and Customer.")
    platform.asked.clear()
    assert (await client.say("Tell me", page=PAGE))["result"]["content"]["assistant_result"]["things"] == [
        {"name": "Order", "link": "page:kn.object-type?kn_id=network-1&object_type_id=o1"},
        {"name": "Customer", "link": "page:kn.object-type?kn_id=network-1&object_type_id=o2"},
    ]
    # As the user, on the public route, in the network on screen.
    (method, url, _params, body, internal) = platform.asked[0]
    assert (method, url, internal) == ("POST", "http://loader/api/agent-retrieval/v1/kn/get_kn_detail", False)
    assert body == {"kn_id": "network-1", "detail_level": "compact"}

    # What is told is the published version; the page may show more.
    platform.answers["versioning"] = {"enabled": True, "running_version": 2, "draft": {"has_changes": True}}
    told = json.loads((await platform.use("read_network")).content)
    assert told["version"].startswith("v2, the published one") and "draft has changes" in told["version"]
    platform.answers["versioning"] = registry.CallFailed(403, "Forbidden", "No.")
    assert "version" not in json.loads((await platform.use("read_network")).content)


@assistant_test
async def test_a_network_is_read_with_the_changes_the_user_took_back(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.answers["get_kn_detail"] = {"id": "network-1", "name": "Sales", "object_types": [ORDER], "relation_types": []}
    async with client.factory() as session:
        for content, kn_id in (("Taken back: placed_by", "network-1"), ("Taken back: sold_to", "network-2")):
            await memory.add(session, account(), kind=memory.DECISION, content=content, scope_type="kn", scope_id=kn_id)
        await memory.add(session, account(), kind="fact", content="Orders are in euros", scope_type="kn", scope_id="network-1")
    told = json.loads((await platform.use("read_network")).content)
    assert told["decided_by_user"] == ["Taken back: placed_by"] and "took back" in told["note_on_decisions"]
    assert "decided_by_user" not in json.loads((await platform.use("read_network", kn_id="network-3")).content)


@assistant_test
async def test_the_draft_is_read_when_asked_for(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.answers["versioning"] = {"enabled": True, "running_version": 1, "draft": {"has_changes": True}}
    platform.answers["network-1"] = {
        "name": "Sales", "comment": "", "object_types": [
            {
                "id": "o1", "name": "Order", "primary_keys": ["id"], "logic_properties": [{"name": "late"}],
                "data_properties": [{"name": "id", "type": "string", "display_name": "Number"}, {"name": "amount", "type": "float"}],
            },
            {"id": "o3", "name": "Return", "primary_keys": ["id"], "data_properties": [{"name": "id", "type": "string"}]},
        ],
        "relation_types": [{"name": "of", "source_object_type": {"name": "Return"}, "target_object_type": {"name": "Order"}}],
    }
    told = json.loads((await platform.use("read_network", draft=True)).content)
    assert told["version"].startswith("the draft") and told["relations"] == ["Return-[of]->Order"]
    assert told["object_types"] == [
        {"id": "o1", "name": "Order", "properties": "id*:string Number, amount:float", "logic_property_names": ["late"]},
        {"id": "o3", "name": "Return", "properties": "id*:string"},
    ]
    assert platform.asked[-1][2] == {"branch": "draft", "mode": "export", "detail_level": "full"}
    told = json.loads((await platform.use("read_network", draft=True, object_types=["Order", "Offer"])).content)
    assert [one["name"] for one in told["object_types"]] == ["Order"] and told["not_found"] == ["Offer"]
    # A network without versions has no draft: what it holds is in use.
    platform.answers |= {"versioning": {"enabled": False}, "get_kn_detail": {"name": "Sales", "object_types": [ORDER]}}
    assert "version" not in json.loads((await platform.use("read_network", draft=True)).content)


@assistant_test
async def test_of_a_large_network_the_names_are_read_and_then_some_of_it(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    many = [{"id": f"o{n}", "name": f"Object {n}", "properties": "id*:string, " * 20} for n in range(100)]
    platform.answers["get_kn_detail"] = {"name": "Large", "object_types": many, "relation_types": ["r"] * 7}
    result = (await platform.use("read_network")).content
    told = json.loads(result)
    assert len(result) <= 8200
    assert (told["object_type_count"], told["relation_count"], len(told["object_type_names"])) == (100, 7, 100)
    assert "object_types" not in told and "Call again" in told["note"]

    # Larger still, the Context Loader itself gives only the names.
    platform.answers["get_kn_detail"] = {
        "name": "Huge", "object_types": None, "object_type_count": 1000, "relation_type_count": 1500,
        "object_type_names": [f"A rather long object name {n}" for n in range(1000)], "concept_groups": [{"name": "Buying"}],
    }
    result = (await platform.use("read_network")).content
    told = json.loads(result)
    assert len(result) <= 8200
    assert (told["object_type_count"], told["relation_count"], told["groups"]) == (1000, 1500, ["Buying"])
    assert 0 < len(told["object_type_names"]) < 1000 and "Not every name" in told["note"]

    platform.answers["get_kn_detail"] = {"name": "Huge", "object_types": [ORDER], "relation_types": []}
    told = json.loads((await platform.use("read_network", kn_id="network-2", object_types=["Order"])).content)
    assert [one["name"] for one in told["object_types"]] == ["Order"]
    assert platform.asked[0][3] == {"kn_id": "network-2", "detail_level": "compact", "object_types": ["Order"]}


@assistant_test
async def test_a_query_gives_its_rows_and_says_when_there_are_more(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.answers["run_cypher"] = {"columns": ["n"], "entries": [{"n": 230}], "limited": False}
    query = "MATCH (o:Order) RETURN count(o) AS n"
    assert json.loads((await platform.use("query_network", cypher=query)).content) == {"rows": [{"n": 230}], "row_count": 1}
    assert platform.asked[0][3] == {"kn_id": "network-1", "query": query}

    platform.answers["run_cypher"] = {"entries": [{"name": "x" * 90}] * 100, "limited": False}
    told = json.loads((await platform.use("query_network", cypher=query)).content)
    assert 0 < len(told["rows"]) < 100 and "first rows" in told["note"] and told["row_count"] == 100
    platform.answers["run_cypher"] = {"entries": [{"n": 1}], "limited": True}
    told = json.loads((await platform.use("query_network", cypher=query)).content)
    assert "note" in told and "row_count" not in told


@assistant_test
async def test_what_is_wrong_is_told_so_that_it_can_be_put_right(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.answers["run_cypher"] = registry.CallFailed(400, "Bad", "Invalid query.", "no property 'amont' on Order")
    result = await platform.use("query_network", cypher="MATCH (o:Order) RETURN o.amont")
    assert result.status == "error" and "Invalid query." in result.content and "amont" in result.content
    platform.answers["get_kn_detail"] = registry.CallTimeout("slow")
    assert (await platform.use("read_network")).status == "error"

    result = await platform.use("read_network", page=None)
    assert "find_task_targets" in result.content and not platform.asked


@assistant_test
async def test_networks_and_connections_are_listed_with_how_many_there_are(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.answers["knowledge-networks"] = {
        "entries": [{"id": "network-1", "name": "Sales", "comment": "What we sell", "update_time": 1798097972769}],
        "total_count": 187,
    }
    # What each holds is told at once: nobody is sent out to count.
    platform.answers["network-1"] = {"statistics": {"object_types_total": 53, "relation_types_total": 143}}
    assert json.loads((await platform.use("find_task_targets", type="knowledge_network")).content) == {
        "found": [{
            "name": "Sales", "detail": "53 object types, 143 relations; changed 2026-12-24; What we sell",
            "params": {"kn_id": "network-1"},
        }],
        "total": 187,
    }
    platform.answers["network-1"] = registry.CallTimeout("slow")
    told = json.loads((await platform.use("find_task_targets", type="knowledge_network")).content)
    assert told["found"][0]["detail"] == "changed 2026-12-24; What we sell"
    platform.answers["catalogs"] = {
        "entries": [{"id": "c1", "name": "ERP", "connector_type": "mysql", "health_check_status": "healthy"}], "total_count": 1,
    }
    told = json.loads((await platform.use("find_task_targets", type="data_connection", name="E")).content)
    assert told["total"] == 1 and "mysql healthy" in told["found"][0]["detail"]
    assert platform.asked[0][2]["name"] == "E"


SUPPLIER = {
    "id": "ot-1", "name": "Supplier", "revision": "7", "data_source": {"type": "resource", "id": "res-1"},
    "data_properties": [{"name": "id", "mapped_field": {"name": "supplier_id"}}],
}
TABLE = {
    "id": "res-1", "name": "suppliers",
    "schema_definition": [{"name": "supplier_id", "type": "string"}, {"name": "terms", "type": "integer", "description": "Days"}],
}


def with_table(client, monkeypatch, versioned):
    platform = Platform(client, monkeypatch)
    platform.answers |= {
        "versioning": {"enabled": versioned}, "object-types": {"entries": [SUPPLIER]}, "ot-1": {"entries": [SUPPLIER]},
        "res-1": {"entries": [TABLE]}, "data": {"entries": [{"supplier_id": "S1", "terms": 30}]}, "payment_terms": None,
    }
    return platform


@assistant_test
async def test_the_table_behind_an_object_type_shows_what_is_not_a_property_yet(client, monkeypatch):
    platform = with_table(client, monkeypatch, False)
    told = json.loads((await platform.use("read_table", object_type="Supplier")).content)
    assert told["columns_without_property"] == ["terms"] and told["first_rows"] == [{"supplier_id": "S1", "terms": 30}]
    assert told["columns"][0]["property"] == "id" and told["columns"][1]["comment"] == "Days"
    assert platform.extra == {"x-http-method-override": "GET"}
    assert "columns_without_property" not in json.loads((await platform.use("read_table", resource_id="res-1")).content)
    assert (await platform.use("read_table")).status == "error"
    assert "Like it: Supplier" in (await platform.use("read_table", object_type="Suppl")).content


@assistant_test
async def test_properties_are_added_after_the_card_in_the_draft_when_there_is_one(client, monkeypatch):
    asked = {"object_type": "Supplier", "properties": [{"column": "terms", "name": "payment_terms", "display_name": "Terms"}]}
    for versioned in (True, False):
        platform = with_table(client, monkeypatch, versioned)
        client.script(calls({"name": "add_properties", "args": asked, "id": "call-1"}))
        events = await client.say("Add the terms", page=PAGE)
        assert events.outcome == "paused", events.response.text
        assert not [one for one in platform.asked if one[0] == "PUT"]
        [item] = events["interrupt"]["items"]
        assert "terms" in item["impact"][0] and ("draft" in item["impact"][1]) == versioned
        client.script("Added.")
        done = await client.resume(
            events.run_id, approval_id=events["interrupt"]["approval_id"], decisions={"call-1": {"type": "approve"}}
        )
        assert done.outcome == "succeeded", done.response.text
        [(_, url, params, body, _internal)] = [one for one in platform.asked if one[0] == "PUT"]
        assert url.endswith("/knowledge-networks/network-1/object-types/ot-1/data_properties/payment_terms")
        assert body["entries"] == [{
            "name": "payment_terms", "display_name": "Terms", "comment": "", "type": "integer", "mapped_field": {"name": "terms"},
        }]
        assert (params, platform.extra) == (({"branch": "draft"}, {"If-Match": '"7"'}) if versioned else (None, None))
        [changed] = done["resource_changed"]["resources"]
        assert (changed["type"], changed["kn_id"], changed["id"]) == ("object_type", "network-1", "ot-1")


@assistant_test
async def test_a_property_without_a_column_or_with_a_taken_name_asks_nothing(client, monkeypatch):
    platform = with_table(client, monkeypatch, True)
    for one, said in (
        ({"column": "none", "name": "x", "display_name": "X"}, "has no column none"),
        ({"column": "terms", "name": "id", "display_name": "X"}, "these names twice: id"),
    ):
        result = await platform.use("add_properties", object_type="Supplier", properties=[one])
        assert result.status == "error" and said in result.content


@assistant_test
async def test_a_network_is_checked_for_parameters_that_do_not_work(client, monkeypatch):
    platform = Platform(client, monkeypatch)
    platform.answers["get_kn_detail"] = {"name": "Sales", "object_types": [ORDER], "relation_types": []}
    platform.answers["check"] = {"misplaced_parameters": [{"action_type_id": "a1", "parameter": "p"}], "invalid_parameters": None}
    told = json.loads((await platform.use("read_network", check=True)).content)
    assert told["problems"] == [{"action_type_id": "a1", "parameter": "p"}]


def with_relations(client, monkeypatch, versioned, *relations):
    platform = with_table(client, monkeypatch, versioned)
    order = {"id": "ot-2", "name": "Order", "data_properties": [{"name": "supplier"}]}

    async def call_(_, method, url, *, params=None, json=None, internal=False, extra=None):
        platform.asked.append((method, url, params, json, extra))
        end = url.rsplit("/", 1)[1]
        if end == "object-types":
            return {"entries": [one for one in (SUPPLIER, order) if params["name_pattern"] == one["name"]]}
        if method == "POST":
            return [{"id": "rt-new"}]
        return {
            "versioning": {"enabled": versioned}, "ot-1": {"entries": [SUPPLIER]}, "ot-2": {"entries": [order]},
            "relation-types": {"entries": list(relations)}, "rt-1": {"entries": [one for one in relations if one["id"] == "rt-1"]},
        }[end]

    monkeypatch.setattr(registry.TaskContext, "call", call_)
    return platform


def relation(ident="rt-1", source="ot-2", type="direct"):
    return {
        "id": ident, "name": "from", "type": type, "revision": "3", "tags": ["buying"], "source_object_type_id": source,
        "target_object_type_id": "ot-1",
        "mapping_rules": [{"source_property": {"name": "note"}, "target_property": {"name": "id"}}],
    }


FROM = {"name": "from", "source": "Order", "target": "Supplier", "matched_by": [{"source": "supplier", "target": "id"}]}


@assistant_test
async def test_a_relation_is_made_or_changed_after_the_card(client, monkeypatch):
    for versioned, there in ((True, [relation()]), (False, [relation("rt-9", "ot-3")])):
        platform = with_relations(client, monkeypatch, versioned, *there)
        client.script(calls({"name": "set_relation", "args": FROM, "id": "call-1"}))
        events = await client.say("Join them on the supplier", page=PAGE)
        assert events.outcome == "paused", events.response.text
        impact = events["interrupt"]["items"][0]["impact"]
        assert "Order → Supplier" in impact and "supplier = id" in impact
        assert any("note = id" in line for line in impact) == versioned
        assert not [one for one in platform.asked if one[0] != "GET"]
        client.script("Done.")
        done = await client.resume(
            events.run_id, approval_id=events["interrupt"]["approval_id"], decisions={"call-1": {"type": "approve"}}
        )
        assert done.outcome == "succeeded", done.response.text
        [(method, url, params, body, extra)] = [one for one in platform.asked if one[0] != "GET"]
        rule = {"source_property": {"name": "supplier"}, "target_property": {"name": "id"}}
        [changed] = done["resource_changed"]["resources"]
        if versioned:
            # The one there is keeps the rest of what it had; the change goes to the draft.
            assert (method, url.rsplit("/", 1)[1], params, extra) == ("PUT", "rt-1", {"branch": "draft"}, {"If-Match": '"3"'})
            assert (body["mapping_rules"], body["tags"], changed["id"]) == ([rule], ["buying"], "rt-1")
        else:
            # Another pair of object types has one of the same name: that one stays as it is.
            assert (method, params) == ("POST", None) and body["entries"][0]["mapping_rules"] == [rule]
            assert (changed["type"], changed["kn_id"], changed["id"]) == ("relation_type", "network-1", "rt-new")


@assistant_test
async def test_a_relation_that_cannot_be_set_asks_nothing(client, monkeypatch):
    wrong = {**FROM, "matched_by": [{"source": "amount", "target": "id"}]}
    for args, there, said in (
        (wrong, [], "Order has no property amount"),
        (FROM, [relation(type="data_view")], "through another table"),
        (FROM, [relation(), relation("rt-2")], "Several relations"),
    ):
        platform = with_relations(client, monkeypatch, True, *there)
        result = await platform.use("set_relation", **args)
        assert result.status == "error" and said in result.content


def with_a_network(client, monkeypatch, versioned):
    """A network that answers as bkn-backend does; what is written is kept in `asked`."""
    platform = Platform(client, monkeypatch)
    order = {
        "id": "ot-2", "name": "Order", "comment": "Sold", "revision": "2", "primary_keys": ["id"], "row_count": 5,
        "concept_groups": [{"id": "cg-1", "name": "Sales", "color": "red"}],
        "data_properties": [
            {"name": "id", "display_name": "Number", "filterable": True}, {"name": "supplier", "display_name": "Supplier"},
            {"name": "note", "display_name": "Note", "condition_operations": ["=="]},
        ],
    }
    ends = {"source_object_type": {"name": "Order"}, "target_object_type": {"name": "Supplier"}}
    link = relation() | ends | {"mapping_rules": [{"source_property": {"name": "supplier"}, "target_property": {"name": "id"}}]}
    there = {
        "object-types": [SUPPLIER, order], "relation-types": [link], "action-types": [{"id": "at-1", "name": "Reorder"}],
        "concept-groups": [{"id": "cg-1", "name": "Sales", "comment": "", "revision": "9"}],
    }

    async def call_(_, method, url, *, params=None, json=None, internal=False, extra=None):
        platform.asked.append((method, url.partition("/knowledge-networks/network-1")[2], params, json, extra))
        end = url.rsplit("/", 1)[1]
        if method != "GET":
            if platform.refuse == (method, end):
                raise registry.CallFailed(409, "Conflict", "Somebody else changed it.")
            return {"id": "cg-new"} if method == "POST" else None
        if end == "versioning":
            return {"enabled": versioned}
        if end == "network-1":
            return {
                "id": "network-1", "name": "Shop", "tags": ["a"], "comment": "", "update_time": 1,
                "statistics": {"object_types_total": 2, "relation_types_total": 1},
            }
        if end in there:
            return {"entries": [one for one in there[end] if (params or {}).get("name_pattern", one["name"]) == one["name"]]}
        found = {one["id"]: one for rows in there.values() for one in rows}[end]
        return found if "concept-groups" in url else {"entries": [json_copy(found)]}

    platform.refuse = None
    monkeypatch.setattr(registry.TaskContext, "call", call_)
    return platform


def json_copy(value):
    return json.loads(json.dumps(value))


async def confirmed(client, platform, *edits):
    """The card of these edits, the result once it is confirmed, and what was written for it."""
    client.script(calls({"name": "change_network", "args": {"edits": list(edits)}, "id": "call-1"}))
    events = await client.say("Change it", page=PAGE)
    assert events.outcome == "paused", events.response.text
    assert not [one for one in platform.asked if one[0] != "GET"]
    client.script("Done.")
    done = await client.resume(
        events.run_id, approval_id=events["interrupt"]["approval_id"], decisions={"call-1": {"type": "approve"}}
    )
    assert done.outcome == "succeeded", done.response.text
    return events["interrupt"]["items"][0], done, [one for one in platform.asked if one[0] != "GET"]


@assistant_test
async def test_the_name_of_the_network_waits_for_no_version(client, monkeypatch):
    platform = with_a_network(client, monkeypatch, True)
    card, _, written = await confirmed(
        client, platform, {"action": "change", "kind": "network", "name": "Shop", "comment": "What we sell"}
    )
    assert card["impact"] == ["Takes effect at once."] and len(written) == 1


@assistant_test
async def test_a_description_of_several_lines_is_one_change_on_the_card(client, monkeypatch):
    monkeypatch.setitem(SUPPLIER, "comment", "Who sells to us.\n\n- by contract\n- " + "x" * 300)
    platform = with_a_network(client, monkeypatch, True)
    card, _, written = await confirmed(
        client, platform, {"action": "change", "kind": "object_type", "name": "Supplier", "comment": "Who delivers.\nAnd when."}
    )
    assert card["title"] == "Change the knowledge network"
    line, note = card["impact"]
    assert "as: Who delivers. And when. (now: Who sells to us. - by contract - x" in line and line.endswith("x…)")
    assert "draft" in note and written[0][3]["comment"] == "Who delivers.\nAnd when."


@assistant_test
async def test_names_and_descriptions_change_with_one_write_for_each_definition(client, monkeypatch):
    platform = with_a_network(client, monkeypatch, True)
    card, done, written = await confirmed(
        client, platform,
        {"action": "change", "kind": "object_type", "name": "Order", "new_name": "Sales order", "comment": "What we sold"},
        {"action": "change", "kind": "property", "object_type": "Order", "name": "Note", "new_name": "Remark"},
        {"action": "change", "kind": "relation", "name": "from", "comment": "Who delivers it"},
        {"action": "change", "kind": "network", "name": "Shop", "new_name": "The shop"},
    )
    told = " ".join(card["impact"])
    assert "Order to Sales order" in told and "(now: Sold)" in told and "Note of Order to Remark" in told
    assert "old name" in told and "change at once; the rest goes into the draft" in told
    order, link, network = written
    assert order[:3] == ("PUT", "/object-types/ot-2", {"branch": "draft"}) and order[4] == {"If-Match": '"2"'}
    # What is worked out while reading is not sent back; the property keeps the name queries use.
    assert (order[3]["name"], order[3]["comment"], order[3]["primary_keys"]) == ("Sales order", "What we sold", ["id"])
    assert order[3]["concept_groups"] == [{"id": "cg-1", "name": "Sales"}] and "row_count" not in order[3]
    assert order[3]["data_properties"][0] == {"name": "id", "display_name": "Number"}
    assert order[3]["data_properties"][2] == {"name": "note", "display_name": "Remark"}
    assert (link[1], link[3]["comment"], link[3]["tags"]) == ("/relation-types/rt-1", "Who delivers it", ["buying"])
    assert (network[0], network[1], network[3]) == ("PUT", "", {"name": "The shop", "comment": "", "tags": ["a"]})
    assert {(one["type"], one["id"]) for one in done["resource_changed"]["resources"]} == {
        ("object_type", "ot-2"), ("relation_type", "rt-1"), ("knowledge_network", "network-1"),
    }


@assistant_test
async def test_an_object_type_goes_after_its_relations_and_groups_are_arranged(client, monkeypatch):
    platform = with_a_network(client, monkeypatch, False)
    card, _, written = await confirmed(
        client, platform,
        {"action": "create", "kind": "concept_group", "name": "Buying", "add": ["Supplier"]},
        {"action": "change", "kind": "concept_group", "name": "Sales", "remove": ["Order"]},
        {"action": "delete", "kind": "object_type", "name": "Order"},
    )
    told = " ".join(card["impact"])
    assert "Delete the relation from on it" in told and "Reorder" in told and "the data they read stays" in told
    assert [one[:2] for one in written] == [
        ("DELETE", "/relation-types/rt-1"), ("DELETE", "/object-types/ot-2"), ("POST", "/concept-groups"),
        ("POST", "/concept-groups/cg-new/object-types"), ("DELETE", "/concept-groups/cg-1/object-types/ot-2"),
    ]
    assert written[3][3] == {"entries": [{"id": "ot-1"}]} and not any(one[4] for one in written)


@assistant_test
async def test_a_whole_network_goes_only_alone_and_the_card_says_what_with_it(client, monkeypatch):
    platform = with_a_network(client, monkeypatch, True)
    whole = {"action": "delete", "kind": "network", "name": "Shop"}
    card, _, written = await confirmed(client, platform, whole)
    assert "Shop" in card["title"] and "2 object types" in card["impact"][0] and "cannot be undone" in card["impact"][1]
    assert [one[:3] for one in written] == [("DELETE", "", {})]
    result = await platform.use(
        "change_network", edits=[whole, {"action": "delete", "kind": "relation", "name": "from"}]
    )
    assert result.status == "error" and "alone" in result.content


@assistant_test
async def test_when_one_change_fails_the_answer_says_what_is_done_and_what_is_not(client, monkeypatch):
    platform = with_a_network(client, monkeypatch, True)
    edits = [
        {"action": "delete", "kind": "relation", "name": "from"},
        {"action": "change", "kind": "object_type", "name": "Order", "comment": "New"},
        {"action": "delete", "kind": "concept_group", "name": "Sales"},
    ]
    platform.refuse = ("PUT", "ot-2")
    await confirmed(client, platform, *edits)
    told = json.loads(last_results(client)["call-1"].content)
    assert told["done"] == ["Delete the relation from"] and "Somebody else changed it" in told["why"]
    assert told["failed"].startswith("Describe the object type Order") and len(told["not_done"]) == 1
    # Nothing done is an error.
    platform.asked.clear()
    platform.refuse = ("DELETE", "rt-1")
    await confirmed(client, platform, *edits)
    assert last_results(client)["call-1"].status == "error"


@assistant_test
async def test_a_change_that_cannot_be_made_asks_nothing(client, monkeypatch):
    platform = with_a_network(client, monkeypatch, True)
    for edit, said in (
        ({"action": "delete", "kind": "property", "object_type": "Order", "name": "Number"}, "is a key of Order"),
        ({"action": "delete", "kind": "property", "object_type": "Order", "name": "supplier"}, "relation from joins on supplier"),
        ({"action": "delete", "kind": "property", "name": "supplier"}, "Say in object_type"),
        ({"action": "delete", "kind": "relation", "name": "of"}, "nothing of exactly the name of"),
        ({"action": "change", "kind": "concept_group", "name": "Sales", "add": ["Oder"]}, "no object type of the name Oder"),
        ({"action": "create", "kind": "object_type", "name": "Return"}, "Only a concept group"),
        ({"action": "change", "kind": "object_type", "name": "Order"}, "Say what to change"),
    ):
        result = await platform.use("change_network", edits=[edit])
        assert result.status == "error" and said in result.content, result.content
        assert not [one for one in platform.asked if one[0] != "GET"]
