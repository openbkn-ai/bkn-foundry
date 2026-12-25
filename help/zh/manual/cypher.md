# 🔎 Cypher 查询

## 📖 概述

BKN 支持用只读的 **openCypher** 查询知识网络里的实例数据。查询按**模型**来写：标签写对象类，关系写关系类，属性写逻辑属性名。服务端把查询编译成一条 SQL，经 VEGA 在数据源上执行，调用方不需要知道物理表名和列名。

支持的是 openCypher 9（M19）的一个**只读子集**。子集只做收窄，不加非标准语法：凡是能执行的查询，写法和含义都与标准一致。超出子集的写法会被明确拒绝，报错会指出是哪个语法、在第几行第几列，并给出改写建议，不会近似执行。

本页的示例使用两个示例知识网络：

| 知识网络 | 对象类（标签） | 关系类 |
| --- | --- | --- |
| 世界杯 `worldcup_vega_catalog_bkn` | `goals` 进球、`teams` 球队、`matches` 比赛、`players` 球员 | `rel_goals_team`、`rel_goals_match`、`rel_goals_player`，都从 `goals` 指向另一端 |
| 供应链 `supply_ontology_hand` | `产品`、`产品BOM`、`物料`、`库存` 等 | `产品关联产品bom`、`产品bom关联物料`、`物料关联库存` 等 |

**相关模块：** [BKN 引擎](bkn.md)、[Context Loader](context-loader.md)、[VEGA 引擎](vega.md)。

---

## 🚀 怎么调用

三种入口执行的是同一个编译器，结果相同。

### REST

```bash
curl -X POST "https://<访问地址>/api/bkn-backend/v1/knowledge-networks/<kn_id>/cypher-queries" \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"query": "MATCH (t:teams) WHERE t.team_name = $name RETURN t.team_id AS id", "parameters": {"name": "Brazil"}}'
```

### MCP / 智能体

调用 Context Loader 的 `run_cypher` 工具，参数是 `kn_id`、`query`，可选 `parameters`、`object_properties` 和 `explain`。

### CLI

```bash
openbkn context tool-call <kn_id> run_cypher --args '{"query":"MATCH (g:goals) RETURN count(*) AS n"}'
```

请求体字段：

| 字段 | 说明 |
| --- | --- |
| `query` | Cypher 文本，最长 8192 字符 |
| `parameters` | `$name` 的取值。参数只能是值，不能是标签、关系或属性名；null 只能用于 `$name IS NULL` 判空（见下文「可选条件」）。参数名区分大小写，也可以是关键字，如 `$end`、`$limit` |
| `object_properties` | 返回节点时，每个节点额外带回哪些属性，例如 `{"t": ["team_name"]}`。键是节点变量（`(t:team)` 里的 `t`），也可以是节点返回时的别名（`RETURN t AS team` 时写 `team`）；必须是查询里返回的节点，属性总数最多 128 个，授权规则与查询中其他属性相同 |
| `explain` | 为 `true` 时只返回执行计划、不读数据，见下文「先用 explain 校验」 |

分支用查询参数 `branch` 指定，默认 `main`。

响应里，`columns` 按 RETURN 的顺序列出列名，`entries` 是每一行（按列名取值）。返回节点或关系时，还会带上 `value_types` 和 `execution`（见下文「返回节点与关系」）。

### 先用 explain 校验

请求里带 `"explain": true` 时，查询照常解析、授权和编译，但不执行，也不读数据，响应里 `entries` 为空，改为返回 `plan`：

```json
{"query": "MATCH (g:goals)-[:rel_goals_team]->(t:teams) WITH t, count(*) AS n WHERE n > 200 RETURN t.team_name AS team, n", "explain": true}
```

- 会被拒的写法，返回的错误码和改写提示与执行时完全相同；能通过 explain 的查询，执行时也不会因为写法被拒。
- `plan` 里有：`shape`（查询形状：match、aggregate、totals、semi_join、list_comparison、carried、union）、`objects` 和 `relations`（每个变量对应的对象类、走的关系类）、`conditions`（每个条件的运算符、读的属性，以及作用在行、分组还是前一段上）、`grouping`、`columns`（每一列的名字、怎么算出来、值类型）、`ordering`、`limit`（生效的行数上限）、`reads`（会读的属性）、`row_filtered`（行范围被访问策略收窄的对象类）和 `warnings`。
- `warnings` 会提醒：模式里有既没有关系、共享节点，也没有 `a.code = b.code` 这类相等条件连起来的部分（结果是两两组合）、没写 LIMIT 时最多返回 1000 行、行范围被收窄、`collect` 的证据达到 10000 行会被拒。每条提醒在 `warning_codes` 里有对应的编号（`disconnected_parts`、`default_limit`、`row_filtered`、`collect_cap`），顺序相同，方便按编号显示成自己的语言。
- explain 不读数据，也看不出对象类绑定的是什么数据源：绑定数据集或索引的对象类上，「数据集和索引上的对象类」一节里不支持的写法 explain 照样通过，执行时才被拒。
- 不返回 SQL，条件里写的值也不重复列出。权限与执行时相同：读不到的对象类和属性，explain 里同样看不到。
- 适合先检查带 WITH、多段 MATCH 或多跳的复杂查询，确认分组、过滤和连接都符合预期，再去执行。

---

## 🧭 名字怎么写

- **标签**写对象类的 id 或名称，**关系类型**写关系类的 id 或名称，两者都从 `search_schema`、`get_object_types`、`get_relation_types` 的返回里取。
- 对象类名称在网络里不会重复，关系类则可以同名，比如「销售订单 → 客户」和「发票 → 客户」都叫「客户」。按名称写时取连接这两端对象类、且符合箭头方向的那一个；同名又都连得上时报歧义，改用关系类 id。所以 `(o:销售订单)-[:客户]->(c:客户)` 和 `(i:发票)-[:客户]->(c:客户)` 各走各的关系类；两端相同的两个同名关系类，或无向的 `-[:R]-` 正反两个方向各有一个同名关系类，会报歧义，后一种也可以写明箭头方向。一个都连不上时，报错会列出这个名称下的所有关系类和它们的两端。
- **属性**写逻辑属性名。显示名、物理列名都不认。逻辑属性本身就是存在对象类上的一条只读 Cypher 语句（见下文），不能在别的查询里当属性引用，要用 `get_logic_properties_values` 单独读取。
- 名字里有空格或特殊字符时，用反引号括起来：`` (p:`产品BOM`) ``。

---

## 🧩 MATCH：描述要找的形状

```cypher
MATCH (g:goals)-[:rel_goals_team]->(t:teams)
WHERE t.team_name = 'Brazil'
RETURN count(*) AS goals
```

- 一条路径可以有多跳；关系可以写成 `-[:R]->`、`<-[:R]-`，或无向的 `-[:R]-`。每条关系必须写明关系类，每个节点第一次出现时必须写明且只写一个对象类。
- **一条关系可以写多个关系类**，用 `|` 写多个，如 `-[:rel_matches_home_team|rel_matches_away_team]->`，匹配其中任一：按每个关系类各查一遍，再把各自匹配到的行合在一起，两端同时有两种关系算两行；分组、聚合、DISTINCT、ORDER BY、SKIP、LIMIT 都作用在合起来的整体上。关系变量（如 `r`）返回的是这一行实际匹配上的那种关系。列出的关系类里，连不上这两端（或方向不符）的不参与匹配，一个都连不上才报错；同一个关系类写两遍只算一次。一条查询里各关系的关系类组合最多 20 种（OPTIONAL MATCH 里的这种关系还要多算一种「都没匹配上」）。

```cypher
MATCH (m:matches)-[:rel_matches_home_team|rel_matches_away_team]->(t:teams {team_code: 'PRT'})
RETURN m.tournament_id AS cup, count(m) AS played
ORDER BY cup DESC LIMIT 3
```

- 例外：不写关系类的 `-[]-`（不能带变量）只能用来数邻居（度数），如 `OPTIONAL MATCH (t)-[]-(y) RETURN t.id AS id, count(y) AS degree`：按能连到 t 的每个关系类各查一次再把计数相加；邻居可不写标签，只能出现在 `count(y)` 或 `count(y.属性)` 里（MATCH 下还可用 `count(*)`），不能被返回、过滤或用 DISTINCT 计数；排序只能按返回的列，不能与 WITH、UNION 同用，最多读 20 个关系类。
- 节点可以带内联属性 `(t:teams {team_name: 'Brazil'})`，等价于 WHERE 里的相等条件。
- **同名变量指同一个节点**。可以用逗号写多条路径，也可以写多个 MATCH，它们描述的是同一个形状；两条路径共享一个变量就是在这个节点处相交，不共享变量则两两组合。只要有两部分既没连起来、又都没有任何条件限制（结果是两张表所有行的两两组合），查询就会被拒（`Unsupported`）；用关系类或 `a.code = b.code` 这类相等条件连起来，或者给其中一边加条件，比如 `(c:Customer {code: 'A'})`。
- **比较两组对象**（例如两个产品共用哪些物料）不需要 WITH，让两条路径共享节点即可：

```cypher
MATCH (p1:产品 {material_number: 'P61-000351'})-[:产品关联产品bom]->(:产品BOM)-[:产品bom关联物料]->(m:物料)
      <-[:产品bom关联物料]-(:产品BOM)<-[:产品关联产品bom]-(p2:产品 {material_number: 'U00-000151'})
RETURN DISTINCT m.material_code AS code
```

- **关系唯一性**：按 openCypher 的规定，同一个 MATCH 里，同一关系类的两跳不会走同一条关系，编译器会自动加上这个条件。这要求两端对象类有主键；有一跳是无向的时无法表达这个条件，查询会被拒绝。写在不同 MATCH 里的两跳不受这个限制。
- 一条查询最多 8 条关系、9 个节点。

### OPTIONAL MATCH

```cypher
MATCH (t:teams)
OPTIONAL MATCH (t)<-[:rel_goals_team]-(g:goals)
RETURN t.team_name AS team, count(g.goal_id) AS goals
ORDER BY goals, team LIMIT 5
```

匹配不到时这一行保留，可选侧的列为 null，所以 `count(可选侧的属性)` 会得到 0。限制：

- OPTIONAL MATCH 不能是查询的第一个读取子句，前面必须有 MATCH；
- 一个 OPTIONAL MATCH 只写一条关系，只引入一个新节点，挂在前面已经找到的节点上；
- 它引入的节点，不能再被后面的 MATCH 或查询的 WHERE 要求，否则保留下来的行又会被删掉。

它的 WHERE 决定匹配到什么，不决定哪些行留下。条件也可以写前面已经找到的节点，例如 `OPTIONAL MATCH (t)<-[:rel_goals_team]-(g:goals) WHERE t.region_name = 'Europe'`：不满足条件的 `t` 仍然保留，只是 `g` 为 null。要去掉这些行，把条件写在前面 MATCH 的 WHERE 里。

关系写多个关系类时（`OPTIONAL MATCH (t)<-[:rel_matches_home_team|rel_matches_away_team]-(m:matches)`），只要有一个关系类匹配上，就不会多出空值行；一个都没匹配上，才保留一行、可选侧为 null。这时新节点的对象类要有主键。

---

## 🔍 WHERE：条件

| 写法 | 示例 |
| --- | --- |
| 比较 `=` `<>` `<` `>` `<=` `>=` | `g.minute_regulation >= 90` |
| 两个属性比较 | `g.team_id <> g.player_team_id`（乌龙球） |
| 列表 | `t.team_name IN ['Brazil', 'Germany']`，或 `IN $names` |
| 空值 | `g.match_period IS NULL`、`IS NOT NULL` |
| 可选条件 | `($team IS NULL OR t.team_name = $team)` |
| 字符串 | `STARTS WITH`、`ENDS WITH`、`CONTAINS`；不区分大小写写 `toLower(t.team_name) CONTAINS 'bra'` |
| 组合 | `AND`、`OR`、`NOT`，可以加括号 |
| 日期 | `o.placed_at >= date('2026-08-13')`（属性为日期或时间类型时） |
| 算术 | `o.amount * o.rate > $floor` |
| 日期运算 | `o.delivered_at > o.placed_at + duration({days: 30})` |
| 日期的年、月、日 | `o.placed_at.year = 2026 AND o.placed_at.month <= 6` |

说明：

- **不等于写 `<>`**，这是 openCypher 的写法；`!=` 也接受，按 `<>` 处理。
- **`IN $list`**：整个列表作为一个参数传入，必须是同一类型的标量数组，最多 500 个元素。空数组不匹配任何行，与直接写 `IN []` 相同。
- **可选条件**：`($team IS NULL OR t.team_name = $team)` 在 `$team` 有值时按它过滤，传 null 或不传时这个条件不生效，适合保存成函数、让调用方决定是否过滤。判空在执行前按传入的值算好，数据源收到的只是 `t.team_name = 'Brazil'`，或者没有这个条件，不会因为 OR 用不上索引。`$x IS NOT NULL AND …` 在 `$x` 为 null 时不匹配任何行。可以写在 MATCH、OPTIONAL MATCH 和 WITH 的 WHERE 里（如 `WITH t, count(*) AS n WHERE ($min IS NULL OR n >= $min)`），多个可选条件用 AND 连接。不传的参数只在判空时算作 null，在别处用到仍然报未提供；不能只写 `WHERE $x IS NULL`，也不能写在 RETURN 或 CASE 里。
- **字符串匹配**是字面子串匹配，`%` 和 `_` 不是通配符；只能用在字符串属性上；大小写是否敏感取决于数据源的排序规则；属性为 null 时不匹配。`LIKE` 不是 openCypher 语法，会提示改用这三种写法。
- **日期**：在日期比较中，`date(...)`、`datetime(...)`、`localdatetime(...)` 接受一个日期值，可以是字面量或参数。日期属性也可直接与值比较，例如 `o.placed_at >= $since`。输入可为 `2026-08-13`、`2026-08-13T09:30:00`、整数 Unix 毫秒时间戳及带 RFC 3339 时区偏移的日期时间（如 `2026-08-13T09:30:00+08:00`）。BKN 按服务时区规范化日期输入（默认 UTC）。带偏移时间和毫秒时间戳先换算到该时区，无偏移值直接按该时区解释，仅日期的值取当天零点。夏令时切换遵循 Go 标准库的解析结果。日期值可在小数点后写 1 至 9 位小数秒，日期和时间之间也可用空格分隔，允许首尾空白；紧凑日期字符串 `20260813` 和字符串字面量 `'now'` 会被拒绝。SQL 下推后的比较及精度遵循源库规则。模型中的字符串属性仍按字符串比较。
- **日期运算**：`date + duration({days: 30})`、`date - duration({weeks: 1, hours: 12})`（单位 weeks、days、hours、minutes、seconds，数量是整数常量或数值参数）和 `duration.inDays(a, b).days`（整数，b 较晚时为正，不足一天的部分舍去，可用在任何能写数字的地方，包括 avg(...)）；`date()`、`datetime()` 不带参数时取查询开始的时刻，按平台时区；月和年会被拒绝：请换算成天。
  - 日期指日期、日期时间、时间戳属性，`date('...')` 常量，`date($p)`，`date()` 或另一个移动结果；日期为 null 时结果为 null。移动的结果与日期操作数同类，日期加小时、分钟或秒得到日期时间。运算里的日期常量不能带小数秒。
  - 可用在 RETURN、ORDER BY 和比较的两侧（`o.delivered_at > o.placed_at + duration({days: 30})`）；`duration.inDays(a, b).days` 还可以放进聚合，如 `avg(duration.inDays(o.placed_at, o.delivered_at).days)`。走内存执行时在读数据之后计算，读取上限不变；超过上限时与以前一样改走 SQL。
  - 移动后的日期可以取 `min`、`max`、`count`，也可以在 WITH 里命名再比较；不能放进 CASE、`coalesce`、`toString`，也不能取它的年、月、日，请让它单独成为一列。结果超出公元 1 至 9999 年时为 null。
  - `date()`、`datetime()` 不带参数时是平台时区的墙上时间（`TZ` 设置，未设置时为 UTC），一次查询只取一次。`localdatetime()` 不带参数会被拒绝，请写 `datetime()`。
  - 被拒绝并给出提示的写法：日期加裸数字（写 `o.placed_at + duration({days: 30})`）、`duration({months: 1})` 与年（请换算成天）、带小数的数量（写 `{days: 1, hours: 12}`）、`duration.inDays` 的参数不是日期、不带 `.days` 就返回 `duration(...)` 或 `duration.inDays(...)`（duration 只用于日期运算）。
- **年、月、日**：日期属性后面写 `.year`、`.month`、`.day` 得到整数，可用在任何能写数字的地方，也能用来分组，例如 `RETURN o.placed_at.year AS y, o.placed_at.month AS m, count(*) AS n ORDER BY y, m`。`max(o.placed_at).year`、`date().year - 1`、`date($p).year` 和 WITH 里命名的日期也可以这样写。日期为 null 时结果为 null，判空请写日期本身（`o.placed_at IS NULL`）。`IN` 的列表要逐个写出值（`IN [2025, 2026]` 或 `IN [$a, $b]`），不能用 `IN $list`。没有 `year()`、`month()` 这类函数，也没有季度、周、小时等其他部分。
- 模型里一个是字符串、一个是数字的两个属性不能互相比较。
- 不支持 `XOR`。

---

## 📤 RETURN：返回什么

```cypher
MATCH (g:goals)-[:rel_goals_team]->(t:teams)
RETURN t.team_name AS team, count(*) AS goals, sum(g.minute_regulation) AS minutes
ORDER BY goals DESC LIMIT 10
```

- **属性**，可以用 `AS` 起别名；不起别名时，列名就是写下的原文，如 `t.team_name`。
- **`DISTINCT`** 去重。
- **聚合**：`count`、`sum`、`avg`、`min`、`max`，以及各自的 `DISTINCT` 形式和 `count(*)`。`count(n)` 统计找到节点 n 的行数；`count(DISTINCT n)` 按主键统计不同对象的个数，主键有多个属性时按它们的组合区分，对象类没有主键时不能用。`count(r)` 统计关系 r 的条数：MATCH 里每行都有一条，等同 `count(*)`；OPTIONAL MATCH 里没找到关系的行不计（这时它引入的节点所属对象类须有主键）。`count(DISTINCT r)` 按两端对象的主键组合去重，同一对对象只算一条（关系写了多个关系类时按关系类分开算），两端对象类都须有主键。
- **没有 GROUP BY**：只要返回了聚合，就按 RETURN 里其余各列分组。写 GROUP BY 会报语法错误。
- **算术** `+ - * / %`，可以加括号，如 `count(*) * 2`、`sum(o.price * o.qty)`、`count(o.x) * 1.0 / count(*)`。
  - 两个整数相除会被拒绝：Cypher 会丢掉余数，而各个 SQL 库的做法不一致。要小数结果，把一边乘 `1.0`。
  - `%` 只能用于整数；不支持乘方 `^`。
  - 一个列既有聚合、又在聚合之外直接读属性时（如 `o.x - avg(o.x)`），这个属性必须同时作为单独一列返回；属性属于 WITH 整个传下来的节点时除外：`WITH o, count(i) AS n` 之后，`o.amount - n` 对每个订单只有一个值。
- **条件作为返回值**：`g.penalty = '1' AS is_penalty`，值为 true、false，或在无法判断时为 null；可以作为分组列。要按条件排序，先给它起别名，再按别名排序。

### CASE 与 coalesce

```cypher
MATCH (g:goals)
RETURN CASE g.own_goal WHEN '1' THEN 'own' ELSE 'normal' END AS kind,
       count(*) AS n,
       sum(CASE WHEN g.penalty = '1' THEN 1 ELSE 0 END) AS penalties
```

- 两种形式都支持：`CASE WHEN <条件> THEN … ELSE … END`，以及 `CASE x WHEN v THEN … END`。没有 ELSE 且没有命中时结果为 null，所以 `count(CASE WHEN … THEN 1 END)` 就是条件计数。
- `coalesce(a, b, …)` 返回第一个不为 null 的值，至少两个参数。例如 `coalesce(g.penalty, -1)`，可以配合 OPTIONAL MATCH 给缺失的一侧兜底。
- 能写在算术能写的所有地方：RETURN、WITH、ORDER BY、比较的两侧，以及聚合的参数里。
- 各分支（或各参数）必须都是数字，或者都不是数字；null 字面量两种都可以搭配。分支结果不能是布尔值（包括布尔类型的属性），要返回条件就直接返回条件本身。
- 用在比较里时，另一侧要和结果同类：字符串结果和字符串字面量、参数或字符串属性比较，如 `coalesce(c.nickname, c.name) = $name`；数字结果和数字比较。字符串和数字互相比较会被拒绝，因为 MySQL 会把字符串转成数字再比，结果和 Cypher 不同。
- 结果是字符串的 CASE 不能参与算术，也不能用 `sum`、`avg` 聚合。
- 在 RETURN 和 WITH 里，分支条件可以直接写聚合，如 `CASE WHEN count(*) > 200 THEN 'top' ELSE 'rest' END AS tier`。在 WHERE、ORDER BY 和聚合的参数里不行：先用 WITH 给聚合命名，再使用这个名字：

```cypher
MATCH (g:goals)-[:rel_goals_team]->(t:teams)
WITH t, count(*) AS n
RETURN t.team_name AS team, CASE WHEN n > 200 THEN 'top' ELSE 'rest' END AS tier
ORDER BY n DESC LIMIT 4
```

- 简单形式不能写 `WHEN null`，因为没有任何值等于 null，要写成 `CASE WHEN x IS NULL THEN …`。
- 类型按模型里声明的类型判断。

### 标量函数

```cypher
MATCH (p:po)-[:po2sup]->(s:supplier {supplier_code: $code})
RETURN toUpper(s.supplier_name) AS supplier,
       round(sum(p.actqty) * 100.0 / sum(p.qty), 2) AS received_pct,
       toFloat(sum(p.qty)) AS ordered
```

| 函数 | 结果 |
| --- | --- |
| `round(x)`、`round(x, n)` | 四舍五入到整数或 n 位小数（n 为 0 到 30 的整数字面量），结果是数字 |
| `abs(x)` | 绝对值，类型与 x 相同 |
| `toInteger(x)` | 向零截断成整数，如 `toInteger(-4.97)` 为 `-4` |
| `toFloat(x)` | 转成浮点数 |
| `toUpper(s)`、`toLower(s)` | 大写、小写 |
| `toString(x)` | 转成字符串 |

- 和 CASE、coalesce 一样，能写在 RETURN、WITH、ORDER BY、比较的两侧和聚合的参数里；`toUpper`、`toLower`、`toString` 还能写在 `STARTS WITH`、`ENDS WITH`、`CONTAINS` 的左侧；都不能写在 `IN`、`IS NULL` 的左侧。参数可以是属性、聚合或算出来的值，也可以互相嵌套。
- `round`、`abs`、`toInteger`、`toFloat` 只接受数字，`toUpper`、`toLower` 只接受字符串，类型不对返回 400；数字要先 `toString(x)` 再转大小写。
- 数值列（包括 DECIMAL 及对它的 `sum()`）以 JSON 数字返回，保留精确十进制位；文本列保持字符串。超出 IEEE 754 精度范围时，客户端应使用精确数值解码，避免转成二进制浮点数后丢失精度。
- `toInteger` 的结果是整数，再做除法时仍要按「两个整数相除」的规则乘 1.0。
- 恰好在中间的值（如 2.5）往哪边取整由数据源决定。

### ORDER BY / SKIP / LIMIT

- ORDER BY 可以用属性、返回的列名、聚合或算出来的值；加 `DESC` 倒序。
- 结果被聚合或 `DISTINCT` 折叠后，只能按返回的值排序。
- 不写 `LIMIT` 时最多返回 **1000** 行，返回满 1000 行时结果带 `limited: true`，说明可能还有更多；`LIMIT` 不能超过 **10000**，超过会被拒绝，不会悄悄截断。分页用 `SKIP n LIMIT m`。两者都可以写整数或参数，例如 `SKIP $from LIMIT $size`；参数值必须是非负整数，参数给出的 `LIMIT` 同样不能超过 10000。

### UNION / UNION ALL

```cypher
MATCH (o:Order) WHERE o.status = 'open' RETURN o.code AS code, 'open' AS kind
UNION ALL
MATCH (o:Order) WHERE o.amount > 1000 RETURN o.code AS code, 'large' AS kind
```

- 把几段查询的结果合在一起。`UNION ALL` 保留所有行，`UNION` 去掉重复的行；同一条查询里不能混用两者。
- 每一段返回同样多的列，按位置对应，列名以第一段为准，后面几段可以不写 `AS`；把第一段的列名换个顺序写会被拒。
- 每一段可以有自己的 `ORDER BY`、`SKIP`、`LIMIT`，只作用于这一段；不写 `LIMIT` 的段最多返回 1000 行，该段读满时结果带 `limited: true`。
- 一条查询最多 10 段，合计最多返回 10000 行；超出的部分不再读取，结果带 `limited: true`。
- 只能返回值，不能返回节点、关系和 `collect`。数据集和索引上也能用，每段各自读取。

---

## 🔗 WITH：分段处理

WITH 有四种用法，都只用 MATCH 前后的写法来区分。

### 1. 先聚合再过滤

WITH 写在所有 MATCH 之后，作用相当于 SQL 的 GROUP BY 加 HAVING：

```cypher
MATCH (g:goals)-[:rel_goals_team]->(t:teams)
WITH t, count(*) AS n WHERE n > 200
RETURN t.team_name AS team, n ORDER BY n DESC
```

- WITH 里的值要用 `AS` 命名。节点可以直接传下去（`WITH t`），按对象的主键分组，所以同名的两个对象不会被合并。传下去的节点可以在 RETURN 里直接返回，例如 `WITH p, t, count(g) AS n WHERE n > 1 RETURN p AS source, 'SCORED_FOR' AS relationType, t AS target, n`（见「虚拟边与证据」）。
- WITH 的 WHERE 里，只涉及分组键的条件在分组之前过滤，涉及聚合的条件对每个分组判断。
- `min`、`max` 的结果与原属性同类型，日期或字符串的 `min`、`max` 也能比较，日期按时间先后比较：`WITH o, max(s.ship_date) AS last WHERE last > o.due_date`。`sum`、`avg` 只能用于数字。
- **可以连写多个 WITH 接力计算**。后面的 WITH 用前面的名字算新值，也可以再聚合一次，并各自加条件：

```cypher
MATCH (p:产品 {material_number: '382-000005'})-[:产品关联产品bom]->(b:产品BOM)
      -[:产品bom关联物料]->(m:物料)-[:物料关联库存]->(i:库存)
WHERE b.alt_priority = 0 AND i.stock_status = '可用'
WITH m.material_code AS code, b.standard_usage AS usage, sum(i.available_inventory_qty) AS stock
WITH code, usage * 50 AS required, stock - usage * 50 AS shortage
WHERE shortage < 0
RETURN code, required, shortage ORDER BY shortage
```

- **收集再计数**：WITH 里的 `collect([DISTINCT] x.p) AS s` 只能通过 `size(s)` 读取，即收集到的个数（跳过 null）。
- **对分组再统计**：聚合的 WITH 之后，RETURN 或下一个 WITH 可以对前面算出的值再聚合一次。其余返回的列就是第二层的分组键；只写聚合时结果是一行。例如先算每个球员的进球数，再算每支球队的人均进球数：

```cypher
MATCH (p:players)<-[:rel_goals_player]-(g:goals)-[:rel_goals_team]->(t:teams)
WITH t.team_name AS team, p, count(g) AS n
RETURN team, count(*) AS scorers, round(avg(n), 2) AS mean, sum(CASE WHEN n >= 10 THEN 1 ELSE 0 END) AS top_scorers
ORDER BY mean DESC LIMIT 5
```

- 第二层只能用前一段 WITH 命名的值和传下来节点的属性；此时不能返回整个节点，请返回它的属性。


```cypher
WITH ['382-000005', 'P61-000351', 'U00-000151'] AS products
MATCH (p:产品)-[:产品关联产品bom]->(b:产品BOM)-[:产品bom关联物料]->(m:物料)
WHERE p.material_number IN products AND b.alt_priority = 0
WITH m.material_code AS code, collect(DISTINCT p.material_number) AS used_by
WHERE size(used_by) = 3
RETURN count(*) AS common_materials
```

- **只留前几名再往下算**：WITH 可以写 `ORDER BY … LIMIT n`（可带 SKIP），后面的 WHERE、聚合和 MATCH 只看留下的行，例如 `WITH t, count(*) AS n ORDER BY n DESC LIMIT 3 RETURN sum(n) AS total`。
- `WITH DISTINCT a.x AS x, b.y AS y` 把相同的组合去重后再往下传。

### 2. 按上一段的值过滤（半连接）

第一段查出一批值，第二段只保留值在这批里面的行：

```cypher
MATCH (g:goals) WHERE g.own_goal = '1'
WITH DISTINCT g.team_id AS tid
MATCH (t:teams) WHERE t.team_id = tid
RETURN count(*) AS teams_with_own_goal
```

也可以用列表：`WITH collect(b.material_code) AS codes MATCH (m:物料) WHERE m.material_code IN codes`。

- 第二段的每一行只要值在第一段里就保留**一次**，不会因为第一段有重复值而重复。
- 这个 WITH 只能有一项。不写 DISTINCT 时，RETURN 必须写 DISTINCT 且不能聚合。
- `v` 只能用在 `=` 里，`s` 只能用在 `IN` 里，而且要作为 WHERE 顶层的一个独立条件，不能放在 OR 或 NOT 下面。`v` 也可以写在内联属性里：`{q: v}`。

### 3. 比较两个收集的列表

两段各自收集一个列表，RETURN 返回两个列表的大小，以及它们共有的元素个数：

```cypher
MATCH (p1:产品 {material_number: 'P61-000351'})-[:产品关联产品bom]->(b1:产品BOM)-[:产品bom关联物料]->(m1:物料)
WHERE b1.alt_priority = 0
WITH collect(DISTINCT m1.material_code) AS codes1
MATCH (p2:产品 {material_number: 'U00-000151'})-[:产品关联产品bom]->(b2:产品BOM)-[:产品bom关联物料]->(m2:物料)
WHERE b2.alt_priority = 0
WITH codes1, collect(DISTINCT m2.material_code) AS codes2
RETURN size([x IN codes1 WHERE x IN codes2]) AS common, size(codes1) AS n1, size(codes2) AS n2
```

- 两个 WITH 各收集一个属性：`collect([DISTINCT] x.p) AS 名字`；第二个 WITH 还要把第一个列表原样传下去。两个 WITH 都不能带 WHERE，第二段 MATCH 也不能使用第一个列表。
- RETURN 只能写三种大小：`size(a)`、`size(b)`，以及共有元素个数 `size([x IN a WHERE x IN b])`（反过来写 `[x IN b WHERE x IN a]` 也可以）。结果是一行。
- 没写 DISTINCT 的列表保留重复值，共有元素个数按被过滤那个列表的重复次数计算，和 Cypher 一致；所以两个方向同时求，要求两个列表都写 DISTINCT。
- 第二段 MATCH 什么都没匹配到时，结果没有行；第一段没匹配到时，返回一行，第一个列表的大小和共有元素个数都是 0。
- 不能直接返回列表本身。要列出共有的值，用上面「比较两组对象」的共享节点写法。

### 4. 把节点或值传给下一段 MATCH

WITH 把节点和为它算出的值传下去，下一段 MATCH 从这些节点接着走，可以在第二层再聚合：

```cypher
MATCH (p:players)<-[:rel_goals_player]-(g:goals)
WITH p, count(g) AS total WHERE total >= 10
MATCH (p)<-[:rel_goals_player]-(g2:goals)-[:rel_goals_team]->(t:teams)
RETURN p.family_name AS name, t.team_name AS team, count(g2) AS n, total
ORDER BY total DESC, name, team
```

- 下一段 MATCH 里，传下来的节点可以不写标签（`(p)`），按主键和上一段对应起来。WITH 传下来的每一行都会和下一段匹配到的行连接，下一段没匹配到的节点不出现在结果里。
- WITH 里命名的值（如 `total`）可以在 RETURN 和 ORDER BY 里使用和计算，例如 `count(g2) * 1.0 / total AS share`。查询含聚合时，在表达式或 ORDER BY 里用到它，都要把它也作为单独一列返回（`RETURN …, total, count(g2) * 1.0 / total AS share`），这样它才是分组键。
- 下一段 MATCH 的 WHERE 里可以拿属性和这些值比较，如 `g2.minute_regulation > total`，也可以放在 OR、NOT 下面。值要单独写在比较的一侧，不能参与算术，也不能写 `IN total`；要用算出来的值，先在 WITH 里算好再传，例如取最近 7 天写 `WITH max(o.placed_at) - duration({days: 7}) AS since MATCH (o2:Order) WHERE o2.placed_at >= since`。只涉及这些值本身的条件写在 WITH 自己的 WHERE 里。
- 传下来的每个节点都必须在下一段 MATCH 里用到，不能和 `collect` 列表一起传。节点可以改名（`WITH p AS q`），之后只能用新名字。
- 下一段可以是 OPTIONAL MATCH，没匹配到的节点也保留。传下来的节点如果本身来自 OPTIONAL MATCH（可能为 null），后面不能再接 OPTIONAL MATCH。
- 第二段 MATCH 之后可以再接 WITH 和 MATCH，一段一段往下算。
- 只让前几名进入下一段，写 `WITH p, count(g) AS total ORDER BY total DESC LIMIT 10 MATCH (p)…`。单独的 ORDER BY 不改变下一段的结果，会被拒绝，排序请写在 RETURN。
- WITH 不聚合时（`WITH p`），每个节点按第一段匹配到的行数重复传下去，下一段的计数会跟着成倍增加；要每个节点只传一次，写 `WITH DISTINCT p`，或者在 WITH 里聚合，例如 `WITH p, count(*) AS n`。
- RETURN 可以返回下一段的节点和传下来的节点，画成带数值的虚拟边：`RETURN p AS source, 'SCORED_FOR' AS relationType, t AS target, count(g2) AS n, total`。

WITH 也可以只传值、不传节点，例如和总体平均比较：

```cypher
MATCH (o:Order)
WITH avg(o.amount) AS mean
MATCH (o2:Order) WHERE o2.amount > mean
RETURN o2.order_no AS order_no, o2.amount AS amount, mean
```

- 只传聚合时，前一段是一行，下一段的每一行都带上它。
- 同时传分组键时（`WITH o.region AS region, avg(o.amount) AS mean`），前一段有多行，下一段要用相等条件对应起来（`WHERE o2.region = region AND o2.amount > mean`）。两边都没有条件、又没有对应起来时，查询会被拒，因为结果是两两组合。
- 只传值时，下一段必须是 MATCH，不能直接是 OPTIONAL MATCH。
- 只传一个属性或一个 `collect` 列表时，是上面第 2 种用法，按那里的规则。

### 开头定义常量

这几种用法都可以用一个只含字面量、列表或参数的 WITH 开头，后面 MATCH 的条件按名字使用这些值（见上面「对分组再统计」的示例）。

### WITH 仍不支持的写法

- `WITH *`；
- WITH 上只有 SKIP、没有 LIMIT；后面接 MATCH 时，只有 ORDER BY、没有 LIMIT；
- 没有把节点传下去的 WITH 之后，直接写 OPTIONAL MATCH；
- 聚合里再套聚合（`sum(count(*))`）：先用 WITH 给里面的聚合命名；
- 返回 WITH 收集的列表本身，或把它和其他值一起传给下一段 MATCH。

---

## 🕸️ 返回节点与关系

RETURN 可以直接返回节点、关系、`collect(...)` 和 map `{k: v}`：

```cypher
MATCH (g:goals)-[:rel_goals_team]->(t:teams)
RETURN t AS team, count(*) AS n ORDER BY n DESC LIMIT 3
```

请求里带上 `"object_properties": {"t": ["team_name"]}`，返回的节点就会带上球队名称：

```json
{"kind": "object", "network_id": "worldcup_vega_catalog_bkn", "branch": "main",
 "object_type_id": "teams",
 "key": {"key_id": {"type": "integer", "value": "9"}},
 "properties": {"team_name": "Brazil"}}
```

- **节点**：对象类加上完整主键。主键值一律是精确文本，带声明的类型，整数也是字符串。
- **关系**：关系类、两端节点的身份，以及连接依据 `basis`（连接用的键名和键值）。关系没有自己的属性，写 `r.x` 会被拒绝。
- 节点和关系按身份分组，所以 `RETURN t, count(*)` 是按对象计数。
- 响应额外带上 `value_types`（每列的类型）和 `execution`（`match_rows`、`match_complete`、`conclusions_limited`）。

### 虚拟边与证据

用 `source`、`relationType`、`target` 三列加上 `collect` 证据，可以表达一条由路径推导出来、但模型里没有登记的关系：

```cypher
MATCH (p:产品)-[:产品关联产品bom]->(b:产品BOM)-[:产品bom关联物料]->(m:物料)
WHERE p.material_number = 'U00-000151'
RETURN p AS source, 'USES' AS relationType, m AS target, collect({bom: b}) AS evidence
LIMIT 3
```

- 带 `collect` 时，每一行是一个「结论」，即 collect 旁边那些列的取值；LIMIT 数的是结论的个数，每个结论的证据会全部收进来。
- 证据达到 10000 行时整条查询失败（`ReadBudgetExceeded`），不会只返回一部分。这时加条件或调低 LIMIT。
- 图值不能排序，也不能 DISTINCT；`collect` 不能和其他聚合混用；`collect` 旁边只能返回节点、关系、属性和常量，排序只能按返回的属性的别名。

### 值节点：按属性归类

虚拟边的 `source` 和 `target` 中，有一端可以是一个值（字符串、数字或布尔），而不是节点：

```cypher
MATCH (m:matches)-[:rel_matches_home_team]->(h:teams)
WHERE m.tournament_id = 'WC-2022' AND m.knockout_stage = 1
RETURN h AS source, '主场结果' AS relationType,
       CASE WHEN m.home_team_win = 1 THEN '胜' ELSE '未胜' END AS target,
       m.score AS score
```

- 查询本身照常执行，`target` 列就是一个字符串；在 Studio 的 Cypher 查询页和图探索里，它画成一个空心虚线的**值节点**。
- 同一个 `relationType` 下相同的值是同一个节点，所以对象按这个值归成几类：上例中赢球的主队都连到「胜」。不同 `relationType` 下的同一个值是不同的节点。
- 值节点不是实例：没有主键和属性，不能展开邻居，也不能按 id 查询。
- 两端都是值、值为空或超过 200 个字符的行不画成边，结果照常出现在表格里。
- 同一行的其他标量列（如上例的 `score`）挂在边上，和普通虚拟边一样。

---

## 🗂️ 数据集和索引上的对象类

对象类和关系类可以绑定基于同一 Catalog 内物理 SQL 表的已保存 query 或 composite 逻辑视图。SQL 执行路径直接读取源库，无需本地索引。

对象类绑定的资源不在 SQL 数据源里，比如数据集（dataset）、OpenSearch 索引或 HTTP API 资源，或者一条查询读到的对象类分布在多个数据源时，查询不能编译成一条 SQL，改为通过资源数据接口逐表读取，再关联起来。调用方式不变，系统会自动选择。

这时只支持基础写法：

| 写法 | 数据集和索引上 |
| --- | --- |
| MATCH、多跳关系、OPTIONAL MATCH | 支持 |
| 一条关系写多个关系类 `-[:A|B]->` | 支持 |
| 经关联表（link table）连接两端的关系，知识库构建的网络里常见 | MATCH 里支持；OPTIONAL MATCH 里不支持，会被拒并点名这个关系类 |
| WHERE 条件（比较、IN、字符串匹配、IS NULL、算术） | 支持 |
| RETURN 属性、聚合（count、sum、avg、min、max）、ORDER BY / SKIP / LIMIT | 支持 |
| WITH 先聚合再过滤、按上一段的值过滤（半连接） | 支持 |
| 日期运算和 `.year`、`.month`、`.day` | 支持 |
| `toUpper`、`toLower`、`toString`，用在字符串属性上（`toString` 也可用在整数上） | 支持 |
| CASE、coalesce、round 等其他标量函数 | 不支持 |
| 对分组再统计、对 WITH 的 LIMIT 留下的行继续计算、比较两个列表、把节点或多个值传给下一个 MATCH | 不支持 |
| 返回节点、关系和虚拟边 | 支持，和 SQL 数据源上一样画图 |
| `collect` | 不支持 |

- 用到不支持的写法时返回 400，说明哪些写法不能用。explain 只做编译，看不出对象类存放在哪里，所以这类拒绝要到执行时才会出现。
- 数据源可以让一个字段只能返回、不能过滤，比如知识库里的 JSON 字段，对象类详情和 search_schema 里标为 `filterable: false`。在 WHERE、内联属性或 OPTIONAL MATCH 的条件里按它过滤，只要条件只涉及这一个节点，不论怎么写（`=`、`IN`、`STARTS WITH`、`ENDS WITH`、日期、算术，或与同一节点的另一属性比较），都会返回 400 `Unsupported` 并指出属性名，查询不会读数据；同时涉及另一个节点的条件（如 `a.amount < b.amount`）在两边读出后于本地判断，不会报错。返回它、按其他属性过滤都不受影响，需要比对它的值时先取回再比对。关系类的关联键不能过滤时（API 资源上常见），不会报错：关系另一端的数据按它自己的条件整表读出，再在本地按键关联，读的数据会更多。
- 数据要逐表读出再关联，比 SQL 慢；要读的数据超过上限或超时会返回 400 `ReadBudgetExceeded`。超过上限时，报错会写出是哪个对象类，给它加条件缩小范围。
- HTTP API 资源按它的分页规则分页读取，每页不超过单页上限，没有分页规则的一次读完。API 不按要求排序，所以带 ORDER BY 时会先读出全部符合条件的数据（同样受上面的上限约束）再在本地排序；只写 LIMIT、不写 ORDER BY 时，读够 SKIP + LIMIT 行就停。能查询某个资源的数据、但没有查看其定义的权限（`view_detail`）时，无法判断它是不是 API 资源，带 ORDER BY 也按同样方式读全后在本地排序。
- 这里只有关系类能按键关联。两个节点只靠 `a.code = b.code` 这类相等条件连起来时，两边会先全部读出、两两组合，再按条件过滤，很容易超过上限；能用关系类就用关系类。explain 不会对这种情况给出提醒。

---

## 🧮 逻辑属性就是 Cypher

逻辑属性是对象类上的一条只读 Cypher 语句，所有版本都可用，求值不经过执行工厂。JSON 写作 `type: "cypher"` 加 `data_source: {"type": "cypher", "statement": "..."}`；`.bkn` 文件里 Source 表的 `Source Type` 写 `cypher`，再用 `**Statement**` 标签后跟一个 `cypher` 代码块。

- 语句从当前实例按主键起算：用 `value_from: property` 绑定 `$id`，复合主键则每个键一个参数。
- 其余 `$名称` 由 `parameters` 提供（`property`、`input` 或 `const`）；每个参数都要被用到，每个 `$名称` 都要有绑定。
- 只返回一列、至多一行，且是标量。没有行得到空值，多于一行报错。
- 权限跟着知识网络授权走，与 run_cypher 一致：调用人需要有对象类与属性的知识网络权限；底层资源没有直接授权给调用人时，由知识网络代理读取。
- 已退役的 `tool` 来源在保存和导入时被拒绝。

```cypher
MATCH (o:order {order_no: $id})-[:order_has_item]->(i:order_item)
WHERE i.status = $status
RETURN sum(i.amount) AS total
```

---

## ⛔ 不支持的写法

| 写法 | 改写建议 |
| --- | --- |
| `LIKE` | 用 `CONTAINS`、`STARTS WITH`、`ENDS WITH` |
| `GROUP BY` | 不写，按 RETURN 里其余各列自动分组 |
| 变长路径 `[:R*1..3]`、路径变量 `p = ...` | 按跳数分别写成固定长度的路径 |
| `UNWIND`、下标 `xs[0]`；列表推导式 `[x IN … WHERE …]` 只能用在比较两个列表的 `size(...)` 里 | 数两个列表的共有元素用 `size([x IN a WHERE x IN b])`；列出共有的值，在一个 MATCH 里共享节点 |
| 日期函数（含日期运算里的 `duration`）、`coalesce()`、`round()` 等标量函数、`size()`（只用于 WITH 收集的列表）和聚合以外的函数调用，如 `sqrt()`、`trim()`、`substring()` | 暂不支持 |
| `year(o.placed_at)`、`month(…)`，套在属性上的 `date(o.placed_at)` | 写 `o.placed_at.year`、`o.placed_at.month`；按某一天过滤写 `o.placed_at >= date('2026-08-13') AND o.placed_at < date('2026-08-14')` |
| `XOR`、乘方 `^` | 用 AND / OR / NOT 改写；乘方展开为乘法 |
| 关系属性 `r.x` | 关系没有自己的属性；读两端节点的属性 |
| `CREATE`、`MERGE`、`SET`、`DELETE`、`REMOVE`、`CALL` | 只读接口，不支持写操作和过程调用 |

---

## 🔐 权限

- 每个被查询的对象类和关系类都需要 `query_data` 权限；知识网络级别的授权可以覆盖。
- 查询中写到的每个属性（RETURN、WHERE、ORDER BY、聚合、内联属性）都要求调用者对它有 `full` 级别的访问权限，只有下面一个例外：
  - 级别为 `none` 的属性对调用者来说不存在，写了会报「未知属性」，和写错属性名一样；
  - 级别为 `schema`（仅结构）的属性会返回 403 `PropertyForbidden`，并指出是哪个属性；
  - 级别为 `masked`（列脱敏）的属性可以在 RETURN 中直接返回（可以起别名），返回的值按该属性的脱敏规则脱敏，和对象查询一致；规则处理不了的值会从该行省略。用于过滤、排序（包括按别名排序）、聚合、分组、去重（DISTINCT）、表达式或函数、WITH、UNION、半连接，或者属性没有可用的脱敏规则时，同样返回 403 `PropertyForbidden`。
- 行级过滤规则会编译进 SQL，WITH 的第一段（半连接）同样受约束。
- 调用者没有权限的对象类不会出现在编译所用的模型里，写了会报「未知标签」。因此不能用这个接口探测模型里有什么。
- 生成的 SQL 不会返回给调用者，因为它包含物理表名和列名。

---

## ❗ 错误码

| HTTP | error_code | 含义 |
| --- | --- | --- |
| 400 | `BknBackend.Cypher.SyntaxError` | 无法解析 |
| 400 | `BknBackend.Cypher.Unsupported` | 合法的 openCypher，但不在支持的子集内；或模式里有两部分既没连起来、又都没有条件；或在数据集、索引上按不能过滤的属性过滤 |
| 400 | `BknBackend.Cypher.InvalidQuery` | 与模型不匹配：未知标签或属性、类型不符等；或查询读到的属性映射的字段已不在数据资源中（`metadata.stale_mappings` 列出这些属性，需在对象类中重新映射） |
| 400 | `BknBackend.Cypher.LimitExceeded` | `LIMIT` 超过 10000 |
| 400 | `BknBackend.Cypher.InvalidParameter` | 查询为空或过长、参数不合法；或数据集、索引、API 等资源的数据源拒绝了查询里的条件或 ORDER BY 排序，`error_details` 会指出该检查 WHERE 还是 ORDER BY；或数据源拒绝了编译出的语句 |
| 400 | `BknBackend.Cypher.ReadBudgetExceeded` | `collect` 读取的证据达到 10000 行；或数据集、索引上的查询要读的数据超过上限或超时 |
| 403 | `BknBackend.Cypher.PropertyForbidden` | 写到了仅结构的属性，或把脱敏属性用在了直接返回以外的地方 |
| 403 | `BknBackend.Cypher.Forbidden` | 数据源拒绝了查询读取的资源，知识网络的代理账号也不可用 |
| 500 | `BknBackend.Cypher.QueryFailed` | 编译出的语句执行失败；或数据集、索引、API 等资源的数据源拒绝了一次既没带条件、也没按 ORDER BY 排序的读取，这时问题不在查询，`error_details` 会写出被拒绝的对象类，需要管理员检查它绑定的数据资源；或 HTTP API 资源拒绝了 Cypher 读取它时的每页条数，而按它自己的分页规则重读一次又不可行（这一页带着查询的 ORDER BY）或仍被拒绝：`metadata.reason` 为 `paging_rejected`，`error_details` 写出对象类，需要管理员检查该资源的分页设置（单页上限和默认条数），不必改 WHERE、ORDER BY 或 LIMIT |

Context Loader 原样返回这些错误（HTTP 状态、`error_code`、`description`、`error_details`、`metadata`），REST 与 MCP 一致。只有连不上、超时，或响应不是标准错误体时，才是 `agentRetrieval.<状态>.CommonExternalServerError`。

`error_details` 是编译器给出的说明，带有出错构造所在的行号和列号，通常还附有改写建议。

---

## 📚 参考

- 接口定义：[`docs/api/bkn/cypher-queries.yaml`](../../../docs/api/bkn/cypher-queries.yaml)
- MCP 工具定义：[`docs/api/context-loader/cypher.yaml`](../../../docs/api/context-loader/cypher.yaml)
- 语法文件（openCypher M19）：[`adp/bkn/bkn-backend/server/logics/cypher/parser/`](../../../adp/bkn/bkn-backend/server/logics/cypher/parser/README.md)
- openCypher 规范：<https://opencypher.org/resources/>
