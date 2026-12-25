# 📚 Context Loader

## 📖 Overview

The **Context Loader** (including **agent-retrieval** services) assembles **high-quality context** for agents: ontology-aware recall, ranking, and on-demand loading from BKN and data plane. It sits between raw data/VEGA and the agent runtime.

The Context Loader is also exposed as an **MCP server**, providing **MCP tools** that coding agents and LLM-based applications can use directly.

Typical ingress prefix:

| Prefix | Role |
| --- | --- |
| `/api/agent-retrieval/v1` | Retrieval and context assembly APIs |

**Related modules:** [BKN Engine](bkn.md), [VEGA Engine](vega.md).

---

## 🔌 MCP integration

The Context Loader exposes a standard [MCP (Model Context Protocol)](https://modelcontextprotocol.io) server over Streamable HTTP transport. AI coding tools (Cursor, Claude Desktop, Cline, etc.) and custom agents can call all Context Loader capabilities directly via the MCP protocol.

### Endpoint URL

```
https://<access-address>/api/agent-retrieval/v1/mcp
```

### Configure in Cursor

Create `.cursor/mcp.json` in your project root (or globally at `~/.cursor/mcp.json`):

```json
{
  "mcpServers": {
    "openbkn-context-loader": {
      "url": "https://<access-address>/api/agent-retrieval/v1/mcp",
      "headers": {
        "Authorization": "Bearer <token>"
      }
    }
  }
}
```

Get a token with `openbkn auth token`. Once saved, Cursor will auto-discover the MCP tools exposed by Context Loader, and the agent can call them directly in conversation.

### Configure in Claude Desktop

Edit `claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "openbkn-context-loader": {
      "url": "https://<access-address>/api/agent-retrieval/v1/mcp",
      "headers": {
        "Authorization": "Bearer <token>"
      }
    }
  }
}
```

### Available MCP Tools

Once configured, MCP clients can discover and call these tools (your deployment is authoritative — run `openbkn context info` to see the live catalog):

| Tool | Purpose |
|------|---------|
| `bkn_start_interaction` / `bkn_finish_interaction` | Session lifecycle (business traceability) |
| `list_knowledge_networks` | List knowledge networks |
| `get_kn_detail` | Fetch a KN's schema — `compact` gives the complete structure at once, `summary` the skeleton, then drill down by id |
| `search_schema` | Search object / relation schemas |
| `get_object_types` / `get_relation_types` | Full definitions for given ids; with no ids, list the index by page |
| `search_instance` | Recall instances from one natural-language question, with the trimmed object types needed to read them |
| `query_object_instance` | Query object instances with conditions |
| `query_instance_subgraph` | Query the relation subgraph around instances along known paths |
| `explore_subgraph` | Explore what an object type connects to by direction and hop count, without knowing the path |
| `get_logic_properties_values` | Compute derived (Cypher-backed) property values |
| `run_cypher` | Query in Cypher over object type and relation type names; suited to aggregation, ranking and multi-hop questions |
| `search_native_tools` / `describe_native_tool` / `execute_native_tool` | On-demand gateway, offered only on the compact entry `/mcp-compact` |

The input, output and intended use of every tool are described in the "工具目录" (tool catalog) section of the API reference [Context Loader · MCP service API](../../../docs/api/context-loader/mcp.yaml).

**Compact entry**: `https://<access-address>/api/agent-retrieval/v1/mcp-compact` is a second MCP endpoint with the same authentication, managed session and tool semantics as `/mcp`, meant for hosts that send every tool definition with each model call. It publishes 12 tools: the two lifecycle tools; seven query tools — `list_knowledge_networks`, `get_kn_detail`, `search_schema`, `search_instance`, `query_object_instance`, `run_cypher` and `query_instance_subgraph`; and the three gateway tools. The other tools are left out of `tools/list`: find one with `search_native_tools`, then run it by name with `execute_native_tool`. The results of the seven query tools open with a short guide: how many rows, whether all of them are shown (`output_coverage`), whether they cover all the data (`data_coverage`), and, when another page certainly exists, the arguments of the next call, ready to copy.

`run_sql`, `list_resources` and `describe_resource` have been removed, from MCP and from REST
(`POST /kn/run_sql` and the other two now answer 404): they answered with physical columns
under the caller's own data-resource grants, outside the property-level rules the knowledge
network applies. Aggregate with `run_cypher`.

Before an agent writes a query, have it call `get_kn_detail` with `detail_level=compact`: every object type (property names, types, display names, primary keys) and relation type comes back at once in a compact form, and with `schema_complete: true` the structure is complete, so the agent can write `run_cypher` without another schema lookup. An agent resends this answer with every model call, so a shorter form saves tokens each time. A network that does not fit in about 30000 characters answers with the navigation shell instead, and is read in parts as described below; at a dozen properties an object type, about 50 object types and 150 relation types fit.

On a knowledge network of more than 200 object types or more than 600 relation types, `get_kn_detail` answers with its navigation shell: the concept groups, a count per concept kind and a `notice`, with the two concept arrays null (at every `detail_level`). The full schema of such a network runs past a megabyte, which no model can read; at that size pick 1-3 concept groups and call `get_kn_detail` again with `concept_groups` and `detail_level=compact`, which returns the complete structure of those groups and every relation type they take part in. When the network defines no concept groups, the shell lists the names of all object types in `object_type_names`: pass the ones you need as `object_types`. Both parameters take ids or names. Search with `search_schema` only when you cannot tell which part to pick. To walk every object type of such a network instead, call `get_object_types` with no `ids` to list the object types (id and name, plus the comment and more with `response_format=json`; 50 per page; the response carries `total_count` and `next_offset`), then name the ids you want.

When the data resource an object type is bound to no longer exists, `get_kn_detail` still lists the object type, marked `status: "dangling"` with a `dangling_reason` (`kind: resource_not_found` and the missing `resource_id`) and no properties; the top-level `dangling_object_type_ids` gathers their ids. Restore the resource or rebind the data source before querying its instances. `explore_subgraph` skips a relation type whose backing resource no longer exists and lists its id and the missing resource id in `skipped_relation_types`, so `relation_paths` holds no edge of it; `query_instance_subgraph` names its relation types explicitly, so it fails instead, with the relation type id and resource id in the error. Only a missing resource is handled this way: a refusal to access the resource still fails the call.

On MCP, `search_schema` gives a wide object type (more than 20 data properties) only the properties that bear on the question: up to 12 chosen by meaning, plus the primary keys. The names it leaves out are in `omitted_data_properties` and the full count is in `data_properties_total`; fetch any of them with `get_object_types`, passing both `ids` and `fields` (a list of property names). Pass `field_scope=all` for every property; the REST endpoint defaults to `all`. The relevant properties are found through field records in the concept index; until the index holds those records, every property is returned as before. Choosing by meaning needs the default small model. Without it the search matches words only and misses most properties a question means but does not name, so only an object type with more than 100 data properties is narrowed. 20, 12 and 100 are defaults; a deployment sets them in the Context Loader configuration as `concept_search_config.wide_object_type_properties`, `relevant_properties_per_object_type` and `wide_object_type_properties_without_vectors`.

On MCP, `search_schema` answers in the same compact form as `get_kn_detail` with `compact`. A program that reads fields passes `response_format=json` or reads `structuredContent`; both carry the full fields. Searching the schema again and again within one question makes the context longer each time: from the third search on the answer carries a notice, and after six searches `search_schema` and listings without `ids` stop answering. Reading known types by name or id is not limited.

Every tool except `list_knowledge_networks`, the lifecycle tools and the gateway tools requires `kn_id` (knowledge network ID). Use `openbkn bkn list` to find it.

For a managed session, call `bkn_start_interaction` first: use `conversation_mode=new` without
`conversation_id` when there is no current Conversation; use `conversation_mode=continue` with
the `conversation_id` returned by the prior start to continue one. Pass the returned `bkn_context`
to all business tools, then call `bkn_finish_interaction` before replying. A host-provided
conversation mapping remains authoritative.

### Verify with CLI

You can verify the MCP server without configuring a full MCP client. There is no global "current KN" setting — `kn-id` is a positional argument on every command:

```bash
# Deployment-wide tool catalog (no kn-id needed)
openbkn context info

# Tools advertised for one knowledge network's session
openbkn context tools <kn-id>
```

---

## 💻 CLI

The command group is `openbkn context`. (The earlier `openbkn context-loader` group was renamed, and its `config set/use/list/show/remove` subcommands are gone — `kn-id` is now a positional argument on every command.) Commands that take tool arguments accept them as `--args '<json>'`.

### Catalog and introspection

```bash
# Deployment-wide tool catalog (no kn-id)
openbkn context info

# Per-session tools / resources / prompts
openbkn context tools <kn-id>
openbkn context resources <kn-id>
openbkn context templates <kn-id>
openbkn context prompts <kn-id>
openbkn context prompt <kn-id> <name> --args '{"k":"v"}'
openbkn context resource <kn-id> <uri>
```

### Schema exploration

```bash
# Semantic schema search, optionally scoped
openbkn context search-schema <kn-id> "customer order relationships"
openbkn context search-schema <kn-id> "which object types describe a customer" \
  --scope object,relation --max 10

# Progressive schema: skeleton first, then drill down by id
openbkn context kn-detail <kn-id> --detail-level summary
openbkn context object-types <kn-id> ot_customer ot_order
openbkn context relation-types <kn-id> rt_purchase
```

### Instance queries

```bash
# Object instances with conditions
openbkn context query-object-instance <kn-id> --args '{
  "ot_id": "ot_orders",
  "filters": [{"field": "priority", "op": "==", "value": "high"}],
  "limit": 20
}'

# Relation subgraph around instances
openbkn context query-instance-subgraph <kn-id> --args '{
  "relation_type_paths": [{
    "object_types": [
      {"id": "ot_orders",   "condition": {"operation": "and", "sub_conditions": []}, "limit": 10},
      {"id": "ot_customer", "condition": {"operation": "and", "sub_conditions": []}, "limit": 10}
    ],
    "relation_types": [{
      "relation_type_id": "rt_belongs_to",
      "source_object_type_id": "ot_orders",
      "target_object_type_id": "ot_customer"
    }]
  }]
}'
```

### Logic properties

```bash
# Computed / derived property values
openbkn context get-logic-properties <kn-id> --args '{
  "ot_id": "ot_orders",
  "query": "how overdue are these orders",
  "_instance_identities": [{"...": "copied verbatim from _instance_identity in a query result"}],
  "properties": ["days_overdue"]
}'
```

### Calling any tool

The catalog grows between releases and the CLI does not wrap every tool. `tool-call` invokes any MCP tool by name; `call-method` invokes any MCP method:

```bash
openbkn context tool-call <kn-id> run_cypher --args '{"query":"MATCH (o:orders) RETURN count(*) AS n"}'
openbkn context call-method <kn-id> tools/list
```

### End-to-End Example

```bash
KN=<kn-id>

# 1. See which tools this session exposes
openbkn context tools "$KN"

# 2. Find the relevant object type
openbkn context search-schema "$KN" "high-priority orders" --scope object

# 3. Query instances
openbkn context query-object-instance "$KN" --args '{
  "ot_id": "ot_orders",
  "filters": [{"field": "priority", "op": "==", "value": "high"}],
  "limit": 10
}'

# 4. Explore the neighbourhood
openbkn context query-instance-subgraph "$KN" --args '{
  "relation_type_paths": [{
    "object_types": [
      {"id": "ot_orders",   "condition": {"operation": "and", "sub_conditions": []}, "limit": 10},
      {"id": "ot_customer", "condition": {"operation": "and", "sub_conditions": []}, "limit": 10}
    ],
    "relation_types": [{
      "relation_type_id": "rt_belongs_to",
      "source_object_type_id": "ot_orders",
      "target_object_type_id": "ot_customer"
    }]
  }]
}'
```

---

## TypeScript SDK

> More runnable examples ship with the `@openbkn/bkn-sdk` npm package.

```typescript
import { createClient } from '@openbkn/bkn-sdk';

const bkn = createClient({ baseUrl: 'https://<access-address>', token: process.env.BKN_TOKEN });

const knId = 'kn-001';

// Catalog
console.log(await bkn.context.info());
console.log(await bkn.context.tools(knId));

// Schema exploration
const schema = await bkn.context.searchSchema(knId, 'high-priority orders', { scope: ['object'] });
const skeleton = await bkn.context.knDetail(knId, 'summary');
const ots = await bkn.context.objectTypes(knId, ['ot_orders']);

// Instance queries
const instances = await bkn.context.queryObjectInstance(knId, {
  ot_id: 'ot_orders',
  filters: [{ field: 'priority', op: '==', value: 'high' }],
  limit: 20,
});

const subgraph = await bkn.context.queryInstanceSubgraph(knId, {
  relation_type_paths: [{
    object_types: [
      { id: 'ot_orders', condition: { operation: 'and', sub_conditions: [] }, limit: 10 },
      { id: 'ot_customer', condition: { operation: 'and', sub_conditions: [] }, limit: 10 },
    ],
    relation_types: [{
      relation_type_id: 'rt_belongs_to',
      source_object_type_id: 'ot_orders',
      target_object_type_id: 'ot_customer',
    }],
  }],
});

// Logic properties
// _instance_identities must be copied verbatim from the previous result's
// _instance_identity field — never hand-written
const logic = await bkn.context.logicProperties(knId, {
  ot_id: 'ot_orders',
  query: 'how overdue are these orders',
  _instance_identities: instances.map((r: any) => r._instance_identity),
  properties: ['days_overdue'],
});

// Anything not wrapped: call the tool by name
const counted = await bkn.context.toolCall(knId, 'run_cypher', {
  query: 'MATCH (o:orders) RETURN count(*) AS n',
});
```

---

## curl

REST paths are `/api/agent-retrieval/v1/kn/<tool-name>`, matching the MCP tool names. Health checks live under `/health`, outside the `/api` prefix.

> **Read this first**: since 0.1.3 every POST to `/kn/*` requires a `bkn_context` in the body and
> returns 400 without one. The check is unconditional and fail-closed (`rest_public_handler.go:67`
> mounts the middleware unconditionally; `isLifecycleBusinessRequest` matches any POST whose path
> contains `/kn/`), so **the curl examples below are rejected on a build from current code**. The
> v0.1.2 release does not have this middleware and runs them as written.
>
> `bkn_context` accepts exactly five fields: `conversation_id`, `interaction_id`,
> `parent_operation_id`, `causation_event_ids`, `business_refs`. Anything else returns
> `invalid_business_context` — in particular **you cannot pass `operation_key`**; the server derives
> it from trusted request correlation. A missing `conversation_id` returns `conversation_required`;
> a missing `interaction_id` returns `interaction_required`.
>
> Those ids come from `bkn_start_interaction`, which is exposed only over MCP — there is no REST
> route for it. So on 0.1.3+ a plain HTTP caller cannot obtain them: use the MCP transport instead
> (`openbkn context ...` goes through it and the server derives the session per connection).

```bash
# On 0.1.3+ the body needs a session supplied by MCP; plain curl cannot mint one:
# {"kn_id":"kn-001","query":"orders","bkn_context":{"conversation_id":"…","interaction_id":"…"}}
```

```bash
# Health check (no auth)
curl -sk "https://<access-address>/health/ready"
curl -sk "https://<access-address>/health/alive"

# Schema search
curl -sk -X POST "https://<access-address>/api/agent-retrieval/v1/kn/search_schema" \
  -H "Authorization: Bearer $(openbkn auth token)" \
  -H "Content-Type: application/json" \
  -d '{"kn_id":"kn-001","query":"high-priority orders"}'

# Query object instances
curl -sk -X POST "https://<access-address>/api/agent-retrieval/v1/kn/query_object_instance" \
  -H "Authorization: Bearer $(openbkn auth token)" \
  -H "Content-Type: application/json" \
  -d '{
    "kn_id": "kn-001",
    "ot_id": "ot_orders",
    "filters": [{"field":"priority","op":"==","value":"high"}],
    "limit": 20
  }'

# Query an instance subgraph
curl -sk -X POST "https://<access-address>/api/agent-retrieval/v1/kn/query_instance_subgraph" \
  -H "Authorization: Bearer $(openbkn auth token)" \
  -H "Content-Type: application/json" \
  -d '{
    "kn_id": "kn-001",
    "relation_type_paths": [{
      "object_types": [
        {"id":"ot_orders","condition":{"operation":"and","sub_conditions":[]},"limit":10},
        {"id":"ot_customer","condition":{"operation":"and","sub_conditions":[]},"limit":10}
      ],
      "relation_types": [{
        "relation_type_id":"rt_belongs_to",
        "source_object_type_id":"ot_orders",
        "target_object_type_id":"ot_customer"
      }]
    }]
  }'

# Logic properties (path is logic-property-resolver, not the tool name)
curl -sk -X POST "https://<access-address>/api/agent-retrieval/v1/kn/logic-property-resolver" \
  -H "Authorization: Bearer $(openbkn auth token)" \
  -H "Content-Type: application/json" \
  -d '{
    "kn_id": "kn-001",
    "ot_id": "ot_orders",
    "query": "how overdue are these orders",
    "_instance_identities": [{"...": "copied from _instance_identity in a query result"}],
    "properties": ["days_overdue"]
  }'
```

---

## Retired command mapping

| Retired | Current practice |
| --- | --- |
| `openbkn context-loader config set/use/list/show/remove` | Gone; `kn-id` is a positional argument on every command |
| `openbkn context-loader tools` / `openbkn mcp tools` | `openbkn context tools <kn-id>` (deployment catalog: `openbkn context info`) |
| `openbkn kn-search <kn_id> <query>` | `openbkn context search-schema <kn-id> <query>` |
| `openbkn query-object-instance <kn_id> <ot_id> <id>` | `openbkn context query-object-instance <kn-id> --args '<json>'` |
| `openbkn query-instance-subgraph <kn_id> <ot_id> <id>` | `openbkn context query-instance-subgraph <kn-id> --args '<json>'` |
| `openbkn get-logic-properties <kn_id> <ot_id> <id>` | `openbkn context get-logic-properties <kn-id> --args '<json>'` |
| `openbkn config set/use` (CLI profiles) | `openbkn auth login` / `openbkn auth use` / `openbkn auth list` |
