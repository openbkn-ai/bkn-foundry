// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// altSchema is a small tournament: matches linked to teams as home team, away
// team, host, and through a lineup table as a team that played. A match can
// be linked to one team under two of them, as a host playing at home is.
func altSchema(t *testing.T) *Schema {
	t.Helper()
	return testSchema(t, altSchemaSource())
}

func altSchemaSource() *fakeSchemaSource {
	typed := func(name, column, kind string) *interfaces.DataProperty {
		p := dataProperty(name, column)
		p.Type = kind
		return p
	}
	match := objectType("ot_match", "matches", resource("res_match", "matches"),
		typed("id", "f_id", "integer"),
		typed("year", "f_year", "integer"),
		typed("home", "f_home", "string"),
		typed("away", "f_away", "string"),
		typed("host", "f_host", "string"),
		typed("goals", "f_goals", "integer"),
	)
	match.PrimaryKeys = []string{"id"}
	team := objectType("ot_team", "teams", resource("res_team", "teams"),
		typed("code", "f_code", "string"),
		typed("name", "f_name", "string"),
		typed("rival", "f_rival", "string"),
	)
	team.PrimaryKeys = []string{"code"}
	direct := func(id, name, source, target string, rules ...interfaces.Mapping) *interfaces.RelationType {
		relation := relationType(id, name)
		relation.SourceObjectTypeID, relation.TargetObjectTypeID = source, target
		relation.MappingRules = rules
		return relation
	}
	played := relationType("rt_played", "played_in")
	played.Type = interfaces.RELATION_TYPE_INDIRECT
	played.SourceObjectTypeID, played.TargetObjectTypeID = "ot_match", "ot_team"
	played.MappingRules = &interfaces.InDirectMapping{
		BackingDataSource:  &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "res_lineup"},
		SourceMappingRules: []interfaces.Mapping{rule("id", "match_id")},
		TargetMappingRules: []interfaces.Mapping{rule("team_code", "code")},
	}
	return &fakeSchemaSource{
		objectTypes: []*interfaces.ObjectType{match, team},
		relationTypes: []*interfaces.RelationType{
			direct("rt_home", "home_team", "ot_match", "ot_team", rule("home", "code")),
			direct("rt_away", "away_team", "ot_match", "ot_team", rule("away", "code")),
			direct("rt_host", "hosted_by", "ot_match", "ot_team", rule("host", "code")),
			// Between teams only: it never connects a match to a team.
			direct("rt_rival", "rival_of", "ot_team", "ot_team", rule("rival", "code")),
			played,
		},
	}
}

// Home and away of every match, and who hosted it. Match 1 is hosted by its
// home team, so the two are linked under home_team and hosted_by both; match
// 5 has no away team and no host; team E plays no match.
func altData() map[string][]map[string]any {
	return map[string][]map[string]any{
		"res_match": {
			{"f_id": 1, "f_year": 2018, "f_home": "A", "f_away": "B", "f_host": "A", "f_goals": 3},
			{"f_id": 2, "f_year": 2018, "f_home": "B", "f_away": "C", "f_host": "A", "f_goals": 1},
			{"f_id": 3, "f_year": 2022, "f_home": "C", "f_away": "A", "f_host": "C", "f_goals": 2},
			{"f_id": 4, "f_year": 2022, "f_home": "A", "f_away": "C", "f_host": "C", "f_goals": 0},
			{"f_id": 5, "f_year": 2022, "f_home": "D", "f_away": nil, "f_host": nil, "f_goals": 4},
		},
		"res_team": {
			{"f_code": "A", "f_name": "Avalon", "f_rival": "B"},
			{"f_code": "B", "f_name": "Borealis", "f_rival": "A"},
			{"f_code": "C", "f_name": "Cascadia", "f_rival": nil},
			{"f_code": "D", "f_name": "Dunmore", "f_rival": nil},
			{"f_code": "E", "f_name": "Elmira", "f_rival": nil},
		},
		"res_lineup": {
			{"match_id": 1, "team_code": "A"}, {"match_id": 1, "team_code": "B"},
			{"match_id": 2, "team_code": "B"}, {"match_id": 2, "team_code": "C"},
			{"match_id": 3, "team_code": "C"}, {"match_id": 3, "team_code": "A"},
			{"match_id": 4, "team_code": "A"}, {"match_id": 4, "team_code": "C"},
		},
	}
}

func compileAlt(t *testing.T, query string) (*Plan, error) {
	t.Helper()
	tree, err := Parse(query)
	if err != nil {
		t.Fatalf("Parse(%q): %v", query, err)
	}
	analyzed, err := Analyze(tree)
	if err != nil {
		return nil, err
	}
	return Compile(analyzed, altSchema(t), CompileOptions{})
}

func mustCompileAlt(t *testing.T, query string) *Plan {
	t.Helper()
	plan, err := compileAlt(t, query)
	if err != nil {
		t.Fatalf("Compile(%q): %v", query, err)
	}
	return plan
}

func generateAlt(t *testing.T, query string) string {
	t.Helper()
	statement, err := Generate(mustCompileAlt(t, query), GenerateOptions{})
	if err != nil {
		t.Fatalf("Generate(%q): %v", query, err)
	}
	return statement
}

// runAlt answers a query through the bind-join executor over altData, each
// row as its columns in RETURN order.
func runAlt(t *testing.T, query string) [][]any {
	t.Helper()
	plan := mustCompileAlt(t, query)
	api := newFakeDataAPI(altData())
	_, entries, err := runBindJoin(context.Background(), plan, altSchema(t), api.read, nil, defaultBindJoinLimits,
		interfaces.CYPHER_DEFAULT_LIMIT)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	rows := make([][]any, 0, len(entries))
	for _, entry := range entries {
		row := make([]any, 0, len(plan.Select))
		for _, column := range plan.Select {
			row = append(row, plainValue(entry[column.Alias]))
		}
		rows = append(rows, row)
	}
	return rows
}

// bag is rows as a sorted list of their printed forms: two bags are equal
// when they hold the same rows, each as many times.
func bag(rows [][]any) []string {
	printed := make([]string, len(rows))
	for i, row := range rows {
		printed[i] = fmt.Sprint(row...)
	}
	sort.Strings(printed)
	return printed
}

// A relationship of several relation types matches what a relationship of
// each matches, all of it: the rows are those of one query per relation type
// put together, a pair linked under two of them twice.
func TestAlternativesMatchWhatEachRelationTypeMatches(t *testing.T) {
	for _, tc := range []struct {
		name    string
		query   string // %[1]s and %[2]s are the relationships' types
		choices [][2]string
	}{
		{
			name:  "the tournament query",
			query: "MATCH (m:matches)-[:%[1]s]->(t:teams) WHERE m.year = 2022 AND t.code IN ['A', 'C'] RETURN m.id AS id, t.code AS code",
		},
		{
			name:  "written from the other end",
			query: "MATCH (t:teams)<-[:%[1]s]-(m:matches) RETURN m.id AS id, t.code AS code, t.name AS name",
		},
		{
			name:  "undirected",
			query: "MATCH (t:teams)-[:%[1]s]-(m:matches) WHERE m.goals > 0 RETURN m.id AS id, t.code AS code",
		},
		{
			name:    "a pair linked under both",
			query:   "MATCH (m:matches)-[:%[1]s]->(t:teams) RETURN m.id AS id, t.code AS code",
			choices: [][2]string{{"home_team", ""}, {"hosted_by", ""}},
		},
		{
			name:    "through a backing table",
			query:   "MATCH (m:matches)-[:%[1]s]->(t:teams) WHERE t.code <> 'B' RETURN m.id AS id, t.code AS code",
			choices: [][2]string{{"away_team", ""}, {"played_in", ""}},
		},
		{
			name: "beside a relationship of one type",
			query: "MATCH (a:teams)<-[:%[1]s]-(m:matches)-[:hosted_by]->(h:teams) " +
				"RETURN m.id AS id, a.code AS team, h.code AS host",
		},
		{
			name: "two of them in one MATCH",
			query: "MATCH (a:teams)<-[:%[1]s]-(m:matches)-[:%[2]s]->(b:teams) " +
				"RETURN m.id AS id, a.code AS a, b.code AS b",
			choices: [][2]string{
				{"home_team", "home_team"}, {"home_team", "away_team"},
				{"away_team", "home_team"}, {"away_team", "away_team"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			choices := tc.choices
			if choices == nil {
				choices = [][2]string{{"home_team", ""}, {"away_team", ""}}
			}
			var first, second []string
			var want [][]any
			for _, choice := range choices {
				if !slices.Contains(first, choice[0]) {
					first = append(first, choice[0])
				}
				if choice[1] != "" && !slices.Contains(second, choice[1]) {
					second = append(second, choice[1])
				}
				want = append(want, runAlt(t, fmt.Sprintf(tc.query, choice[0], choice[1]))...)
			}
			query := fmt.Sprintf(tc.query, strings.Join(first, "|"), strings.Join(second, "|"))
			got := runAlt(t, query)
			if len(want) == 0 {
				t.Fatalf("%s: the queries per relation type match nothing; the case tests nothing", query)
			}
			if !reflect.DeepEqual(bag(got), bag(want)) {
				t.Fatalf("%s\ngot  %v\nwant %v", query, bag(got), bag(want))
			}
		})
	}
}

func TestAlternativesLinkedUnderBothAreTwoRows(t *testing.T) {
	got := runAlt(t, "MATCH (m:matches {id: 1})-[:home_team|hosted_by]->(t:teams) RETURN m.id AS id, t.code AS code")
	if want := [][]any{{1, "A"}, {1, "A"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// Aggregates, DISTINCT, ORDER BY, SKIP and LIMIT see the rows of every
// relation type together: the expectations are computed over the home and
// away rows put together by hand.
//
//	A: home 1 (2018, 3 goals), home 4 (2022, 0), away 3 (2022, 2)
//	B: home 2 (2018, 1), away 1 (2018, 3)
//	C: home 3 (2022, 2), away 2 (2018, 1), away 4 (2022, 0)
//	D: home 5 (2022, 4)
func TestAlternativesComputeOverEveryRow(t *testing.T) {
	const played = "MATCH (m:matches)-[r:home_team|away_team]->(t:teams) "
	for _, tc := range []struct {
		query string
		want  [][]any
	}{
		{
			played + "RETURN t.code AS code, count(m) AS n, count(r) AS rels, sum(m.goals) AS goals, " +
				"min(m.goals) AS fewest, max(m.goals) AS most, count(DISTINCT m.year) AS years ORDER BY code",
			[][]any{{"A", 3, 3, 5, 0, 3, 2}, {"B", 2, 2, 4, 1, 3, 1}, {"C", 3, 3, 3, 0, 2, 2}, {"D", 1, 1, 4, 4, 4, 1}},
		},
		{played + "RETURN t.code AS code, avg(m.goals) AS mean ORDER BY code",
			[][]any{{"A", 5.0 / 3}, {"B", 2.0}, {"C", 1.0}, {"D", 4.0}}},
		{played + "RETURN count(*) AS n", [][]any{{9}}},
		{played + "RETURN count(DISTINCT m) AS matches, count(DISTINCT t) AS teams", [][]any{{5, 4}}},
		{played + "RETURN DISTINCT t.code AS code ORDER BY code", [][]any{{"A"}, {"B"}, {"C"}, {"D"}}},
		{played + "RETURN m.id AS id, t.code AS code ORDER BY m.goals DESC, id, code SKIP 1 LIMIT 3",
			[][]any{{1, "A"}, {1, "B"}, {3, "A"}}},
		{played + "WITH t, count(m) AS n WHERE n > 2 RETURN t.code AS code, n ORDER BY code",
			[][]any{{"A", 3}, {"C", 3}}},
		// Two relationships between the same two nodes, one per relation
		// type, are two relationships.
		{"MATCH (m:matches)-[r:home_team|hosted_by]->(t:teams {code: 'A'}) " +
			"RETURN count(DISTINCT r) AS rels, count(DISTINCT m) AS matches",
			[][]any{{4, 3}}},
	} {
		got := runAlt(t, tc.query)
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("%s\ngot  %v\nwant %v", tc.query, got, tc.want)
		}
	}
}

// An OPTIONAL MATCH over several relation types keeps a row without its node
// only where none of them matches.
func TestAlternativesOptionalMatchIsNullOnlyWhenNoneMatches(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  [][]any
	}{
		{
			// B played at home and away in 2018, A at home only, C away only;
			// D and E did not play in 2018.
			"MATCH (t:teams) OPTIONAL MATCH (t)<-[:home_team|away_team]-(m:matches) WHERE m.year = 2018 " +
				"RETURN t.code AS code, m.id AS id ORDER BY code, id",
			[][]any{{"A", 1}, {"B", 1}, {"B", 2}, {"C", 2}, {"D", nil}, {"E", nil}},
		},
		{
			"MATCH (t:teams) OPTIONAL MATCH (t)<-[r:home_team|away_team]-(m:matches) " +
				"RETURN t.code AS code, count(m) AS n, count(r) AS rels ORDER BY code",
			[][]any{{"A", 3, 3}, {"B", 2, 2}, {"C", 3, 3}, {"D", 1, 1}, {"E", 0, 0}},
		},
		{
			// Hanging off a relationship of several relation types itself:
			// whatever it found, under either, is looked from.
			"MATCH (t:teams) WHERE t.code IN ['C', 'D', 'E'] " +
				"OPTIONAL MATCH (t)<-[:home_team|away_team]-(m:matches) " +
				"OPTIONAL MATCH (m)-[:hosted_by|home_team]->(h:teams) WHERE h.code <> t.code " +
				"RETURN t.code AS code, m.id AS id, h.code AS other ORDER BY code, id, other",
			// Match 3 was hosted by C at home, and match 5 had D at home and
			// no host: neither has another team to give.
			[][]any{
				{"C", 2, "A"}, {"C", 2, "B"}, {"C", 3, nil}, {"C", 4, "A"},
				{"D", 5, nil}, {"E", nil, nil},
			},
		},
	} {
		got := runAlt(t, tc.query)
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("%s\ngot  %v\nwant %v", tc.query, got, tc.want)
		}
	}
}

// A relationship variable is a relationship of the type that matched the row.
func TestAlternativesRelationshipIsOfTheTypeThatMatched(t *testing.T) {
	query := "MATCH (m:matches {id: 1})-[r:home_team|away_team|played_in]->(t:teams) RETURN t.code AS code, r ORDER BY code"
	plan := mustCompileAlt(t, query)
	schema := altSchema(t)
	read, err := planGraphRead(plan, DialectMySQL, interfaces.CYPHER_DEFAULT_LIMIT)
	if err != nil {
		t.Fatal(err)
	}
	api := newFakeDataAPI(altData())
	_, rows, err := runBindJoin(context.Background(), read.flat, schema, api.read, nil, defaultBindJoinLimits,
		interfaces.CYPHER_DEFAULT_LIMIT)
	if err != nil {
		t.Fatal(err)
	}
	entries, _, err := assembleGraphRows(plan, read, rows)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		relation := entry["r"].(interfaces.CypherRelationValue)
		got = append(got, entry["code"].(string)+":"+relation.RelationTypeID+":"+key(relation.Target))
	}
	sort.Strings(got)
	want := []string{"A:rt_home:ot_team(code=A)", "A:rt_played:ot_team(code=A)",
		"B:rt_away:ot_team(code=B)", "B:rt_played:ot_team(code=B)"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// The statement is one: the branches' matched rows as a derived table, each
// branch with its own conditions, and the query's own clauses over it.
func TestAlternativesStatement(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  string
	}{
		{
			name:  "grouped over the branches",
			query: "MATCH (m:matches)-[:home_team|away_team]->(t:teams) WHERE m.year = 2022 RETURN t.code AS code, count(m) AS n",
			want: "SELECT u.`_c0` AS `code`, COUNT(u.`_c1`) AS `n` FROM (" +
				"SELECT t1.`f_code` AS `_c0`, t0.`f_id` AS `_c1` FROM {{res_match}} t0 JOIN {{res_team}} t1 ON t0.`f_home` = t1.`f_code` WHERE t0.`f_year` = 2022" +
				" UNION ALL " +
				"SELECT t1.`f_code` AS `_c0`, t0.`f_id` AS `_c1` FROM {{res_match}} t0 JOIN {{res_team}} t1 ON t0.`f_away` = t1.`f_code` WHERE t0.`f_year` = 2022" +
				") u GROUP BY u.`_c0`",
		},
		{
			// Plain rows sorted by the nodes' columns: each branch takes its
			// own first rows, and the query its first among them.
			name:  "ORDER BY and LIMIT in every branch",
			query: "MATCH (m:matches)-[:home_team|away_team]->(t:teams) RETURN m.id AS id ORDER BY m.goals DESC LIMIT 2",
			want: "SELECT u.`_c0` AS `id` FROM (" +
				"(SELECT t0.`f_id` AS `_c0`, t0.`f_goals` AS `_c1` FROM {{res_match}} t0 JOIN {{res_team}} t1 ON t0.`f_home` = t1.`f_code` ORDER BY t0.`f_goals` DESC LIMIT 2)" +
				" UNION ALL " +
				"(SELECT t0.`f_id` AS `_c0`, t0.`f_goals` AS `_c1` FROM {{res_match}} t0 JOIN {{res_team}} t1 ON t0.`f_away` = t1.`f_code` ORDER BY t0.`f_goals` DESC LIMIT 2)" +
				") u ORDER BY u.`_c1` DESC LIMIT 2",
		},
		{
			// A relationship of each type returned: a branch names the
			// columns of a table it does not read as NULL, and its number.
			name:  "a column only one branch reads",
			query: "MATCH (m:matches)-[:home_team|played_in]->(t:teams) RETURN count(DISTINCT m) AS n",
			want: "SELECT COUNT(DISTINCT u.`_c0`) AS `n` FROM (" +
				"SELECT t0.`f_id` AS `_c0` FROM {{res_match}} t0 JOIN {{res_team}} t1 ON t0.`f_home` = t1.`f_code`" +
				" UNION ALL " +
				"SELECT t0.`f_id` AS `_c0` FROM {{res_match}} t0 JOIN {{res_lineup}} t2 ON t2.`match_id` = t0.`f_id` JOIN {{res_team}} t1 ON t2.`team_code` = t1.`f_code`" +
				") u",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := generateAlt(t, tc.query); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// A relationship value names the backing row it was read through, a column
// only its branch reads: the others give NULL for it, and the row says which
// branch it came from.
func TestAlternativesStatementPadsWhatABranchDoesNotRead(t *testing.T) {
	read, err := planGraphRead(mustCompileAlt(t, "MATCH (m:matches)-[r:home_team|played_in]->(t:teams) RETURN r"),
		DialectMySQL, interfaces.CYPHER_DEFAULT_LIMIT)
	if err != nil {
		t.Fatal(err)
	}
	got := read.statement
	for _, part := range []string{
		"SELECT 0 AS `_c", "SELECT 1 AS `_c", "NULL AS `_c",
		"t2.`match_id` AS `_c", " UNION ALL ",
	} {
		if !strings.Contains(got, part) {
			t.Errorf("statement lacks %q:\n%s", part, got)
		}
	}
}

// Naming a relation type twice, or one that cannot connect the nodes, leaves
// the query as one of the others would be: the same statement.
func TestAlternativesThatComeToOneTypeAreThatType(t *testing.T) {
	want := generateAlt(t, "MATCH (m:matches)-[:home_team]->(t:teams) RETURN m.id AS id")
	for _, query := range []string{
		"MATCH (m:matches)-[:home_team|home_team]->(t:teams) RETURN m.id AS id",
		"MATCH (m:matches)-[:home_team|:rt_home]->(t:teams) RETURN m.id AS id",
		"MATCH (m:matches)-[:home_team|rival_of]->(t:teams) RETURN m.id AS id",
	} {
		if got := generateAlt(t, query); got != want {
			t.Errorf("%s\ngot  %s\nwant %s", query, got, want)
		}
	}
}

func TestAlternativesRefusals(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"MATCH (m:matches)-[:home_team|no_such]->(t:teams) RETURN m.id", "no_such"},
		{"MATCH (a:teams)-[:home_team|away_team]->(b:teams) RETURN a.code", "none of the relation types home_team|away_team connects"},
		{
			"MATCH (a:teams)<-[:home_team|away_team|hosted_by]-(m:matches)-[:home_team|away_team|hosted_by]->(b:teams), " +
				"(c:teams)<-[:home_team|away_team|hosted_by]-(m) RETURN m.id",
			"more than 20 choices of relation types",
		},
		{
			// One choice, home_team twice with one hop undirected, cannot be
			// planned. It has matches, unlike a relation type that cannot
			// connect the ends, so leaving it out would drop rows: the whole
			// query is refused, as it is with home_team alone.
			"MATCH (a:teams)-[:home_team|away_team]-(m:matches)-[:home_team]->(b:teams) RETURN a.code, b.code",
			"cannot have one of them undirected",
		},
	} {
		_, err := compileAlt(t, tc.query)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one mentioning %q", tc.query, err, tc.want)
		}
	}
}

// What the query reads is recorded once: its nodes, and its relationship
// under each relation type it may be.
func TestAlternativesSemanticDescriptor(t *testing.T) {
	plan := mustCompileAlt(t, "MATCH (m:matches)-[:home_team|played_in]->(t:teams) RETURN m.id AS id, t.code AS code")
	descriptor, err := BuildSemanticQueryDescriptor(plan, "")
	if err != nil {
		t.Fatal(err)
	}
	var objects, relations []string
	for _, object := range descriptor.Objects {
		objects = append(objects, object.Alias+":"+refName(object.ObjectRef))
	}
	for _, relation := range descriptor.Relations {
		relations = append(relations, refName(relation.RelationRef)+":"+relation.SourceAlias+">"+relation.TargetAlias)
	}
	if want := []string{"m:ot_match", "t:ot_team"}; !reflect.DeepEqual(objects, want) {
		t.Errorf("objects = %v, want %v", objects, want)
	}
	if want := []string{"rt_home:m>t", "rt_played:m>t"}; !reflect.DeepEqual(relations, want) {
		t.Errorf("relations = %v, want %v", relations, want)
	}
	if parts := patternParts(plan); parts != 1 {
		t.Errorf("pattern parts = %d, want 1: a table one branch reads is no part of its own", parts)
	}
}

// A relationship of several relation types composes with the stages around
// it: each stage that has one reads its branches, as one statement.
func TestAlternativesComposeWithOtherStages(t *testing.T) {
	const both = "home_team|away_team"
	for _, query := range []string{
		// Totals over the groups of a branched stage.
		"MATCH (m:matches)-[:" + both + "]->(t:teams) WITH t, count(m) AS n RETURN count(*) AS teams, sum(n) AS total",
		// A node a branched stage passes on, and one passed on to a branched stage.
		"MATCH (m:matches)-[:" + both + "]->(t:teams) WITH t, count(m) AS n MATCH (t)<-[:hosted_by]-(h:matches) " +
			"RETURN t.code AS code, n, count(h) AS hosted",
		"MATCH (t:teams)<-[:hosted_by]-(h:matches) WITH t, count(h) AS hosted MATCH (t)<-[:" + both + "]-(m:matches) " +
			"RETURN t.code AS code, hosted, count(m) AS n",
		// An aggregate passed on to a branched stage, compared with in each branch.
		"MATCH (m:matches) WITH avg(m.goals) AS mean MATCH (x:matches)-[:" + both + "]->(t:teams) WHERE x.goals > mean " +
			"RETURN x.id AS id, t.code AS code, mean",
		// Values a branched stage collects, filtering the next MATCH.
		"MATCH (m:matches)-[:" + both + "]->(t:teams {code: 'A'}) WITH DISTINCT m.year AS year " +
			"MATCH (o:matches) WHERE o.year = year RETURN o.id AS id",
	} {
		statement := generateAlt(t, query)
		if strings.Count(statement, " UNION ALL ") != 1 {
			t.Errorf("%s\nwants its two branches in one statement: %s", query, statement)
		}
	}

	plan := mustCompileAlt(t, "MATCH (m:matches)-[:"+both+"]->(t:teams {code: 'A'}) RETURN m.id AS id "+
		"UNION ALL MATCH (m:matches)-[:hosted_by]->(t:teams {code: 'A'}) RETURN m.id AS id")
	if plan.Union == nil || len(plan.Union.Parts) != 2 || len(plan.Union.Parts[0].Branches) != 2 ||
		len(plan.Union.Parts[1].Branches) != 0 {
		t.Fatalf("a UNION's parts are planned each on its own: %+v", plan.Union)
	}
}
