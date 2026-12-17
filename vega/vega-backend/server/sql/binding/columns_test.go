// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package binding

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table/mariadb"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table/postgresql"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/compiler"
)

func TestBindColumnsRejectsInvalidTemporalValues(t *testing.T) {
	resource := &interfaces.Resource{
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "created_at", OriginalType: "timestamp(6)", Type: interfaces.DataType_Timestamp},
		},
	}
	for _, value := range []string{"2024-02-30", "0000-01-01", "2024-01-01T10:00:00.1234567891", "2024-01-01T10:00:00.1000000000Z", "2024-01-01T10:00:00,123"} {
		t.Run(value, func(t *testing.T) {
			query, err := compiler.ParseSQL("SELECT created_at FROM {{a}} WHERE created_at >= '" + value + "'")
			require.NoError(t, err)
			err = BindColumns(query, map[string]*interfaces.Resource{"a": resource})
			var failure *interfaces.ConditionBuildError
			require.ErrorAs(t, err, &failure)
			assert.NotContains(t, failure.Error(), value)
		})
	}
}

func TestBindColumnsTemporalCastInput(t *testing.T) {
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "created", Type: interfaces.DataType_Timestamp, OriginalType: "TIMESTAMP"},
		},
	}}
	for _, tc := range []struct {
		name string
		kind sb.CastType
		text string
		fail bool
	}{
		{"date rejects ten digits", sb.CastDate, "2025-01-01T12:00:00.1234567890", true},
		{"datetime rejects ten digits", sb.CastDateTime, "2025-01-01T12:00:00.1234567891", true},
		{"timestamp rejects ten digits with offset", sb.CastTimestamp, "2025-01-01T12:00:00.1234567891+08:00", true},
		{"date rejects an invalid calendar day", sb.CastDate, "2025-02-30", true},
		{"datetime rejects an invalid calendar day", sb.CastDateTime, "2025-02-29T12:00:00.123456789", true},
		{"timestamp rejects an invalid clock value", sb.CastTimestamp, "2025-01-01 24:00:00", true},
		{"date rejects year zero", sb.CastDate, "0000-01-01", true},
		{"date preserves a valid leap day", sb.CastDate, "2024-02-29", false},
		{"datetime preserves nine digits", sb.CastDateTime, "2025-01-01T12:00:00.123456789", false},
		{"preserves a legacy offset", sb.CastTimestamp, "2025-01-01T12:00:00.123456789+08:00", false},
		{"preserves dialect-specific input", sb.CastDateTime, "01-JAN-2025", false},
		{"string preserves ten digits", sb.CastString, "2025-01-01T12:00:00.1234567891", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, input := range []sb.SqlNode{&sb.Literal{Value: tc.text}, &sb.Param{Value: tc.text}} {
				cast := &sb.Cast{Expr: input, Type: tc.kind}
				comparison := &sb.GtOrEq{Left: &sb.Column{Name: "created"}, Right: cast}
				query := sb.Select(&sb.Column{Name: "created"}).From(&sb.Table{ResourceID: "events"}).Where(comparison)
				err := BindColumns(query, resources)
				if tc.fail {
					var failure *interfaces.TemporalFormatError
					require.ErrorAs(t, err, &failure)
					assert.NotContains(t, failure.Error(), tc.text)
					continue
				}
				require.NoError(t, err)
				assert.Same(t, cast, comparison.Right)
				assert.Same(t, input, cast.Expr)
			}
		})
	}
}

func TestBindColumnsTemporalPredicates(t *testing.T) {
	resources := map[string]*interfaces.Resource{
		"events": {
			Category: interfaces.ResourceCategoryTable,
			SchemaDefinition: []*interfaces.Property{
				{Name: "created", OriginalName: "CREATED_AT", OriginalType: "TIMESTAMP(6)", Type: interfaces.DataType_Timestamp},
				{Name: "created_ms", OriginalType: "timestamp(3)", Type: interfaces.DataType_Timestamp},
				{Name: "physical_date", OriginalType: "DATE", Type: interfaces.DataType_Date},
				{Name: "typed_date", OriginalType: "unrecognized native type", Type: interfaces.DataType_Datetime},
				{Name: "plain_text", OriginalType: "DATE", Type: interfaces.DataType_String},
				{Name: "time_of_day", OriginalType: "TIME", Type: interfaces.DataType_Time},
				{Name: "zoned", OriginalType: "TIMESTAMP(6) WITH TIME ZONE", Type: interfaces.DataType_Timestamp},
				{Name: "zoned_ms", OriginalType: "TIMESTAMP(3) WITH TIME ZONE", Type: interfaces.DataType_Timestamp},
				{Name: "version", OriginalType: "timestamp", Type: interfaces.DataType_Binary},
			},
		},
		"messages": {
			Category: interfaces.ResourceCategoryTable,
			SchemaDefinition: []*interfaces.Property{
				{Name: "created", OriginalType: "VARCHAR(32)", Type: interfaces.DataType_String},
			},
		},
	}
	for _, tt := range []struct {
		name, sql string
		values    []sb.TemporalLiteral
	}{
		{
			name:   "reversed and canonicalized",
			sql:    "SELECT created FROM {{events}} WHERE ' 2024-02-29 01:02:03.120000000 ' <= created",
			values: []sb.TemporalLiteral{{Value: "2024-02-29T01:02:03.120000000", SourceType: "TIMESTAMP(6)"}},
		},
		{
			name: "IN and BETWEEN",
			sql:  "SELECT created FROM {{events}} WHERE physical_date IN ('2024-01-01', NULL) AND created BETWEEN '2024-01-01' AND '2024-12-31T23:59:59.123456789'",
			values: []sb.TemporalLiteral{
				{Value: "2024-01-01", SourceType: "DATE"},
				{Value: "2024-01-01", SourceType: "TIMESTAMP(6)"},
				{Value: "2024-12-31T23:59:59.123456789", SourceType: "TIMESTAMP(6)"},
			},
		},
		{
			name:   "literal IN date columns and NULL",
			sql:    "SELECT created FROM {{events}} WHERE ' 2024-01-01 00:00:00.123456789 ' IN (NULL, physical_date, created)",
			values: []sb.TemporalLiteral{{Value: "2024-01-01T00:00:00.123456789"}},
		},
		{
			name:   "literal NOT IN timestamp columns preserves source type",
			sql:    "SELECT created FROM {{events}} WHERE '2024-01-01' NOT IN (created, created_ms)",
			values: []sb.TemporalLiteral{{Value: "2024-01-01", SourceType: "timestamp"}},
		},
		{
			name: "literal IN date and text columns leaves comparison to database",
			sql:  "SELECT created FROM {{events}} WHERE '2024-01-01' IN (created, plain_text)",
		},
		{
			name: "literal IN NULL list leaves comparison to database",
			sql:  "SELECT created FROM {{events}} WHERE '2024-01-01' IN (NULL)",
		},
		{
			name:   "BETWEEN date bounds with different precision",
			sql:    "SELECT created FROM {{events}} WHERE '2024-01-01T00:00:00.123456' BETWEEN created_ms AND created",
			values: []sb.TemporalLiteral{{Value: "2024-01-01T00:00:00.123456", SourceType: "timestamp"}},
		},
		{
			name:   "BETWEEN with DATE and TIMESTAMP bounds",
			sql:    "SELECT created FROM {{events}} WHERE '2024-01-01T00:00:00.123456789' BETWEEN physical_date AND created",
			values: []sb.TemporalLiteral{{Value: "2024-01-01T00:00:00.123456789"}},
		},
		{
			name: "BETWEEN with date and literal bounds",
			sql:  "SELECT created FROM {{events}} WHERE '2024-01-01' BETWEEN created AND '2024-12-31'",
			values: []sb.TemporalLiteral{
				{Value: "2024-01-01", SourceType: "TIMESTAMP(6)"},
				{Value: "2024-12-31", SourceType: "TIMESTAMP(6)"},
			},
		},
		{
			name: "BETWEEN with text and date bounds",
			sql:  "SELECT created FROM {{events}} WHERE 'text' BETWEEN plain_text AND created",
		},
		{
			name:   "BETWEEN with zoned and unzoned temporal bounds",
			sql:    "SELECT created FROM {{events}} WHERE '2024-01-01' BETWEEN created AND zoned",
			values: []sb.TemporalLiteral{{Value: "2024-01-01"}},
		},
		{
			name:   "join resolves same public name by alias",
			sql:    "SELECT e.created FROM {{events}} e JOIN {{messages}} m ON e.created >= '2024-01-01' AND m.created = 'text'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01", SourceType: "TIMESTAMP(6)"}},
		},
		{
			name:   "aggregate output alias",
			sql:    "SELECT MIN(created) AS first_seen FROM {{events}} HAVING first_seen > '2024-01-01'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01", SourceType: "TIMESTAMP(6)"}},
		},
		{
			name:   "subquery output alias",
			sql:    "SELECT first_seen FROM (SELECT created AS first_seen FROM {{events}}) q WHERE first_seen > '2024-01-01'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01", SourceType: "TIMESTAMP(6)"}},
		},
		{
			name:   "CAST DATE marks a comparison operand",
			sql:    "SELECT created FROM {{events}} WHERE CAST(plain_text AS DATE) >= '2024-01-01'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01"}},
		},
		{
			name:   "CAST DATETIME retains the comparison fraction",
			sql:    "SELECT created FROM {{events}} WHERE CAST(created AS DATETIME) >= '2024-01-01T00:00:00.123456789'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01T00:00:00.123456789"}},
		},
		{
			name:   "CAST TIMESTAMP marks a subquery output",
			sql:    "SELECT first_seen FROM (SELECT CAST(plain_text AS TIMESTAMP) AS first_seen FROM {{events}}) q WHERE first_seen > '2024-01-01'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01"}},
		},
		{
			name: "CAST VARCHAR leaves a date-shaped string as text",
			sql:  "SELECT created FROM {{events}} WHERE CAST(created AS VARCHAR) = '2024-01-01'",
		},
		{
			name:   "union with consistent type",
			sql:    "SELECT created FROM (SELECT created FROM {{events}} UNION ALL SELECT created FROM {{events}}) q WHERE created > '2024-01-01'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01", SourceType: "TIMESTAMP(6)"}},
		},
		{
			name:   "union with different precision",
			sql:    "SELECT created FROM (SELECT created_ms AS created FROM {{events}} UNION ALL SELECT created FROM {{events}}) q WHERE created > '2024-01-01T00:00:00.123456'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01T00:00:00.123456", SourceType: "timestamp"}},
		},
		{
			name:   "union preserves native time zone modifier",
			sql:    "SELECT zoned FROM (SELECT zoned FROM {{events}} UNION ALL SELECT zoned_ms FROM {{events}}) q WHERE zoned > '2024-01-01'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01", SourceType: "timestamp with time zone"}},
		},
		{
			name:   "union with DATE and TIMESTAMP",
			sql:    "SELECT created FROM (SELECT physical_date AS created FROM {{events}} UNION ALL SELECT created FROM {{events}}) q WHERE created > '2024-01-01T00:00:00.123456789'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01T00:00:00.123456789"}},
		},
		{
			name:   "union with zoned and unzoned temporal types",
			sql:    "SELECT created FROM (SELECT created FROM {{events}} UNION ALL SELECT zoned FROM {{events}}) q WHERE created > '2024-01-01'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01"}},
		},
		{
			name: "mixed union leaves type resolution to database",
			sql:  "SELECT created FROM (SELECT created FROM {{events}} UNION ALL SELECT created FROM {{messages}}) q WHERE created > 'text'",
		},
		{
			name:   "zoned source carries native type for the dialect and offset input stays unchanged",
			sql:    "SELECT created FROM {{events}} WHERE created > '2024-01-01T10:00:00+01:00' AND zoned > '2024-01-01' AND version = 'binary'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01", SourceType: "TIMESTAMP(6) WITH TIME ZONE"}},
		},
		{
			name:   "mapped type controls calendar binding",
			sql:    "SELECT created FROM {{events}} WHERE typed_date = '2024-01-01' AND plain_text = 'text' AND time_of_day = '12:34:56'",
			values: []sb.TemporalLiteral{{Value: "2024-01-01", SourceType: "unrecognized native type"}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			query, err := compiler.ParseSQL(tt.sql)
			require.NoError(t, err)
			require.NoError(t, BindColumns(query, resources))
			var values []sb.TemporalLiteral
			predicates := append(append([]sb.SqlNode{}, query.WherePart...), query.HavingPart...)
			for _, join := range query.JoinsPart {
				predicates = append(predicates, join.On)
			}
			for _, predicate := range predicates {
				require.NoError(t, WalkExpression(predicate, func(node sb.SqlNode) error {
					if value, ok := node.(*sb.TemporalLiteral); ok {
						require.IsType(t, &sb.Literal{}, value.Original)
						values = append(values, sb.TemporalLiteral{Value: value.Value, SourceType: value.SourceType})
					}
					return nil
				}))
			}
			assert.Equal(t, tt.values, values)
		})
	}
	t.Run("string parameter", func(t *testing.T) {
		original := &sb.Param{Value: " 2024-02-29 "}
		condition := &sb.Gt{
			Left:  &sb.Column{Name: "created"},
			Right: original,
		}
		query := &sb.SelectBuilder{
			ColumnsPart: []sb.SqlNode{&sb.Column{Name: "created"}},
			FromPart:    &sb.Table{ResourceID: "events"},
			WherePart:   []sb.SqlNode{condition},
		}
		require.NoError(t, BindColumns(query, resources))
		assert.Equal(t, &sb.TemporalLiteral{Value: "2024-02-29", SourceType: "TIMESTAMP(6)", Original: original}, condition.Right)
	})
	t.Run("parameter IN date columns", func(t *testing.T) {
		original := &sb.Param{Value: " 2024-02-29 "}
		condition := &sb.In{
			Expr:   original,
			Values: []sb.SqlNode{&sb.Column{Name: "created"}, &sb.Literal{}},
		}
		query := sb.Select(&sb.Column{Name: "created"}).From(&sb.Table{ResourceID: "events"}).Where(condition)
		require.NoError(t, BindColumns(query, resources))
		assert.Equal(t, &sb.TemporalLiteral{Value: "2024-02-29", SourceType: "TIMESTAMP(6)", Original: original}, condition.Expr)
	})
	t.Run("BETWEEN string parameter with date upper bound", func(t *testing.T) {
		original := &sb.Param{Value: " 2024-02-29 "}
		lower := &sb.Literal{Value: "2024-01-01"}
		condition := &sb.Between{Expr: original, Lower: lower, Upper: &sb.Column{Name: "created"}}
		query := &sb.SelectBuilder{
			ColumnsPart: []sb.SqlNode{&sb.Column{Name: "created"}},
			FromPart:    &sb.Table{ResourceID: "events"},
			WherePart:   []sb.SqlNode{condition},
		}
		require.NoError(t, BindColumns(query, resources))
		assert.Equal(t, &sb.TemporalLiteral{Value: "2024-02-29", SourceType: "TIMESTAMP(6)", Original: original}, condition.Expr)
		assert.Equal(t, &sb.TemporalLiteral{Value: "2024-01-01", SourceType: "TIMESTAMP(6)", Original: lower}, condition.Lower)
	})
}

func TestBindColumns(t *testing.T) {
	for _, test := range []struct {
		name, sql, want string
	}{
		{"physical names preserve public output", "SELECT id FROM {{a}}", "SELECT `order.id` AS `id` FROM `a`"},
		{"explicit aliases retain case", "SELECT a.id AS Mixed FROM {{a}} a", "SELECT `a`.`order.id` AS `Mixed` FROM `a` AS `a`"},
		{"stars preserve public order and COUNT remains a function", "SELECT a.*, COUNT(*) AS n FROM {{a}} a", "SELECT `a`.`order.id` AS `id`, `a`.`native_label` AS `label`, COUNT(*) AS `n` FROM `a` AS `a`"},
		{"view fields do not map to hidden originals", "SELECT v.id FROM {{v}} v", "SELECT `v`.`id` FROM `v` AS `v`"},
		{"subquery exposes public default outputs", "SELECT q.id FROM (SELECT id FROM {{a}}) q", "SELECT `q`.`id` FROM (SELECT `order.id` AS `id` FROM `a`) AS `q`"},
		{"subquery exposes star outputs", "SELECT q.id FROM (SELECT * FROM {{a}}) q", "SELECT `q`.`id` FROM (SELECT `order.id` AS `id`, `native_label` AS `label` FROM `a`) AS `q`"},
		{"self join retains each source instance", "SELECT x.id, y.id AS other FROM {{a}} x JOIN {{a}} y ON x.id=y.id", "SELECT `x`.`order.id` AS `id`, `y`.`order.id` AS `other` FROM `a` AS `x` INNER JOIN `a` AS `y` ON (`x`.`order.id` = `y`.`order.id`)"},
		{"group source wins and having output wins", "SELECT id AS label FROM {{a}} GROUP BY label HAVING label>0 ORDER BY label", "SELECT `_source_1`.`order.id` AS `label` FROM `a` AS `_source_1` GROUP BY `native_label` HAVING (`_source_1`.`order.id` > 0) ORDER BY `_source_1`.`order.id` ASC"},
		{"aggregate arguments use sources instead of output aliases", "SELECT SUM(id) AS id FROM {{a}} HAVING SUM(id)>1 AND id>0 ORDER BY SUM(id)", "SELECT SUM(`_source_1`.`order.id`) AS `id` FROM `a` AS `_source_1` HAVING ((SUM(`order.id`) > 1) AND (SUM(`_source_1`.`order.id`) > 0)) ORDER BY SUM(`order.id`) ASC"},
		{"group falls back to exact output alias", "SELECT id AS Mixed FROM {{a}} GROUP BY Mixed ORDER BY Mixed", "SELECT `_source_1`.`order.id` AS `Mixed` FROM `a` AS `_source_1` GROUP BY `_source_1`.`order.id` ORDER BY `_source_1`.`order.id` ASC"},
		{"group and order positions use expanded star width", "SELECT * FROM {{a}} GROUP BY 2 ORDER BY 2", "SELECT `order.id` AS `id`, `native_label` AS `label` FROM `a` GROUP BY 2 ORDER BY 2 ASC"},
		{"bound expression defaults remain parser names", "SELECT q.`id+1` FROM (SELECT id+1 FROM {{a}}) q", "SELECT `q`.`id+1` FROM (SELECT (`order.id` + 1) AS `id+1` FROM `a`) AS `q`"},
		{"empty schema permits constant projection", "SELECT 1 FROM {{empty}}", "SELECT 1 AS `1` FROM `empty`"},
		{"empty schema permits COUNT star", "SELECT COUNT(*) FROM {{empty}}", "SELECT COUNT(*) AS `COUNT(*)` FROM `empty`"},
		{"zero output alias sorts by its output position", "SELECT 0 AS zero FROM {{a}} ORDER BY zero", "SELECT 0 AS `zero` FROM `a` ORDER BY 1 ASC"},
		{"constant grouping alias is not aggregate ordinal", "SELECT COUNT(*) AS total,1 AS one FROM {{a}} GROUP BY one", "SELECT COUNT(*) AS `total`, 1 AS `one` FROM `a` GROUP BY (1 + 0)"},
		{"constant ordering alias uses its own output position", "SELECT id,1 AS one FROM {{a}} ORDER BY one", "SELECT `order.id` AS `id`, 1 AS `one` FROM `a` ORDER BY 2 ASC"},
		{"UNION only exposes first branch output", "SELECT q.first FROM (SELECT id AS first FROM {{a}} UNION ALL SELECT id AS second FROM {{b}}) q", "SELECT `q`.`first` FROM (SELECT * FROM (SELECT `order.id` AS `first` FROM `a` UNION ALL SELECT `id` AS `second` FROM `b`) AS `_union_result`) AS `q`"},
	} {
		t.Run(test.name, func(t *testing.T) {
			query, err := compiler.ParseSQL(test.sql)
			require.NoError(t, err)
			bindTestTableNames(query)
			resources := columnTestResources()
			before, err := json.Marshal(resources)
			require.NoError(t, err)
			require.NoError(t, BindColumns(query, resources))
			text, args, err := mariadb.ToSql(query)
			require.NoError(t, err)
			assert.Equal(t, test.want, text)
			assert.Empty(t, args)
			after, err := json.Marshal(resources)
			require.NoError(t, err)
			assert.JSONEq(t, string(before), string(after))
		})
	}
	t.Run("DISTINCT literal output aliases keep the selected sort expression", func(t *testing.T) {
		for _, test := range []struct{ sql, want string }{
			{"SELECT DISTINCT 0 AS zero FROM {{a}} ORDER BY zero", `SELECT DISTINCT CAST(0 AS BIGINT) AS "zero" FROM a ORDER BY 1 ASC NULLS FIRST`},
			{"SELECT DISTINCT 1 AS one FROM {{a}} ORDER BY one", `SELECT DISTINCT CAST(1 AS BIGINT) AS "one" FROM a ORDER BY 1 ASC NULLS FIRST`},
			{"SELECT DISTINCT id,1 AS one FROM {{a}} ORDER BY one DESC", `SELECT DISTINCT "order.id" AS "id", CAST(1 AS BIGINT) AS "one" FROM a ORDER BY 2 DESC NULLS LAST`},
			{"SELECT DISTINCT 0 AS id FROM {{a}} ORDER BY id", `SELECT DISTINCT CAST(0 AS BIGINT) AS "id" FROM a ORDER BY 1 ASC NULLS FIRST`},
			{"SELECT DISTINCT 0 AS n,1 AS N FROM {{a}} ORDER BY N,n", `SELECT DISTINCT CAST(0 AS BIGINT) AS "n", CAST(1 AS BIGINT) AS "N" FROM a ORDER BY 2 ASC NULLS FIRST, 1 ASC NULLS FIRST`},
			{"SELECT DISTINCT id,'x' AS k FROM {{a}} ORDER BY k", `SELECT DISTINCT "order.id" AS "id", 'x' AS "k" FROM a ORDER BY 2 ASC NULLS FIRST`},
			{"SELECT DISTINCT NULL AS k FROM {{a}} ORDER BY k", `SELECT DISTINCT NULL AS "k" FROM a ORDER BY 1 ASC NULLS FIRST`},
			{"SELECT DISTINCT TRUE AS k FROM {{a}} ORDER BY k DESC", `SELECT DISTINCT TRUE AS "k" FROM a ORDER BY 1 DESC NULLS LAST`},
			{"SELECT DISTINCT FALSE AS k FROM {{a}} ORDER BY k", `SELECT DISTINCT FALSE AS "k" FROM a ORDER BY 1 ASC NULLS FIRST`},
			{"SELECT DISTINCT 1.5 AS k FROM {{a}} ORDER BY k", `SELECT DISTINCT CAST(1.5 AS NUMERIC) AS "k" FROM a ORDER BY 1 ASC NULLS FIRST`},
			{"SELECT DISTINCT 'x' AS k,NULL AS K FROM {{a}} ORDER BY K,k", `SELECT DISTINCT 'x' AS "k", NULL AS "K" FROM a ORDER BY 2 ASC NULLS FIRST, 1 ASC NULLS FIRST`},
		} {
			t.Run(test.sql, func(t *testing.T) {
				query, err := compiler.ParseSQL(test.sql)
				require.NoError(t, err)
				query.FromPart.(*sb.Table).SourceIdentifier = "a"
				require.NoError(t, BindColumns(query, columnTestResources()))
				text, args, err := postgresql.ToSql(query)
				require.NoError(t, err)
				assert.Equal(t, test.want, text)
				assert.Empty(t, args)
			})
		}
	})

	for _, sql := range []string{
		"SELECT missing FROM {{a}}",
		"SELECT ID FROM {{a}}",
		"SELECT `order.id` FROM {{a}}",
		"SELECT v.hidden_id FROM {{v}} v",
		"SELECT V.id FROM {{v}} v",
		"SELECT V.* FROM {{v}} v",
		"SELECT id AS Alias FROM {{a}} ORDER BY alias",
		"SELECT id AS Alias FROM {{a}} WHERE Alias>0",
		"SELECT id AS Alias FROM {{a}} GROUP BY alias",
		"SELECT id AS Alias FROM {{a}} HAVING alias>0",
		"SELECT q.id FROM (SELECT label FROM {{a}}) q",
		"SELECT q.second FROM (SELECT id AS first FROM {{a}} UNION SELECT id AS second FROM {{b}}) q",
		"SELECT id FROM {{empty}}",
		"SELECT 1 FROM {{a}} WHERE missing IS NULL",
		"SELECT 1 FROM {{a}} GROUP BY missing",
		"SELECT 1 FROM {{a}} HAVING missing>0",
		"SELECT 1 FROM {{a}} ORDER BY missing",
		"SELECT a.id FROM {{a}} a JOIN {{b}} b ON a.id=c.id JOIN {{b}} c ON b.id=c.id",
		"SELECT a.id FROM {{a}} a JOIN ({{b}} b JOIN {{v}} v ON a.id=v.id) ON a.id=b.id",
		"SELECT a.id AS n FROM {{a}} a JOIN {{b}} b ON n=b.id",
		"SELECT CASE WHEN missing>0 THEN id ELSE label END FROM {{a}}",
		"SELECT CASE id WHEN 1 THEN missing ELSE label END FROM {{a}}",
		"SELECT CASE id WHEN 1 THEN label ELSE missing END FROM {{a}}",
		"SELECT CAST(missing AS SIGNED) FROM {{a}}",
		"SELECT ABS(missing) FROM {{a}}",
		"SELECT -missing FROM {{a}}",
		"SELECT id+missing FROM {{a}}",
		"SELECT id FROM {{a}} WHERE NOT (missing=1 OR id<>missing)",
		"SELECT id FROM {{a}} WHERE id IN (1,missing)",
		"SELECT id FROM {{a}} WHERE id BETWEEN 1 AND missing",
		"SELECT id FROM {{a}} WHERE label LIKE missing",
	} {
		t.Run("unknown column: "+sql, func(t *testing.T) {
			query, err := compiler.ParseSQL(sql)
			require.NoError(t, err)
			err = BindColumns(query, columnTestResources())
			var failure *interfaces.SourceQueryInvalidParameterError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, interfaces.SourceQueryInvalidParameterUnknownColumn, failure.Reason)
			detail, invalid := interfaces.RequestSideQueryError(err)
			assert.True(t, invalid)
			assert.True(t, strings.HasPrefix(detail, "query references an unknown column"), detail)
			assert.Nil(t, failure.Cause)
		})
	}

	for _, sql := range []string{
		"SELECT id FROM {{a}} a JOIN {{b}} b ON a.id=b.id",
		"SELECT a.id FROM {{a}} a JOIN {{b}} a ON a.id=a.id",
		"SELECT id AS n, label AS n FROM {{a}} ORDER BY n",
		"SELECT 0 AS n, 1 AS n FROM {{a}} ORDER BY n",
		"SELECT id AS n, label AS n FROM {{a}} GROUP BY n",
		"SELECT id FROM {{a}} ORDER BY 2",
		"SELECT id FROM {{a}} GROUP BY 0",
		"SELECT id FROM {{a}} GROUP BY 2",
		"SELECT * FROM {{empty}}",
		"SELECT * FROM {{a}} UNION SELECT * FROM {{b}}",
	} {
		t.Run("invalid query shape: "+sql, func(t *testing.T) {
			query, err := compiler.ParseSQL(sql)
			require.NoError(t, err)
			err = BindColumns(query, columnTestResources())
			var failure *interfaces.ConditionBuildError
			require.ErrorAs(t, err, &failure)
			assert.NotContains(t, err.Error(), "order.id")
			assert.NotContains(t, err.Error(), "hidden_id")
		})
	}

	t.Run("all structured expression children are checked", func(t *testing.T) {
		for _, expression := range []sb.SqlNode{
			&sb.Regex{Expr: &sb.Column{Name: "label"}, Pattern: &sb.Column{Name: "missing"}},
			&sb.Contains{Expr: &sb.Column{Name: "label"}, Value: &sb.Column{Name: "missing"}},
			&sb.Interval{Value: &sb.Column{Name: "missing"}, Unit: sb.IntervalDay},
			&sb.BinaryLength{Expr: &sb.Column{Name: "missing"}, NativeType: "blob"},
		} {
			query := sb.Select(expression).From(&sb.Table{ResourceID: "a"})
			var failure *interfaces.SourceQueryInvalidParameterError
			require.ErrorAs(t, BindColumns(query, columnTestResources()), &failure)
		}
	})
	t.Run("binary length binds the public field in both SQL dialects", func(t *testing.T) {
		resources := columnTestResources()
		resources["a"].SchemaDefinition = []*interfaces.Property{
			{Name: "payload", OriginalName: "native_payload", Type: interfaces.DataType_Binary},
		}
		query := sb.Select(&sb.Alias{
			Name: "payload",
			Expr: &sb.BinaryLength{Expr: &sb.Column{Name: "payload"}, NativeType: "blob"},
		}).From(&sb.Table{ResourceID: "a", SourceIdentifier: "a"})
		require.NoError(t, BindColumns(query, resources))

		mariaSQL, mariaArgs, err := mariadb.ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT OCTET_LENGTH(`native_payload`) AS `payload` FROM a", mariaSQL)
		assert.Empty(t, mariaArgs)

		pgSQL, pgArgs, err := postgresql.ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, `SELECT OCTET_LENGTH("native_payload") AS "payload" FROM a`, pgSQL)
		assert.Empty(t, pgArgs)
	})
	t.Run("nil query and missing resource metadata are safe input failures", func(t *testing.T) {
		for _, query := range []*sb.SelectBuilder{nil, sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: "missing"})} {
			var failure *interfaces.ConditionBuildError
			require.ErrorAs(t, BindColumns(query, columnTestResources()), &failure)
		}
	})
	t.Run("distinct public names sharing a native name stay qualified", func(t *testing.T) {
		resources := columnTestResources()
		resources["a"].SchemaDefinition = []*interfaces.Property{{Name: "first", OriginalName: "id"}}
		resources["b"].SchemaDefinition = []*interfaces.Property{{Name: "second", OriginalName: "id"}}
		query, err := compiler.ParseSQL("SELECT first, second FROM {{a}} a CROSS JOIN {{b}} b WHERE first=second")
		require.NoError(t, err)
		bindTestTableNames(query)
		require.NoError(t, BindColumns(query, resources))
		text, _, err := mariadb.ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT `a`.`id` AS `first`, `b`.`id` AS `second` FROM `a` AS `a` CROSS JOIN `b` AS `b` WHERE (`a`.`id` = `b`.`id`)", text)
	})
	t.Run("swapped output aliases keep source meaning with or without metadata names", func(t *testing.T) {
		for _, sourceName := range []string{"", "a"} {
			t.Run(sourceName, func(t *testing.T) {
				resources := columnTestResources()
				resources["a"].SchemaDefinition = []*interfaces.Property{{Name: "id"}, {Name: "label"}}
				query, err := compiler.ParseSQL("SELECT id AS label,label AS id FROM {{a}} ORDER BY label")
				require.NoError(t, err)
				bindTestTableNames(query)
				query.FromPart.(*sb.Table).SourceName = sourceName
				require.NoError(t, BindColumns(query, resources))
				text, _, err := mariadb.ToSql(query)
				require.NoError(t, err)
				if sourceName == "" {
					assert.Equal(t, "SELECT `_source_1`.`id` AS `label`, `label` AS `id` FROM `a` AS `_source_1` ORDER BY `_source_1`.`id` ASC", text)
				} else {
					assert.Equal(t, "SELECT `a`.`id` AS `label`, `label` AS `id` FROM `a` ORDER BY `a`.`id` ASC", text)
				}
			})
		}
	})
	t.Run("native and public names cannot redirect expanded alias ordering", func(t *testing.T) {
		resources := columnTestResources()
		resources["a"].SchemaDefinition = []*interfaces.Property{{Name: "id", OriginalName: "native_id"}, {Name: "label", OriginalName: "id"}}
		query, err := compiler.ParseSQL("SELECT id,label FROM {{a}} ORDER BY label")
		require.NoError(t, err)
		bindTestTableNames(query)
		require.NoError(t, BindColumns(query, resources))
		text, _, err := mariadb.ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT `native_id` AS `id`, `_source_1`.`id` AS `label` FROM `a` AS `_source_1` ORDER BY `_source_1`.`id` ASC", text)
	})
	t.Run("source fallback in ordering cannot resolve to another output alias", func(t *testing.T) {
		resources := columnTestResources()
		resources["a"].SchemaDefinition = []*interfaces.Property{{Name: "id", OriginalName: "native_id"}, {Name: "label", OriginalName: "id"}}
		query, err := compiler.ParseSQL("SELECT label AS native_id FROM {{a}} HAVING id>0 ORDER BY id")
		require.NoError(t, err)
		bindTestTableNames(query)
		require.NoError(t, BindColumns(query, resources))
		text, _, err := mariadb.ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT `id` AS `native_id` FROM `a` AS `_source_1` HAVING (`_source_1`.`native_id` > 0) ORDER BY `_source_1`.`native_id` ASC", text)
	})
	t.Run("missing physical names in multi-source queries get distinct safe aliases", func(t *testing.T) {
		for _, projection := range []string{"first,second", "*"} {
			resources := columnTestResources()
			resources["a"].SchemaDefinition = []*interfaces.Property{{Name: "first", OriginalName: "id"}}
			resources["b"].SchemaDefinition = []*interfaces.Property{{Name: "second", OriginalName: "id"}}
			query, err := compiler.ParseSQL("SELECT " + projection + " FROM {{a}} CROSS JOIN {{b}} WHERE first=second")
			require.NoError(t, err)
			bindTestTableNames(query)
			require.NoError(t, BindColumns(query, resources))
			text, _, err := mariadb.ToSql(query)
			require.NoError(t, err)
			assert.Equal(t, "SELECT `_source_1`.`id` AS `first`, `_source_2`.`id` AS `second` FROM `a` AS `_source_1` CROSS JOIN `b` AS `_source_2` WHERE (`_source_1`.`id` = `_source_2`.`id`)", text)
		}
	})
	t.Run("generated aliases conservatively avoid source database case collisions", func(t *testing.T) {
		resources := columnTestResources()
		resources["a"].SchemaDefinition = []*interfaces.Property{{Name: "first", OriginalName: "id"}}
		resources["b"].SchemaDefinition = []*interfaces.Property{{Name: "second", OriginalName: "id"}}
		query, err := compiler.ParseSQL("SELECT first,second FROM {{a}} CROSS JOIN {{b}} _SOURCE_1")
		require.NoError(t, err)
		bindTestTableNames(query)
		require.NoError(t, BindColumns(query, resources))
		text, _, err := mariadb.ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT `_source_2`.`id` AS `first`, `_SOURCE_1`.`id` AS `second` FROM `a` AS `_source_2` CROSS JOIN `b` AS `_SOURCE_1`", text)
	})
	t.Run("database case folding cannot change exact output and source binding", func(t *testing.T) {
		for _, test := range []struct{ sql, want string }{
			{"SELECT label AS ID FROM {{a}} HAVING id>0 ORDER BY id", "SELECT `label` AS `ID` FROM `a` AS `_source_1` HAVING (`_source_1`.`id` > 0) ORDER BY `_source_1`.`id` ASC"},
			{"SELECT id,label AS ID FROM {{a}} HAVING id>0 ORDER BY id", "SELECT `_source_1`.`id`, `label` AS `ID` FROM `a` AS `_source_1` HAVING (`_source_1`.`id` > 0) ORDER BY `_source_1`.`id` ASC"},
		} {
			resources := columnTestResources()
			resources["a"].SchemaDefinition = []*interfaces.Property{{Name: "id"}, {Name: "label"}}
			query, err := compiler.ParseSQL(test.sql)
			require.NoError(t, err)
			bindTestTableNames(query)
			require.NoError(t, BindColumns(query, resources))
			text, _, err := mariadb.ToSql(query)
			require.NoError(t, err)
			assert.Equal(t, test.want, text)
		}
	})
}

func TestBindColumnsNamesUnknownColumn(t *testing.T) {
	for sql, want := range map[string]string{
		"SELECT missing FROM {{a}}":         `query references an unknown column "missing"`,
		"SELECT a.projectname FROM {{a}} a": `query references an unknown column "a.projectname"`,
		"SELECT x.* FROM {{a}} a":           `query references an unknown column "x.*"`,
		"SELECT 1 FROM {{a}} WHERE ID=1":    `query references an unknown column "ID"`,
	} {
		detail, invalid := interfaces.RequestSideQueryError(BindColumns(mustParse(t, sql), columnTestResources()))
		assert.True(t, invalid, sql)
		assert.Equal(t, want, detail, sql)
	}
}

func mustParse(t *testing.T, sql string) *sb.SelectBuilder {
	t.Helper()
	query, err := compiler.ParseSQL(sql)
	require.NoError(t, err)
	return query
}

func columnTestResources() map[string]*interfaces.Resource {
	return map[string]*interfaces.Resource{
		"a": {EntityMetadata: interfaces.EntityMetadata{ID: "a"}, Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{
			{Name: "id", OriginalName: "order.id"}, {Name: "label", OriginalName: "native_label"},
		}},
		"b":     {EntityMetadata: interfaces.EntityMetadata{ID: "b"}, Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{{Name: "id"}}},
		"v":     {EntityMetadata: interfaces.EntityMetadata{ID: "v"}, Category: interfaces.ResourceCategoryLogicalView, SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "hidden_id"}}},
		"empty": {EntityMetadata: interfaces.EntityMetadata{ID: "empty"}, Category: interfaces.ResourceCategoryTable},
	}
}

func bindTestTableNames(node sb.SqlNode) {
	switch value := node.(type) {
	case *sb.Table:
		value.SourceIdentifier = "`" + value.ResourceID + "`"
	case *sb.SelectBuilder:
		bindTestTableNames(value.FromPart)
		for _, join := range value.JoinsPart {
			bindTestTableNames(join.Source)
		}
	case *sb.Subquery:
		bindTestTableNames(value.Query)
	case *sb.Union:
		bindTestTableNames(value.Left)
		bindTestTableNames(value.Right)
	case *sb.JoinedTable:
		bindTestTableNames(value.From)
		for _, join := range value.Joins {
			bindTestTableNames(join.Source)
		}
	}
}
