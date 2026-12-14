# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Citations of source text, built from what a run's tools actually returned.

An answer that relies on a standard or policy should say where that text came
from, and a reader (Studio, an acceptance check) needs to verify it without
parsing prose. The model is not asked to produce this list: a model can cite a
document it never retrieved. The list is built here, from the source-text
blocks the run's own search_instance and query_object_instance calls returned,
and keeps only the blocks the answer names.

What counts as a source-text block is decided by the knowledge network, not
guessed from field names: an object type tagged ``bkn:source_text``. Its
instances carry the block's provenance in properties with fixed names
(see ``_FIELDS``); a field a network does not model is reported as null.
"""

import json
import re
from dataclasses import dataclass, field
from typing import Any

SOURCE_TEXT_TAG = "bkn:source_text"

# The tools whose rows are object instances with their object type known.
# run_cypher rows carry no object type, so they cannot be told apart from data.
_ROW_TOOLS = {"search_instance", "query_object_instance"}

# Citation field -> instance properties read for it, first present wins.
_FIELDS: dict[str, tuple[str, ...]] = {
    "document_name": ("document_name",),
    "document_id": ("document_id",),
    "content_version": ("content_version",),
    "block_id": ("block_id",),
    "chunk_id": ("chunk_id",),
    "page_no": ("page_no",),
    "section_path": ("section_path",),
    "char_start": ("char_start",),
    "char_end": ("char_end",),
}
_TEXT_FIELDS = ("text", "content")

EXCERPT_CHARS = 300
# A run reads at most this many candidate rows; one result page is far below it.
MAX_CANDIDATES = 2000
MAX_CITATIONS = 20
# A document name shorter than this, without its extension, is too likely to
# occur in an answer by accident ("K1", "A").
_MIN_STEM_CHARS = 4
# Characters that continue an identifier: a match next to one is part of a
# longer token ("p1b1" inside "p1b10"), not a mention. A dot continues it only
# when more of the identifier follows ("3.2" inside "3.2.1"), not at the end of
# a sentence.
_WORD = r"0-9A-Za-z_\-./"
_AFTER = r"(?![0-9A-Za-z_\-/]|\.[0-9A-Za-z])"


@dataclass
class _Row:
    object_type_id: str
    tool_call_id: str
    properties: dict
    identity: Any


@dataclass
class CitationCollector:
    # Object type ids tagged as source text, from any schema result in the thread.
    source_types: set[str] = field(default_factory=set)
    # Candidate rows from this run's instance tools, in retrieval order. Tags may
    # arrive after the rows (get_object_types after query_object_instance), so
    # rows are kept until the answer is final and filtered then.
    rows: list[_Row] = field(default_factory=list)

    def observe(self, tool_name: str | None, tool_call_id: str, args: dict | None, message) -> None:
        """Read one tool result of this run: tags from any schema it carries, rows
        from an instance tool."""
        body = structured_body(message)
        if body is None:
            return
        self.observe_tags(body)
        if tool_name not in _ROW_TOOLS:
            return
        if tool_name == "search_instance":
            for node in _list(body.get("nodes")):
                if isinstance(node, dict):
                    self._add(
                        node.get("object_type_id"),
                        tool_call_id,
                        node.get("properties"),
                        node.get("unique_identities"),
                    )
        else:
            object_type_id = (args or {}).get("ot_id")
            for row in _list(body.get("datas")):
                if isinstance(row, dict):
                    self._add(object_type_id, tool_call_id, row, row.get("_instance_identity"))

    def observe_tags(self, body: Any, depth: int = 0) -> None:
        """Record every object type definition in a result that carries the tag.

        get_kn_detail, search_schema, get_object_types and search_instance all
        return definitions, under different keys; walk them all rather than
        follow each tool's shape.
        """
        if depth > 8:
            return
        if isinstance(body, dict):
            tags = body.get("tags")
            if isinstance(tags, list) and SOURCE_TEXT_TAG in tags:
                for key in ("concept_id", "id", "ot_id", "object_type_id"):
                    value = body.get(key)
                    if isinstance(value, str) and value:
                        self.source_types.add(value)
                        break
            for value in body.values():
                if isinstance(value, (dict, list)):
                    self.observe_tags(value, depth + 1)
        elif isinstance(body, list):
            for item in body:
                self.observe_tags(item, depth + 1)

    def _add(self, object_type_id, tool_call_id, properties, identity) -> None:
        if not isinstance(object_type_id, str) or not object_type_id:
            return
        if not isinstance(properties, dict) or len(self.rows) >= MAX_CANDIDATES:
            return
        self.rows.append(_Row(object_type_id, tool_call_id, properties, identity))

    def build(self, answer: str) -> list[dict]:
        """The source-text blocks this run retrieved that the answer names.

        A block is kept when the answer names its block id, or names its document
        and names no block id of that document (a document-level citation then
        covers the document's retrieved blocks). Ordered by where the answer
        first names each one, so the order matches footnotes in the text.
        """
        if not answer or not self.source_types:
            return []
        blocks: list[tuple[dict, int | None, int | None]] = []
        seen: set[tuple] = set()
        for row in self.rows:
            if row.object_type_id not in self.source_types:
                continue
            citation = _citation(row)
            key = (
                row.object_type_id,
                citation["document_id"] or citation["document_name"],
                citation["content_version"],
                citation["block_id"],
                citation["char_start"],
                citation["char_end"],
            )
            if key in seen:
                continue
            seen.add(key)
            blocks.append(
                (
                    citation,
                    _mention(answer, citation["block_id"]),
                    _document_mention(answer, citation["document_name"]),
                )
            )
        # Documents the answer cites block by block: their other blocks were
        # retrieved but not relied on.
        cited_by_block = {
            _document_key(citation)
            for citation, block_at, _ in blocks
            if block_at is not None
        }
        kept = []
        for order, (citation, block_at, document_at) in enumerate(blocks):
            if block_at is not None:
                at = block_at
            elif document_at is not None and _document_key(citation) not in cited_by_block:
                at = document_at
            else:
                continue
            kept.append((at, order, citation))
        kept.sort(key=lambda item: (item[0], item[1]))
        return [
            {"index": index, **citation}
            for index, (_, _, citation) in enumerate(kept[:MAX_CITATIONS], start=1)
        ]


def structured_body(message) -> dict | None:
    """A tool result's structured payload: the MCP structured content kept in the
    ToolMessage artifact, else JSON text (response_format=json). TOON text is
    not parsed; the full Context Loader surface always sends structured content
    alongside it."""
    if getattr(message, "status", None) == "error":
        return None
    artifact = getattr(message, "artifact", None)
    if isinstance(artifact, dict):
        for key in ("structured_content", "structuredContent"):
            if isinstance(artifact.get(key), dict):
                return artifact[key]
    content = getattr(message, "content", None)
    texts = (
        [content]
        if isinstance(content, str)
        else [
            block.get("text", "")
            for block in content or []
            if isinstance(block, dict) and isinstance(block.get("text"), str)
        ]
    )
    for text in texts:
        text = text.strip()
        if not text.startswith("{"):
            continue
        try:
            parsed = json.loads(text)
        except ValueError:
            continue
        if isinstance(parsed, dict):
            return parsed
    return None


def _list(value) -> list:
    return value if isinstance(value, list) else []


def _citation(row: _Row) -> dict:
    props = row.properties
    citation: dict[str, Any] = {}
    for name, keys in _FIELDS.items():
        citation[name] = next(
            (_scalar(props[key]) for key in keys if props.get(key) not in (None, "")),
            None,
        )
    for name in ("char_start", "char_end", "page_no"):
        citation[name] = _int(citation[name])
    if citation["block_id"] is None:
        citation["block_id"] = _single_identity(row.identity)
    for name in ("document_id", "content_version", "block_id", "chunk_id"):
        if citation[name] is not None:
            citation[name] = str(citation[name])
    text = next((props[key] for key in _TEXT_FIELDS if isinstance(props.get(key), str)), None)
    citation["excerpt"] = _excerpt(text)
    citation["object_type_id"] = row.object_type_id
    citation["tool_call_id"] = row.tool_call_id
    return citation


def _scalar(value):
    if isinstance(value, (str, int, float, bool)):
        return value
    if isinstance(value, list) and all(isinstance(item, str) for item in value):
        # section_path may be modelled as the list of headings.
        return " / ".join(value)
    return None


def _int(value):
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        return value
    if isinstance(value, float) and value.is_integer():
        return int(value)
    if isinstance(value, str) and value.strip().isdigit():
        return int(value.strip())
    return None


def _single_identity(identity) -> str | None:
    """The instance's primary key when it is a single value, used as the block id
    for a network that models no block_id property."""
    if isinstance(identity, dict) and len(identity) == 1:
        value = next(iter(identity.values()))
        if isinstance(value, (str, int)) and not isinstance(value, bool):
            return str(value)
    return None


def _excerpt(text: str | None) -> str | None:
    if not text:
        return None
    text = " ".join(text.split())
    return text if len(text) <= EXCERPT_CHARS else text[:EXCERPT_CHARS] + "…"


def _document_key(citation: dict):
    return citation["document_id"] or citation["document_name"]


def _mention(answer: str, token: str | None) -> int | None:
    """Where the answer first names token as a whole identifier, else None."""
    if not token:
        return None
    found = re.search(rf"(?<![{_WORD}]){re.escape(token)}{_AFTER}", answer)
    return found.start() if found else None


def _document_mention(answer: str, name: str | None) -> int | None:
    """Where the answer first names the document, by its full name or by its name
    without the file extension (answers often drop ".md")."""
    if not isinstance(name, str) or not name.strip():
        return None
    name = name.strip()
    candidates = [name]
    stem, dot, extension = name.rpartition(".")
    if dot and stem and extension.isalnum() and len(extension) <= 5:
        candidates.append(stem)
    positions = [
        answer.find(candidate)
        for candidate in candidates
        if len(candidate) >= _MIN_STEM_CHARS and candidate in answer
    ]
    return min(positions) if positions else None
