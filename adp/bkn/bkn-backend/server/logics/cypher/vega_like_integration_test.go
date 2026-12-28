//go:build integration

// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	vega "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index/opensearch"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table/mariadb"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table/postgresql"
	fc "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	vegabinding "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/binding"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/compiler"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

// TestBKNVegaLikeContract feeds BKN's outgoing condition to SQL and index connectors.
func TestBKNVegaLikeContract(t *testing.T) {
	field := &vega.Property{Name: "name", OriginalName: "name", Type: vega.DataType_String}
	for _, tc := range []struct {
		name      string
		predicate PlanPredicate
		operation string
		pattern   string
		wildcard  string
	}{
		{"contains", PlanStringMatch{Column: "name", Operator: Contains, Value: "苹果"}, "like", "%苹果%", "*苹果*"},
		{"literal wildcard", PlanStringMatch{Column: "name", Operator: Contains, Value: `50%_`}, "like", `%50\%\_%`, `*50%_*`},
		{"literal backslash", PlanStringMatch{Column: "name", Operator: Contains, Value: `a\b`}, "like", `%a\\b%`, `*a\\b*`},
		{"empty", PlanStringMatch{Column: "name", Operator: Contains, Value: ""}, "like", "%%", "**"},
		{"empty starts with", PlanStringMatch{Column: "name", Operator: StartsWith, Value: ""}, "like", "%", "*"},
		{"negated empty starts with", PlanNegation{Operand: PlanStringMatch{Column: "name", Operator: StartsWith, Value: ""}}, "not_like", "%", "*"},
		{"negated empty contains", PlanNegation{Operand: PlanStringMatch{Column: "name", Operator: Contains, Value: ""}}, "not_like", "%%", "**"},
		{"not contains", PlanNegation{Operand: PlanStringMatch{Column: "name", Operator: Contains, Value: "苹果"}}, "not_like", "%苹果%", "*苹果*"},
		{"stored exact", PlanStringMatch{Column: "name", Operator: LikePattern, Value: "苹果"}, "like", "苹果", "苹果"},
		{"stored pattern", PlanStringMatch{Column: "name", Operator: LikePattern, Value: "苹果_%"}, "like", "苹果_%", "苹果?*"},
		{"stored negation", PlanNegation{Operand: PlanStringMatch{Column: "name", Operator: LikePattern, Value: "%苹果%"}}, "not_like", "%苹果%", "*苹果*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pushed, ok := pushFilter(tc.predicate, nil)
			if !ok {
				t.Fatal("BKN refused a supported LIKE predicate")
			}
			if pushed.condition["operation"] != tc.operation || pushed.condition["value"] != tc.pattern {
				t.Fatalf("outgoing BKN condition = %#v", pushed.condition)
			}
			cfg := &vega.FilterCondCfg{Field: "name", Operation: tc.operation,
				ValueFrom: vega.ValueFrom_Const, Value: pushed.condition["value"]}
			condition, err := fc.NewFilterCondition(context.Background(), cfg, map[string]*vega.Property{"name": field})
			if err != nil {
				t.Fatal(err)
			}
			node, err := (&mariadb.MariaDBConnector{}).ConvertFilterCondition(condition, []*vega.Property{field}, nil)
			if err != nil {
				t.Fatal(err)
			}
			like, ok := node.(*sb.Like)
			if !ok || like.Pattern.(*sb.Param).Value != tc.pattern || like.Escape == nil || *like.Escape != `\` || like.Negated != (tc.operation == "not_like") {
				t.Fatalf("Vega SQL node = %#v", node)
			}
			pgNode, err := (&postgresql.PostgresqlConnector{}).ConvertFilterCondition(condition, []*vega.Property{field}, nil)
			if err != nil {
				t.Fatal(err)
			}
			pgSQL, pgArgs, err := postgresql.ToSql(sb.Select(pgNode))
			if err != nil {
				t.Fatal(err)
			}
			pgOperator := "LIKE"
			if tc.operation == "not_like" {
				pgOperator = "NOT LIKE"
			}
			if pgSQL != fmt.Sprintf(`SELECT ("name" %s $1 ESCAPE E'\\')`, pgOperator) ||
				len(pgArgs) != 1 || pgArgs[0] != tc.pattern {
				t.Fatalf("Vega PostgreSQL query = %q with args %#v, want pattern %q", pgSQL, pgArgs, tc.pattern)
			}
			index, err := (&opensearch.OpenSearchConnector{}).ConvertFilterCondition(condition, []*vega.Property{field}, nil)
			if err != nil {
				t.Fatal(err)
			}
			wildcard := map[string]any{"wildcard": map[string]any{"name": tc.wildcard}}
			want := wildcard
			if tc.operation == "not_like" {
				want = map[string]any{"bool": map[string]any{
					"filter":   map[string]any{"exists": map[string]any{"field": "name"}},
					"must_not": wildcard,
				}}
			}
			if !reflect.DeepEqual(index, want) {
				t.Fatalf("Vega index query = %#v, want %#v", index, want)
			}
		})
	}
}

func TestBKNVegaTemporalPredicateContract(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	const query = "MATCH (o:Order) WHERE o.placed_at IN ['2024-01-31'] " +
		"RETURN CASE o.placed_at WHEN datetime($at) THEN 'match' ELSE 'miss' END AS hit"
	statement, err := compileComparison(t, query, map[string]any{"at": "2024-01-31T01:30:00.1234560Z"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(statement, "IN ('2024-01-31')") ||
		!strings.Contains(statement, "= '2024-01-31T09:30:00.1234560'") {
		t.Fatalf("BKN did not send ordinary string predicates: %s", statement)
	}
	parsed, err := compiler.ParseSQL(statement)
	if err != nil {
		t.Fatalf("Vega could not parse %q: %v", statement, err)
	}
	resources := map[string]*vega.Resource{"res_order": {
		Category: vega.ResourceCategoryTable,
		SchemaDefinition: []*vega.Property{
			{Name: "f_placed", Type: vega.DataType_Datetime, OriginalType: "datetimeoffset(7)"},
		},
	}}
	if err := vegabinding.BindColumns(parsed, resources); err != nil {
		t.Fatal(err)
	}
	date, ok := parsed.WherePart[0].(*sb.In).Values[0].(*sb.TemporalLiteral)
	if !ok || !date.DateOnly || date.WallClockText() != "2024-01-31" {
		t.Fatalf("date predicate = %#v", parsed.WherePart[0])
	}
	searched := parsed.ColumnsPart[0].(*sb.Alias).Expr.(*sb.Case)
	timestamp, ok := searched.WhenParts[0].Condition.(*sb.Eq).Right.(*sb.TemporalLiteral)
	if !ok || timestamp.DateOnly || timestamp.WallClockText() != "2024-01-31T09:30:00.1234560" ||
		timestamp.TargetNativeType != "datetimeoffset(7)" {
		t.Fatalf("datetime predicate = %#v", searched.WhenParts[0].Condition)
	}
}
