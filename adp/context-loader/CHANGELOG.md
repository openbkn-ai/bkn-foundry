# Changelog

Chinese version: [CHANGELOG.zh-CN.md](CHANGELOG.zh-CN.md)

## Unreleased

- Relation types that are not mapped to data yet carry `status: no_mapping` in `search_schema`, `get_kn_detail` and `get_relation_types`, so a model can say how two object types relate without trying to query along that relation. In the `compact` layout the mark is the note `(status: no_mapping)` at the end of the line. An unmapped fallback path in `search_schema` carries the mark too, and no `rule`. A relation counts as unmapped when it has no mapping rules, or when an indirect relation lacks its resource or the mapping to either end. Other relation types are returned as before.
- Object types that are bound to no data source keep their data properties and primary keys in every answer; before, the permission filter left them with none. Their properties go through the same per-caller check as those of bound object types, and the object type carries `status: no_data`. With no data to query, `get_kn_detail` with `detail_level=compact` and brief `search_schema` also keep their comments and display names (`compact` drops the comments first when the answer passes the limit), the `notice` says not to look for instances, and `search_instance` names the object types it did not search. The generated SDK toolkit fingerprint does not change.
  - Deployment: Upgrade bkn-backend first. Against an older bkn-backend these object types are listed without properties, as before.
- `/mcp-compact` publishes a short wording for its business tools and their parameters, because the definitions are sent again with every model call. The tool list, the parameter names, types, enums and required lists are those of before, and so are the full texts of `/mcp`. The wording lives in `locales/<locale>/compact_descriptions.json`; the enterprise line adds its own through `mcptool.Instructions.CompactEdits`. The generated SDK toolkit fingerprint does not change.
- `search_schema` no longer fails on a large network when a word matches more concepts than one page of recall holds. Recall sorted by score only, and the backend cannot page on without a unique last key; the id now follows the score.
- An agent can read a large network in parts, and is stopped from searching it over and over.
  - `get_kn_detail` takes `concept_groups` and `object_types` (ids or names, combined when both are given). It answers with those object types and every relation type that starts or ends at one of them; with `detail_level=compact`, `schema_complete: true` then means that the picked part is complete. Names the network does not have are listed in `not_found`; when none matches, the call answers 400. The size limits apply to the picked part.
  - The navigation shell lists in `object_type_names` the object types that no concept group leads to: all of them on a network without groups. In a `compact` shell a group states `object_type_count` instead of its ids. The `notice` now leads to a second `get_kn_detail` call; `search_schema` is for callers who cannot tell which part to pick.
  - On MCP, the text of `search_schema` uses the layout of `compact`: one string for the properties of an object type, one for each relation type, no `data_source`. `response_format=json`, `schema_brief=false` and `include_columns=true` keep the old layout; `structuredContent` and REST are unchanged.
  - On MCP, `get_object_types` without `ids` lists only the id and name of each object type, so that a page holds more of them; inactive and dangling ones keep their mark. `response_format=json` and REST keep `comment`, `tags` and `data_source`.
  - Within one Interaction, `search_schema` and the listings of `get_object_types` / `get_relation_types` without `ids` count together. From the third on the answer carries a notice; after six the tools refuse and say what to do instead. `run_cypher` only gains a notice, from the tenth call on. Calls that ask for JSON, listings by `object_type_ids` and listings off `main` are not counted.
  - Deployment: Rebuild and upgrade the sandbox image together with Context Loader (the tool schema changed the generated SDK toolkit fingerprint).
- The Cypher grammar is written once for the model, in the description of `run_cypher`, and in a quarter of the characters. The `query` parameter and the MCP instructions repeated it and now refer to it. Forms the compiler refuses with a position and a rewrite hint are no longer spelled out one by one. After an empty result the description now asks for one check of the data range, and then for an answer. What `run_cypher` accepts is unchanged; the full reference stays in the Cypher manual.
  - Deployment: Rebuild and upgrade the sandbox image together with Context Loader (the tool schema changed the generated SDK toolkit fingerprint).
- `get_kn_detail` takes `detail_level=compact`: every object type (property names, types, display names, primary keys, access marks) and relation type in the fewest characters a query can be written from, with `schema_complete: true` and a `notice` that says so. Each object type writes its properties as one string and each relation type is one string (`Order-[contains]->Item`, names as Cypher takes them). A network of 31 object types and 91 relation types takes about 17,000 characters; its summary passed the 30000 limit and still took about 26,000 after losing every property. A network that does not fit answers with the navigation shell. The MCP instructions now start with `compact`, and the descriptions of `search_schema`, `get_object_types`, `get_relation_types` and `run_cypher` open with when not to call them again: an agent resends every schema answer with each later model call, and repeated schema lookups made up most of the tokens of a question. The default level stays `summary`, whose answers are unchanged.
  - Deployment: Rebuild and upgrade the sandbox image together with Context Loader (the tool schema changed the generated SDK toolkit fingerprint).
- A spelling query of `search_instance` / `kn_search` that answers 503 now counts as that spelling's failure instead of failing the whole request; 401 and 403 still fail it, and so does a 503 on the question's own query. `expansion` gains `failed_spellings`, the spellings with a failed query. (#3011)
  - Deployment: The `search_instance` output schema changed again, which changes the generated SDK toolkit fingerprint: rebuild and upgrade the sandbox image together with Context Loader.
- `search_instance` and `kn_search` can search for the other spellings of the terms in a question. A registered spelling source supplies the groups; for each spelling and searchable object type one extra `match_phrase` query runs (`match` when the filter is refused), and the results are fused with the question's own, which keep at least half of each object type's places. The response gains `expansion`, and nodes found this way gain `matched_spellings`. The Community edition registers no source, so its queries are unchanged. New settings `instance_search_config.spelling_lookup_timeout_ms` (default 1000) and `spelling_query_budget_ms` (default 3000), also in the Helm values. (#3011)
  - Deployment: The `search_instance` output schema changed, which changes the generated SDK toolkit fingerprint: rebuild and upgrade the sandbox image together with Context Loader.
- `search_instance` and brief `search_schema` keep an object type's `bkn_source_text` tag in brief mode; every other tag is still dropped there. A client of `search_instance` can then tell which hits are source-text blocks to cite without another schema call (#3543). Tool names and schemas are unchanged.
- `run_cypher` results carry `notes` when a numeric column is null in some rows or 0 in all of them, one note per such column, for example `rejected is null in 1 of 5 rows: nothing was recorded there, which is not 0`. Asked which materials had the most rejects, an Agent read a null accepted quantity as 0 rejects, and on results that were all 0 it kept querying the same figures another way. The `run_cypher` description now says a later UNION part's columns take the first part's names by position, so they need no `AS`; requires bkn-backend with that support.
  - Deployment: The `run_cypher` output schema gained `notes`, which changes the generated SDK toolkit fingerprint: rebuild and upgrade the sandbox image together with Context Loader.
- The `run_cypher` description no longer lists the date functions, `coalesce()`, `round()` and the other functions the compiler accepts among the unsupported ones, and the tool texts no longer suggest checking a complex query with `explain` before running it: a refused query returns the same error and rewrite hint when it runs, so the extra call only adds a round trip. Tool names, schemas and behaviour are unchanged.
- `search_schema` takes `field_scope` (`relevant` or `all`). With `relevant`, the MCP default, an object type with more than 20 data properties keeps only the properties closest in meaning to the query (up to 12) and its primary keys; the rest are named in `omitted_data_properties`, the original count is in `data_properties_total`, and `sample_data` and `effective_permissions` keep only the properties shown. The REST default is `all`, unchanged. With the default small model the closest properties are always taken, even for a query unrelated to the object type; narrowing falls back to every property when the field records are missing, the search fails or times out, or nothing is found. Without the default small model the search matches words only, so only an object type with more than 100 data properties is narrowed. `get_object_types` takes `fields` with `ids` to return only the named data and logic properties and reports names an object type lacks or the caller may not see in `missing_fields`. The limits are deployment settings, `concept_search_config.wide_object_type_properties` (default 20), `relevant_properties_per_object_type` (default 12) and `wide_object_type_properties_without_vectors` (default 100), also in the Helm values. Requires bkn-backend with the data property concept index and property search. (#147)
  - Deployment: Rebuild and upgrade the sandbox image together with Context Loader (the tool schemas changed the generated SDK toolkit fingerprint). Networks indexed before the upgrade get field records from the concept syncer; versioned networks need an index rebuild.
- On `/mcp-compact`, the results of the seven direct query tools open with a fixed guide before the data: the tool, the network, the row count, `output_coverage` and `data_coverage`, and, when the server can tell another page exists (`query_object_instance` cursor or known total, `list_knowledge_networks` total), the next call's arguments ready to copy. The same facts are in `_meta["openbkn.ai/result_control"]`. `/mcp` is unchanged. (#1780)
- The `run_cypher` description documents counting a node's neighbours over every relation type with a relationship without a type, as in `OPTIONAL MATCH (t)-[]-(y) RETURN t.id AS id, count(y) AS degree`; requires bkn-backend with that support. (#1793)
- Outbound HTTPS certificate verification is configurable: `OUTBOUND_TLS_INSECURE_SKIP_VERIFY` (Helm `outboundTLS.insecureSkipVerify`, default `true`, unchanged behaviour) and an optional CA bundle `OUTBOUND_TLS_CA_FILE` (Helm `outboundTLS.caSecretName` / `caSecretKey`). (#1936)
- Community Context Loader no longer exposes the Execution Factory and Dynamic Model tools or routes (action, metric, function, Skill and PTC tools and their `/kn/*` REST routes); from 0.2.2 these are part of the Professional edition. The restricted `sandbox_port` listener (default 30780) and the `service.sandboxPort` chart value are removed with them: the Community service listens on the public port only. The query tools, `run_cypher` and `get_logic_properties_values` are unchanged.
- Context Loader gains an opt-in extra listener socket (`extension/listener`) and the chart value `service.extraPorts` (default empty). A binary that registers a listener and a deployment that gives it a port (`extra_listeners.<name>.port`) get an isolated second port that serves only the routes the listener registers; the Community binary registers none and opens no second port.

- Context Loader's JSON v2 migration changes the PTC toolkit fingerprint. Rebuild the sandbox image with the regenerated SDK and upgrade it alongside Context Loader so `run_code` can start.

- `execute_skill` takes `entry_point` (a `.py` file of the Skill package, for example `scripts/main.py`) and `arguments` (the script's argv, one element per argument) and sends them to the execution factory, which runs the script with Python. `entry_shell` is deprecated: a `python <script> [args]` value is still accepted and translated, any other form (for example `bash run.sh`) is forwarded unchanged and refused by the execution factory with its reason; `entry_shell` carries its own arguments and cannot be sent together with `entry_point` or `arguments`. `get_skill_content` returns the factory's `runtime` (`runtime`, `executable`, `entry_points`, `reason`); for a Skill that is not executable, such as a package with Shell/Bash scripts only, `message` says so with the reason, so the agent reads it but does not try to run it. Requires the execution factory with the Python-only Skill contract (#3209). (#3213)
  - Deployment: Rebuild and upgrade the sandbox image together with Context Loader (the tool metadata changed the generated SDK toolkit fingerprint).

- Align MCP catalog group labels in Chinese and English, and preserve optional HTTP extension titles, group titles, and ordering in both MCP discovery profiles. Tool names, schemas, and execution behavior are unchanged.
  - Deployment: Rebuild and upgrade the sandbox image together with Context Loader. Catalog metadata contributes to the generated SDK toolkit fingerprint; `run_code` rejects an older sandbox image with `sandbox toolkit version mismatch`.

- `list_knowledge_networks` returns each network's `description` again. bkn-backend names the field `comment`, so it was dropped while reading the list and every network came back with an empty description.

- `get_kn_detail` answers within about 30000 characters, counted in the format the caller reads; over MCP the bound holds for both the text and the `structuredContent` JSON beside it. A larger summary or full answer is narrowed with a `notice`: first object types drop their property lists for `data_property_count` / `logic_property_count`, then the answer falls back to the navigation shell. New `detail_level=brief` returns only the network's name, description, concept groups and concept counts; the MCP instructions now start exploration with it. The default level stays `summary`; networks whose answer fits are unchanged.

- `get_relation_types` lists the relation type index when called without `ids`: one page in name order (50 by default, 200 at most) with `total_count` and `next_offset`, entries without `mapping_rules` and with the first 120 characters of `comment`; a page past about 30,000 characters is cut short and continues at `next_offset`. `object_type_ids` keeps the relation types that start or end at the given object types. The tool also takes `branch` in both modes. Calls with `ids` on main are unchanged.

- `get_object_types` bounds a listing page (called without `ids`) the way `get_relation_types` does: an index entry keeps the first 120 characters of `comment` (ending in `…` when cut), and a page past about 30,000 characters is cut short, continues at the first entry it left out through `next_offset`, and says why in `notice`. Naming ids returns the whole comment and is unchanged.

- `search_schema` gives the unit of a property's value type. A property that names a value type cannot declare its own unit, so in full mode `unit` now comes from the value type, enum or not, as it does from a property that declares it; brief mode and value types without a unit are unchanged. Reading the value types still happens at most once per request, and a failed read leaves `value_type` in place without a unit.

- Add opt-in HTTP MCP extensions with same-origin authenticated forwarding, licence gating, and direct control-plane tools in the full and compact profiles. Enables the EE Eval participant tools without embedding Eval business logic; the default catalogue is unchanged. (#2570)

- `search_schema` expands enums and outputs aliases (BKN spec 3.0 stage 2). A property whose value type is an enum carries `value_type` and its items as `enum: [{value, display, deprecated}]`, deprecated items included; an enum over the expansion limit (`concept_search_config.enum_expand_limit`, default 50), or any enum in brief mode, gives `enum_count` instead, and the new `enum_query` parameter looks its items up by display name or code; when it matches more items than the limit, `enum_match_count` gives the number of matches. The value type read is bounded by `schema_read_timeout_ms`. Object, relation and action types carry `aliases` at either level, data properties in full mode only. `get_kn_detail`, `get_object_types` and `get_relation_types` do not carry aliases. A network without value types or aliases gets the same output as before. (#2282)

- `search_schema` outputs the BKN spec 3.0 relation declarations: `reverse_name`, `cardinality`, `required`, `characteristics`, `verification`, `importance` (omitted when primary) and relation properties. A primary relation carries its fallback path under `fallback` with the rule for using it, and a fallback path no longer appears on its own: recalling one brings its primary in. Object, relation and action types carry `lifecycle` when not active, so a deprecated definition looked up by id (`get_object_types`, `get_relation_types`, a pinned object type) says what replaces it. A network without these declarations gets the same output as before. (#2285)

- Reserve acknowledgement-recovery time inside existing lifecycle budgets, replay start with its original idempotency key, and freeze terminal payload/artifact envelopes across retries without re-executing business tools. (#2539)

### Features & Improvements

- `search_schema` outputs the BKN spec 3.0 stage 1 property declarations on data properties: `semantic`, `required`, `unit`, `crs` and `timezone` in full mode, only `semantic` in brief mode. An undeclared field is omitted, so a network without declarations gets the same output as before. `get_kn_detail` and `get_object_types` do not carry them. (#2260)

- Platform Functions reuse governed Evidence capture to record existing structured result snapshots and actual execution identity without tool-side evidence declarations for Core Claim assembly. Snapshots omitted before publication preserve existing receipt completeness. Once a snapshot event is declared, delivery/confirmation failure can still make evidence partial. Runtime capture failures emit sanitized diagnostics; managed finish still rejects caller-owned claims. (#1332)

- Submit Interaction finish with a separate bounded POST/replay budget (default 5 seconds), preserving the exact request/key across finite retries. Unconfirmed submission now returns an MCP tool error with `retry_same_finish`; only a matching Core terminal acknowledgement is success. Tool execution is never repeated. (#2340)

- Preserve canonical business references, operation edges and causation IDs through Kafka evidence publishing; recover transient attempt-finalization infrastructure failures within the existing bounded budget without re-executing tools. (#2425)

- Stop retrying artifact uploads when ingest authentication is explicitly unconfigured. Distinguish artifact-endpoint outages from lifecycle Core outages while preserving committed start IDs, capture authorization failures, and the existing Trace I/O budgets. (#1691)

- Add opt-in durable answer handoff to Core managed finish, avoiding synchronous answer-artifact uploads while retaining the existing Trace time budget. Business completion and pending evidence are returned separately; the default legacy path is unchanged. Enable only after all Core workers have upgraded. (#1691)

- Surface actionable permission-request guidance from `run_cypher`, `search_instance`, and `get_logic_properties_values`
  - Preserve explicit row-filter and property-masking impacts across BKN Backend and Context Loader boundaries
  - Put localized Studio request links in both structured tool output and the user-facing message so MCP hosts can present them reliably

### Removed

- Remove `POST /kn/semantic-search` (both the public path and the `in/v1` internal path). Use `POST /kn/search_schema`
  - Every field that set the endpoint apart from `search_schema` -- `query_understanding`, `hits_total`, `intent_score` / `match_score` / `rerank_score` and the per-concept `samples` -- was cleared by the handler before the response was written, so `return_query_understanding: true` never had a visible effect and the response was a strict subset of `search_schema`
  - The `agent_intent_planning` and `agent_intent_retrieval` modes still spent an LLM call on intent analysis whose result was then discarded
  - Deletes the `knretrieval` and `knrerank` packages, the `SemanticSearch*` / `QueryUnderstanding` / `ConceptResult` / `KnowledgeRerank*` types, and the `api_public/kn.yaml` and `api_private/kn_schema_search.yaml` documents
  - Removes the now-unread `rerank_llm` configuration block from the service config, the Helm values and the rendered ConfigMap. Existing overrides for that key are ignored rather than rejected
- Remove `search_scope.include_object_types` / `include_relation_types` / `include_action_types` from the `kn_search` request contract
  - `kn_search` never filtered its response by concept type; the three switches were accepted and silently ignored. `search_scope.concept_groups` is unaffected, and `search_schema` keeps its own working scope switches
- Remove `retrieval_config.semantic_instance_retrieval.max_keywords` and `pre_filter_per_type_limit` from the request contract; no code has ever read them

## 0.8.0

### Features & Improvements

- Add concept group scoped Schema discovery in `search_schema`
  - Support `search_scope.concept_groups` to limit object, relation, and action schema discovery to selected BKN concept groups
  - Keep existing `search_schema` behavior unchanged when concept groups are not provided
  - Return referenced object types together with scoped relation and action schemas, so callers receive a complete Schema context
  - Note: metric schema requests carry the same concept group scope, but actual metric filtering depends on BKN metrics support
- Embed the ContextLoader standard toolset in the service startup flow
  - Automatically sync the built-in toolset to execution-factory during ContextLoader startup
  - Use `ContextLoader 标准内置工具集；契约版本: 0.8.0` as the toolset contract description

### Compatibility

- Keep compatible and legacy HTTP paths unchanged; new integrations that need concept group scope should use `search_schema`

### Documentation

- Update API, MCP schema, toolset, and release documentation for concept group scoped Schema discovery
- Document the built-in ContextLoader toolset delivery model and contract version rule

## 0.7.0

### Features & Improvements

- Add `search_schema` as the standard Schema discovery entry for MCP and HTTP callers
  - Support object, relation, action, and metric schema discovery from one interface
  - Use request body `kn_id` for the HTTP `search_schema` API
- Consolidate MCP Schema discovery around `search_schema` to reduce tool selection ambiguity for agents

### Compatibility

- Keep `kn_search` as a compatible HTTP path and `semantic-search` as a legacy HTTP path

### Documentation

- Update release overview and tool usage documentation for the `search_schema` entry unification and metric schema recall contract

- Allow REST `execute_tool` without lifecycle context, matching `search_schema`;
  keep permission checks and explicit-context validation, and leave the MCP
  managed-context requirement unchanged.
