// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package mariadb

import (
	"context"
	"encoding/json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func TestMariaDBConnectorConvertFilterConditionEqual(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	t.Run("decimal key predicates bind exact signed integer arguments", func(t *testing.T) {
		const key int64 = 9007199254740993
		field := &interfaces.Property{Name: "id", Type: interfaces.DataType_Decimal, OriginalType: "decimal(18,0)"}
		cfg := &interfaces.FilterCondCfg{Field: field.Name, Operation: filter_condition.OperationEqual, Value: key}
		cond, err := filter_condition.NewFilterCondition(t.Context(), cfg, map[string]*interfaces.Property{field.Name: field})
		require.NoError(t, err)
		query, args := toSQL(t, &MariaDBConnector{}, cond)
		assert.Equal(t, "(`id` = ?)", query)
		assert.Equal(t, []any{key}, args)
		bound, err := sqlBuilderArguments(args)
		require.NoError(t, err)
		assert.Equal(t, []any{key}, bound)
	})
	t.Run("convert equal const", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "name", "==", "alice")
		sql, args := toSQL(t, c, cond)
		if sql != "(`name` = ?)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 1 || args[0] != "alice" {
			t.Errorf("unexpected args: %v", args)
		}
	})
	t.Run("convert date equal from epoch milliseconds", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "created_at", "==", float64(1785295334428))
		sql, args := toSQL(t, c, cond)
		if sql != "(`created_at` = CAST(? AS DATETIME(6)))" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 1 || args[0] != mustCalendarTime(t, "2026-07-29 03:22:14.428") {
			t.Errorf("unexpected args: %v", args)
		}
	})
	t.Run("accept numeric string epoch milliseconds", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "created_at", "==", "1785295334428")
		sql, args := toSQL(t, c, cond)
		if sql != "(`created_at` = CAST(? AS DATETIME(6)))" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 1 || args[0] != mustCalendarTime(t, "2026-07-29 03:22:14.428") {
			t.Errorf("unexpected args: %v", args)
		}
	})
	t.Run("accept complete datetime without numeric coercion", func(t *testing.T) {
		sql, args := toSQL(t, &MariaDBConnector{}, mustNewCond(t, "created_at", "==", "2026-01-01 00:00:00"))
		assert.Equal(t, "(`created_at` = CAST(? AS DATETIME(6)))", sql)
		assert.Equal(t, []any{mustCalendarTime(t, "2026-01-01 00:00:00")}, args)
	})
	t.Run("convert equal field to field", func(t *testing.T) {
		c := &MariaDBConnector{}
		cfg := &interfaces.FilterCondCfg{
			Field:     "name",
			Operation: "==",
			ValueFrom: interfaces.ValueFrom_Field,
			Value:     "tags",
		}
		cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, testFieldsMap())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		sql, _ := toSQL(t, c, cond)
		if sql != "(`name` = `tags`)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
	})
	t.Run("convert equal alias column", func(t *testing.T) {
		c := &MariaDBConnector{}
		cfg := &interfaces.FilterCondCfg{
			Field:     "alias_col",
			Operation: "==",
			ValueFrom: interfaces.ValueFrom_Const,
			Value:     "test",
		}
		cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, testFieldsMap())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		sql, _ := toSQL(t, c, cond)
		// OriginalName t1.col is one physical column, rather than an inferred qualifier.
		if sql != "(`t1.col` = ?)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionNotEqual(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	t.Run("convert not equal", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "name", "!=", "bob")
		sql, args := toSQL(t, c, cond)
		if sql != "(`name` <> ?)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 1 || args[0] != "bob" {
			t.Errorf("unexpected args: %v", args)
		}
	})
	t.Run("convert date not equal from epoch milliseconds", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "created_at", "!=", float64(1785295334428))
		sql, args := toSQL(t, c, cond)
		if sql != "(`created_at` <> CAST(? AS DATETIME(6)))" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 1 || args[0] != mustCalendarTime(t, "2026-07-29 03:22:14.428") {
			t.Errorf("unexpected args: %v", args)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionGt(t *testing.T) {
	t.Run("convert gt", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "age", ">", 18)
		sql, args := toSQL(t, c, cond)
		if sql != "(`age` > ?)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 1 || args[0] != 18 {
			t.Errorf("unexpected args: %v", args)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionGte(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	t.Run("convert gte", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "age", ">=", 18)
		sql, _ := toSQL(t, c, cond)
		if sql != "(`age` >= ?)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
	})
	t.Run("convert date gte binds normalized datetime", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "created_at", ">=", json.Number("1710000000000"))
		sql, args := toSQL(t, c, cond)
		if sql != "(`created_at` >= CAST(? AS DATETIME(6)))" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 1 || args[0] != mustCalendarTime(t, "2024-03-09 16:00:00") {
			t.Errorf("unexpected args: %v", args)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionLt(t *testing.T) {
	t.Run("convert lt", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "age", "<", 65)
		sql, _ := toSQL(t, c, cond)
		if sql != "(`age` < ?)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionLte(t *testing.T) {
	t.Run("convert lte", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "age", "<=", 65)
		sql, _ := toSQL(t, c, cond)
		if sql != "(`age` <= ?)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionIn(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	t.Run("singleton uses equality with the original integer", func(t *testing.T) {
		value := json.Number("9007199254740993")
		condition := mustNewCond(t, "age", "in", []any{value})
		sql, args := toSQL(t, &MariaDBConnector{}, condition)
		assert.Equal(t, "(`age` = ?)", sql)
		assert.Equal(t, []any{value}, args)
		assert.Equal(t, []any{value}, condition.(*filter_condition.InCond).Value)
	})
	t.Run("convert in", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "name", "in", []any{"alice", "bob"})
		sql, args := toSQL(t, c, cond)
		if sql != "(`name` IN (?, ?))" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 2 {
			t.Errorf("expected 2 args, got %d", len(args))
		}
	})
	t.Run("convert date in from epoch milliseconds", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "created_at", "in", []any{1785295334428, 1785381734428})
		sql, args := toSQL(t, c, cond)
		if sql != "(`created_at` IN (CAST(? AS DATETIME(6)), CAST(? AS DATETIME(6))))" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 2 || args[0] != mustCalendarTime(t, "2026-07-29 03:22:14.428") || args[1] != mustCalendarTime(t, "2026-07-30 03:22:14.428") {
			t.Errorf("unexpected args: %v", args)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionNotIn(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	t.Run("convert not in", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "name", "not_in", []any{"alice"})
		sql, _ := toSQL(t, c, cond)
		if sql != "(`name` NOT IN (?))" {
			t.Errorf("unexpected SQL: %s", sql)
		}
	})
	t.Run("convert date not in from epoch milliseconds", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "created_at", "not_in", []any{1785295334428, 1785381734428})
		sql, args := toSQL(t, c, cond)
		if sql != "(`created_at` NOT IN (CAST(? AS DATETIME(6)), CAST(? AS DATETIME(6))))" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 2 || args[0] != mustCalendarTime(t, "2026-07-29 03:22:14.428") || args[1] != mustCalendarTime(t, "2026-07-30 03:22:14.428") {
			t.Errorf("unexpected args: %v", args)
		}
	})
}

func TestMariaDBDateComparisonRejectsRelativeLiteral(t *testing.T) {
	for _, tc := range []struct {
		name, zone, native, logical string
	}{
		{"UTC datetime", "UTC", "datetime(3)", interfaces.DataType_Datetime},
		{"local date", "Asia/Shanghai", "date", interfaces.DataType_Date},
		{"native timestamp", "Asia/Shanghai", "timestamp(3)", interfaces.DataType_Timestamp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !testutil.RunInTimeZone(t, tc.zone) {
				return
			}
			fields := testFieldsMap()
			fields["created_at"].Type = tc.logical
			fields["created_at"].OriginalType = tc.native
			_, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{
				Field: "created_at", Operation: "<=", Value: " Now ",
			}, fields)
			require.ErrorAs(t, err, new(*interfaces.TemporalFormatError))
		})
	}
}

func TestMariaDBDateExpressionsKeepTimeValuesRaw(t *testing.T) {
	t.Run("keeps time strings raw", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "event_time", ">=", "14:30:00")
		sql, args := toSQL(t, c, cond)
		if sql != "(`event_time` >= ?)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 1 || args[0] != "14:30:00" {
			t.Errorf("unexpected args: %v", args)
		}
	})

	t.Run("rejects numeric time values before conversion", func(t *testing.T) {
		cond, err := filter_condition.NewFilterCondition(context.Background(), &interfaces.FilterCondCfg{
			Field: "event_time", Operation: ">=", Value: float64(1785295334428),
		}, testFieldsMap())
		require.ErrorContains(t, err, "invalid time value")
		assert.Nil(t, cond)
	})
}

func TestMariaDBDateExpressionsBindCursorCalendarValues(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	c := &MariaDBConnector{}
	wantMillis := int64(1785295334428)
	wantTime := time.UnixMilli(wantMillis).UTC()

	for name, value := range map[string]any{
		"time.Time": wantTime,
		"RFC3339":   wantTime.Format(time.RFC3339Nano),
	} {
		t.Run(name, func(t *testing.T) {
			cond := mustNewCond(t, "created_at", ">", value)
			sql, args := toSQL(t, c, cond)
			if sql != "(`created_at` > CAST(? AS DATETIME(6)))" {
				t.Errorf("unexpected SQL: %s", sql)
			}
			if len(args) != 1 || args[0] != mustCalendarTime(t, "2026-07-29 11:22:14.428") {
				t.Errorf("unexpected args: %v", args)
			}
		})
	}
}
func TestMariaDBConnectorConvertFilterConditionLike(t *testing.T) {
	for _, operation := range []string{"like", "not_like"} {
		for _, pattern := range []string{"", "   ", "%", "_", "%ali%", "ali%", "%ali", "中文_😀%", ".*", `a*b?c`, `50\%`, `a\_b`, `a\\b`, `a\nb`, "O'Reilly%_!"} {
			t.Run(operation+"/"+pattern, func(t *testing.T) {
				if pattern == "" {
					condition, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{Field: "name", Operation: operation, Value: pattern}, testFieldsMap())
					var invalid *interfaces.ConditionBuildError
					require.ErrorAs(t, err, &invalid)
					assert.Nil(t, condition)
					return
				}
				condition := mustNewCond(t, "name", operation, pattern)
				text, args := toSQL(t, &MariaDBConnector{}, condition)
				keyword := "LIKE"
				if operation == "not_like" {
					keyword = "NOT LIKE"
				}
				assert.Equal(t, "(`name` "+keyword+" ? ESCAPE CONCAT('', CHAR(92 USING ascii)))", text)
				assert.Equal(t, []any{pattern}, args)
			})
		}
	}
}
func TestMariaDBConnectorConvertFilterConditionNull(t *testing.T) {
	t.Run("convert null", func(t *testing.T) {
		c := &MariaDBConnector{}
		cfg := &interfaces.FilterCondCfg{Field: "name", Operation: "null"}
		cond, _ := filter_condition.NewFilterCondition(context.Background(), cfg, testFieldsMap())
		sql, _ := toSQL(t, c, cond)
		if sql != "(`name` IS NULL)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionNotNull(t *testing.T) {
	t.Run("convert not null", func(t *testing.T) {
		c := &MariaDBConnector{}
		cfg := &interfaces.FilterCondCfg{Field: "name", Operation: "not_null"}
		cond, _ := filter_condition.NewFilterCondition(context.Background(), cfg, testFieldsMap())
		sql, _ := toSQL(t, c, cond)
		if sql != "(`name` IS NOT NULL)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionEmpty(t *testing.T) {
	t.Run("convert empty", func(t *testing.T) {
		c := &MariaDBConnector{}
		cfg := &interfaces.FilterCondCfg{Field: "name", Operation: "empty"}
		cond, _ := filter_condition.NewFilterCondition(context.Background(), cfg, testFieldsMap())
		sql, args := toSQL(t, c, cond)
		if sql != "(`name` = '')" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 0 {
			t.Errorf("unexpected args: %v", args)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionRange(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	t.Run("convert range", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "age", "range", []any{18, 65})
		sql, args := toSQL(t, c, cond)
		if !strings.Contains(sql, "(`age` >= ?)") || !strings.Contains(sql, "(`age` <= ?)") {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 2 {
			t.Errorf("expected 2 args, got %d", len(args))
		}
	})
	t.Run("convert date range binds normalized datetime", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "created_at", "range", []any{1710000000000, 1710003600000})
		sql, args := toSQL(t, c, cond)
		if !strings.Contains(sql, "(`created_at` >= CAST(? AS DATETIME(6)))") ||
			!strings.Contains(sql, "(`created_at` <= CAST(? AS DATETIME(6)))") {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 2 || args[0] != mustCalendarTime(t, "2024-03-09 16:00:00") || args[1] != mustCalendarTime(t, "2024-03-09 17:00:00") {
			t.Errorf("unexpected args: %v", args)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionOutRange(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	t.Run("convert date out range binds normalized datetime", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "created_at", "out_range", []any{1710000000000, 1710003600000})
		sql, args := toSQL(t, c, cond)
		if !strings.Contains(sql, "(`created_at` < CAST(? AS DATETIME(6)))") ||
			!strings.Contains(sql, "(`created_at` > CAST(? AS DATETIME(6)))") {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 2 || args[0] != mustCalendarTime(t, "2024-03-09 16:00:00") || args[1] != mustCalendarTime(t, "2024-03-09 17:00:00") {
			t.Errorf("unexpected args: %v", args)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionBetween(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	t.Run("convert date between binds normalized datetime", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "created_at", "between", []any{1710000000000, 1710003600000})
		sql, args := toSQL(t, c, cond)
		if !strings.Contains(sql, "(`created_at` >= CAST(? AS DATETIME(6)))") ||
			!strings.Contains(sql, "(`created_at` <= CAST(? AS DATETIME(6)))") {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 2 || args[0] != mustCalendarTime(t, "2024-03-09 16:00:00") || args[1] != mustCalendarTime(t, "2024-03-09 17:00:00") {
			t.Errorf("unexpected args: %v", args)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionRegex(t *testing.T) {
	t.Run("convert regex", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "name", "regex", "^ali.*")
		sql, args := toSQL(t, c, cond)
		if sql != "(`name` REGEXP ?)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 1 || args[0] != "^ali.*" {
			t.Errorf("unexpected args: %v", args)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionTrue(t *testing.T) {
	t.Run("convert true", func(t *testing.T) {
		c := &MariaDBConnector{}
		cfg := &interfaces.FilterCondCfg{Field: "is_active", Operation: "true"}
		cond, _ := filter_condition.NewFilterCondition(context.Background(), cfg, testFieldsMap())
		sql, args := toSQL(t, c, cond)
		if sql != "(`is_active` = TRUE)" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 0 {
			t.Errorf("unexpected args: %v", args)
		}
	})
	t.Run("tinyint flag treats nonzero as true", func(t *testing.T) {
		field := &interfaces.Property{Name: "flag", OriginalName: "flag", OriginalType: "tinyint(1)", Type: interfaces.DataType_Integer}
		fields := map[string]*interfaces.Property{"flag": field}
		connector := &MariaDBConnector{}
		for _, test := range []struct {
			operation string
			sql       string
		}{
			{operation: "true", sql: "(`flag` <> 0)"},
			{operation: "false", sql: "(`flag` = 0)"},
		} {
			condition, err := filter_condition.NewFilterCondition(context.Background(), &interfaces.FilterCondCfg{Field: "flag", Operation: test.operation}, fields)
			if err != nil {
				t.Fatalf("build %s condition: %v", test.operation, err)
			}
			expression, err := connector.ConvertFilterCondition(condition, nil, nil)
			if err != nil {
				t.Fatalf("convert %s condition: %v", test.operation, err)
			}
			statement, args, err := render(expression)
			if err != nil {
				t.Fatalf("render %s condition: %v", test.operation, err)
			}
			if statement != test.sql || len(args) != 0 {
				t.Fatalf("%s condition: sql=%q args=%v", test.operation, statement, args)
			}
		}
	})
	t.Run("rejects ordinary integer", func(t *testing.T) {
		field := &interfaces.Property{Name: "count", OriginalName: "count", OriginalType: "int(11)", Type: interfaces.DataType_Integer}
		fields := map[string]*interfaces.Property{"count": field}
		for _, operation := range []string{"true", "false"} {
			condition, err := filter_condition.NewFilterCondition(context.Background(), &interfaces.FilterCondCfg{Field: "count", Operation: operation}, fields)
			if err != nil {
				t.Fatalf("build %s condition: %v", operation, err)
			}
			_, err = (&MariaDBConnector{}).ConvertFilterCondition(condition, nil, nil)
			if err == nil {
				t.Fatalf("expected MariaDB to reject %s for INT", operation)
			}
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionPrefix(t *testing.T) {
	t.Run("convert prefix", func(t *testing.T) {
		c := &MariaDBConnector{}
		cond := mustNewCond(t, "name", "prefix", "ali")
		sql, args := toSQL(t, c, cond)
		if sql != "(`name` LIKE ? ESCAPE '!')" {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if len(args) != 1 || args[0] != "ali%" {
			t.Errorf("unexpected args: %v", args)
		}
	})
	t.Run("reject field source", func(t *testing.T) {
		field := testFieldsMap()["name"]
		cond := &filter_condition.PrefixCond{
			Cfg:    &interfaces.FilterCondCfg{ValueFrom: interfaces.ValueFrom_Field},
			Lfield: field, Value: "ali",
		}
		expr, err := cond.New(context.Background(), &interfaces.FilterCondCfg{Field: "name", ValueFrom: interfaces.ValueFrom_Field, Value: "ali"}, map[string]*interfaces.Property{"name": field})
		if expr != nil || err == nil || !strings.Contains(err.Error(), "value_from") {
			t.Fatalf("expected constant-source error and nil expression, got expr=%v err=%v", expr, err)
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionAnd(t *testing.T) {
	t.Run("convert and", func(t *testing.T) {
		c := &MariaDBConnector{}
		cfg := &interfaces.FilterCondCfg{
			Operation: "and",
			SubConds: []*interfaces.FilterCondCfg{
				{Field: "name", Operation: "==", ValueFrom: "const", Value: "alice"},
				{Field: "age", Operation: ">", ValueFrom: "const", Value: 18},
			},
		}
		cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, testFieldsMap())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		sql, args := toSQL(t, c, cond)
		if !strings.Contains(sql, "(`name` = ?)") || !strings.Contains(sql, "(`age` > ?)") {
			t.Errorf("unexpected SQL: %s", sql)
		}
		if !strings.Contains(sql, " AND ") {
			t.Errorf("expected AND in SQL: %s", sql)
		}
		if len(args) != 2 {
			t.Errorf("expected 2 args, got %d", len(args))
		}
	})
}
func TestMariaDBConnectorConvertFilterConditionOr(t *testing.T) {
	t.Run("convert or", func(t *testing.T) {
		c := &MariaDBConnector{}
		cfg := &interfaces.FilterCondCfg{
			Operation: "or",
			SubConds: []*interfaces.FilterCondCfg{
				{Field: "name", Operation: "==", ValueFrom: "const", Value: "alice"},
				{Field: "name", Operation: "==", ValueFrom: "const", Value: "bob"},
			},
		}
		cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, testFieldsMap())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		sql, _ := toSQL(t, c, cond)
		if !strings.Contains(sql, " OR ") {
			t.Errorf("expected OR in SQL: %s", sql)
		}
	})
}

func testFieldsMap() map[string]*interfaces.Property {
	return map[string]*interfaces.Property{
		"name":       {Name: "name", OriginalName: "name", Type: interfaces.DataType_String},
		"age":        {Name: "age", OriginalName: "age", Type: interfaces.DataType_Integer},
		"score":      {Name: "score", OriginalName: "score", Type: interfaces.DataType_Float},
		"created_at": {Name: "created_at", OriginalName: "created_at", Type: interfaces.DataType_Datetime},
		"event_time": {Name: "event_time", OriginalName: "event_time", OriginalType: "time", Type: interfaces.DataType_Time},
		"is_active":  {Name: "is_active", OriginalName: "is_active", Type: interfaces.DataType_Boolean},
		"tags":       {Name: "tags", OriginalName: "tags", Type: interfaces.DataType_Text},
		"alias_col":  {Name: "alias_col", OriginalName: "t1.col", Type: interfaces.DataType_String},
	}
}

// toSQL compiles a condition and fails the test if conversion or SQL serialization fails.
func toSQL(t *testing.T, connector *MariaDBConnector, cond interfaces.FilterCondition) (string, []interface{}) {
	t.Helper()
	sqlizer, err := connector.ConvertFilterCondition(cond, nil, nil)
	if err != nil {
		t.Fatalf("ConvertFilterCondition failed: %v", err)
	}
	sql, args, err := render(sqlizer)
	if err != nil {
		t.Fatalf("ToSql failed: %v", err)
	}
	return sql, args
}

// mustNewCond constructs a validated constant condition against the test schema.
func mustNewCond(t *testing.T, name, op string, value any) interfaces.FilterCondition {
	t.Helper()
	cfg := &interfaces.FilterCondCfg{
		Field:     name,
		Operation: op,
		ValueFrom: interfaces.ValueFrom_Const,
		Value:     value,
	}
	cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, testFieldsMap())
	if err != nil {
		t.Fatalf("NewFilterCondition(%s, %s) failed: %v", name, op, err)
	}
	return cond
}

func TestMariaDBConnectorConvertFilterConditionCurrent(t *testing.T) {
	for _, tc := range []struct{ interval, format string }{
		{"year", "%Y"}, {"month", "%Y-%m"}, {"week", "%x-%v"},
		{"day", "%Y-%m-%d"}, {"hour", "%Y-%m-%d %H"}, {"minute", "%Y-%m-%d %H:%i"},
	} {
		t.Run(tc.interval, func(t *testing.T) {
			fields := map[string]*interfaces.Property{"created": {Name: "created", OriginalName: "created_at", Type: interfaces.DataType_Datetime}}
			cfg := &interfaces.FilterCondCfg{Field: "created", Operation: filter_condition.OperationCurrent, ValueFrom: interfaces.ValueFrom_Const, Value: tc.interval}
			cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, fields)
			if err != nil {
				t.Fatal(err)
			}
			expr, err := (&MariaDBConnector{}).ConvertFilterCondition(cond, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			sql, args, err := render(expr)
			if err != nil {
				t.Fatal(err)
			}
			want := "(DATE_FORMAT(`created_at`, '" + tc.format + "') = DATE_FORMAT(NOW(), '" + tc.format + "'))"
			if sql != want || len(args) != 0 {
				t.Fatalf("got SQL %q args %v, want %q with the same format twice", sql, args, want)
			}
		})
	}
}

func TestMariaDBConnectorConvertFilterConditionBefore(t *testing.T) {
	field := &interfaces.Property{Name: "created", Type: interfaces.DataType_Datetime}
	for _, tc := range []struct {
		name  string
		value any
		valid bool
	}{
		{"positive int", 2, true}, {"positive float integer", float64(2), true},
		{"positive json integer", json.Number("2"), true}, {"zero", float64(0), false},
		{"negative", float64(-1), false}, {"fractional", float64(1.5), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &interfaces.FilterCondCfg{Field: "created", Operation: filter_condition.OperationBefore, ValueFrom: interfaces.ValueFrom_Const, Value: []any{tc.value, "day"}}
			cond := &filter_condition.BeforeCond{Cfg: cfg, Lfield: field, Value: cfg.Value.([]any)}
			expr, err := (&MariaDBConnector{}).ConvertFilterCondition(cond, nil, nil)
			if !tc.valid {
				if err == nil || expr != nil {
					t.Fatalf("expected rejection, got expression %v error %v", expr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			sql, args, err := render(expr)
			if err != nil {
				t.Fatal(err)
			}
			if sql != "(`created` < DATE_SUB(NOW(), INTERVAL ? DAY))" || len(args) != 1 || args[0] != int64(2) {
				t.Fatalf("unexpected SQL %q args %v", sql, args)
			}
		})
	}
	t.Run("unit whitelist", func(t *testing.T) {
		for _, tc := range []struct {
			unit  string
			valid bool
		}{
			{"second", true}, {"microsecond", true}, {"DAY", true}, {"MiNuTe", true},
			{"day_second", false}, {"day) OR 1=1 --", false}, {"unknown", false},
		} {
			t.Run(tc.unit, func(t *testing.T) {
				cond := &filter_condition.BeforeCond{Lfield: field, Value: []any{int64(2), tc.unit}}
				expr, err := (&MariaDBConnector{}).ConvertFilterCondition(cond, nil, nil)
				if !tc.valid {
					if err == nil || expr != nil {
						t.Fatalf("expected unit rejection, got expression %v error %v", expr, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				sql, args, err := render(expr)
				if err != nil {
					t.Fatal(err)
				}
				want := "(`created` < DATE_SUB(NOW(), INTERVAL ? " + strings.ToUpper(tc.unit) + "))"
				if sql != want || len(args) != 1 || args[0] != int64(2) {
					t.Fatalf("unexpected SQL %q args %v", sql, args)
				}
			})
		}
	})

}

func TestMariaDBConnectorTemporalInputContract(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	t.Run("rejects malformed timestamp before binding", func(t *testing.T) {
		field := &interfaces.Property{Name: "value", Type: interfaces.DataType_Timestamp}
		_, err := sqlConditionValue(field, "soon")
		var format *interfaces.TemporalFormatError
		require.ErrorAs(t, err, &format)
	})
	t.Run("binds native time with full nanosecond value", func(t *testing.T) {
		field := &interfaces.Property{Name: "value", Type: interfaces.DataType_Datetime}
		cfg := &interfaces.FilterCondCfg{Field: "value", Operation: "==", Value: "2026-08-13T03:00:00.123456000Z"}
		cond, err := filter_condition.NewFilterCondition(t.Context(), cfg, map[string]*interfaces.Property{"value": field})
		require.NoError(t, err)
		_, args := toSQL(t, &MariaDBConnector{}, cond)
		assert.Equal(t, []any{mustCalendarTime(t, "2026-08-13 11:00:00.123456000")}, args)
	})
	t.Run("legacy comma fraction binds a calendar value", func(t *testing.T) {
		field := &interfaces.Property{Name: "value", Type: interfaces.DataType_Timestamp, OriginalType: "timestamp"}
		cfg := &interfaces.FilterCondCfg{Field: "value", Operation: "==", Value: "2026-08-13T03:00:00,123Z"}
		cond, err := filter_condition.NewFilterCondition(t.Context(), cfg, map[string]*interfaces.Property{"value": field})
		require.NoError(t, err)
		sql, args := toSQL(t, &MariaDBConnector{}, cond)
		assert.Equal(t, "(`value` = CAST(? AS DATETIME(6)))", sql)
		assert.Equal(t, []any{mustCalendarTime(t, "2026-08-13 11:00:00.123")}, args)
	})
	t.Run("timestamp epoch text binds like a JSON integer", func(t *testing.T) {
		field := &interfaces.Property{Name: "value", Type: interfaces.DataType_Timestamp, OriginalType: "timestamp"}
		fields := map[string]*interfaces.Property{"value": field}
		for _, value := range []any{json.Number("-1"), "-1"} {
			cfg := &interfaces.FilterCondCfg{Field: "value", Operation: ">=", Value: value}
			cond, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
			require.NoError(t, err)
			sql, args := toSQL(t, &MariaDBConnector{}, cond)
			assert.Equal(t, "(`value` >= CAST(? AS DATETIME(6)))", sql)
			assert.Equal(t, []any{mustCalendarTime(t, "1970-01-01 07:59:59.999")}, args)
		}
		operand, err := sqlConditionValue(field, "-1")
		require.NoError(t, err)
		literal, ok := operand.(*sb.TemporalLiteral)
		require.True(t, ok)
		assert.Equal(t, "1970-01-01T07:59:59.999", literal.WallClockText())
		for _, value := range []any{json.Number("9223372036854775807"), "9223372036854775807"} {
			cfg := &interfaces.FilterCondCfg{Field: "value", Operation: ">=", Value: value}
			cond, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
			require.NoError(t, err)
			_, err = (&MariaDBConnector{}).ConvertFilterCondition(cond, nil, nil)
			require.ErrorAs(t, err, new(*interfaces.TemporalFormatError))
		}
	})
	for _, kind := range []string{interfaces.DataType_Datetime, interfaces.DataType_Date, interfaces.DataType_Time} {
		t.Run(kind, func(t *testing.T) {
			field := &interfaces.Property{Name: "value", OriginalName: "value", Type: kind, OriginalType: "datetime"}
			literals := []any{"2026-10-19T00:00:00+08:00", "2026-10-19 00:00:00", json.Number("1792339200000"), "1792339200000", "2026-10-19 00:00:00.000000789", "2026-10-19T00:00:00.000000789+08:00"}
			if kind == interfaces.DataType_Date {
				literals = []any{"2026-10-19"}
			}
			if kind == interfaces.DataType_Time {
				literals = []any{"14:30:00.123"}
			}
			for _, op := range []string{"==", "!=", ">", ">=", "<", "<=", "in", "not_in", "range", "out_range", "between"} {
				t.Run(op, func(t *testing.T) {
					for _, literal := range literals {
						value := literal
						count := 1
						switch op {
						case "in", "not_in", "range", "out_range", "between":
							value = []any{literal, literal}
							count = 2
						}
						cfg := &interfaces.FilterCondCfg{Field: "value", Operation: op, Value: value}
						cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, map[string]*interfaces.Property{"value": field})
						require.NoError(t, err)
						expr, err := (&MariaDBConnector{}).ConvertFilterCondition(cond, nil, nil)
						require.NoError(t, err)
						sql, args, err := render(expr)
						require.NoError(t, err)
						assert.NotEmpty(t, sql)
						require.Len(t, args, count)
						for _, bound := range args {
							if kind == interfaces.DataType_Datetime {
								want := "2026-10-19 00:00:00"
								if literal == "2026-10-19 00:00:00.000000789" || literal == "2026-10-19T00:00:00.000000789+08:00" {
									want += ".000000789"
								}
								assert.Equal(t, mustCalendarTime(t, want), bound)
							} else {
								assert.Equal(t, literal, bound)
							}
						}
						assert.Equal(t, value, cfg.Value, "stored condition must retain its original literal")
					}
				})
			}
		})
	}
}

func TestMariaDBConnectorConvertFilterCondition(t *testing.T) {
	t.Run("resource columns preserve full names with or without metadata", func(t *testing.T) {
		for _, name := range []string{"tenant.id", " tenant.id ", "tenant.part.id", "tenant`id.part"} {
			t.Run(name, func(t *testing.T) {
				field := &interfaces.Property{Name: "public", OriginalName: name, Type: interfaces.DataType_Integer}
				before := *field
				columns := map[string]interfaces.TableColumnMeta{name: {Name: name, Type: "integer"}}
				cfg := &interfaces.FilterCondCfg{Field: field.Name, Operation: "==", Value: json.Number("7")}
				condition, err := filter_condition.NewFilterCondition(t.Context(), cfg, map[string]*interfaces.Property{field.Name: field})
				require.NoError(t, err)
				for _, metadata := range []map[string]interfaces.TableColumnMeta{nil, columns} {
					node, err := (&MariaDBConnector{}).ConvertFilterCondition(condition, []*interfaces.Property{field}, metadata)
					require.NoError(t, err)
					text, args, err := render(node)
					require.NoError(t, err)
					quoted := "`" + strings.ReplaceAll(name, "`", "``") + "`"
					assert.Equal(t, "("+quoted+" = ?)", text)
					assert.Equal(t, []any{json.Number("7")}, args)
				}
				assert.Equal(t, before, *field, "binding must not rewrite shared schema")
				assert.Equal(t, interfaces.TableColumnMeta{Name: name, Type: "integer"}, columns[name])
			})
		}
	})
	t.Run("full physical names bind both fields and nested conditions", func(t *testing.T) {
		left := &interfaces.Property{Name: "left", OriginalName: "a.b", Type: interfaces.DataType_Integer}
		right := &interfaces.Property{Name: "right", OriginalName: " a.b ", Type: interfaces.DataType_Integer}
		columns := map[string]interfaces.TableColumnMeta{"a.b": {Name: "a.b"}, " a.b ": {Name: " a.b "}}
		condition := &filter_condition.AndCond{SubConds: []interfaces.FilterCondition{
			&filter_condition.EqualCond{Lfield: left, Rfield: right},
			&filter_condition.OrCond{SubConds: []interfaces.FilterCondition{
				&filter_condition.NullCond{Lfield: left},
				&filter_condition.GtCond{Lfield: right, Value: json.Number("7")},
			}},
		}}
		for _, metadata := range []map[string]interfaces.TableColumnMeta{nil, columns} {
			node, err := (&MariaDBConnector{}).ConvertFilterCondition(condition, []*interfaces.Property{left, right}, metadata)
			require.NoError(t, err)
			text, args, err := render(node)
			require.NoError(t, err)
			assert.Equal(t, "((`a.b` = ` a.b `) AND ((`a.b` IS NULL) OR (` a.b ` > ?)))", text)
			assert.Equal(t, []any{json.Number("7")}, args)
		}
	})
	t.Run("full physical names remain intact inside date functions", func(t *testing.T) {
		field := &interfaces.Property{Name: "created", OriginalName: "created.time", Type: interfaces.DataType_Datetime}
		condition := &filter_condition.CurrentCond{Lfield: field, Value: filter_condition.CurrentDay}
		for _, metadata := range []map[string]interfaces.TableColumnMeta{nil, {"created.time": {Name: "created.time"}}} {
			node, err := (&MariaDBConnector{}).ConvertFilterCondition(condition, []*interfaces.Property{field},
				metadata)
			require.NoError(t, err)
			text, args, err := render(node)
			require.NoError(t, err)
			assert.Equal(t, "(DATE_FORMAT(`created.time`, '%Y-%m-%d') = DATE_FORMAT(NOW(), '%Y-%m-%d'))", text)
			assert.Empty(t, args)
		}
	})
	t.Run("physical names do not infer a qualifier from a dot", func(t *testing.T) {
		field := &interfaces.Property{Name: "logical", OriginalName: "t1.col", Type: interfaces.DataType_Integer}
		condition := &filter_condition.EqualCond{Lfield: field, Value: json.Number("7")}
		connector := &MariaDBConnector{}
		for _, columns := range []map[string]interfaces.TableColumnMeta{
			nil,
			{"col": {Name: "col"}},
			{"t1.col": {Name: "another"}},
		} {
			node, err := connector.ConvertFilterCondition(condition, []*interfaces.Property{field}, columns)
			require.NoError(t, err)
			text, args, err := render(node)
			require.NoError(t, err)
			assert.Equal(t, "(`t1.col` = ?)", text)
			assert.Equal(t, []any{json.Number("7")}, args)
		}
	})
	field := &interfaces.Property{Name: "x", Type: interfaces.DataType_String}
	cfg := &interfaces.FilterCondCfg{ValueFrom: interfaces.ValueFrom_Const}
	connector := &MariaDBConnector{}
	for _, tc := range []struct {
		name      string
		condition interfaces.FilterCondition
		sql       string
		args      []any
	}{
		{"equal", &filter_condition.EqualCond{Cfg: cfg, Lfield: field, Value: "a"}, "(`x` = ?)", []any{"a"}},
		{"null equality", &filter_condition.EqualCond{Cfg: cfg, Lfield: field}, "(`x` IS NULL)", nil},
		{"null inequality", &filter_condition.NotEqualCond{Cfg: cfg, Lfield: field}, "(`x` IS NOT NULL)", nil},
		{"field comparison", &filter_condition.GtCond{Cfg: &interfaces.FilterCondCfg{ValueFrom: interfaces.ValueFrom_Field}, Lfield: field, Rfield: &interfaces.Property{Name: "y"}}, "(`x` > `y`)", nil},
		{"in", &filter_condition.InCond{Lfield: field, Value: []any{"a", nil}}, "(`x` IN (?, ?))", []any{"a", nil}},
		{"empty in", &filter_condition.InCond{Lfield: field}, "(1=0)", nil},
		{"empty not in", &filter_condition.NotInCond{Lfield: field}, "(1=1)", nil},
		{"inclusive range", &filter_condition.RangeCond{Lfield: field, Value: []any{1, 2}}, "((`x` >= ?) AND (`x` <= ?))", []any{1, 2}},
		{"outside range", &filter_condition.OutRangeCond{Lfield: field, Value: []any{1, 2}}, "((`x` < ?) OR (`x` > ?))", []any{1, 2}},
		{"regex", &filter_condition.RegexCond{Lfield: field, Value: "a.*'"}, "(`x` REGEXP ?)", []any{"a.*'"}},
		{"CSV contains", &filter_condition.ContainCond{Lfield: field, Value: []any{"a", "b"}}, "((FIND_IN_SET(?, `x`) > 0) AND (FIND_IN_SET(?, `x`) > 0))", []any{"a", "b"}},
		{"prefix literal", &filter_condition.PrefixCond{Lfield: field, Value: "a%_!"}, "(`x` LIKE ? ESCAPE '!')", []any{"a!%!_!!%"}},
		{"current month", &filter_condition.CurrentCond{Lfield: field, Value: filter_condition.CurrentMonth}, "(DATE_FORMAT(`x`, '%Y-%m') = DATE_FORMAT(NOW(), '%Y-%m'))", nil},
		{"before", &filter_condition.BeforeCond{Lfield: field, Value: []any{int64(2), "day"}}, "(`x` < DATE_SUB(NOW(), INTERVAL ? DAY))", []any{int64(2)}},
		{"tinyint true", &filter_condition.TrueCond{Lfield: &interfaces.Property{Name: "x", Type: interfaces.DataType_Integer, OriginalType: "TINYINT(1)"}}, "(`x` <> 0)", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node, err := connector.ConvertFilterCondition(tc.condition, nil, nil)
			require.NoError(t, err)
			sql, args, err := render(node)
			require.NoError(t, err)
			assert.Equal(t, tc.sql, sql)
			assert.Equal(t, tc.args, args)
		})
	}
	t.Run("LIKE patterns stay bound and never become SQL", func(t *testing.T) {
		condition, err := filter_condition.NewFilterCondition(context.Background(), &interfaces.FilterCondCfg{Field: "x", Operation: filter_condition.OperationLike, Value: `O'Reilly\%_!`}, map[string]*interfaces.Property{"x": field})
		require.NoError(t, err)
		node, err := connector.ConvertFilterCondition(condition, nil, nil)
		require.NoError(t, err)
		sql, args, err := render(node)
		require.NoError(t, err)
		assert.Contains(t, sql, "LIKE ? ESCAPE")
		assert.NotContains(t, sql, "O'Reilly")
		assert.Equal(t, []any{`O'Reilly\%_!`}, args)
	})
	t.Run("temporal parsing preserves the server timezone and precision", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "UTC") {
			return
		}
		field := &interfaces.Property{Name: "created", Type: interfaces.DataType_Datetime}
		condition, err := filter_condition.NewFilterCondition(context.Background(), &interfaces.FilterCondCfg{Field: "created", Operation: filter_condition.OperationEqual, Value: "2026-10-27T12:30:00.123456Z"}, map[string]*interfaces.Property{"created": field})
		require.NoError(t, err)
		node, err := connector.ConvertFilterCondition(condition, nil, nil)
		require.NoError(t, err)
		sql, args, err := render(node)
		require.NoError(t, err)
		assert.Equal(t, "(`created` = CAST(? AS DATETIME(6)))", sql)
		assert.Equal(t, []any{mustCalendarTime(t, "2026-10-27 12:30:00.123456")}, args)
	})
	t.Run("unsupported fulltext and interval syntax are rejected", func(t *testing.T) {
		for _, condition := range []interfaces.FilterCondition{&filter_condition.MatchCond{}, &filter_condition.BeforeCond{Lfield: field, Value: []any{int64(1), "day); DROP TABLE t"}}} {
			node, err := connector.ConvertFilterCondition(condition, nil, nil)
			assert.Error(t, err)
			assert.Nil(t, node)
		}
	})
	t.Run("composite conditions retain null semantics", func(t *testing.T) {
		condition := &filter_condition.AndCond{SubConds: []interfaces.FilterCondition{&filter_condition.NullCond{Lfield: field}, &filter_condition.OrCond{SubConds: []interfaces.FilterCondition{&filter_condition.EmptyCond{Lfield: field}, &filter_condition.NotExistCond{Lfield: field}}}}}
		node, err := connector.ConvertFilterCondition(condition, nil, nil)
		require.NoError(t, err)
		sql, args, err := render(node)
		require.NoError(t, err)
		assert.Equal(t, "((`x` IS NULL) AND ((`x` = '') OR (`x` IS NULL)))", sql)
		assert.Equal(t, []any(nil), args)
		assert.IsType(t, &sb.And{}, node)
	})
}

func TestSqlResourceColumn(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"name", "`name`"}, {"t1.name", "`t1.name`"}, {"col`name", "`col``name`"}, {" t1 . name ", "` t1 . name `"},
	} {
		for _, field := range []*interfaces.Property{{OriginalName: tc.name}, {Name: tc.name}} {
			sql, args, err := render(sqlResourceColumn(field))
			require.NoError(t, err)
			assert.Equal(t, tc.want, sql)
			assert.Empty(t, args)
		}
	}
	sql, args, err := render(sqlResourceColumn(&interfaces.Property{}))
	require.Error(t, err)
	assert.Empty(t, sql)
	assert.Nil(t, args)
}

func TestRelationMembershipSQL(t *testing.T) {
	identity := &interfaces.Property{Name: "dept", Type: interfaces.DataType_String}
	key := &interfaces.Property{Name: "customer_id", Type: interfaces.DataType_Integer}
	dept := &interfaces.Resource{SourceIdentifier: "department_mapping", SchemaDefinition: []*interfaces.Property{identity, key}}
	scope := interfaces.RelationFilter{TargetResourceID: "customer", InputType: "string", Values: []string{"d'1"}, Stages: []interfaces.RelationFilterStage{{ResourceID: "dept", FilterField: "dept", OutputField: "customer_id"}}}
	cfg := &interfaces.FilterCondCfg{Field: key.Name, Operation: filter_condition.OperationRelationIn, Value: scope}
	fields := map[string]*interfaces.Property{key.Name: key}
	_, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
	require.Error(t, err)
	ctx := filter_condition.WithRelationResources(t.Context(), "customer", map[string]*interfaces.Resource{"dept": dept})
	condition, err := filter_condition.NewFilterCondition(ctx, cfg, fields)
	require.NoError(t, err)
	sql, args := toSQL(t, &MariaDBConnector{}, condition)
	require.Contains(t, sql, " IN (SELECT ")
	require.Contains(t, sql, "department_mapping")
	require.Contains(t, sql, "permission_stage_0")
	require.Contains(t, sql, "?")
	require.NotContains(t, sql, "d'1")
	require.Equal(t, []any{"d'1"}, args)
}
