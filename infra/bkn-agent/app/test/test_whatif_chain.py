# Copyright openbkn.ai
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""A query that reads on from what another read ($<query>__<column>): which values it names, in
which order the queries are read, how the values go to it, and where a list another query read
was written into a query instead."""

import asyncio

import pytest

from app.core.whatif import chain, compute, spec
from app.core.whatif.compute import Caller, SandboxError

CALLER = Caller("u1", "user", "tok")

LINKS = "MATCH (c:commodity)-[:feeds]->(s:segment) WHERE c.name IN $objects RETURN s.id AS sid, s.name AS sname"
DOWN = "MATCH (u:segment)-[:supplies]->(d:segment) WHERE u.id IN $links__sid RETURN u.id AS uid, d.id AS did"


def test_a_parameter_names_the_values_of_a_column_of_another_query_and_quoted_text_is_no_parameter():
    query = "MATCH (s) WHERE s.id IN $links__sid AND s.note <> '$x__y' RETURN s.id AS id"
    assert chain.params_in(query) == ["links__sid"]
    assert chain.refs(query, {"links"}) == [chain.Ref("links__sid", "links", "sid")]
    # The longest query name that fits, should two.
    assert chain.ref_of("a__b__c", {"a", "a__b"}) == chain.Ref("a__b__c", "a__b", "c")
    assert chain.ref_of("objects", {"objects"}) is None


def test_what_a_query_names_that_has_no_values_is_told_for_the_ai_to_fix():
    assert chain.problems({"links": LINKS, "down": DOWN}) == []
    unknown = chain.problems({"down": "MATCH (s) WHERE s.id IN $rate RETURN s.id AS id"})
    assert len(unknown) == 1 and "$rate" in unknown[0] and "$查询名__列名" in unknown[0]
    own = chain.problems({"a": "MATCH (s) WHERE s.id IN $a__id RETURN s.id AS id"})
    assert len(own) == 1 and "$a__id" in own[0]
    circle = chain.problems(
        {
            "a": "MATCH (s) WHERE s.id IN $b__id RETURN s.id AS id",
            "b": "MATCH (s) WHERE s.id IN $a__id RETURN s.id AS id",
        }
    )
    assert len(circle) == 1 and "a" in circle[0] and "b" in circle[0]
    # A query read before (in `known`) may be named by one read on its own.
    assert chain.problems({"down": DOWN}, known={"links"}) == []


def test_the_queries_are_read_in_waves_each_once_those_it_names_have():
    queries = {"down": DOWN, "links": LINKS, "far": "MATCH (d) WHERE d.id IN $down__did RETURN d.id AS id", "other": "MATCH (o) RETURN o.id AS id"}
    assert chain.waves(queries) == [["links", "other"], ["down"], ["far"]]
    assert chain.closure({"far"}, queries) == {"far", "down", "links"}


def test_the_values_go_each_once_and_empty_ones_are_left_out():
    rows = [{"sid": "s1"}, {"sid": "s2"}, {"sid": "s1"}, {"sid": None}, {"sid": ""}, {"other": 1}, {"sid": 3}]
    assert chain.values(rows, "sid") == ["s1", "s2", 3]


def _runner(answer=lambda query, given: ([{"n": 1}], False)):
    sent = []

    async def run(query, given):
        sent.append((query, given))
        return answer(query, given)

    return run, sent


def test_a_query_is_read_with_the_values_another_read_beside_its_objects():
    run, sent = _runner()
    rows, full = asyncio.run(
        chain.read_query(run, "down", DOWN, {"objects": ["原油"]}, {"links": [{"sid": "s1"}, {"sid": "s2"}, {"sid": "s1"}]})
    )
    assert rows == [{"n": 1}] and full is False
    assert sent == [(f"{DOWN} LIMIT {spec.ROW_CAP}", {"objects": ["原油"], "links__sid": ["s1", "s2"]})]


def test_a_query_naming_one_not_read_or_a_column_it_does_not_return_is_not_read():
    run, sent = _runner()
    with pytest.raises(chain.Unbound, match="links"):
        asyncio.run(chain.read_query(run, "down", DOWN, None, {}))
    with pytest.raises(chain.Unbound) as raised:
        asyncio.run(chain.read_query(run, "down", DOWN, None, {"links": [{"id": "s1", "name": "半导体"}]}))
    assert "sid" in str(raised.value) and "id, name" in str(raised.value)
    assert sent == []


def test_an_empty_list_reads_no_rows_where_the_query_takes_rows_in_it_and_leaves_none_out_where_it_leaves_them_out():
    run, sent = _runner()
    assert asyncio.run(chain.read_query(run, "down", DOWN, None, {"links": []})) == ([], False)
    assert sent == []
    apart = "MATCH (u:segment) WHERE NOT u.id IN $links__sid RETURN u.id AS uid"
    asyncio.run(chain.read_query(run, "rest", apart, None, {"links": []}))
    assert sent[0][1] == {"links__sid": [chain.NONE]}


@pytest.mark.parametrize(
    "query",
    [
        "MATCH (u:segment) WHERE NOT (u.id IN $links__sid) RETURN u.id AS uid",
        "MATCH (u:segment) OPTIONAL MATCH (u)-[:supplies]->(d:segment) WHERE d.id IN $links__sid RETURN u.id AS uid, d.id AS did",
        "MATCH (u:segment) WHERE u.id IN $links__sid OR u.core = 1 RETURN u.id AS uid",
    ],
)
def test_an_empty_list_is_read_with_a_value_no_row_has_where_the_query_does_not_only_take_rows_in_it(query):
    run, sent = _runner()
    rows, _ = asyncio.run(chain.read_query(run, "rest", query, None, {"links": []}))
    assert rows == [{"n": 1}] and sent[0][1] == {"links__sid": [chain.NONE]}


def test_a_long_list_is_read_in_parts_and_the_rows_put_together():
    run, sent = _runner(lambda query, given: ([{"uid": value} for value in given["links__sid"][:2]] * 2, False))
    distinct = DOWN.replace("RETURN", "RETURN DISTINCT")
    many = [{"sid": f"s{i}"} for i in range(chain.LIST_MAX + 3)]
    rows, full = asyncio.run(chain.read_query(run, "down", distinct, None, {"links": many}))
    assert [len(given["links__sid"]) for _, given in sent] == [chain.LIST_MAX, 3]
    # DISTINCT holds across the parts: each part's rows twice, kept once.
    assert rows == [{"uid": "s0"}, {"uid": "s1"}, {"uid": f"s{chain.LIST_MAX}"}, {"uid": f"s{chain.LIST_MAX + 1}"}]
    assert full is False


def test_a_long_list_for_a_query_that_sorts_or_keeps_some_rows_is_not_read_in_parts():
    run, sent = _runner()
    first = f"{DOWN} ORDER BY d.id LIMIT 10"
    many = [{"sid": f"s{i}"} for i in range(chain.LIST_MAX + 1)]
    with pytest.raises(chain.Unbound, match="ORDER BY"):
        asyncio.run(chain.read_query(run, "down", first, None, {"links": many}))
    assert sent == []
    # Within one read, its own LIMIT holds.
    asyncio.run(chain.read_query(run, "down", first, None, {"links": many[:3]}))
    assert sent == [(first, {"links__sid": ["s0", "s1", "s2"]})]


def test_a_long_list_for_a_query_that_sums_is_not_read_in_parts():
    run, sent = _runner()
    counting = "MATCH (u:segment)-[:supplies]->(d) WHERE u.id IN $links__sid RETURN count(d) AS n"
    many = [{"sid": f"s{i}"} for i in range(chain.LIST_MAX + 1)]
    with pytest.raises(chain.Unbound, match="count"):
        asyncio.run(chain.read_query(run, "n", counting, None, {"links": many}))
    assert sent == []


def test_the_model_reads_its_queries_in_order_each_with_the_values_of_those_it_names(monkeypatch):
    seen = []

    async def cypher(caller, kn_id, query, parameters=None):
        seen.append((query, parameters))
        if "feeds" in query:
            return [{"sid": "s1", "sname": "半导体"}, {"sid": "s2", "sname": "苯酚"}], False
        return [{"uid": "s1", "did": "s9"}], False

    monkeypatch.setattr(compute, "cypher", cypher)
    read = asyncio.run(compute.read_data(CALLER, "kn-1", {"down": DOWN, "links": LINKS}, {"objects": ["原油"]}))
    assert [query.split(" LIMIT")[0] for query, _ in seen] == [LINKS, DOWN]
    assert seen[1][1] == {"objects": ["原油"], "links__sid": ["s1", "s2"]}
    # As the model names them, in their order.
    assert list(read["data"]) == ["down", "links"] and read["rows"] == {"down": 1, "links": 2}


def test_a_model_naming_a_query_it_does_not_have_is_told_before_anything_is_read(monkeypatch):
    async def cypher(caller, kn_id, query, parameters=None):
        raise AssertionError("not to be read")

    monkeypatch.setattr(compute, "cypher", cypher)
    with pytest.raises(SandboxError) as raised:
        asyncio.run(compute.read_data(CALLER, "kn-1", {"down": DOWN}))
    assert raised.value.kind == "query" and "$links__sid" in str(raised.value)


def test_a_list_another_query_read_written_into_a_query_is_told_with_what_to_name_instead():
    segments = [{"sid": f"seg_{i}", "level": "一级" if i % 2 else "二级"} for i in range(12)]
    written = "MATCH (u:segment)-[:supplies]->(d) WHERE u.id IN ['seg_1', 'seg_4', 'seg_7'] RETURN d.id AS did"
    found = chain.copied({"down": written, "links": LINKS}, {"links": segments})
    assert len(found) == 1 and "$links__sid" in found[0] and "seg_1" in found[0]
    # A few values of a column with few (a status, a level) are a condition, not objects found.
    levels = "MATCH (u:segment) WHERE u.level IN ['一级', '二级', '三级'] RETURN u.id AS uid"
    assert chain.copied({"lv": levels}, {"links": segments}) == []
    # Two values are not looked for; nor is a query's own column.
    assert chain.copied({"down": written.replace(", 'seg_7'", "")}, {"links": segments}) == []
    assert chain.copied({"links": written}, {"links": segments}) == []
