// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mariadb

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/compiler"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

type unknownNode struct{ *sb.Column }

func TestMariaDBConnectorStructuredVectorProjection(t *testing.T) {
	metadata, content := interfaces.BinaryModeMetadata, interfaces.BinaryModeContent
	for _, test := range []struct {
		name         string
		cursor       bool
		outputFields []string
		binaryMode   *string
	}{
		{name: "single with default fields"},
		{name: "single with explicit projection", outputFields: []string{"embedding"}, binaryMode: &content},
		{name: "cursor with default fields", cursor: true, binaryMode: &metadata},
		{name: "cursor with explicit projection", cursor: true, outputFields: []string{"embedding"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			t.Cleanup(func() {
				mock.ExpectClose()
				assert.NoError(t, db.Close())
				assert.NoError(t, mock.ExpectationsWereMet())
			})
			connector := &MariaDBConnector{db: db, connected: true}
			resource := &interfaces.Resource{
				SourceIdentifier: "vectors",
				SchemaDefinition: []*interfaces.Property{{
					Name: "embedding", OriginalName: "native_vector", OriginalType: "vector(3)", Type: interfaces.DataType_Other,
				}},
			}
			params := &interfaces.ResourceDataQueryParams{
				OutputFields: test.outputFields,
				BinaryMode:   test.binaryMode,
				Paging:       interfaces.PagingRequest{Limit: 10},
				NeedTotal:    true,
			}
			rows := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("embedding").OfType("VARBINARY", []byte{})).
				AddRow([]byte{0, 0, 0x80, 0x3f, 0, 0, 0x20, 0xc0, 0, 0, 0x40, 0x40}).
				AddRow(nil)
			const projection = "SELECT `native_vector` AS `embedding` FROM vectors"
			const countQuery = "SELECT COUNT(*) FROM (" + projection + ") AS `_resource_total`"
			var entries []map[string]any
			var total *int64
			if test.cursor {
				mock.ExpectBegin()
				mock.ExpectQuery(countQuery).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
				mock.ExpectQuery(projection).WillReturnRows(rows).RowsWillBeClosed()
				mock.ExpectRollback()
				session, err := connector.OpenTableRead(t.Context(), resource, params)
				require.NoError(t, err)
				defer func() { assert.NoError(t, session.Close()) }()
				total, err = session.ReadTotal(t.Context())
				require.NoError(t, err)
				page, err := session.ReadPage(t.Context(), params.Paging.Limit)
				require.NoError(t, err)
				entries = page.Entries
			} else {
				mock.ExpectQuery(projection + " LIMIT 10").WillReturnRows(rows).RowsWillBeClosed()
				mock.ExpectQuery(countQuery).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
				result, err := connector.ExecuteQuery(t.Context(), resource, params)
				require.NoError(t, err)
				entries, total = result.Entries, result.TotalCount
			}
			body, err := jsoncodec.Marshal(entries)
			require.NoError(t, err)
			assert.JSONEq(t, `[{"embedding":[1,-2.5,3]},{"embedding":null}]`, string(body))
			assert.Equal(t, new(int64(2)), total)
		})
	}
}

func TestMariaDBConnectorExecuteQuery(t *testing.T) {
	t.Run("discovered XMLTYPE supports text filtering and projection", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		t.Cleanup(func() {
			mock.ExpectClose()
			assert.NoError(t, db.Close())
			assert.NoError(t, mock.ExpectationsWereMet())
		})
		connector := &MariaDBConnector{db: db, connected: true}
		field := &interfaces.Property{Name: "document", OriginalName: "source_document", OriginalType: "xmltype", Type: connector.MapType("xmltype")}
		resource := &interfaces.Resource{SourceIdentifier: "documents", SchemaDefinition: []*interfaces.Property{field}}
		condition, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{
			Field: "document", Operation: filter_condition.OperationLike, ValueFrom: interfaces.ValueFrom_Const, Value: "%first%",
		}, map[string]*interfaces.Property{field.Name: field})
		require.NoError(t, err)

		const document = "<item>first</item>"
		rows := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("document").OfType("LONGTEXT", "")).AddRow([]byte(document))
		mock.ExpectQuery("SELECT `source_document` AS `document` FROM documents WHERE (`source_document` LIKE ? ESCAPE CONCAT('', CHAR(92 USING ascii))) LIMIT 10").
			WithArgs("%first%").WillReturnRows(rows).RowsWillBeClosed()
		result, err := connector.ExecuteQuery(t.Context(), resource, &interfaces.ResourceDataQueryParams{
			OutputFields: []string{field.Name}, ActualFilterCond: condition, Paging: interfaces.PagingRequest{Limit: 10},
		})
		require.NoError(t, err)
		assert.Equal(t, []interfaces.ColumnInfo{{Name: field.Name, Type: interfaces.DataType_Text, NativeType: "LONGTEXT"}}, result.Columns)
		assert.Equal(t, []map[string]any{{field.Name: document}}, result.Entries)
	})

	t.Run("corrupt source columns stop before querying", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  any
		}{{"null", nil}, {"typed nil", []interfaces.TableColumnMeta(nil)}, {"wrong shape", "corrupt"}} {
			t.Run(tc.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				connector := &MariaDBConnector{db: db, connected: true}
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
	t.Run("aggregate sort aliases and group tie breaks precede pagination", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			sort     []*interfaces.SortField
			groups   []*interfaces.GroupByItem
			alias    string
			implicit bool
			expected string
		}{
			{name: "custom alias through value placeholder", sort: []*interfaces.SortField{{Field: "__value", Direction: interfaces.DESC_DIRECTION}}, alias: "total", expected: "ORDER BY `total` DESC, `SOURCE_KEY` ASC"},
			{name: "custom alias directly", sort: []*interfaces.SortField{{Field: "total", Direction: interfaces.DESC_DIRECTION}}, alias: "total", expected: "ORDER BY `total` DESC, `SOURCE_KEY` ASC"},
			{name: "default aggregate alias", sort: []*interfaces.SortField{{Field: "__value", Direction: interfaces.DESC_DIRECTION}}, expected: "ORDER BY `__value` DESC, `SOURCE_KEY` ASC"},
			{name: "implicit count output", implicit: true, sort: []*interfaces.SortField{{Field: "__value", Direction: interfaces.DESC_DIRECTION}}, expected: "ORDER BY `__value` DESC, `SOURCE_KEY` ASC"},
			{name: "no explicit sorting", alias: "total", expected: "ORDER BY `SOURCE_KEY` ASC"},
			{name: "explicit group direction is retained", sort: []*interfaces.SortField{{Field: "key", Direction: interfaces.DESC_DIRECTION}}, alias: "total", expected: "ORDER BY `SOURCE_KEY` DESC"},
			{name: "multi dimension completes only missing keys", sort: []*interfaces.SortField{{Field: "secondary", Direction: interfaces.DESC_DIRECTION}, {Field: "total", Direction: interfaces.ASC_DIRECTION}}, groups: []*interfaces.GroupByItem{{Property: "key"}, {Property: "secondary"}}, alias: "total", expected: "ORDER BY `secondary` DESC, `total` ASC, `SOURCE_KEY` ASC"},
			{name: "calendar tie break uses grouped output", sort: []*interfaces.SortField{{Field: "total", Direction: interfaces.DESC_DIRECTION}}, groups: []*interfaces.GroupByItem{{Property: "created", CalendarInterval: "month"}}, alias: "total", expected: "ORDER BY `total` DESC, DATE_FORMAT(`created`, '%Y-%m') ASC"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				connector := &MariaDBConnector{}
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

	t.Run("discovered BIT uses existing binary modes and retains integer values", func(t *testing.T) {
		metadata, content := interfaces.BinaryModeMetadata, interfaces.BinaryModeContent
		for _, native := range []string{"bit(1)", "bit(8)", "bit(17)"} {
			for _, mode := range []*string{nil, &metadata, &content} {
				modeName := "not requested"
				if mode != nil {
					modeName = *mode
				}
				t.Run(native+"/"+modeName, func(t *testing.T) {
					db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
					require.NoError(t, err)
					defer func() { _ = db.Close() }()
					connector := &MariaDBConnector{db: db, connected: true}
					resource := &interfaces.Resource{SourceIdentifier: "orders", SchemaDefinition: []*interfaces.Property{
						{Name: "bits", OriginalType: native, Type: connector.MapType(native)},
						{Name: "flag", OriginalType: "tinyint(1)", Type: connector.MapType("tinyint(1)")},
					}}
					nonzero, zero := []byte{1}, []byte{0}
					switch native {
					case "bit(8)":
						nonzero = []byte{0xff}
					case "bit(17)":
						nonzero, zero = []byte{1, 0xff, 0xff}, []byte{0, 0, 0}
					}
					projection := "NULL"
					rows := sqlmock.NewRows([]string{"bits", "flag"})
					switch modeName {
					case interfaces.BinaryModeContent:
						projection = "`bits`"
						rows.AddRow(nonzero, int64(127)).AddRow(zero, int64(0)).AddRow(nil, nil)
					case interfaces.BinaryModeMetadata:
						projection = "OCTET_LENGTH(`bits`)"
						rows.AddRow(int64(len(nonzero)), int64(127)).AddRow(int64(len(zero)), int64(0)).AddRow(nil, nil)
					default:
						rows.AddRow(nil, int64(127)).AddRow(nil, int64(0)).AddRow(nil, nil)
					}
					expected := mock.ExpectQuery("SELECT " + projection + " AS `bits`, `flag` AS `flag` FROM orders LIMIT 10")
					expected.WithoutArgs()
					expected.WillReturnRows(rows)
					result, err := connector.ExecuteQuery(context.Background(), resource, &interfaces.ResourceDataQueryParams{BinaryMode: mode, Paging: interfaces.PagingRequest{Limit: 10}})
					require.NoError(t, err)
					require.Len(t, result.Entries, 3)
					assert.Equal(t, int64(127), result.Entries[0]["flag"])
					assert.Equal(t, int64(0), result.Entries[1]["flag"])
					assert.Nil(t, result.Entries[2]["flag"])
					switch modeName {
					case interfaces.BinaryModeContent:
						assert.Equal(t, nonzero, result.Entries[0]["bits"])
						assert.Equal(t, zero, result.Entries[1]["bits"])
						assert.Nil(t, result.Entries[2]["bits"])
					case interfaces.BinaryModeMetadata:
						assert.Equal(t, int64(len(nonzero)), result.Entries[0]["bits"])
						assert.Equal(t, int64(len(zero)), result.Entries[1]["bits"])
						assert.Nil(t, result.Entries[2]["bits"])
					default:
						for _, entry := range result.Entries {
							assert.Equal(t, interfaces.ResourceValue{Mode: interfaces.ResourceValueModeUnavailable, Reason: interfaces.ResourceValueReasonNotRequested}, entry["bits"])
						}
					}
					require.NoError(t, mock.ExpectationsWereMet())
				})
			}
		}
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
				connector := &MariaDBConnector{db: db, connected: true}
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
					connector := &MariaDBConnector{db: db, connected: true}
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
		connector := &MariaDBConnector{db: db, connected: true}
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
				connector := &MariaDBConnector{db: db, connected: true}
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
		for _, connectorType := range []string{"mysql", "mariadb"} {
			t.Run(connectorType, func(t *testing.T) {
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
						connector := &MariaDBConnector{db: db, connected: true, connectorType: connectorType}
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
		}
	})
	for _, tc := range []struct {
		name      string
		context   string
		needTotal bool
		rowError  bool
	}{
		{name: "select references removed column", context: "failed to execute SQL builder query"},
		{name: "row iteration returns unknown column", context: "failed to iterate result rows", rowError: true},
		{name: "count failure leaves total absent after rows were read", needTotal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			connector := &MariaDBConnector{db: db, connected: true}
			resource := &interfaces.Resource{SourceIdentifier: "`shop`.`orders`", SchemaDefinition: []*interfaces.Property{{Name: "missing"}}}
			params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}, NeedTotal: tc.needTotal}
			driverErr := &mysql.MySQLError{Number: 1054, Message: "private source column details"}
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
			assert.ErrorContains(t, err, tc.context)
			if tc.rowError {
				assert.ErrorContains(t, err, "failed to scan query rows")
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
	for _, preserveBinary := range []bool{false, true} {
		name := "byte values become strings"
		if preserveBinary {
			name = "binary content remains bytes"
		}
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			connector := &MariaDBConnector{db: db, connected: true}
			payloadType := interfaces.DataType_String
			if preserveBinary {
				payloadType = interfaces.DataType_Binary
			}
			resource := &interfaces.Resource{SourceIdentifier: "`shop`.`orders`", SchemaDefinition: []*interfaces.Property{
				{Name: "payload", Type: payloadType}, {Name: "name", Type: interfaces.DataType_String},
			}}
			params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}}
			payloadNativeType := "VARCHAR"
			var payload any = "data"
			if preserveBinary {
				mode := interfaces.BinaryModeContent
				params.BinaryMode = &mode
				payload = []byte("data")
				payloadNativeType = "BLOB"
			}
			mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
				sqlmock.NewColumn("payload").OfType(payloadNativeType, []byte{}), sqlmock.NewColumn("name").OfType("VARCHAR", ""),
			).AddRow([]byte("data"), []byte("text")).AddRow(nil, nil))
			result, err := connector.ExecuteQuery(context.Background(), resource, params)
			require.NoError(t, err)
			assert.Equal(t, []interfaces.ColumnInfo{{Name: "payload", Type: payloadType, NativeType: payloadNativeType}, {Name: "name", Type: interfaces.DataType_String, NativeType: "VARCHAR"}}, result.Columns)
			assert.Equal(t, []map[string]any{{"payload": payload, "name": "text"}, {"payload": nil, "name": nil}}, result.Entries)
			assert.Nil(t, result.TotalCount)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	for _, emptyPage := range []bool{false, true} {
		name := "aggregate total counts all groups"
		if emptyPage {
			name = "aggregate total is available beyond last page"
		}
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			db.SetMaxOpenConns(1)
			connector := &MariaDBConnector{db: db, connected: true}
			resource := &interfaces.Resource{SourceIdentifier: "`shop`.`orders`", SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}}}
			params := &interfaces.ResourceDataQueryParams{
				GroupBy:     []*interfaces.GroupByItem{{Property: "id"}},
				Aggregation: &interfaces.Aggregation{Property: "*", Aggr: "count", Alias: "total"},
				Having:      &interfaces.HavingClause{Field: "__value", Operation: ">", Value: 2},
				Paging:      interfaces.PagingRequest{Offset: 10, Limit: 1}, NeedTotal: true,
			}
			statement := "SELECT `id` AS `id`, COUNT(*) AS `total` FROM `shop`.`orders` GROUP BY `id` HAVING (`total` > ?)"
			rows := sqlmock.NewRows([]string{"id", "total"})
			if !emptyPage {
				rows.AddRow(3, 4)
			}
			mock.ExpectQuery(statement + " ORDER BY `id` ASC LIMIT 1 OFFSET 10").WithArgs(2).WillReturnRows(rows).RowsWillBeClosed()
			mock.ExpectQuery("SELECT COUNT(*) FROM (" + statement + ") AS `_resource_total`").WithArgs(2).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(8))
			result, err := connector.ExecuteQuery(context.Background(), resource, params)
			require.NoError(t, err)
			assert.Equal(t, new(int64(8)), result.TotalCount)
			if emptyPage {
				assert.Empty(t, result.Entries)
			} else {
				assert.Len(t, result.Entries, 1)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

}

func TestMariaDBConnectorBuildHavingCondition(t *testing.T) {
	t.Run("invalid temporal value is a request error", func(t *testing.T) {
		field := &interfaces.Property{Name: "created", Type: interfaces.DataType_Datetime}
		_, err := sqlHavingCondition(&interfaces.HavingClause{Field: "__value", Operation: ">", Value: "2026-02-30"}, &sb.Function{Name: "MIN", Args: []sb.SqlNode{&sb.Column{Name: "created"}}}, field)
		var conditionErr *interfaces.ConditionBuildError
		require.ErrorAs(t, err, &conditionErr)
		_, request := interfaces.RequestSideQueryError(err)
		assert.True(t, request)
	})

	field := &interfaces.Property{Type: interfaces.DataType_Integer}
	for _, tc := range []struct {
		name, operation, sql string
		value                any
		args                 []any
	}{
		{"equal", "==", "(`total` = ?)", 10, []any{10}},
		{"quoted string stays bound", "!=", "(`total` <> ?)", "a' OR 1=1 --", []any{"a' OR 1=1 --"}},
		{"greater equal", ">=", "(`total` >= ?)", 3, []any{3}},
		{"string list", "in", "(`total` IN (?, ?))", []string{"a'", "b"}, []any{"a'", "b"}},
		{"not in", "not_in", "(`total` NOT IN (?, ?))", []any{1, 2}, []any{1, 2}},
		{"range", "range", "((`total` >= ?) AND (`total` <= ?))", []any{1, 3}, []any{1, 3}},
		{"out range", "out_range", "((`total` < ?) OR (`total` > ?))", []any{1, 3}, []any{1, 3}},
		{"empty in", "in", "(1=0)", []any{}, nil},
		{"empty not in", "not_in", "(1=1)", []any{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expression, err := sqlHavingCondition(&interfaces.HavingClause{Field: "__value", Operation: tc.operation, Value: tc.value}, &sb.Column{Name: "total"}, field)
			require.NoError(t, err)
			sql, args, err := render(expression)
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
		_, err := sqlHavingCondition(having, &sb.Column{Name: "total"}, field)
		require.Error(t, err)
	}
	t.Run("date bounds retain date parameter conversion", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "UTC") {
			return
		}
		timestamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		field := &interfaces.Property{Type: interfaces.DataType_Datetime}
		expression, err := sqlHavingCondition(&interfaces.HavingClause{Field: "__value", Operation: "range", Value: []any{timestamp, timestamp}}, &sb.Function{Name: "MIN", Args: []sb.SqlNode{&sb.Column{Name: "created"}}}, field)
		require.NoError(t, err)
		sql, args, err := render(expression)
		require.NoError(t, err)
		assert.Equal(t, "((MIN(`created`) >= CAST(? AS DATETIME(6))) AND (MIN(`created`) <= CAST(? AS DATETIME(6))))", sql)
		assert.Equal(t, []any{timestamp.Local(), timestamp.Local()}, args)
	})

	for _, upper := range []bool{false, true} {
		name := "invalid date lower bound"
		bounds := []any{false, int64(0)}
		context := "failed to convert range lower bound"
		if upper {
			name = "invalid date upper bound"
			bounds = []any{int64(0), false}
			context = "failed to convert range upper bound"
		}
		t.Run(name, func(t *testing.T) {
			expression, err := sqlHavingCondition(&interfaces.HavingClause{Field: "__value", Operation: "range", Value: bounds}, &sb.Function{Name: "MIN", Args: []sb.SqlNode{&sb.Column{Name: "created"}}}, &interfaces.Property{Type: interfaces.DataType_Datetime})
			require.Error(t, err)
			assert.Nil(t, expression)
			assert.ErrorContains(t, err, context)
		})
	}

}

func TestSqlCalendarGroup(t *testing.T) {
	for _, format := range []struct{ unit, format string }{
		{interfaces.CALENDAR_UNIT_MINUTE, "%Y-%m-%d %H:%i"}, {interfaces.CALENDAR_UNIT_HOUR, "%Y-%m-%d %H"},
		{interfaces.CALENDAR_UNIT_DAY, "%Y-%m-%d"},
		{interfaces.CALENDAR_UNIT_MONTH, "%Y-%m"}, {interfaces.CALENDAR_UNIT_YEAR, "%Y"},
	} {
		node, err := sqlCalendarGroup(&sb.Column{Name: "created_at"}, format.unit)
		require.NoError(t, err)
		sql, args, err := render(node)
		require.NoError(t, err)
		assert.Equal(t, "DATE_FORMAT(`created_at`, '"+format.format+"')", sql)
		assert.Equal(t, []any(nil), args)
	}
	node, err := sqlCalendarGroup(&sb.Column{Name: "created_at"}, interfaces.CALENDAR_UNIT_QUARTER)
	require.NoError(t, err)
	sql, args, err := render(node)
	require.NoError(t, err)
	assert.Equal(t, "CONCAT(YEAR(`created_at`), '-Q', QUARTER(`created_at`))", sql)
	assert.Equal(t, []any(nil), args)
	node, err = sqlCalendarGroup(&sb.Column{Name: "created_at"}, interfaces.CALENDAR_UNIT_WEEK)
	require.NoError(t, err)
	sql, args, err = render(node)
	require.NoError(t, err)
	assert.Equal(t, "DATE_FORMAT(SUBDATE(`created_at`, WEEKDAY(`created_at`)), '%Y-%m-%d')", sql)
	assert.Empty(t, args)
	_, err = sqlCalendarGroup(&sb.Column{Name: "created_at"}, "unknown")
	require.Error(t, err)
}

func TestBuildSelectBuilderCalendarGroups(t *testing.T) {
	connector := &MariaDBConnector{}
	resource := &interfaces.Resource{SourceIdentifier: "`events`", SchemaDefinition: []*interfaces.Property{
		{Name: "delivery", OriginalName: "DeliveryDate", Type: interfaces.DataType_Date},
		{Name: "created", OriginalName: "CreatedAt", Type: interfaces.DataType_Datetime},
		{Name: "updated", OriginalName: "UpdatedAt", Type: interfaces.DataType_Timestamp},
	}}
	for _, tc := range []struct{ unit, date, datetime string }{
		{interfaces.CALENDAR_UNIT_DAY, "DATE_FORMAT(`DeliveryDate`, '%Y-%m-%d')", "DATE_FORMAT(`CreatedAt`, '%Y-%m-%d')"},
		{interfaces.CALENDAR_UNIT_WEEK, "DATE_FORMAT(SUBDATE(`DeliveryDate`, WEEKDAY(`DeliveryDate`)), '%Y-%m-%d')", "DATE_FORMAT(SUBDATE(`CreatedAt`, WEEKDAY(`CreatedAt`)), '%Y-%m-%d')"},
		{interfaces.CALENDAR_UNIT_MONTH, "DATE_FORMAT(`DeliveryDate`, '%Y-%m')", "DATE_FORMAT(`CreatedAt`, '%Y-%m')"},
		{interfaces.CALENDAR_UNIT_QUARTER, "CONCAT(YEAR(`DeliveryDate`), '-Q', QUARTER(`DeliveryDate`))", "CONCAT(YEAR(`CreatedAt`), '-Q', QUARTER(`CreatedAt`))"},
		{interfaces.CALENDAR_UNIT_YEAR, "DATE_FORMAT(`DeliveryDate`, '%Y')", "DATE_FORMAT(`CreatedAt`, '%Y')"},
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
			timestamp := strings.ReplaceAll(tc.datetime, "`CreatedAt`", "`UpdatedAt`")
			assert.Contains(t, text, "SELECT "+tc.date+" AS `delivery`, "+tc.datetime+" AS `created`, "+timestamp+" AS `updated`")
			assert.Contains(t, text, " GROUP BY "+tc.date+", "+tc.datetime+", "+timestamp)
			assert.Contains(t, text, " ORDER BY "+tc.date+" ASC, "+tc.datetime+" ASC, "+timestamp+" ASC")
			assert.Empty(t, args)
		})
	}
}

func TestBuildSelectBuilderQuotesIdentifiers(t *testing.T) {
	connector := &MariaDBConnector{}
	// The source column key is a reserved word and must be quoted in SELECT.
	resource := &interfaces.Resource{
		SourceIdentifier: "`yanfeng_kb`.`fact`",
		SchemaDefinition: []*interfaces.Property{
			{Name: "id", OriginalName: "id", Type: interfaces.DataType_String},
			{Name: "key", OriginalName: "key", Type: interfaces.DataType_String},
			{Name: "created", OriginalName: "created_at", Type: interfaces.DataType_Datetime},
		},
	}

	t.Run("detail query quotes every column and the table", func(t *testing.T) {
		builder, err := connector.buildSelectBuilder(resource,
			&interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}})
		require.NoError(t, err)

		sql, _, err := ToSql(builder)
		require.NoError(t, err)
		assert.Equal(t,
			"SELECT `id` AS `id`, `key` AS `key`, `created_at` AS `created` FROM `yanfeng_kb`.`fact` LIMIT 10",
			sql)
	})

	t.Run("output_fields resolve to quoted original names", func(t *testing.T) {
		builder, err := connector.buildSelectBuilder(resource,
			&interfaces.ResourceDataQueryParams{
				OutputFields: []string{"key", "created"},
				Paging:       interfaces.PagingRequest{Limit: 5},
			})
		require.NoError(t, err)

		sql, _, err := ToSql(builder)
		require.NoError(t, err)
		assert.Equal(t, "SELECT `key` AS `key`, `created_at` AS `created` FROM `yanfeng_kb`.`fact` LIMIT 5", sql)
	})

	t.Run("sort quotes the column and maps to its original name", func(t *testing.T) {
		builder, err := connector.buildSelectBuilder(resource, &interfaces.ResourceDataQueryParams{
			OutputFields: []string{"id"},
			Sort:         []*interfaces.SortField{{Field: "created", Direction: interfaces.DESC_DIRECTION}},
			Paging:       interfaces.PagingRequest{Limit: 5},
		})
		require.NoError(t, err)

		sql, _, err := ToSql(builder)
		require.NoError(t, err)
		assert.Equal(t,
			"SELECT `id` AS `id` FROM `yanfeng_kb`.`fact` ORDER BY `created_at` DESC LIMIT 5",
			sql)
	})

	// Generated vector fields have no OriginalName; use Name instead of
	// producing an empty quoted identifier.
	t.Run("a property without original_name falls back to the property name", func(t *testing.T) {
		schemaless := &interfaces.Resource{
			SourceIdentifier: "`yanfeng_kb`.`fact`",
			SchemaDefinition: []*interfaces.Property{
				{Name: "id", OriginalName: "id", Type: interfaces.DataType_String},
				{Name: "content_vector", Type: interfaces.DataType_Vector},
			},
		}

		builder, err := connector.buildSelectBuilder(schemaless, &interfaces.ResourceDataQueryParams{
			OutputFields: []string{"content_vector"},
			Sort:         []*interfaces.SortField{{Field: "content_vector", Direction: interfaces.DESC_DIRECTION}},
			Paging:       interfaces.PagingRequest{Limit: 5},
		})
		require.NoError(t, err)

		sql, _, err := ToSql(builder)
		require.NoError(t, err)
		assert.Equal(t,
			"SELECT `content_vector` AS `content_vector` FROM `yanfeng_kb`.`fact` ORDER BY `content_vector` DESC LIMIT 5",
			sql)
	})

	// Default projection must use the same name fallback as explicit projection.
	t.Run("select all falls back for a property without original_name", func(t *testing.T) {
		schemaless := &interfaces.Resource{
			SourceIdentifier: "`yanfeng_kb`.`fact`",
			SchemaDefinition: []*interfaces.Property{
				{Name: "id", OriginalName: "id", Type: interfaces.DataType_String},
				{Name: "content_vector", Type: interfaces.DataType_Vector},
			},
		}

		builder, err := connector.buildSelectBuilder(schemaless,
			&interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}})
		require.NoError(t, err)

		sql, _, err := ToSql(builder)
		require.NoError(t, err)
		assert.Equal(t,
			"SELECT `id` AS `id`, `content_vector` AS `content_vector` FROM `yanfeng_kb`.`fact` LIMIT 10",
			sql)
	})

	t.Run("aggregation quotes the aggregated column, group by and alias", func(t *testing.T) {
		builder, err := connector.buildSelectBuilder(resource, &interfaces.ResourceDataQueryParams{
			GroupBy:     []*interfaces.GroupByItem{{Property: "key"}},
			Aggregation: &interfaces.Aggregation{Property: "id", Aggr: "count", Alias: "cnt"},
			Paging:      interfaces.PagingRequest{Limit: 20},
		})
		require.NoError(t, err)

		sql, _, err := ToSql(builder)
		require.NoError(t, err)
		assert.Equal(t,
			"SELECT `key` AS `key`, COUNT(`id`) AS `cnt` FROM `yanfeng_kb`.`fact` GROUP BY `key` ORDER BY `key` ASC LIMIT 20",
			sql)
	})

	// Sorting must prefer an aggregate alias over a same-named source property.
	t.Run("sorting by an aggregate alias that shadows a property uses the alias", func(t *testing.T) {
		builder, err := connector.buildSelectBuilder(resource, &interfaces.ResourceDataQueryParams{
			GroupBy:     []*interfaces.GroupByItem{{Property: "key"}},
			Aggregation: &interfaces.Aggregation{Property: "id", Aggr: "count", Alias: "created"},
			Sort:        []*interfaces.SortField{{Field: "created", Direction: interfaces.DESC_DIRECTION}},
			Paging:      interfaces.PagingRequest{Limit: 20},
		})
		require.NoError(t, err)

		sql, _, err := ToSql(builder)
		require.NoError(t, err)
		assert.Equal(t,
			"SELECT `key` AS `key`, COUNT(`id`) AS `created` FROM `yanfeng_kb`.`fact` GROUP BY `key` "+
				"ORDER BY `created` DESC, `key` ASC LIMIT 20",
			sql)
	})

	t.Run("aggregate output_fields do not alter the grouped and aggregate projection", func(t *testing.T) {
		builder, err := connector.buildSelectBuilder(resource, &interfaces.ResourceDataQueryParams{
			GroupBy:      []*interfaces.GroupByItem{{Property: "key"}},
			Aggregation:  &interfaces.Aggregation{Property: "id", Aggr: "count", Alias: "cnt"},
			OutputFields: []string{"key", "cnt", "created"},
			Paging:       interfaces.PagingRequest{Limit: 20},
		})
		require.NoError(t, err)

		sql, _, err := ToSql(builder)
		require.NoError(t, err)
		assert.Equal(t,
			"SELECT `key` AS `key`, COUNT(`id`) AS `cnt` FROM `yanfeng_kb`.`fact` GROUP BY `key` ORDER BY `key` ASC LIMIT 20",
			sql)
	})

	t.Run("count star having output_fields do not alter the aggregate projection", func(t *testing.T) {
		builder, err := connector.buildSelectBuilder(resource, &interfaces.ResourceDataQueryParams{
			Having:       &interfaces.HavingClause{Field: "count(*)", Operation: ">=", Value: 3},
			OutputFields: []string{"created"},
			Paging:       interfaces.PagingRequest{Limit: 20},
		})
		require.NoError(t, err)

		sql, args, err := ToSql(builder)
		require.NoError(t, err)
		assert.Equal(t,
			"SELECT COUNT(*) AS `__value` FROM `yanfeng_kb`.`fact` HAVING (COUNT(*) >= ?) LIMIT 20",
			sql)
		assert.Equal(t, []any{3}, args)
	})

	t.Run("count star and custom alias bind WHERE before HAVING", func(t *testing.T) {
		builder, err := connector.buildSelectBuilder(resource, &interfaces.ResourceDataQueryParams{
			Aggregation:      &interfaces.Aggregation{Property: "*", Aggr: "count", Alias: "total"},
			Having:           &interfaces.HavingClause{Field: "__value", Operation: "range", Value: []any{2, 4}},
			Paging:           interfaces.PagingRequest{Limit: 20},
			ActualFilterCond: &filter_condition.GtCond{Lfield: &interfaces.Property{Name: "id"}, Value: 1}})
		require.NoError(t, err)
		sql, args, err := ToSql(builder)
		require.NoError(t, err)
		assert.Equal(t, "SELECT COUNT(*) AS `total` FROM `yanfeng_kb`.`fact` WHERE (`id` > ?) HAVING ((`total` >= ?) AND (`total` <= ?)) LIMIT 20", sql)
		assert.Equal(t, []any{1, 2, 4}, args)
	})

	t.Run("calendar interval keeps the date_format expression over a quoted column", func(t *testing.T) {
		builder, err := connector.buildSelectBuilder(resource, &interfaces.ResourceDataQueryParams{
			GroupBy: []*interfaces.GroupByItem{{Property: "created", CalendarInterval: interfaces.CALENDAR_UNIT_DAY}},
			Paging:  interfaces.PagingRequest{Limit: 20},
		})
		require.NoError(t, err)

		sql, _, err := ToSql(builder)
		require.NoError(t, err)
		assert.Equal(t,
			"SELECT DATE_FORMAT(`created_at`, '%Y-%m-%d') AS `created` FROM `yanfeng_kb`.`fact` "+
				"GROUP BY DATE_FORMAT(`created_at`, '%Y-%m-%d') ORDER BY DATE_FORMAT(`created_at`, '%Y-%m-%d') ASC LIMIT 20",
			sql)
	})
}

func TestDecodeColumnValue(t *testing.T) {
	t.Run("JSON text is opaque", func(t *testing.T) {
		field := &interfaces.Property{Type: interfaces.DataType_Json}
		for _, text := range []string{`{"n":9007199254740993}`, `[1,true]`, `"scalar"`, "", "true", "null", `{"incomplete":`, "引号\"反斜杠\\\n"} {
			for _, raw := range []any{text, []byte(text)} {
				value, err := decodeColumnValue(raw, field, false)
				require.NoError(t, err)
				assert.Equal(t, text, value)
			}
		}
	})

	t.Run("preserves bytes when requested", func(t *testing.T) {
		raw := []byte("hello")
		value, err := decodeColumnValue(raw, nil, true)
		require.NoError(t, err)
		assert.Equal(t, raw, value)
	})

	t.Run("uses source type even for vector bytes that form valid UTF-8", func(t *testing.T) {
		field := &interfaces.Property{Type: interfaces.DataType_Vector, OriginalType: "VECTOR(1)"}
		for _, input := range []any{"ABCD", []byte("ABCD")} {
			value, err := decodeColumnValue(input, field, false)
			require.NoError(t, err)
			assert.Equal(t, []float32{781.03521728515625}, value)
		}
	})

	t.Run("preserves TINYINT(1) and SQL NULL", func(t *testing.T) {
		field := &interfaces.Property{Type: interfaces.DataType_Integer, OriginalType: "TINYINT(1)"}
		for _, raw := range []any{int64(0), int64(1), int64(2), nil} {
			value, err := decodeColumnValue(raw, field, false)
			require.NoError(t, err)
			assert.Equal(t, raw, value)
		}
	})
}

func TestDecodeVectorValue(t *testing.T) {
	for _, test := range []struct {
		name  string
		value any
	}{
		{name: "partial element", value: []byte{0, 0, 0}},
		{name: "dimension mismatch", value: make([]byte, 8)},
		{name: "non-finite element", value: []byte{0, 0, 0x80, 0x7f}},
		{name: "unexpected driver type", value: int64(1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			value, err := decodeVectorValue(test.value, 1)
			require.Error(t, err)
			assert.Nil(t, value)
		})
	}
}

func TestMariaDBConnectorClassifyQueryError(t *testing.T) {
	connector := &MariaDBConnector{}
	t.Run("invalid timestamp", func(t *testing.T) {
		cause := &mysql.MySQLError{Number: 1299, Message: "private source SQL and values"}
		err := connector.ClassifyQueryError(fmt.Errorf("query failed: %w", cause))
		var failure *interfaces.TemporalFormatError
		require.ErrorAs(t, err, &failure)
		assert.ErrorIs(t, err, cause)
		assert.NotContains(t, failure.Error(), "private")
	})
	t.Run("generic truncation keeps its original classification", func(t *testing.T) {
		cause := &mysql.MySQLError{Number: 1292, SQLState: [5]byte{'2', '2', '0', '0', '7'}, Message: "Truncated incorrect DOUBLE value"}
		err := connector.ClassifyQueryError(cause)
		var failure *interfaces.TemporalFormatError
		assert.NotErrorAs(t, err, &failure)
		assert.ErrorIs(t, err, cause)
	})
	for _, code := range []uint16{1052, 1054, 1055, 1056, 1060, 1064, 1111, 1140, 1210, 1221, 1222, 1241, 1271, 1473, 1582, 1583, 1584, 3028, 3029, 3065} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			cause := &mysql.MySQLError{Number: code, Message: "private source SQL and values"}
			err := connector.ClassifyQueryError(fmt.Errorf("query failed: %w", cause))
			var failure *interfaces.SourceQueryInvalidParameterError
			require.ErrorAs(t, err, &failure)
			assert.ErrorIs(t, err, cause)
			detail, ok := interfaces.RequestSideQueryError(err)
			assert.True(t, ok)
			assert.NotContains(t, detail, "private")
			if code == 1054 {
				assert.Equal(t, interfaces.SourceQueryInvalidParameterUnknownColumn, failure.Reason)
			} else {
				assert.Equal(t, interfaces.SourceQueryInvalidParameterInvalidQuery, failure.Reason)
				assert.Equal(t, "invalid source query parameter", detail)
			}
		})
	}
	for _, cause := range []error{context.Canceled, driver.ErrBadConn, &mysql.MySQLError{Number: 1040, Message: "connection limit"}, &mysql.MySQLError{Number: 1146, Message: "missing physical table"}, &mysql.MySQLError{Number: 1205, Message: "lock timeout"}} {
		err := connector.ClassifyQueryError(cause)
		assert.ErrorIs(t, err, cause)
		_, ok := interfaces.RequestSideQueryError(err)
		assert.False(t, ok)
	}
}

func TestMariaDBConnectorExecuteSQLResourceQuery(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	defer func() {
		mock.ExpectClose()
		assert.NoError(t, db.Close())
		assert.NoError(t, mock.ExpectationsWereMet())
	}()
	connector := &MariaDBConnector{connectorType: "mysql", db: db, connected: true}
	resource := &interfaces.Resource{SourceIdentifier: "`orders`", SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}, {Name: "name", Type: interfaces.DataType_String}}}
	params := &interfaces.ResourceDataQueryParams{OutputFields: []string{"id", "name"}, Paging: interfaces.PagingRequest{Limit: 2, Offset: 1}, NeedTotal: true, Sort: []*interfaces.SortField{{Field: "id"}}, ActualFilterCond: &filter_condition.GtCond{Cfg: &interfaces.FilterCondCfg{ValueFrom: interfaces.ValueFrom_Const}, Lfield: resource.SchemaDefinition[0], Value: int64(3)}}
	mock.ExpectQuery("SELECT `id` AS `id`, `name` AS `name` FROM `orders` WHERE (`id` > ?) ORDER BY `id` ASC LIMIT 2 OFFSET 1").WithArgs(int64(3)).WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(5, []byte("five"))).RowsWillBeClosed()
	mock.ExpectQuery("SELECT COUNT(*) FROM (SELECT `id` AS `id`, `name` AS `name` FROM `orders` WHERE (`id` > ?)) AS `_resource_total`").WithArgs(int64(3)).WillReturnRows(sqlmock.NewRows([]string{"total"}).AddRow(8))
	result, err := connector.ExecuteQuery(context.Background(), resource, params)
	require.NoError(t, err)
	assert.Equal(t, new(int64(8)), result.TotalCount)
	assert.Equal(t, []map[string]any{{"id": int64(5), "name": "five"}}, result.Entries)
}

func TestMariaDBConnectorBuildTypedSelectBuilder(t *testing.T) {
	connector := &MariaDBConnector{}
	resource := &interfaces.Resource{SourceIdentifier: "`orders`", SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}, {Name: "created", Type: interfaces.DataType_Datetime}, {Name: "blob", Type: interfaces.DataType_Binary}}}
	t.Run("grouping having and metric sorting are typed", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{GroupBy: []*interfaces.GroupByItem{{Property: "id"}}, Aggregation: &interfaces.Aggregation{Property: "*", Aggr: "count", Alias: "n"}, Having: &interfaces.HavingClause{Field: "__value", Operation: ">", Value: 2}, Sort: []*interfaces.SortField{{Field: "n", Direction: interfaces.DESC_DIRECTION}}, Paging: interfaces.PagingRequest{Limit: 3}}
		query, err := connector.buildSelectBuilder(resource, params)
		require.NoError(t, err)
		text, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT `id` AS `id`, COUNT(*) AS `n` FROM `orders` GROUP BY `id` HAVING (`n` > ?) ORDER BY `n` DESC, `id` ASC LIMIT 3", text)
		assert.Equal(t, []any{2}, args)
	})
	t.Run("calendar projection and sorting use the same expression", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{GroupBy: []*interfaces.GroupByItem{{Property: "created", CalendarInterval: interfaces.CALENDAR_UNIT_MONTH}}, Sort: []*interfaces.SortField{{Field: "created"}}, Paging: interfaces.PagingRequest{Limit: 2, Offset: 4}, CursorEncoded: "keyset"}
		query, err := connector.buildSelectBuilder(resource, params)
		require.NoError(t, err)
		text, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT DATE_FORMAT(`created`, '%Y-%m') AS `created` FROM `orders` GROUP BY DATE_FORMAT(`created`, '%Y-%m') ORDER BY DATE_FORMAT(`created`, '%Y-%m') ASC LIMIT 2", text)
		assert.Equal(t, []any(nil), args)
	})
	t.Run("binary metadata does not fetch the value", func(t *testing.T) {
		mode := interfaces.BinaryModeMetadata
		query, err := connector.buildSelectBuilder(resource, &interfaces.ResourceDataQueryParams{OutputFields: []string{"blob"}, BinaryMode: &mode, Paging: interfaces.PagingRequest{Limit: 1}})
		require.NoError(t, err)
		text, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT OCTET_LENGTH(`blob`) AS `blob` FROM `orders` LIMIT 1", text)
		assert.Empty(t, args)
	})
}

func TestToSql(t *testing.T) {
	t.Run("union relations preserve quantifiers values and whole query paging", func(t *testing.T) {
		for _, all := range []bool{false, true} {
			t.Run(fmt.Sprintf("all=%t", all), func(t *testing.T) {
				amount := json.Number("12.30")
				payload := []byte{0, 255}
				left := sb.Select(&sb.Alias{Expr: &sb.Param{Value: amount}, Name: "amount"}, &sb.Alias{Expr: &sb.Param{Value: payload}, Name: "payload"}, &sb.Alias{Expr: &sb.Param{}, Name: "optional"}).From(&sb.Table{SourceIdentifier: "`current`"})
				right := sb.Select(&sb.Alias{Expr: &sb.Param{Value: amount}, Name: "other_amount"}, &sb.Alias{Expr: &sb.Param{Value: payload}, Name: "other_payload"}, &sb.Alias{Expr: &sb.Param{}, Name: "other_optional"}).From(&sb.Table{SourceIdentifier: "`archive`"})
				query := sb.UnionQuery(left, right, all).OrderBy(sb.Order{Expr: &sb.Column{Name: "amount"}, Descending: true}).Limit(3).Offset(1)
				before, err := json.Marshal(query)
				require.NoError(t, err)
				statement, args, err := ToSql(query)
				require.NoError(t, err)
				operator := " UNION "
				if all {
					operator = " UNION ALL "
				}
				assert.Equal(t, "SELECT * FROM (SELECT CAST(? AS DECIMAL(4,2)) AS `amount`, ? AS `payload`, ? AS `optional` FROM `current`"+operator+"SELECT CAST(? AS DECIMAL(4,2)) AS `other_amount`, ? AS `other_payload`, ? AS `other_optional` FROM `archive`) AS `_union_result` ORDER BY `amount` DESC LIMIT 3 OFFSET 1", statement)
				assert.Equal(t, []any{amount, payload, nil, amount, payload, nil}, args)
				after, err := json.Marshal(query)
				require.NoError(t, err)
				assert.JSONEq(t, string(before), string(after))
			})
		}
	})
	t.Run("union branch limits and nested mixed operators retain boundaries", func(t *testing.T) {
		left := sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`a`"}).OrderBy(sb.Order{Expr: &sb.Column{Name: "id"}}).Limit(2).Offset(1)
		right := sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`b`"}).Limit(0)
		inner := sb.UnionQuery(left, right, true)
		query := sb.UnionQuery(inner, sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`c`"}), false).Limit(4)
		statement, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT * FROM (SELECT * FROM (SELECT `id` FROM `a` ORDER BY `id` ASC LIMIT 2 OFFSET 1) AS `_union_left` UNION ALL SELECT * FROM (SELECT `id` FROM `b` LIMIT 0) AS `_union_right` UNION SELECT `id` FROM `c`) AS `_union_result` LIMIT 4", statement)
		assert.Empty(t, args)
		count := sb.Select(&sb.Function{Name: "COUNT", Args: []sb.SqlNode{&sb.Star{}}}).FromSelect(query, "total")
		statement, _, err = ToSql(count)
		require.NoError(t, err)
		assert.Contains(t, statement, "SELECT COUNT(*) FROM (SELECT * FROM (")
		assert.True(t, strings.HasSuffix(statement, "LIMIT 4) AS `total`"))
		assert.Equal(t, uint64(2), *left.LimitPart)
		assert.Equal(t, uint64(0), *right.LimitPart)
	})
	t.Run("flat union chains do not create deeply nested derived tables", func(t *testing.T) {
		query := sb.Select(&sb.Alias{Expr: &sb.Param{Value: 0}, Name: "id"}).From(&sb.Table{SourceIdentifier: "`a`"})
		wantArgs := []any{0}
		for i := 1; i < 100; i++ {
			query = sb.UnionQuery(query, sb.Select(&sb.Alias{Expr: &sb.Param{Value: i}, Name: "id"}).From(&sb.Table{SourceIdentifier: "`a`"}), true)
			wantArgs = append(wantArgs, i)
		}
		statement, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, 99, strings.Count(statement, " UNION ALL "))
		assert.Equal(t, 1, strings.Count(statement, " AS `_union_result`"))
		assert.True(t, strings.HasPrefix(statement, "SELECT * FROM (SELECT ? AS `id` FROM `a` UNION ALL SELECT ? AS `id` FROM `a`"))
		assert.Equal(t, wantArgs, args)
	})
	t.Run("right nested unions and filtered left results retain their boundaries", func(t *testing.T) {
		left := sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`a`"})
		right := sb.UnionQuery(sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`b`"}), sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`c`"}), true)
		statement, _, err := ToSql(sb.UnionQuery(left, right, false))
		require.NoError(t, err)
		assert.Equal(t, "SELECT * FROM (SELECT `id` FROM `a` UNION SELECT * FROM (SELECT `id` FROM `b` UNION ALL SELECT `id` FROM `c`) AS `_union_result`) AS `_union_result`", statement)
		filtered := sb.UnionQuery(left, right, true).Where(&sb.Gt{Left: &sb.Column{Name: "id"}, Right: &sb.Param{Value: 10}})
		statement, args, err := ToSql(sb.UnionQuery(filtered, left, false))
		require.NoError(t, err)
		assert.Contains(t, statement, ") AS `_union_result` WHERE (`id` > ?) UNION SELECT `id` FROM `a`")
		assert.Equal(t, []any{10}, args)
	})
	t.Run("invalid union relations never return partial SQL", func(t *testing.T) {
		valid := sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`a`"})
		for _, source := range []*sb.Union{nil, {Right: valid, Alias: "u"}, {Left: valid, Alias: "u"}, {Left: valid, Right: valid}, {Left: valid, Right: valid, Alias: "bad\x00alias"}, {Left: valid, Right: sb.Select(), Alias: "u"}} {
			statement, args, err := ToSql(sb.Select(&sb.Star{}).From(source))
			require.Error(t, err)
			assert.Empty(t, statement)
			assert.Nil(t, args)
		}
	})
	t.Run("standalone boolean grouping and ordering retain constant semantics", func(t *testing.T) {
		for _, value := range []string{"TRUE", "FALSE"} {
			query, err := compiler.ParseSQL("SELECT COUNT(*) AS n FROM {{r}} GROUP BY " + value + " ORDER BY " + value)
			require.NoError(t, err)
			query.FromPart.(*sb.Table).SourceIdentifier = "`t`"
			text, args, err := ToSql(query)
			require.NoError(t, err)
			assert.Equal(t, "SELECT COUNT(*) AS `n` FROM `t` GROUP BY CAST("+value+" AS SIGNED) ORDER BY CAST("+value+" AS SIGNED) ASC", text)
			assert.Empty(t, args)
		}
		query := sb.Select(&sb.Literal{Value: true}).GroupBy(&sb.Param{Value: false}).OrderBy(sb.Order{Expr: &sb.Param{Value: true}})
		text, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT TRUE GROUP BY ? ORDER BY ? ASC", text)
		assert.Equal(t, []any{false, true}, args)
	})
	t.Run("SQL constants preserve repeated grouping expressions", func(t *testing.T) {
		for _, expression := range []string{
			"a = '1'", "a * 2", "COALESCE(a, 'none')",
			"CASE WHEN a > 100 THEN 'late' ELSE 'early' END",
			"CASE WHEN a LIKE '%a!_%' ESCAPE '!' THEN 1 ELSE 0 END",
			"CASE WHEN a IN (50, 70) THEN 1 ELSE 0 END",
		} {
			t.Run(expression, func(t *testing.T) {
				query, err := compiler.ParseSQL("SELECT " + expression + " AS k, COUNT(*) AS n FROM {{r}} GROUP BY " + expression + " HAVING (" + expression + ") IS NOT NULL ORDER BY " + expression)
				require.NoError(t, err)
				query.FromPart.(*sb.Table).SourceIdentifier = "`t`"
				text, args, err := ToSql(query)
				require.NoError(t, err)
				assert.Empty(t, args)
				assert.NotContains(t, text, "?")
				assert.NotContains(t, text, "GROUP BY 1")
				assert.Equal(t, 1, strings.Count(text, "SELECT "))
			})
		}
		query, err := compiler.ParseSQL("SELECT COUNT(*) AS n FROM {{r}} GROUP BY a = '1' HAVING a = '1'")
		require.NoError(t, err)
		query.FromPart.(*sb.Table).SourceIdentifier = "`t`"
		text, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT COUNT(*) AS `n` FROM `t` GROUP BY (`a` = '1') HAVING (`a` = '1')", text)
		assert.Empty(t, args)
	})
	t.Run("parenthesized join group preserves predicates and binding order", func(t *testing.T) {
		query, err := compiler.ParseSQL("SELECT a.ID,b.ID AS matched FROM {{r}} a LEFT JOIN ({{r}} m JOIN {{r}} b ON m.ID=b.ID AND b.LABEL='inner') ON a.ID=m.ID AND a.LABEL='outer' WHERE b.ID IS NULL")
		require.NoError(t, err)
		group := query.JoinsPart[0].Source.(*sb.JoinedTable)
		for _, node := range []sb.SqlNode{query.FromPart, group.From, group.Joins[0].Source} {
			node.(*sb.Table).SourceIdentifier = "`T`"
		}
		text, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT `a`.`ID`, `b`.`ID` AS `matched` FROM `T` AS `a` LEFT JOIN (`T` AS `m` INNER JOIN `T` AS `b` ON ((`m`.`ID` = `b`.`ID`) AND (`b`.`LABEL` = 'inner'))) ON ((`a`.`ID` = `m`.`ID`) AND (`a`.`LABEL` = 'outer')) WHERE (`b`.`ID` IS NULL)", text)
		assert.Equal(t, []any(nil), args)
	})

	t.Run("grouping ordinal is emitted literally", func(t *testing.T) {
		query := sb.Select(&sb.Star{}).From(&sb.Table{SourceIdentifier: "`orders`"}).GroupBy(&sb.Literal{Value: json.Number("1")}, &sb.Literal{Value: json.Number("2")})
		text, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT * FROM `orders` GROUP BY 1, 2", text)
		assert.Empty(t, args)
	})
	t.Run("clauses compose in SQL parameter order", func(t *testing.T) {
		query := sb.Select(&sb.Alias{Expr: &sb.Param{Value: "projection"}, Name: "label"}, &sb.Column{Qualifier: "a", Name: "id"}).
			From(&sb.Table{SourceIdentifier: "`sales.eu`.`order.items`", Alias: "a"}).
			LeftJoin(&sb.Table{SourceIdentifier: "`customers`", Alias: "b"}, &sb.Eq{Left: &sb.Column{Qualifier: "b", Name: "id"}, Right: &sb.Param{Value: "join"}}).
			Where(&sb.Gt{Left: &sb.Column{Qualifier: "a", Name: "id"}, Right: &sb.Param{Value: "where"}}).
			GroupBy(&sb.Column{Qualifier: "a", Name: "id"}).
			Having(&sb.Gt{Left: &sb.Function{Name: "COUNT", Args: []sb.SqlNode{&sb.Star{}}}, Right: &sb.Param{Value: "having"}}).
			OrderBy(sb.Order{Expr: &sb.Param{Value: "order"}, Descending: true}).Limit(10).Offset(2)
		before, err := json.Marshal(query)
		require.NoError(t, err)
		text, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT ? AS `label`, `a`.`id` FROM `sales.eu`.`order.items` AS `a` LEFT JOIN `customers` AS `b` ON (`b`.`id` = ?) WHERE (`a`.`id` > ?) GROUP BY `a`.`id` HAVING (COUNT(*) > ?) ORDER BY ? DESC LIMIT 10 OFFSET 2", text)
		assert.Equal(t, []any{"projection", "join", "where", "having", "order"}, args)
		after, err := json.Marshal(query)
		require.NoError(t, err)
		assert.JSONEq(t, string(before), string(after))
	})
	t.Run("structured expressions compose without SQL fragments", func(t *testing.T) {
		amount := &sb.Cast{Expr: &sb.Case{Operand: &sb.Column{Name: "kind"}, WhenParts: []sb.When{{Condition: &sb.Param{Value: 1}, Result: &sb.Arithmetic{Left: &sb.Param{Value: "1.20"}, Op: sb.Add, Right: &sb.Param{Value: "0.30"}}}}, Else: &sb.Param{Value: nil}}, Type: sb.CastDecimal, Parameters: []uint64{12, 2}}
		query := sb.Select(&sb.Alias{Expr: amount, Name: "amount"}).From(&sb.Table{SourceIdentifier: "`orders`"}).
			Where(&sb.In{Expr: &sb.Column{Name: "id"}, Values: []sb.SqlNode{&sb.Param{Value: 1}, &sb.Param{Value: 2}}},
				&sb.Between{Expr: &sb.Column{Name: "cost"}, Lower: &sb.Param{Value: 3}, Upper: &sb.Param{Value: 4}},
				&sb.Like{Expr: &sb.Column{Name: "name"}, Pattern: &sb.Param{Value: "p%"}, Escape: new("!")},
				&sb.Contains{Expr: &sb.Column{Name: "note"}, Value: &sb.Param{Value: "_50%"}})
		text, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT CAST(CASE `kind` WHEN ? THEN (? + ?) ELSE ? END AS DECIMAL(12,2)) AS `amount` FROM `orders` WHERE (`id` IN (?, ?)) AND (`cost` BETWEEN ? AND ?) AND (`name` LIKE ? ESCAPE '!') AND (`note` LIKE CONCAT('%', REPLACE(REPLACE(REPLACE(?, '!', '!!'), '%', '!%'), '_', '!_'), '%') ESCAPE '!')", text)
		assert.Equal(t, []any{1, "1.20", "0.30", nil, 1, 2, 3, 4, "p%", "_50%"}, args)
	})
	t.Run("chain methods modify the same builder", func(t *testing.T) {
		query := sb.Select(&sb.Column{Name: "id"})
		query.From(&sb.Table{SourceIdentifier: "`orders`"})
		query.Columns(&sb.Alias{Expr: &sb.Param{Value: "label"}, Name: "label"})
		query.Where(&sb.Gt{Left: &sb.Column{Name: "id"}, Right: &sb.Param{Value: 1}})
		query.Where(&sb.Lt{Left: &sb.Column{Name: "id"}, Right: &sb.Param{Value: 10}})
		query.GroupBy(&sb.Column{Name: "id"})
		query.Having(&sb.Param{Value: true})
		query.OrderBy(sb.Order{Expr: &sb.Column{Name: "id"}})
		query.Distinct()
		query.Limit(2)
		query.Offset(1)
		text, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT DISTINCT `id`, ? AS `label` FROM `orders` WHERE (`id` > ?) AND (`id` < ?) GROUP BY `id` HAVING ? ORDER BY `id` ASC LIMIT 2 OFFSET 1", text)
		assert.Equal(t, []any{"label", 1, 10, true}, args)
		assert.Same(t, query, query.Having(nil).OrderBy())
		again, againArgs, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, text, again)
		assert.Equal(t, args, againArgs)
	})
	t.Run("method order follows SELECT clause semantics", func(t *testing.T) {
		condition := &sb.Eq{Left: &sb.Column{Name: "id"}, Right: &sb.Param{Value: 7}}
		first := sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`orders`"})
		first.Where(condition).Limit(2).Offset(1)
		second := sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`orders`"})
		second.Offset(1).Limit(2).Where(condition)
		left, leftArgs, err := ToSql(first)
		require.NoError(t, err)
		right, rightArgs, err := ToSql(second)
		require.NoError(t, err)
		assert.Equal(t, left, right)
		assert.Equal(t, leftArgs, rightArgs)
	})
	t.Run("subquery retains limit and lexical parameters", func(t *testing.T) {
		inner := sb.Select(&sb.Alias{Expr: &sb.Param{Value: "inner projection"}, Name: "id"}).From(&sb.Table{SourceIdentifier: "`orders`"}).
			Where(&sb.Eq{Left: &sb.Column{Name: "id"}, Right: &sb.Param{Value: "inner filter"}}).OrderBy(sb.Order{Expr: &sb.Column{Name: "id"}}).Limit(2)
		outer := sb.Select(&sb.Param{Value: "outer projection"}).FromSelect(inner, "q").Where(&sb.Eq{Left: &sb.Column{Qualifier: "q", Name: "id"}, Right: &sb.Param{Value: "outer filter"}})
		text, args, err := ToSql(outer)
		require.NoError(t, err)
		assert.Equal(t, "SELECT ? FROM (SELECT ? AS `id` FROM `orders` WHERE (`id` = ?) ORDER BY `id` ASC LIMIT 2) AS `q` WHERE (`q`.`id` = ?)", text)
		assert.Equal(t, []any{"outer projection", "inner projection", "inner filter", "outer filter"}, args)
	})
	t.Run("zero limit offset only and empty conditions", func(t *testing.T) {
		query := sb.Select(&sb.Param{Value: 1})
		query.Where(nil).Having(nil).Distinct().Limit(0)
		text, args, err := ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT DISTINCT ? LIMIT 0", text)
		assert.Equal(t, []any{1}, args)
		query.RemoveLimit().Offset(4)
		text, _, err = ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT DISTINCT ? LIMIT 18446744073709551615 OFFSET 4", text)
		query.Limit(0).RemoveLimit().RemoveOffset()
		text, _, err = ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, "SELECT DISTINCT ?", text)
	})
	t.Run("malformed inputs produce no partial SQL", func(t *testing.T) {
		var missing *sb.Column
		var missingTable *sb.Table
		var missingCondition *sb.Eq
		var missingParam *sb.Param
		var missingAnd *sb.And
		for _, query := range []*sb.SelectBuilder{
			nil, {}, sb.Select(nil), sb.Select(missing), sb.Select(&sb.Star{}).From(&sb.Table{ResourceID: "unresolved"}),
			sb.Select(unknownNode{}),
			sb.Select(&sb.Star{}).From(missingTable),
			sb.Select(&sb.Param{Value: 1}).Where(missingCondition),
			sb.Select(missingParam),
			sb.Select(&sb.Param{Value: 1}).Having(missingAnd),
			sb.Select(&sb.Param{Value: 1}).OrderBy(sb.Order{Expr: missing}),
			sb.Select(&sb.Star{}).LeftJoin(&sb.Table{SourceIdentifier: "`b`"}, &sb.Param{Value: true}),
			sb.Select(&sb.Star{}).From(&sb.Table{SourceIdentifier: "`a`"}).Join(&sb.Table{SourceIdentifier: "`b`"}, nil),
			{ColumnsPart: []sb.SqlNode{&sb.Column{Name: "id"}}, WherePart: []sb.SqlNode{nil}},
		} {
			text, args, err := ToSql(query)
			require.Error(t, err)
			assert.Empty(t, text)
			assert.Nil(t, args)
		}
		text, args, err := render(sb.Select(&sb.Param{Value: 1}).Where(&sb.Column{}))
		require.Error(t, err)
		assert.Empty(t, text)
		assert.Nil(t, args)
	})
	t.Run("join convenience methods retain their connection kinds", func(t *testing.T) {
		text, args, err := render(sb.Select(&sb.Star{}).From(&sb.Table{SourceIdentifier: "`a`"}).
			Join(&sb.Table{SourceIdentifier: "`b`"}, &sb.Param{Value: 1}).
			RightJoin(&sb.Table{SourceIdentifier: "`c`"}, &sb.Param{Value: 2}))
		require.NoError(t, err)
		assert.Equal(t, "SELECT * FROM `a` INNER JOIN `b` ON ? RIGHT JOIN `c` ON ?", text)
		assert.Equal(t, []any{1, 2}, args)
	})
}

func TestTableToSql(t *testing.T) {
	text, args, err := render((&sb.Table{SourceIdentifier: "`a.b`.`x``y`", Alias: "q`r"}))
	require.NoError(t, err)
	assert.Equal(t, "`a.b`.`x``y` AS `q``r`", text)
	assert.Empty(t, args)
	text, args, err = render(&sb.Table{SourceIdentifier: "orders"})
	require.NoError(t, err)
	assert.Equal(t, "orders", text)
	assert.Empty(t, args)

}

func TestSubqueryToSql(t *testing.T) {
	inner := sb.Select(&sb.Param{Value: 7})
	outer := sb.Select(&sb.Star{}).FromSelect(inner, "q")
	assert.Same(t, inner, outer.FromPart.(*sb.Subquery).Query)
	inner.Where(&sb.Param{Value: true})
	text, args, err := ToSql(outer)
	require.NoError(t, err)
	assert.Equal(t, "SELECT * FROM (SELECT ? WHERE ?) AS `q`", text)
	assert.Equal(t, []any{7, true}, args)
	for _, subquery := range []*sb.Subquery{{}, {Query: &sb.SelectBuilder{}}} {
		text, args, err := render(subquery)
		require.Error(t, err)
		assert.Empty(t, text)
		assert.Nil(t, args)
	}
	invalid := sb.Select()
	text, args, err = render((&sb.Subquery{Query: invalid, Alias: "q"}))
	require.Error(t, err)
	assert.Empty(t, text)
	assert.Nil(t, args)
}

func TestJoinToSql(t *testing.T) {
	for _, tc := range []struct {
		kind    sb.JoinKind
		keyword string
	}{{sb.InnerJoin, "INNER JOIN"}, {sb.LeftJoin, "LEFT JOIN"}, {sb.RightJoin, "RIGHT JOIN"}, {sb.CrossJoin, "CROSS JOIN"}} {
		join := sb.Join{Kind: tc.kind, Source: &sb.Table{SourceIdentifier: "`b`"}}
		want := tc.keyword + " `b`"
		var expected []any
		if tc.kind != sb.CrossJoin {
			join.On = &sb.Param{Value: true}
			want += " ON ?"
			expected = []any{true}
		}
		text, args, err := render(&join)
		require.NoError(t, err)
		assert.Equal(t, want, text)
		assert.Equal(t, expected, args)
	}
	for _, join := range []sb.Join{{Kind: "invalid", Source: &sb.Table{SourceIdentifier: "`b`"}}, {Kind: sb.CrossJoin, Source: &sb.Table{SourceIdentifier: "`b`"}, On: &sb.Param{Value: true}}} {
		text, args, err := render(&join)
		require.Error(t, err)
		assert.Empty(t, text)
		assert.Nil(t, args)
	}
}

func TestJoinedTableToSql(t *testing.T) {
	source := &sb.JoinedTable{From: &sb.Table{SourceIdentifier: "`b`"}, Joins: []sb.Join{{Kind: sb.InnerJoin, Source: &sb.Table{SourceIdentifier: "`c`"}, On: &sb.Eq{Left: &sb.Column{Qualifier: "b", Name: "id"}, Right: &sb.Param{Value: 2}}}}}
	text, args, err := render(sb.Select(&sb.Star{}).From(&sb.Table{SourceIdentifier: "`a`"}).LeftJoin(source, &sb.Eq{Left: &sb.Column{Qualifier: "a", Name: "id"}, Right: &sb.Param{Value: 3}}))
	require.NoError(t, err)
	assert.Equal(t, "SELECT * FROM `a` LEFT JOIN (`b` INNER JOIN `c` ON (`b`.`id` = ?)) ON (`a`.`id` = ?)", text)
	assert.Equal(t, []any{2, 3}, args)
	text, args, err = render((&sb.JoinedTable{}))
	require.Error(t, err)
	assert.Empty(t, text)
	assert.Nil(t, args)
}

func TestOrderToSql(t *testing.T) {
	for _, tc := range []struct {
		name  string
		order sb.Order
		want  string
		args  []any
	}{
		{"default asc", sb.Order{Expr: &sb.Column{Name: "id"}}, "`id` ASC", nil},
		{"default desc", sb.Order{Expr: &sb.Column{Name: "id"}, Descending: true}, "`id` DESC", nil},
		{"boolean true", sb.Order{Expr: &sb.Literal{Value: true}}, "CAST(TRUE AS SIGNED) ASC", nil},
		{"boolean false with null ordering", sb.Order{Expr: &sb.Literal{Value: false}, Descending: true, Nulls: sb.NullsFirst}, "(FALSE IS NULL) DESC, CAST(FALSE AS SIGNED) DESC", nil},
		{"null first", sb.Order{Expr: &sb.Param{Value: 9}, Descending: true, Nulls: sb.NullsFirst}, "(? IS NULL) DESC, ? DESC", []any{9, 9}},
		{"null last", sb.Order{Expr: &sb.Param{Value: 9}, Nulls: sb.NullsLast}, "(? IS NULL) ASC, ? ASC", []any{9, 9}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, args, err := render(&tc.order)
			require.NoError(t, err)
			assert.Equal(t, tc.want, text)
			assert.Equal(t, tc.args, args)
		})
	}
	text, args, err := render((&sb.Order{Expr: &sb.Param{Value: 1}, Nulls: "invalid"}))
	require.Error(t, err)
	assert.Empty(t, text)
	assert.Nil(t, args)
}

func TestDecodeTemporalValue(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	column := interfaces.ColumnInfo{Name: "created", Type: interfaces.DataType_Datetime}
	for _, tc := range []struct {
		name  string
		value time.Time
	}{
		{"local year exceeds 9999", time.Date(9999, time.December, 31, 20, 0, 0, 0, time.UTC)},
		{"UTC year precedes 1", time.Date(0, time.December, 31, 20, 0, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, err := decodeTemporalValue(tc.value, column)
			require.ErrorContains(t, err, "invalid calendar value")
			assert.Nil(t, value)
		})
	}
	t.Run("preserves the MySQL zero date", func(t *testing.T) {
		value, err := decodeTemporalValue(time.Time{}, column)
		require.NoError(t, err)
		assert.Equal(t, common.MillisTime{}, value)
	})
}

func TestMariaDBConnectorExecuteSQLBuilder(t *testing.T) {
	t.Run("decodes native dates and rejects unexpected date text", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &MariaDBConnector{db: db, connected: true}
		stamp := time.Date(2026, 1, 2, 23, 4, 5, 123456000, time.UTC)
		query := sb.Select(&sb.Column{Name: "created"}, &sb.Column{Name: "updated"}, &sb.Column{Name: "clock"}, &sb.Column{Name: "day"}).From(&sb.Table{SourceIdentifier: "events"})
		columns := []*sqlmock.Column{
			sqlmock.NewColumn("created").OfType("DATETIME", time.Time{}),
			sqlmock.NewColumn("updated").OfType("TIMESTAMP", time.Time{}),
			sqlmock.NewColumn("clock").OfType("TIME", ""),
			sqlmock.NewColumn("day").OfType("DATE", time.Time{}),
		}
		mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(columns...).
			AddRow(stamp, stamp, []byte("23:04:05.123456"), stamp).
			AddRow(nil, nil, nil, []byte("2026-01-03")).AddRow(nil, nil, nil, nil)).RowsWillBeClosed()
		result, err := connector.ExecuteSQLBuilder(t.Context(), query)
		require.NoError(t, err)
		require.Len(t, result.Entries, 3)
		instant, ok := result.Entries[0]["created"].(common.MillisTime)
		require.True(t, ok)
		assert.True(t, instant.Equal(stamp))
		assert.Equal(t, "2026-01-03T07:04:05.123456+08:00", instant.Format(time.RFC3339Nano))
		wire, err := json.Marshal(result.Entries)
		require.NoError(t, err)
		assert.JSONEq(t, `[{"created":"2026-01-03T07:04:05.123+08:00","updated":"2026-01-03T07:04:05.123+08:00","clock":"23:04:05.123456","day":"2026-01-02"},
			{"created":null,"updated":null,"clock":null,"day":"2026-01-03"},{"created":null,"updated":null,"clock":null,"day":null}]`, string(wire))

		mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(columns...).
			AddRow("2026-01-02 03:04:05", nil, nil, nil)).RowsWillBeClosed()
		result, err = connector.ExecuteSQLBuilder(t.Context(), query)
		assert.Nil(t, result)
		require.ErrorContains(t, err, `unable to format date-time result column "created"`)
		assert.NotContains(t, err.Error(), "2026-01-02 03:04:05")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("result values and error classification", func(t *testing.T) {
		for _, native := range []string{"BINARY", "VARBINARY", "TINYBLOB", "BLOB", "MEDIUMBLOB", "LONGBLOB"} {
			t.Run(native+" preserves binary content alongside text", func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				connector := &MariaDBConnector{db: db, connected: true}
				mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
					sqlmock.NewColumn("payload").OfType(native, []byte{}),
					sqlmock.NewColumn("label").OfType("TEXT", ""),
				).AddRow([]byte{0xff, 0x00}, []byte("text")).AddRow([]byte{}, []byte{}).AddRow(nil, nil))
				result, err := connector.ExecuteSQLBuilder(context.Background(), sb.Select(&sb.Column{Name: "payload"}, &sb.Column{Name: "label"}).From(&sb.Table{SourceIdentifier: "orders"}))
				require.NoError(t, err)
				assert.Equal(t, []interfaces.ColumnInfo{{Name: "payload", Type: interfaces.DataType_Binary, NativeType: native}, {Name: "label", Type: interfaces.DataType_Text, NativeType: "TEXT"}}, result.Columns)
				assert.Equal(t, []map[string]any{{"payload": []byte{0xff, 0x00}, "label": "text"}, {"payload": []byte{}, "label": ""}, {"payload": nil, "label": nil}}, result.Entries)
				wire, err := json.Marshal(result.Entries)
				require.NoError(t, err)
				assert.JSONEq(t, `[{"payload":"/wA=","label":"text"},{"payload":"","label":""},{"payload":null,"label":null}]`, string(wire))
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
		t.Run("BIT raw results preserve bytes and declare binary", func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			connector := &MariaDBConnector{db: db, connected: true}
			mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
				sqlmock.NewColumn("bits").OfType("BIT", []byte{}),
				sqlmock.NewColumn("flag").OfType("TINYINT", int64(0)),
			).AddRow([]byte{0xff, 0x00}, int64(127)).AddRow([]byte{0}, int64(0)).AddRow(nil, nil))
			result, err := connector.ExecuteSQLBuilder(context.Background(), sb.Select(&sb.Column{Name: "bits"}, &sb.Column{Name: "flag"}).From(&sb.Table{SourceIdentifier: "orders"}))
			require.NoError(t, err)
			assert.Equal(t, []interfaces.ColumnInfo{{Name: "bits", Type: interfaces.DataType_Binary, NativeType: "BIT"}, {Name: "flag", Type: interfaces.DataType_Integer, NativeType: "TINYINT"}}, result.Columns)
			assert.Equal(t, []map[string]any{{"bits": []byte{0xff, 0x00}, "flag": int64(127)}, {"bits": []byte{0}, "flag": int64(0)}, {"bits": nil, "flag": nil}}, result.Entries)
			wire, err := json.Marshal(result.Entries)
			require.NoError(t, err)
			assert.JSONEq(t, `[{"bits":"/wA=","flag":127},{"bits":"AA==","flag":0},{"bits":null,"flag":null}]`, string(wire))
			require.NoError(t, mock.ExpectationsWereMet())
		})

		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &MariaDBConnector{db: db, connected: true}
		driverErr := &mysql.MySQLError{Number: 1054, Message: "Unknown column 'missing' in 'field list'"}
		mock.ExpectQuery("SELECT `missing` FROM orders").WillReturnError(driverErr)
		result, err := connector.ExecuteSQLBuilder(context.Background(), sb.Select(&sb.Column{Name: "missing"}).From(&sb.Table{SourceIdentifier: "orders"}))
		assert.Nil(t, result)
		var invalid *interfaces.SourceQueryInvalidParameterError
		require.ErrorAs(t, err, &invalid)
		assert.Equal(t, interfaces.SourceQueryInvalidParameterUnknownColumn, invalid.Reason)
		assert.True(t, errors.Is(err, driverErr))
		assert.ErrorContains(t, err, "failed to execute SQL builder query")
		require.NoError(t, mock.ExpectationsWereMet())
		t.Run("raw rows retain column types, NULLs, and returned row count", func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			connector := &MariaDBConnector{db: db, connected: true}
			mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
				sqlmock.NewColumn("value").OfType("VARCHAR", ""),
				sqlmock.NewColumn("optional").OfType("INT", int64(0)),
			).AddRow([]byte("text"), nil))
			result, err := connector.ExecuteSQLBuilder(context.Background(), sb.Select(&sb.Column{Name: "value"}, &sb.Column{Name: "optional"}).From(&sb.Table{SourceIdentifier: "orders"}))
			require.NoError(t, err)
			assert.Equal(t, []interfaces.ColumnInfo{{Name: "value", Type: interfaces.DataType_String, NativeType: "VARCHAR"}, {Name: "optional", Type: interfaces.DataType_Integer, NativeType: "INT"}}, result.Columns)
			assert.Equal(t, []map[string]any{{"value": "text", "optional": nil}}, result.Entries)
			require.NotNil(t, result.TotalCount)
			assert.EqualValues(t, 1, *result.TotalCount)
			require.NoError(t, mock.ExpectationsWereMet())
		})

		t.Run("raw scan errors retain their cause and classification", func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			connector := &MariaDBConnector{db: db, connected: true}
			cause := &mysql.MySQLError{Number: 1054, Message: "source column detail"}
			mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(1).RowError(0, cause))
			result, err := connector.ExecuteSQLBuilder(context.Background(), sb.Select(&sb.Column{Name: "value"}).From(&sb.Table{SourceIdentifier: "orders"}))
			require.Error(t, err)
			assert.Nil(t, result)
			assert.ErrorContains(t, err, "failed to scan SQL builder query rows")
			assert.ErrorContains(t, err, "failed to iterate result rows")
			assert.ErrorIs(t, err, cause)
			var invalid *interfaces.SourceQueryInvalidParameterError
			require.ErrorAs(t, err, &invalid)
			assert.Equal(t, interfaces.SourceQueryInvalidParameterUnknownColumn, invalid.Reason)
			require.NoError(t, mock.ExpectationsWereMet())
		})

	})

	for _, tc := range []struct {
		name, input, statement string
		args                   []driver.Value
	}{
		{"single table", "SELECT id,name FROM {{orders}} WHERE id>10 ORDER BY id LIMIT 2", "SELECT `id`, `name` FROM `orders` WHERE (`id` > 10) ORDER BY `id` ASC LIMIT 2", nil},
		{"join", "SELECT a.id,b.name FROM {{orders}} a LEFT JOIN {{orders}} b ON a.id=b.id WHERE b.name='O''Reilly'", "SELECT `a`.`id`, `b`.`name` FROM `orders` AS `a` LEFT JOIN `orders` AS `b` ON (`a`.`id` = `b`.`id`) WHERE (`b`.`name` = 'O''Reilly')", nil},
		{"subquery limit", "SELECT q.id,q.name FROM (SELECT id,name FROM {{orders}} WHERE id>1 ORDER BY id LIMIT 2) q WHERE q.id<10", "SELECT `q`.`id`, `q`.`name` FROM (SELECT `id`, `name` FROM `orders` WHERE (`id` > 1) ORDER BY `id` ASC LIMIT 2) AS `q` WHERE (`q`.`id` < 10)", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			t.Cleanup(func() {
				mock.ExpectClose()
				require.NoError(t, db.Close())
				require.NoError(t, mock.ExpectationsWereMet())
			})
			connector := &MariaDBConnector{db: db, connected: true}
			query, err := compiler.ParseSQL(tc.input)
			require.NoError(t, err)
			// 模拟准备阶段填入已授权资源的 SourceIdentifier，字段保持解析结果。
			switch from := query.FromPart.(type) {
			case *sb.Table:
				from.SourceIdentifier = "`orders`"
			case *sb.Subquery:
				from.Query.FromPart.(*sb.Table).SourceIdentifier = "`orders`"
			}
			for _, join := range query.JoinsPart {
				join.Source.(*sb.Table).SourceIdentifier = "`orders`"
			}
			before, err := json.Marshal(query)
			require.NoError(t, err)
			mock.ExpectQuery(tc.statement).WithoutArgs().WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
				sqlmock.NewColumn("id").OfType("BIGINT", int64(0)),
				sqlmock.NewColumn("name").OfType("VARCHAR", ""),
			).AddRow(int64(11), []byte("alice")).AddRow(int64(12), nil)).RowsWillBeClosed()
			result, err := connector.ExecuteSQLBuilder(context.Background(), query)
			require.NoError(t, err)
			assert.Equal(t, []interfaces.ColumnInfo{{Name: "id", Type: interfaces.DataType_Integer, NativeType: "BIGINT"}, {Name: "name", Type: interfaces.DataType_String, NativeType: "VARCHAR"}}, result.Columns)
			assert.Equal(t, []map[string]any{{"id": int64(11), "name": "alice"}, {"id": int64(12), "name": nil}}, result.Entries)
			require.NotNil(t, result.TotalCount)
			assert.EqualValues(t, 2, *result.TotalCount)
			after, err := json.Marshal(query)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
	t.Run("generation and cancellation stop before connecting", func(t *testing.T) {
		connector := &MariaDBConnector{}
		result, err := connector.ExecuteSQLBuilder(context.Background(), sb.Select())
		assert.Nil(t, result)
		require.Error(t, err)
		assert.False(t, connector.connected)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		result, err = connector.ExecuteSQLBuilder(ctx, sb.Select(&sb.Param{Value: 1}))
		assert.Nil(t, result)
		assert.ErrorIs(t, err, context.Canceled)
		assert.False(t, connector.connected)
	})
	t.Run("empty results retain columns and zero returned count", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		t.Cleanup(func() {
			mock.ExpectClose()
			require.NoError(t, db.Close())
			require.NoError(t, mock.ExpectationsWereMet())
		})
		mock.ExpectQuery("SELECT `id` FROM `orders`").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("BIGINT", int64(0)))).RowsWillBeClosed()
		connector := &MariaDBConnector{db: db, connected: true}
		query := sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`orders`"})
		result, err := connector.ExecuteSQLBuilder(context.Background(), query)
		require.NoError(t, err)
		assert.Equal(t, []interfaces.ColumnInfo{{Name: "id", Type: interfaces.DataType_Integer, NativeType: "BIGINT"}}, result.Columns)
		assert.NotNil(t, result.Entries)
		assert.Empty(t, result.Entries)
		require.NotNil(t, result.TotalCount)
		assert.Zero(t, *result.TotalCount)
	})
	t.Run("duplicate columns do not overwrite object values", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		t.Cleanup(func() {
			mock.ExpectClose()
			require.NoError(t, db.Close())
			require.NoError(t, mock.ExpectationsWereMet())
		})
		mock.ExpectQuery("SELECT * FROM `orders`").WillReturnRows(sqlmock.NewRows([]string{"id", "id"}).AddRow(1, 2)).RowsWillBeClosed()
		connector := &MariaDBConnector{db: db, connected: true}
		result, err := connector.ExecuteSQLBuilder(context.Background(), sb.Select(&sb.Star{}).From(&sb.Table{SourceIdentifier: "`orders`"}))
		require.Error(t, err)
		assert.Nil(t, result)
		assert.ErrorContains(t, err, "duplicate column names")
	})
	for _, failure := range []struct {
		name       string
		duringRows bool
		cause      error
	}{
		{"query unknown column", false, &mysql.MySQLError{Number: 1054, Message: "private source detail"}},
		{"iteration unknown column", true, &mysql.MySQLError{Number: 1054, Message: "private source detail"}},
		{"query cancellation", false, context.Canceled},
		{"iteration cancellation", true, context.Canceled},
	} {
		t.Run(failure.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			t.Cleanup(func() {
				mock.ExpectClose()
				require.NoError(t, db.Close())
				require.NoError(t, mock.ExpectationsWereMet())
			})
			expectation := mock.ExpectQuery("SELECT `id` FROM `orders`")
			if failure.duringRows {
				expectation.WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).RowError(1, failure.cause)).RowsWillBeClosed()
			} else {
				expectation.WillReturnError(failure.cause)
			}
			connector := &MariaDBConnector{db: db, connected: true}
			result, err := connector.ExecuteSQLBuilder(context.Background(), sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`orders`"}))
			require.Error(t, err)
			assert.Nil(t, result)
			assert.ErrorIs(t, err, failure.cause)
			var driverErr *mysql.MySQLError
			if errors.As(failure.cause, &driverErr) {
				var invalid *interfaces.SourceQueryInvalidParameterError
				require.ErrorAs(t, err, &invalid)
				assert.Equal(t, interfaces.SourceQueryInvalidParameterUnknownColumn, invalid.Reason)
			}
		})
	}
}

func TestSQLBuilderArguments(t *testing.T) {
	args := []any{json.Number("1"), json.Number("18446744073709551615"), json.Number("1.2300"), json.Number("1e-3"), "1", nil}
	values, err := sqlBuilderArguments(args)
	require.NoError(t, err)
	assert.Equal(t, []any{int64(1), uint64(18446744073709551615), "1.2300", float64(0.001), "1", nil}, values)
	assert.Equal(t, json.Number("1"), args[0])
	_, err = sqlBuilderArguments([]any{json.Number("1e10000")})
	require.Error(t, err)
}

func TestMariaDBConnectorOpenTableRead(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		mock.ExpectClose()
		assert.NoError(t, db.Close())
	})
	connector := &MariaDBConnector{db: db, connected: true}
	resource := &interfaces.Resource{
		SourceIdentifier: "events",
		SchemaDefinition: []*interfaces.Property{
			{Name: "data", Type: interfaces.DataType_Json},
			{Name: "created", Type: interfaces.DataType_Datetime},
			{Name: "payload", Type: interfaces.DataType_Binary},
		},
	}
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.FixedZone("driver", 20700))
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"data", "created", "payload"}).AddRow([]byte("null"), stamp, nil)).
		RowsWillBeClosed()
	mock.ExpectRollback()

	session, err := connector.OpenTableRead(t.Context(), resource, &interfaces.ResourceDataQueryParams{})
	require.NoError(t, err)
	defer func() { _ = session.Close() }()
	page, err := session.ReadPage(t.Context(), 1)
	require.NoError(t, err)
	serviceZone, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{
		"data":    nil,
		"created": common.MillisTime{Time: stamp.In(serviceZone)},
		"payload": interfaces.ResourceValue{
			Mode:   interfaces.ResourceValueModeUnavailable,
			Reason: interfaces.ResourceValueReasonNotRequested,
		},
	}}, page.Entries)
	require.NoError(t, session.Close())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestMariaDBConnectorOpenSQLBuilder(t *testing.T) {
	t.Run("returns unread Rows and column metadata to caller", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer func() {
			mock.ExpectClose()
			assert.NoError(t, db.Close())
			assert.NoError(t, mock.ExpectationsWereMet())
		}()
		connector := &MariaDBConnector{db: db, connected: true}
		unread := errors.New("read happens only in caller")
		mock.ExpectQuery("SELECT `id` FROM `orders` WHERE (`id` > ?)").WithArgs(int64(1)).WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("BIGINT", int64(0))).AddRow(2).RowError(0, unread)).RowsWillBeClosed()
		rows, columns, err := connector.OpenSQLBuilder(context.Background(), sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`orders`"}).Where(&sb.Gt{Left: &sb.Column{Name: "id"}, Right: &sb.Param{Value: json.Number("1")}}))
		require.NoError(t, err)
		assert.Equal(t, []interfaces.ColumnInfo{{Name: "id", Type: "integer", NativeType: "BIGINT"}}, columns)
		assert.False(t, rows.Next())
		assert.ErrorIs(t, rows.Err(), unread)
		defer func() { assert.NoError(t, rows.Close()) }()
	})
	t.Run("duplicate output columns close Rows before returning failure", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		defer func() {
			mock.ExpectClose()
			assert.NoError(t, db.Close())
			assert.NoError(t, mock.ExpectationsWereMet())
		}()
		connector := &MariaDBConnector{db: db, connected: true}
		mock.ExpectQuery("SELECT `id`, `id`").WillReturnRows(sqlmock.NewRows([]string{"id", "id"}).AddRow(1, 1)).RowsWillBeClosed()
		rows, columns, err := connector.OpenSQLBuilder(context.Background(), sb.Select(&sb.Column{Name: "id"}, &sb.Column{Name: "id"})) //nolint:rowserrcheck // 此失败路径返回 nil Rows，不能读取 Err。
		assert.Nil(t, rows)
		assert.Nil(t, columns)
		var invalid *interfaces.ConditionBuildError
		assert.ErrorAs(t, err, &invalid)
	})
}

func TestClassifyQueryErrorUnknownColumnName(t *testing.T) {
	for message, want := range map[string]string{
		"Unknown column 't0.native_name' in 'field list'": "native_name",
		"Unknown column 'native_name' in 'where clause'":  "native_name",
		"private source column details":                   "",
	} {
		err := (&MariaDBConnector{}).ClassifyQueryError(&mysql.MySQLError{Number: 1054, Message: message})
		var invalid *interfaces.SourceQueryInvalidParameterError
		require.ErrorAs(t, err, &invalid)
		assert.Equal(t, want, invalid.DriverColumn, message)
		// The physical name is never rendered until it is mapped to a public name.
		detail, _ := interfaces.RequestSideQueryError(err)
		assert.Equal(t, "query references an unknown column", detail)
	}
}
