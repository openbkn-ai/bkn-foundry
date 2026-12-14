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
    """A data row that happens to have a document_name is not source text."""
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


def test_document_mention_cites_its_blocks_unless_the_answer_names_blocks_of_it():
    rows = [block("FC-3.2"), block("FC-3.3"), block("B-1", document="Building Code.pdf", document_id="doc-2")]
    c = collector(searched(*rows))

    # Fire Code is cited block by block, so only FC-3.3; Building Code by name,
    # without its extension.
    citations = c.build("Per Building Code, doors open outward (Fire Code.md FC-3.3).")

    assert [(x["index"], x["block_id"]) for x in citations] == [(1, "B-1"), (2, "FC-3.3")]


def test_short_document_names_are_not_matched_by_accident():
    c = collector(searched(block("FC-3.2", document="A1.md")))

    assert c.build("Room A1 is closed.") == []


def test_order_follows_the_answer_and_duplicates_collapse():
    first = searched(block("FC-3.2"), block("FC-3.3"), call_id="call-1")
    again = searched(block("FC-3.3"), call_id="call-2")
    c = collector(first, again)

    citations = c.build("FC-3.3 first, then FC-3.2, FC-3.3 again.")

    assert [(x["index"], x["block_id"], x["tool_call_id"]) for x in citations] == [
        (1, "FC-3.3", "call-1"),
        (2, "FC-3.2", "call-1"),
    ]


def test_query_object_instance_rows_use_the_called_type_and_identity():
    rows = {
        "datas": [
            {
                "_display": "x",
                "_instance_identity": {"id": "blk-7"},
                "document_name": "Fire Code.md",
                "content": "Signs must be lit.",
            }
        ]
    }
    message = tool_message("query_object_instance", "q-1", rows)
    c = collector(("query_object_instance", "q-1", {"kn_id": "kn", "ot_id": CLAUSE}, message))

    citations = c.build("Signs must be lit (blk-7).")

    assert citations[0]["block_id"] == "blk-7"
    assert citations[0]["excerpt"] == "Signs must be lit."
    assert citations[0]["document_id"] is None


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
