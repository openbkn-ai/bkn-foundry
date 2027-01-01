// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package postgresql

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func TestPostgresqlInfiniteTimestampResults(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	for _, path := range []string{"raw query", "resource query", "raw cursor", "resource cursor"} {
		t.Run(path, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			connector := &PostgresqlConnector{db: db, connected: true}
			columns := []*sqlmock.Column{
				sqlmock.NewColumn("expires").OfType("TIMESTAMP", time.Time{}),
				sqlmock.NewColumn("starts").OfType("TIMESTAMPTZ", time.Time{}),
				sqlmock.NewColumn("known").OfType("TIMESTAMP", time.Time{}),
				sqlmock.NewColumn("day").OfType("DATE", time.Time{}),
				sqlmock.NewColumn("known_day").OfType("DATE", time.Time{}),
				sqlmock.NewColumn("clock").OfType("TIME", ""),
				sqlmock.NewColumn("label").OfType("TEXT", ""),
				sqlmock.NewColumn("description").OfType("TIMESTAMP", time.Time{}),
			}
			stamp := time.Date(2025, time.January, 1, 1, 0, 0, 123456000, time.UTC)
			wantsCursor := strings.HasSuffix(path, "cursor")
			if wantsCursor {
				mock.ExpectBegin()
			}
			if strings.HasPrefix(path, "resource") {
				columns[0] = sqlmock.NewColumn("expires").OfType("TIMESTAMPTZ", time.Time{})
				columns[2] = sqlmock.NewColumn("known").OfType("TIMESTAMPTZ", time.Time{})
				columns[7] = sqlmock.NewColumn("description").OfType("TIMESTAMPTZ", time.Time{})
			}
			rows := sqlmock.NewRowsWithColumnDefinition(columns...).
				AddRow([]byte("infinity"), []byte("-infinity"), stamp, []byte("infinity"),
					stamp.In(time.FixedZone("driver", -5*60*60)), []byte("01:00:00.123456"), []byte("infinity"), "infinity")
			mock.ExpectQuery("SELECT").WillReturnRows(rows).RowsWillBeClosed()
			if wantsCursor {
				mock.ExpectRollback()
			}

			resource := &interfaces.Resource{
				SourceIdentifier: "events",
				SchemaDefinition: []*interfaces.Property{
					{Name: "expires", Type: interfaces.DataType_Timestamp, OriginalType: "timestamp"},
					{Name: "starts", Type: interfaces.DataType_Datetime, OriginalType: "timestamptz"},
					{Name: "known", Type: interfaces.DataType_Timestamp, OriginalType: "timestamp"},
					{Name: "day", Type: interfaces.DataType_Date, OriginalType: "date"},
					{Name: "known_day", Type: interfaces.DataType_Date, OriginalType: "date"},
					{Name: "clock", Type: interfaces.DataType_Time, OriginalType: "time"},
					{Name: "label", Type: interfaces.DataType_Text, OriginalType: "text"},
					{Name: "description", Type: interfaces.DataType_Text, OriginalType: "timestamp"},
				},
			}
			params := &interfaces.ResourceDataQueryParams{}
			query := sb.Select(&sb.Star{}).From(&sb.Table{SourceIdentifier: resource.SourceIdentifier})
			var result *interfaces.ResourceDataQueryResult
			switch path {
			case "raw query":
				result, err = connector.ExecuteSQLBuilder(t.Context(), query)
			case "resource query":
				result, err = connector.ExecuteQuery(t.Context(), resource, params)
			default:
				var session interfaces.QueryPageSession
				if path == "raw cursor" {
					session, err = connector.OpenSQLRead(t.Context(), query, nil, 0)
				} else {
					session, err = connector.OpenTableRead(t.Context(), resource, params)
				}
				require.NoError(t, err)
				defer func() { _ = session.Close() }()
				page, err := session.ReadPage(t.Context(), 1)
				require.NoError(t, err)
				result = &interfaces.ResourceDataQueryResult{Columns: page.Columns, Entries: page.Entries}
				require.NoError(t, session.Close())
			}
			require.NoError(t, err)
			require.Len(t, result.Entries, 1)
			assert.IsType(t, "", result.Entries[0]["day"])
			assert.IsType(t, "", result.Entries[0]["label"])
			if path == "resource cursor" {
				assert.IsType(t, "", result.Entries[0]["description"])
			}
			instant, ok := result.Entries[0]["known"].(common.MillisTime)
			require.True(t, ok)
			assert.Equal(t, "2025-01-01T01:00:00.123456Z", instant.Format(time.RFC3339Nano))
			raw, err := json.Marshal(result.Entries)
			require.NoError(t, err)
			assert.JSONEq(t, `[{
				"expires": "infinity", "starts": "-infinity", "known": "2025-01-01T01:00:00.123Z",
				"day": "infinity", "known_day": "2024-12-31", "clock": "01:00:00.123456", "label": "infinity", "description": "infinity"
			}]`, string(raw))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPostgresqlConnectorExecuteQuery(t *testing.T) {
	t.Run("corrupt source columns stop before querying", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  any
		}{{"null", nil}, {"typed nil", []interfaces.TableColumnMeta(nil)}, {"wrong shape", "corrupt"}} {
			t.Run(tc.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				connector := &PostgresqlConnector{db: db, connected: true}
				field := &interfaces.Property{Name: "id", OriginalName: "native_id", OriginalType: "integer", Type: interfaces.DataType_Integer}
				condition, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{Field: "id", Operation: filter_condition.OperationEqual, Value: 1}, map[string]*interfaces.Property{"id": field})
				require.NoError(t, err)
				resource := &interfaces.Resource{SourceIdentifier: "orders", SourceMetadata: map[string]any{"columns": tc.raw}, SchemaDefinition: []*interfaces.Property{field}}
				result, err := connector.ExecuteQuery(t.Context(), resource, &interfaces.ResourceDataQueryParams{ActualFilterCond: condition, Paging: interfaces.PagingRequest{Limit: 10}})
				require.ErrorContains(t, err, "invalid stored source column metadata")
				assert.Nil(t, result)
				var invalid *interfaces.ConditionBuildError
				assert.NotErrorAs(t, err, &invalid)
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	})
	t.Run("money reads preserve exact decimal text and null values", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		db.SetMaxOpenConns(1)
		connector := &PostgresqlConnector{db: db, connected: true}
		field := &interfaces.Property{Name: "amount", OriginalName: "source_amount", OriginalType: "money", Type: interfaces.DataType_Decimal}
		resource := &interfaces.Resource{SourceIdentifier: `"public"."payments"`, SchemaDefinition: []*interfaces.Property{field}}
		cond, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{Field: "amount", Operation: ">=", Value: json.Number("-92233720368547758.08")}, map[string]*interfaces.Property{"amount": field})
		require.NoError(t, err)
		base := `SELECT CAST("source_amount" AS NUMERIC) AS "amount" FROM "public"."payments" WHERE (CAST("source_amount" AS NUMERIC) >= $1)`
		mock.ExpectQuery(base + ` ORDER BY CAST("source_amount" AS NUMERIC) ASC NULLS LAST LIMIT 10`).WithArgs("-92233720368547758.08").WillReturnRows(sqlmock.NewRows([]string{"amount"}).
			AddRow([]byte("92233720368547758.07")).AddRow([]byte("-92233720368547758.08")).AddRow([]byte("0.00")).AddRow(nil)).RowsWillBeClosed()
		mock.ExpectQuery(`SELECT COUNT(*) FROM (` + base + `) AS "_resource_total"`).WithArgs("-92233720368547758.08").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(4))
		result, err := connector.ExecuteQuery(t.Context(), resource, &interfaces.ResourceDataQueryParams{ActualFilterCond: cond, Sort: []*interfaces.SortField{{Field: "amount", Direction: interfaces.ASC_DIRECTION}}, Paging: interfaces.PagingRequest{Limit: 10}, NeedTotal: true})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"amount": "92233720368547758.07"}, {"amount": "-92233720368547758.08"}, {"amount": "0.00"}, {"amount": nil}}, result.Entries)
		assert.Equal(t, new(int64(4)), result.TotalCount)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("money grouping and aggregate HAVING use the same numeric expression", func(t *testing.T) {
		for _, aggr := range []string{"sum", "avg", "min", "max", "count", "count_distinct"} {
			t.Run(aggr, func(t *testing.T) {
				connector := &PostgresqlConnector{}
				resource := &interfaces.Resource{SourceIdentifier: `"public"."payments"`, SchemaDefinition: []*interfaces.Property{{Name: "amount", OriginalType: "money", Type: interfaces.DataType_Decimal}}}
				params := &interfaces.ResourceDataQueryParams{GroupBy: []*interfaces.GroupByItem{{Property: "amount"}}, Aggregation: &interfaces.Aggregation{Property: "amount", Aggr: aggr, Alias: "total"}, Having: &interfaces.HavingClause{Field: "__value", Operation: ">", Value: json.Number("0.001")}, Paging: interfaces.PagingRequest{Limit: 10}}
				query, err := connector.buildSelectBuilder(resource, params)
				require.NoError(t, err)
				statement, args, err := ToSql(query)
				require.NoError(t, err)
				metric := strings.ToUpper(aggr) + `(CAST("amount" AS NUMERIC))`
				if aggr == "count_distinct" {
					metric = `COUNT(DISTINCT CAST("amount" AS NUMERIC))`
				}
				assert.Equal(t, `SELECT CAST("amount" AS NUMERIC) AS "amount", `+metric+` AS "total" FROM "public"."payments" GROUP BY CAST("amount" AS NUMERIC) HAVING (`+metric+` > $1) ORDER BY "amount" ASC NULLS FIRST LIMIT 10`, statement)
				assert.Equal(t, []any{"0.001"}, args)
			})
		}
	})

	t.Run("aggregate sort aliases and group tie breaks precede pagination", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			sort     []*interfaces.SortField
			groups   []*interfaces.GroupByItem
			alias    string
			implicit bool
			expected string
		}{
			{name: "custom alias through value placeholder", sort: []*interfaces.SortField{{Field: "__value", Direction: interfaces.DESC_DIRECTION}}, alias: "total", expected: "ORDER BY \"total\" DESC NULLS LAST, \"key\" ASC NULLS FIRST"},
			{name: "custom alias directly", sort: []*interfaces.SortField{{Field: "total", Direction: interfaces.DESC_DIRECTION}}, alias: "total", expected: "ORDER BY \"total\" DESC NULLS LAST, \"key\" ASC NULLS FIRST"},
			{name: "default aggregate alias", sort: []*interfaces.SortField{{Field: "__value", Direction: interfaces.DESC_DIRECTION}}, expected: "ORDER BY \"__value\" DESC NULLS LAST, \"key\" ASC NULLS FIRST"},
			{name: "implicit count output", implicit: true, sort: []*interfaces.SortField{{Field: "__value", Direction: interfaces.DESC_DIRECTION}}, expected: "ORDER BY \"__value\" DESC NULLS LAST, \"key\" ASC NULLS FIRST"},
			{name: "no explicit sorting", alias: "total", expected: "ORDER BY \"key\" ASC NULLS FIRST"},
			{name: "explicit group direction is retained", sort: []*interfaces.SortField{{Field: "key", Direction: interfaces.DESC_DIRECTION}}, alias: "total", expected: "ORDER BY \"key\" DESC NULLS LAST"},
			{name: "multi dimension completes only missing keys", sort: []*interfaces.SortField{{Field: "secondary", Direction: interfaces.DESC_DIRECTION}, {Field: "total", Direction: interfaces.ASC_DIRECTION}}, groups: []*interfaces.GroupByItem{{Property: "key"}, {Property: "secondary"}}, alias: "total", expected: "ORDER BY \"secondary\" DESC NULLS LAST, \"total\" ASC NULLS FIRST, \"key\" ASC NULLS FIRST"},
			{name: "calendar tie break uses grouped output", sort: []*interfaces.SortField{{Field: "total", Direction: interfaces.DESC_DIRECTION}}, groups: []*interfaces.GroupByItem{{Property: "created", CalendarInterval: "month"}}, alias: "total", expected: "ORDER BY \"total\" DESC NULLS LAST, \"created\" ASC NULLS FIRST"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				connector := &PostgresqlConnector{}
				groups := tc.groups
				if groups == nil {
					groups = []*interfaces.GroupByItem{{Property: "key"}}
				}
				params := &interfaces.ResourceDataQueryParams{GroupBy: groups, Aggregation: &interfaces.Aggregation{Property: "amount", Aggr: "sum", Alias: tc.alias}, Sort: tc.sort, Paging: interfaces.PagingRequest{Offset: 1, Limit: 1}}
				if tc.implicit {
					params.Aggregation = nil
					params.Having = &interfaces.HavingClause{Field: "count(*)", Operation: ">", Value: 0}
				}
				before, err := json.Marshal(params)
				require.NoError(t, err)
				resource := &interfaces.Resource{SourceIdentifier: "orders", SchemaDefinition: []*interfaces.Property{{Name: "key", OriginalName: "SOURCE_KEY", Type: interfaces.DataType_Integer}, {Name: "secondary", Type: interfaces.DataType_Integer}, {Name: "amount", Type: interfaces.DataType_Integer}, {Name: "created", Type: interfaces.DataType_Datetime}}}
				query, err := connector.buildSelectBuilder(resource, params)
				require.NoError(t, err)
				statement, _, err := ToSql(query)
				require.NoError(t, err)
				assert.Contains(t, statement, tc.expected+" LIMIT 1 OFFSET 1")
				after, err := json.Marshal(params)
				require.NoError(t, err)
				assert.Equal(t, string(before), string(after), "building SQL must not modify query sort fields")
			})
		}
	})

	t.Run("group NULL ordering matches index pagination without changing detail queries", func(t *testing.T) {
		for _, grouped := range []bool{false, true} {
			for _, direction := range []string{interfaces.ASC_DIRECTION, interfaces.DESC_DIRECTION} {
				for _, metric := range []bool{false, true} {
					if metric && !grouped {
						continue
					}
					t.Run(fmt.Sprintf("grouped=%v/direction=%s/metric=%v", grouped, direction, metric), func(t *testing.T) {
						db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
						require.NoError(t, err)
						t.Cleanup(func() {
							mock.ExpectClose()
							require.NoError(t, db.Close())
							require.NoError(t, mock.ExpectationsWereMet())
						})
						connector := &PostgresqlConnector{db: db, connected: true}
						resource := &interfaces.Resource{SourceIdentifier: `"public"."orders"`, SchemaDefinition: []*interfaces.Property{{Name: "key", Type: interfaces.DataType_Integer}}}
						params := &interfaces.ResourceDataQueryParams{Sort: []*interfaces.SortField{{Field: "key", Direction: direction}}, Paging: interfaces.PagingRequest{Limit: 1, Offset: 1}}
						statement := `SELECT "key" AS "key" FROM "public"."orders"`
						columns := []string{"key"}
						values := []driver.Value{int64(1)}
						if grouped {
							params.GroupBy = []*interfaces.GroupByItem{{Property: "key"}}
							statement += ` GROUP BY "key"`
						}
						if metric {
							params.Aggregation = &interfaces.Aggregation{Property: "key", Aggr: "sum", Alias: "total"}
							params.Sort[0].Field = "total"
							statement = `SELECT "key" AS "key", SUM("key") AS "total" FROM "public"."orders" GROUP BY "key"`
							columns = append(columns, "total")
							values = append(values, int64(1))
						}
						nulls := "LAST"
						if grouped && direction == interfaces.ASC_DIRECTION || !grouped && direction == interfaces.DESC_DIRECTION {
							nulls = "FIRST"
						}
						statement += fmt.Sprintf(` ORDER BY "%s" %s NULLS %s`, params.Sort[0].Field, strings.ToUpper(direction), nulls)
						if grouped && metric {
							statement += `, "key" ASC NULLS FIRST`
						}
						statement += " LIMIT 1 OFFSET 1"
						mock.ExpectQuery(statement).WithoutArgs().WillReturnRows(sqlmock.NewRows(columns).AddRow(values...)).RowsWillBeClosed()
						result, err := connector.ExecuteQuery(t.Context(), resource, params)
						require.NoError(t, err)
						require.Len(t, result.Entries, 1)
						assert.Equal(t, int64(1), result.Entries[0]["key"])
					})
				}
			}
		}
	})

	t.Run("aggregate timezone follows its input rather than same-name source field", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "UTC") {
			return
		}
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() {
			mock.ExpectClose()
			require.NoError(t, db.Close())
			require.NoError(t, mock.ExpectationsWereMet())
		})
		connector := &PostgresqlConnector{db: db, connected: true}
		resource := &interfaces.Resource{SourceIdentifier: "events", SchemaDefinition: []*interfaces.Property{
			{Name: "created_at", OriginalType: "timestamptz", Type: interfaces.DataType_Datetime},
			{Name: "payload", OriginalType: "bytea", Type: interfaces.DataType_Binary},
		}}
		value := time.Date(2026, 9, 9, 8, 0, 0, 0, time.FixedZone("source", 2*60*60))
		mock.ExpectQuery("SELECT MAX").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
			sqlmock.NewColumn("payload").OfType("TIMESTAMPTZ", time.Time{}),
		).AddRow(value))
		result, err := connector.ExecuteQuery(context.Background(), resource, &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "created_at", Aggr: "max", Alias: "payload"}})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"payload": common.MillisTime{Time: value.Local()}}}, result.Entries)
	})

	t.Run("aggregate alias conflicts reject duplicate result columns", func(t *testing.T) {
		for _, kind := range []string{"explicit", "default", "implicit"} {
			t.Run(kind, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				t.Cleanup(func() {
					mock.ExpectClose()
					require.NoError(t, db.Close())
					require.NoError(t, mock.ExpectationsWereMet())
				})
				connector := &PostgresqlConnector{db: db, connected: true}
				column := "__value"
				params := &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "*", Aggr: "count"}}
				if kind == "explicit" {
					column = "label"
					params.Aggregation.Alias = column
				}
				if kind == "implicit" {
					params.Aggregation = nil
					params.Having = &interfaces.HavingClause{Field: "count(*)", Operation: ">", Value: 0}
				}
				params.GroupBy = []*interfaces.GroupByItem{{Property: column}}
				resource := &interfaces.Resource{Schema: "APP", SourceIdentifier: "values_table", SchemaDefinition: []*interfaces.Property{{Name: column, OriginalName: "SOURCE_LABEL", OriginalType: "varchar", Type: interfaces.DataType_String}}}
				result, err := connector.ExecuteQuery(context.Background(), resource, params)
				var conflict *interfaces.ConditionBuildError
				require.ErrorAs(t, err, &conflict)
				assert.Equal(t, "aggregate alias conflicts with a group field", conflict.Reason)
				assert.Nil(t, result)
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	})

	t.Run("aggregate aliases may match unprojected binary fields", func(t *testing.T) {
		metadata, content := interfaces.BinaryModeMetadata, interfaces.BinaryModeContent
		for _, mode := range []*string{nil, &metadata, &content} {
			modeName := "not requested"
			if mode != nil {
				modeName = *mode
			}
			for _, alias := range []string{"payload", ""} {
				t.Run(modeName+"/"+alias, func(t *testing.T) {
					db, mock, err := sqlmock.New()
					require.NoError(t, err)
					t.Cleanup(func() {
						mock.ExpectClose()
						require.NoError(t, db.Close())
						require.NoError(t, mock.ExpectationsWereMet())
					})
					connector := &PostgresqlConnector{db: db, connected: true}
					column := alias
					if column == "" {
						column = "__value"
					}
					resource := &interfaces.Resource{Schema: "APP", SourceIdentifier: "values_table", SchemaDefinition: []*interfaces.Property{{Name: column, OriginalName: "PAYLOAD", OriginalType: "BINARY", Type: interfaces.DataType_Binary}}}
					mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{column}).AddRow(int64(7)))
					result, err := connector.ExecuteQuery(context.Background(), resource, &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "*", Aggr: "count", Alias: alias}, BinaryMode: mode})
					require.NoError(t, err)
					assert.Equal(t, []map[string]any{{column: int64(7)}}, result.Entries)
					require.NoError(t, mock.ExpectationsWereMet())
				})
			}
		}
	})

	t.Run("aggregate byte values do not inherit source binary content mode", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() {
			mock.ExpectClose()
			require.NoError(t, db.Close())
			require.NoError(t, mock.ExpectationsWereMet())
		})
		connector := &PostgresqlConnector{db: db, connected: true}
		content := interfaces.BinaryModeContent
		resource := &interfaces.Resource{SourceIdentifier: "values_table", SchemaDefinition: []*interfaces.Property{{Name: "payload", Type: interfaces.DataType_Binary}}}
		mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"payload"}).AddRow([]byte("7")))
		result, err := connector.ExecuteQuery(context.Background(), resource, &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "*", Aggr: "count", Alias: "payload"}, BinaryMode: &content})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"payload": "7"}}, result.Entries)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("shared unavailable rule preserves readable Other and actual NULL", func(t *testing.T) {
		metadata := interfaces.BinaryModeMetadata
		for _, mode := range []*string{nil, &metadata} {
			modeName := "not requested"
			if mode != nil {
				modeName = *mode
			}
			t.Run(modeName, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				t.Cleanup(func() {
					mock.ExpectClose()
					require.NoError(t, db.Close())
					require.NoError(t, mock.ExpectationsWereMet())
				})
				connector := &PostgresqlConnector{db: db, connected: true}
				resource := &interfaces.Resource{Schema: "APP", SourceIdentifier: "values_table", SchemaDefinition: []*interfaces.Property{
					{Name: "blob", Type: interfaces.DataType_Binary}, {Name: "other", Type: interfaces.DataType_Other},
				}}
				mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"blob", "other"}).AddRow(nil, "[1,2]").AddRow(nil, nil))
				result, err := connector.ExecuteQuery(context.Background(), resource, &interfaces.ResourceDataQueryParams{BinaryMode: mode})
				require.NoError(t, err)
				require.Len(t, result.Entries, 2)
				assert.Equal(t, "[1,2]", result.Entries[0]["other"])
				assert.Contains(t, result.Entries[1], "other")
				assert.Nil(t, result.Entries[1]["other"])
				for _, entry := range result.Entries {
					if mode == nil {
						assert.Equal(t, interfaces.ResourceValue{Mode: interfaces.ResourceValueModeUnavailable, Reason: interfaces.ResourceValueReasonNotRequested}, entry["blob"])
					} else {
						assert.Contains(t, entry, "blob")
						assert.Nil(t, entry["blob"])
					}
				}
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	})

	t.Run("invalid projections fail before source execution", func(t *testing.T) {

		for _, tc := range []struct {
			name   string
			schema []*interfaces.Property
			fields []string
			reason interfaces.OutputFieldErrorReason
			field  string
		}{
			{name: "unknown output", schema: []*interfaces.Property{{Name: "id"}}, fields: []string{"missing"}, reason: interfaces.OutputFieldUnknown, field: "missing"},
			{name: "mixed output", schema: []*interfaces.Property{{Name: "id"}}, fields: []string{"id", "missing"}, reason: interfaces.OutputFieldUnknown, field: "missing"},
			{name: "empty output name", schema: []*interfaces.Property{{Name: "id"}}, fields: []string{""}, reason: interfaces.OutputFieldUnknown},
			{name: "empty schema", reason: interfaces.OutputFieldNoneQueryable},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				connector := &PostgresqlConnector{db: db, connected: true}
				resource := &interfaces.Resource{SourceIdentifier: "orders", SchemaDefinition: tc.schema}
				params := &interfaces.ResourceDataQueryParams{OutputFields: tc.fields, NeedTotal: true}
				before := append([]string(nil), tc.fields...)
				result, err := connector.ExecuteQuery(context.Background(), resource, params)
				var output *interfaces.OutputFieldError
				require.ErrorAs(t, err, &output)
				assert.Equal(t, tc.reason, output.Reason)
				assert.Equal(t, tc.field, output.Field)
				assert.Nil(t, result)
				assert.Equal(t, before, params.OutputFields)
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}

	})
	for _, tc := range []struct {
		name      string
		needTotal bool
		rowError  bool
	}{
		{name: "select references removed column"},
		{name: "row iteration returns unknown column", rowError: true},
		{name: "count failure leaves total absent after rows were read", needTotal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			connector := &PostgresqlConnector{db: db, connected: true}
			resource := &interfaces.Resource{SourceIdentifier: "\"public\".\"orders\"", SchemaDefinition: []*interfaces.Property{{Name: "missing", Type: interfaces.DataType_Text}}}
			params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}, NeedTotal: tc.needTotal}
			driverErr := &pq.Error{Code: "42703", Message: "private source column details"}
			if tc.needTotal {
				mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"missing"}).AddRow("value"))
				mock.ExpectQuery("SELECT COUNT").WillReturnError(driverErr)
			} else if tc.rowError {
				mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"missing"}).AddRow("value").RowError(0, driverErr))
			} else {
				mock.ExpectQuery("SELECT").WillReturnError(driverErr)
			}

			result, err := connector.ExecuteQuery(context.Background(), resource, params)

			if tc.needTotal {
				require.NoError(t, err)
				require.Equal(t, []map[string]any{{"missing": "value"}}, result.Entries)
				assert.Nil(t, result.TotalCount)
				require.NoError(t, mock.ExpectationsWereMet())
				return
			}

			assert.Nil(t, result)
			var invalid *interfaces.SourceQueryInvalidParameterError
			require.ErrorAs(t, err, &invalid)
			assert.Equal(t, interfaces.SourceQueryInvalidParameterUnknownColumn, invalid.Reason)
			assert.ErrorIs(t, err, driverErr)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
	for _, tc := range []struct {
		name        string
		groups      []*interfaces.GroupByItem
		aggregation *interfaces.Aggregation
		having      *interfaces.HavingClause
		statement   string
		args        []driver.Value
		total       int64
	}{
		{name: "groups without a metric", groups: []*interfaces.GroupByItem{{Property: "label"}}, statement: `SELECT "label" AS "label" FROM "public"."orders" GROUP BY "label"`, total: 8},
		{name: "HAVING aggregate alias matches its source column", groups: []*interfaces.GroupByItem{{Property: "label"}}, aggregation: &interfaces.Aggregation{Property: "id", Aggr: "sum", Alias: "id"}, having: &interfaces.HavingClause{Field: "__value", Operation: ">", Value: 2}, statement: `SELECT "label" AS "label", SUM("id") AS "id" FROM "public"."orders" GROUP BY "label" HAVING (SUM("id") > CAST($1 AS BIGINT))`, args: []driver.Value{2}, total: 3},
		{name: "group count after HAVING", groups: []*interfaces.GroupByItem{{Property: "label"}}, aggregation: &interfaces.Aggregation{Property: "id", Aggr: "count", Alias: "total"}, having: &interfaces.HavingClause{Field: "__value", Operation: ">", Value: 2}, statement: `SELECT "label" AS "label", COUNT("id") AS "total" FROM "public"."orders" GROUP BY "label" HAVING (COUNT("id") > CAST($1 AS BIGINT))`, args: []driver.Value{2}, total: 3},
		{name: "ungrouped aggregate is one result row", aggregation: &interfaces.Aggregation{Property: "*", Aggr: "count"}, statement: `SELECT COUNT(*) AS "__value" FROM "public"."orders"`, total: 1},
		{name: "implicit count HAVING without grouping", having: &interfaces.HavingClause{Field: "count(*)", Operation: ">", Value: 100}, statement: `SELECT COUNT(*) AS "__value" FROM "public"."orders" HAVING (COUNT(*) > CAST($1 AS BIGINT))`, args: []driver.Value{100}, total: 0},
		{name: "timestamp max HAVING milliseconds", aggregation: &interfaces.Aggregation{Property: "created", Aggr: "max"}, having: &interfaces.HavingClause{Field: "__value", Operation: ">", Value: json.Number("1767225600000")}, statement: `SELECT MAX("created_at") AS "__value" FROM "public"."orders" HAVING (MAX("created_at") > CAST($1 AS TIMESTAMP))`, args: []driver.Value{mustCalendarTime(t, "2026-01-01T08:00:00.000")}, total: 1},
		{name: "date min HAVING calendar date", aggregation: &interfaces.Aggregation{Property: "day", Aggr: "min"}, having: &interfaces.HavingClause{Field: "__value", Operation: "==", Value: "2026-01-01"}, statement: `SELECT MIN("day") AS "__value" FROM "public"."orders" HAVING (MIN("day") = CAST($1 AS DATE))`, args: []driver.Value{"2026-01-01"}, total: 1},
		{name: "zoned max HAVING list", aggregation: &interfaces.Aggregation{Property: "zoned", Aggr: "max"}, having: &interfaces.HavingClause{Field: "__value", Operation: "in", Value: []any{int64(1767225600000), "2026-01-02T02:00:00.000000789+02:00"}}, statement: `SELECT MAX("zoned") AS "__value" FROM "public"."orders" HAVING (MAX("zoned") IN ($1, $2))`, args: []driver.Value{mustCalendarTime(t, "2026-01-01T08:00:00.000"), mustCalendarTime(t, "2026-01-02T08:00:00.000000789")}, total: 1},
		{name: "date min HAVING not in", aggregation: &interfaces.Aggregation{Property: "day", Aggr: "min"}, having: &interfaces.HavingClause{Field: "__value", Operation: "not_in", Value: []any{"2026-01-01"}}, statement: `SELECT MIN("day") AS "__value" FROM "public"."orders" HAVING (MIN("day") NOT IN (CAST($1 AS DATE)))`, args: []driver.Value{"2026-01-01"}, total: 1},
		{name: "date min HAVING range", aggregation: &interfaces.Aggregation{Property: "day", Aggr: "min"}, having: &interfaces.HavingClause{Field: "__value", Operation: "range", Value: []any{"2026-01-01", "2026-01-02"}}, statement: `SELECT MIN("day") AS "__value" FROM "public"."orders" HAVING ((MIN("day") >= CAST($1 AS DATE)) AND (MIN("day") <= CAST($2 AS DATE)))`, args: []driver.Value{"2026-01-01", "2026-01-02"}, total: 1},
		{name: "date max HAVING out range", aggregation: &interfaces.Aggregation{Property: "day", Aggr: "max"}, having: &interfaces.HavingClause{Field: "__value", Operation: "out_range", Value: []any{"2026-01-01", "2026-01-02"}}, statement: `SELECT MAX("day") AS "__value" FROM "public"."orders" HAVING ((MAX("day") < CAST($1 AS DATE)) OR (MAX("day") > CAST($2 AS DATE)))`, args: []driver.Value{"2026-01-01", "2026-01-02"}, total: 1},
		{name: "timestamp min HAVING RFC3339", aggregation: &interfaces.Aggregation{Property: "created", Aggr: "min"}, having: &interfaces.HavingClause{Field: "__value", Operation: ">=", Value: "2026-01-01T00:00:00Z"}, statement: `SELECT MIN("created_at") AS "__value" FROM "public"."orders" HAVING (MIN("created_at") >= CAST($1 AS TIMESTAMP))`, args: []driver.Value{mustCalendarTime(t, "2026-01-01T08:00:00")}, total: 1},
		{name: "count HAVING beside date aggregate stays numeric", aggregation: &interfaces.Aggregation{Property: "day", Aggr: "min"}, having: &interfaces.HavingClause{Field: "count(*)", Operation: ">", Value: 2}, statement: `SELECT MIN("day") AS "__value" FROM "public"."orders" HAVING (COUNT(*) > CAST($1 AS BIGINT))`, args: []driver.Value{2}, total: 1},
	} {
		for _, needTotal := range []bool{false, true} {
			name := tc.name + " without total"
			if needTotal {
				name = tc.name + " with total"
			}
			t.Run(name, func(t *testing.T) {
				if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
					return
				}
				db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				db.SetMaxOpenConns(1)
				connector := &PostgresqlConnector{db: db, connected: true}
				resource := &interfaces.Resource{SourceIdentifier: `"public"."orders"`, SchemaDefinition: []*interfaces.Property{{Name: "label", Type: interfaces.DataType_String}, {Name: "id", Type: interfaces.DataType_Integer}, {Name: "created", OriginalName: "created_at", Type: interfaces.DataType_Datetime, OriginalType: "timestamp without time zone"}, {Name: "day", Type: interfaces.DataType_Date, OriginalType: "date"}, {Name: "zoned", Type: interfaces.DataType_Datetime, OriginalType: "timestamptz"}}}
				params := &interfaces.ResourceDataQueryParams{GroupBy: tc.groups, Aggregation: tc.aggregation, Having: tc.having, NeedTotal: needTotal, Paging: interfaces.PagingRequest{Offset: 10, Limit: 1}}
				// An empty page must still return the full aggregate total when requested.
				pageStatement := tc.statement
				if len(tc.groups) > 0 {
					pageStatement += ` ORDER BY "label" ASC NULLS FIRST`
				}
				mock.ExpectQuery(pageStatement + " LIMIT 1 OFFSET 10").WithArgs(tc.args...).WillReturnRows(sqlmock.NewRows([]string{"value"})).RowsWillBeClosed()
				if needTotal {
					mock.ExpectQuery(`SELECT COUNT(*) FROM (` + tc.statement + `) AS "_resource_total"`).WithArgs(tc.args...).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(tc.total))
				}
				result, err := connector.ExecuteQuery(context.Background(), resource, params)
				require.NoError(t, err)
				assert.Empty(t, result.Entries)
				var wantTotal *int64
				if needTotal {
					wantTotal = &tc.total
				}
				assert.Equal(t, wantTotal, result.TotalCount)
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}

	t.Run("implicit count cannot overwrite the grouped __value field", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &PostgresqlConnector{db: db, connected: true}
		resource := &interfaces.Resource{SourceIdentifier: "orders", SchemaDefinition: []*interfaces.Property{{Name: "__value", Type: interfaces.DataType_String}}}
		result, err := connector.ExecuteQuery(context.Background(), resource, &interfaces.ResourceDataQueryParams{
			GroupBy: []*interfaces.GroupByItem{{Property: "__value"}}, Having: &interfaces.HavingClause{Field: "count(*)", Operation: ">", Value: 0},
		})
		require.ErrorContains(t, err, "aggregate alias conflicts with a group field")
		assert.Nil(t, result)
		require.NoError(t, mock.ExpectationsWereMet())
	})

}

func TestSQLCalendarGroup(t *testing.T) {
	tests := []struct {
		name     string
		interval string
		want     string
	}{
		{name: "minute", interval: interfaces.CALENDAR_UNIT_MINUTE, want: "YYYY-MM-DD HH24:MI"},
		{name: "hour", interval: interfaces.CALENDAR_UNIT_HOUR, want: "YYYY-MM-DD HH24"},
		{name: "day", interval: interfaces.CALENDAR_UNIT_DAY, want: "YYYY-MM-DD"},
		{name: "week", interval: interfaces.CALENDAR_UNIT_WEEK, want: "YYYY-MM-DD"},
		{name: "month", interval: interfaces.CALENDAR_UNIT_MONTH, want: "YYYY-MM"},
		{name: "quarter", interval: interfaces.CALENDAR_UNIT_QUARTER, want: "YYYY-\"Q\"Q"},
		{name: "year", interval: interfaces.CALENDAR_UNIT_YEAR, want: "YYYY"},
		{name: "unknown", interval: "unknown", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expr, err := sqlCalendarGroup(&sb.Column{Name: "created_at"}, tt.interval, nil)
			if tt.interval == "unknown" {
				require.Error(t, err)
				assert.Nil(t, expr)
				return
			}
			require.NoError(t, err)
			text, args, err := renderFilterSQL(expr)
			require.NoError(t, err)
			assert.Equal(t, `TO_CHAR(DATE_TRUNC('`+tt.name+`', "created_at"), '`+tt.want+`')`, text)
			assert.Equal(t, []any(nil), args)
		})
	}
}

func TestBuildSelectBuilderCalendarGroups(t *testing.T) {
	connector := &PostgresqlConnector{}
	resource := &interfaces.Resource{SourceIdentifier: `"public"."events"`, SchemaDefinition: []*interfaces.Property{
		{Name: "delivery", OriginalName: "DeliveryDate", Type: interfaces.DataType_Date},
		{Name: "created", OriginalName: "CreatedAt", Type: interfaces.DataType_Datetime},
		{Name: "updated", OriginalName: "UpdatedAt", Type: interfaces.DataType_Timestamp},
	}}
	for _, tc := range []struct{ unit, dateFormat, datetimeFormat string }{
		{interfaces.CALENDAR_UNIT_DAY, "YYYY-MM-DD", "YYYY-MM-DD"},
		{interfaces.CALENDAR_UNIT_WEEK, "YYYY-MM-DD", "YYYY-MM-DD"},
		{interfaces.CALENDAR_UNIT_MONTH, "YYYY-MM", "YYYY-MM"},
		{interfaces.CALENDAR_UNIT_QUARTER, `YYYY-"Q"Q`, `YYYY-"Q"Q`},
		{interfaces.CALENDAR_UNIT_YEAR, "YYYY", "YYYY"},
	} {
		t.Run(tc.unit, func(t *testing.T) {
			query, err := connector.buildSelectBuilder(resource, &interfaces.ResourceDataQueryParams{
				GroupBy: []*interfaces.GroupByItem{
					{Property: "delivery", CalendarInterval: tc.unit},
					{Property: "created", CalendarInterval: tc.unit},
					{Property: "updated", CalendarInterval: tc.unit},
				},
			})
			require.NoError(t, err)
			text, args, err := ToSql(query)
			require.NoError(t, err)
			date := `TO_CHAR(DATE_TRUNC('` + tc.unit + `', CAST("DeliveryDate" AS TIMESTAMP)), '` + tc.dateFormat + `')`
			datetime := `TO_CHAR(DATE_TRUNC('` + tc.unit + `', "CreatedAt"), '` + tc.datetimeFormat + `')`
			timestamp := `TO_CHAR(DATE_TRUNC('` + tc.unit + `', "UpdatedAt"), '` + tc.datetimeFormat + `')`
			assert.Contains(t, text, `SELECT `+date+` AS "delivery", `+datetime+` AS "created", `+timestamp+` AS "updated"`)
			assert.Contains(t, text, ` GROUP BY `+date+`, `+datetime+`, `+timestamp)
			assert.Contains(t, text, ` ORDER BY "delivery" ASC NULLS FIRST, "created" ASC NULLS FIRST, "updated" ASC NULLS FIRST`)
			assert.Empty(t, args)
		})
	}
}

func TestPostgresqlConnectorExecuteQueryQuotesCalendarIntervalIdentifiers(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	connector := &PostgresqlConnector{db: db, connected: true}
	resource := &interfaces.Resource{
		SourceIdentifier: "\"public\".\"events\"",
		SchemaDefinition: []*interfaces.Property{
			{Name: "createdAt", OriginalName: "createdAt"},
			{Name: "id", OriginalName: "id"},
		},
	}
	params := &interfaces.ResourceDataQueryParams{
		GroupBy:     []*interfaces.GroupByItem{{Property: "createdAt", CalendarInterval: interfaces.CALENDAR_UNIT_DAY}},
		Aggregation: &interfaces.Aggregation{Property: "id", Aggr: "count"},
		Sort:        []*interfaces.SortField{{Field: "createdAt", Direction: interfaces.ASC_DIRECTION}},
		Paging:      interfaces.PagingRequest{Limit: 20},
		NeedTotal:   true,
	}
	expectedQuery := `SELECT TO_CHAR(DATE_TRUNC('day', "createdAt"), 'YYYY-MM-DD') AS "createdAt", COUNT("id") AS "__value" FROM "public"."events" GROUP BY TO_CHAR(DATE_TRUNC('day', "createdAt"), 'YYYY-MM-DD') ORDER BY "createdAt" ASC NULLS FIRST LIMIT 20`
	mock.ExpectQuery(expectedQuery).WithoutArgs().
		WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
			sqlmock.NewColumn("createdAt").OfType("TEXT", ""), sqlmock.NewColumn("__value").OfType("INT8", int64(0)),
		).AddRow("2024-01-01", 1))

	mock.ExpectQuery(`SELECT COUNT(*) FROM (SELECT TO_CHAR(DATE_TRUNC('day', "createdAt"), 'YYYY-MM-DD') AS "createdAt", COUNT("id") AS "__value" FROM "public"."events" GROUP BY TO_CHAR(DATE_TRUNC('day', "createdAt"), 'YYYY-MM-DD')) AS "_resource_total"`).WithoutArgs().WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	result, err := connector.ExecuteQuery(context.Background(), resource, params)
	require.NoError(t, err)
	assert.Equal(t, []interfaces.ColumnInfo{{Name: "createdAt", Type: interfaces.DataType_Text, NativeType: "TEXT"}, {Name: "__value", Type: interfaces.DataType_Integer, NativeType: "INT8"}}, result.Columns)
	assert.Equal(t, new(int64(1)), result.TotalCount)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPostgresqlConnectorExecuteQueryAliasesGroupByFields(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	connector := &PostgresqlConnector{db: db, connected: true}
	resource := &interfaces.Resource{
		SourceIdentifier: "\"public\".\"events\"",
		SchemaDefinition: []*interfaces.Property{
			{Name: "groupKey", OriginalName: "group_key", Type: interfaces.DataType_Text},
			{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer},
		},
	}
	params := &interfaces.ResourceDataQueryParams{
		GroupBy:     []*interfaces.GroupByItem{{Property: "groupKey"}},
		Aggregation: &interfaces.Aggregation{Property: "id", Aggr: "count"},
		Paging:      interfaces.PagingRequest{Limit: 20},
	}
	expectedQuery := "SELECT \"group_key\" AS \"groupKey\", COUNT(\"id\") AS \"__value\" " +
		"FROM \"public\".\"events\" GROUP BY \"group_key\" ORDER BY \"groupKey\" ASC NULLS FIRST LIMIT 20"
	mock.ExpectQuery(expectedQuery).
		WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
			sqlmock.NewColumn("groupKey").OfType("TEXT", ""), sqlmock.NewColumn("__value").OfType("INT8", int64(0)),
		).AddRow("priority", 1))

	result, err := connector.ExecuteQuery(context.Background(), resource, params)
	require.NoError(t, err)
	assert.Equal(t, []interfaces.ColumnInfo{{Name: "groupKey", Type: interfaces.DataType_Text, NativeType: "TEXT"}, {Name: "__value", Type: interfaces.DataType_Integer, NativeType: "INT8"}}, result.Columns)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPostgresqlConnectorExecuteQueryConvertsAliasedTimezoneField(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	connector := &PostgresqlConnector{db: db, connected: true}
	resource := &interfaces.Resource{
		SourceIdentifier: "\"public\".\"events\"",
		SchemaDefinition: []*interfaces.Property{
			{Name: "createdAt", OriginalName: "created_at", Type: interfaces.DataType_Timestamp, OriginalType: "timestamptz"},
		},
	}
	params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 1}}
	utc := time.Date(2026, 9, 9, 8, 0, 0, 0, time.UTC)
	mock.ExpectQuery("SELECT \"created_at\" AS \"createdAt\" FROM \"public\".\"events\" LIMIT 1").
		WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
			sqlmock.NewColumn("createdAt").OfType("TIMESTAMPTZ", time.Time{}),
		).AddRow(utc))

	result, err := connector.ExecuteQuery(context.Background(), resource, params)
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	stamp, ok := result.Entries[0]["createdAt"].(common.MillisTime)
	require.True(t, ok)
	assert.Equal(t, "2026-09-09T16:00:00+08:00", stamp.Format(time.RFC3339))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSQLHavingCondition(t *testing.T) {
	t.Run("invalid temporal value is a request error", func(t *testing.T) {
		field := &interfaces.Property{Name: "created", Type: interfaces.DataType_Datetime}
		_, err := sqlHavingCondition(&interfaces.HavingClause{Field: "__value", Operation: ">", Value: "2026-02-30"}, &sb.Function{Name: "MIN", Args: []sb.SqlNode{&sb.Column{Name: "created"}}}, field)
		var conditionErr *interfaces.ConditionBuildError
		require.ErrorAs(t, err, &conditionErr)
		_, request := interfaces.RequestSideQueryError(err)
		assert.True(t, request)
	})

	for _, tc := range []struct {
		name, operation, sql string
		value                any
		args                 []any
	}{
		{"equal", "==", `(COUNT("id") = CAST($1 AS BIGINT))`, 10, []any{10}},
		{"quoted string stays bound", "!=", `(COUNT("id") <> $1)`, "a' OR 1=1 --", []any{"a' OR 1=1 --"}},
		{"greater equal", ">=", `(COUNT("id") >= CAST($1 AS BIGINT))`, 3, []any{3}},
		{"string list", "in", `(COUNT("id") IN ($1, $2))`, []string{"a'", "b"}, []any{"a'", "b"}},
		{"not in", "not_in", `(COUNT("id") NOT IN (CAST($1 AS BIGINT), CAST($2 AS BIGINT)))`, []any{1, 2}, []any{1, 2}},
		{"range", "range", `((COUNT("id") >= CAST($1 AS BIGINT)) AND (COUNT("id") <= CAST($2 AS BIGINT)))`, []any{1, 3}, []any{1, 3}},
		{"out range", "out_range", `((COUNT("id") < CAST($1 AS BIGINT)) OR (COUNT("id") > CAST($2 AS BIGINT)))`, []any{1, 3}, []any{1, 3}},
		{"empty in", "in", "FALSE", []any{}, nil},
		{"empty not in", "not_in", "TRUE", []any{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expression, err := sqlHavingCondition(&interfaces.HavingClause{Field: "__value", Operation: tc.operation, Value: tc.value}, &sb.Function{Name: "COUNT", Args: []sb.SqlNode{&sb.Column{Name: "id"}}}, nil)
			require.NoError(t, err)
			sql, args, err := renderFilterSQL(expression)
			require.NoError(t, err)
			assert.Equal(t, tc.sql, sql)
			assert.Equal(t, tc.args, args)
		})
	}
	for _, having := range []*interfaces.HavingClause{
		{Field: "name", Operation: "==", Value: 1},
		{Field: "__value", Operation: "like", Value: 1},
		{Field: "__value", Operation: "range", Value: []any{1}},
		{Field: "__value", Operation: "in", Value: 1},
		{Field: "__value", Operation: "=="},
	} {
		_, err := sqlHavingCondition(having, &sb.Function{Name: "COUNT", Args: []sb.SqlNode{&sb.Column{Name: "id"}}}, nil)
		require.Error(t, err)
	}
}

func TestPostgresqlTimeWithZoneAggregateResults(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	resource := &interfaces.Resource{SourceIdentifier: "events", SchemaDefinition: []*interfaces.Property{
		{Name: "opening_time", Type: interfaces.DataType_Time, OriginalType: "timetz"},
	}}
	stamp := time.Date(2026, time.January, 8, 9, 30, 0, 0, time.UTC)
	for _, aggregate := range []string{"min", "max"} {
		t.Run(aggregate, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			connector := &PostgresqlConnector{db: db, connected: true}
			params := &interfaces.ResourceDataQueryParams{
				Aggregation: &interfaces.Aggregation{Aggr: aggregate, Property: "opening_time", Alias: "edge_time"},
			}
			params.Paging.Limit = 5
			query := fmt.Sprintf(`SELECT %s("opening_time") AS "edge_time" FROM events`, strings.ToUpper(aggregate))
			typedColumn := sqlmock.NewColumn("edge_time").OfType("TIMETZ", time.Time{})
			mock.ExpectQuery(query + " LIMIT 5").
				WillReturnRows(sqlmock.NewRowsWithColumnDefinition(typedColumn).AddRow(stamp)).RowsWillBeClosed()

			result, err := connector.ExecuteQuery(t.Context(), resource, params)
			require.NoError(t, err)
			require.Len(t, result.Entries, 1)
			value, ok := result.Entries[0]["edge_time"].(time.Time)
			require.True(t, ok)
			assert.Equal(t, "2026-01-08T17:30:00+08:00", value.Format(time.RFC3339))

			mock.ExpectBegin()
			mock.ExpectQuery(query).
				WillReturnRows(sqlmock.NewRowsWithColumnDefinition(typedColumn).AddRow(stamp)).RowsWillBeClosed()
			mock.ExpectRollback()
			session, err := connector.OpenTableRead(t.Context(), resource, params)
			require.NoError(t, err)
			defer func() { _ = session.Close() }()
			page, err := session.ReadPage(t.Context(), 1)
			require.NoError(t, err)
			assert.Equal(t, result.Entries, page.Entries)
			assert.False(t, page.HasMore)
			require.NoError(t, session.Close())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPostgresqlConnectorScanQueryRow(t *testing.T) {
	t.Run("date uses the driver calendar day", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		stamp := time.Date(2026, time.January, 2, 0, 0, 0, 0, time.FixedZone("driver", 20700))
		mock.ExpectQuery("SELECT day").WillReturnRows(sqlmock.NewRows([]string{"day"}).
			AddRow(stamp).AddRow([]byte("-infinity")).AddRow(nil)).RowsWillBeClosed()
		rows, err := db.QueryContext(t.Context(), "SELECT day")
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		columns := []interfaces.ColumnInfo{{Name: "day", Type: interfaces.DataType_Date, NativeType: "DATE"}}
		options := table.PrepareQueryRowOptions(columns, nil, interfaces.QueryRowOptions{}, nil)
		connector := new(PostgresqlConnector)

		for _, want := range []any{"2026-01-02", "-infinity", nil} {
			require.True(t, rows.Next())
			row, err := connector.ScanQueryRow(rows, columns, options)
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"day": want}, row)
		}
		assert.False(t, rows.Next())
		require.NoError(t, rows.Err())
		require.NoError(t, mock.ExpectationsWereMet())
	})
	for _, tc := range []struct {
		name       string
		zone       string
		nativeType string
		rawSQL     bool
		nullValue  bool
		want       string
	}{
		{name: "zoned time", zone: "Asia/Shanghai", nativeType: "TIME WITH TIME ZONE", want: "2026-09-09T16:00:00+08:00"},
		{name: "null zoned time stays null", zone: "Asia/Shanghai", nativeType: "TIMETZ", nullValue: true},
		{name: "ordinary time keeps its clock", zone: "Asia/Shanghai", nativeType: "TIME", want: "2026-09-09T08:00:00Z"},
		{name: "raw SQL preserves the driver time", zone: "Asia/Shanghai", nativeType: "TIMETZ", rawSQL: true, want: "2026-09-09T08:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !testutil.RunInTimeZone(t, tc.zone) {
				return
			}
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			var value driver.Value = time.Date(2026, time.September, 9, 8, 0, 0, 0, time.UTC)
			if tc.nullValue {
				value = nil
			}
			mock.ExpectQuery("SELECT at").WillReturnRows(sqlmock.NewRows([]string{"at"}).AddRow(value)).RowsWillBeClosed()
			rows, err := db.QueryContext(t.Context(), "SELECT at")
			require.NoError(t, err)
			defer func() { _ = rows.Close() }()
			require.True(t, rows.Next())

			columns := []interfaces.ColumnInfo{{Name: "at", Type: interfaces.DataType_Time, NativeType: tc.nativeType}}
			options := table.PrepareQueryRowOptions(columns, nil, interfaces.QueryRowOptions{RawSQL: tc.rawSQL}, nil)
			row, err := new(PostgresqlConnector).ScanQueryRow(rows, columns, options)
			switch {
			case tc.nullValue:
				require.NoError(t, err)
				assert.Equal(t, map[string]any{"at": nil}, row)
			default:
				require.NoError(t, err)
				converted, ok := row["at"].(time.Time)
				require.True(t, ok)
				assert.Equal(t, tc.want, converted.Format(time.RFC3339))
			}
			assert.False(t, rows.Next())
			require.NoError(t, rows.Err())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestDecodeTemporalValue(t *testing.T) {
	t.Run("uses the supplied location for both timestamp types", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "America/New_York") {
			return
		}
		stamp := time.Date(2026, time.January, 2, 3, 4, 5, 123456789, time.UTC)
		location := time.FixedZone("query", 8*60*60)
		for _, tc := range []struct {
			wallClock bool
			want      string
		}{
			{wallClock: true, want: "2026-01-02T03:04:05.123456789+08:00"},
			{want: "2026-01-02T11:04:05.123456789+08:00"},
		} {
			column := interfaces.ColumnInfo{Name: "value", Type: interfaces.DataType_Timestamp, WallClock: tc.wallClock}
			value, err := decodeTemporalValue(stamp, column, location, false)
			require.NoError(t, err)
			instant, ok := value.(common.MillisTime)
			require.True(t, ok)
			assert.Equal(t, tc.want, instant.Format(time.RFC3339Nano))
		}
	})

	t.Run("rejects a missing location for both timestamp types", func(t *testing.T) {
		stamp := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
		for _, column := range []interfaces.ColumnInfo{
			{Name: "local_time", Type: interfaces.DataType_Timestamp, WallClock: true},
			{Name: "zoned_time", Type: interfaces.DataType_Timestamp},
		} {
			value, err := decodeTemporalValue(stamp, column, nil, false)
			require.ErrorAs(t, err, new(*interfaces.ServerTimeZoneError), column.Name)
			assert.Nil(t, value)
		}
	})
}

func TestDecodeColumnValue(t *testing.T) {
	t.Run("JSON text is opaque", func(t *testing.T) {
		column := interfaces.ColumnInfo{Type: interfaces.DataType_Json}
		for _, text := range []string{`{"n":9007199254740993}`, `[1,true]`, `"scalar"`, "", "true", "null", `{"incomplete":`, "引号\"反斜杠\\\n"} {
			for _, raw := range []any{text, []byte(text)} {
				value, err := decodeColumnValue(raw, column, false)
				require.NoError(t, err)
				assert.Equal(t, text, value)
			}
		}
	})

	t.Run("preserves bytes when requested", func(t *testing.T) {
		raw := []byte("hello")
		value, err := decodeColumnValue(raw, interfaces.ColumnInfo{Type: interfaces.DataType_String}, true)
		require.NoError(t, err)
		assert.Equal(t, raw, value)
	})

	t.Run("preserves other driver values and SQL NULL", func(t *testing.T) {
		stamp := time.Date(2026, 7, 9, 8, 0, 0, 0, time.UTC)
		for _, raw := range []any{stamp, int64(1), nil} {
			value, err := decodeColumnValue(raw, interfaces.ColumnInfo{}, false)
			require.NoError(t, err)
			assert.Equal(t, raw, value)
		}
	})
}

func TestPostgresqlConnectorConnectionString(t *testing.T) {
	t.Run("postgresql build conn string", func(t *testing.T) {
		connector := &PostgresqlConnector{
			config: &postgresqlConfig{
				Host:     "postgres",
				Port:     5432,
				Username: "user",
				Password: "pa ss",
				Database: "/app",
				Options: map[string]any{
					"search_path": "public",
					"sslmode":     "require",
				},
			},
		}

		got := connector.connectionString()

		assert.Contains(t, got, "postgres://user:pa%20ss@postgres:5432/app?")
		assert.Contains(t, got, "search_path=public")
		assert.Contains(t, got, "sslmode=require")

		connector.config.Options = nil
		assert.Contains(t, connector.connectionString(), "sslmode=disable")
	})
}

// TestPostgresqlConnectorExecuteSQLBuilder 验证真正执行 $n 参数、二进制内容及源错误分类。
func TestPostgresqlConnectorExecuteSQLBuilder(t *testing.T) {
	t.Run("decodes lib/pq decimal result metadata", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &PostgresqlConnector{db: db, connected: true}
		columns := []*sqlmock.Column{
			sqlmock.NewColumn("whole").OfType("NUMERIC", "").WithPrecisionAndScale(12, 0),
			sqlmock.NewColumn("rounded").OfType("NUMERIC", "").WithPrecisionAndScale(10, 2046),
			sqlmock.NewColumn("unbounded").OfType("NUMERIC", "").WithPrecisionAndScale(65535, 65531),
		}
		mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(columns...)).RowsWillBeClosed()

		result, err := connector.ExecuteSQLBuilder(t.Context(), sb.Select(&sb.Star{}))
		require.NoError(t, err)
		assert.Equal(t, []interfaces.ColumnInfo{
			{Name: "whole", Type: interfaces.DataType_Decimal, NativeType: "NUMERIC", NumPrecision: 12, NumScale: 0},
			{Name: "rounded", Type: interfaces.DataType_Decimal, NativeType: "NUMERIC", NumPrecision: 10, NumScale: -2},
			{Name: "unbounded", Type: interfaces.DataType_Decimal, NativeType: "NUMERIC"},
		}, result.Columns)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("computed timestamps retain their native types", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "UTC") {
			return
		}
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &PostgresqlConnector{db: db, connected: true}
		query := sb.Select(
			&sb.Alias{Expr: &sb.Function{Name: "COALESCE", Args: []sb.SqlNode{&sb.Column{Name: "local_ts"}}}, Name: "local_value"},
			&sb.Alias{Expr: &sb.Function{Name: "COALESCE", Args: []sb.SqlNode{&sb.Column{Name: "instant"}}}, Name: "zoned_value"},
		).From(&sb.Table{SourceIdentifier: "events"})
		stamp := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
		query.OutputNativeTypes = map[string]string{"local_value": "timestamp", "zoned_value": "timestamptz"}
		mock.ExpectQuery(`SELECT COALESCE("local_ts") AS "local_value", COALESCE("instant") AS "zoned_value" FROM events`).
			WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
				sqlmock.NewColumn("local_value").OfType("TIMESTAMP", time.Time{}),
				sqlmock.NewColumn("zoned_value").OfType("TIMESTAMPTZ", time.Time{}),
			).AddRow(stamp, stamp)).RowsWillBeClosed()

		result, err := connector.ExecuteSQLBuilder(t.Context(), query)
		require.NoError(t, err)
		assert.Equal(t, []interfaces.ColumnInfo{
			{Name: "local_value", Type: interfaces.DataType_Timestamp, NativeType: "TIMESTAMP", WallClock: true},
			{Name: "zoned_value", Type: interfaces.DataType_Timestamp, NativeType: "TIMESTAMPTZ"},
		}, result.Columns)
		assert.Equal(t, []map[string]any{{"local_value": common.MillisTime{Time: stamp.Local()}, "zoned_value": common.MillisTime{Time: stamp.Local()}}}, result.Entries)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("rejects unexpected timestamps without reparsing text", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &PostgresqlConnector{db: db, connected: true}
		column := sqlmock.NewColumn("created").OfType("TIMESTAMPTZ", time.Time{})
		rows := sqlmock.NewRowsWithColumnDefinition(column).AddRow("2026-01-02T03:04:05.123456Z")
		mock.ExpectQuery("SELECT").WillReturnRows(rows).RowsWillBeClosed()

		result, err := connector.ExecuteSQLBuilder(t.Context(), sb.Select(&sb.Star{}).From(&sb.Table{SourceIdentifier: "events"}))
		assert.Nil(t, result)
		require.ErrorContains(t, err, `unable to format date-time result column "created"`)
		assert.NotContains(t, err.Error(), "2026-01-02T03:04:05.123456Z")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("SQL money source projections return decimal text and preserve nulls", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &PostgresqlConnector{db: db, connected: true}
		query := sb.Select(&sb.Star{}).From(&sb.Table{SourceIdentifier: `"public"."payments"`, SourceName: "payments", ColumnNames: []string{"amount"}, ColumnOriginalTypes: map[string]string{"amount": "money"}})
		mock.ExpectQuery(`SELECT * FROM (SELECT CAST("amount" AS NUMERIC) AS "amount" FROM "public"."payments") AS "payments"`).WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("amount").OfType("NUMERIC", "")).AddRow([]byte("92233720368547758.07")).AddRow([]byte("-0.001")).AddRow(nil)).RowsWillBeClosed()
		result, err := connector.ExecuteSQLBuilder(t.Context(), query)
		require.NoError(t, err)
		assert.Equal(t, []interfaces.ColumnInfo{{Name: "amount", Type: interfaces.DataType_Decimal, NativeType: "NUMERIC"}}, result.Columns)
		assert.Equal(t, []map[string]any{{"amount": "92233720368547758.07"}, {"amount": "-0.001"}, {"amount": nil}}, result.Entries)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("bound numeric parameters and native bytea survive scanning", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &PostgresqlConnector{db: db, connected: true}
		query := sb.Select(&sb.Column{Name: "payload"}, &sb.Alias{Expr: &sb.Param{Value: json.Number("10.1234567890")}, Name: "amount"})
		query.OutputNativeTypes = map[string]string{"payload": "bytea"}
		mock.ExpectQuery(`SELECT "payload", CAST($1 AS NUMERIC) AS "amount"`).WithArgs("10.1234567890").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("payload").OfType("BYTEA", []byte{}), sqlmock.NewColumn("amount").OfType("NUMERIC", "")).AddRow([]byte{0, 255}, []byte("10.1234567890"))).RowsWillBeClosed()
		result, err := connector.ExecuteSQLBuilder(context.Background(), query)
		require.NoError(t, err)
		require.Len(t, result.Entries, 1)
		assert.Equal(t, []byte{0, 255}, result.Entries[0]["payload"])
		assert.Equal(t, "10.1234567890", result.Entries[0]["amount"])
		require.NotNil(t, result.TotalCount)
		assert.Equal(t, int64(1), *result.TotalCount)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	for _, code := range []string{"22007"} {
		t.Run(code+" maps date errors from the query", func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			connector := &PostgresqlConnector{db: db, connected: true}
			cause := &pq.Error{Code: pqerror.Code(code), Message: "private source SQL and values"}
			value := mustCalendarTime(t, "2025-01-01T12:34:56.123456789")
			mock.ExpectQuery(`SELECT CAST($1 AS TIMESTAMP)`).WithArgs(value).WillReturnError(cause)
			result, err := connector.ExecuteSQLBuilder(t.Context(), sb.Select(&sb.TemporalLiteral{Time: value, FractionDigits: 9}))
			assert.Nil(t, result)
			var failure *interfaces.TemporalFormatError
			require.ErrorAs(t, err, &failure)
			assert.ErrorIs(t, err, cause)
			assert.NotContains(t, failure.Error(), "private")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
	for _, code := range []string{"42601", "42703", "42803", "42804", "42883", "22P02", "22003", "22008", "22021", "08006"} {
		t.Run(code, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			connector := &PostgresqlConnector{db: db, connected: true}
			cause := &pq.Error{Code: pqerror.Code(code), Message: "private source SQL and values"}
			mock.ExpectQuery("SELECT").WillReturnError(cause)
			result, err := connector.ExecuteSQLBuilder(context.Background(), sb.Select(&sb.Star{}))
			assert.Nil(t, result)
			require.Error(t, err)
			assert.ErrorIs(t, err, cause)
			var temporal *interfaces.TemporalFormatError
			assert.NotErrorAs(t, err, &temporal)
			var invalid *interfaces.SourceQueryInvalidParameterError
			if code == "08006" {
				assert.NotErrorAs(t, err, &invalid)
			} else {
				require.ErrorAs(t, err, &invalid)
				want := interfaces.SourceQueryInvalidParameterInvalidQuery
				if code == "42703" {
					want = interfaces.SourceQueryInvalidParameterUnknownColumn
				}
				assert.Equal(t, want, invalid.Reason)
				detail, ok := interfaces.RequestSideQueryError(err)
				assert.True(t, ok)
				assert.NotContains(t, detail, "private")
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPostgresqlReadWithSessionTimeZone(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	for _, tc := range []struct {
		name, timezone, statement, want string
		offset                          int
		stream                          bool
	}{
		{"resource query", "UTC", `SELECT CAST("created" AS pg_catalog.timestamptz) AS "created", "day" AS "day" FROM events LIMIT 1`, "2026-01-02T17:00:00+08:00", 0, false},
		{"SQL builder direct columns", "UTC-01:00", `SELECT CAST("created" AS pg_catalog.timestamptz) AS "created", "day" FROM events`, "2026-01-02T16:00:00+08:00", 3600, false},
		{"SQL cursor using the database default", "", `SELECT CAST("created" AS pg_catalog.timestamptz) AS "created", "day" FROM events`, "2026-01-02T16:00:00+08:00", 3600, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			connector := &PostgresqlConnector{
				db: db, connected: true,
				config: &postgresqlConfig{Options: map[string]any{"timezone": tc.timezone}},
			}
			query := sb.Select(&sb.Column{Name: "created"}, &sb.Column{Name: "day"}).From(&sb.Table{
				SourceIdentifier:    "events",
				ColumnOriginalTypes: map[string]string{"created": "timestamp(6)", "day": "date"},
			})
			source := time.FixedZone("session", tc.offset)
			instant := time.Date(2026, time.January, 2, 9, 0, 0, 0, source)
			day := time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC)

			if tc.stream {
				mock.ExpectBegin()
			}
			mock.ExpectQuery(tc.statement).
				WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
					sqlmock.NewColumn("created").OfType("TIMESTAMPTZ", time.Time{}),
					sqlmock.NewColumn("day").OfType("DATE", time.Time{}),
				).AddRow(instant, day)).RowsWillBeClosed()
			if tc.stream {
				mock.ExpectRollback()
			}

			var entries []map[string]any
			var columns []interfaces.ColumnInfo
			switch {
			case tc.stream:
				session, err := connector.OpenSQLRead(t.Context(), query, nil, 0)
				require.NoError(t, err)
				defer func() { _ = session.Close() }()
				page, err := session.ReadPage(t.Context(), 1)
				require.NoError(t, err)
				entries, columns = page.Entries, page.Columns
				require.NoError(t, session.Close())
			case tc.name == "resource query":
				resource := &interfaces.Resource{SourceIdentifier: "events", SchemaDefinition: []*interfaces.Property{
					{Name: "created", Type: interfaces.DataType_Timestamp, OriginalType: "timestamp(6) without time zone"},
					{Name: "day", Type: interfaces.DataType_Date, OriginalType: "date"},
				}}
				result, err := connector.ExecuteQuery(t.Context(), resource, &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 1}})
				require.NoError(t, err)
				entries, columns = result.Entries, result.Columns
			default:
				result, err := connector.ExecuteSQLBuilder(t.Context(), query)
				require.NoError(t, err)
				entries, columns = result.Entries, result.Columns
			}
			require.Len(t, entries, 1)
			value, ok := entries[0]["created"].(common.MillisTime)
			require.True(t, ok)
			assert.Equal(t, tc.want, value.Format(time.RFC3339))
			assert.Equal(t, "2026-01-02", entries[0]["day"])
			assert.Equal(t, "TIMESTAMPTZ", columns[0].NativeType)
			assert.False(t, columns[0].WallClock)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPostgresqlTimeProjectionPreservesQuerySemantics(t *testing.T) {
	created := &sb.Column{Qualifier: "e", Name: "created"}
	id := &sb.Column{Qualifier: "e", Name: "id"}
	createdAlias := &sb.Column{Name: "created"}
	const original = `SELECT "e"."created" AS "created", "e"."id" FROM events AS "e"`
	const converted = `SELECT CAST("e"."created" AS pg_catalog.timestamptz) AS "created", "e"."id" FROM events AS "e"`
	const outer = `SELECT CAST("_vega_source"."created" AS pg_catalog.timestamptz) AS "created", "_vega_source"."id" FROM (`
	for _, tc := range []struct {
		name  string
		setUp func(*sb.SelectBuilder)
		want  string
	}{
		{"cast after ordering by timestamp position", func(q *sb.SelectBuilder) {
			q.OrderBy(sb.Order{Position: 1})
		}, outer + original + ` ORDER BY 1 ASC NULLS FIRST) AS "_vega_source"`},
		{"cast directly when ordering by another position", func(q *sb.SelectBuilder) {
			q.OrderBy(sb.Order{Position: 2})
		}, converted + ` ORDER BY 2 ASC NULLS FIRST`},
		{"cast after ordering by timestamp alias", func(q *sb.SelectBuilder) {
			q.OrderBy(sb.Order{Expr: createdAlias})
		}, outer + original + ` ORDER BY "created" ASC NULLS FIRST) AS "_vega_source"`},
		{"cast after distinct with explicit aliases", func(q *sb.SelectBuilder) {
			q.DistinctPart = true
			q.Columns(&sb.Alias{Expr: id, Name: "other_id"})
		}, `SELECT CAST("_vega_source"."created" AS pg_catalog.timestamptz) AS "created", "_vega_source"."id", "_vega_source"."other_id" FROM (SELECT DISTINCT "e"."created" AS "created", "e"."id", "e"."id" AS "other_id" FROM events AS "e") AS "_vega_source"`},
		{"cast after grouping by timestamp position", func(q *sb.SelectBuilder) {
			q.GroupBy(&sb.Literal{Value: json.Number("1")}, id)
		}, outer + original + ` GROUP BY 1, "e"."id") AS "_vega_source"`},
		{"cast directly when grouping by source column and another position", func(q *sb.SelectBuilder) {
			q.GroupBy(created, &sb.Literal{Value: json.Number("2")})
		}, converted + ` GROUP BY "e"."created", 2`},
		{"cast directly when grouping by unqualified source column", func(q *sb.SelectBuilder) {
			q.GroupBy(createdAlias, id)
		}, converted + ` GROUP BY "created", "e"."id"`},
		{"cast after grouping by timestamp alias", func(q *sb.SelectBuilder) {
			q.ColumnsPart[0] = &sb.Alias{Expr: created, Name: "day"}
			q.GroupBy(&sb.Column{Name: "day"}, id)
		}, `SELECT CAST("_vega_source"."day" AS pg_catalog.timestamptz) AS "day", "_vega_source"."id" FROM (SELECT "e"."created" AS "day", "e"."id" FROM events AS "e" GROUP BY "day", "e"."id") AS "_vega_source"`},
		{"having uses the source projection", func(q *sb.SelectBuilder) {
			q.GroupBy(created, id).Having(&sb.IsNull{Expr: createdAlias})
		}, converted + ` GROUP BY "e"."created", "e"."id" HAVING ("e"."created" IS NULL)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := sb.Select(&sb.Alias{Expr: created, Name: "created"}, id).
				From(&sb.Table{SourceIdentifier: "events", Alias: "e", ColumnOriginalTypes: map[string]string{"created": "timestamp without time zone"}})
			tc.setUp(query)
			statement, err := readStatement(query)
			require.NoError(t, err)
			projected, err := readResultStatement(query)
			require.NoError(t, err)
			assert.Equal(t, tc.want, projected.Text)
			original, err := readStatement(query)
			require.NoError(t, err)
			assert.Equal(t, statement, original)
		})
	}
}

func TestPostgresqlConnectorOpenTableRead(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		mock.ExpectClose()
		assert.NoError(t, db.Close())
	})
	connector := &PostgresqlConnector{db: db, connected: true}
	resource := &interfaces.Resource{
		SourceIdentifier: "events",
		SchemaDefinition: []*interfaces.Property{
			{Name: "created", Type: interfaces.DataType_Datetime, OriginalType: "timestamptz"},
			{Name: "payload", Type: interfaces.DataType_Binary, OriginalType: "bytea"},
		},
	}
	timestamp := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.FixedZone("source", 8*60*60))
	payload := []byte{0, 255}
	mock.ExpectBegin()
	rows := sqlmock.NewRows([]string{"created", "payload"}).AddRow(timestamp, payload).AddRow(timestamp, payload)
	mock.ExpectQuery("SELECT").WillReturnRows(rows).RowsWillBeClosed()
	mock.ExpectRollback()

	mode := interfaces.BinaryModeContent
	session, err := connector.OpenTableRead(t.Context(), resource, &interfaces.ResourceDataQueryParams{BinaryMode: &mode})
	require.NoError(t, err)
	defer func() { _ = session.Close() }()
	page, err := session.ReadPage(t.Context(), 1)
	require.NoError(t, err)
	want := []map[string]any{{"created": common.MillisTime{Time: timestamp.Local()}, "payload": payload}}
	assert.Equal(t, want, page.Entries)
	assert.True(t, page.HasMore)

	mode = interfaces.BinaryModeMetadata
	resource.SchemaDefinition[0].OriginalType = "timestamp"
	last, err := session.ReadPage(t.Context(), 1)
	require.NoError(t, err)
	assert.Equal(t, want, last.Entries)
	assert.False(t, last.HasMore)
	require.NoError(t, session.Close())
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestPostgresqlConnectorOpenSQLBuilder 检查 Rows 转交、重复列关闭及取消前不创建连接。
func TestPostgresqlConnectorOpenSQLBuilder(t *testing.T) {
	t.Run("duplicate names with distinct timestamp close Rows before returning error", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &PostgresqlConnector{db: db, connected: true}
		id := &sb.Column{Name: "id"}
		query := sb.Select(id, id, &sb.Column{Name: "created"}).
			From(&sb.Table{SourceIdentifier: "events", ColumnOriginalTypes: map[string]string{"created": "timestamp"}})
		query.DistinctPart = true
		mock.ExpectQuery(`SELECT DISTINCT "id", "id", "created" FROM events`).
			WillReturnRows(sqlmock.NewRows([]string{"id", "id", "created"})).RowsWillBeClosed()
		rows, columns, err := connector.OpenSQLBuilder(t.Context(), query)
		if rows != nil {
			assert.NoError(t, rows.Err())
			defer func() { assert.NoError(t, rows.Close()) }()
		}
		var invalid *interfaces.ConditionBuildError
		require.ErrorAs(t, err, &invalid)
		assert.ErrorContains(t, err, "use explicit aliases")
		assert.Nil(t, rows)
		assert.Nil(t, columns)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("cancellation and unsupported casts do not connect", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		connector := &PostgresqlConnector{}
		rows, _, err := connector.OpenSQLBuilder(ctx, sb.Select(&sb.Star{}))
		if rows != nil {
			assert.NoError(t, rows.Err())
			defer func() { assert.NoError(t, rows.Close()) }()
		}
		assert.Nil(t, rows)
		assert.ErrorIs(t, err, context.Canceled)
		rows, _, err = connector.OpenSQLBuilder(context.Background(), sb.Select(&sb.Cast{Expr: &sb.Param{Value: 1}, Type: sb.CastUnsignedInteger}))
		if rows != nil {
			assert.NoError(t, rows.Err())
			defer func() { assert.NoError(t, rows.Close()) }()
		}
		assert.Nil(t, rows)
		var invalid *interfaces.ConditionBuildError
		require.ErrorAs(t, err, &invalid)
	})
}

func TestClassifyQueryErrorUnknownColumnName(t *testing.T) {
	for message, want := range map[string]string{
		`column "native_name" does not exist`:  "native_name",
		`column t0.native_name does not exist`: "native_name",
		"private source column details":        "",
	} {
		err := (&PostgresqlConnector{}).ClassifyQueryError(&pq.Error{Code: "42703", Message: message})
		var invalid *interfaces.SourceQueryInvalidParameterError
		require.ErrorAs(t, err, &invalid)
		assert.Equal(t, want, invalid.DriverColumn, message)
		detail, _ := interfaces.RequestSideQueryError(err)
		assert.Equal(t, "query references an unknown column", detail)
	}
}
