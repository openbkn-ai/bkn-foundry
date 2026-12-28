# 📚 Context Loader

## 📖 概述

**Context Loader** 实现 MCP（Model Context Protocol）JSON-RPC 协议的**分层检索**，为智能体组装高质量上下文。它在原始数据 / VEGA 与智能体运行时之间提供三层渐进式加载：

| 层级 | 内容 | 典型用途 |
| --- | --- | --- |
| Layer 1 | Schema 搜索 — 对象类、关系类元信息 | 理解领域结构 |
| Layer 2 | 实例查询 — 对象实例、子图 | 获取具体业务数据 |
| Layer 3 | 逻辑属性 — 计算字段 | 驱动智能体决策 |

典型 Ingress 前缀：

| 前缀 | 作用 |
| --- | --- |
| `/api/agent-retrieval/v1` | 检索与上下文组装 API |

**相关模块：** [BKN 引擎](bkn.md)、[VEGA 引擎](vega.md)。

---

## 🔌 MCP 接入

Context Loader 对外暴露标准 [MCP (Model Context Protocol)](https://modelcontextprotocol.io) 服务器，支持 Streamable HTTP 传输。AI 编码工具（Cursor、Claude Desktop、Cline 等）和自研 Agent 可直接通过 MCP 协议调用 Context Loader 的全部能力。

### 端点地址

```
https://<访问地址>/api/agent-retrieval/v1/mcp
```

### 在 Cursor 中配置

在项目根目录创建 `.cursor/mcp.json`（或全局 `~/.cursor/mcp.json`）：

```json
{
  "mcpServers": {
    "openbkn-context-loader": {
      "url": "https://<访问地址>/api/agent-retrieval/v1/mcp",
      "headers": {
        "Authorization": "Bearer <token>"
      }
    }
  }
}
```

Token 可通过 `openbkn auth token` 命令获取。配置保存后，Cursor 会自动发现 Context Loader 暴露的 MCP 工具，Agent 在对话中即可直接调用。

### 在 Claude Desktop 中配置

编辑 `claude_desktop_config.json`：

```json
{
  "mcpServers": {
    "openbkn-context-loader": {
      "url": "https://<访问地址>/api/agent-retrieval/v1/mcp",
      "headers": {
        "Authorization": "Bearer <token>"
      }
    }
  }
}
```

### MCP 工具列表

配置完成后，MCP 客户端可获取以下工具（以部署实际返回为准，用 `openbkn context info` 查看当前目录）：

| 工具 | 用途 |
|------|------|
| `bkn_start_interaction` / `bkn_finish_interaction` | 会话生命周期（业务可追溯性） |
| `list_knowledge_networks` | 列出知识网络 |
| `get_kn_detail` | 取知识网络 Schema：`compact` 一次给出完整结构，`summary` 给骨架，再按 id 下钻 |
| `search_schema` | 搜索对象类 / 关系类的 Schema |
| `get_object_types` / `get_relation_types` | 按 id 取对象类 / 关系类的完整定义；不传 id 时按页列举索引 |
| `search_instance` | 用一句自然语言直接召回实例，并附带对象类精简定义 |
| `query_object_instance` | 条件查询对象实例 |
| `query_instance_subgraph` | 沿关系类路径查询实例子图 |
| `explore_subgraph` | 不预先知道路径时，从起点对象类按方向与跳数探索关联子图 |
| `get_logic_properties_values` | 计算逻辑属性（派生字段）取值 |
| `run_cypher` | 用对象类名与关系类名写 Cypher 查询，适合聚合、排名与多跳问题 |
| `search_native_tools` / `describe_native_tool` / `execute_native_tool` | 按需网关，仅精简入口 `/mcp-compact` 提供 |

每个工具的入参、返回与适用场景见 API 文档[上下文加载 · MCP 服务 API](../../../docs/api/context-loader/mcp.yaml) 的「工具目录」一节。

**精简入口**：`https://<访问地址>/api/agent-retrieval/v1/mcp-compact` 是第二个 MCP 端点，鉴权、受管会话与工具语义与 `/mcp` 相同，面向每次模型调用都携带全部工具定义的宿主。它只公布 12 个工具：两个生命周期工具，`list_knowledge_networks`、`get_kn_detail`、`search_schema`、`search_instance`、`query_object_instance`、`run_cypher`、`query_instance_subgraph` 七个查询工具，以及三个网关工具。其余工具不出现在 `tools/list` 中，先用 `search_native_tools` 查找，再用 `execute_native_tool` 按目标工具名执行。七个查询工具的结果在数据前先给一段结果说明：条数、本次是否展示全部（`output_coverage`）、是否覆盖全部数据（`data_coverage`），能确定还有下一页时再给一行可照抄的下一次调用参数。

`run_sql`、`list_resources`、`describe_resource` 已移除，MCP 和 REST 都不再提供（`POST /kn/run_sql` 等三条路由返回 404）：它们按调用者自己的数据资源授权返回物理列，绕开知识网络的属性级规则。
要聚合用 `run_cypher`。

Agent 写查询前先调 `get_kn_detail` 并传 `detail_level=compact`：它用紧凑写法一次返回全部对象类（属性名、类型、显示名、主键）与关系类，带 `schema_complete: true` 时结构已完整，可以直接写 `run_cypher`，不必再查 Schema。Agent 的每次模型调用都会重发这份返回，写法越短越省 token。约 30000 字符放不下的网络改为返回导航壳，再按下面的方式取所选部分；每个对象类十来个属性时，大约能放下 50 个对象类、150 个关系类。

`get_kn_detail` 在对象类超过 200、或关系类超过 600 的知识网络上只返回导航壳：概念组、两类概念的数量与一条 `notice`，两个概念数组回 `null`（各 `detail_level` 都如此）。这类网络的全量 Schema 有一兆多，模型读不进去；该规模下从概念组里选出 1-3 个分组，带 `concept_groups` 和 `detail_level=compact` 再调一次 `get_kn_detail`，一次拿到所选分组的完整结构和它们的全部关系类。网络没划概念组时，导航壳用 `object_type_names` 给出全部对象类的名称，挑出需要的传 `object_types` 即可，两个参数都接受 ID 或名称。判断不出该选哪部分时，才用 `search_schema` 检索。要按页走完这类网络的全部对象类，用 `get_object_types` 不传 `ids` 列举对象类（只有 id 和 name，`response_format=json` 时另有 comment 等；默认 50 条一页，响应带 `total_count` 与 `next_offset`），挑好再把 id 传回去取完整定义。

对象类绑定的数据资源已不存在时，`get_kn_detail` 仍列出该对象类，但它带 `status: "dangling"` 与 `dangling_reason`（`kind: resource_not_found`、缺失的 `resource_id`），不含属性，顶层 `dangling_object_type_ids` 汇总这些对象类的 ID；先恢复资源或改绑数据源，再拿它查实例。`explore_subgraph` 遇到映射资源已不存在的关系类时跳过该关系类，并在 `skipped_relation_types` 里给出关系类 ID 与缺失的资源 ID，`relation_paths` 因而不含这些关系类的边；`query_instance_subgraph` 的路径明确指定了该关系类，所以会报错，错误里带关系类 ID 与资源 ID。只有“资源不存在”才这样处理，资源被拒绝访问等错误仍使调用失败。

宽对象类（数据属性超过 20 个）在 MCP 的 `search_schema` 里默认只给与问题相关的属性：按语义取至多 12 个，加上主键；省略的属性名列在 `omitted_data_properties`，原有数量在 `data_properties_total`。要补取，用 `get_object_types` 同时传 `ids` 和 `fields`（属性名列表）。传 `field_scope=all` 返回全部属性；REST 接口默认 `all`。相关属性靠概念索引里的字段记录检索；索引还没建出字段记录时照常返回全部属性。按语义判断需要默认小模型；没有时只能按字面匹配，问题里没写出的属性大多匹配不到，因此只收窄数据属性超过 100 个的对象类。20、12、100 是默认值，部署时可在 Context Loader 配置的 `concept_search_config.wide_object_type_properties`、`relevant_properties_per_object_type` 与 `wide_object_type_properties_without_vectors` 调整。

MCP 的 `search_schema` 默认用紧凑写法返回文本，与 `get_kn_detail` 的 `compact` 相同；程序要按字段读取时传 `response_format=json`，或读 `structuredContent`，两者都是完整字段。同一个问题里反复检索结构会让上下文越来越长：第 3 次起结果带提示，超过 6 次后 `search_schema` 和不传 `ids` 的列举不再返回结果，按名称或 id 读取已知的类不受限制。

除 `list_knowledge_networks`、生命周期工具与网关工具外，其余工具都需要 `kn_id`（知识网络 ID），可用 `openbkn bkn list` 获取。

受管会话先调用 `bkn_start_interaction`：没有当前 Conversation 时传
`conversation_mode=new`，不传 `conversation_id`；延续当前对话时传
`conversation_mode=continue` 和上次返回的 `conversation_id`。随后所有业务工具传入 start
返回的 `bkn_context`，回复用户前调用 `bkn_finish_interaction`。宿主提供会话映射时，以宿主映射为准。

### 使用 CLI 探测

不配置 MCP 客户端也能用 CLI 验证服务是否正常。CLI 没有「当前知识网络」这种全局配置，`kn-id` 是每条命令的位置参数：

```bash
# 查看部署的 MCP 工具目录（全局，不需要 kn-id）
openbkn context info

# 查看某个知识网络会话下实际公布的工具
openbkn context tools <kn-id>
```

---

## 💻 CLI

命令组是 `openbkn context`（早期的 `openbkn context-loader` 已改名，`config set/use/list/show/remove` 那套也一并取消——`kn-id` 现在是每条命令的位置参数）。取实例数据的几条统一用 `--args '<json>'` 传工具参数。

#### 目录与内省

```bash
# 部署级工具目录（不需要 kn-id）
openbkn context info

# 某个知识网络会话公布的工具 / 资源 / 提示词
openbkn context tools <kn-id>
openbkn context resources <kn-id>
openbkn context templates <kn-id>
openbkn context prompts <kn-id>
openbkn context prompt <kn-id> <name> --args '{"k":"v"}'
openbkn context resource <kn-id> <uri>
```

#### Schema 探索

```bash
# 语义搜索 Schema（可限定范围与返回上限）
openbkn context search-schema <kn-id> "客户订单关系"
openbkn context search-schema <kn-id> "哪些对象类描述了客户" --scope object,relation --max 10

# 渐进式取 Schema：先要骨架，再按 id 下钻
openbkn context kn-detail <kn-id> --detail-level summary
openbkn context object-types <kn-id> ot_customer ot_order
openbkn context relation-types <kn-id> rt_purchase
```

#### 实例查询

```bash
# 条件查询对象实例
openbkn context query-object-instance <kn-id> --args '{
  "ot_id": "ot_customer",
  "filters": [{"field": "status", "op": "==", "value": "active"}],
  "limit": 20
}'

# 沿关系类路径查询实例子图
openbkn context query-instance-subgraph <kn-id> --args '{
  "relation_type_paths": [{
    "object_types": [
      {"id": "ot_customer", "condition": {"operation": "and", "sub_conditions": []}, "limit": 10},
      {"id": "ot_order",    "condition": {"operation": "and", "sub_conditions": []}, "limit": 10}
    ],
    "relation_types": [{
      "relation_type_id": "rt_purchase",
      "source_object_type_id": "ot_customer",
      "target_object_type_id": "ot_order"
    }]
  }]
}'
```

#### 逻辑属性

```bash
# 计算逻辑属性取值
openbkn context get-logic-properties <kn-id> --args '{
  "ot_id": "ot_customer",
  "query": "这批客户近一年的终身价值与风险分",
  "_instance_identities": [{"...": "从 query_object_instance 返回的 _instance_identity 原样取"}],
  "properties": ["lifetime_value", "risk_score"]
}'
```

#### 调用任意工具

工具目录会随版本增长，CLI 未必为每个工具都配了子命令。`tool-call` 按名调用任意 MCP 工具，`call-method` 调任意 MCP 方法：

```bash
openbkn context tool-call <kn-id> run_cypher --args '{"query":"MATCH (o:orders) RETURN count(*) AS n"}'
openbkn context call-method <kn-id> tools/list
```

#### 端到端流程

```bash
KN=<kn-id>

# 1. 看有哪些工具可用
openbkn context tools "$KN"

# 2. Schema 探索 — 找到相关对象类
openbkn context search-schema "$KN" "客户" --scope object

# 3. 实例查询 — 取活跃客户
openbkn context query-object-instance "$KN" --args '{
  "ot_id": "ot_customer",
  "filters": [{"field": "status", "op": "==", "value": "active"}],
  "limit": 10
}'

# 4. 子图扩展 — 看该客户的购买关系
openbkn context query-instance-subgraph "$KN" --args '{
  "relation_type_paths": [{
    "object_types": [
      {"id": "ot_customer", "condition": {"operation": "and", "sub_conditions": []}, "limit": 10},
      {"id": "ot_order",    "condition": {"operation": "and", "sub_conditions": []}, "limit": 10}
    ],
    "relation_types": [{
      "relation_type_id": "rt_purchase",
      "source_object_type_id": "ot_customer",
      "target_object_type_id": "ot_order"
    }]
  }]
}'
```

---

### TypeScript SDK

> 💡 更多可运行示例见随 `@openbkn/bkn-sdk` 包发布的示例目录。

```typescript
import { createClient } from '@openbkn/bkn-sdk';

const bkn = createClient({ baseUrl: 'https://<访问地址>', token: process.env.BKN_TOKEN });

const knId = 'kn-001';

// 工具目录
console.log(await bkn.context.info());
console.log(await bkn.context.tools(knId));

// Schema 探索
const schema = await bkn.context.searchSchema(knId, '客户订单关系', { scope: ['object', 'relation'] });
const skeleton = await bkn.context.knDetail(knId, 'summary');
const ots = await bkn.context.objectTypes(knId, ['ot_customer']);

// 实例查询
const instances = await bkn.context.queryObjectInstance(knId, {
  ot_id: 'ot_customer',
  filters: [{ field: 'status', op: '==', value: 'active' }],
  limit: 20,
});

// 子图遍历
const subgraph = await bkn.context.queryInstanceSubgraph(knId, {
  relation_type_paths: [{
    object_types: [
      { id: 'ot_customer', condition: { operation: 'and', sub_conditions: [] }, limit: 10 },
      { id: 'ot_order', condition: { operation: 'and', sub_conditions: [] }, limit: 10 },
    ],
    relation_types: [{
      relation_type_id: 'rt_purchase',
      source_object_type_id: 'ot_customer',
      target_object_type_id: 'ot_order',
    }],
  }],
});

// 逻辑属性
// _instance_identities 必须原样取自上一步返回的 _instance_identity，不能自己编
const logic = await bkn.context.logicProperties(knId, {
  ot_id: 'ot_customer',
  query: '这批客户近一年的终身价值',
  _instance_identities: instances.map((r: any) => r._instance_identity),
  properties: ['lifetime_value'],
});

// 目录之外的工具：按名调用
const counted = await bkn.context.toolCall(knId, 'run_cypher', {
  query: 'MATCH (o:orders) RETURN count(*) AS n',
});
```

---

### curl

REST 面的路径是 `/api/agent-retrieval/v1/kn/<工具名>`，与 MCP 工具同名；健康检查在 `/health` 下，不带 `/api` 前缀。

> **先读这条**：自 0.1.3 起，`/kn/*` 的所有 POST 一律要求请求体带 `bkn_context`，缺失即 400。
> 这是无条件、fail-closed 的校验（`rest_public_handler.go:67` 无条件挂载中间件，
> `isLifecycleBusinessRequest` 对任意路径含 `/kn/` 的 POST 生效），所以**下面的 curl 示例
> 在按当前代码构建的部署上都会被挡下**。v0.1.2 发布版不含该中间件，示例可直接运行。
>
> `bkn_context` 只接受五个字段：`conversation_id`、`interaction_id`、`parent_operation_id`、
> `causation_event_ids`、`business_refs`。传入其它字段返回 `invalid_business_context`——
> 尤其注意 **`operation_key` 不能自己传**，它由服务端从请求关联信息推导。
> 缺 `conversation_id` 返回 `conversation_required`，缺 `interaction_id` 返回 `interaction_required`。
>
> 会话 id 的来源是 `bkn_start_interaction`，而该工具只在 MCP 通道上公开，没有对应的 REST 路由。
> 也就是说 0.1.3+ 上纯 HTTP 调用方拿不到这两个 id：请改走 MCP（`openbkn context ...` 即走此路径，
> 由服务端按连接自动归并会话）。

```bash
# 0.1.3+ 上的形态：bkn_context 由 MCP 会话提供，纯 curl 无法自行获得
# {"kn_id":"kn_abc123","query":"客户","bkn_context":{"conversation_id":"…","interaction_id":"…"}}
```

```bash
# 健康检查（无需鉴权）
curl -sk "https://<访问地址>/health/ready"
curl -sk "https://<访问地址>/health/alive"

# Schema 搜索
curl -sk -X POST "https://<访问地址>/api/agent-retrieval/v1/kn/search_schema" \
  -H "Authorization: Bearer $(openbkn auth token)" \
  -H "Content-Type: application/json" \
  -d '{"kn_id":"kn_abc123","query":"客户订单关系"}'

# 查询对象实例
curl -sk -X POST "https://<访问地址>/api/agent-retrieval/v1/kn/query_object_instance" \
  -H "Authorization: Bearer $(openbkn auth token)" \
  -H "Content-Type: application/json" \
  -d '{
    "kn_id": "kn_abc123",
    "ot_id": "ot_customer",
    "filters": [{"field":"status","op":"==","value":"active"}],
    "limit": 20
  }'

# 查询实例子图
curl -sk -X POST "https://<访问地址>/api/agent-retrieval/v1/kn/query_instance_subgraph" \
  -H "Authorization: Bearer $(openbkn auth token)" \
  -H "Content-Type: application/json" \
  -d '{
    "kn_id": "kn_abc123",
    "relation_type_paths": [{
      "object_types": [
        {"id":"ot_customer","condition":{"operation":"and","sub_conditions":[]},"limit":10},
        {"id":"ot_order","condition":{"operation":"and","sub_conditions":[]},"limit":10}
      ],
      "relation_types": [{
        "relation_type_id":"rt_purchase",
        "source_object_type_id":"ot_customer",
        "target_object_type_id":"ot_order"
      }]
    }]
  }'

# 逻辑属性（注意路径是 logic-property-resolver，不与工具同名）
curl -sk -X POST "https://<访问地址>/api/agent-retrieval/v1/kn/logic-property-resolver" \
  -H "Authorization: Bearer $(openbkn auth token)" \
  -H "Content-Type: application/json" \
  -d '{
    "kn_id": "kn_abc123",
    "ot_id": "ot_customer",
    "query": "这批客户近一年的终身价值",
    "_instance_identities": [{"...": "取自 query_object_instance 返回的 _instance_identity"}],
    "properties": ["lifetime_value"]
  }'
```

---

## 已下线命令对照

| 已下线 | 现行做法 |
| --- | --- |
| `openbkn context-loader config set/use/list/show/remove` | 取消，`kn-id` 改为每条命令的位置参数 |
| `openbkn context-loader tools` | `openbkn context tools <kn-id>`（部署级目录用 `openbkn context info`） |
| `openbkn context-loader kn-search` | `openbkn context search-schema <kn-id> <query>` |
| `openbkn context-loader kn-schema-search` | 同上，用 `--scope` 限定范围 |
| `openbkn context-loader query-object-instance '<json>'` | `openbkn context query-object-instance <kn-id> --args '<json>'` |
| `openbkn context-loader query-instance-subgraph '<json>'` | `openbkn context query-instance-subgraph <kn-id> --args '<json>'` |
| `openbkn context-loader get-logic-properties '<json>'` | `openbkn context get-logic-properties <kn-id> --args '<json>'` |
