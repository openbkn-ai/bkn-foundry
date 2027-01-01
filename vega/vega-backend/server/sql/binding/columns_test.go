// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package binding

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mohae/deepcopy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table/mariadb"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table/postgresql"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/compiler"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

type functionTypeTestConnector struct{ interfaces.TableConnector }

func (functionTypeTestConnector) SQLFunctionReturnType(function *sb.Function) sb.CastType {
	if function.Name == "STR_TO_DATE" {
		return sb.CastDateTime
	}
	return ""
}

func TestBindFilterNativeTypeCandidates(t *testing.T) {
	column := &sb.Column{Qualifier: "view", Name: "recorded_at"}
	literal := &sb.TemporalLiteral{
		Time:              time.Date(2026, 8, 13, 9, 30, 0, 123456789, time.UTC),
		FractionDigits:    9,
		Inline:            true,
		OffsetText:        "2026-08-13T09:30:00.123456789Z",
		TargetNativeType:  "datetime",
		TargetNativeTypes: []string{"datetime"},
	}

	t.Run("binds nested comparisons without changing shared operands", func(t *testing.T) {
		candidates := []string{"timestamp_ns", "datetime(6)"}
		otherCandidates := []string{"datetime(3)"}
		equal := &sb.Eq{Left: column, Right: literal}
		reversed := &sb.Gt{Left: literal, Right: column}
		membership := &sb.In{Expr: column, Values: []sb.SqlNode{literal, literal}}
		between := &sb.Between{Expr: column, Lower: literal, Upper: literal}
		other := &sb.NotEq{Left: &sb.Column{Name: "checked_at"}, Right: literal}
		predicate := &sb.And{equal, &sb.Or{reversed, membership}, &sb.Not{Expr: between}, other}

		BindFilterNativeTypeCandidates(predicate, map[string][]string{"recorded_at": candidates, "checked_at": otherCandidates})

		want := *literal
		want.ComparisonNativeTypeCandidates = slices.Clone(candidates)
		candidates[0] = "changed"
		for _, bound := range []sb.SqlNode{equal.Right, reversed.Left, membership.Values[0], membership.Values[1], between.Lower, between.Upper} {
			assert.Equal(t, &want, bound)
			assert.NotSame(t, literal, bound)
		}
		want.ComparisonNativeTypeCandidates = otherCandidates
		assert.Equal(t, &want, other.Right)
		assert.Empty(t, literal.ComparisonNativeTypeCandidates)
		assert.Same(t, column, reversed.Right)
	})

	t.Run("skips unsupported operands and missing candidates", func(t *testing.T) {
		timeOnly := &sb.TemporalLiteral{TimeOnly: true}
		param := &sb.Param{Value: literal.Time}
		untargeted := &sb.Eq{Left: &sb.Column{Name: "unpublished"}, Right: literal}
		unsupported := &sb.Eq{Left: &sb.Function{Name: "TRUNC", Args: []sb.SqlNode{column}}, Right: literal}
		membership := &sb.In{Expr: column, Values: []sb.SqlNode{timeOnly, param}}
		predicate := &sb.And{nil, untargeted, unsupported, membership}

		BindFilterNativeTypeCandidates(nil, map[string][]string{"recorded_at": {"timestamp_ns"}})
		BindFilterNativeTypeCandidates(predicate, nil)
		BindFilterNativeTypeCandidates(predicate, map[string][]string{"recorded_at": {"timestamp_ns"}})

		assert.Same(t, literal, untargeted.Right)
		assert.Same(t, literal, unsupported.Right)
		assert.Same(t, timeOnly, membership.Values[0])
		assert.Same(t, param, membership.Values[1])
	})
}

func TestBindColumnsTemporalExpressionsWithoutTimestampNS(t *testing.T) {
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "observed", Type: interfaces.DataType_Datetime, OriginalType: "datetime"},
			{Name: "label", Type: interfaces.DataType_String, OriginalType: "varchar"},
		},
	}}
	for _, tc := range []struct{ expression, nativeType string }{
		{"STR_TO_DATE(label, '%Y-%m-%d')", ""},
		{"NULLIF(observed, NULL)", "datetime"},
		{"CASE WHEN label IS NULL THEN observed ELSE NULL END", "datetime"},
	} {
		t.Run(tc.expression, func(t *testing.T) {
			query := mustParse(t, "SELECT "+tc.expression+" AS at FROM {{events}} WHERE "+tc.expression+" = '2026-08-13'")
			require.NoError(t, BindColumnsWithConnector(query, resources, functionTypeTestConnector{}, false))
			literal, ok := query.WherePart[0].(*sb.Eq).Right.(*sb.TemporalLiteral)
			require.True(t, ok, "comparison should be bound as a temporal literal")
			assert.True(t, literal.DateOnly)
			assert.Empty(t, literal.ComparisonNativeTypeCandidates)
			assert.Equal(t, tc.nativeType, query.OutputNativeTypes["at"])
			assert.Empty(t, query.OutputNativeTypeCandidates)
		})
	}
}

func TestBindColumnsPreservesNativeTypeHintsForOrdinaryDates(t *testing.T) {
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "observed", Type: interfaces.DataType_Datetime, OriginalType: "datetime(6)"},
			{Name: "fallback", Type: interfaces.DataType_Date, OriginalType: "date"},
		},
	}}
	query := mustParse(t, "SELECT observed AS direct, COALESCE(observed, fallback) AS combined FROM {{events}} "+
		"WHERE COALESCE(observed, fallback) = '2026-08-13'")
	require.NoError(t, BindColumns(query, resources))
	assert.Equal(t, map[string]string{"direct": "datetime(6)"}, query.OutputNativeTypes)
	want := []string{"date", "datetime(6)"}
	assert.Equal(t, map[string][]string{"combined": want}, query.OutputNativeTypeCandidates)
	literal, ok := query.WherePart[0].(*sb.Eq).Right.(*sb.TemporalLiteral)
	require.True(t, ok)
	assert.Equal(t, want, literal.ComparisonNativeTypeCandidates)
}

func TestBindColumnsOutputNativeTypes(t *testing.T) {
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "observed", OriginalName: "event_time", Type: interfaces.DataType_Datetime, OriginalType: "timestamp_ns"},
			{Name: "plain", Type: interfaces.DataType_Datetime, OriginalType: "datetime"},
			{Name: "untyped", Type: interfaces.DataType_Datetime},
			{Name: "label", Type: interfaces.DataType_String, OriginalType: "varchar"},
		},
	}}
	for _, tc := range []struct {
		name string
		sql  string
		want map[string]string
	}{
		{
			name: "direct alias alongside text and explicit cast",
			sql:  "SELECT observed AS at, label, CAST(observed AS CHAR) AS text_at FROM {{events}}",
			want: map[string]string{"at": "timestamp_ns"},
		},
		{
			name: "qualified star uses public column names",
			sql:  "SELECT e.* FROM {{events}} e",
			want: map[string]string{"observed": "timestamp_ns", "plain": "datetime"},
		},
		{
			name: "aggregate preserves the source type through a subquery",
			sql:  "SELECT MIN(q.at) AS earliest, MAX(q.at) AS latest FROM (SELECT observed AS at FROM {{events}}) q",
			want: map[string]string{"earliest": "timestamp_ns", "latest": "timestamp_ns"},
		},
		{
			name: "coalesce and ifnull preserve an unambiguous output type",
			sql:  "SELECT COALESCE(observed, NULL) AS at, IFNULL(observed, observed) AS fallback FROM {{events}}",
			want: map[string]string{"at": "timestamp_ns", "fallback": "timestamp_ns"},
		},
		{
			name: "coalesce leaves mixed types to the dialect and non-temporal inputs to the source",
			sql:  "SELECT COALESCE(observed, plain) AS mixed, IFNULL(observed, label) AS unknown FROM {{events}}",
		},
		{
			name: "nullif inherits the first argument type",
			sql:  "SELECT NULLIF(observed, plain) AS at, NULLIF(label, observed) AS text_at FROM {{events}}",
			want: map[string]string{"at": "timestamp_ns"},
		},
		{
			name: "case merges only its result expressions",
			sql: "SELECT CASE label WHEN 'visible' THEN observed END AS implicit_null, " +
				"CASE WHEN label = 'visible' THEN observed ELSE NULL END AS explicit_null, " +
				"CASE WHEN label = 'visible' THEN observed ELSE CAST(observed AS CHAR) END AS mixed_text FROM {{events}}",
			want: map[string]string{"implicit_null": "timestamp_ns", "explicit_null": "timestamp_ns"},
		},
		{
			name: "union preserves identical types and null branches",
			sql:  "SELECT NULL AS at FROM {{events}} UNION ALL SELECT observed FROM {{events}} UNION ALL SELECT observed FROM {{events}}",
			want: map[string]string{"at": "timestamp_ns"},
		},
		{
			name: "union preserves types across null-only branch expressions",
			sql: "SELECT COALESCE(NULL, NULL) AS at FROM {{events}} UNION ALL SELECT IFNULL(NULL, NULL) FROM {{events}} " +
				"UNION ALL SELECT CASE WHEN label = 'visible' THEN NULL END FROM {{events}} UNION ALL SELECT observed FROM {{events}}",
			want: map[string]string{"at": "timestamp_ns"},
		},
		{
			name: "mixed datetime types do not inherit the first branch type",
			sql:  "SELECT q.at FROM (SELECT observed AS at FROM {{events}} UNION ALL SELECT plain FROM {{events}}) q",
		},
		{
			name: "string branch clears the hint through a nested union",
			sql:  "SELECT NULL AS at FROM {{events}} UNION ALL SELECT observed FROM {{events}} UNION ALL SELECT label FROM {{events}}",
		},
		{
			name: "duplicate output names have no type hint",
			sql:  "SELECT observed AS at, label AS at FROM {{events}}",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := mustParse(t, tc.sql)
			require.NoError(t, BindColumns(query, resources))
			if len(tc.want) == 0 {
				assert.Empty(t, query.OutputNativeTypes)
				return
			}
			assert.Equal(t, tc.want, query.OutputNativeTypes)
		})
	}
	t.Run("failed binding clears previous hints", func(t *testing.T) {
		query := mustParse(t, "SELECT observed FROM {{events}} WHERE absent = 0")
		query.OutputNativeTypes = map[string]string{"observed": "timestamp_ns"}
		query.OutputNativeTypeCandidates = map[string][]string{"mixed": {"datetime", "timestamp_ns"}}
		require.Error(t, BindColumns(query, resources))
		assert.Empty(t, query.OutputNativeTypes)
		assert.Empty(t, query.OutputNativeTypeCandidates)
	})
	for _, tc := range []struct{ name, first, second, expr string }{
		{"mixed union with datetime first", "plain", "observed", "u.at"},
		{"mixed union with timestamp_ns first", "observed", "plain", "u.at"},
		{"coalesce around a mixed union", "plain", "observed", "COALESCE(NULL, u.at)"},
		{"coalesce around a mixed union with a typed fallback", "plain", "observed", "COALESCE(u.at, CAST('2020-01-01' AS DATETIME(6)))"},
		{"ifnull around a mixed union", "plain", "observed", "IFNULL(u.at, u.at)"},
		{"nullif around a mixed union", "plain", "observed", "NULLIF(u.at, NULL)"},
		{"case around a mixed union", "plain", "observed", "CASE WHEN u.at IS NOT NULL THEN u.at ELSE NULL END"},
		{"explicit cast in a union branch", "CAST(plain AS DATETIME(6))", "observed", "u.at"},
		{"explicit cast inside a coalesce in a union branch", "COALESCE(CAST(plain AS DATETIME(6)), NULL)", "observed", "u.at"},
		{"current timestamp in a union branch", "CURRENT_TIMESTAMP", "observed", "u.at"},
		{"now with precision in a union branch", "NOW(6)", "observed", "u.at"},
		{"current timestamp in a case branch", "observed", "observed", "CASE WHEN u.at IS NOT NULL THEN u.at ELSE CURRENT_TIMESTAMP END"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := mustParse(t, "SELECT "+tc.expr+" AS output_at FROM (SELECT "+tc.first+" AS at FROM {{events}} UNION ALL SELECT "+
				tc.second+" FROM {{events}} UNION ALL SELECT NULL FROM {{events}}) u WHERE "+tc.expr+" = '2026-08-13 09:30:00.123456789'")
			require.NoError(t, BindColumns(query, resources))
			literal, ok := query.WherePart[0].(*sb.Eq).Right.(*sb.TemporalLiteral)
			require.True(t, ok)
			assert.Equal(t, []string{"datetime", "timestamp_ns"}, literal.ComparisonNativeTypeCandidates)
			assert.Equal(t, 123456789, literal.Time.Nanosecond())
			assert.Empty(t, query.OutputNativeTypes)
			assert.Equal(t, map[string][]string{"output_at": {"datetime", "timestamp_ns"}}, query.OutputNativeTypeCandidates)
		})
	}
	t.Run("date functions and DATE cast have the same union candidates", func(t *testing.T) {
		for _, branch := range []string{"DATE(plain)", "CAST(plain AS DATE)", "CURDATE()"} {
			query := mustParse(t, "SELECT q.at FROM (SELECT "+branch+" AS at FROM {{events}} UNION ALL SELECT observed FROM {{events}}) q "+
				"WHERE q.at = '2026-08-13 09:30:00.123456789'")
			require.NoError(t, BindColumns(query, resources))
			literal, ok := query.WherePart[0].(*sb.Eq).Right.(*sb.TemporalLiteral)
			require.True(t, ok)
			assert.Equal(t, []string{"date", "timestamp_ns"}, literal.ComparisonNativeTypeCandidates)
			assert.Equal(t, map[string][]string{"at": {"date", "timestamp_ns"}}, query.OutputNativeTypeCandidates)
		}
	})
	for _, tc := range []struct {
		name, sql  string
		textResult bool
	}{
		{name: "literal date format", sql: "SELECT STR_TO_DATE(label, '%Y-%m-%d %%H') AS at FROM {{events}} UNION ALL SELECT observed FROM {{events}}"},
		{name: "literal datetime format", sql: "SELECT STR_TO_DATE(label, '%Y-%m-%d %H:%i:%s') AS at FROM {{events}} UNION ALL SELECT observed FROM {{events}}"},
		{name: "calculated format", sql: "SELECT STR_TO_DATE(label, CONCAT('%Y-%m-', '%d')) AS at FROM {{events}} UNION ALL SELECT observed FROM {{events}}"},
		{name: "nested union with day of year", sql: "SELECT observed AS at FROM {{events}} UNION ALL SELECT STR_TO_DATE(label, '%Y-%j') FROM {{events}} UNION ALL SELECT plain FROM {{events}}"},
		{name: "format column in case", sql: "SELECT CASE WHEN label IS NULL THEN observed ELSE STR_TO_DATE(label, label) END AS at FROM {{events}}"},
		{name: "time format in coalesce", sql: "SELECT COALESCE(STR_TO_DATE(label, '%H:%i:%s'), NULL, observed) AS at FROM {{events}}"},
		{name: "cast to text", sql: "SELECT CAST(STR_TO_DATE(label, '%Y-%m-%d') AS CHAR) AS at FROM {{events}} UNION ALL SELECT observed FROM {{events}}", textResult: true},
	} {
		t.Run("dialect return type for "+tc.name, func(t *testing.T) {
			query := mustParse(t, "SELECT u.at FROM ("+tc.sql+") u WHERE u.at = '2026-08-13 09:30:00.123456789'")
			require.NoError(t, BindColumnsWithConnector(query, resources, functionTypeTestConnector{}, false))
			assert.Empty(t, query.OutputNativeTypes)
			if tc.textResult {
				assert.Empty(t, query.OutputNativeTypeCandidates)
				return
			}
			want := []string{"datetime", "timestamp_ns"}
			assert.Equal(t, map[string][]string{"at": want}, query.OutputNativeTypeCandidates)
			literal, ok := query.WherePart[0].(*sb.Eq).Right.(*sb.TemporalLiteral)
			require.True(t, ok)
			assert.Equal(t, want, literal.ComparisonNativeTypeCandidates)
		})
	}
	t.Run("dynamic function type is left to the source without a dialect resolver", func(t *testing.T) {
		query := mustParse(t, "SELECT at FROM (SELECT STR_TO_DATE(label, label) AS at FROM {{events}} "+
			"UNION ALL SELECT observed FROM {{events}}) u WHERE at = '2026-08-13 09:30:00.123456789'")
		require.NoError(t, BindColumns(query, resources))
		assert.Empty(t, query.OutputNativeTypes)
		assert.Empty(t, query.OutputNativeTypeCandidates)
		assert.IsType(t, &sb.Literal{}, query.WherePart[0].(*sb.Eq).Right)
	})
	t.Run("mixed coalesce keeps only verified temporal candidates", func(t *testing.T) {
		query := mustParse(t, "SELECT COALESCE(observed, plain) AS result, "+
			"IFNULL(plain, observed) AS reversed, COALESCE(observed, label) AS with_text, "+
			"COALESCE(observed, NOW()) AS with_now, COALESCE(observed, untyped) AS unknown_type "+
			"FROM {{events}} WHERE COALESCE(observed, plain) = '2026-08-13 09:30:00.123456789'")
		require.NoError(t, BindColumns(query, resources))
		literal, ok := query.WherePart[0].(*sb.Eq).Right.(*sb.TemporalLiteral)
		require.True(t, ok)
		assert.Equal(t, []string{"datetime", "timestamp_ns"}, literal.ComparisonNativeTypeCandidates)
		assert.Empty(t, query.OutputNativeTypes)
		assert.Equal(t, map[string][]string{
			"result": {"datetime", "timestamp_ns"}, "reversed": {"datetime", "timestamp_ns"},
			"with_now": {"datetime", "timestamp_ns"},
		}, query.OutputNativeTypeCandidates)
	})
	t.Run("duplicate output names clear mixed union hints", func(t *testing.T) {
		query := mustParse(t, "SELECT u.at AS duplicate, 'text' AS duplicate FROM "+
			"(SELECT plain AS at FROM {{events}} UNION ALL SELECT observed FROM {{events}}) u")
		require.NoError(t, BindColumns(query, resources))
		assert.Empty(t, query.OutputNativeTypes)
		assert.Empty(t, query.OutputNativeTypeCandidates)
	})
}

func TestBindColumnsPreservesNativeTemporalPredicates(t *testing.T) {
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "calendar_day", Type: interfaces.DataType_Date, OriginalType: "date"},
			{Name: "local_time", Type: interfaces.DataType_Datetime, OriginalType: "datetime2(7)"},
			{Name: "observed", Type: interfaces.DataType_Datetime, OriginalType: "datetimeoffset(7)"},
			{Name: "label", Type: interfaces.DataType_String},
		},
	}}
	for _, predicate := range []string{
		"label = '2026-02-30'",
		"label IN ('2026-08-13', '2026-08-13T09:30:00.1234567890')",
		"label BETWEEN '2026-08-13' AND '2026-08-14'",
		"observed IN ('2026-08-13', label)",
		"observed BETWEEN '2026-08-13' AND label",
		"calendar_day = '20260813'",
		"observed > -1704067200000.5",
		"DATE('08/13/2026') = calendar_day",
		"'2026-08-13' NOT IN (calendar_day, local_time, observed, '2026-08-13T09:30:00', NULL)",
		"'2026-08-13T10:30:00' NOT BETWEEN local_time AND observed",
		"'2026-08-13' IN (observed, label" + strings.Repeat(",'2026-08-13T09:30:00'", 700) + ")",
	} {
		name := predicate
		if len(name) > 128 {
			name = "long mixed date list"
		}
		t.Run(name, func(t *testing.T) {
			query := mustParse(t, "SELECT observed FROM {{events}} WHERE "+predicate)
			before := deepcopy.Copy(query.WherePart)
			require.NoError(t, BindColumns(query, resources))
			assert.Equal(t, before, query.WherePart)
		})
	}
}

func TestBindColumnsRejectsInvalidTemporalParameters(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "created_at", OriginalType: "timestamp(6)", Type: interfaces.DataType_Timestamp},
		},
	}}
	for _, value := range []any{
		"20240101", "2024-02-30", "0000-01-01", "2024-01-01T10:00:00.1234567891",
		"2024-01-01T10:00:00.1000000000Z", "2026-08-13t09:30:00.1234567891+08:00", "2024-01-01T10:00:00,123",
		json.Number("1704067200000.5"), json.Number("-1704067200000.5"),
	} {
		query := sb.Select(&sb.Column{Name: "created_at"}).From(&sb.Table{ResourceID: "events"}).
			Where(&sb.GtOrEq{Left: &sb.Column{Name: "created_at"}, Right: &sb.Param{Value: value}})
		var failure *interfaces.TemporalFormatError
		require.ErrorAs(t, BindColumns(query, resources), &failure, "%v", value)
	}
}

func TestBindColumnsTemporalStrings(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "calendar_day", Type: interfaces.DataType_Date, OriginalType: "date"},
			{Name: "observed", Type: interfaces.DataType_Datetime, OriginalType: "datetimeoffset(7)"},
			{Name: "clock", Type: interfaces.DataType_Time, OriginalType: "time(6)"},
			{Name: "label", Type: interfaces.DataType_String},
		},
	}}
	t.Run("types are decided by the string and the predicate", func(t *testing.T) {
		query := mustParse(t, "SELECT calendar_day FROM {{events}} WHERE calendar_day >= '2024-01-31' "+
			"AND observed IN ('2026-08-13 09:30:00.123456789', NULL) "+
			"AND clock BETWEEN '09:30:00.123456789' AND '10:00:00' AND label = '2024-01-31'")
		require.NoError(t, BindColumns(query, resources))
		filter := *query.WherePart[0].(*sb.And)
		date, ok := filter[0].(*sb.GtOrEq).Right.(*sb.TemporalLiteral)
		require.True(t, ok)
		assert.True(t, date.DateOnly)
		assert.True(t, date.Inline)
		assert.Equal(t, "date", date.TargetNativeType)
		timestamp, ok := filter[1].(*sb.In).Values[0].(*sb.TemporalLiteral)
		require.True(t, ok)
		assert.Equal(t, "datetimeoffset(7)", timestamp.TargetNativeType)
		assert.Equal(t, "2026-08-13T09:30:00.123456789", timestamp.WallClockText())
		between := filter[2].(*sb.Between)
		clock, ok := between.Lower.(*sb.TemporalLiteral)
		require.True(t, ok)
		assert.True(t, clock.TimeOnly)
		assert.Equal(t, "09:30:00.123456789", clock.WallClockText())
		assert.IsType(t, &sb.TemporalLiteral{}, between.Upper)
		assert.IsType(t, &sb.Literal{}, filter[3].(*sb.Eq).Right)
	})
	t.Run("confirmed temporal literals reject a tenth fractional digit", func(t *testing.T) {
		for _, expr := range []string{
			"observed = '2026-08-13T09:30:00.1234567890'",
			"observed IN ('20260813', '2026-08-13T09:30:00.1234567890')",
			"observed IN ('2026-08-13T09:30:00.1234567890', '20260813')",
			"observed BETWEEN '20260813' AND '2026-08-13T09:30:00.1234567890'",
			"observed IN (label, '2026-08-13T09:30:00.1234567890')",
			"clock IN ('09:30:00.1234567890')",
			"clock IN ('24:30:00.1234567890', '24:30:00')",
			"clock BETWEEN '-24:30:00.1234567890' AND '120:30:00'",
			"clock = CAST('120:30:00.1234567890' AS TIME)",
			"clock = CAST('1 09:30:00.1234567890' AS TIME)",
			"CAST('2026-08-13T09:30:00.1234567890' AS DATE) = calendar_day",
			"DATE('2026-08-13T09:30:00.1234567890') = calendar_day",
		} {
			t.Run(expr, func(t *testing.T) {
				query := mustParse(t, "SELECT calendar_day FROM {{events}} WHERE "+expr)
				var formatErr *interfaces.TemporalFormatError
				require.ErrorAs(t, BindColumns(query, resources), &formatErr)
			})
		}
	})
	t.Run("duration parameters reject a tenth fractional digit", func(t *testing.T) {
		for _, predicate := range []string{"clock = 'value'", "clock = CAST('value' AS TIME)"} {
			query := mustParse(t, "SELECT clock FROM {{events}} WHERE "+predicate)
			comparison := query.WherePart[0].(*sb.Eq)
			param := &sb.Param{Value: "24:30:00.1234567890"}
			if cast, ok := comparison.Right.(*sb.Cast); ok {
				cast.Expr = param
			} else {
				comparison.Right = param
			}
			var formatErr *interfaces.TemporalFormatError
			require.ErrorAs(t, BindColumns(query, resources), &formatErr, predicate)
		}
	})
	t.Run("valid native TIME durations remain SQL text literals", func(t *testing.T) {
		query := mustParse(t, "SELECT CAST('-24:30:00.123456789' AS TIME) AS duration "+
			"FROM {{events}} WHERE clock IN ('24:30:00.123456789', '120:30:00')")
		bindTestTableNames(query)
		original, originalArgs, err := mariadb.ToSql(query)
		require.NoError(t, err)
		require.NoError(t, BindColumns(query, resources))
		sql, args, err := mariadb.ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, original, sql)
		assert.Empty(t, originalArgs)
		assert.Empty(t, args)
	})
	t.Run("DATE and CAST share recognized dates", func(t *testing.T) {
		query := mustParse(t, "SELECT DATE('2026-08-13T20:30:00Z') AS day, "+
			"CAST('2026-08-13T20:30:00Z' AS DATE) AS cast_day, "+
			"DATE('2026-08-13T23:59:59.999999999') AS midnight FROM {{events}}")
		require.NoError(t, BindColumns(query, resources))
		query.FromPart.(*sb.Table).SourceIdentifier = `"events"`
		sql, args, err := postgresql.ToSql(query)
		require.NoError(t, err)
		assert.Contains(t, sql, `CAST('2026-08-14' AS DATE) AS "day", CAST('2026-08-14' AS DATE) AS "cast_day"`)
		assert.Contains(t, sql, `CAST('2026-08-14' AS DATE) AS "midnight"`)
		assert.Empty(t, args)
	})
	t.Run("MySQL casts retain each original fraction and its binding form", func(t *testing.T) {
		query := mustParse(t, "SELECT CAST('09:30:00.999999999' AS TIME) AS cast_clock, "+
			"CAST(CAST('2026-08-13T23:59:59.999999999' AS DATETIME) AS DATE) AS day, "+
			"DATE('2026-08-13T15:59:59.999999999Z') AS bound_day, "+
			"CAST('9999-12-31T23:59:59.999999999' AS DATE) AS last_day FROM {{events}}")
		date := query.ColumnsPart[2].(*sb.Alias).Expr.(*sb.Function)
		date.Args[0] = &sb.Param{Value: date.Args[0].(*sb.Literal).Value}
		require.NoError(t, BindColumns(query, resources))
		bindTestTableNames(query)
		sql, args, err := mariadb.ToSql(query)
		require.NoError(t, err)
		assert.Contains(t, sql, "CAST('09:30:00.999999999' AS TIME(0))")
		assert.Contains(t, sql, "CAST(CAST('2026-08-13T23:59:59.999999999' AS DATETIME) AS DATE)")
		assert.Contains(t, sql, "CAST(CAST(? AS CHAR) AS DATE)")
		assert.Contains(t, sql, "CAST('9999-12-31T23:59:59.999999999' AS DATE)")
		assert.Equal(t, []any{"2026-08-13T23:59:59.999999999"}, args)
	})
	t.Run("PostgreSQL rejects overflow from a folded calendar CAST", func(t *testing.T) {
		for _, expr := range []string{
			"CAST('9999-12-31T23:59:59.999999999' AS DATETIME)",
			"CAST('9999-12-31T23:59:59.999999999' AS DATE)",
			"DATE(CAST('9999-12-31T23:59:59.999999999' AS DATETIME))",
		} {
			query := mustParse(t, "SELECT "+expr+" AS value FROM {{events}}")
			require.NoError(t, BindColumns(query, resources))
			bindTestTableNames(query)
			_, _, err := postgresql.ToSql(query)
			var formatErr *interfaces.TemporalFormatError
			require.ErrorAs(t, err, &formatErr, expr)
		}
	})
	t.Run("explicit date conversion drops the clock and datetime uses the cast precision", func(t *testing.T) {
		query := mustParse(t, "SELECT CAST('2026-08-13 23:59:59.999999' AS DATE) AS day, "+
			"CAST('2026-08-13 23:59:59.999999' AS DATETIME) AS stamp, "+
			"CAST('09:30:00.500000' AS TIME) AS cast_clock FROM {{events}}")
		require.NoError(t, BindColumns(query, resources))
		day := query.ColumnsPart[0].(*sb.Alias).Expr.(*sb.Cast).Expr.(*sb.TemporalLiteral)
		stamp := query.ColumnsPart[1].(*sb.Alias).Expr.(*sb.Cast).Expr.(*sb.TemporalLiteral)
		assert.Equal(t, "2026-08-13", day.WallClockText())
		assert.Equal(t, "2026-08-14T00:00:00", stamp.WallClockText())
		clock := query.ColumnsPart[2].(*sb.Alias).Expr.(*sb.Cast).Expr.(*sb.TemporalLiteral)
		assert.Equal(t, "09:30:01", clock.WallClockText())
	})
	t.Run("explicit CAST rounds the input to MySQL microseconds before the target precision", func(t *testing.T) {
		query := mustParse(t, "SELECT CAST('2026-08-13 23:59:59.999999999' AS DATE) AS day, "+
			"CAST('2026-08-13 09:30:00.499999999' AS DATETIME) AS stamp, "+
			"CAST('2026-08-13 09:30:00.123499999' AS DATETIME(3)) AS scaled, "+
			"CAST('09:30:00.499999999' AS TIME) AS cast_clock, "+
			"CAST('23:59:59.499999999' AS TIME) AS last_clock FROM {{events}}")
		require.NoError(t, BindColumns(query, resources))
		for i, want := range []string{"2026-08-14", "2026-08-13T09:30:01", "2026-08-13T09:30:00.124", "09:30:01", "23:59:59.500000"} {
			cast := query.ColumnsPart[i].(*sb.Alias).Expr.(*sb.Cast)
			literal := cast.Expr.(*sb.TemporalLiteral)
			assert.Equal(t, want, literal.WallClockText())
			assert.True(t, literal.Inline)
		}
	})
	t.Run("reverse IN resolves date columns and their NULL values", func(t *testing.T) {
		query := mustParse(t, "SELECT calendar_day FROM {{events}} WHERE '2024-01-31' IN (calendar_day, NULL)")
		require.NoError(t, BindColumns(query, resources))
		date, ok := query.WherePart[0].(*sb.In).Expr.(*sb.TemporalLiteral)
		require.True(t, ok)
		assert.True(t, date.DateOnly)
		assert.Equal(t, "date", date.TargetNativeType)
	})
	t.Run("comparison annotates the cast without annotating its projection", func(t *testing.T) {
		query := mustParse(t, "SELECT CAST('2026-08-13 09:30:00.12351' AS DATETIME(3)) AS stamp "+
			"FROM {{events}} HAVING observed = stamp")
		require.NoError(t, BindColumns(query, resources))
		projection := query.ColumnsPart[0].(*sb.Alias).Expr.(*sb.Cast)
		cast := query.HavingPart[0].(*sb.Eq).Right.(*sb.Cast)
		literal := cast.Expr.(*sb.TemporalLiteral)
		assert.Equal(t, "datetimeoffset(7)", literal.TargetNativeType)
		assert.True(t, literal.Inline)
		assert.Equal(t, "2026-08-13T09:30:00.124", literal.WallClockText())
		assert.Equal(t, []uint64{3}, cast.Parameters)
		assert.Empty(t, projection.Expr.(*sb.TemporalLiteral).TargetNativeType)
	})
	t.Run("comparison annotates a bound calendar CAST while retaining its parameter", func(t *testing.T) {
		query := mustParse(t, "SELECT observed FROM {{events}} WHERE observed = CAST('2026-08-13 09:30:00' AS DATETIME) "+
			"AND observed = CAST(CAST('2026-08-13 09:30:00' AS DATE) AS DATETIME)")
		param := &sb.Param{Value: "2026-08-13 01:30:00.499999999Z"}
		filter := *query.WherePart[0].(*sb.And)
		filter[0].(*sb.Eq).Right.(*sb.Cast).Expr = param
		filter[1].(*sb.Eq).Right.(*sb.Cast).Expr.(*sb.Cast).Expr = param
		require.NoError(t, BindColumns(query, resources))
		for i, want := range []string{"2026-08-13T09:30:01", "2026-08-13T00:00:00"} {
			cast := filter[i].(*sb.Eq).Right.(*sb.Cast)
			literal, ok := cast.Expr.(*sb.TemporalLiteral)
			require.True(t, ok)
			assert.Equal(t, "datetimeoffset(7)", literal.TargetNativeType)
			assert.Equal(t, want, literal.WallClockText())
			assert.False(t, literal.Inline)
		}
	})
	t.Run("IN and BETWEEN preserve the kinds of mixed operands", func(t *testing.T) {
		query := mustParse(t, "SELECT observed FROM {{events}} WHERE observed IN ('2026-08-13', '2026-08-14') "+
			"AND clock BETWEEN '09:30:00' AND '10:00:00'")
		filter := *query.WherePart[0].(*sb.And)
		in := filter[0].(*sb.In)
		in.Values[1] = &sb.Param{Value: "2026-08-14"}
		between := filter[1].(*sb.Between)
		between.Upper = &sb.Param{Value: "10:00:00"}
		require.NoError(t, BindColumns(query, resources))
		for i, node := range []sb.SqlNode{in.Values[0], in.Values[1], between.Lower, between.Upper} {
			literal, ok := node.(*sb.TemporalLiteral)
			require.True(t, ok, "operand %d", i)
			assert.Equal(t, i%2 == 0, literal.Inline)
		}
		assert.Equal(t, "datetimeoffset(7)", in.Values[0].(*sb.TemporalLiteral).TargetNativeType)
		assert.Equal(t, "datetimeoffset(7)", in.Values[1].(*sb.TemporalLiteral).TargetNativeType)
		assert.True(t, between.Upper.(*sb.TemporalLiteral).TimeOnly)
	})
	t.Run("native clock parameters participate in temporal comparisons", func(t *testing.T) {
		query := mustParse(t, "SELECT clock FROM {{events}} WHERE clock IN ('08:30:00', '09:30:00') "+
			"AND clock BETWEEN '08:30:00' AND '10:00:00' AND clock = '09:30:00'")
		filter := *query.WherePart[0].(*sb.And)
		in := filter[0].(*sb.In)
		between := filter[1].(*sb.Between)
		equal := filter[2].(*sb.Eq)
		clock := &sb.Param{Value: time.Date(2026, time.August, 13, 9, 30, 0, 123456789, time.UTC)}
		in.Values[1], between.Lower, between.Upper, equal.Right = clock, clock, clock, clock
		require.NoError(t, BindColumns(query, resources))
		original, ok := in.Values[0].(*sb.TemporalLiteral)
		assert.True(t, ok)
		if ok {
			assert.True(t, original.Inline)
		}
		for _, node := range []sb.SqlNode{in.Values[1], between.Lower, between.Upper, equal.Right} {
			literal, ok := node.(*sb.TemporalLiteral)
			if assert.True(t, ok) {
				assert.True(t, literal.TimeOnly)
				assert.False(t, literal.Inline)
				assert.Equal(t, "09:30:00.123456789", literal.WallClockText())
			}
		}
	})
	t.Run("unrecognized parameters leave mixed literals alone", func(t *testing.T) {
		query := mustParse(t, "SELECT observed FROM {{events}} WHERE observed IN ('2026-08-13', 'not a date')")
		in := query.WherePart[0].(*sb.In)
		literal := in.Values[0]
		param := &sb.Param{Value: "not a date"}
		in.Values[1] = param
		require.NoError(t, BindColumns(query, resources))
		assert.Same(t, literal, in.Values[0])
		assert.Same(t, param, in.Values[1])
	})
	t.Run("nested calendar casts apply each conversion in order", func(t *testing.T) {
		query := mustParse(t, "SELECT CAST(CAST('2026-08-13 23:59:59.999999' AS DATETIME) AS DATE) AS next_day "+
			"FROM {{events}} WHERE observed = CAST(CAST('2026-08-13 09:30:00' AS DATE) AS DATETIME)")
		require.NoError(t, BindColumns(query, resources))
		selected := query.ColumnsPart[0].(*sb.Alias).Expr.(*sb.Cast)
		literal, ok := selected.Expr.(*sb.TemporalLiteral)
		require.True(t, ok)
		assert.Equal(t, "2026-08-14", literal.WallClockText())
		comparison := query.WherePart[0].(*sb.Eq).Right.(*sb.Cast)
		literal, ok = comparison.Expr.(*sb.TemporalLiteral)
		require.True(t, ok)
		assert.Equal(t, "2026-08-13T00:00:00", literal.WallClockText())
		assert.True(t, literal.Inline)
		assert.Equal(t, "datetimeoffset(7)", literal.TargetNativeType)
	})
	t.Run("nested casts retain unsupported precision for dialect validation", func(t *testing.T) {
		query := mustParse(t, "SELECT CAST(CAST('2026-08-13' AS DATETIME(10)) AS DATE) AS day FROM {{events}}")
		bindTestTableNames(query)
		require.NoError(t, BindColumns(query, resources))
		_, _, err := mariadb.ToSql(query)
		require.ErrorContains(t, err, "temporal precision is out of range")
	})
}

func TestBindColumnsPreservesTemporalLiteralAndParameter(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "observed", Type: interfaces.DataType_Datetime},
			{Name: "clock", Type: interfaces.DataType_Time},
		},
	}}
	for _, dialect := range []struct {
		name         string
		render       func(*sb.SelectBuilder) (string, []any, error)
		table        string
		datetimeCast string
		timeCast     string
		parameter    string
		dateCastSQL  string
	}{
		{"MariaDB/MySQL", mariadb.ToSql, "`events`", "DATETIME(6)", "TIME(6)", "?", "CAST('2026-08-13T09:30:00' AS DATE)"},
		{"PostgreSQL", postgresql.ToSql, `"events"`, "TIMESTAMP", "TIME", "$1", "CAST('2026-08-13' AS DATE)"},
	} {
		t.Run(dialect.name, func(t *testing.T) {
			query := mustParse(t, "SELECT CAST('2026-08-13 09:30:00' AS DATE) AS day FROM {{events}} "+
				"WHERE observed IN ('2026-08-13') AND clock BETWEEN '09:30:00' AND '10:00:00' "+
				"AND observed > '2026-08-12' AND observed <= '2026-08-14T10:00:00.123456'")
			filter := *query.WherePart[0].(*sb.And)
			filter[2].(*sb.Gt).Right = &sb.Param{Value: "2026-08-12"}
			require.NoError(t, BindColumns(query, resources))
			query.FromPart.(*sb.Table).SourceIdentifier = dialect.table

			sql, args, err := dialect.render(query)
			require.NoError(t, err)
			assert.Equal(t, []any{"2026-08-12"}, args)
			assert.Contains(t, sql, "IN (CAST('2026-08-13' AS DATE))")
			assert.Contains(t, sql, "BETWEEN CAST('09:30:00' AS "+dialect.timeCast+") AND CAST('10:00:00' AS "+dialect.timeCast+")")
			assert.Contains(t, sql, "> CAST("+dialect.parameter+" AS DATE)")
			assert.Contains(t, sql, "<= CAST('2026-08-14T10:00:00.123456' AS "+dialect.datetimeCast+")")
			assert.Contains(t, sql, "SELECT "+dialect.dateCastSQL)
		})
	}
}

func TestBindColumnsDateParametersRequireDeploymentTimeZone(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Invalid/Zone") {
		return
	}
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "created_at", OriginalType: "timestamp(6)", Type: interfaces.DataType_Timestamp},
		},
	}}
	const statement = "SELECT created_at FROM {{events}} WHERE created_at >= '2024-01-01'"
	var zoneErr *interfaces.ServerTimeZoneError
	require.ErrorAs(t, BindColumns(mustParse(t, statement), resources), &zoneErr)

	query := mustParse(t, statement)
	query.WherePart[0].(*sb.GtOrEq).Right = &sb.Param{Value: "2024-01-01"}
	require.ErrorAs(t, BindColumns(query, resources), &zoneErr)
}

func temporalTestLiteral(t *testing.T, text, zone string) *sb.TemporalLiteral {
	t.Helper()
	location, err := time.LoadLocation(zone)
	require.NoError(t, err)
	dateOnly := len(text) == len(time.DateOnly)
	layout := "2006-01-02T15:04:05"
	if dateOnly {
		layout = time.DateOnly
		location = time.UTC
	}
	value, err := time.ParseInLocation(layout, text, location)
	require.NoError(t, err)
	_, fraction, _ := strings.Cut(text, ".")
	return &sb.TemporalLiteral{Time: value, DateOnly: dateOnly, FractionDigits: len(fraction)}
}

func TestBindCalendarParameters(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "observed", Type: interfaces.DataType_Datetime, OriginalType: "datetimeoffset(7)"},
			{Name: "fallback", Type: interfaces.DataType_Datetime, OriginalType: "DATETIMEOFFSET(3)"},
			{Name: "local_time", Type: interfaces.DataType_Datetime, OriginalType: "datetime2(7)"},
		},
	}}
	for _, tc := range []struct {
		subject, target              string
		targetTypes, comparisonTypes []string
	}{
		{"observed", "datetimeoffset(7)", nil, nil},
		{"IFNULL(observed, fallback)", "datetimeoffset(7)", nil, []string{"DATETIMEOFFSET(3)", "datetimeoffset(7)"}},
		{"COALESCE(observed, local_time)", "", []string{"datetimeoffset(7)", "datetime2(7)"}, []string{"datetime2(7)", "datetimeoffset(7)"}},
		{"MAX(observed)", "datetimeoffset(7)", nil, nil},
	} {
		t.Run(tc.subject, func(t *testing.T) {
			query := mustParse(t, "SELECT observed FROM {{events}} WHERE "+tc.subject+" >= '2026-08-13T02:12:30.123456789Z'")
			condition := query.WherePart[0].(*sb.GtOrEq)
			value := condition.Right.(*sb.Literal).Value
			condition.Right = &sb.Param{Value: value}
			require.NoError(t, BindColumns(query, resources))
			want := temporalTestLiteral(t, "2026-08-13T10:12:30.123456789", "Asia/Shanghai")
			want.TargetNativeType = tc.target
			want.TargetNativeTypes = tc.targetTypes
			want.ComparisonNativeTypeCandidates = tc.comparisonTypes
			assert.Equal(t, want, condition.Right)
		})
	}
	t.Run("DATE function parameter", func(t *testing.T) {
		query := mustParse(t, "SELECT DATE('2026-08-13T01:30:00Z') AS day FROM {{events}}")
		date := query.ColumnsPart[0].(*sb.Alias).Expr.(*sb.Function)
		date.Args[0] = &sb.Param{Value: date.Args[0].(*sb.Literal).Value}
		require.NoError(t, BindColumns(query, resources))
		cast := query.ColumnsPart[0].(*sb.Alias).Expr.(*sb.Cast)
		assert.Equal(t, sb.CastDate, cast.Type)
		want := temporalTestLiteral(t, "2026-08-13T09:30:00", "Asia/Shanghai")
		want.DateOnly = true
		assert.Equal(t, want, cast.Expr)
		assert.Equal(t, &sb.Param{Value: "2026-08-13T09:30:00"}, cast.UnfoldedExpr)
	})
}

func TestBindColumnsPostgresqlOffsetLiterals(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "zoned", Type: interfaces.DataType_Timestamp, OriginalType: "timestamptz"},
			{Name: "precise", Type: interfaces.DataType_Timestamp, OriginalType: "timestamp(6) with time zone"},
			{Name: "plain", Type: interfaces.DataType_Datetime, OriginalType: "timestamp without time zone"},
		},
	}}
	for _, tc := range []struct{ name, predicate, wantSQL string }{
		{"comparison", "zoned >= '2024-01-01T00:00:00+08:00'", `"zoned" >= CAST('2024-01-01T00:00:00+08:00' AS TIMESTAMPTZ)`},
		{"membership", "precise IN ('2024-01-01T00:00:00.123456789Z')", `"precise" IN (CAST('2024-01-01T00:00:00.123456789Z' AS TIMESTAMPTZ))`},
		{"range", "zoned BETWEEN '2024-01-01 00:00:00+08:00' AND '2024-01-01T00:00:00Z'", `"zoned" BETWEEN CAST('2024-01-01 00:00:00+08:00' AS TIMESTAMPTZ) AND CAST('2024-01-01T00:00:00Z' AS TIMESTAMPTZ)`},
		{"mixed native types", "COALESCE(plain, zoned) >= '2024-01-01T00:00:00+08:00'", `COALESCE("plain", "zoned") >= CAST('2024-01-01T00:00:00+08:00' AS TIMESTAMPTZ)`},
		{"literal without offset", "zoned >= '2024-01-01T00:00:00'", `"zoned" >= CAST('2024-01-01T00:00:00' AS TIMESTAMP)`},
		{"column without time zone", "plain >= '2024-01-01T00:00:00+08:00'", `"plain" >= CAST('2024-01-01T00:00:00' AS TIMESTAMP)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := mustParse(t, "SELECT zoned FROM {{events}} WHERE "+tc.predicate)
			require.NoError(t, BindColumns(query, resources))
			query.FromPart.(*sb.Table).SourceIdentifier = `"events"`
			text, args, err := postgresql.ToSql(query)
			require.NoError(t, err)
			assert.Contains(t, text, tc.wantSQL)
			assert.Empty(t, args)
		})
	}
}

func TestBindColumnsPostgresqlUnionTemporalPredicates(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "plain", Type: interfaces.DataType_Datetime, OriginalType: "timestamp without time zone"},
			{Name: "zoned", Type: interfaces.DataType_Timestamp, OriginalType: "timestamptz"},
			{Name: "calendar_date", Type: interfaces.DataType_Date, OriginalType: "date"},
		},
	}}
	for _, tc := range []struct {
		name, first, second, predicate, wantSQL string
		args                                    []any
	}{
		{"mixed time zones", "plain", "zoned", "u.at <= '2026-08-13T03:00:00.123456789Z'", `("u"."at" <= CAST($1 AS TIMESTAMP))`,
			[]any{temporalTestLiteral(t, "2026-08-13T11:00:00.123456789", "Asia/Shanghai").Time}},
		{"date expression and zoned column", "DATE(plain)", "zoned", "u.at <= '2026-08-13T03:00:00Z'", `("u"."at" <= CAST($1 AS TIMESTAMP))`,
			[]any{temporalTestLiteral(t, "2026-08-13T11:00:00", "Asia/Shanghai").Time}},
		{"date-only output compared with datetime", "DATE(plain)", "calendar_date", "u.at <= '2026-08-13T03:00:00Z'", `("u"."at" <= CAST($1 AS TIMESTAMP))`,
			[]any{temporalTestLiteral(t, "2026-08-13T11:00:00", "Asia/Shanghai").Time}},
		{"mixed calendar types", "plain", "calendar_date", "u.at BETWEEN '2026-08-13' AND '2026-08-14T03:00:00'", `("u"."at" BETWEEN CAST($1 AS DATE) AND CAST($2 AS TIMESTAMP))`,
			[]any{"2026-08-13", temporalTestLiteral(t, "2026-08-14T03:00:00", "Asia/Shanghai").Time}},
		{"same time type", "plain", "plain", "u.at <= '2026-08-13T03:00:00Z'", `("u"."at" <= CAST($1 AS TIMESTAMP))`,
			[]any{temporalTestLiteral(t, "2026-08-13T11:00:00", "Asia/Shanghai").Time}},
		{"dialect-specific literal across mixed time zones", "plain", "zoned", "u.at <= 'now'", `("u"."at" <= 'now')`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := mustParse(t, "SELECT u.at FROM (SELECT "+tc.first+" AS at FROM {{events}} UNION ALL SELECT "+
				tc.second+" FROM {{events}}) u WHERE "+tc.predicate)
			if tc.args != nil {
				switch predicate := query.WherePart[0].(type) {
				case *sb.LtOrEq:
					predicate.Right = &sb.Param{Value: predicate.Right.(*sb.Literal).Value}
				case *sb.Between:
					predicate.Lower = &sb.Param{Value: predicate.Lower.(*sb.Literal).Value}
					predicate.Upper = &sb.Param{Value: predicate.Upper.(*sb.Literal).Value}
				}
			}
			source := query.FromPart.(*sb.Subquery).Query.FromPart.(*sb.Union)
			source.Left.FromPart.(*sb.Table).SourceIdentifier = `"events"`
			source.Right.FromPart.(*sb.Table).SourceIdentifier = `"events"`
			require.NoError(t, BindColumns(query, resources))
			statement, args, err := postgresql.ToSql(query)
			require.NoError(t, err)
			assert.Contains(t, statement, tc.wantSQL)
			assert.Equal(t, tc.args, args)
		})
	}
}

func TestBindColumnsMySQLUnionTemporalPredicates(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	resources := map[string]*interfaces.Resource{"events": {
		Category:         interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{{Name: "created", Type: interfaces.DataType_Datetime}},
	}}
	for _, tc := range []struct {
		name, first, want string
		args              []any
	}{
		{"null", "SELECT NULL AS at FROM {{events}}", "(`u`.`at` < CAST(? AS DATE))", []any{"2026-08-13"}},
		{"null from subquery", "SELECT * FROM (SELECT NULL AS at FROM {{events}}) n", "(`u`.`at` < CAST(? AS DATE))", []any{"2026-08-13"}},
		{"first branch is text", "SELECT 'text' AS at FROM {{events}}", "(`u`.`at` < '2026-08-13')", nil},
		{"null before text", "SELECT NULL AS at FROM {{events}} UNION ALL SELECT 'text' FROM {{events}}", "(`u`.`at` < '2026-08-13')", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := mustParse(t, "SELECT u.at FROM ("+tc.first+" UNION ALL SELECT created FROM {{events}}) u WHERE u.at < '2026-08-13'")
			if tc.args != nil {
				query.WherePart[0].(*sb.Lt).Right = &sb.Param{Value: "2026-08-13"}
			}
			bindTestTableNames(query)
			require.NoError(t, BindColumns(query, resources))
			statement, args, err := mariadb.ToSql(query)
			require.NoError(t, err)
			assert.Contains(t, statement, tc.want)
			assert.Equal(t, tc.args, args)
		})
	}
	t.Run("non-temporal second branch clears temporal comparison hints", func(t *testing.T) {
		for _, tail := range []string{
			"SELECT '2026-08-13 00:00:00' FROM {{events}}",
			"SELECT NULL FROM {{events}} UNION ALL SELECT '2026-08-13 00:00:00' FROM {{events}}",
		} {
			query := mustParse(t, "SELECT u.at FROM (SELECT CAST('2026-08-13' AS DATE) AS at FROM {{events}} "+
				"UNION ALL "+tail+") u WHERE u.at = '2026-08-13'")
			bindTestTableNames(query)
			require.NoError(t, BindColumns(query, resources))
			statement, args, err := mariadb.ToSql(query)
			require.NoError(t, err)
			assert.Contains(t, statement, "(`u`.`at` = '2026-08-13')")
			assert.Empty(t, args)
		}
	})
}

func TestBindColumnsTemporalCastInput(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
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
		want string
	}{
		{"date rejects ten digits", sb.CastDate, "2025-01-01T12:00:00.1234567890", true, ""},
		{"datetime rejects ten digits", sb.CastDateTime, "2025-01-01T12:00:00.1234567891", true, ""},
		{"timestamp rejects ten digits with offset", sb.CastTimestamp, "2025-01-01T12:00:00.1234567891+08:00", true, ""},
		{"timestamp rejects ten digits with lowercase separator", sb.CastTimestamp, "2026-08-13t09:30:00.1234567891+08:00", true, ""},
		{"date rejects an invalid calendar day", sb.CastDate, "2025-02-30", true, ""},
		{"datetime rejects an invalid calendar day", sb.CastDateTime, "2025-02-29T12:00:00.123456789", true, ""},
		{"timestamp rejects an invalid clock value", sb.CastTimestamp, "2025-01-01 24:00:00", true, ""},
		{"date rejects year zero", sb.CastDate, "0000-01-01", true, ""},
		{"date preserves a valid leap day", sb.CastDate, "2024-02-29", false, "2024-02-29"},
		{"datetime accepts nine digits before applying the cast precision", sb.CastDateTime, "2025-01-01T12:00:00.123456789", false, "2025-01-01T12:00:00"},
		{"normalizes an offset before a local timestamp cast", sb.CastTimestamp, "2025-01-01T12:00:00.123456789+08:00", false, "2025-01-01T04:00:00"},
		{"date rejects compact dates", sb.CastDate, "20250101", true, ""},
		{"preserves dialect-specific input", sb.CastDateTime, "01-JAN-2025", false, ""},
		{"string preserves ten digits", sb.CastString, "2025-01-01T12:00:00.1234567891", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := &sb.Param{Value: tc.text}
			cast := &sb.Cast{Expr: input, Type: tc.kind}
			comparison := &sb.GtOrEq{Left: &sb.Column{Name: "created"}, Right: cast}
			query := sb.Select(&sb.Column{Name: "created"}).From(&sb.Table{ResourceID: "events"}).Where(comparison)
			err := BindColumns(query, resources)
			if tc.fail {
				var failure *interfaces.TemporalFormatError
				require.ErrorAs(t, err, &failure)
				assert.NotContains(t, failure.Error(), tc.text)
				return
			}
			require.NoError(t, err)
			if tc.want == "" {
				assert.Same(t, cast, comparison.Right)
				assert.Same(t, input, cast.Expr)
				return
			}
			literal, ok := comparison.Right.(*sb.Cast).Expr.(*sb.TemporalLiteral)
			require.True(t, ok)
			assert.False(t, literal.Inline)
			assert.Equal(t, "TIMESTAMP", literal.TargetNativeType)
			assert.Equal(t, tc.want, literal.WallClockText())
		})
	}
}

func TestBindColumnsTemporalPredicates(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	resources := map[string]*interfaces.Resource{"events": {
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "created", OriginalName: "CREATED_AT", OriginalType: "TIMESTAMP(6)", Type: interfaces.DataType_Timestamp},
			{Name: "zoned", OriginalType: "TIMESTAMP(6) WITH TIME ZONE", Type: interfaces.DataType_Timestamp},
		},
	}}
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
		expected := temporalTestLiteral(t, "2024-02-29", "UTC")
		expected.TargetNativeType = "TIMESTAMP(6)"
		assert.Equal(t, expected, condition.Right)
	})
	t.Run("parameter IN date columns", func(t *testing.T) {
		original := &sb.Param{Value: " 2024-02-29 "}
		condition := &sb.In{
			Expr:   original,
			Values: []sb.SqlNode{&sb.Column{Name: "created"}, &sb.Literal{}},
		}
		query := sb.Select(&sb.Column{Name: "created"}).From(&sb.Table{ResourceID: "events"}).Where(condition)
		require.NoError(t, BindColumns(query, resources))
		expected := temporalTestLiteral(t, "2024-02-29", "UTC")
		expected.TargetNativeType = "TIMESTAMP(6)"
		assert.Equal(t, expected, condition.Expr)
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
		expectedValue := temporalTestLiteral(t, "2024-02-29", "UTC")
		expectedValue.TargetNativeType = "TIMESTAMP(6)"
		assert.Equal(t, expectedValue, condition.Expr)
		expectedLower := temporalTestLiteral(t, "2024-01-01", "UTC")
		expectedLower.TargetNativeType = "TIMESTAMP(6)"
		expectedLower.Inline = true
		assert.Equal(t, expectedLower, condition.Lower)
	})

	t.Run("ambiguous parameter types leave the predicate unchanged", func(t *testing.T) {
		for _, predicate := range []string{
			"'date-placeholder' IN (created, zoned, NULL)",
			"'date-placeholder' BETWEEN created AND zoned",
		} {
			query := mustParse(t, "SELECT created FROM {{events}} WHERE "+predicate)
			parameter := &sb.Param{Value: "2024-01-01"}
			switch condition := query.WherePart[0].(type) {
			case *sb.In:
				condition.Expr = parameter
			case *sb.Between:
				condition.Expr = parameter
			}
			before := query.WherePart[0]
			require.NoError(t, BindColumns(query, resources))
			assert.Same(t, before, query.WherePart[0])
			switch condition := query.WherePart[0].(type) {
			case *sb.In:
				assert.Same(t, parameter, condition.Expr)
			case *sb.Between:
				assert.Same(t, parameter, condition.Expr)
			}
		}
	})
}

func TestBindColumns(t *testing.T) {
	t.Run("projection aliases cannot take a source column name", func(t *testing.T) {
		resources := columnTestResources()
		resources["a"].SchemaDefinition = append(resources["a"].SchemaDefinition,
			&interfaces.Property{Name: "embedding", Type: interfaces.DataType_Other})
		for _, tc := range []struct{ sql, alias string }{
			{"SELECT id AS label FROM {{a}}", "label"},
			{"SELECT id embedding FROM {{a}}", "embedding"},
			{"SELECT SUM(id) AS id FROM {{a}}", "id"},
			{"SELECT 0 AS id FROM {{a}}", "id"},
			{"SELECT b.id AS label FROM {{a}} a JOIN {{b}} b ON a.id=b.id", "label"},
			{"SELECT id FROM {{a}} UNION ALL SELECT id AS label FROM {{a}}", "label"},
			{"SELECT q.id AS label FROM (SELECT id, label FROM {{a}}) q", "label"},
		} {
			t.Run(tc.sql, func(t *testing.T) {
				query := mustParse(t, tc.sql)
				var failure *interfaces.OutputFieldError
				require.ErrorAs(t, BindColumns(query, resources), &failure)
				assert.Equal(t, interfaces.OutputFieldAliasConflict, failure.Reason)
				assert.Equal(t, `output alias "`+tc.alias+`" conflicts with a source column`, failure.Error())
			})
		}
	})
	t.Run("projection aliases use the public columns of the current scope", func(t *testing.T) {
		for _, sql := range []string{
			"SELECT id AS id FROM {{a}}",
			"SELECT a.id AS id FROM {{a}} a",
			"SELECT a.id AS id FROM {{a}} a JOIN {{b}} b ON a.id=b.id",
			"SELECT id AS LABEL FROM {{a}}",
			"SELECT q.id AS label FROM (SELECT id FROM {{a}}) q",
		} {
			t.Run(sql, func(t *testing.T) {
				require.NoError(t, BindColumns(mustParse(t, sql), columnTestResources()))
			})
		}
	})
	t.Run("saved definitions keep aliases and validate their source references", func(t *testing.T) {
		resources := columnTestResources()
		resources["a"].SchemaDefinition = append(resources["a"].SchemaDefinition,
			&interfaces.Property{Name: "embedding", Type: interfaces.DataType_Other})
		const sql = "SELECT id AS embedding FROM {{a}}"
		require.ErrorContains(t, BindColumns(mustParse(t, sql), resources), "conflicts with a source column")

		stored := mustParse(t, sql)
		bindTestTableNames(stored)
		require.NoError(t, BindColumnsWithConnector(stored, resources, nil, true))
		statement, _, err := mariadb.ToSql(stored)
		require.NoError(t, err)
		assert.Equal(t, "SELECT `order.id` AS `embedding` FROM `a`", statement)

		referencesOther := mustParse(t, sql+" WHERE embedding IS NOT NULL")
		var failure *interfaces.OutputFieldError
		require.ErrorAs(t, BindColumnsWithConnector(referencesOther, resources, nil, true), &failure)
		assert.Equal(t, interfaces.OutputFieldUnsupported, failure.Reason)
		assert.Equal(t, "embedding", failure.Field)
	})
	t.Run("Other columns are omitted from wildcard projections", func(t *testing.T) {
		resources := columnTestResources()
		resources["a"].SchemaDefinition = slices.Insert(resources["a"].SchemaDefinition, 1, &interfaces.Property{
			Name: "embedding", OriginalName: "native_vector", Type: interfaces.DataType_Other,
		})
		resources["empty"].SchemaDefinition = []*interfaces.Property{{Name: "opaque", Type: interfaces.DataType_Other}}
		for _, tc := range []struct{ sql, want string }{
			{"SELECT * FROM {{a}}", "SELECT `order.id` AS `id`, `native_label` AS `label` FROM `a`"},
			{"SELECT a.*, COUNT(*) AS n FROM {{a}} a", "SELECT `a`.`order.id` AS `id`, `a`.`native_label` AS `label`, COUNT(*) AS `n` FROM `a` AS `a`"},
			{"SELECT q.* FROM (SELECT * FROM {{a}}) q", "SELECT `q`.`id`, `q`.`label` FROM (SELECT `order.id` AS `id`, `native_label` AS `label` FROM `a`) AS `q`"},
			{"SELECT COUNT(*) AS n FROM {{empty}}", "SELECT COUNT(*) AS `n` FROM `empty`"},
			{"SELECT *, 1 AS one FROM {{empty}}", "SELECT 1 AS `one` FROM `empty`"},
		} {
			t.Run(tc.sql, func(t *testing.T) {
				query := mustParse(t, tc.sql)
				bindTestTableNames(query)
				require.NoError(t, BindColumns(query, resources))
				sql, _, err := mariadb.ToSql(query)
				require.NoError(t, err)
				assert.Equal(t, tc.want, sql)
			})
		}
		query := mustParse(t, "SELECT e.* FROM {{empty}} e")
		var failure *interfaces.OutputFieldError
		require.ErrorAs(t, BindColumns(query, resources), &failure)
		assert.Equal(t, interfaces.OutputFieldNoneQueryable, failure.Reason)
		ordinal := mustParse(t, "SELECT * FROM {{a}} ORDER BY 3")
		require.ErrorContains(t, BindColumns(ordinal, resources), "ORDER BY position is outside the query output")
	})
	t.Run("explicit Other references are rejected after name resolution", func(t *testing.T) {
		resources := columnTestResources()
		resources["a"].SchemaDefinition = append(resources["a"].SchemaDefinition, &interfaces.Property{
			Name: "embedding", OriginalName: "native_vector", Type: interfaces.DataType_Other,
		})
		resources["b"].SchemaDefinition = append(resources["b"].SchemaDefinition, &interfaces.Property{
			Name: "embedding", Type: interfaces.DataType_String,
		})
		for _, sql := range []string{
			"SELECT embedding FROM {{a}}",
			"SELECT a.embedding AS public_alias FROM {{a}} a",
			"SELECT CAST(embedding AS CHAR) AS txt FROM {{a}}",
			"SELECT COUNT(embedding) FROM {{a}}",
			"SELECT q.id FROM (SELECT id FROM {{a}} WHERE embedding IS NULL) q",
			"SELECT id FROM {{a}} WHERE embedding IS NOT NULL",
			"SELECT id FROM {{a}} GROUP BY embedding",
			"SELECT id FROM {{a}} GROUP BY id HAVING embedding IS NULL",
			"SELECT id FROM {{a}} ORDER BY embedding",
			"SELECT a.id FROM {{a}} a JOIN {{b}} b ON a.embedding=b.embedding",
		} {
			t.Run(sql, func(t *testing.T) {
				query := mustParse(t, sql)
				var failure *interfaces.OutputFieldError
				require.ErrorAs(t, BindColumns(query, resources), &failure)
				assert.Equal(t, interfaces.OutputFieldUnsupported, failure.Reason)
				assert.Equal(t, "embedding", failure.Field)
				assert.NotContains(t, failure.Error(), "native_vector")
			})
		}
		ambiguous := mustParse(t, "SELECT embedding FROM {{a}} a JOIN {{b}} b ON a.id=b.id")
		require.ErrorContains(t, BindColumns(ambiguous, resources), "ambiguous column")
		readable := mustParse(t, "SELECT b.embedding FROM {{a}} a JOIN {{b}} b ON a.id=b.id")
		require.NoError(t, BindColumns(readable, resources))
		omitted := mustParse(t, "SELECT q.embedding FROM (SELECT * FROM {{a}}) q")
		var unknown *interfaces.SourceQueryInvalidParameterError
		require.ErrorAs(t, BindColumns(omitted, resources), &unknown)
		assert.Equal(t, interfaces.SourceQueryInvalidParameterUnknownColumn, unknown.Reason)
	})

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
		{"group binds the source and having binds the output alias", "SELECT id AS public_id FROM {{a}} GROUP BY label HAVING public_id>0 ORDER BY public_id", "SELECT `_source_1`.`order.id` AS `public_id` FROM `a` AS `_source_1` GROUP BY `native_label` HAVING (`_source_1`.`order.id` > 0) ORDER BY `_source_1`.`order.id` ASC"},
		{"aggregate arguments and output aliases retain their bindings", "SELECT SUM(id) AS total FROM {{a}} HAVING SUM(id)>1 AND total>0 ORDER BY SUM(id)", "SELECT SUM(`_source_1`.`order.id`) AS `total` FROM `a` AS `_source_1` HAVING ((SUM(`order.id`) > 1) AND (SUM(`_source_1`.`order.id`) > 0)) ORDER BY SUM(`order.id`) ASC"},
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
	t.Run("swapped generated output aliases keep source meaning with or without metadata names", func(t *testing.T) {
		for _, sourceName := range []string{"", "a"} {
			t.Run(sourceName, func(t *testing.T) {
				resources := columnTestResources()
				resources["a"].SchemaDefinition = []*interfaces.Property{{Name: "id"}, {Name: "label"}}
				query := sb.Select(
					&sb.Alias{Expr: &sb.Column{Name: "id"}, Name: "label"},
					&sb.Alias{Expr: &sb.Column{Name: "label"}, Name: "id"},
				).From(&sb.Table{ResourceID: "a", SourceName: sourceName}).
					OrderBy(sb.Order{Expr: &sb.Column{Name: "label"}})
				bindTestTableNames(query)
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
