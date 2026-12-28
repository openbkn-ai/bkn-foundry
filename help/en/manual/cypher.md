# 🔎 Cypher Queries

## 📖 Overview

BKN answers read-only **openCypher** queries over the instance data of a knowledge network. A query is written against the **model**: labels are object types, relationship types are relation types, and properties are logical property names. The server compiles the query into one SQL statement and runs it on the data source through VEGA, so the caller never needs physical table or column names.

What is supported is a **read-only subset** of openCypher 9 (M19). The subset only narrows the language and adds no syntax of its own: a query that runs means what it would mean in any openCypher engine. A construct outside the subset is refused by name, with the line and column where it appears and, usually, a suggested rewrite. Nothing is approximated.

The examples on this page use two sample knowledge networks:

| Knowledge network | Object types (labels) | Relation types |
| --- | --- | --- |
| World Cup `worldcup_vega_catalog_bkn` | `goals`, `teams`, `matches`, `players` | `rel_goals_team`, `rel_goals_match`, `rel_goals_player`, each from `goals` to the other end |
| Supply chain `supply_ontology_hand` | `产品` (product), `产品BOM` (BOM line), `物料` (material), `库存` (inventory), ... | `产品关联产品bom`, `产品bom关联物料`, `物料关联库存`, ... |

**Related modules:** [BKN Engine](bkn.md), [Context Loader](context-loader.md), [VEGA Engine](vega.md).

---

## 🚀 Running a query

All three entry points use the same compiler and return the same result.

### REST

```bash
curl -X POST "https://<access-address>/api/bkn-backend/v1/knowledge-networks/<kn_id>/cypher-queries" \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"query": "MATCH (t:teams) WHERE t.team_name = $name RETURN t.team_id AS id", "parameters": {"name": "Brazil"}}'
```

### MCP / agents

Call the Context Loader tool `run_cypher` with `kn_id` and `query`, and optionally `parameters`, `object_properties` and `explain`.

### CLI

```bash
openbkn context tool-call <kn_id> run_cypher --args '{"query":"MATCH (g:goals) RETURN count(*) AS n"}'
```

Request fields:

| Field | Description |
| --- | --- |
| `query` | The Cypher text, at most 8192 characters |
| `parameters` | Values for `$name`. A parameter is always a value, never a label, relationship type or property name; null is accepted only where the query tests `$name IS NULL` (see "Optional conditions" below). Parameter names are case-sensitive and may be keywords, such as `$end` or `$limit` |
| `object_properties` | Extra properties a returned node carries, as in `{"t": ["team_name"]}`. A key is a node variable (`t` in `(t:team)`) or the alias the node is returned as (`team` for `RETURN t AS team`), and must be a node the query returns; at most 128 properties in all, authorized like any other property the query names |
| `explain` | When `true`, returns the plan and reads nothing; see "Checking a query with explain" below |

The branch is chosen with the `branch` query parameter, `main` by default.

In the response, `columns` lists the columns in RETURN order and `entries` holds the rows, keyed by column name. A query that returns nodes or relationships also gets `value_types` and `execution` (see "Returning nodes and relationships" below).

### Checking a query with explain

With `"explain": true` the query is read, authorized and compiled as usual but not run, and nothing is read from the data: `entries` comes back empty and `plan` is returned instead.

```json
{"query": "MATCH (g:goals)-[:rel_goals_team]->(t:teams) WITH t, count(*) AS n WHERE n > 200 RETURN t.team_name AS team, n", "explain": true}
```

- A form that would be refused gets the same error code and rewrite hint as running it; a query explain accepts is not refused for its form when it runs.
- `plan` holds `shape` (match, aggregate, totals, semi_join, list_comparison, carried or union), `objects` and `relations` (the object type of each variable and the relation types walked), `conditions` (each condition's operator, the properties it reads and whether it applies to rows, groups or an earlier stage), `grouping`, `columns` (each column's name, what computes it and its value type), `ordering`, `limit` (the row limit in force), `reads` (the properties read), `row_filtered` (object types whose rows the access policy narrows) and `warnings`.
- `warnings` points out parts of the pattern that no relationship, shared node or equality such as `a.code = b.code` joins (their rows combine pairwise), the 1000-row cap without LIMIT, narrowed rows, and the 10000-row evidence cap of `collect`. `warning_codes` names each warning in the same order (`disconnected_parts`, `default_limit`, `row_filtered`, `collect_cap`), so a caller can word it in its own language.
- explain reads no data and does not see where an object type's data lives: on object types bound to a dataset or an index, a form that "Object types on datasets and indexes" lists as unsupported passes explain and is refused only when run.
- No SQL is returned, and the values in conditions are not repeated. Authorization is the same as running: object types and properties the caller cannot read stay out of explain too.
- Use it to check a query with WITH, several MATCH clauses or several hops before running it: that the grouping, filters and joins are what was meant.

---

## 🧭 Naming things

- A **label** is an object type's id or name, and a **relationship type** is a relation type's id or name, both as `search_schema`, `get_object_types` and `get_relation_types` return them.
- Object type names are unique in a network; relation type names are not, and relation types may share a name, as Sales Order → Customer and Invoice → Customer may both be called Customer. Written by name, a relationship type resolves to the relation type that connects the two nodes' object types the way the arrow reads; when two of them do, the query is refused as ambiguous, so use the relation type's id. So `(o:SalesOrder)-[:Customer]->(c:Customer)` and `(i:Invoice)-[:Customer]->(c:Customer)` each take their own relation type, while two same-named relation types with the same ends, or an undirected `-[:R]-` with a same-named relation type each way, are refused as ambiguous; the latter can also be settled by writing the arrow's direction. When none connects, the error lists every relation type of that name with its ends.
- A **property** is a logical property name. Display names and physical column names are not accepted. A logic property is itself one read-only Cypher statement stored on the object type (see below); it cannot be referenced as a property inside another query, so read its value with `get_logic_properties_values`.
- Quote a name that holds spaces or special characters with backticks: `` (p:`产品BOM`) ``.

---

## 🧩 MATCH: the shape to find

```cypher
MATCH (g:goals)-[:rel_goals_team]->(t:teams)
WHERE t.team_name = 'Brazil'
RETURN count(*) AS goals
```

- A path may take several hops. A relationship is written `-[:R]->`, `<-[:R]-`, or undirected `-[:R]-`, and names its relation type. A node names exactly one object type where its variable first appears.
- **A relationship may name several relation types** separated by `|`, as in `-[:rel_matches_home_team|rel_matches_away_team]->`, matching any of them: the query reads each relation type and puts the rows they match together, so two nodes linked under both are two rows, and grouping, aggregates, DISTINCT, ORDER BY, SKIP and LIMIT apply to all of the rows together. A relationship variable such as `r` is the relationship of the type that matched its row. A listed relation type that cannot connect the two nodes the way the pattern reads it matches nothing, and only none connecting is an error; one written twice counts once. A query's relationships may make at most 20 choices of relation types between them (an OPTIONAL MATCH's counts one more: none of them found).

```cypher
MATCH (m:matches)-[:rel_matches_home_team|rel_matches_away_team]->(t:teams {team_code: 'PRT'})
RETURN m.tournament_id AS cup, count(m) AS played
ORDER BY cup DESC LIMIT 3
```

- The exception: a relationship without a type, `-[]-` with no variable, is accepted only to count neighbours (degree), as in `OPTIONAL MATCH (t)-[]-(y) RETURN t.id AS id, count(y) AS degree`: it runs once per relation type that reaches t and adds the counts up; the neighbour may leave its label out and appears only in `count(y)` or `count(y.property)` (or `count(*)` under MATCH), never returned, filtered or counted DISTINCT; it sorts by returned columns only, cannot be combined with WITH or UNION, and reads at most 20 relation types.
- A node may carry inline properties, `(t:teams {team_name: 'Brazil'})`, which mean the same equalities in WHERE.
- **A variable written twice is the same node.** Several comma-separated paths, or several MATCH clauses, describe one shape: two paths that share a variable meet at that node, and paths that share none combine pairwise. When two parts are neither connected nor narrowed by any condition (every row of one table against every row of another), the query is refused (`Unsupported`); connect them with a relation type or an equality such as `a.code = b.code`, or add a condition to one side, as in `(c:Customer {code: 'A'})`.
- **To compare two sets** (the materials two products have in common, say), no WITH is needed. Let the two paths share a node:

```cypher
MATCH (p1:产品 {material_number: 'P61-000351'})-[:产品关联产品bom]->(:产品BOM)-[:产品bom关联物料]->(m:物料)
      <-[:产品bom关联物料]-(:产品BOM)<-[:产品关联产品bom]-(p2:产品 {material_number: 'U00-000151'})
RETURN DISTINCT m.material_code AS code
```

- **Relationship uniqueness**: as openCypher requires, two hops over one relation type in one MATCH never traverse the same relationship, and the compiler adds that condition. It needs both object types to have a primary key; where one of the hops is undirected the condition cannot be stated and the query is refused. Hops in different MATCH clauses are not compared.
- A query holds at most 8 relationships and 9 nodes.

### OPTIONAL MATCH

```cypher
MATCH (t:teams)
OPTIONAL MATCH (t)<-[:rel_goals_team]-(g:goals)
RETURN t.team_name AS team, count(g.goal_id) AS goals
ORDER BY goals, team LIMIT 5
```

When nothing matches, the row stays and the optional side's columns are null, so `count(<a property of the optional side>)` gives 0. Limits:

- OPTIONAL MATCH cannot be the first reading clause of the query; a MATCH must come before it.
- One OPTIONAL MATCH writes one relationship and introduces one new node, attached to a node an earlier clause found.
- What it introduces may not be required again by a later MATCH or by the query's WHERE, which would drop the rows it kept.

Its WHERE decides what it matches, not which rows stay. A condition may also read a node found earlier, as in `OPTIONAL MATCH (t)<-[:rel_goals_team]-(g:goals) WHERE t.region_name = 'Europe'`: a `t` that fails it still stays, with `g` null. To drop those rows, put the condition in the WHERE of the MATCH before.

With several relation types on its relationship (`OPTIONAL MATCH (t)<-[:rel_matches_home_team|rel_matches_away_team]-(m:matches)`), a row gains no null row while any of them matches; only when none does is the row kept with the optional side null. The new node's object type then needs a primary key.

---

## 🔍 WHERE: conditions

| Form | Example |
| --- | --- |
| Comparison `=` `<>` `<` `>` `<=` `>=` | `g.minute_regulation >= 90` |
| Two properties | `g.team_id <> g.player_team_id` (own goals) |
| List | `t.team_name IN ['Brazil', 'Germany']`, or `IN $names` |
| Null | `g.match_period IS NULL`, `IS NOT NULL` |
| Optional condition | `($team IS NULL OR t.team_name = $team)` |
| String | `STARTS WITH`, `ENDS WITH`, `CONTAINS`; to ignore case, `toLower(t.team_name) CONTAINS 'bra'` |
| Combining | `AND`, `OR`, `NOT`, with parentheses |
| Date | `o.placed_at >= date('2026-08-13')` (on a date or time property) |
| Arithmetic | `o.amount * o.rate > $floor` |
| Date arithmetic | `o.delivered_at > o.placed_at + duration({days: 30})` |
| Year, month and day | `o.placed_at.year = 2026 AND o.placed_at.month <= 6` |

Notes:

- **Not-equal is `<>`**, as openCypher writes it; `!=` is read as `<>` too.
- **`IN $list`** takes the whole list as one parameter: an array of scalars of one kind, at most 500 elements. An empty array matches nothing, as `IN []` does.
- **Optional conditions**: `($team IS NULL OR t.team_name = $team)` filters by `$team` when it has a value and drops the condition when it is null or left out, so a statement saved as a function lets its caller decide whether to filter. The test is decided from the supplied value before the query runs: the data source receives `t.team_name = 'Brazil'` or no condition at all, never an OR that keeps it from using an index. `$x IS NOT NULL AND …` matches nothing when `$x` is null. It may be written in the WHERE of a MATCH, an OPTIONAL MATCH or a WITH (as in `WITH t, count(*) AS n WHERE ($min IS NULL OR n >= $min)`), and several are joined with AND. A parameter left out counts as null only in the test; used anywhere else it is still reported as not supplied. A WHERE of nothing but `$x IS NULL` is refused, and so is the test in RETURN or CASE.
- **String matching** is a literal substring match: `%` and `_` are not wildcards. It applies to string properties only, case sensitivity follows the data source's collation, and a null property never matches. `LIKE` is not openCypher; the error suggests these three instead.
- **Dates**: In comparisons, `date(...)`, `datetime(...)`, and `localdatetime(...)` take one date input, as a literal or parameter. You can compare a calendar property directly, as in `o.placed_at >= $since`. Date inputs accept `2026-08-13`, `2026-08-13T09:30:00`, integer Unix milliseconds, and timestamps with RFC 3339 offsets such as `2026-08-13T09:30:00+08:00`. BKN normalizes date inputs in the service time zone (UTC by default). It converts offset times and Unix timestamps to that zone. Values without an offset already use that zone, and a date alone means midnight. Local date-times during daylight saving transitions use the Go standard library's interpretation. Dates may have 1 to 9 fractional digits. A space can separate the date and time, and surrounding whitespace is accepted. Compact date strings such as `20260813` and the literal string `'now'` are refused. SQL data sources apply their own comparison and precision rules. Properties modeled as strings still compare as strings.
- **Date arithmetic**: `date + duration({days: 30})`, `date - duration({weeks: 1, hours: 12})` (weeks, days, hours, minutes, seconds; integer constants or numeric parameters) and `duration.inDays(a, b).days` (an integer, positive when b is later, a partial day dropped, usable wherever a number is, including avg(...)); `date()` and `datetime()` with no argument are the start of the query in the platform time zone; months and years are refused: convert to days.
  - A date is a date, datetime or timestamp property, a `date('...')` constant, `date($p)`, `date()` or another shift; a null date gives null. The result of a shift is a date or a datetime like its date operand; a date plus hours, minutes or seconds is a datetime. A date constant in arithmetic may not carry a fraction of a second.
  - Accepted in RETURN, ORDER BY and on both sides of a comparison (`o.delivered_at > o.placed_at + duration({days: 30})`); `duration.inDays(a, b).days` is also accepted in aggregates, as in `avg(duration.inDays(o.placed_at, o.delivered_at).days)`. When the query runs in memory (bind-join) it is evaluated after reading, within the existing read limits; an over-limit query falls back to SQL as before.
  - A shifted date may go into `min`, `max` and `count`, and a WITH may name it for a later comparison. It cannot stand inside CASE, `coalesce` or `toString`, and has no year, month or day to read: return it as a column of its own. A result outside the years 1 to 9999 is null.
  - `date()` and `datetime()` with no argument are wall-clock time in the platform time zone (the `TZ` setting, UTC when unset), read once per query. `localdatetime()` with no argument is refused: write `datetime()`.
  - Refused with a hint: a date plus a bare number (write `o.placed_at + duration({days: 30})`), `duration({months: 1})` and years (convert to days), a fractional amount (write `{days: 1, hours: 12}`), `duration.inDays` over values that are not dates, and a `duration(...)` or `duration.inDays(...)` returned without `.days` (durations are only for date arithmetic).
- **Year, month and day**: `.year`, `.month` and `.day` after a date property give an integer, usable wherever a number is and to group by, as in `RETURN o.placed_at.year AS y, o.placed_at.month AS m, count(*) AS n ORDER BY y, m`. So do `max(o.placed_at).year`, `date().year - 1`, `date($p).year` and a date a WITH named. A null date gives null; to test for null, test the date itself (`o.placed_at IS NULL`). An `IN` list is written out (`IN [2025, 2026]` or `IN [$a, $b]`); `IN $list` is refused. There are no functions such as `year()` or `month()`, and no other parts such as quarters, weeks or hours.
- Two properties the model types as a string and a number cannot be compared.
- `XOR` is not supported.

---

## 📤 RETURN: what comes back

```cypher
MATCH (g:goals)-[:rel_goals_team]->(t:teams)
RETURN t.team_name AS team, count(*) AS goals, sum(g.minute_regulation) AS minutes
ORDER BY goals DESC LIMIT 10
```

- **Properties**, optionally renamed with `AS`. Without an alias the column is named after what was written, as in `t.team_name`.
- **`DISTINCT`** removes duplicate rows.
- **Aggregates**: `count`, `sum`, `avg`, `min` and `max`, each also in its `DISTINCT` form, plus `count(*)`. `count(n)` counts the rows where node n was found; `count(DISTINCT n)` counts distinct objects by primary key, by all its properties together when it has several; an object type without a primary key cannot be counted this way. `count(r)` counts relationship r: every row of a MATCH holds one, so it equals `count(*)` there, and in an OPTIONAL MATCH a row with no relationship found is not counted (the object type of the node that clause introduces needs a primary key). `count(DISTINCT r)` counts each pair of objects once, by both ends' primary keys (once per relation type when the relationship names several), so both object types need one.
- **There is no GROUP BY.** Returning an aggregate groups by every other returned column. Writing GROUP BY is a syntax error.
- **Arithmetic** `+ - * / %` with parentheses, as in `count(*) * 2`, `sum(o.price * o.qty)` or `count(o.x) * 1.0 / count(*)`.
  - Dividing two integers is refused: Cypher drops the remainder, and SQL databases do not agree on it. Multiply one side by `1.0` for a fractional result.
  - `%` takes integers only; `^` is not supported.
  - A column that reads a property outside an aggregate beside one (as in `o.x - avg(o.x)`) needs that property returned as a column of its own, unless the property belongs to a node a WITH passed on as a whole: after `WITH o, count(i) AS n`, `o.amount - n` has one value per order.
- **A condition as a value**: `g.penalty = '1' AS is_penalty` gives true, false, or null when it cannot be decided, and groups like any other column. To sort by a condition, alias it and sort by the alias.

### CASE and coalesce

```cypher
MATCH (g:goals)
RETURN CASE g.own_goal WHEN '1' THEN 'own' ELSE 'normal' END AS kind,
       count(*) AS n,
       sum(CASE WHEN g.penalty = '1' THEN 1 ELSE 0 END) AS penalties
```

- Both forms are accepted: `CASE WHEN <condition> THEN … ELSE … END` and `CASE x WHEN v THEN … END`. With no ELSE, a row no branch matches gives null, so `count(CASE WHEN … THEN 1 END)` is a conditional count.
- `coalesce(a, b, …)` gives the first argument that is not null and takes at least two, as in `coalesce(g.penalty, -1)`, which fills in the missing side of an OPTIONAL MATCH.
- Both stand wherever arithmetic may: in RETURN, WITH, ORDER BY, either side of a comparison and the argument of an aggregate.
- The branches (or arguments) must all be numbers or all be something else; a null literal fits either. A branch may not give a boolean, a boolean property included: return the condition itself for that.
- In a comparison the other side must be of the same kind: a string result is compared with a string literal, parameter or string property, as in `coalesce(c.nickname, c.name) = $name`, and a number result with a number. A string compared with a number is refused, because MySQL would convert the string to a number and answer differently from Cypher.
- A CASE that gives strings cannot take part in arithmetic or in `sum` and `avg`.
- In RETURN and WITH a branch's condition may hold an aggregate directly, as in `CASE WHEN count(*) > 200 THEN 'top' ELSE 'rest' END AS tier`. In WHERE, ORDER BY and the argument of an aggregate it may not: name the aggregate in a WITH and use the name:

```cypher
MATCH (g:goals)-[:rel_goals_team]->(t:teams)
WITH t, count(*) AS n
RETURN t.team_name AS team, CASE WHEN n > 200 THEN 'top' ELSE 'rest' END AS tier
ORDER BY n DESC LIMIT 4
```

- The simple form cannot use `WHEN null`, since nothing equals null; write `CASE WHEN x IS NULL THEN …`.
- Types are those the model declares.

### Scalar functions

```cypher
MATCH (p:po)-[:po2sup]->(s:supplier {supplier_code: $code})
RETURN toUpper(s.supplier_name) AS supplier,
       round(sum(p.actqty) * 100.0 / sum(p.qty), 2) AS received_pct,
       toFloat(sum(p.qty)) AS ordered
```

| Function | Gives |
| --- | --- |
| `round(x)`, `round(x, n)` | x rounded to a whole number or to n decimal places (n an integer literal from 0 to 30), as a number |
| `abs(x)` | The absolute value, of the same type as x |
| `toInteger(x)` | x truncated toward zero, so `toInteger(-4.97)` is `-4` |
| `toFloat(x)` | x as a floating-point number |
| `toUpper(s)`, `toLower(s)` | s in upper or lower case |
| `toString(x)` | x as a string |

- Like CASE and coalesce, they may be written in RETURN, WITH, ORDER BY, either side of a comparison and the argument of an aggregate. `toUpper`, `toLower` and `toString` may also stand on the left of `STARTS WITH`, `ENDS WITH` and `CONTAINS`. None may stand on the left of `IN` or `IS NULL`. An argument may be a property, an aggregate, a computed value or another call.
- `round`, `abs`, `toInteger` and `toFloat` take numbers, and `toUpper` and `toLower` take strings; another type returns 400. Write `toString(x)` first to change the case of a number.
- Numeric columns, including DECIMAL values and `sum()` over them, return JSON numbers with exact decimal digits. Text columns remain strings. Use an exact numeric decoder for values beyond IEEE 754 precision; conversion to binary floating point can lose precision.
- `toInteger` gives an integer, so a division by its result still needs a 1.0 under the rule for dividing two integers.
- Which way a value exactly halfway, such as 2.5, rounds is up to the data source.

### ORDER BY / SKIP / LIMIT

- ORDER BY takes a property, a returned column name, an aggregate or a computed value; `DESC` reverses it.
- A result collapsed by aggregation or `DISTINCT` can only be sorted by a value it returns.
- Without `LIMIT` at most **1000** rows come back, and a result that reaches 1000 carries `limited: true`: more may match. `LIMIT` may not exceed **10000**: a larger one is refused, not quietly reduced. Page with `SKIP n LIMIT m`. Both take an integer or a parameter, as in `SKIP $from LIMIT $size`; the value has to be a non-negative integer, and a bound `LIMIT` meets the same 10000 ceiling.

### UNION / UNION ALL

```cypher
MATCH (o:Order) WHERE o.status = 'open' RETURN o.code AS code, 'open' AS kind
UNION ALL
MATCH (o:Order) WHERE o.amount > 1000 RETURN o.code AS code, 'large' AS kind
```

- Puts the rows of several queries together. `UNION ALL` keeps every row and `UNION` returns repeated rows once; one query does not mix the two.
- Every part returns as many columns, matched by position and named by the first part, so later parts need no `AS`; the first part's names in another order are refused.
- Each part may have its own `ORDER BY`, `SKIP` and `LIMIT`, which apply to that part; a part without `LIMIT` returns at most 1000 rows, and the result carries `limited: true` when it fills them.
- A query has at most 10 parts and returns at most 10000 rows together; the rest is not read and the result carries `limited: true`.
- Parts return values only, not nodes, relationships or `collect`. It works on datasets and indexes too, each part read on its own.

---

## 🔗 WITH: working in stages

WITH has four uses, told apart by what follows it.

### 1. Filtering after aggregating

A WITH after every MATCH works like SQL's GROUP BY with HAVING:

```cypher
MATCH (g:goals)-[:rel_goals_team]->(t:teams)
WITH t, count(*) AS n WHERE n > 200
RETURN t.team_name AS team, n ORDER BY n DESC
```

- Values in a WITH are named with `AS`. A node may be passed on as it is (`WITH t`) and groups by its primary key, so two objects that share a name stay two groups. A node passed on may be returned as it is, as in `WITH p, t, count(g) AS n WHERE n > 1 RETURN p AS source, 'SCORED_FOR' AS relationType, t AS target, n` (see "Derived relationships with evidence").
- In the WITH's WHERE, a condition on grouping keys filters rows before grouping, and one on aggregates is tested per group.
- `min` and `max` give a value of the property's own type, so the `min` or `max` of a date or a string compares too, dates by time: `WITH o, max(s.ship_date) AS last WHERE last > o.due_date`. `sum` and `avg` take numbers only.
- **WITHs may be chained.** Later ones compute from the names before them, or aggregate them again, each with its own WHERE:

```cypher
MATCH (p:产品 {material_number: '382-000005'})-[:产品关联产品bom]->(b:产品BOM)
      -[:产品bom关联物料]->(m:物料)-[:物料关联库存]->(i:库存)
WHERE b.alt_priority = 0 AND i.stock_status = '可用'
WITH m.material_code AS code, b.standard_usage AS usage, sum(i.available_inventory_qty) AS stock
WITH code, usage * 50 AS required, stock - usage * 50 AS shortage
WHERE shortage < 0
RETURN code, required, shortage ORDER BY shortage
```

- **Collecting and counting**: `collect([DISTINCT] x.p) AS s` in a WITH is read only as `size(s)`, the number of values collected (nulls are skipped).
- **Aggregating groups again**: after an aggregating WITH, RETURN or the next WITH may aggregate the values it computed. The other returned columns are the grouping keys of this second level; with aggregates alone the result is one row. For example, count each player's goals, then average them per team:

```cypher
MATCH (p:players)<-[:rel_goals_player]-(g:goals)-[:rel_goals_team]->(t:teams)
WITH t.team_name AS team, p, count(g) AS n
RETURN team, count(*) AS scorers, round(avg(n), 2) AS mean, sum(CASE WHEN n >= 10 THEN 1 ELSE 0 END) AS top_scorers
ORDER BY mean DESC LIMIT 5
```

- The second level reads only the values the WITH before it named and the properties of the nodes it passed on. It cannot return a whole node: return the node's properties.


```cypher
WITH ['382-000005', 'P61-000351', 'U00-000151'] AS products
MATCH (p:产品)-[:产品关联产品bom]->(b:产品BOM)-[:产品bom关联物料]->(m:物料)
WHERE p.material_number IN products AND b.alt_priority = 0
WITH m.material_code AS code, collect(DISTINCT p.material_number) AS used_by
WHERE size(used_by) = 3
RETURN count(*) AS common_materials
```

- **Keeping the first few rows**: a WITH may take `ORDER BY … LIMIT n`, with SKIP if needed, and what follows (WHERE, aggregates, MATCH) sees only the rows kept, as in `WITH t, count(*) AS n ORDER BY n DESC LIMIT 3 RETURN sum(n) AS total`.
- `WITH DISTINCT a.x AS x, b.y AS y` passes each combination on once.

### 2. Filtering by an earlier stage's values (semi-join)

The first stage produces values, and the second keeps the rows whose value is among them:

```cypher
MATCH (g:goals) WHERE g.own_goal = '1'
WITH DISTINCT g.team_id AS tid
MATCH (t:teams) WHERE t.team_id = tid
RETURN count(*) AS teams_with_own_goal
```

A list works too: `WITH collect(b.material_code) AS codes MATCH (m:物料) WHERE m.material_code IN codes`.

- Each row of the second stage is kept **once** if its value is among the first stage's, however often the first stage produced it.
- This WITH holds one item. Without DISTINCT, RETURN must be DISTINCT and may not aggregate.
- `v` is used only with `=` and `s` only with `IN`, each as a condition of its own at the top of WHERE, not under OR or NOT. `v` may also stand in an inline property map: `{q: v}`.

### 3. Comparing two collected lists

Each of two stages collects a list, and RETURN gives the size of each and the number of elements they share:

```cypher
MATCH (p1:产品 {material_number: 'P61-000351'})-[:产品关联产品bom]->(b1:产品BOM)-[:产品bom关联物料]->(m1:物料)
WHERE b1.alt_priority = 0
WITH collect(DISTINCT m1.material_code) AS codes1
MATCH (p2:产品 {material_number: 'U00-000151'})-[:产品关联产品bom]->(b2:产品BOM)-[:产品bom关联物料]->(m2:物料)
WHERE b2.alt_priority = 0
WITH codes1, collect(DISTINCT m2.material_code) AS codes2
RETURN size([x IN codes1 WHERE x IN codes2]) AS common, size(codes1) AS n1, size(codes2) AS n2
```

- Each WITH collects one property, `collect([DISTINCT] x.p) AS name`, and the second passes the first list on unchanged. Neither WITH takes a WHERE, and the second MATCH may not use the first list.
- RETURN gives sizes only: `size(a)`, `size(b)` and the shared count `size([x IN a WHERE x IN b])` (or `[x IN b WHERE x IN a]`), as one row.
- A list collected without DISTINCT keeps its repeats, and the shared count counts the filtered list's repeats, as Cypher does; counting both ways round therefore needs DISTINCT on both lists.
- When the second MATCH finds nothing there is no row; when the first finds nothing there is one row, with the first list's size and the shared count at 0.
- The lists themselves cannot be returned. To list the shared values, share a node in one MATCH, as under MATCH above ("To compare two sets").

### 4. Passing nodes or values on to the next MATCH

A WITH passes nodes on, with values computed for them, and the next MATCH carries on from those nodes, so it can aggregate a second time:

```cypher
MATCH (p:players)<-[:rel_goals_player]-(g:goals)
WITH p, count(g) AS total WHERE total >= 10
MATCH (p)<-[:rel_goals_player]-(g2:goals)-[:rel_goals_team]->(t:teams)
RETURN p.family_name AS name, t.team_name AS team, count(g2) AS n, total
ORDER BY total DESC, name, team
```

- In the next MATCH a node passed on may be written without its label (`(p)`) and is matched up by its primary key. Each row the WITH passes on meets the rows the next MATCH finds for its nodes; a node the next MATCH finds nothing for drops out.
- The values the WITH named (`total` here) may be returned, sorted by and computed with in RETURN and ORDER BY, as in `count(g2) * 1.0 / total AS share`. When the query aggregates, a value used in an expression or in ORDER BY must also be returned as a column of its own (`RETURN ..., total, count(g2) * 1.0 / total AS share`), so it is a grouping key.
- The next MATCH's WHERE may compare a property with them, as in `g2.minute_regulation > total`, under OR and NOT too. The value stands alone on its side of the comparison: no arithmetic over it there and no `IN total`; compute what you need in the WITH and pass that on, as in `WITH max(o.placed_at) - duration({days: 7}) AS since MATCH (o2:Order) WHERE o2.placed_at >= since` for the last seven days. A condition on these values alone belongs in the WITH's own WHERE.
- Every node passed on must be used in the next MATCH, and none may be passed on beside a `collect` list. A node may be renamed (`WITH p AS q`); only the new name is visible afterwards.
- The next MATCH may be OPTIONAL MATCH, which keeps the nodes it finds nothing for. A node that itself came from an OPTIONAL MATCH, and so may be null, cannot be passed on to another one.
- Another WITH and MATCH may follow the second MATCH, stage after stage.
- To let only the first few into the next stage, write `WITH p, count(g) AS total ORDER BY total DESC LIMIT 10 MATCH (p)…`. An ORDER BY without LIMIT would not change what the next stage finds and is refused: sort in RETURN.
- A WITH that does not aggregate (`WITH p`) passes each node on once per row the first stage matched, which multiplies what the next MATCH counts; to pass each node on once, write `WITH DISTINCT p`, or aggregate in the WITH, as in `WITH p, count(*) AS n`.
- RETURN may return the next MATCH's nodes and those passed on, which draws a derived relationship carrying values: `RETURN p AS source, 'SCORED_FOR' AS relationType, t AS target, count(g2) AS n, total`.

A WITH may also pass on values without any node, to compare with an overall average for example:

```cypher
MATCH (o:Order)
WITH avg(o.amount) AS mean
MATCH (o2:Order) WHERE o2.amount > mean
RETURN o2.order_no AS order_no, o2.amount AS amount, mean
```

- When only aggregates are passed on, the first stage is one row, and every row of the next MATCH carries it.
- With a grouping key beside them (`WITH o.region AS region, avg(o.amount) AS mean`) the first stage has several rows, so tie the next MATCH to them by equality (`WHERE o2.region = region AND o2.amount > mean`). When neither side has a condition and nothing ties them, the query is refused, since every row would be paired with every other.
- After a WITH that passes on values only, the next clause must be MATCH, not OPTIONAL MATCH.
- A single property or a single `collect` list is the second use above and follows its rules.

### Naming constants up front

Each use may open with a WITH that names literals, lists or parameters, which the conditions of the following MATCH use by name (see the totals example above).

### What WITH still refuses

- `WITH *`;
- SKIP without LIMIT on a WITH, and, before a MATCH, ORDER BY without LIMIT;
- OPTIONAL MATCH right after a WITH that passes on no node;
- an aggregate inside an aggregate (`sum(count(*))`): name the inner one in a WITH first;
- returning a list a WITH collected, or passing it on to the next MATCH beside other values.

---

## 🕸️ Returning nodes and relationships

RETURN may return nodes, relationships, `collect(...)` and maps `{k: v}`:

```cypher
MATCH (g:goals)-[:rel_goals_team]->(t:teams)
RETURN t AS team, count(*) AS n ORDER BY n DESC LIMIT 3
```

With `"object_properties": {"t": ["team_name"]}` in the request, each node carries the team name:

```json
{"kind": "object", "network_id": "worldcup_vega_catalog_bkn", "branch": "main",
 "object_type_id": "teams",
 "key": {"key_id": {"type": "integer", "value": "9"}},
 "properties": {"team_name": "Brazil"}}
```

- **A node** is its object type and full primary key. Key values are exact text with their declared type; integers are strings too.
- **A relationship** is its relation type, the identities of its two ends, and the `basis` that joined them (key names and values). Relationships have no properties of their own: `r.x` is refused.
- Nodes and relationships group by identity, so `RETURN t, count(*)` counts per object.
- The response also carries `value_types` (each column's type) and `execution` (`match_rows`, `match_complete`, `conclusions_limited`).

### Derived relationships with evidence

The columns `source`, `relationType` and `target`, with `collect` for evidence, express a relationship that a path implies but the model does not register:

```cypher
MATCH (p:产品)-[:产品关联产品bom]->(b:产品BOM)-[:产品bom关联物料]->(m:物料)
WHERE p.material_number = 'U00-000151'
RETURN p AS source, 'USES' AS relationType, m AS target, collect({bom: b}) AS evidence
LIMIT 3
```

- With `collect`, each row is a conclusion: the values beside `collect`. LIMIT counts conclusions, and every matched row of each conclusion is collected.
- Evidence reaching 10000 rows fails the whole query (`ReadBudgetExceeded`) rather than returning part of it; add conditions or lower LIMIT.
- Graph values cannot be sorted or made DISTINCT; `collect` cannot be mixed with other aggregates; beside `collect` only nodes, relationships, properties and constants may be returned, and sorting is by the alias of a returned property.

### Value nodes: grouping by a property

One of a derived relationship's `source` and `target` may be a value (a string, number or boolean) rather than a node:

```cypher
MATCH (m:matches)-[:rel_matches_home_team]->(h:teams)
WHERE m.tournament_id = 'WC-2022' AND m.knockout_stage = 1
RETURN h AS source, 'HOME_RESULT' AS relationType,
       CASE WHEN m.home_team_win = 1 THEN 'won' ELSE 'not won' END AS target,
       m.score AS score
```

- The query runs as any other and the `target` column is a string; Studio's Cypher query page and the graph explorer draw it as a hollow dashed **value node**.
- The same value under the same `relationType` is one node, so objects group by that value: above, every home team that won joins `won`. The same value under another `relationType` is another node.
- A value node is not an instance: it has no key or properties, cannot be expanded and cannot be looked up by id.
- A row whose two ends are both values, or whose value is empty or longer than 200 characters, draws no edge and stays in the table.
- The row's other scalar columns, such as `score` above, hang on the edge, as on any derived relationship.

---

## 🗂️ Object types on datasets and indexes

Object and relation types can use saved query or composite logical views backed by physical SQL tables in the same Catalog. On the SQL execution path, Cypher reads the SQL source without a local index.

When an object type is bound to a resource outside a SQL data source, such as a dataset, an OpenSearch index or an HTTP API resource, or when a query reads object types from more than one data source, the query cannot become one SQL statement. It is read table by table through the resource data API and joined instead. Nothing changes for the caller; the path is chosen automatically.

Only the basic forms are available there:

| Form | On datasets and indexes |
| --- | --- |
| MATCH, multi-hop relationships, OPTIONAL MATCH | Yes |
| A relationship of several relation types, `-[:A|B]->` | Yes |
| Relations that link their ends through a link table, common in networks built from a knowledge base | Yes in MATCH; no in OPTIONAL MATCH, refused naming the relation type |
| WHERE conditions (comparisons, IN, string matching, IS NULL, arithmetic) | Yes |
| Returning properties, aggregates (count, sum, avg, min, max), ORDER BY / SKIP / LIMIT | Yes |
| WITH to filter after aggregating or by an earlier stage's values (semi-join) | Yes |
| Date arithmetic and `.year`, `.month`, `.day` | Yes |
| `toUpper`, `toLower` and `toString` over a string property (`toString` over an integer too) | Yes |
| CASE, coalesce, the other scalar functions such as round | No |
| Aggregating groups again, going on from the rows a WITH's LIMIT kept, comparing two lists, passing nodes or several values on to the next MATCH | No |
| Returning nodes, relationships and derived relationships | Yes, drawn as on SQL sources |
| `collect` | No |

- A form that is not available returns 400, naming what cannot be used. explain only compiles and cannot see where an object type's data lives, so this refusal comes when the query runs.
- A data source can keep a field readable but not filterable, such as a JSON field in a knowledge base, marked `filterable: false` in the object type detail and in search_schema. A WHERE, inline or OPTIONAL MATCH condition on it that reads that node alone returns 400 `Unsupported` naming the property, before any data is read, whatever it is written with: `=`, `IN`, `STARTS WITH`, `ENDS WITH`, a date, arithmetic, or another property of the same node alike. A condition that also reads another node, such as `a.amount < b.amount`, is evaluated here once both are read and is not refused. Returning it and filtering on other properties are unaffected, so to compare its values, return them and compare. A relation type whose key fields cannot be filtered on, common on API resources, is not refused: the object type at the other end is read whole, under its own conditions, and the rows are matched on the key here, which reads more data.
- Reading table by table and joining is slower than SQL; a query that reads more than the limit or runs out of time returns 400 `ReadBudgetExceeded`. Past the limit, the error names the object type to narrow with conditions.
- An HTTP API resource is read in the pages its paging rule allows, none larger than its page maximum, or all at once when it has no paging rule. An API does not sort on request, so a query with ORDER BY reads every matching row, within the same limit, and sorts them here; with LIMIT and no ORDER BY, reading stops once SKIP + LIMIT rows are in. A resource whose data you may query but whose definition you may not view (`view_detail`) could be an API resource, so ORDER BY over it is applied the same way.
- Only relation types join by key here. Two nodes connected only by an equality such as `a.code = b.code` are read in full, combined pairwise and then filtered, which easily exceeds the limit; use a relation type where there is one. explain gives no warning for this.

---

## 🧮 Logic properties are Cypher

A logic property is one read-only Cypher statement on an object type, available in every edition and evaluated without Execution Factory. In JSON it is `type: "cypher"` with `data_source: {"type": "cypher", "statement": "..."}`; in a `.bkn` file the Source table has `Source Type` `cypher` and a `**Statement**` label followed by one fenced `cypher` block.

- The statement starts from the current instance by its primary key: bind `$id`, or one parameter per key for a composite key, with `value_from: property`.
- Other `$name` values come from `parameters` (`property`, `input` or `const`); every parameter must be used and every `$name` bound.
- It returns exactly one column and at most one row, a scalar. No row is null; more than one row is an error.
- Permissions follow the knowledge network authorization, as in run_cypher: the caller needs knowledge-network access to the object types and properties involved; when the caller holds no grant on the underlying resource, the network's proxy reads it.
- The retired `tool` source is rejected on save and import.

```cypher
MATCH (o:order {order_no: $id})-[:order_has_item]->(i:order_item)
WHERE i.status = $status
RETURN sum(i.amount) AS total
```

---

## ⛔ Not supported

| Construct | Instead |
| --- | --- |
| `LIKE` | Use `CONTAINS`, `STARTS WITH` or `ENDS WITH` |
| `GROUP BY` | Leave it out: aggregation groups by the other returned columns |
| Variable-length paths `[:R*1..3]`, path variables `p = ...` | Write each length as a fixed path |
| `UNWIND`, indexing `xs[0]`; list comprehensions `[x IN … WHERE …]` outside the `size(...)` that compares two lists | Count what two lists share with `size([x IN a WHERE x IN b])`; to list the shared values, share a node in one MATCH |
| Function calls other than the date functions (and `duration` in date arithmetic), `coalesce()`, the scalar functions such as `round()`, `size()` (on a list a WITH collected) and the aggregates, such as `sqrt()`, `trim()` or `substring()` | Not supported yet |
| `year(o.placed_at)`, `month(…)`, or `date(o.placed_at)` over a property | Write `o.placed_at.year` and `o.placed_at.month`; to filter by one day, `o.placed_at >= date('2026-08-13') AND o.placed_at < date('2026-08-14')` |
| `XOR`, exponentiation `^` | Rewrite with AND / OR / NOT; multiply out |
| Relationship properties `r.x` | Relationships have none; read the end nodes' properties |
| `CREATE`, `MERGE`, `SET`, `DELETE`, `REMOVE`, `CALL` | The interface is read-only and runs no procedures |

---

## 🔐 Permissions

- Each object type and relation type the query reads needs `query_data`; a network-wide grant covers them.
- Every property the query names (in RETURN, WHERE, ORDER BY, an aggregate or an inline map) needs the caller's access level `full`, with one exception:
  - a property at level `none` does not exist for the caller, so naming it reads as an unknown property, exactly like a misspelt one;
  - a property at level `schema` (structure only) is refused with 403 `PropertyForbidden`, naming it;
  - a property at level `masked` (column masking) can be returned directly in RETURN (aliased or not); its values are masked with the property's mask rule, as an object query masks them, and a value the rule cannot mask is left out of its row. Filtering, sorting (by its alias too), aggregating, grouping, DISTINCT, an expression or function, WITH, UNION or a semi-join on it, or a property with no usable mask rule, is refused with the same 403 `PropertyForbidden`.
- Row filters are compiled into the SQL, including the first stage of a semi-join.
- An object type the caller may not query is absent from the model the query compiles against, so naming it reads as an unknown label. The interface cannot be used to find out what a model contains.
- The generated SQL is never returned: it names physical tables and columns.

---

## ❗ Error codes

| HTTP | error_code | Meaning |
| --- | --- | --- |
| 400 | `BknBackend.Cypher.SyntaxError` | Could not be parsed |
| 400 | `BknBackend.Cypher.Unsupported` | Valid openCypher outside the supported subset, two parts of the pattern neither connected nor narrowed by any condition, or a condition on a property a dataset or index cannot filter on |
| 400 | `BknBackend.Cypher.InvalidQuery` | Does not match the model: an unknown label or property, a type mismatch, ...; or a property the query reads maps to a field its data resource no longer has (`metadata.stale_mappings` lists them; map them again in the object type) |
| 400 | `BknBackend.Cypher.LimitExceeded` | `LIMIT` above 10000 |
| 400 | `BknBackend.Cypher.InvalidParameter` | Empty or oversized query, an invalid parameter, a condition or ORDER BY sort the data source of a dataset, an index, an API or another resource rejected (`error_details` says whether to check WHERE or ORDER BY), or a compiled statement the data source rejected |
| 400 | `BknBackend.Cypher.ReadBudgetExceeded` | The evidence a `collect` reads reaches 10000 rows, or a query on datasets or indexes reads more than the limit or runs out of time |
| 403 | `BknBackend.Cypher.PropertyForbidden` | Names a structure-only property, or uses a masked one other than by returning it |
| 403 | `BknBackend.Cypher.Forbidden` | The data source refused a resource the query reads, and the network's proxy account could not be used |
| 500 | `BknBackend.Cypher.QueryFailed` | The compiled statement failed to run; or the data source of a dataset, an index, an API or another resource rejected a read that carried neither a condition nor the query's ORDER BY, which the query cannot fix: `error_details` names the object type, and an administrator needs to check the data resource bound to it; or an HTTP API resource refused the page size Cypher read it with, and reading it again once by its own paging rule was not possible (the page carried the query's ORDER BY) or was refused too: `metadata.reason` is `paging_rejected`, `error_details` names the object type, and the resource's paging settings (page maximum and default) need an administrator's check, not WHERE, ORDER BY or LIMIT |

Context Loader returns these errors as bkn-backend sent them (HTTP status, `error_code`, `description`, `error_details`, `metadata`), for REST and MCP alike. Only a failed connection, a timeout, or a response that is not a standard error is reported as `agentRetrieval.<status>.CommonExternalServerError`.

`error_details` carries the compiler's message, with the line and column of the construct and usually a suggested rewrite.

---

## 📚 References

- API definition: [`docs/api/bkn/cypher-queries.yaml`](../../../docs/api/bkn/cypher-queries.yaml)
- MCP tool definition: [`docs/api/context-loader/cypher.yaml`](../../../docs/api/context-loader/cypher.yaml)
- Grammar (openCypher M19): [`adp/bkn/bkn-backend/server/logics/cypher/parser/`](../../../adp/bkn/bkn-backend/server/logics/cypher/parser/README.md)
- openCypher specification: <https://opencypher.org/resources/>
