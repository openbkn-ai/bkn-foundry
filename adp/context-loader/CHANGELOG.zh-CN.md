# 变更日志

英文版本：[CHANGELOG.md](CHANGELOG.md)

## Unreleased

- 还没有映射到数据的关系类，在 `search_schema`、`get_kn_detail` 和 `get_relation_types` 里带 `status: no_mapping`：模型可以说明两个对象类有什么关系，又不会去沿这条关系查询。`compact` 写法在行末注明 `(status: no_mapping)`。`search_schema` 里未映射的替代路径同样带这个标记，并且不带 `rule`。没有映射规则，或间接关系缺少关联资源、缺少任一端的映射，都算未映射。其余关系类的返回不变。
- 没有绑定数据源的对象类，各工具现在照常返回它的数据属性和主键；之前权限过滤会把它们全部去掉。这些属性和已绑定对象类一样按调用者权限检查，对象类带 `status: no_data`。因为没有数据可查，`get_kn_detail` 的 `detail_level=compact` 和精简的 `search_schema` 还保留说明和显示名（`compact` 超过上限时先省去说明），`notice` 说明不要去查实例，`search_instance` 会列出没有执行检索的对象类。生成的 SDK 工具包指纹不变。
  - 发布注意：先升级 bkn-backend。连接旧版 bkn-backend 时，这些对象类仍和以前一样只列出、不带属性。
- `/mcp-compact` 的业务工具及其参数改用短说明，因为这些定义随每次模型调用重发。工具列表、参数名、类型、枚举和必填项不变，`/mcp` 的完整说明也不变。短说明放在 `locales/<locale>/compact_descriptions.json`；企业版通过 `mcptool.Instructions.CompactEdits` 补充自己的部分。生成的 SDK 工具包指纹不变。
- `search_schema` 在大网络上不再因为一个词命中的概念超过一页召回而报错。召回原来只按分数排序，后端没有唯一的末位排序键就无法翻页；现在分数之后再按 id 排序。
- Agent 可以分部分读取大网络，也不再能反复检索网络结构。
  - `get_kn_detail` 新增 `concept_groups` 与 `object_types`（ID 或名称，同时传时取并集）：返回这些对象类，以及至少一端在其中的全部关系类；配合 `detail_level=compact` 时，`schema_complete: true` 表示所选部分完整。网络里没有的名称列在 `not_found`，一个都对不上时返回 400。个数与字符上限按所选部分计算。
  - 导航壳用 `object_type_names` 给出没有概念组可以带到的对象类名称，没划概念组的网络就是全部对象类；`compact` 的导航壳里概念组只给 `object_type_count`，不列 ID。`notice` 改为引导再调一次 `get_kn_detail`，判断不出该选哪部分时才用 `search_schema`。
  - MCP 上 `search_schema` 的文本改用 `compact` 的写法：对象类的属性写成一个字符串，每条关系写成一个字符串，不带 `data_source`。`response_format=json`、`schema_brief=false` 或 `include_columns=true` 时仍是原写法；`structuredContent` 与 REST 不变。
  - MCP 上不传 `ids` 的 `get_object_types` 只列出对象类的 ID 和名称，一页能放下更多；停用或失效的对象类仍带标记。`response_format=json` 与 REST 仍返回 `comment`、`tags`、`data_source`。
  - 同一个 Interaction 内，`search_schema` 与不传 `ids` 的 `get_object_types` / `get_relation_types` 合并计数：第 3 次起结果带提示，超过 6 次后拒绝并说明下一步。`run_cypher` 只从第 10 次起加提示。要求 JSON 的调用、带 `object_type_ids` 的列举、非 `main` 分支上的列举不计数。
  - 发布注意：工具 schema 有变化，会改变生成的 SDK 工具包指纹：沙箱镜像需要重新构建，并与 Context Loader 配套升级。
- 给模型看的 Cypher 语法只写一遍，放在 `run_cypher` 的说明里，字符数约为原来的四分之一。`query` 参数和 MCP 使用指南原来各重复一遍，现在改为指向该说明；编译器会报出位置和改法的写法不再逐条列出。结果为空时，说明改为只确认一次数据范围，然后作答。`run_cypher` 接受的写法不变，完整参考仍在 Cypher 手册。
  - 发布注意：工具 schema 有变化，会改变生成的 SDK 工具包指纹：沙箱镜像需要重新构建，并与 Context Loader 配套升级。
- `get_kn_detail` 新增 `detail_level=compact`：用最少的字符给出写查询所需的全部对象类（属性名、类型、显示名、主键、受限标记）与关系类，并带 `schema_complete: true` 和说明用的 `notice`。每个对象类的属性写成一个字符串，每条关系写成一个字符串（`订单-[包含]->明细`，名称按 Cypher 写法给出）。一张 31 个对象类、91 个关系类的网约 1.7 万字符；它的 summary 超过 30000 上限，去掉全部属性后仍有约 2.6 万字符。放不下的网络返回导航壳。MCP 使用指南改为从 `compact` 开始，`search_schema`、`get_object_types`、`get_relation_types`、`run_cypher` 的说明开头写明什么时候不要再调用：Agent 每次模型调用都会重发已取得的 Schema，反复查 Schema 占了一个问题的大部分 token。默认级别仍是 `summary`，返回不变。
  - 发布注意：工具 schema 有变化，会改变生成的 SDK 工具包指纹：沙箱镜像需要重新构建，并与 Context Loader 配套升级。
- `search_instance` / `kn_search` 的写法查询返回 503 时，只记该写法失败，不再让整个请求报错；401、403 仍然报错，问题本身的查询返回 503 也照旧报错。`expansion` 新增 `failed_spellings`，列出有查询失败的写法。(#3011)
  - 发布注意：`search_instance` 的输出 schema 又有变化，会改变生成的 SDK 工具包指纹：沙箱镜像需要重新构建，并与 Context Loader 配套升级。
- `search_instance` 与 `kn_search` 支持按问题中术语的其他写法扩展检索。同义组由已注册的写法来源提供；每个写法、每个可搜的对象类多发一条 `match_phrase` 查询（过滤条件被拒时退回 `match`），结果与问题本身的结果融合，问题本身的结果至少占每类名额的一半。响应新增 `expansion`，靠写法找到的节点带 `matched_spellings`。社区版不注册来源，发出的查询不变。新增配置 `instance_search_config.spelling_lookup_timeout_ms`（默认 1000）与 `spelling_query_budget_ms`（默认 3000），Helm values 里同名。(#3011)
  - 发布注意：`search_instance` 的输出 schema 有变化，会改变生成的 SDK 工具包指纹：沙箱镜像需要重新构建，并与 Context Loader 配套升级。
- `search_instance` 与精简模式的 `search_schema` 在精简模式下保留对象类的 `bkn_source_text` 标签，其他标签仍不返回。调用 `search_instance` 的一方无需再查一次 schema，就能知道哪些结果是可引用的原文块 (#3543)。工具名称与 schema 不变。
- `run_cypher` 的结果在数值列有部分行为空（null），或所有行都是 0 时带 `notes`，每个这样的列一条，如 `rejected is null in 1 of 5 rows: nothing was recorded there, which is not 0`。问「哪些物料不合格数量最多」时，Agent 曾把为空的合格数量当成 0 个不合格；结果全是 0 时又换着写法反复查同一个数。`run_cypher` 的说明改为：UNION 后面几段的列按位置沿用第一段的列名，可以不写 `AS`；需要 bkn-backend 已支持该写法。
  - 发布注意：`run_cypher` 的输出 schema 新增 `notes`，会改变生成的 SDK 工具包指纹：沙箱镜像需要重新构建，并与 Context Loader 配套升级。
- `run_cypher` 的说明不再把编译器已支持的日期函数、`coalesce()`、`round()` 等列为不支持；各处说明也不再建议复杂查询先用 `explain` 校验再执行：会被拒的查询执行时返回的报错和改写提示与 explain 相同，多一次调用只多一个来回。工具名称、schema 与行为不变。
- `search_schema` 新增 `field_scope`（`relevant` 或 `all`）。取 `relevant`（MCP 默认）时，数据属性超过 20 个的对象类只保留与问题语义最相关的属性（至多 12 个）和主键；省略的属性名列在 `omitted_data_properties`，原有数量在 `data_properties_total`，`sample_data` 与 `effective_permissions` 也只保留留下的属性。REST 默认 `all`，行为不变。启用默认小模型时总是取最接近的属性，问题与对象类关系不大时也一样；字段记录缺失、检索出错或超时、或者一个属性都没检索到时，照常返回全部属性。没有默认小模型时只能按字面匹配，只收窄数据属性超过 100 个的对象类。`get_object_types` 新增 `fields`，与 `ids` 一起传时只返回指定的数据属性与逻辑属性，对象类没有或当前账号看不到的属性名列在 `missing_fields`。这些上限是部署配置 `concept_search_config.wide_object_type_properties`（默认 20）、`relevant_properties_per_object_type`（默认 12）与 `wide_object_type_properties_without_vectors`（默认 100），Helm values 里同名。需要 bkn-backend 已支持数据属性概念索引与属性检索。(#147)
  - 发布注意：沙箱镜像需要重新构建，并与 Context Loader 配套升级（工具 schema 变化会改变 SDK 工具包指纹）。升级前已建索引的网络由概念同步任务补写字段记录；版本化网络需要重建索引。
- `/mcp-compact` 上七个直接查询工具的结果在数据前多一段固定的结果说明：工具、知识网络、条数、`output_coverage` 与 `data_coverage`；服务端能确定还有下一页时（`query_object_instance` 有 cursor 或已知总数、`list_knowledge_networks` 已知总数）再给一行可照抄的下一次调用参数。同样的内容放在 `_meta["openbkn.ai/result_control"]`。`/mcp` 不变。(#1780)
- `run_cypher` 的说明补充：不写关系类的关系可用来数一个节点在所有关系类上的邻居（度数），如 `OPTIONAL MATCH (t)-[]-(y) RETURN t.id AS id, count(y) AS degree`；需要 bkn-backend 已支持该写法。(#1793)
- 出向 HTTPS 是否校验证书改为可配置：`OUTBOUND_TLS_INSECURE_SKIP_VERIFY`（Helm `outboundTLS.insecureSkipVerify`，默认 `true`，行为不变），以及可选 CA 证书 `OUTBOUND_TLS_CA_FILE`（Helm `outboundTLS.caSecretName` / `caSecretKey`）。(#1936)
- 社区版 Context Loader 不再提供执行工厂与动力模型相关的工具和路由（行动、指标、函数、Skill 与 PTC 工具及其 `/kn/*` REST 路由）；自 0.2.2 起这些能力归专业版。受限的 `sandbox_port` 监听端口（默认 30780）与 Chart 的 `service.sandboxPort` 配置项一并移除，社区版只监听公共端口。查询类工具、`run_cypher` 与 `get_logic_properties_values` 不变。
- Context Loader 新增可选的额外监听扩展点（`extension/listener`）与 Chart 配置项 `service.extraPorts`（默认为空）。二进制注册了监听器、部署又为其配置端口（`extra_listeners.<name>.port`）时，才会开启一个隔离的第二端口，且只提供该监听器注册的路由；社区版不注册监听器，也不开第二端口。

- Context Loader 迁移到 JSON v2 后，PTC 工具包指纹发生变化。发布时需用重新生成的 SDK 构建沙箱镜像，并与 Context Loader 配套升级，确保 `run_code` 能启动。

- `execute_skill` 改为传 `entry_point`（技能包内的 `.py` 文件，如 `scripts/main.py`）和 `arguments`（脚本的命令行参数，一个元素一个参数），由 execution-factory 用 Python 执行。`entry_shell` 已弃用：`python <脚本> [参数]` 的写法仍被接受并自动转换，其他写法（如 `bash run.sh`）原样转发，由 execution-factory 拒绝并说明原因；`entry_shell` 自带参数，不能与 `entry_point` 或 `arguments` 同传。`get_skill_content` 透传 execution-factory 返回的 `runtime`（`runtime`、`executable`、`entry_points`、`reason`）；Skill 不可执行（如包内只有 Shell/Bash 脚本）时，`message` 写明原因，agent 只阅读它，不再尝试执行。需要 execution-factory 已升级到 Python-only 的 Skill 契约（#3209）。(#3213)
  - 发布注意：沙箱镜像需要重新构建，并与 Context Loader 配套升级（工具元数据变化会改变 SDK 工具包指纹）。

- 统一 MCP 工具分类的中英文名称；HTTP 扩展透传可选的工具标题、分组名称及排序，完整与精简 MCP 接口均可正确展示。工具调用名称、参数及执行行为保持不变。
  - 发布注意：沙箱镜像需要重新构建，并与 Context Loader 配套升级。工具分类元数据参与 SDK 工具包指纹计算；`run_code` 会拒绝旧沙箱镜像并返回 `sandbox toolkit version mismatch`。

- `list_knowledge_networks` 恢复返回各知识网络的 `description`。bkn-backend 的字段名是 `comment`，读取列表时被丢弃，所有网络的说明都是空的。

- `get_kn_detail` 的返回限制在约 30000 字符以内，按调用方实际读到的格式计数；MCP 返回时，文本和同时附带的 `structuredContent` JSON 都不超过这个上限。summary 或 full 超过时逐级收窄并附 `notice`：先把对象类的属性列表换成 `data_property_count` / `logic_property_count`，仍超过则只返回导航壳。新增 `detail_level=brief`，只返回网络名称、说明、概念组与各类概念数量；MCP 使用说明改为以它开局。默认级别仍是 `summary`，返回未超限的网络输出不变。

- `get_relation_types` 不传 `ids` 时列举关系类索引：按名称排序分页返回（默认 50 条，上限 200），带 `total_count` 与 `next_offset`，条目不含 `mapping_rules`，`comment` 只保留前 120 个字符；单页超过约 3 万字符时提前截断，从 `next_offset` 续页。传 `object_type_ids` 时只列起点或终点是这些对象类之一的关系类。两种模式都支持 `branch`。在 main 上按 `ids` 调用的行为不变。

- `get_object_types` 不传 `ids` 列举时与 `get_relation_types` 一样限定单页大小：索引条目的 `comment` 只保留前 120 个字符（被截断时以「…」结尾）；单页超过约 3 万字符时提前截断，`next_offset` 指向被截掉的第一条，`notice` 说明原因。按 `ids` 取定义仍返回完整 `comment`，行为不变。

- `search_schema` 带出属性所引用值类型的单位。引用了值类型的属性不能自己声明单位，完整模式下 `unit` 现在取自值类型（枚举与非枚举都适用），与直接声明单位的属性一致；精简模式及没有单位的值类型输出不变。值类型每次请求至多读一次，读取失败时保留 `value_type`、不补单位。

- 增加可选 HTTP MCP 扩展，按同源路径转发认证、核验许可，并在完整及精简入口直接发布控制工具。支持接入 EE Eval 参评工具，不内嵌 Eval 业务逻辑；默认工具目录不变。 (#2570)

- `search_schema` 展开枚举并输出别名（BKN 规范 3.0 阶段 2）。引用枚举值类型的属性带 `value_type` 与枚举项 `enum: [{value, display, deprecated}]`，停用项保留；超过展开上限（`concept_search_config.enum_expand_limit`，默认 50）的枚举以及精简模式下的所有枚举只给 `enum_count`，新参数 `enum_query` 按显示名或编码检索枚举项，命中超过上限时另给命中总数 `enum_match_count`。读取值类型受 `schema_read_timeout_ms` 限制。对象类、关系类、行动类在两种模式下都输出 `aliases`，数据属性的别名只在完整模式输出。`get_kn_detail`、`get_object_types`、`get_relation_types` 不输出别名。无值类型、无别名的网络输出与之前相同。 (#2282)

- `search_schema` 输出 BKN 规范 3.0 的关系声明：`reverse_name`、`cardinality`、`required`、`characteristics`、`verification`、`importance`（primary 时不输出）与关系属性。主关系在 `fallback` 下带上替代路径及替代规则，替代路径不再单独出现：只召回到替代路径时补出它的主关系。对象类、关系类、行动类非 active 时带 `lifecycle`，按 ID 查到已弃用的定义（`get_object_types`、`get_relation_types`、指定 ID 的对象类）时可从中看到替代定义。无这些声明的网络输出与之前相同。 (#2285)

- 在既有生命周期预算内为确认恢复保留时间，使用原幂等键重放 start，并冻结终态载荷与附件引用；不重复执行业务工具。 (#2539)

### 功能与改进

- `search_schema` 在数据属性上输出 BKN 规范 3.0 阶段 1 的属性声明：完整模式输出 `semantic`、`required`、`unit`、`crs`、`timezone`，精简模式只输出 `semantic`；未声明的字段不输出，无声明网络的输出与之前相同。`get_kn_detail` 和 `get_object_types` 不输出这些字段。 (#2260)

- 复用既有 Evidence 捕获开关，记录平台函数的实际执行身份与既有结构化结果，无需用户或样例额外声明证据，交给 Core 组装正式 Claim；发布前未生成快照不影响原回执完整性；一旦声明快照事件，其投递或确认失败仍可能使证据变为 partial。运行期捕获失败记录脱敏诊断；受管 finish 仍拒绝调用方提交 claims。 (#1332)

- Interaction finish 使用独立、有界的终态提交／重放预算（默认 5 秒），有限重试保留完全相同的请求和幂等键。未确认提交返回 MCP 工具错误并指引 `retry_same_finish`；只有匹配的 Core 终态 ACK 才确认成功，不重新执行业务。 (#2340)

- Kafka 证据发布保留规范业务引用、操作关联与因果事件 ID；工具 attempt 收尾遇到临时基础设施错误时在现有有界预算内恢复，不重新执行业务工具。 (#2425)

- artifact 上传遇到明确的采集认证配置缺失时不再重复重试；区分 artifact 端点故障与生命周期 Core 故障，保留已提交的 start ID、采集权限拒绝和现有 Trace I/O 预算。 (#1691)

- 可选地将答案可靠交给 Core managed finish，保留原 Trace 时间预算，避免同步等待答案 artifact 上传；业务完成与证据待补齐分别返回。默认旧路径不变，须在全部 Core worker 升级后启用。 (#1691)

- `run_cypher`、`search_instance` 和 `get_logic_properties_values` 返回可操作的权限申请引导
  - 在 BKN Backend 与 Context Loader 之间保留明确的行过滤和属性脱敏影响信息
  - 在结构化工具输出和用户可见消息中同时提供本地化的 Studio 申请链接，便于 MCP 宿主稳定展示

### 移除

- 移除 `POST /kn/semantic-search`（公有路径与 `in/v1` 内部路径），请改用 `POST /kn/search_schema`
  - 该接口相对 `search_schema` 的全部差异字段——`query_understanding`、`hits_total`、`intent_score` / `match_score` / `rerank_score` 与每个概念的 `samples`——都会在回包前被 handler 清空，因此 `return_query_understanding: true` 从来没有产生过可见效果，实际响应是 `search_schema` 的真子集
  - `agent_intent_planning` 与 `agent_intent_retrieval` 两个 mode 仍会为意图分析真实调用一次大模型，结果随后被丢弃
  - 一并删除 `knretrieval`、`knrerank` 两个包，`SemanticSearch*` / `QueryUnderstanding` / `ConceptResult` / `KnowledgeRerank*` 等类型，以及 `api_public/kn.yaml`、`api_private/kn_schema_search.yaml` 两份文档
  - 一并删除已无人读取的 `rerank_llm` 配置块（服务配置、Helm values 与渲染出的 ConfigMap）。存量对该键的覆盖会被忽略，不会导致部署失败
- 从 `kn_search` 请求契约中移除 `search_scope.include_object_types` / `include_relation_types` / `include_action_types`
  - `kn_search` 从不按概念类型过滤响应，这三个开关被接收后直接丢弃。`search_scope.concept_groups` 不受影响，`search_schema` 自己那套可用的范围开关也不受影响
- 从请求契约中移除 `retrieval_config.semantic_instance_retrieval.max_keywords` 与 `pre_filter_per_type_limit`，这两个字段从未被任何代码读取

## 0.8.0

### 功能与改进

- 为 `search_schema` 增加按概念分组限定 Schema 探索范围的能力
  - 支持通过 `search_scope.concept_groups` 将对象类、关系类和动作类 Schema 探索限定在指定 BKN 概念分组内
  - 未传概念分组时，现有 `search_schema` 行为保持不变
  - 分组范围内返回关系类和动作类时，会一并补齐其引用的对象类，让调用方拿到完整 Schema 上下文
  - 说明：指标类 Schema 请求会携带同一组概念分组范围，但是否真正按组过滤取决于 BKN metrics 侧支持
- 将 ContextLoader 标准工具集内置到服务启动流程
  - ContextLoader 启动时自动同步内置工具集到执行工厂
  - 工具集契约描述统一为 `ContextLoader 标准内置工具集；契约版本: 0.8.0`

### 兼容性

- 兼容 HTTP 路径和 legacy HTTP 路径保持不变；需要概念分组能力的新接入方应使用 `search_schema`

### 文档

- 更新 API、MCP schema、toolset 和发布文档，说明按概念分组限定 Schema 探索范围的使用方式
- 补充 ContextLoader 内置工具集交付方式和契约版本描述规则

## 0.7.0

### 功能与改进

- 新增 `search_schema`，作为 MCP 和 HTTP 调用方的标准 Schema 探索入口
  - 通过一个接口支持对象类、关系类、动作类和指标类 Schema 探索
  - HTTP `search_schema` API 使用请求体中的 `kn_id`
- MCP Schema 探索能力统一收敛到 `search_schema`，减少 Agent 选择工具时的歧义

### 兼容性

- `kn_search` 继续作为兼容 HTTP 路径保留，`semantic-search` 继续作为 legacy HTTP 路径保留

### 文档

- 更新 release overview 和工具使用文档，说明 `search_schema` 入口统一与 metric schema 召回契约
