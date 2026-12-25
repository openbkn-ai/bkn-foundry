// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"strings"
	"testing"
)

// stageCases are WITHs with the statement each becomes. A clause that needs the
// finished rows of a WITH -- one that aggregates them again, or reads only the
// ones LIMIT kept -- reads them from a derived table; everything else still
// folds into the query the WITH belongs to.
var stageCases = []struct {
	name  string
	query string
	want  string
}{
	{
		name: "RETURN groups a WITH's groups again",
		query: "MATCH (o:Order) WITH o.region AS r, o.customer_code AS c, sum(o.amount) AS total " +
			"RETURN r, avg(total) AS mean, count(*) AS customers ORDER BY mean DESC",
		want: "SELECT w.`r` AS `r`, AVG(w.`total`) AS `mean`, COUNT(*) AS `customers` FROM " +
			"(SELECT t0.`f_region` AS `r`, SUM(t0.`f_amount`) AS `total` FROM {{res_order}} t0 " +
			"GROUP BY t0.`f_region`, t0.`f_cust`) w GROUP BY w.`r` ORDER BY `mean` DESC",
	},
	{
		name: "computed totals, rounded and conditional",
		query: "MATCH (o:Order) WITH o.customer_code AS c, count(*) AS n " +
			"RETURN round(avg(n), 2) AS mean, sum(CASE WHEN n > 1 THEN 1 ELSE 0 END) AS repeated",
		want: "SELECT (ROUND(AVG(w.`n`), 2) + 0E0) AS `mean`, SUM(CASE WHEN w.`n` > 1 THEN 1 ELSE 0 END) AS `repeated` FROM " +
			"(SELECT COUNT(*) AS `n` FROM {{res_order}} t0 GROUP BY t0.`f_cust`) w",
	},
	{
		name: "a second WITH aggregates the groups of the first",
		query: "MATCH (o:Order) WITH o.region AS r, o.customer_code AS c, count(*) AS n " +
			"WITH r, max(n) AS top WHERE top > 1 RETURN r, top",
		want: "SELECT w.`r` AS `r`, MAX(w.`n`) AS `top` FROM (SELECT t0.`f_region` AS `r`, COUNT(*) AS `n` " +
			"FROM {{res_order}} t0 GROUP BY t0.`f_region`, t0.`f_cust`) w GROUP BY w.`r` HAVING MAX(w.`n`) > 1",
	},
	{
		name:  "grouping by a computed value",
		query: "MATCH (o:Order) WITH CASE WHEN o.amount > 40 THEN 'large' ELSE 'small' END AS size, count(*) AS n RETURN size, n ORDER BY n",
		want: "SELECT w.`size` AS `size`, w.`n` AS `n` FROM (SELECT CASE WHEN t0.`f_amount` > 40 THEN 'large' ELSE 'small' END AS `size`, " +
			"COUNT(*) AS `n` FROM {{res_order}} t0 GROUP BY CASE WHEN t0.`f_amount` > 40 THEN 'large' ELSE 'small' END) w ORDER BY `n`",
	},
	{
		name:  "a WITH that only names values, aggregated by RETURN, stays one query",
		query: "MATCH (o:Order) WITH o.region AS r, o.amount * 2 AS doubled RETURN r, sum(doubled) AS s",
		want:  "SELECT t0.`f_region` AS `r`, SUM(t0.`f_amount` * 2) AS `s` FROM {{res_order}} t0 GROUP BY t0.`f_region`",
	},
	{
		name:  "WITH DISTINCT groups by what it names",
		query: "MATCH (o:Order) WITH DISTINCT o.region AS r, o.customer_code AS c RETURN r, count(*) AS n",
		want: "SELECT w.`r` AS `r`, COUNT(*) AS `n` FROM (SELECT t0.`f_region` AS `r` FROM {{res_order}} t0 " +
			"GROUP BY t0.`f_region`, t0.`f_cust`) w GROUP BY w.`r`",
	},
	{
		name:  "ORDER BY and LIMIT on the last WITH stay one query",
		query: "MATCH (o:Order) WITH o.region AS r, count(*) AS n ORDER BY n DESC LIMIT 2 RETURN r, n",
		want:  "SELECT t0.`f_region` AS `r`, COUNT(*) AS `n` FROM {{res_order}} t0 GROUP BY t0.`f_region` ORDER BY COUNT(*) DESC LIMIT 2",
	},
	{
		name:  "RETURN aggregates only the rows LIMIT kept",
		query: "MATCH (o:Order) WITH o.region AS r, count(*) AS n ORDER BY n DESC LIMIT 2 RETURN sum(n) AS s",
		want: "SELECT SUM(w.`n`) AS `s` FROM (SELECT COUNT(*) AS `n` FROM {{res_order}} t0 " +
			"GROUP BY t0.`f_region` ORDER BY COUNT(*) DESC LIMIT 2) w",
	},
	{
		name:  "a WHERE after LIMIT tests only the rows it kept, in their order",
		query: "MATCH (o:Order) WITH o.region AS r, count(*) AS n ORDER BY n DESC LIMIT 2 WHERE n > 1 RETURN r",
		want: "SELECT w.`r` AS `r` FROM (SELECT t0.`f_region` AS `r`, COUNT(*) AS `n`, COUNT(*) AS `_sort_0` FROM {{res_order}} t0 " +
			"GROUP BY t0.`f_region` ORDER BY COUNT(*) DESC LIMIT 2) w WHERE w.`n` > 1 ORDER BY w.`_sort_0` DESC",
	},
	{
		name: "a node passed on, its properties read and itself counted, after aggregating again",
		query: "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, count(o) AS n WHERE n > 1 " +
			"RETURN c.region AS region, count(c) AS customers, count(DISTINCT c.name) AS names",
		want: "SELECT w.`c.region` AS `region`, COUNT(w.`_key_0_0`) AS `customers`, COUNT(DISTINCT w.`c.name`) AS `names` FROM " +
			"(SELECT t1.`f_region` AS `c.region`, t1.`f_name` AS `c.name`, t1.`f_code` AS `_key_0_0`, t1.`f_region` AS `_key_0_1` " +
			"FROM {{res_order}} t0 JOIN {{res_customer}} t1 ON t0.`f_cust` = t1.`f_code` AND t0.`f_region` = t1.`f_region` " +
			"GROUP BY t1.`f_code`, t1.`f_region`, t1.`f_name` HAVING COUNT(t0.`f_id`) > 1) w GROUP BY w.`c.region`",
	},
	{
		name: "LIMIT on a WITH before MATCH keeps its rows",
		query: "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, count(o) AS n ORDER BY n DESC LIMIT 1 " +
			"MATCH (o2:Order)-[:PLACED_BY]->(c) RETURN o2.id AS id, n",
		want: "SELECT t0.`f_id` AS `id`, w.`n` AS `n` FROM {{res_order}} t0 " +
			"JOIN {{res_customer}} t1 ON t0.`f_cust` = t1.`f_code` AND t0.`f_region` = t1.`f_region` " +
			"JOIN (SELECT COUNT(t0.`f_id`) AS `n`, t1.`f_code` AS `_key_0_0`, t1.`f_region` AS `_key_0_1` " +
			"FROM {{res_order}} t0 JOIN {{res_customer}} t1 ON t0.`f_cust` = t1.`f_code` AND t0.`f_region` = t1.`f_region` " +
			"GROUP BY t1.`f_code`, t1.`f_region` ORDER BY COUNT(t0.`f_id`) DESC LIMIT 1) w " +
			"ON t1.`f_code` = w.`_key_0_0` AND t1.`f_region` = w.`_key_0_1`",
	},
	{
		name: "a WITH after the MATCH that follows a WITH",
		query: "MATCH (o:Order) WITH avg(o.amount) AS mean MATCH (o2:Order) WHERE o2.amount > mean " +
			"WITH o2.region AS r, count(*) AS n, mean WHERE n > 1 RETURN r, n, mean",
		want: "SELECT t0.`f_region` AS `r`, COUNT(*) AS `n`, w.`mean` AS `mean` FROM {{res_order}} t0 " +
			"CROSS JOIN (SELECT AVG(t0.`f_amount`) AS `mean` FROM {{res_order}} t0) w WHERE t0.`f_amount` > w.`mean` " +
			"GROUP BY t0.`f_region`, w.`mean` HAVING COUNT(*) > 1",
	},
	{
		name: "MATCH after a second WITH, and a node passed through both",
		query: "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, count(o) AS n " +
			"WITH c, n WHERE n > 1 MATCH (o2:Order)-[:PLACED_BY]->(c) RETURN c.name AS name, n, o2.id AS id",
		want: "SELECT t1.`f_name` AS `name`, w.`n` AS `n`, t0.`f_id` AS `id` FROM {{res_order}} t0 " +
			"JOIN {{res_customer}} t1 ON t0.`f_cust` = t1.`f_code` AND t0.`f_region` = t1.`f_region` " +
			"JOIN (SELECT COUNT(t0.`f_id`) AS `n`, t1.`f_code` AS `_key_0_0`, t1.`f_region` AS `_key_0_1` " +
			"FROM {{res_order}} t0 JOIN {{res_customer}} t1 ON t0.`f_cust` = t1.`f_code` AND t0.`f_region` = t1.`f_region` " +
			"GROUP BY t1.`f_code`, t1.`f_region` HAVING COUNT(t0.`f_id`) > 1) w " +
			"ON t1.`f_code` = w.`_key_0_0` AND t1.`f_region` = w.`_key_0_1`",
	},
	{
		name: "a node keeps its new name in the next MATCH",
		query: "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c AS k, count(o) AS n " +
			"MATCH (o2:Order)-[:PLACED_BY]->(k) RETURN k.name AS name, n",
		want: "SELECT t1.`f_name` AS `name`, w.`n` AS `n` FROM {{res_order}} t0 " +
			"JOIN {{res_customer}} t1 ON t0.`f_cust` = t1.`f_code` AND t0.`f_region` = t1.`f_region` " +
			"JOIN (SELECT COUNT(t0.`f_id`) AS `n`, t1.`f_code` AS `_key_0_0`, t1.`f_region` AS `_key_0_1` " +
			"FROM {{res_order}} t0 JOIN {{res_customer}} t1 ON t0.`f_cust` = t1.`f_code` AND t0.`f_region` = t1.`f_region` " +
			"GROUP BY t1.`f_code`, t1.`f_region`) w ON t1.`f_code` = w.`_key_0_0` AND t1.`f_region` = w.`_key_0_1`",
	},
	{
		name:  "a shifted date is passed on as the date it starts from",
		query: "MATCH (o:Order) WITH o.region AS r, max(o.placed_at) + duration({days: 7}) AS due RETURN min(due) AS first",
		want: "SELECT MIN(w.`due`) AS `first` FROM (SELECT MAX(t0.`f_placed`) AS `due` FROM {{res_order}} t0 " +
			"GROUP BY t0.`f_region`) w",
	},
	{
		name:  "counting the rows of a WITH that reads nothing of them",
		query: "MATCH (o:Order) WITH o LIMIT 3 RETURN count(*) AS n",
		want:  "SELECT COUNT(*) AS `n` FROM (SELECT 1 AS `group_rows` FROM {{res_order}} t0 LIMIT 3) w",
	},
	{
		name:  "a second LIMIT cuts what the first kept",
		query: "MATCH (o:Order) WITH o.region AS r, count(*) AS n ORDER BY n DESC LIMIT 5 RETURN r, n ORDER BY r LIMIT 2",
		want: "SELECT w.`r` AS `r`, w.`n` AS `n` FROM (SELECT t0.`f_region` AS `r`, COUNT(*) AS `n` FROM {{res_order}} t0 " +
			"GROUP BY t0.`f_region` ORDER BY COUNT(*) DESC LIMIT 5) w ORDER BY `r` LIMIT 2",
	},
	{
		name:  "a condition named by a WITH is grouped by",
		query: "MATCH (o:Order) WITH o.region AS r, count(*) AS n WITH n > 1 AS repeated, r RETURN repeated, count(*) AS regions",
		want: "SELECT w.`repeated` AS `repeated`, COUNT(*) AS `regions` FROM (SELECT CASE WHEN COUNT(*) > 1 THEN 1 " +
			"WHEN NOT (COUNT(*) > 1) THEN 0 END AS `repeated` FROM {{res_order}} t0 GROUP BY t0.`f_region`) w GROUP BY w.`repeated`",
	},
	{
		name:  "a text aggregate a WITH named, inside CASE",
		query: "MATCH (c:Customer) WITH c.region AS r, count(*) AS n, min(c.name) AS nm RETURN r, CASE WHEN n = 1 THEN nm ELSE '1' END AS v",
		want: "SELECT t0.`f_region` AS `r`, CASE WHEN COUNT(*) = 1 THEN MIN(t0.`f_name`) ELSE '1' END AS `v` " +
			"FROM {{res_customer}} t0 GROUP BY t0.`f_region`",
	},
	{
		name:  "a CASE that tests an aggregate, without a WITH",
		query: "MATCH (c:Customer) RETURN c.region AS r, CASE WHEN count(*) = 1 THEN min(c.name) ELSE '1' END AS v",
		want: "SELECT t0.`f_region` AS `r`, CASE WHEN COUNT(*) = 1 THEN MIN(t0.`f_name`) ELSE '1' END AS `v` " +
			"FROM {{res_customer}} t0 GROUP BY t0.`f_region`",
	},
	{
		name:  "a CASE that tests an aggregate, named by a WITH and grouped by again",
		query: "MATCH (o:Order) WITH o.region AS r, CASE WHEN count(*) > 1 THEN 'many' ELSE 'one' END AS v RETURN v, count(*) AS n",
		want: "SELECT w.`v` AS `v`, COUNT(*) AS `n` FROM (SELECT CASE WHEN COUNT(*) > 1 THEN 'many' ELSE 'one' END AS `v` " +
			"FROM {{res_order}} t0 GROUP BY t0.`f_region`) w GROUP BY w.`v`",
	},
	{
		name:  "a condition over an aggregate, named by a WITH",
		query: "MATCH (o:Order) WITH o.region AS r, count(*) > 1 AS repeated RETURN r, repeated",
		want: "SELECT t0.`f_region` AS `r`, CASE WHEN COUNT(*) > 1 THEN 1 WHEN NOT (COUNT(*) > 1) THEN 0 END AS `repeated` " +
			"FROM {{res_order}} t0 GROUP BY t0.`f_region`",
	},
	{
		name:  "a condition over an aggregate, without a WITH",
		query: "MATCH (o:Order) RETURN o.region AS r, count(*) > 1 AS repeated",
		want: "SELECT t0.`f_region` AS `r`, CASE WHEN COUNT(*) > 1 THEN 1 WHEN NOT (COUNT(*) > 1) THEN 0 END AS `repeated` " +
			"FROM {{res_order}} t0 GROUP BY t0.`f_region`",
	},
	{
		name:  "the first of a text aggregate that has a value",
		query: "MATCH (c:Customer) RETURN c.region AS r, coalesce(min(c.name), 'none') AS v",
		want:  "SELECT t0.`f_region` AS `r`, COALESCE(MIN(t0.`f_name`), 'none') AS `v` FROM {{res_customer}} t0 GROUP BY t0.`f_region`",
	},
}

func TestWithStagesGenerate(t *testing.T) {
	for _, tc := range stageCases {
		t.Run(tc.name, func(t *testing.T) {
			sql, err := compileWithClause(t, tc.query)
			if err != nil {
				t.Fatalf("%s: %v", tc.query, err)
			}
			if sql != tc.want {
				t.Errorf("SQL =\n%s\nwant\n%s", sql, tc.want)
			}
		})
	}
}

func TestWithStagesRefuse(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"MATCH (o:Order) WITH o.region AS r, count(*) AS n RETURN r, sum(count(*)) AS s", "an aggregate inside an aggregate"},
		{"MATCH (o:Order) WITH o.region AS r, count(*) AS n RETURN r, sum(1) AS s", "an aggregate over a constant"},
		{"MATCH (o:Order) WITH o.region AS r, count(*) AS n WHERE count(*) > 1 RETURN r", "an aggregate in the WHERE of a WITH"},
		{"MATCH (o:Order) WITH avg(o.amount) AS mean MATCH (o2:Order) WHERE o2.amount > mean * 2 RETURN o2.id",
			"WITH max(n.property) * 2 AS top MATCH (m:Label) WHERE m.property > top"},
		{"MATCH (o:Order) WHERE count(*) > 1 RETURN o.id", "WITH o, count(*) AS v WHERE v > o.property"},
		{"MATCH (o:Order) WHERE sum(o.amount) > 1 RETURN o.id", "WITH o, sum(...) AS v WHERE v > o.property"},
		{"MATCH (o:Order) WITH o.region AS r, count(*) AS n RETURN r, collect(n) AS list", "collect in a RETURN that follows MATCH"},
		{"MATCH (o:Order) WITH o.region AS r, count(*) AS n RETURN r ORDER BY sum(n)", "needs the query to return an aggregate too"},
		{"MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, count(o) AS n LIMIT 3 RETURN c ORDER BY n", "returning a whole node"},
		{"MATCH (o:Order) WITH o.region AS r, count(*) AS n LIMIT 3 WHERE r = 5.5 AND n.x > 1 RETURN r", "a property of a value"},
		{"MATCH (o:Order) WITH o.region AS r, count(*) AS n RETURN sum(r) + 1 AS s", "over string"},
		{"MATCH (o:Order) WITH o.region AS r, count(*) AS n WITH r ORDER BY count(*) LIMIT 3 RETURN r",
			"sorting by an aggregate the WITH does not compute"},
		{"MATCH (o:Order) WITH o.region AS r, max(o.amount) AS top MATCH (c:Customer) WHERE c.region = top RETURN c.name",
			"the two are never equal or ordered"},
		{"MATCH (o:Order) WITH o.region AS r, count(*) AS n WITH n > 1 AS repeated MATCH (o2:Order) WHERE o2.rush = repeated RETURN o2.id",
			"comparing a condition"},
		{"MATCH (o:Order) RETURN o.region AS r, CASE WHEN count(*) > 1 THEN max(o.rush) END AS v", "is boolean"},
		{"MATCH (o:Order) RETURN CASE WHEN count(*) > 1 THEN o.region END AS v", "reads region outside an aggregate"},
		{"MATCH (o:Order) RETURN CASE WHEN count(*) > 1 THEN min(o.region) ELSE 1 END AS v", "mix numbers with other values"},
		{"MATCH (o:Order) RETURN CASE WHEN count(*) > 1 THEN x ELSE 1 END AS v", "\"x\" is not a node of the MATCH pattern"},
	} {
		_, err := compileWithClause(t, tc.query)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s:\nerr = %v, want it to mention %q", tc.query, err, tc.want)
		}
	}
}
