# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Citations are built from the source-text blocks a run's tools returned."""

import json

from langchain_core.messages import AIMessage, ToolMessage

from app.core.citations import (
    EXCERPT_CHARS,
    MAX_CITATIONS,
    SOURCE_TEXT_TAG,
    CitationCollector,
    structured_body,
)
from app.core.public_chat import PublicChat

CLAUSE = "clause"


def schema(*types):
    """A get_kn_detail-like result: object type definitions with tags."""
    return {
        "object_types": [
            {"id": ot, "name": ot, "tags": tags} for ot, tags in types
        ]
    }


def block(block_id, document="Fire Code.md", text="Exits must stay clear.", document_id="doc-1", **extra):
    return {
        "block_id": block_id,
        "document_name": document,
        "document_id": document_id,
        "content_version": "v3",
        "text": text,
        **extra,
    }


def search_result(*rows, object_type=CLAUSE, object_types=None):
    return {
        "nodes": [
            {
                "object_type_id": object_type,
                "instance_name": row.get("block_id"),
                "unique_identities": {"block_id": row.get("block_id")},
                "properties": row,
            }
            for row in rows
        ],
        "object_types": object_types or [],
    }


def tool_message(name, call_id, body, *, artifact=True, status="success"):
    if artifact:
        return ToolMessage(
            content="toon text the model reads",
            artifact={"structured_content": body},
            tool_call_id=call_id,
            name=name,
            status=status,
        )
    return ToolMessage(
        content=json.dumps(body), tool_call_id=call_id, name=name, status=status
    )


def collector(*messages, tagged=((CLAUSE, [SOURCE_TEXT_TAG]),)):
    c = CitationCollector()
    c.observe("get_kn_detail", "schema-call", {}, tool_message("get_kn_detail", "schema-call", schema(*tagged)))
    for name, call_id, args, message in messages:
        c.observe(name, call_id, args, message)
    return c


def searched(*rows, call_id="call-1", **kwargs):
    return ("search_instance", call_id, {}, tool_message("search_instance", call_id, search_result(*rows, **kwargs)))


def test_cites_the_block_the_answer_names_with_its_provenance():
    c = collector(
        searched(
            block("FC-3.2", page_no="12", section_path=["3 Exits", "3.2 Width"], char_start=40, char_end=88),
            block("FC-3.3", text="Doors open outward."),
        )
    )

    citations = c.build("Exits must stay clear [FC-3.2].")

    assert citations == [
        {
            "index": 1,
            "document_name": "Fire Code.md",
            "document_id": "doc-1",
            "content_version": "v3",
            "block_id": "FC-3.2",
            "chunk_id": None,
            "page_no": 12,
            "section_path": "3 Exits / 3.2 Width",
            "char_start": 40,
            "char_end": 88,
            "excerpt": "Exits must stay clear.",
            "object_type_id": CLAUSE,
            "tool_call_id": "call-1",
        }
    ]


def test_untagged_types_are_never_cited():
    """A data row that happens to have a block_id is not source text."""
    c = collector(searched(block("FC-3.2")), tagged=((CLAUSE, ["policy"]),))

    assert c.build("See FC-3.2 in Fire Code.md.") == []


def test_tags_read_after_the_rows_still_count():
    c = CitationCollector()
    c.observe(*searched(block("FC-3.2")))
    c.observe("get_object_types", "late", {}, tool_message("get_object_types", "late", {"entries": [{"concept_id": CLAUSE, "tags": [SOURCE_TEXT_TAG]}]}))

    assert [x["block_id"] for x in c.build("FC-3.2")] == ["FC-3.2"]


def test_search_instance_own_object_types_carry_the_tag():
    c = CitationCollector()
    c.observe(
        *searched(
            block("FC-3.2"),
            object_types=[{"concept_id": CLAUSE, "concept_name": "Clause", "tags": [SOURCE_TEXT_TAG]}],
        )
    )

    assert len(c.build("FC-3.2")) == 1


def test_block_id_must_match_as_a_whole_identifier():
    c = collector(searched(block("FC-3.2")))

    assert c.build("See FC-3.21, FC-3.2.1 and XFC-3.2.") == []
    assert len(c.build("See (FC-3.2), and more.")) == 1
    assert len(c.build("Exits stay clear, see FC-3.2.")) == 1
    assert len(c.build("出口保持畅通（FC-3.2）。")) == 1


def test_a_primary_key_is_never_matched_against_the_answer():
    """Regression: with no block_id property the primary key used to stand in
    for it, so keys 3 and 7 matched "共有 3 条" and "第7条"."""
    rows = {
        "datas": [
            {"_instance_identity": {"id": 3}, "document_name": "防火规范.md", "text": "a"},
            {"_instance_identity": {"id": 7}, "document_name": "防火规范.md", "text": "b"},
        ]
    }
    message = tool_message("query_object_instance", "q-1", rows)
    c = collector(("query_object_instance", "q-1", {"kn_id": "kn", "ot_id": CLAUSE}, message))

    assert c.build("共有 3 条记录，见第7条。") == []


def test_a_bare_number_block_id_is_not_matched():
    c = collector(searched(block("12")))

    assert c.build("共有 12 条。") == []


def test_naming_a_document_cites_nothing():
    """Regression: a document name used to cite every block of it the run read,
    in a sentence saying the document does not cover the question too."""
    rows = [block("FC-3.2"), block("FC-3.3"), block("B-1", document="Building Code.pdf", document_id="doc-2")]
    c = collector(searched(*rows))

    assert c.build("Fire Code.md does not cover this; Building Code says doors open outward.") == []


def test_a_block_id_shared_by_documents_needs_its_document_named():
    rows = [
        block("Art-1", document="防火规范.md", document_id="doc-short"),
        block("Art-1", document="建筑设计防火规范.md", document_id="doc-long"),
    ]
    c = collector(searched(*rows))

    # Which Art-1 is meant is not said.
    assert c.build("依据 Art-1。") == []
    # 《防火规范》 is not named by 《建筑设计防火规范》.
    cited = c.build("依据《建筑设计防火规范》Art-1。")
    assert [x["document_id"] for x in cited] == ["doc-long"]
    cited = c.build("依据《防火规范》Art-1 与《建筑设计防火规范》。")
    assert [x["document_id"] for x in cited] == ["doc-short", "doc-long"]


def test_a_block_id_of_one_document_needs_no_document_name():
    c = collector(searched(block("Art-1"), block("Art-1", chunk_id="c-2")))

    assert len(c.build("依据 Art-1。")) == 2


def test_the_forms_the_smart_qa_prompt_asks_for_are_cited():
    """The forms the Studio smart Q&A v7 prompt asks for, with a layout block
    id such as p1b1, which repeats across documents."""
    one = collector(searched(block("p1b1", document="原料进厂检验规范.pdf")))
    for answer in (
        "依据《原料进厂检验规范》原文块 p1b1：“每批抽检 5%。”",
        'Basis: "原料进厂检验规范", block p1b1: "Sample 5% of each batch."',
        "依据《原料进厂检验规范》（原文块p1b1）。",
        "Basis: Incoming Inspection Standard, block p1b1.",
    ):
        assert [x["block_id"] for x in one.build(answer)] == ["p1b1"], answer
    # What the prompt forbids is not cited: the id joined to a code, or a range,
    # which names its two ends only.
    assert one.build("依据 K16-p1b1、K16/p1b1。") == []
    rows = [block(b, document="原料进厂检验规范.pdf") for b in ("p1b1", "p1b2", "p1b3")]
    assert [x["block_id"] for x in collector(searched(*rows)).build("依据原文块 p1b1–p1b3。")] == ["p1b1", "p1b3"]

    shared = collector(
        searched(
            block("p1b3", document="原料进厂检验规范.pdf", document_id="doc-101"),
            block("p1b3", document="成品出厂检验规范.pdf", document_id="doc-102"),
        )
    )
    both = "依据《原料进厂检验规范》原文块 p1b3、《成品出厂检验规范》原文块 p1b3。"
    assert [x["document_id"] for x in shared.build(both)] == ["doc-101", "doc-102"]
    both = 'Basis: "原料进厂检验规范" block p1b3 and "成品出厂检验规范" block p1b3.'
    assert [x["document_id"] for x in shared.build(both)] == ["doc-101", "doc-102"]
    # A Chinese name run into Chinese text is not a whole name, hence the 《》
    # in the zh-CN prompt and the quotation marks in the en-US one.
    assert shared.build("依据原料进厂检验规范原文块 p1b3。") == []


def test_a_block_read_by_both_tools_is_cited_once():
    """search_instance often leaves unique_identities empty and carries the
    identity in the properties, as query_object_instance rows do."""
    row = {**block("FC-3.2"), "_instance_identity": {"id": "r-1"}}
    found = search_result(row)
    del found["nodes"][0]["unique_identities"]
    c = collector(
        ("search_instance", "s-1", {}, tool_message("search_instance", "s-1", found)),
        (
            "query_object_instance",
            "q-1",
            {"ot_id": CLAUSE},
            tool_message("query_object_instance", "q-1", {"datas": [row]}),
        ),
    )

    assert [item["tool_call_id"] for item in c.build("见 FC-3.2。")] == ["s-1"]


def test_blocks_differing_in_chunk_or_identity_are_not_collapsed():
    rows = [block("FC-3.2", chunk_id="c-1"), block("FC-3.2", chunk_id="c-2")]
    by_identity = {
        "datas": [
            {**block("FC-3.4"), "_instance_identity": {"id": "r-1"}},
            {**block("FC-3.4"), "_instance_identity": {"id": "r-2"}},
            {**block("FC-3.4"), "_instance_identity": {"id": "r-2"}},
        ]
    }
    message = tool_message("query_object_instance", "q-1", by_identity)
    c = collector(searched(*rows), ("query_object_instance", "q-1", {"ot_id": CLAUSE}, message))

    cited = c.build("FC-3.2 and FC-3.4")

    assert [(x["block_id"], x["chunk_id"]) for x in cited] == [
        ("FC-3.2", "c-1"),
        ("FC-3.2", "c-2"),
        ("FC-3.4", None),
        ("FC-3.4", None),
    ]


def test_tags_are_read_from_schema_results_only():
    """A tags list inside instance data, or a non-object-type schema tool, does
    not make a type source text."""
    c = CitationCollector()
    spoofed = {"datas": [{"id": CLAUSE, "tags": [SOURCE_TEXT_TAG], **block("FC-3.2")}]}
    c.observe("query_object_instance", "q-1", {"ot_id": CLAUSE}, tool_message("query_object_instance", "q-1", spoofed))
    node = search_result({**block("FC-3.2"), "object_type_id": CLAUSE, "tags": [SOURCE_TEXT_TAG]})
    c.observe("search_instance", "s-1", {}, tool_message("search_instance", "s-1", node))
    c.observe("get_relation_types", "r-1", {}, tool_message("get_relation_types", "r-1", schema((CLAUSE, [SOURCE_TEXT_TAG]))))

    assert c.source_types == set()
    assert c.build("FC-3.2") == []

    c.observe("search_schema", "x-1", {}, tool_message("search_schema", "x-1", {"object_types": [{"concept_id": CLAUSE, "tags": [SOURCE_TEXT_TAG]}]}))
    assert c.source_types == {CLAUSE}


def test_order_follows_the_answer_and_duplicates_collapse():
    first = searched(block("FC-3.2"), block("FC-3.3"), call_id="call-1")
    again = searched(block("FC-3.3"), call_id="call-2")
    c = collector(first, again)

    citations = c.build("FC-3.3 first, then FC-3.2, FC-3.3 again.")

    assert [(x["index"], x["block_id"], x["tool_call_id"]) for x in citations] == [
        (1, "FC-3.3", "call-1"),
        (2, "FC-3.2", "call-1"),
    ]


def test_query_object_instance_rows_use_the_called_type():
    rows = {
        "datas": [
            {
                "_display": "x",
                "_instance_identity": {"id": "row-1"},
                "block_id": "blk-7",
                "document_name": "Fire Code.md",
                "content": "Signs must be lit.",
            }
        ]
    }
    message = tool_message("query_object_instance", "q-1", rows)
    c = collector(("query_object_instance", "q-1", {"kn_id": "kn", "ot_id": CLAUSE}, message))

    citations = c.build("Signs must be lit (blk-7).")

    assert citations[0]["block_id"] == "blk-7"
    assert citations[0]["object_type_id"] == CLAUSE
    assert citations[0]["excerpt"] == "Signs must be lit."
    assert citations[0]["document_id"] is None
    # The primary key is not a block id.
    assert c.build("row-1") == []


def test_json_text_results_are_read_and_toon_and_errors_are_not():
    body = search_result(block("FC-3.2"))
    assert structured_body(tool_message("search_instance", "c", body, artifact=False)) == body
    assert structured_body(ToolMessage(content="nodes[1]{a}:\n x", tool_call_id="c")) is None
    assert structured_body(tool_message("search_instance", "c", body, status="error")) is None


def test_excerpt_is_bounded_and_the_list_is_capped():
    long = "word " * 200
    rows = [block(f"B-{i}", text=long) for i in range(MAX_CITATIONS + 5)]
    c = collector(searched(*rows))

    citations = c.build(" ".join(f"B-{i}" for i in range(MAX_CITATIONS + 5)))

    assert len(citations) == MAX_CITATIONS
    assert len(citations[0]["excerpt"]) == EXCERPT_CHARS + 1


def test_public_chat_cites_only_blocks_read_in_this_run():
    """Blocks from an earlier turn are not this answer's evidence; the tags read
    then still say which types hold source text."""
    public = PublicChat("run-1", "kn")
    earlier = tool_message("search_instance", "old", search_result(block("FC-3.2"), object_types=[{"concept_id": CLAUSE, "tags": [SOURCE_TEXT_TAG]}]))
    public.remember([AIMessage(content="", tool_calls=[{"name": "search_instance", "args": {}, "id": "old"}]), earlier])
    assert public.citations("FC-3.2") == []

    call = AIMessage(content="", id="ai-1", tool_calls=[{"name": "query_object_instance", "args": {"kn_id": "kn", "ot_id": CLAUSE}, "id": "new"}])
    result = tool_message("query_object_instance", "new", {"datas": [{**block("FC-3.3"), "_instance_identity": {"block_id": "FC-3.3"}}]})
    list(public.updates({"model": {"messages": [call]}}))
    list(public.updates({"tools": {"messages": [result]}}))

    assert [x["block_id"] for x in public.citations("FC-3.2 and FC-3.3")] == ["FC-3.3"]


def test_public_chat_citations_never_fail_the_run(monkeypatch):
    public = PublicChat("run-1", "kn")

    def broken(answer):
        raise TypeError("unforeseen shape")

    monkeypatch.setattr(public.sources, "build", broken)

    assert public.citations("anything") == []
