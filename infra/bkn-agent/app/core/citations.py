# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Citations of source text, built from what a run's tools actually returned.

An answer that relies on a standard or policy should say where that text came
from, and a reader (Studio, an acceptance check) needs to verify it without
parsing prose. The model is not asked to produce this list: a model can cite a
document it never retrieved. The list is built here, from the source-text
blocks the run's own search_instance and query_object_instance calls returned,
and keeps only the blocks whose block id the answer writes out.

What counts as a source-text block is decided by the knowledge network, not
guessed from field names: an object type tagged ``bkn_source_text``. Its
instances carry the block's provenance in properties with fixed names
(see ``_FIELDS``); a field a network does not model is reported as null.

Only a ``block_id`` property the network declares is matched against the
answer. A document name is not: the answer may name a document to say what it
does not cover, a short name occurs inside a longer one, and the run may have
read blocks of that document the model never relied on.
"""

import json
import re
from dataclasses import dataclass, field
from typing import Any

SOURCE_TEXT_TAG = "bkn_source_text"

# The tools whose rows are object instances with their object type known.
# run_cypher rows carry no object type, so they cannot be told apart from data.
_ROW_TOOLS = {"search_instance", "query_object_instance"}
# The tools whose results are object type definitions, tags included.
# search_instance also carries definitions, under its object_types only.
_SCHEMA_TOOLS = {"get_kn_detail", "search_schema", "get_object_types"}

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
    # Object type ids tagged as source text, from schema results in the thread.
    source_types: set[str] = field(default_factory=set)
    # Candidate rows from this run's instance tools, in retrieval order. Tags may
    # arrive after the rows (get_object_types after query_object_instance), so
    # rows are kept until the answer is final and filtered then.
    rows: list[_Row] = field(default_factory=list)

    def observe(self, tool_name: str | None, tool_call_id: str, args: dict | None, message) -> None:
        """Read one tool result: tags from the object type definitions it
        carries, and candidate rows when it is an instance tool."""
        body = structured_body(message)
        if body is None:
            return
        if tool_name in _SCHEMA_TOOLS:
            self.observe_tags(body)
        elif tool_name == "search_instance":
            self.observe_tags(body.get("object_types"))
        if tool_call_id is None or tool_name not in _ROW_TOOLS:
            return
        if tool_name == "search_instance":
            for node in _list(body.get("nodes")):
                if isinstance(node, dict):
                    self._add(
                        node.get("object_type_id"),
                        tool_call_id,
                        node.get("properties"),
                        _node_identity(node),
                    )
        else:
            object_type_id = (args or {}).get("ot_id")
            for row in _list(body.get("datas")):
                if isinstance(row, dict):
                    self._add(object_type_id, tool_call_id, row, row.get("_instance_identity"))

    def observe_tags(self, body: Any, depth: int = 0) -> None:
        """Record the object type definitions in a schema result that carry the
        tag. get_kn_detail, search_schema and get_object_types nest them under
        different keys, so the result is walked rather than each shape followed;
        only schema results are walked, never instance data."""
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
        """The source-text blocks this run retrieved whose block id the answer
        writes out, in the order the answer first writes them.

        A block id that more than one retrieved document uses is cited only for
        the documents the answer also names; otherwise the answer does not say
        which one it means, and none is cited.
        """
        if not answer or not self.source_types:
            return []
        blocks: list[tuple[dict, str | None]] = []
        seen: set[tuple] = set()
        for row in self.rows:
            if row.object_type_id not in self.source_types:
                continue
            citation, match_id = _citation(row)
            key = (
                row.object_type_id,
                _document_key(citation),
                citation["content_version"],
                citation["block_id"],
                citation["chunk_id"],
                citation["char_start"],
                citation["char_end"],
                json.dumps(row.identity, sort_keys=True, ensure_ascii=False, default=str),
            )
            if key in seen:
                continue
            seen.add(key)
            blocks.append((citation, match_id))
        documents_of: dict[str, set] = {}
        for citation, match_id in blocks:
            if match_id is not None:
                documents_of.setdefault(match_id, set()).add(_document_key(citation))
        kept = []
        for order, (citation, match_id) in enumerate(blocks):
            at = _mention(answer, match_id)
            if at is None:
                continue
            if len(documents_of[match_id]) > 1 and not _names_document(answer, citation["document_name"]):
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


def _node_identity(node: dict):
    """A search_instance node's identity. unique_identities is often empty on
    this path; the identity then sits in the properties, where
    query_object_instance rows carry it too."""
    properties = node.get("properties")
    fallback = properties.get("_instance_identity") if isinstance(properties, dict) else None
    return node.get("unique_identities") or fallback


def _list(value) -> list:
    return value if isinstance(value, list) else []


def _citation(row: _Row) -> tuple[dict, str | None]:
    """The citation item, and the block id to look for in the answer.

    Only a block_id property the network declares is looked for, never a
    primary key: a key such as 3 or 7 occurs in any answer that counts.
    """
    props = row.properties
    citation: dict[str, Any] = {}
    for name, keys in _FIELDS.items():
        citation[name] = next(
            (_scalar(props[key]) for key in keys if props.get(key) not in (None, "")),
            None,
        )
    for name in ("char_start", "char_end", "page_no"):
        citation[name] = _int(citation[name])
    for name in ("document_id", "content_version", "block_id", "chunk_id"):
        if citation[name] is not None:
            citation[name] = str(citation[name])
    match_id = citation["block_id"] if _distinctive(citation["block_id"]) else None
    text = next((props[key] for key in _TEXT_FIELDS if isinstance(props.get(key), str)), None)
    citation["excerpt"] = _excerpt(text)
    citation["object_type_id"] = row.object_type_id
    citation["tool_call_id"] = row.tool_call_id
    return citation, match_id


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


def _excerpt(text: str | None) -> str | None:
    if not text:
        return None
    text = " ".join(text.split())
    return text if len(text) <= EXCERPT_CHARS else text[:EXCERPT_CHARS] + "…"


def _document_key(citation: dict):
    return citation["document_id"] or citation["document_name"]


def _distinctive(block_id: str | None) -> bool:
    """A block id worth looking for in prose: one with a letter in it. A bare
    number ("3", "12") occurs in any answer that counts or dates something."""
    return bool(block_id) and any(char.isalpha() for char in block_id)


def _mention(answer: str, token: str | None) -> int | None:
    """Where the answer first writes token as a whole identifier, else None."""
    if not token:
        return None
    found = re.search(rf"(?<![{_WORD}]){re.escape(token)}{_AFTER}", answer)
    return found.start() if found else None


def _names_document(answer: str, name: str | None) -> bool:
    """Whether the answer names the document as a whole name: by its full name
    or without its file extension, and not inside a longer name ("防火规范"
    inside "建筑设计防火规范", "Fire Code" inside "Fire Codes")."""
    if not isinstance(name, str) or not name.strip():
        return False
    name = name.strip()
    candidates = [name]
    stem, dot, extension = name.rpartition(".")
    if dot and stem and extension.isalnum() and len(extension) <= 5:
        candidates.append(stem)
    for candidate in candidates:
        start = answer.find(candidate)
        while start != -1:
            before = answer[start - 1] if start else ""
            end = start + len(candidate)
            after = answer[end] if end < len(answer) else ""
            if not _continues(before) and not _continues(after):
                return True
            start = answer.find(candidate, start + 1)
    return False


def _continues(char: str) -> bool:
    return bool(char) and (char.isalnum() or char in "_-")
