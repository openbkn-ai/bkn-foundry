// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package raw_query

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/agiledragon/gomonkey/v2"
	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/licverify"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
	mysql "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table/mariadb"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table/postgresql"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

type builderConnector struct {
	interfaces.TableConnector
	run func(context.Context, *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error)
}

type sqlCursorConnector struct {
	interfaces.TableConnector
	interfaces.TableReadSessionConnector
	db    *sql.DB
	query *sb.SelectBuilder
	open  func(context.Context, *sb.SelectBuilder) (*sql.Rows, error)
	scan  func(*sql.Rows, []interfaces.ColumnInfo, interfaces.QueryRowOptions) (map[string]any, error)
}

type sqlCursorCount struct {
	statement string
	total     int64
}

type openedSQLCursor struct {
	ctx  context.Context
	rows *sql.Rows
}

type sqlTestViewService struct {
	interfaces.LogicalViewService
	prepare         func(context.Context, *sb.SelectBuilder, []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error)
	validateView    func(context.Context, []*interfaces.Resource) error
	validateSources func(context.Context, []*interfaces.Resource, *interfaces.Catalog, interfaces.TableConnector) error
	normalize       func(context.Context, *interfaces.Resource, *interfaces.ResourceDataQueryResult) error
	applyProbe      func(*interfaces.ResourceDataQueryResult, error) error
}

const sqlTestViewBinding = "test SQL view binding"

type sqlExtensionCursorTest struct {
	svc               *rawQueryService
	rs                *vmock.MockResourceService
	cs                *vmock.MockCatalogService
	cf                *vmock.MockConnectorFactory
	virtual, physical *interfaces.Resource
	catalog           *interfaces.Catalog
	token             string
	session           *interfaces.CursorSession
	opened            openedSQLCursor
	validatorCalls    int
	validatorErr      error
	viewValidationErr error
}

func int64Pointer(value int64) *int64 {
	return &value
}

func expectIndexConnectorClose(connector *vmock.MockIndexConnector) {
	connector.EXPECT().Close(gomock.Any()).Return(nil).AnyTimes()
}

func expectRawQueryResource(mockRS *vmock.MockResourceService,
	resourceID string, resource *interfaces.Resource) {
	mockRS.EXPECT().GetAuthorizedResource(gomock.Any(), resourceID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(resource, nil)
}

func expectRawQueryResources(mockRS *vmock.MockResourceService,
	resourceIDs []string, resources ...*interfaces.Resource) {
	resourcesByID := make(map[string]*interfaces.Resource, len(resources))
	for _, resource := range resources {
		resourcesByID[resource.ID] = resource
	}
	mockRS.EXPECT().GetAuthorizedResources(gomock.Any(), resourceIDs, interfaces.OPERATION_TYPE_QUERY_DATA).Return(resourcesByID, nil)
}

func withoutLogicalViewService(t *testing.T) {
	t.Helper()
	previous := resourcelogic.GetLogicalViewService()
	resourcelogic.SetLogicalViewService(nil)
	t.Cleanup(func() { resourcelogic.SetLogicalViewService(previous) })
}

func TestRawQueryServiceExecute(t *testing.T) {
	withoutLogicalViewService(t)

	t.Run("missing resource returns not found before connector creation", func(t *testing.T) {
		for _, format := range []interfaces.QueryFormat{interfaces.QueryFormatSQL, interfaces.QueryFormatDSL} {
			for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
				t.Run(fmt.Sprintf("%s/%s", format, mode), func(t *testing.T) {
					service, resources, catalogs, connectors := mysqlRawServices(t)
					ctx := compileTestContext()
					notFound := httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound).
						WithErrorDetails("resource missing not found")
					if format == interfaces.QueryFormatSQL {
						resources.EXPECT().GetAuthorizedResources(gomock.Any(), []string{"missing"}, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, notFound)
					} else {
						resources.EXPECT().GetAuthorizedResource(gomock.Any(), "missing", interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, notFound)
					}
					resources.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
					resources.EXPECT().InternalGetByIDs(gomock.Any(), gomock.Any()).Times(0)
					catalogs.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
					connectors.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
					var query any = "SELECT id FROM {{missing}}"
					if format == interfaces.QueryFormatDSL {
						query = map[string]any{"resource_id": "missing", "sort": []any{"id"}}
					}

					result, err := service.Execute(ctx, &interfaces.RawQueryRequest{
						QueryFormat: format, Query: query, Paging: interfaces.PagingRequest{Mode: mode, Limit: 2},
					})

					assert.Nil(t, result)
					require.ErrorIs(t, err, notFound)
					var failure *httperrors.HTTPError
					require.ErrorAs(t, err, &failure)
					assert.Equal(t, http.StatusNotFound, failure.HTTPCode)
					assert.Equal(t, verrors.VegaBackend_Resource_NotFound, failure.ErrorCode)
					assert.Zero(t, rawQueryCursorSessions.ActiveCount())
				})
			}
		}
	})

	t.Run("public fields execute native columns while returning public names", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SchemaDefinition = []*interfaces.Property{{Name: "id", OriginalName: "native.id", OriginalType: "BIGINT", Type: interfaces.DataType_Integer}}
		mysqlRawMetadata(rs, cs, resource)
		mocks := nativeSQLConnectorMocks(t, cs, "mysql", 1)
		mocks[0].ExpectQuery("SELECT `native.id` AS `id` FROM `sales.eu`.`order.items` LIMIT 2").WithoutArgs().
			WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("BIGINT", int64(0))).AddRow(7)).RowsWillBeClosed()
		mocks[0].ExpectClose()
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 2},
		})
		require.NoError(t, err)
		assert.False(t, result.IsSorted)
		assert.Equal(t, []interfaces.ColumnInfo{{Name: "id", Type: interfaces.DataType_Integer, NativeType: "BIGINT"}}, result.Columns)
		assert.Equal(t, []map[string]any{{"id": int64(7)}}, result.Entries)
	})
	t.Run("raw SQL preserves JSON null text across pages", func(t *testing.T) {
		for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
			t.Run(string(mode), func(t *testing.T) {
				svc, rs, cs, cf := mysqlRawServices(t)
				resource := builderTestResource()
				resource.SourceIdentifier = `"public"."orders"`
				resource.SchemaDefinition = []*interfaces.Property{
					{Name: "document", Type: interfaces.DataType_Json, OriginalType: "jsonb"},
					{Name: "label", Type: interfaces.DataType_String, OriginalType: "varchar"},
				}
				mysqlRawMetadata(rs, cs, resource, "postgresql")
				mock := nativeSQLConnectorMocks(t, cs, "postgresql", 1)[0]
				statement := `SELECT "document", "label" FROM "public"."orders"`
				limit := 4
				if mode == interfaces.PagingModeCursor {
					mock.ExpectBegin()
					limit = 2
				} else {
					statement += " LIMIT 4"
				}
				rows := sqlmock.NewRowsWithColumnDefinition(
					sqlmock.NewColumn("document").OfType("JSONB", []byte{}),
					sqlmock.NewColumn("label").OfType("VARCHAR", ""),
				).AddRow([]byte("null"), "null").AddRow([]byte(`"null"`), "text").AddRow([]byte("null"), "").AddRow(nil, nil)
				mock.ExpectQuery(statement).WillReturnRows(rows).RowsWillBeClosed()
				if mode == interfaces.PagingModeCursor {
					mock.ExpectRollback()
				}
				mock.ExpectClose()

				req := &interfaces.RawQueryRequest{
					Query: "SELECT document, label FROM {{orders}}", QueryFormat: interfaces.QueryFormatSQL,
					Paging: interfaces.PagingRequest{Mode: mode, Limit: limit},
				}
				page, err := svc.Execute(compileTestContext(), req)
				require.NoError(t, err)
				actual := page.Entries
				if mode == interfaces.PagingModeCursor {
					require.NotNil(t, page.Paging.NextCursor)
					expectPhysicalSQLCursorReady(rs, cs, cf, "postgresql", resource)
					page, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
						Paging: interfaces.PagingRequest{Cursor: *page.Paging.NextCursor},
					})
					require.NoError(t, err)
					actual = append(actual, page.Entries...)
				}
				assert.Nil(t, page.Paging.NextCursor)
				assert.Equal(t, []map[string]any{
					{"document": "null", "label": "null"},
					{"document": `"null"`, "label": "text"},
					{"document": "null", "label": ""},
					{"document": nil, "label": nil},
				}, actual)
			})
		}
	})
	t.Run("each execution binds its own structured cursor query", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SchemaDefinition[0].OriginalName = "native_id"
		source := &sb.Table{ResourceID: "orders"}
		builder := sb.Select(&sb.Column{Name: "id"}).From(source)
		request := &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL, Query: builder,
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
		}
		var retained []*sb.SelectBuilder
		for range 2 {
			mysqlRawMetadata(rs, cs, resource)
			mysqlRawCursorRows(t, cs, "SELECT `native_id` AS `id` FROM `sales.eu`.`order.items`",
				sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2), nil, nil)
			page, err := svc.Execute(compileTestContext(), request)
			require.NoError(t, err)
			require.NotNil(t, page.Paging.NextCursor)
			retained = append(retained, retainedCursor(t, compileTestContext(), *page.Paging.NextCursor).SQLQuery)
		}
		assert.NotSame(t, retained[0], retained[1])
		assert.Empty(t, source.SourceIdentifier)
		source.ResourceID = "another-table"
		for _, query := range retained {
			assert.Equal(t, "orders", query.FromPart.(*sb.Table).ResourceID)
		}
	})
	t.Run("structured query preserves opaque driver parameter values", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		amount := decimal.RequireFromString("1234567890.0123456789")
		builder := sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: "orders"}).
			Where(&sb.Gt{Left: &sb.Column{Name: "id"}, Right: &sb.Param{Value: amount}})
		mysqlRawRead(t, cs, "SELECT `id` FROM `sales.eu`.`order.items` WHERE (`id` > ?) LIMIT 2",
			[]any{amount}, []map[string]any{}, nil)
		_, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL, Query: builder, Paging: interfaces.PagingRequest{Limit: 2},
		})
		require.NoError(t, err)
	})
	t.Run("public column errors release the prepared connector in every paging and total mode", func(t *testing.T) {
		for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
			for _, total := range []bool{false, true} {
				for _, sql := range []string{"SELECT missing FROM {{orders}}", "SELECT ID FROM {{orders}}", "SELECT id FROM {{orders}} WHERE missing IS NOT NULL"} {
					t.Run(fmt.Sprintf("%s/total=%t/%s", mode, total, sql), func(t *testing.T) {
						svc, rs, cs, _ := mysqlRawServices(t)
						mysqlRawMetadata(rs, cs, builderTestResource())
						connector := expectSQLPreparationConnector(t, cs, "mysql")
						connector.EXPECT().Close(gomock.Any()).Return(nil)
						result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
							QueryFormat: interfaces.QueryFormatSQL, Query: sql, NeedTotal: total,
							Paging: interfaces.PagingRequest{Mode: mode, Limit: 10},
						})
						assert.Nil(t, result)
						var failure *httperrors.HTTPError
						require.ErrorAs(t, err, &failure)
						assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
						assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, failure.ErrorCode)
						assert.Contains(t, failure.ErrorDetails, "query references an unknown column ")
						assert.Contains(t, failure.ErrorDetails, map[string]string{"missing": `"missing"`, "ID": `"ID"`}[strings.Fields(sql)[1]])
						assert.Zero(t, rawQueryCursorSessions.ActiveCount())
					})
				}
			}
		}
	})
	for _, connectorType := range []string{"mysql", "mariadb"} {
		t.Run(connectorType+" actual connector", func(t *testing.T) {
			for _, phase := range []string{"open", "count", "rows"} {
				for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
					t.Run("UNION collation "+phase+" "+string(mode)+" returns 400 and releases resources", func(t *testing.T) {
						svc, rs, cs, cf := mysqlRawServices(t)
						resource := builderTestResource()
						resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{
							Name: "label", OriginalName: "label", OriginalType: "VARCHAR(32)", Type: interfaces.DataType_String,
						})
						mysqlRawMetadata(rs, cs, resource, connectorType)
						mocks := nativeSQLConnectorMocks(t, cs, connectorType, 1)
						if mode == interfaces.PagingModeCursor {
							mocks[0].ExpectBegin()
						}
						cause := &mysqldriver.MySQLError{Number: 1271, Message: "private UNION collations and source columns"}
						statement := "SELECT * FROM (SELECT `label` FROM `sales.eu`.`order.items` UNION SELECT `label` FROM `sales.eu`.`order.items`) AS `_union_result`"
						if phase == "count" {
							statement = "SELECT COUNT(*) AS `_raw_query_total_count` FROM (" + statement + ") AS `_raw_query_total`"
						} else if mode == interfaces.PagingModeSingle {
							statement += " LIMIT 1"
						}
						if phase == "rows" {
							failedRow := 0
							if mode == interfaces.PagingModeCursor {
								failedRow = 2 // 首页读取一行并预读一行，续页遇到源错误。
							}
							mocks[0].ExpectQuery(statement).WithoutArgs().WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
								sqlmock.NewColumn("label").OfType("VARCHAR", ""),
							).AddRow("first").AddRow("pending").AddRow("failed").RowError(failedRow, cause)).RowsWillBeClosed()
						} else {
							mocks[0].ExpectQuery(statement).WithoutArgs().WillReturnError(cause)
						}
						if mode == interfaces.PagingModeCursor {
							mocks[0].ExpectRollback()
						}
						mocks[0].ExpectClose()
						result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
							QueryFormat: interfaces.QueryFormatSQL,
							Query:       "SELECT label FROM {{orders}} UNION SELECT label FROM {{orders}}",
							NeedTotal:   phase == "count", Paging: interfaces.PagingRequest{Mode: mode, Limit: 1},
						})
						if phase == "rows" && mode == interfaces.PagingModeCursor {
							require.NoError(t, err)
							require.NotNil(t, result.Paging.NextCursor)
							assert.Equal(t, []map[string]any{{"label": "first"}}, result.Entries)
							token := *result.Paging.NextCursor
							session := retainedCursor(t, compileTestContext(), token)
							expectPhysicalSQLCursorReady(rs, cs, cf, connectorType, resource)

							result, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
							_, readErr := session.ReadSession.ReadPage(context.Background(), 1)
							assert.ErrorIs(t, readErr, sql.ErrTxDone)
						}
						assert.Nil(t, result)
						assertHTTPError(t, err, http.StatusBadRequest)
						var httpErr *httperrors.HTTPError
						require.ErrorAs(t, err, &httpErr)
						assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, httpErr.ErrorCode)
						assert.Equal(t, "invalid source query parameter", httpErr.ErrorDetails)
						assert.NotContains(t, err.Error(), "private")
						assert.Zero(t, rawQueryCursorSessions.ActiveCount())
					})
				}
			}
			for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
				t.Run(string(mode)+" preserves binary bytes and text through JSON encoding", func(t *testing.T) {
					svc, rs, cs, cf := mysqlRawServices(t)
					resource := builderTestResource()
					resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{Name: "bits", Type: interfaces.DataType_Binary}, &interfaces.Property{Name: "payload", Type: interfaces.DataType_Binary}, &interfaces.Property{Name: "label", Type: interfaces.DataType_Text}, &interfaces.Property{Name: "flag", Type: interfaces.DataType_Integer})
					mysqlRawMetadata(rs, cs, resource, connectorType)
					mocks := nativeSQLConnectorMocks(t, cs, connectorType, 1)
					if mode == interfaces.PagingModeCursor {
						mocks[0].ExpectBegin()
					}
					statement := "SELECT `bits`, `payload`, `label`, `flag` FROM `sales.eu`.`order.items` AS `_source_1` ORDER BY `_source_1`.`id` ASC"
					limit := 2
					if mode == interfaces.PagingModeSingle {
						statement += " LIMIT 3"
						limit = 3
					}
					mocks[0].ExpectQuery(statement).WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
						sqlmock.NewColumn("bits").OfType("BIT", []byte{}),
						sqlmock.NewColumn("payload").OfType("VARBINARY", []byte{}),
						sqlmock.NewColumn("label").OfType("TEXT", ""),
						sqlmock.NewColumn("flag").OfType("TINYINT", int64(0)),
					).AddRow([]byte{0xff, 0}, []byte{0, 0xff}, []byte("text"), int64(127)).
						AddRow([]byte{}, []byte{}, []byte{}, int64(0)).AddRow(nil, nil, nil, nil)).RowsWillBeClosed()
					if mode == interfaces.PagingModeCursor {
						mocks[0].ExpectRollback()
					}
					mocks[0].ExpectClose()
					result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
						QueryFormat: interfaces.QueryFormatSQL,
						Query:       "SELECT bits, payload, label, flag FROM {{orders}} ORDER BY id",
						Paging:      interfaces.PagingRequest{Mode: mode, Limit: limit},
					})
					require.NoError(t, err)
					assert.Equal(t, []interfaces.ColumnInfo{
						{Name: "bits", Type: interfaces.DataType_Binary, NativeType: "BIT"},
						{Name: "payload", Type: interfaces.DataType_Binary, NativeType: "VARBINARY"},
						{Name: "label", Type: interfaces.DataType_Text, NativeType: "TEXT"},
						{Name: "flag", Type: interfaces.DataType_Integer, NativeType: "TINYINT"},
					}, result.Columns)
					entries := result.Entries
					if mode == interfaces.PagingModeCursor {
						require.Len(t, entries, 2)
						require.NotNil(t, result.Paging.NextCursor)
						expectPhysicalSQLCursorReady(rs, cs, cf, connectorType, resource)
						result, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: *result.Paging.NextCursor}})
						require.NoError(t, err)
						assert.Nil(t, result.Paging.NextCursor)
						entries = append(entries, result.Entries...)
					}
					require.Len(t, entries, 3)
					assert.Equal(t, []byte{0xff, 0}, entries[0]["bits"])
					assert.Equal(t, []byte{0, 0xff}, entries[0]["payload"])
					wire, err := json.Marshal(entries)
					require.NoError(t, err)
					assert.JSONEq(t, `[{"bits":"/wA=","payload":"AP8=","label":"text","flag":127},{"bits":"","payload":"","label":"","flag":0},{"bits":null,"payload":null,"label":null,"flag":null}]`, string(wire))
					assert.Zero(t, rawQueryCursorSessions.ActiveCount())
				})
			}
			t.Run("single page preserves exact literals and counts the logical query", func(t *testing.T) {
				svc, rs, cs, _ := mysqlRawServices(t)
				mysqlRawMetadata(rs, cs, builderTestResource(), connectorType)
				mock := nativeSQLConnectorMocks(t, cs, connectorType, 1)[0]
				base := "SELECT `o`.`id`, CAST(9007199254740993.125 AS DECIMAL(19,3)) AS `amount`, NULL AS `optional` FROM `sales.eu`.`order.items` AS `o` WHERE (`o`.`id` > 1) ORDER BY `o`.`id` ASC"
				mock.ExpectQuery("SELECT COUNT(*) AS `_raw_query_total_count` FROM (" + base + " LIMIT 5 OFFSET 2) AS `_raw_query_total`").
					WithoutArgs().
					WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn(rawQueryTotalCountColumn).OfType("BIGINT", int64(0))).AddRow(5)).RowsWillBeClosed()
				mock.ExpectQuery(base + " LIMIT 2 OFFSET 3").WithoutArgs().
					WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
						sqlmock.NewColumn("id").OfType("BIGINT", int64(0)),
						sqlmock.NewColumn("amount").OfType("DECIMAL", ""),
						sqlmock.NewColumn("optional").OfType("VARCHAR", ""),
					).AddRow(4, []byte("9007199254740993.125"), nil).AddRow(5, []byte("9007199254740993.125"), nil)).RowsWillBeClosed()
				mock.ExpectClose()

				result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
					QueryFormat: interfaces.QueryFormatSQL,
					Query:       "SELECT o.id, 9007199254740993.125 AS amount, NULL AS optional FROM {{ orders }} o WHERE o.id > 1 ORDER BY o.id LIMIT 5 OFFSET 2",
					NeedTotal:   true, Paging: interfaces.PagingRequest{Limit: 2, Offset: 1},
				})
				require.NoError(t, err)
				assert.Equal(t, []interfaces.ColumnInfo{
					{Name: "id", Type: interfaces.DataType_Integer, NativeType: "BIGINT"},
					{Name: "amount", Type: interfaces.DataType_Decimal, NativeType: "DECIMAL"},
					{Name: "optional", Type: interfaces.DataType_String, NativeType: "VARCHAR"},
				}, result.Columns)
				assert.Equal(t, []map[string]any{{"id": int64(4), "amount": "9007199254740993.125", "optional": nil}, {"id": int64(5), "amount": "9007199254740993.125", "optional": nil}}, result.Entries)
				require.NotNil(t, result.TotalCount)
				assert.EqualValues(t, 5, *result.TotalCount)
				assert.Equal(t, []string{"orders"}, result.ResourceIDs)
			})
			t.Run("cursor keeps the actual connector and Rows after the first request ends", func(t *testing.T) {
				svc, rs, cs, cf := mysqlRawServices(t)
				resource := builderTestResource()
				mysqlRawMetadata(rs, cs, resource, connectorType)
				mocks := nativeSQLConnectorMocks(t, cs, connectorType, 1)
				mocks[0].ExpectBegin()
				mocks[0].ExpectQuery("SELECT `id`, CAST(9007199254740993.125 AS DECIMAL(19,3)) AS `amount` FROM `sales.eu`.`order.items` WHERE (`id` > 0) ORDER BY `id` ASC LIMIT 3 OFFSET 2").
					WithoutArgs().
					WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
						sqlmock.NewColumn("id").OfType("BIGINT", int64(0)),
						sqlmock.NewColumn("amount").OfType("DECIMAL", ""),
					).AddRow(3, []byte("9007199254740993.125")).AddRow(4, nil).AddRow(5, []byte("9007199254740993.125"))).RowsWillBeClosed()
				mocks[0].ExpectRollback()
				mocks[0].ExpectClose()
				firstCtx, cancel := context.WithCancel(compileTestContext())
				defer cancel()
				first, err := svc.Execute(firstCtx, &interfaces.RawQueryRequest{
					QueryFormat:     interfaces.QueryFormatSQL,
					Query:           "SELECT id, 9007199254740993.125 AS amount FROM {{orders}} WHERE id > 0 ORDER BY id LIMIT 4 OFFSET 1",
					QueryTimeoutSec: 60,
					Paging:          interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2, Offset: 1},
				})
				require.NoError(t, err)
				require.NotNil(t, first.Paging.NextCursor)
				token := *first.Paging.NextCursor
				assert.Equal(t, []map[string]any{{"id": int64(3), "amount": "9007199254740993.125"}, {"id": int64(4), "amount": nil}}, first.Entries)
				session, err := rawQueryCursorSessions.Acquire(compileTestContext(), token)
				require.NoError(t, err)
				stream := session.ReadSession
				require.NotNil(t, stream)
				assert.IsType(t, &mysql.MariaDBConnector{}, session.ReadConnector)
				rawQueryCursorSessions.Release(session)
				cancel()

				expectPhysicalSQLCursorReady(rs, cs, cf, connectorType, resource)
				last, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
				require.NoError(t, err)
				assert.Equal(t, first.Columns, last.Columns)
				assert.Equal(t, []map[string]any{{"id": int64(5), "amount": "9007199254740993.125"}}, last.Entries)
				assert.Nil(t, last.TotalCount)
				assert.Nil(t, last.Paging.NextCursor)
				_, readErr := stream.ReadPage(context.Background(), 1)
				assert.ErrorIs(t, readErr, sql.ErrTxDone)
				assert.Zero(t, rawQueryCursorSessions.ActiveCount())
			})
			for _, failure := range []string{"unknown column", "duplicate output names", "cursor read failure"} {
				t.Run(failure+" releases the source without exposing its error", func(t *testing.T) {
					svc, rs, cs, _ := mysqlRawServices(t)
					mysqlRawMetadata(rs, cs, builderTestResource(), connectorType)
					mocks := nativeSQLConnectorMocks(t, cs, connectorType, 1)
					request := &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", Paging: interfaces.PagingRequest{Limit: 2}}
					statement := "SELECT `id` FROM `sales.eu`.`order.items` LIMIT 2"
					status := http.StatusBadRequest
					if failure == "cursor read failure" {
						request.Paging.Mode = interfaces.PagingModeCursor
						statement = "SELECT `id` FROM `sales.eu`.`order.items`"
						status = http.StatusInternalServerError
					}
					if request.Paging.Mode == interfaces.PagingModeCursor {
						mocks[0].ExpectBegin()
					}
					expected := mocks[0].ExpectQuery(statement)
					switch failure {
					case "unknown column":
						expected.WillReturnError(&mysqldriver.MySQLError{Number: 1054, Message: "private source detail"})
					case "duplicate output names":
						expected.WillReturnRows(sqlmock.NewRows([]string{"id", "id"}).AddRow(1, 2)).RowsWillBeClosed()
					case "cursor read failure":
						expected.WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).RowError(1, errors.New("private source detail"))).RowsWillBeClosed()
					}
					if request.Paging.Mode == interfaces.PagingModeCursor {
						mocks[0].ExpectRollback()
					}
					mocks[0].ExpectClose()
					result, err := svc.Execute(compileTestContext(), request)
					assertHTTPError(t, err, status)
					assert.Nil(t, result)
					assert.NotContains(t, err.Error(), "private source detail")
					assert.Zero(t, rawQueryCursorSessions.ActiveCount())
				})
			}
		})
	}
	t.Run("execute rejects disabled catalog for open search query", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := vmock.NewMockCatalogService(ctrl)
		mockRS := vmock.NewMockResourceService(ctrl)
		service := &rawQueryService{cs: mockCS, rs: mockRS}

		expectRawQueryResource(mockRS, "resource-1", &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, CatalogID: "catalog-1", Enabled: true, SchemaDefinition: []*interfaces.Property{{Name: "id"}},
		})
		mockCS.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", true).
			Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: false, ConnectorType: "opensearch"}, nil)

		_, err := service.Execute(context.Background(), &interfaces.RawQueryRequest{
			Query:       map[string]any{"resource_id": "resource-1"},
			QueryFormat: interfaces.QueryFormatDSL,
		})
		assertCatalogDisabledError(t, err)
	})
}

func assertCatalogDisabledError(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)

	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	assert.Equal(t, verrors.VegaBackend_Catalog_IsDisabled, httpErr.ErrorCode)
}

func TestRawQueryTotalCount(t *testing.T) {
	t.Run("returns total count", func(t *testing.T) {
		count, err := rawQueryTotalCount(&interfaces.ResourceDataQueryResult{
			Entries: []map[string]any{{rawQueryTotalCountColumn: json.Number("9007199254740993")}},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(9007199254740993), count)
	})
	t.Run("rejects invalid total count", func(t *testing.T) {
		_, err := rawQueryTotalCount(&interfaces.ResourceDataQueryResult{
			Entries: []map[string]any{{rawQueryTotalCountColumn: "invalid"}},
		})
		require.Error(t, err)
	})
}

func TestWithExecutedResourceIDs(t *testing.T) {
	t.Run("copies internal resource IDs without serializing them", func(t *testing.T) {
		result := &interfaces.ResourceDataQueryResult{
			Entries: []map[string]any{{"order_id": "PO-2024-001"}},
		}
		resourceIDs := []string{"res_purchase_order", "res_supplier"}

		got := withExecutedResourceIDs(result, resourceIDs)
		resourceIDs[0] = "mutated"

		require.Same(t, result, got)
		assert.Equal(t, []string{"res_purchase_order", "res_supplier"}, got.ResourceIDs)
		raw, err := json.Marshal(got)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "ResourceIDs")
		assert.NotContains(t, string(raw), "res_purchase_order")
	})
}

func TestRawQueryServiceValidateRequest(t *testing.T) {
	svc := &rawQueryService{}
	tests := []struct {
		name       string
		req        *interfaces.RawQueryRequest
		wantStatus int
	}{
		{
			name:       "requires query format",
			req:        &interfaces.RawQueryRequest{Query: "select 1"},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "requires query",
			req:        &interfaces.RawQueryRequest{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "rejects cursor without size",
			req: &interfaces.RawQueryRequest{
				Query:       "select 1",
				QueryFormat: interfaces.QueryFormatSQL,
				Paging:      interfaces.PagingRequest{Mode: interfaces.PagingModeCursor},
			},
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := svc.validateRequest(context.Background(), tt.req)

			assertHTTPError(t, err, tt.wantStatus)
		})
	}

	successTests := []struct {
		name string
		req  *interfaces.RawQueryRequest
	}{
		{
			name: "SQL contract",
			req: &interfaces.RawQueryRequest{
				Query:       "select * from {{r1}}",
				QueryFormat: interfaces.QueryFormatSQL,
			},
		},
		{
			name: "new opensearch DSL contract",
			req: &interfaces.RawQueryRequest{
				Query:       map[string]any{"resource_id": "r1"},
				QueryFormat: interfaces.QueryFormatDSL,
			},
		},
	}

	for _, tt := range successTests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, svc.validateRequest(context.Background(), tt.req))
		})
	}
}

func TestRawQueryServicePrepareSQLQuery(t *testing.T) {
	t.Run("binds Doris nanosecond hints using the connector prepared for execution", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		resources, catalogs := vmock.NewMockResourceService(ctrl), vmock.NewMockCatalogService(ctrl)
		svc := &rawQueryService{rs: resources, cs: catalogs}
		orders := builderTestResource()
		orders.SchemaDefinition[1].OriginalType = "timestamp_ns"
		expectRawQueryResources(resources, []string{orders.ID}, orders)
		catalog := mysqlSQLExecutionTestCatalog(orders.CatalogID)
		catalog.ConnectorType = "doris"
		catalog.ConnectorCfg = interfaces.ConnectorConfig{"option": "stored"}
		connector := vmock.NewMockTableConnector(ctrl)
		gomock.InOrder(
			catalogs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil),
			catalogs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalog).Return(connector, nil),
		)
		connector.EXPECT().SQLFunctionReturnType(gomock.Any()).
			DoAndReturn(func(function *sb.Function) sb.CastType {
				if function.Name == "STR_TO_DATE" {
					return sb.CastDateTime
				}
				return ""
			}).AnyTimes()
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL,
			Query: "SELECT created AS observed FROM {{orders}} UNION ALL " +
				"SELECT STR_TO_DATE('2020-01-01', CONCAT('%Y-%m-', '%d')) FROM {{orders}}",
		})
		require.NoError(t, err)
		assert.Same(t, catalog, prepared.Catalog)
		assert.Same(t, connector, prepared.Conn)
		assert.Equal(t, map[string][]string{"observed": {"datetime", "timestamp_ns"}}, prepared.Query.OutputNativeTypeCandidates)
	})
	t.Run("connector availability is checked before public column binding", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		cs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), gomock.Any()).
			Return(nil, &interfaces.TableConnectorCreationError{Err: factory.ErrConnectorUnavailable})
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL,
			Query:       "SELECT missing FROM {{orders}}",
		})
		assert.Nil(t, prepared)
		assertHTTPError(t, err, http.StatusServiceUnavailable)
	})

	t.Run("structured resource reads require query permission before resolving a view", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		denial := httperrors.NewHTTPError(compileTestContext(), http.StatusForbidden, httperrors.PublicError_Forbidden)
		rs.EXPECT().GetAuthorizedResources(gomock.Any(), []string{"view"}, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, denial)
		builder := sb.Select(&sb.Column{Name: "region_code"}).From(&sb.Table{ResourceID: "view"})
		request := &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: builder}
		prepared, err := svc.prepareSQLQuery(compileTestContext(), request)
		require.ErrorIs(t, err, denial)
		assert.Nil(t, prepared)
	})
	t.Run("public schema rejects unknown or differently cased fields before execution", func(t *testing.T) {
		for _, sql := range []string{
			"SELECT missing FROM {{orders}}",
			"SELECT ID FROM {{orders}}",
			"SELECT id FROM {{orders}} WHERE missing IS NOT NULL",
		} {
			t.Run(sql, func(t *testing.T) {
				svc, rs, cs, _ := mysqlRawServices(t)
				mysqlRawMetadata(rs, cs, builderTestResource())
				connector := expectSQLPreparationConnector(t, cs, "mysql")
				connector.EXPECT().Close(gomock.Any()).Return(nil)
				prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: sql})
				assert.Nil(t, prepared)
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
				assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, failure.ErrorCode)
				assert.Contains(t, failure.ErrorDetails, "query references an unknown column \"")
			})
		}
	})
	t.Run("rejects Other columns before executing SQL", func(t *testing.T) {
		for _, tc := range []struct {
			sql, code, detail string
		}{
			{"SELECT opaque FROM {{orders}}", verrors.VegaBackend_Query_UnsupportedOutputField, `output field "opaque" is not supported by this query channel`},
			{"SELECT COUNT(*) FROM {{orders}} WHERE opaque IS NOT NULL", verrors.VegaBackend_Query_UnsupportedOutputField, `output field "opaque" is not supported by this query channel`},
			{"SELECT * FROM {{orders}}", verrors.VegaBackend_Query_NoQueryableFields, "resource schema has no queryable fields"},
		} {
			t.Run(tc.sql, func(t *testing.T) {
				svc, rs, cs, _ := mysqlRawServices(t)
				orders := builderTestResource()
				orders.SchemaDefinition = []*interfaces.Property{{Name: "opaque", OriginalName: "private_original", Type: interfaces.DataType_Other}}
				mysqlRawMetadata(rs, cs, orders)
				connector := expectSQLPreparationConnector(t, cs, "mysql")
				connector.EXPECT().Close(gomock.Any()).Return(nil)

				result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: tc.sql})
				assert.Nil(t, result)
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
				assert.Equal(t, tc.code, failure.ErrorCode)
				assert.Equal(t, tc.detail, failure.ErrorDetails)
			})
		}
	})
	t.Run("expands wildcards in schema order without Other columns", func(t *testing.T) {
		for _, sql := range []string{"SELECT * FROM {{orders}}", "SELECT o.* FROM {{orders}} o"} {
			t.Run(sql, func(t *testing.T) {
				svc, rs, cs, _ := mysqlRawServices(t)
				orders := builderTestResource()
				orders.SchemaDefinition = []*interfaces.Property{
					{Name: "id", Type: interfaces.DataType_Integer},
					{Name: "opaque", OriginalName: "private_original", Type: interfaces.DataType_Other},
					{Name: "label", Type: interfaces.DataType_String},
				}
				mysqlRawMetadata(rs, cs, orders)
				connector := expectSQLPreparationConnector(t, cs, "mysql")
				connector.EXPECT().Close(gomock.Any()).Return(nil)
				columns := []interfaces.ColumnInfo{
					{Name: "id", Type: interfaces.DataType_Integer},
					{Name: "label", Type: interfaces.DataType_String},
				}
				entries := []map[string]any{{"id": 1, "label": "first"}}
				connector.EXPECT().ExecuteSQLBuilder(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, query *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
						require.Len(t, query.ColumnsPart, 2)
						for i, name := range []string{"id", "label"} {
							column, ok := query.ColumnsPart[i].(*sb.Column)
							require.True(t, ok, "unexpected projection %T", query.ColumnsPart[i])
							assert.Equal(t, name, column.Name)
						}
						return &interfaces.ResourceDataQueryResult{Columns: columns, Entries: entries}, nil
					})

				result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: sql})
				require.NoError(t, err)
				assert.Equal(t, columns, result.Columns)
				assert.Equal(t, entries, result.Entries)
			})
		}
	})
	t.Run("UNION walks all branches and binds repeated resource instances once", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		orders := builderTestResource()
		archive := builderTestResource()
		archive.ID, archive.SourceIdentifier, archive.UpdateTime = "archive", "`archive`", 19
		expectRawQueryResources(rs, []string{"orders", "archive"}, orders, archive)
		expectRawSQLCatalog(cs, mysqlSQLExecutionTestCatalog(orders.CatalogID))
		rs.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		connector := expectSQLPreparationConnector(t, cs, "mysql")
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
			Query: "SELECT a.id FROM {{orders}} a UNION ALL SELECT b.id FROM {{archive}} b UNION SELECT c.id FROM {{orders}} c"})

		require.NoError(t, err)
		assert.Same(t, connector, prepared.Conn)
		assert.Equal(t, []string{"orders", "archive"}, sqlResourceIDs(prepared.Resources))
		assert.Equal(t, map[string]interfaces.CursorResourceState{
			"orders":  {UpdateTime: 11, Category: interfaces.ResourceCategoryTable},
			"archive": {UpdateTime: 19, Category: interfaces.ResourceCategoryTable},
		}, sqlResourceStates(prepared.Sources))
		tables := sqlBuilderTables(prepared.Query)
		require.Len(t, tables, 3)
		assert.Equal(t, []string{"orders", "archive", "orders"}, []string{tables[0].ResourceID, tables[1].ResourceID, tables[2].ResourceID})
		assert.Equal(t, []string{"a", "b", "c"}, []string{tables[0].Alias, tables[1].Alias, tables[2].Alias})
		assert.NotSame(t, tables[0], tables[2])
		assert.Equal(t, orders.SourceIdentifier, tables[0].SourceIdentifier)
		assert.Equal(t, archive.SourceIdentifier, tables[1].SourceIdentifier)
		assert.Equal(t, orders.SourceIdentifier, tables[2].SourceIdentifier)
		assert.Equal(t, tables[0].ColumnOriginalTypes, tables[2].ColumnOriginalTypes)
	})
	t.Run("UNION later branch permission denial stops before metadata and connector calls", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		denial := httperrors.NewHTTPError(compileTestContext(), http.StatusForbidden, httperrors.PublicError_Forbidden)
		rs.EXPECT().GetAuthorizedResources(gomock.Any(), []string{"orders", "archive"}, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, denial)

		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
			Query: "SELECT id FROM {{orders}} UNION ALL SELECT id FROM {{archive}}"})

		assert.Nil(t, prepared)
		assert.ErrorIs(t, err, denial)
		assert.Equal(t, []string{"orders", "archive"}, RawQueryErrorResourceIDs(err))
	})
	for _, failure := range []string{"different Catalog", "disabled", "missing"} {
		t.Run("UNION rejects later branch "+failure+" before connector creation", func(t *testing.T) {
			svc, rs, _, _ := mysqlRawServices(t)
			orders := builderTestResource()
			archive := builderTestResource()
			archive.ID = "archive"
			resources := []*interfaces.Resource{orders, archive}
			status := http.StatusConflict
			switch failure {
			case "different Catalog":
				archive.CatalogID, status = "other-catalog", http.StatusNotImplemented
			case "disabled":
				archive.Enabled = false
			case "missing":
				resources, status = resources[:1], http.StatusNotFound
			}
			expectRawQueryResources(rs, []string{"orders", "archive"}, resources...)

			prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
				Query: "SELECT id FROM {{orders}} UNION SELECT id FROM {{archive}}"})

			assert.Nil(t, prepared)
			assertHTTPError(t, err, status)
		})
	}
	for _, language := range []struct {
		name   string
		locale i18n.Language
		detail string
	}{
		{"English", i18n.AmericanEnglish, "Cross-catalog queries are not supported."},
		{"Chinese", i18n.SimplifiedChinese, "暂不支持跨 Catalog 查询。"},
	} {
		t.Run("UNION cross-Catalog rejection uses query-wide "+language.name+" diagnostics", func(t *testing.T) {
			svc, rs, _, _ := mysqlRawServices(t)
			orders, archive := builderTestResource(), builderTestResource()
			archive.ID, archive.CatalogID = "archive", "other-catalog"
			expectRawQueryResources(rs, []string{"orders", "archive"}, orders, archive)

			prepared, err := svc.prepareSQLQuery(i18n.WithLanguage(compileTestContext(), language.locale), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
				Query: "SELECT id FROM {{orders}} UNION SELECT id FROM {{archive}}"})

			assert.Nil(t, prepared)
			assertHTTPError(t, err, http.StatusNotImplemented)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, verrors.VegaBackend_Query_MultiCatalogNotSupported, httpErr.ErrorCode)
			require.NoError(t, httpErr.Render())
			assert.Equal(t, language.detail, httpErr.Description)
			assert.Equal(t, language.detail, httpErr.ErrorDetails)
		})
	}
	t.Run("money projections preserve implicit physical table qualifiers", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		resource := builderTestResource()
		resource.Name = "Display label"
		resource.SourceIdentifier = `"public"."payments"`
		resource.SourceMetadata = map[string]any{"name": "payments"}
		resource.SchemaDefinition = []*interfaces.Property{{Name: "amount", OriginalName: "source_amount", OriginalType: "money", Type: interfaces.DataType_Decimal}, {Name: "id", OriginalType: "int4", Type: interfaces.DataType_Integer}}
		mysqlRawMetadata(rs, cs, resource, "postgresql")
		expectSQLPreparationConnector(t, cs, "postgresql")
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{Query: "SELECT payments.* FROM {{orders}} WHERE payments.amount > 1 ORDER BY payments.amount", QueryFormat: interfaces.QueryFormatSQL})
		require.NoError(t, err)
		statement, args, err := postgresql.ToSql(prepared.Query)
		require.NoError(t, err)
		assert.Equal(t, `SELECT "payments"."source_amount" AS "amount", "payments"."id" FROM (SELECT CAST("source_amount" AS NUMERIC) AS "source_amount", "id" FROM "public"."payments") AS "payments" WHERE ("payments"."source_amount" > CAST(1 AS BIGINT)) ORDER BY "payments"."source_amount" ASC NULLS FIRST`, statement)
		assert.Empty(t, args)
		assert.Equal(t, "Display label", resource.Name)
		assert.Equal(t, "payments", sqlBuilderTables(prepared.Query)[0].SourceName)
	})

	t.Run("PostgreSQL receives source types for lossless money projection", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SourceIdentifier = `"public"."payments"`
		resource.SourceMetadata = map[string]any{"name": "payments"}
		resource.SchemaDefinition = []*interfaces.Property{{Name: "amount", OriginalName: "source_amount", OriginalType: "money", Type: interfaces.DataType_Decimal}, {Name: "id", OriginalType: "int4", Type: interfaces.DataType_Integer}}
		mysqlRawMetadata(rs, cs, resource, "postgresql")
		expectSQLPreparationConnector(t, cs, "postgresql")
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{Query: "SELECT * FROM {{orders}}", QueryFormat: interfaces.QueryFormatSQL})
		require.NoError(t, err)
		tables := sqlBuilderTables(prepared.Query)
		require.Len(t, tables, 1)
		assert.Equal(t, []string{"source_amount", "id"}, tables[0].ColumnNames)
		assert.Equal(t, map[string]string{"source_amount": "money", "id": "int4"}, tables[0].ColumnOriginalTypes)
		statement, _, err := postgresql.ToSql(prepared.Query)
		require.NoError(t, err)
		assert.Equal(t, `SELECT "payments"."source_amount" AS "amount", "payments"."id" FROM (SELECT CAST("source_amount" AS NUMERIC) AS "source_amount", "id" FROM "public"."payments") AS "payments"`, statement)
		assert.Equal(t, "amount", resource.SchemaDefinition[0].Name)
	})

	t.Run("joined group authorizes and binds every nested source", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		ids := []string{"orders", "members", "projects"}
		resources := make([]*interfaces.Resource, 0, len(ids))
		for _, id := range ids {
			resource := builderTestResource()
			resource.ID, resource.SourceIdentifier = id, "`"+id+"`"
			resources = append(resources, resource)
		}
		expectRawQueryResources(rs, ids, resources...)
		expectRawSQLCatalog(cs, mysqlSQLExecutionTestCatalog(resources[0].CatalogID))
		expectSQLPreparationConnector(t, cs, "mysql")
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{
			Query: "SELECT a.id FROM {{orders}} a LEFT JOIN ({{members}} m JOIN ({{projects}} p) ON m.id=p.id) ON a.id=m.id", QueryFormat: interfaces.QueryFormatSQL,
		})
		require.NoError(t, err)
		tables := sqlBuilderTables(prepared.Query)
		require.Len(t, tables, 3)
		for i, table := range tables {
			assert.Equal(t, ids[i], table.ResourceID)
			assert.Equal(t, resources[i].SourceIdentifier, table.SourceIdentifier)
			assert.NotNil(t, table.ColumnNames)
		}
		assert.Len(t, sqlResourceStates(prepared.Sources), 3)
	})
	t.Run("joined group permission denial stops before metadata", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		denial := httperrors.NewHTTPError(compileTestContext(), http.StatusForbidden, httperrors.PublicError_Forbidden)
		rs.EXPECT().GetAuthorizedResources(gomock.Any(), []string{"orders", "members"}, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, denial)
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{
			Query: "SELECT a.id FROM {{orders}} a LEFT JOIN ({{members}} m JOIN {{orders}} b ON m.id=b.id) ON a.id=m.id", QueryFormat: interfaces.QueryFormatSQL,
		})
		assert.Nil(t, prepared)
		assertHTTPError(t, err, http.StatusForbidden)
	})
	t.Run("binds public fields to physical source column names", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SchemaDefinition = []*interfaces.Property{{Name: "amount", OriginalName: "AMOUNT"}, {Name: "id"}}
		mysqlRawMetadata(rs, cs, resource, "test-table")
		expectSQLPreparationConnector(t, cs, "test-table")
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{
			Query: "SELECT ROUND(amount,0) AS rounded_amount,COUNT(*) AS n FROM {{orders}} GROUP BY amount", QueryFormat: interfaces.QueryFormatSQL,
		})
		require.NoError(t, err)
		tables := sqlBuilderTables(prepared.Query)
		require.Len(t, tables, 1)
		assert.Equal(t, []string{"AMOUNT", "id"}, tables[0].ColumnNames)
		assert.Equal(t, "AMOUNT", prepared.Query.GroupByPart[0].(*sb.Column).Name)
		assert.Equal(t, "amount", resource.SchemaDefinition[0].Name)
	})
	t.Run("rejects an output alias that takes a source column name before executing SQL", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		connector := expectSQLPreparationConnector(t, cs, "mysql")
		connector.EXPECT().Close(gomock.Any()).Return(nil)

		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			Query: "SELECT SUM(id) AS id FROM {{orders}}", QueryFormat: interfaces.QueryFormatSQL,
		})
		assert.Nil(t, result)
		var failure *httperrors.HTTPError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, failure.ErrorCode)
		assert.Equal(t, `output alias "id" conflicts with a source column`, failure.ErrorDetails)
		assert.Equal(t, map[string]any{"reason": string(interfaces.OutputFieldAliasConflict)}, failure.Metadata)
	})
	for _, connectorType := range []string{"mysql", "mariadb", "postgresql"} {
		t.Run(connectorType+" composite key statistics use the native parser and builder", func(t *testing.T) {
			svc, rs, cs, _ := mysqlRawServices(t)
			resource := builderTestResource()
			resource.SchemaDefinition = []*interfaces.Property{{Name: "a"}, {Name: "b"}}
			mysqlRawMetadata(rs, cs, resource, connectorType)
			input := "SELECT COUNT(*) AS row_count, COUNT(CASE WHEN `a` IS NOT NULL AND `b` IS NOT NULL THEN 1 END) AS keyed_rows, COUNT(DISTINCT CASE WHEN `a` IS NOT NULL AND `b` IS NOT NULL THEN CONCAT_WS(CHAR(31), `a`, `b`) END) AS primary_key_distinct FROM {{orders}}"
			expectSQLPreparationConnector(t, cs, connectorType)
			prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{Query: input, QueryFormat: interfaces.QueryFormatSQL})
			require.NoError(t, err)
			require.NotNil(t, prepared.Query)
			var text string
			var args []any
			if connectorType == "postgresql" {
				text, args, err = postgresql.ToSql(prepared.Query)
			} else {
				text, args, err = mysql.ToSql(prepared.Query)
			}
			require.NoError(t, err)
			assert.Contains(t, text, "CONCAT_WS(")
			assert.Contains(t, text, "COUNT(DISTINCT CASE WHEN")
			assert.Empty(t, args)
			if connectorType == "postgresql" {
				assert.Contains(t, text, "CAST(31 AS BIGINT)")
			} else {
				assert.Contains(t, text, "CHAR(31)")
			}
		})
	}
	for _, tc := range []struct{ name, sourceIdentifier string }{
		{"three-part backtick-quoted name", "`ext.catalog`.`sales.eu`.`order.items`"},
		{"two-part double-quoted name", `"sales.eu"."order.items"`},
		{"uppercase double-quoted schema", `"SALES.EU"."order.items"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, rs, cs, _ := mysqlRawServices(t)
			resource := builderTestResource()
			resource.SourceIdentifier = tc.sourceIdentifier
			mysqlRawMetadata(rs, cs, resource, "test-table")
			expectSQLPreparationConnector(t, cs, "test-table")
			prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{
				Query: "SELECT a.id FROM {{ orders }} a WHERE a.id>1 ORDER BY a.id LIMIT 3", QueryFormat: interfaces.QueryFormatSQL,
			})
			require.NoError(t, err)
			require.NotNil(t, prepared.Query)
			tables := sqlBuilderTables(prepared.Query)
			require.Len(t, tables, 1)
			assert.Equal(t, tc.sourceIdentifier, tables[0].SourceIdentifier)
			assert.Equal(t, "a", tables[0].Alias)
		})
	}

	t.Run("star grouping positions follow the expanded public schema", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SourceIdentifier = `"public"."orders"`
		mysqlRawMetadata(rs, cs, resource, "postgresql")
		expectSQLPreparationConnector(t, cs, "postgresql")
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{Query: "SELECT o.*,COUNT(*) AS n FROM {{orders}} o GROUP BY 1,2", QueryFormat: interfaces.QueryFormatSQL})
		require.NoError(t, err)
		text, args, err := postgresql.ToSql(prepared.Query)
		require.NoError(t, err)
		assert.Equal(t, `SELECT "o"."id", "o"."created", COUNT(*) AS "n" FROM "public"."orders" AS "o" GROUP BY 1, 2`, text)
		assert.Empty(t, args)
	})

	t.Run("PG binds spaced MySQL placeholders with Builder", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SourceIdentifier = `"public"."orders"`
		mysqlRawMetadata(rs, cs, resource, "postgresql")
		expectSQLPreparationConnector(t, cs, "postgresql")
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{Query: "SELECT '{{ orders }}' AS label FROM {{ \torders\r\n }} a JOIN {{orders}} b ON a.id=b.id /* {{orders}} */", QueryFormat: interfaces.QueryFormatSQL})
		require.NoError(t, err)
		require.NotNil(t, prepared.Query)
		text, args, err := postgresql.ToSql(prepared.Query)
		require.NoError(t, err)
		assert.Equal(t, `SELECT '{{ orders }}' AS "label" FROM "public"."orders" AS "a" INNER JOIN "public"."orders" AS "b" ON ("a"."id" = "b"."id")`, text)
		assert.Empty(t, args)
		assert.Equal(t, []string{"orders"}, sqlResourceIDs(prepared.Resources))
	})
	t.Run("unsupported CTE stops before resource lookup", func(t *testing.T) {
		svc, _, _, _ := mysqlRawServices(t)

		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{Query: "WITH r AS (SELECT * FROM {{ orders }}) SELECT * FROM r", QueryFormat: interfaces.QueryFormatSQL})
		assert.Nil(t, prepared)
		assertHTTPError(t, err, http.StatusBadRequest)
	})

	t.Run("preserves bracket-quoted source identifiers in Unicode queries", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SourceIdentifier = "[Sales.eu].[ord]]ers]"
		resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{Name: "name", Type: interfaces.DataType_String})
		mysqlRawMetadata(rs, cs, resource, "test-table")
		expectSQLPreparationConnector(t, cs, "test-table")
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{Query: "SELECT id FROM {{orders}} WHERE id=1 AND name='刘🙂备' ORDER BY id LIMIT 3", QueryFormat: interfaces.QueryFormatSQL})
		require.NoError(t, err)
		require.NotNil(t, prepared.Query)
		assert.Equal(t, "[Sales.eu].[ord]]ers]", prepared.Query.FromPart.(*sb.Table).SourceIdentifier)
	})

	for _, sql := range []string{
		"SELECT * FROM public.orders /* {{resource-1}} */",
		"SELECT * FROM public.orders -- {{resource-1}}\n",
		"SELECT '{{resource-1}}' FROM public.orders",
	} {
		t.Run("rejects placeholder outside table reference: "+sql, func(t *testing.T) {
			svc := &rawQueryService{}

			_, err := svc.prepareSQLQuery(context.Background(), &interfaces.RawQueryRequest{
				Query:       sql,
				QueryFormat: interfaces.QueryFormatSQL,
			})
			assertHTTPError(t, err, http.StatusBadRequest)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Contains(t, httpErr.ErrorDetails, "invalid SQL syntax")
		})
	}
	t.Run("unsupported TOP clause stops before resource lookup", func(t *testing.T) {
		svc, _, _, _ := mysqlRawServices(t)

		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{Query: "SELECT TOP (3) id FROM {{orders}}", QueryFormat: interfaces.QueryFormatSQL})
		assert.Nil(t, prepared)
		assertHTTPError(t, err, http.StatusBadRequest)
	})
}

func TestSQLBuilderTables(t *testing.T) {
	first := &sb.Table{ResourceID: "orders", Alias: "a"}
	repeated := &sb.Table{ResourceID: "orders", Alias: "b"}
	archive := &sb.Table{ResourceID: "archive"}
	joined := &sb.Table{ResourceID: "customers"}
	query := sb.UnionQuery(
		sb.Select(&sb.Star{}).From(&sb.JoinedTable{From: first, Joins: []sb.Join{{Source: joined}}}),
		sb.Select(&sb.Star{}).FromSelect(sb.UnionQuery(sb.Select(&sb.Star{}).From(archive), sb.Select(&sb.Star{}).From(repeated), true), "nested"), false)

	assert.Equal(t, []*sb.Table{first, joined, archive, repeated}, sqlBuilderTables(query))
	assert.Nil(t, sqlBuilderTables(&sb.Literal{Value: "not a source"}))
}

func TestQueryExecutionContext(t *testing.T) {
	t.Run("sets deadline for positive timeout", func(t *testing.T) {
		ctx, cancel := queryExecutionContext(context.Background(), 1)
		defer cancel()
		_, ok := ctx.Deadline()
		assert.True(t, ok)
	})
	t.Run("does not set deadline for zero timeout", func(t *testing.T) {
		ctx, cancel := queryExecutionContext(context.Background(), 0)
		defer cancel()
		_, ok := ctx.Deadline()
		assert.False(t, ok)
	})
}

func TestRawQueryServiceExecuteInitialSQLQuery(t *testing.T) {
	t.Run("propagates query timeout to validation", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockRS := vmock.NewMockResourceService(ctrl)
		svc := &rawQueryService{rs: mockRS}

		sawDeadline := false
		mockRS.EXPECT().GetAuthorizedResources(gomock.Any(), []string{"resource-1"}, interfaces.OPERATION_TYPE_QUERY_DATA).DoAndReturn(func(ctx context.Context, _ []string, _ string) (map[string]*interfaces.Resource, error) {
			deadline, ok := ctx.Deadline()
			remaining := time.Until(deadline)
			sawDeadline = ok && remaining > 0 && remaining <= time.Second
			return nil, errors.New("metadata unavailable")
		})

		_, err := svc.executeInitialSQLQuery(context.Background(), &interfaces.RawQueryRequest{
			Query:           "SELECT * FROM {{resource-1}}",
			QueryFormat:     interfaces.QueryFormatSQL,
			QueryTimeoutSec: 1,
			Paging:          interfaces.PagingRequest{Limit: 1},
		})
		require.Error(t, err)
		assert.True(t, sawDeadline)
	})
}

func TestValidateCursorResourceBinding(t *testing.T) {
	t.Run("validates resource identity and update time", func(t *testing.T) {
		previousManager := rawQueryCursorSessions
		rawQueryCursorSessions = query_control.NewCursorSessionManager(10, 9)
		t.Cleanup(func() {
			rawQueryCursorSessions.CloseIdleSessions()
			rawQueryCursorSessions = previousManager
		})
		rawSession, err := rawQueryCursorSessions.Create(cursorTestContext(t.Context(), "account-1"), "catalog-1", []string{"logic-1"}, 1, 60, 60)
		require.NoError(t, err)
		err = rawQueryCursorSessions.ValidateCursorResourceBinding(context.Background(), rawSession, "logic-1", 0)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		require.NoError(t, rawQueryCursorSessions.ValidateCursorResourceBinding(context.Background(), rawSession, "", 0))

		session, err := rawQueryCursorSessions.Create(cursorTestContext(t.Context(), "account-1"), "catalog-1", []string{"logic-1"}, 1, 60, 60)
		require.NoError(t, err)
		session.EntryPoint = interfaces.CursorEntryPointResourceData
		session.ResourceStates["logic-1"] = interfaces.CursorResourceState{UpdateTime: 10}
		session.ResourceStates["source-1"] = interfaces.CursorResourceState{UpdateTime: 10}
		require.NoError(t, rawQueryCursorSessions.ValidateCursorResourceBinding(context.Background(), session, "logic-1", 10))
		assertHTTPError(t, rawQueryCursorSessions.ValidateCursorResourceBinding(context.Background(), session, "source-1", 10), http.StatusConflict)
		assertHTTPError(t, rawQueryCursorSessions.ValidateCursorResourceBinding(context.Background(), session, "", 0), http.StatusConflict)

		err = rawQueryCursorSessions.ValidateCursorResourceBinding(context.Background(), session, "logic-2", 10)
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		_ = retainedCursor(t, cursorTestContext(t.Context(), "account-1"), session.ID)

		err = rawQueryCursorSessions.ValidateCursorResourceBinding(context.Background(), session, "logic-1", 11)
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		assertCursorUnavailable(t, cursorTestContext(t.Context(), "account-1"), session.ID)
	})
}

func TestRawQueryServiceExecuteCursorContinuation(t *testing.T) {
	t.Run("discards a DSL cursor without a PIT", func(t *testing.T) {
		ctx := cursorTestContext(t.Context(), "account-1")
		manager := query_control.NewCursorSessionManager(10, 9)
		previousManager := rawQueryCursorSessions
		rawQueryCursorSessions = manager
		t.Cleanup(func() {
			manager.CloseIdleSessions()
			rawQueryCursorSessions = previousManager
		})
		session, err := manager.Create(ctx, "catalog-1", []string{"resource-1"}, 1, 60, 0)
		require.NoError(t, err)
		session.QueryFormat = interfaces.QueryFormatDSL

		result, err := (&rawQueryService{}).executeCursorContinuation(ctx, &interfaces.RawQueryRequest{
			Paging: interfaces.PagingRequest{Cursor: session.ID},
		})
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusNotFound)
		assert.Zero(t, manager.ActiveCount())
	})

	t.Run("rejects concurrent continuation", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		indexConnector := vmock.NewMockIndexConnector(ctrl)
		expectIndexConnectorClose(indexConnector)
		stream := vmock.NewMockQueryPageSession(ctrl)
		stream.EXPECT().Close().Return(nil)
		mockCS := vmock.NewMockCatalogService(ctrl)
		mockRS := vmock.NewMockResourceService(ctrl)
		manager := query_control.NewCursorSessionManager(10, 9)
		previousManager := rawQueryCursorSessions
		rawQueryCursorSessions = manager
		t.Cleanup(func() {
			rawQueryCursorSessions.CloseIdleSessions()
			rawQueryCursorSessions = previousManager
		})

		session, err := manager.Create(cursorTestContext(t.Context(), "account-1"), "catalog-1", []string{"resource-1"}, 1, 60, 0)
		require.NoError(t, err)
		session.QueryFormat = interfaces.QueryFormatDSL
		session.ReadSession = stream
		session.ReadConnector = indexConnector
		session.ReadIndexName = "events"
		session.ConnectorType = "opensearch"

		resource := &interfaces.Resource{
			EntityMetadata:   interfaces.EntityMetadata{ID: "resource-1"},
			Enabled:          true,
			CatalogID:        "catalog-1",
			Status:           interfaces.ResourceStatusActive,
			SourceIdentifier: "events",
			SchemaDefinition: []*interfaces.Property{{Name: "id"}},
		}
		catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true, ConnectorType: "opensearch"}
		expectRawQueryResources(mockRS, []string{"resource-1"}, resource)
		mockCF := vmock.NewMockConnectorFactory(ctrl)
		gomock.InOrder(
			mockCS.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", false).Return(catalog, nil),
			mockCF.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
			mockCS.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil),
		)

		started := make(chan struct{})
		finish := make(chan struct{})
		stream.EXPECT().ReadPage(gomock.Any(), 1).
			DoAndReturn(func(context.Context, int) (*interfaces.QueryPage, error) {
				close(started)
				<-finish
				return &interfaces.QueryPage{Entries: []map[string]any{}}, nil
			})

		svc := &rawQueryService{cs: mockCS, rs: mockRS, cf: mockCF}

		ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY, cursorTestAccount("account-1"))
		req := &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Cursor: session.ID}}
		firstErr := make(chan error, 1)
		go func() {
			defer close(firstErr)
			_, err := svc.executeCursorContinuation(ctx, req)
			firstErr <- err
		}()
		select {
		case <-started:
		case err := <-firstErr:
			t.Fatalf("the first request exited before reading the page: %v", err)
		}

		_, err = svc.executeCursorContinuation(ctx, req)
		close(finish)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Query_CursorInUse, httpErr.ErrorCode)
		err, completed := <-firstErr
		require.True(t, completed, "the first request did not return a result")
		require.NoError(t, err)
		_, err = manager.Acquire(cursorTestContext(t.Context(), "account-1"), session.ID)
		assertHTTPError(t, err, http.StatusNotFound)
	})
}

func TestRawQueryServiceCheckSameDataSource(t *testing.T) {
	t.Run("raw query service check same data source", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		cs := vmock.NewMockCatalogService(ctrl)
		rs := vmock.NewMockResourceService(ctrl)
		svc := &rawQueryService{cs: cs, rs: rs}

		resources := []*interfaces.Resource{
			{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "catalog-1", Enabled: true, Status: interfaces.ResourceStatusActive, SchemaDefinition: []*interfaces.Property{{Name: "id"}}},
			{EntityMetadata: interfaces.EntityMetadata{ID: "r2"}, CatalogID: "catalog-1", Enabled: true, Status: interfaces.ResourceStatusDeprecated, SchemaDefinition: []*interfaces.Property{{Name: "id"}}},
		}
		expectRawQueryResources(rs, []string{"r1", "r2"}, resources...)
		cs.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", false).Return(&interfaces.Catalog{
			EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"},
			Enabled:        true,
		}, nil)

		catalog, loaded, warnings, err := svc.checkSameDataSource(context.Background(), []string{"r1", "r2"})

		require.NoError(t, err)
		assert.Equal(t, "catalog-1", catalog.ID)
		assert.Equal(t, resources, loaded)
		assert.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "r2")
	})

	t.Run("rejects no ids", func(t *testing.T) {
		svc := &rawQueryService{}

		catalog, _, warnings, err := svc.checkSameDataSource(context.Background(), nil)

		require.Error(t, err)
		assert.Nil(t, catalog)
		assert.Nil(t, warnings)
		assert.ErrorContains(t, err, "no resource ids")
	})

	t.Run("rejects missing resource", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		svc := &rawQueryService{rs: rs}
		expectRawQueryResources(rs, []string{"r1", "missing"},
			&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "catalog-1", Enabled: true, Status: interfaces.ResourceStatusActive})

		catalog, _, warnings, err := svc.checkSameDataSource(context.Background(), []string{"r1", "missing"})

		assertHTTPError(t, err, http.StatusNotFound)
		assert.Nil(t, catalog)
		assert.Nil(t, warnings)
	})

	t.Run("rejects multi catalog resources", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		svc := &rawQueryService{rs: rs}
		for range 2 {
			expectRawQueryResources(rs, []string{"r1", "r2"},
				&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "catalog-1", Enabled: true, Status: interfaces.ResourceStatusActive, SchemaDefinition: []*interfaces.Property{{Name: "id"}}},
				&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r2"}, CatalogID: "catalog-2", Enabled: true, Status: interfaces.ResourceStatusActive, SchemaDefinition: []*interfaces.Property{{Name: "id"}}})
		}

		tests := []struct {
			name     string
			language i18n.Language
			detail   string
		}{
			{name: "English", language: i18n.AmericanEnglish, detail: "Cross-catalog queries are not supported."},
			{name: "Chinese", language: i18n.SimplifiedChinese, detail: "暂不支持跨 Catalog 查询。"},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				ctx := i18n.WithLanguage(context.Background(), test.language)
				catalog, _, warnings, err := svc.checkSameDataSource(ctx, []string{"r1", "r2"})

				assertHTTPError(t, err, http.StatusNotImplemented)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, verrors.VegaBackend_Query_MultiCatalogNotSupported, httpErr.ErrorCode)
				assert.Equal(t, test.detail, httpErr.ErrorDetails)
				assert.Nil(t, catalog)
				assert.Nil(t, warnings)
			})
		}
	})
}

func TestEnsureCatalogEnabled(t *testing.T) {
	t.Run("ensure catalog enabled", func(t *testing.T) {
		require.NoError(t, ensureCatalogEnabled(context.Background(), nil))
		require.NoError(t, ensureCatalogEnabled(context.Background(), &interfaces.Catalog{Enabled: true}))

		err := ensureCatalogEnabled(context.Background(), &interfaces.Catalog{Enabled: false})

		assertHTTPError(t, err, http.StatusConflict)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, verrors.VegaBackend_Catalog_IsDisabled, httpErr.ErrorCode)
	})
}

func assertHTTPError(t *testing.T, err error, status int) {
	t.Helper()
	require.Error(t, err)

	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, status, httpErr.HTTPCode)
}

func cursorTestAccount(id string) interfaces.AccountInfo {
	return interfaces.AccountInfo{ID: id, Type: "user"}
}

func cursorTestContext(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, cursorTestAccount(id))
}

func retainedCursor(t *testing.T, ctx context.Context, cursor string) *interfaces.CursorSession {
	t.Helper()
	session, err := rawQueryCursorSessions.Acquire(ctx, cursor)
	require.NoError(t, err)
	rawQueryCursorSessions.Release(session)
	return session
}

func assertCursorUnavailable(t *testing.T, ctx context.Context, cursor string) {
	t.Helper()
	session, err := rawQueryCursorSessions.Acquire(ctx, cursor)
	if err == nil {
		rawQueryCursorSessions.Release(session)
	}
	assertHTTPError(t, err, http.StatusNotFound)
}

func (c *builderConnector) ExecuteSQLBuilder(ctx context.Context, q *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
	return c.run(ctx, q)
}
func (c *sqlCursorConnector) ScanQueryRow(rows *sql.Rows, columns []interfaces.ColumnInfo, options interfaces.QueryRowOptions) (map[string]any, error) {
	if c.scan != nil {
		return c.scan(rows, columns, options)
	}
	return new(mysql.MariaDBConnector).ScanQueryRow(rows, columns, options)
}

func (c *sqlCursorConnector) SupportsReadTransaction() bool { return false }

func (c *sqlCursorConnector) OpenSQLRead(ctx context.Context, query, count *sb.SelectBuilder, timeout time.Duration) (interfaces.QueryPageSession, error) {
	c.query = query
	var countStatement *table.SQLStatement
	if count != nil {
		statement, args, err := mysql.ToSql(count)
		if err != nil {
			return nil, err
		}
		countStatement = &table.SQLStatement{Text: statement, Args: args}
	}
	return table.OpenReadSession(ctx, c, table.SQLStatement{}, countStatement, nil, nil, nil, timeout)
}

func (c *sqlCursorConnector) QueryContext(ctx context.Context, _ *sql.Tx, _ string, _ ...any) (*sql.Rows, error) {
	return c.open(ctx, c.query)
}

func (c *sqlCursorConnector) QueryRowContext(ctx context.Context, _ *sql.Tx, statement string, args ...any) (*sql.Row, error) {
	return c.db.QueryRowContext(ctx, statement, args...), nil
}

func (c *sqlCursorConnector) MapType(_ string) string { return interfaces.DataType_Integer }

func (c *sqlCursorConnector) IsWallClockType(string) bool { return false }

func (c *sqlCursorConnector) ClassifyQueryError(err error) error { return err }

func compileTestContext() context.Context {
	return context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "caller", Type: "user"})
}

func builderTestResource() *interfaces.Resource {
	return &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "orders", Name: "display label"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable,
		Enabled: true, Status: interfaces.ResourceStatusActive, UpdateTime: 11, SourceIdentifier: "`sales.eu`.`order.items`",
		SchemaDefinition: []*interfaces.Property{
			{Name: "id", Type: interfaces.DataType_Integer, OriginalName: "id", OriginalType: "BIGINT"},
			{Name: "created", Type: interfaces.DataType_Datetime, OriginalName: "created", OriginalType: "TIMESTAMP(6)"},
		}}
}

func mysqlRawServices(t *testing.T) (*rawQueryService, *vmock.MockResourceService, *vmock.MockCatalogService, *vmock.MockConnectorFactory) {
	t.Helper()
	ctrl := gomock.NewController(t)
	rs, cs, cf := vmock.NewMockResourceService(ctrl), vmock.NewMockCatalogService(ctrl), vmock.NewMockConnectorFactory(ctrl)
	oldSessions := rawQueryCursorSessions
	rawQueryCursorSessions = query_control.NewCursorSessionManager(10, 9)
	t.Cleanup(func() {
		rawQueryCursorSessions.CloseIdleSessions()
		rawQueryCursorSessions = oldSessions
	})
	return &rawQueryService{rs: rs, cs: cs, cf: cf}, rs, cs, cf
}
func mysqlRawMetadata(rs *vmock.MockResourceService, cs *vmock.MockCatalogService, resource *interfaces.Resource, connectorTypes ...string) {
	connectorType := "mysql"
	if len(connectorTypes) > 0 {
		connectorType = connectorTypes[0]
	}

	expectRawQueryResources(rs, []string{"orders"}, resource)
	catalog := mysqlSQLExecutionTestCatalog(resource.CatalogID)
	catalog.ConnectorType = connectorType
	catalog.UpdateTime = 7
	expectRawSQLCatalog(cs, catalog)
}

func unionRawMetadata(rs *vmock.MockResourceService, cs *vmock.MockCatalogService, resources ...*interfaces.Resource) {
	ids := make([]string, 0, len(resources))
	for _, resource := range resources {
		ids = append(ids, resource.ID)
	}
	expectRawQueryResources(rs, ids, resources...)
	catalog := mysqlSQLExecutionTestCatalog(resources[0].CatalogID)
	catalog.UpdateTime = 7
	expectRawSQLCatalog(cs, catalog)
}

func expectRawSQLCatalog(cs *vmock.MockCatalogService, catalog *interfaces.Catalog) {
	cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
}

func catalogWithConnectorType(connectorType string) gomock.Matcher {
	return gomock.Cond(func(catalog *interfaces.Catalog) bool {
		return catalog != nil && catalog.ConnectorType == connectorType
	})
}

func expectSQLPreparationConnector(t *testing.T, cs *vmock.MockCatalogService, connectorType string) *vmock.MockTableConnector {
	t.Helper()
	connector := vmock.NewMockTableConnector(gomock.NewController(t))
	connector.EXPECT().SQLFunctionReturnType(gomock.Any()).Return(sb.CastType("")).AnyTimes()
	cs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalogWithConnectorType(connectorType)).Return(connector, nil)
	return connector
}

func expectPhysicalSQLCursorReady(rs *vmock.MockResourceService, cs *vmock.MockCatalogService,
	cf *vmock.MockConnectorFactory, connectorType string, resources ...*interfaces.Resource) {
	ids := make([]string, 0, len(resources))
	for _, resource := range resources {
		ids = append(ids, resource.ID)
	}
	expectRawQueryResources(rs, ids, resources...)
	catalog := mysqlSQLExecutionTestCatalog(resources[0].CatalogID)
	catalog.ConnectorType = connectorType
	catalog.UpdateTime = 7
	gomock.InOrder(
		cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil),
		cf.EXPECT().GetConnectorAvailability(connectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
		cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), gomock.Cond(func(snapshot *interfaces.Catalog) bool {
			return snapshot == catalog
		})).Return(catalog, nil),
	)
}

// nativeSQLConnectorMocks 仅替换数据库打开边界，服务、解析器和连接器均执行生产实现。
func nativeSQLConnectorMocks(t *testing.T, cs *vmock.MockCatalogService, connectorType string, count int) []sqlmock.Sqlmock {
	t.Helper()
	dbs := make([]*sql.DB, count)
	mocks := make([]sqlmock.Sqlmock, count)
	for i := range dbs {
		var err error
		dbs[i], mocks[i], err = sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual), sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		mocks[i].ExpectPing()
		if connectorType == "postgresql" {
			mocks[i].ExpectQuery(`SELECT 1 FROM (SELECT ARRAY[1] AS items) AS base JOIN LATERAL generate_subscripts(base.items, 1) AS probe(position) ON true`).WillReturnRows(sqlmock.NewRows([]string{"probe"}).AddRow(1))
			mocks[i].ExpectQuery(`SELECT ordinal_position FROM (SELECT ARRAY[1] AS items) AS base JOIN LATERAL unnest(base.items) WITH ORDINALITY AS probe(value, ordinal_position) ON true`).WillReturnRows(sqlmock.NewRows([]string{"probe"}).AddRow(1))
			mocks[i].ExpectQuery(`SELECT pg_catalog.length(pg_catalog.split_part(CAST(CAST(CAST(0 AS money) AS numeric) AS text), '.', 2))`).WillReturnRows(sqlmock.NewRows([]string{"scale"}).AddRow(2))
		}
	}
	opened := 0
	openNext := func() *sql.DB {
		require.Less(t, opened, len(dbs), "no extra data query or connection may be opened")
		db := dbs[opened]
		opened++
		return db
	}
	var patch *gomonkey.Patches
	if connectorType == "postgresql" {
		patch = gomonkey.ApplyFunc(sql.Open, func(driverName, _ string) (*sql.DB, error) {
			require.Equal(t, "postgres", driverName)
			return openNext(), nil
		})
	} else {
		patch = gomonkey.ApplyFunc(sql.OpenDB, func(connector driver.Connector) *sql.DB {
			require.IsType(t, &mysqldriver.MySQLDriver{}, connector.Driver())
			return openNext()
		})
	}
	t.Cleanup(func() {
		rawQueryCursorSessions.CloseIdleSessions()
		patch.Reset()
		assert.Equal(t, count, opened)
		for i, db := range dbs {
			assert.NoError(t, mocks[i].ExpectationsWereMet())
			_ = db.Close()
		}
	})
	cs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalogWithConnectorType(connectorType)).DoAndReturn(
		func(context.Context, *interfaces.Catalog) (interfaces.TableConnector, error) {
			var instance interfaces.Connector
			var err error
			if connectorType == "postgresql" {
				instance, err = postgresql.NewPostgresqlConnector().New(interfaces.ConnectorConfig{"host": "db.test", "port": 5432, "username": "test", "password": "test-only", "database": "fixture"})
			} else {
				builder := mysql.NewMySQLConnector()
				if connectorType == "mariadb" {
					builder = mysql.NewMariaDBConnector()
				}
				instance, err = builder.New(interfaces.ConnectorConfig{"host": "db.test", "port": 3306, "username": "test", "password": "test-only"})
			}
			require.NoError(t, err)
			return instance.(interfaces.TableConnector), nil
		}).Times(count)
	return mocks
}

func mysqlRawRead(t *testing.T, cs *vmock.MockCatalogService, statement string, args []any, entries []map[string]any, failure error, connectorTypes ...string) {
	t.Helper()
	connectorType := "mysql"
	if len(connectorTypes) > 0 {
		connectorType = connectorTypes[0]
	}

	base := vmock.NewMockTableConnector(gomock.NewController(t))
	base.EXPECT().Close(gomock.Any()).Return(nil)
	cs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalogWithConnectorType(connectorType)).Return(&builderConnector{TableConnector: base, run: func(ctx context.Context, q *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
		text, bound, err := mysql.ToSql(q)
		require.NoError(t, err)
		assert.Equal(t, statement, text)
		assert.Equal(t, args, bound)
		if failure != nil {
			return nil, failure
		}
		return &interfaces.ResourceDataQueryResult{Entries: entries}, nil
	}}, nil)
}

// mysqlRawCursorRows 只允许一次源端查询，返回真实 sql.Rows；续页再次创建连接器会直接使测试失败。
func mysqlRawCursorRows(t *testing.T, cs *vmock.MockCatalogService, statement string, source *sqlmock.Rows, failure error,
	count *sqlCursorCount, connectorTypes ...string) <-chan openedSQLCursor {
	t.Helper()
	connectorType := "mysql"
	if len(connectorTypes) > 0 {
		connectorType = connectorTypes[0]
	}
	connector, opened := newSQLTestCursorConnector(t, connectorType, statement, source, failure, count)
	cs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalogWithConnectorType(connectorType)).Return(connector, nil)
	return opened
}

func newSQLTestCursorConnector(t *testing.T, connectorType, statement string, source *sqlmock.Rows, failure error,
	count *sqlCursorCount) (*sqlCursorConnector, <-chan openedSQLCursor) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	if count != nil {
		mock.ExpectQuery(count.statement).WillReturnRows(sqlmock.NewRows([]string{rawQueryTotalCountColumn}).AddRow(count.total))
	}
	expected := mock.ExpectQuery(statement)
	if failure != nil {
		expected.WillReturnError(failure)
	} else {
		expected.WillReturnRows(source).RowsWillBeClosed()
	}
	mock.ExpectClose()
	t.Cleanup(func() { assert.NoError(t, mock.ExpectationsWereMet()) })
	base := vmock.NewMockTableConnector(gomock.NewController(t))
	base.EXPECT().GetType().Return(connectorType).AnyTimes()
	base.EXPECT().SQLFunctionReturnType(gomock.Any()).Return(sb.CastType("")).AnyTimes()
	base.EXPECT().Close(gomock.Any()).DoAndReturn(func(context.Context) error { return db.Close() })
	opened := make(chan openedSQLCursor, 1)
	connector := &sqlCursorConnector{TableConnector: base, db: db, open: func(ctx context.Context, query *sb.SelectBuilder) (*sql.Rows, error) {
		text, args, err := mysql.ToSql(query)
		require.NoError(t, err)
		assert.Equal(t, statement, text)
		assert.Empty(t, args)
		rows, err := db.QueryContext(ctx, text)
		opened <- openedSQLCursor{ctx: ctx, rows: rows}
		return rows, err
	}}
	// 最后注册的清理先执行：检查 mock 前释放尚未读完的测试会话。
	manager := rawQueryCursorSessions
	t.Cleanup(func() {
		manager.CloseIdleSessions()
	})
	return connector, opened
}

func TestRawQueryServicePrepareSQLBuilderRejectsNonTableCatalog(t *testing.T) {
	for _, tc := range []struct{ name, category string }{
		{name: "index", category: interfaces.ConnectorCategoryIndex},
		{name: "missing category"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, _, _ := mysqlRawServices(t)
			query := sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: "orders"})
			catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog"}, Category: tc.category}
			prepared, err := svc.prepareSQLBuilder(compileTestContext(), query, catalog, []*interfaces.Resource{builderTestResource()}, nil)

			assert.Nil(t, prepared)
			assertHTTPError(t, err, http.StatusBadRequest)
		})
	}
}

func TestRawQueryServiceMySQLSQLBuilder(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	t.Run("date comparison strings remain SQL constants", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		mock := nativeSQLConnectorMocks(t, cs, "mysql", 1)[0]
		mock.ExpectQuery("SELECT `id` FROM `sales.eu`.`order.items` WHERE (`created` BETWEEN CAST('2025-01-01' AS DATE) AND CAST('2025-01-02T12:30:00.123456' AS DATETIME(6))) LIMIT 1").
			WithoutArgs().
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7)).RowsWillBeClosed()
		mock.ExpectClose()

		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL,
			Query:       "SELECT id FROM {{orders}} WHERE created BETWEEN '2025-01-01' AND '2025-01-02 12:30:00.123456'",
			Paging:      interfaces.PagingRequest{Limit: 1},
		})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": int64(7)}}, result.Entries)
	})
	for _, operand := range []string{
		"'2025-02-29'",
		"CAST('2025-02-30' AS DATE)",
		"'2025-01-01T12:34:56.1234567890'",
		"CAST('2025-01-01T12:34:56.1234567890' AS DATETIME)",
	} {
		t.Run("invalid calendar string "+operand, func(t *testing.T) {
			svc, rs, cs, _ := mysqlRawServices(t)
			mysqlRawMetadata(rs, cs, builderTestResource())
			connector := expectSQLPreparationConnector(t, cs, "mysql")
			connector.EXPECT().Close(gomock.Any()).Return(nil)
			_, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
				QueryFormat: interfaces.QueryFormatSQL,
				Query:       "SELECT id FROM {{orders}} WHERE created >= " + operand,
			})
			assertHTTPError(t, err, http.StatusBadRequest)
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, map[string]any{"reason": interfaces.TemporalFormatErrorReason}, failure.Metadata)
		})
	}
	t.Run("offset time predicates bind the same instant for count and page", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		mock := nativeSQLConnectorMocks(t, cs, "mysql", 1)[0]
		base := "SELECT `id` FROM `sales.eu`.`order.items` WHERE (`created` BETWEEN CAST('2025-01-01' AS DATE) AND CAST(? AS DATETIME(6)))"
		instant := time.Date(2025, time.December, 31, 23, 59, 59, 123456789, time.UTC).Local()
		mock.ExpectQuery("SELECT COUNT(*) AS `_raw_query_total_count` FROM (" + base + ") AS `_raw_query_total`").
			WithArgs(instant).
			WillReturnRows(sqlmock.NewRows([]string{rawQueryTotalCountColumn}).AddRow(2)).RowsWillBeClosed()
		mock.ExpectQuery(base + " LIMIT 1").WithArgs(instant).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7)).RowsWillBeClosed()
		mock.ExpectClose()

		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL,
			Query:       "SELECT id FROM {{orders}} WHERE created BETWEEN '2025-01-01' AND ' 2026-01-01T07:59:59.123456789+08:00 '",
			NeedTotal:   true,
			Paging:      interfaces.PagingRequest{Limit: 1},
		})

		require.NoError(t, err)
		require.NotNil(t, result.TotalCount)
		assert.EqualValues(t, 2, *result.TotalCount)
		assert.Equal(t, []map[string]any{{"id": int64(7)}}, result.Entries)
	})
	t.Run("repeated offset expressions refer to the projected parameter", func(t *testing.T) {
		const expr = "CASE WHEN o.created >= '2026-01-02T09:00:00+08:00' THEN 'new' ELSE 'old' END"
		const unqualified = "CASE WHEN created >= '2026-01-02T09:00:00+08:00' THEN 'new' ELSE 'old' END"
		const renderedUnqualified = "CASE WHEN (`created` >= CAST(? AS DATETIME(6))) THEN 'new' ELSE 'old' END"
		const different = "CASE WHEN o.created >= '2026-01-02T10:00:00+08:00' THEN 'new' ELSE 'old' END"
		const rendered = "CASE WHEN (`o`.`created` >= CAST(? AS DATETIME(6))) THEN 'new' ELSE 'old' END"
		const from = " FROM `sales.eu`.`order.items` AS `o`"
		instant := time.Date(2026, time.January, 2, 1, 0, 0, 0, time.UTC).Local()
		for _, tc := range []struct {
			name, query, statement string
			args                   []driver.Value
		}{
			{"group", "SELECT " + expr + " AS bucket, COUNT(*) AS n FROM {{orders}} AS o GROUP BY " + expr,
				"SELECT " + rendered + " AS `bucket`, COUNT(*) AS `n`" + from + " GROUP BY 1", []driver.Value{instant}},
			{"distinct order", "SELECT DISTINCT " + expr + " AS bucket FROM {{orders}} AS o ORDER BY " + expr + " DESC",
				"SELECT DISTINCT " + rendered + " AS `bucket`" + from + " ORDER BY 1 DESC", []driver.Value{instant}},
			{"group resolves unqualified column", "SELECT " + unqualified + " AS bucket, COUNT(*) AS n FROM {{orders}} AS o GROUP BY " + expr,
				"SELECT " + renderedUnqualified + " AS `bucket`, COUNT(*) AS `n`" + from + " GROUP BY 1", []driver.Value{instant}},
			{"distinct order resolves unqualified column", "SELECT DISTINCT " + unqualified + " AS bucket FROM {{orders}} AS o ORDER BY " + unqualified,
				"SELECT DISTINCT " + renderedUnqualified + " AS `bucket`" + from + " ORDER BY 1 ASC", []driver.Value{instant}},

			{"separate bound value", "SELECT " + expr + " AS bucket, COUNT(*) AS n FROM {{orders}} AS o GROUP BY " + expr + ", " + different,
				"SELECT " + rendered + " AS `bucket`, COUNT(*) AS `n`" + from + " GROUP BY 1, " + rendered, []driver.Value{instant, instant.Add(time.Hour)}},
			{"qualifier text inside literal",
				"SELECT " + strings.Replace(unqualified, "'new'", "'`o`.`label`'", 1) + " AS bucket, COUNT(*) AS n FROM {{orders}} AS o GROUP BY " +
					strings.Replace(unqualified, "'new'", "'`o`.`label`'", 1) + ", " + strings.Replace(expr, "'new'", "'`label`'", 1),
				"SELECT " + strings.Replace(renderedUnqualified, "'new'", "'`o`.`label`'", 1) + " AS `bucket`, COUNT(*) AS `n`" + from +
					" GROUP BY 1, " + strings.Replace(rendered, "'new'", "'`label`'", 1), []driver.Value{instant, instant}},
			{"separate joined columns",
				"SELECT " + expr + " AS bucket, COUNT(*) AS n FROM {{orders}} AS o JOIN {{orders}} AS p ON o.id = p.id GROUP BY " +
					expr + ", " + strings.Replace(expr, "o.created", "p.created", 1),
				"SELECT " + rendered + " AS `bucket`, COUNT(*) AS `n`" + from +
					" INNER JOIN `sales.eu`.`order.items` AS `p` ON (`o`.`id` = `p`.`id`) GROUP BY 1, " +
					strings.Replace(rendered, "`o`.`created`", "`p`.`created`", 1), []driver.Value{instant, instant}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				svc, rs, cs, _ := mysqlRawServices(t)
				mysqlRawMetadata(rs, cs, builderTestResource())
				mock := nativeSQLConnectorMocks(t, cs, "mysql", 1)[0]
				rows := sqlmock.NewRows([]string{"bucket"}).AddRow("new")
				if strings.Contains(tc.query, "COUNT(*)") {
					rows = sqlmock.NewRows([]string{"bucket", "n"}).AddRow("new", 1)
				}
				mock.ExpectQuery(tc.statement + " LIMIT 1").WithArgs(tc.args...).WillReturnRows(rows).RowsWillBeClosed()
				mock.ExpectClose()
				result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
					QueryFormat: interfaces.QueryFormatSQL, Query: tc.query, Paging: interfaces.PagingRequest{Limit: 1},
				})
				require.NoError(t, err)
				require.Len(t, result.Entries, 1)
				assert.Equal(t, "new", result.Entries[0]["bucket"])
			})
		}
	})
	for _, tc := range []struct{ name, operand string }{
		{"compact date", "'20240101'"},
		{"compact date in an explicit CAST", "CAST('20240101' AS DATE)"},
	} {
		t.Run(tc.name+" is sent to the source", func(t *testing.T) {
			svc, rs, cs, _ := mysqlRawServices(t)
			mysqlRawMetadata(rs, cs, builderTestResource())
			mock := nativeSQLConnectorMocks(t, cs, "mysql", 1)[0]
			mock.ExpectQuery("SELECT `id` FROM `sales.eu`.`order.items` WHERE (`created` >= " + tc.operand + ") LIMIT 1").
				WithoutArgs().WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7)).RowsWillBeClosed()
			mock.ExpectClose()

			result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
				QueryFormat: interfaces.QueryFormatSQL,
				Query:       "SELECT id FROM {{orders}} WHERE created >= " + tc.operand,
				Paging:      interfaces.PagingRequest{Limit: 1},
			})

			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"id": int64(7)}}, result.Entries)
		})
	}
	t.Run("source timestamp rejection gives a caller-safe 400", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		mock := nativeSQLConnectorMocks(t, cs, "mysql", 1)[0]
		mock.ExpectQuery("SELECT `id` FROM `sales.eu`.`order.items` WHERE (`created` >= CAST('2025-01-01T12:34:56.123456789' AS DATETIME(6))) LIMIT 1").
			WithoutArgs().
			WillReturnError(&mysqldriver.MySQLError{Number: 1299, Message: "private source detail"})
		mock.ExpectClose()

		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL,
			Query:       "SELECT id FROM {{orders}} WHERE created >= '2025-01-01T12:34:56.123456789'",
			Paging:      interfaces.PagingRequest{Limit: 1},
		})

		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusBadRequest)
		var failure *httperrors.HTTPError
		require.ErrorAs(t, err, &failure)
		assert.Contains(t, failure.ErrorDetails, "fractional digits")
		assert.NotContains(t, failure.ErrorDetails, "private source detail")
		assert.Equal(t, map[string]any{"reason": interfaces.TemporalFormatErrorReason}, failure.Metadata)
	})
	t.Run("UNION ALL counts the logical result and pages only the compound root", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		orders, archive := builderTestResource(), builderTestResource()
		archive.ID, archive.SourceIdentifier = "archive", "`archive`"
		unionRawMetadata(rs, cs, orders, archive)
		base := "SELECT * FROM (SELECT * FROM (SELECT `id` FROM `sales.eu`.`order.items` ORDER BY `id` ASC LIMIT 2) AS `_union_left` UNION ALL SELECT * FROM (SELECT `id` FROM `archive` LIMIT 3) AS `_union_right`) AS `_union_result` ORDER BY `id` ASC"
		mock := nativeSQLConnectorMocks(t, cs, "mysql", 1)[0]
		mock.ExpectQuery("SELECT COUNT(*) AS `_raw_query_total_count` FROM (" + base + " LIMIT 4 OFFSET 1) AS `_raw_query_total`").
			WithoutArgs().WillReturnRows(sqlmock.NewRows([]string{rawQueryTotalCountColumn}).AddRow(4)).RowsWillBeClosed()
		mock.ExpectQuery(base + " LIMIT 2 OFFSET 2").
			WithoutArgs().WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(3).AddRow(3)).RowsWillBeClosed()
		mock.ExpectClose()

		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
			Query:     "(SELECT id FROM {{orders}} ORDER BY id LIMIT 2) UNION ALL (SELECT id FROM {{archive}} LIMIT 3) ORDER BY id LIMIT 4 OFFSET 1",
			NeedTotal: true, Paging: interfaces.PagingRequest{Limit: 2, Offset: 1}})

		require.NoError(t, err)
		require.NotNil(t, result.TotalCount)
		assert.EqualValues(t, 4, *result.TotalCount)
		assert.Equal(t, []string{"orders", "archive"}, result.ResourceIDs)
		assert.Equal(t, []map[string]any{{"id": int64(3)}, {"id": int64(3)}}, result.Entries)
		assert.Nil(t, result.Paging.NextCursor)
	})
	t.Run("UNION reuses one resource authorization and renders duplicate elimination", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		mysqlRawRead(t, cs, "SELECT * FROM (SELECT `id` FROM `sales.eu`.`order.items` UNION SELECT `id` FROM `sales.eu`.`order.items`) AS `_union_result` LIMIT 2", nil,
			[]map[string]any{{"id": 1}}, nil)

		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
			Query: "SELECT id FROM {{orders}} UNION DISTINCT SELECT id FROM {{orders}}", Paging: interfaces.PagingRequest{Limit: 2}})

		require.NoError(t, err)
		assert.Equal(t, []string{"orders"}, result.ResourceIDs)
		assert.Equal(t, []map[string]any{{"id": 1}}, result.Entries)
	})
	for _, window := range []struct {
		name, suffix, expected string
		offset                 int
	}{
		{"zero logical limit", " LIMIT 0", " LIMIT 0", 0},
		{"API offset beyond logical limit", " LIMIT 3 OFFSET 1", " LIMIT 0 OFFSET 5", 4},
	} {
		t.Run("UNION "+window.name+" preserves the empty compound window", func(t *testing.T) {
			svc, rs, cs, _ := mysqlRawServices(t)
			mysqlRawMetadata(rs, cs, builderTestResource())
			base := "SELECT * FROM (SELECT `id` FROM `sales.eu`.`order.items` UNION ALL SELECT `id` FROM `sales.eu`.`order.items`) AS `_union_result`"
			mysqlRawRead(t, cs, base+window.expected, nil, []map[string]any{}, nil)

			result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
				Query:  "SELECT id FROM {{orders}} UNION ALL SELECT id FROM {{orders}}" + window.suffix,
				Paging: interfaces.PagingRequest{Limit: 2, Offset: window.offset}})

			require.NoError(t, err)
			assert.Empty(t, result.Entries)
			assert.Nil(t, result.Paging.NextCursor)
		})
	}
	t.Run("UNION cursor retains one Rows over all branches and counts once", func(t *testing.T) {
		svc, rs, cs, cf := mysqlRawServices(t)
		orders, archive := builderTestResource(), builderTestResource()
		archive.ID, archive.SourceIdentifier, archive.UpdateTime = "archive", "`archive`", 19
		unionRawMetadata(rs, cs, orders, archive)
		statement := "SELECT * FROM (SELECT `id` FROM `sales.eu`.`order.items` UNION ALL SELECT `id` FROM `archive`) AS `_union_result` ORDER BY `id` ASC LIMIT 4 OFFSET 1"
		count := &sqlCursorCount{"SELECT COUNT(*) AS `_raw_query_total_count` FROM (" + statement + ") AS `_raw_query_total`", 4}
		openedContexts := mysqlRawCursorRows(t, cs, statement,
			sqlmock.NewRows([]string{"id"}).AddRow(2).AddRow(2).AddRow(3).AddRow(4), nil, count)

		first, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
			Query:     "SELECT id FROM {{orders}} UNION ALL SELECT id FROM {{archive}} ORDER BY id LIMIT 4 OFFSET 1",
			NeedTotal: true, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2}})

		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": int64(2)}, {"id": int64(2)}}, first.Entries)
		require.NotNil(t, first.Paging.NextCursor)
		token := *first.Paging.NextCursor
		session := retainedCursor(t, compileTestContext(), token)
		assert.Equal(t, map[string]interfaces.CursorResourceState{
			"orders":  {UpdateTime: 11, Category: interfaces.ResourceCategoryTable},
			"archive": {UpdateTime: 19, Category: interfaces.ResourceCategoryTable},
		}, session.ResourceStates)
		assert.Equal(t, []string{"orders", "archive"}, session.RequestedResourceIDs)
		retainedReadSession := session.ReadSession
		require.NotNil(t, retainedReadSession)
		expectPhysicalSQLCursorReady(rs, cs, cf, "mysql", orders, archive)

		second, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})

		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": int64(3)}, {"id": int64(4)}}, second.Entries)
		assert.Nil(t, second.Paging.NextCursor)
		require.NotNil(t, second.TotalCount)
		assert.EqualValues(t, 4, *second.TotalCount)
		assert.Same(t, retainedReadSession, session.ReadSession)
		assert.EqualValues(t, 4, *session.SQLQuery.LimitPart)
		assert.EqualValues(t, 1, session.SQLQuery.OffsetPart)
		assert.Zero(t, rawQueryCursorSessions.ActiveCount())
		assert.ErrorIs(t, (<-openedContexts).ctx.Err(), context.Canceled)
	})
	t.Run("UNION explicit cursor close releases the complete result", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		statement := "SELECT * FROM (SELECT `id` FROM `sales.eu`.`order.items` UNION ALL SELECT `id` FROM `sales.eu`.`order.items`) AS `_union_result`"
		openedContexts := mysqlRawCursorRows(t, cs, statement, sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).AddRow(3), nil, nil)
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
			Query: "SELECT id FROM {{orders}} UNION ALL SELECT id FROM {{orders}}", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2}})
		require.NoError(t, err)
		require.NotNil(t, result.Paging.NextCursor)
		token := *result.Paging.NextCursor
		opened := <-openedContexts

		require.NoError(t, rawQueryCursorSessions.CloseCursorSession(compileTestContext(), token))

		assert.Zero(t, rawQueryCursorSessions.ActiveCount())
		assert.ErrorIs(t, opened.ctx.Err(), context.Canceled)
		assert.Error(t, opened.rows.Scan(new(any)))
	})
	for _, cause := range []string{"column_count", "type_mismatch"} {
		t.Run("UNION source "+cause+" failure is sanitized and releases initial cursor", func(t *testing.T) {
			svc, rs, cs, _ := mysqlRawServices(t)
			mysqlRawMetadata(rs, cs, builderTestResource())
			if cause == "column_count" {
				connector := expectSQLPreparationConnector(t, cs, "mysql")
				connector.EXPECT().Close(gomock.Any()).Return(nil)
			} else {
				statement := "SELECT * FROM (SELECT `id` FROM `sales.eu`.`order.items` UNION SELECT `id` FROM `sales.eu`.`order.items`) AS `_union_result`"
				mysqlRawCursorRows(t, cs, statement, nil,
					interfaces.NewSourceQueryInvalidParameterError(interfaces.SourceQueryInvalidParameterReason(cause), errors.New("private source schema and column details")), nil)
			}
			query := "SELECT id FROM {{orders}} UNION SELECT id FROM {{orders}}"
			if cause == "column_count" {
				query = "SELECT * FROM {{orders}} UNION SELECT id FROM {{orders}}"
			}

			result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
				Query: query, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2}})

			assert.Nil(t, result)
			assertHTTPError(t, err, http.StatusBadRequest)
			assert.NotContains(t, err.Error(), "private source schema")
			assert.Zero(t, rawQueryCursorSessions.ActiveCount())
		})
	}
	t.Run("single page and total preserve logical limit and constants", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		base := "SELECT `a`.`id` FROM `sales.eu`.`order.items` AS `a` WHERE (`a`.`id` > 1) ORDER BY `a`.`id` ASC LIMIT 5 OFFSET 2"
		mock := nativeSQLConnectorMocks(t, cs, "mysql", 1)[0]
		mock.ExpectQuery("SELECT COUNT(*) AS `_raw_query_total_count` FROM (" + base + ") AS `_raw_query_total`").
			WithoutArgs().WillReturnRows(sqlmock.NewRows([]string{rawQueryTotalCountColumn}).AddRow(5)).RowsWillBeClosed()
		mock.ExpectQuery("SELECT `a`.`id` FROM `sales.eu`.`order.items` AS `a` WHERE (`a`.`id` > 1) ORDER BY `a`.`id` ASC LIMIT 2 OFFSET 3").
			WithoutArgs().WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(4).AddRow(5)).RowsWillBeClosed()
		mock.ExpectClose()
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT a.id FROM {{ orders }} a WHERE a.id>1 ORDER BY a.id LIMIT 5 OFFSET 2", NeedTotal: true, Paging: interfaces.PagingRequest{Limit: 2, Offset: 1}})
		require.NoError(t, err)
		require.NotNil(t, result.TotalCount)
		assert.EqualValues(t, 5, *result.TotalCount)
		assert.Equal(t, []string{"orders"}, result.ResourceIDs)
		assert.Len(t, result.Entries, 2)
		require.NotNil(t, result.Paging)
		assert.Nil(t, result.Paging.NextCursor)
	})
	t.Run("self join authorizes once and expands public wildcard fields", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		mysqlRawRead(t, cs, "SELECT `a`.`id`, `a`.`created`, `b`.`id` AS `other_id` FROM `sales.eu`.`order.items` AS `a` INNER JOIN `sales.eu`.`order.items` AS `b` ON (`a`.`id` = `b`.`id`) LIMIT 2", nil, []map[string]any{{"id": 1, "other_id": 1}}, nil)
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT a.*,b.id AS other_id FROM {{orders}} a JOIN {{orders}} b ON a.id=b.id", Paging: interfaces.PagingRequest{Limit: 2}})
		require.NoError(t, err)
		assert.Equal(t, []string{"orders"}, result.ResourceIDs)
		assert.Equal(t, []map[string]any{{"id": 1, "other_id": 1}}, result.Entries)
	})
	t.Run("subquery keeps its own limit through the production preparation path", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		mysqlRawRead(t, cs, "SELECT `q`.`public_id` FROM (SELECT `id` AS `public_id` FROM `sales.eu`.`order.items` LIMIT 1) AS `q` LIMIT 2", nil, []map[string]any{{"public_id": 1}}, nil)
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT q.public_id FROM (SELECT id AS public_id FROM {{orders}} LIMIT 1) q", Paging: interfaces.PagingRequest{Limit: 2}})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"public_id": 1}}, result.Entries)
	})

	t.Run("strings and comments do not become resource bindings", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		mysqlRawRead(t, cs, "SELECT '{{hidden}}' AS `label` FROM `sales.eu`.`order.items` WHERE (`id` = 1) LIMIT 2", nil, []map[string]any{{"label": "{{hidden}}"}}, nil)
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT '{{hidden}}' AS label FROM {{orders}} WHERE id=1 /* {{ignored}} */", Paging: interfaces.PagingRequest{Limit: 2}})
		require.NoError(t, err)
		assert.Nil(t, result.TotalCount)
		assert.Equal(t, []string{"orders"}, result.ResourceIDs)
	})
	t.Run("cursor with a source-time predicate retains one Rows and counts once", func(t *testing.T) {
		svc, rs, cs, cf := mysqlRawServices(t)
		resource := builderTestResource()
		mysqlRawMetadata(rs, cs, resource)
		statement := "SELECT `id` FROM `sales.eu`.`order.items` WHERE (`created` <= NOW(6)) ORDER BY `id` ASC LIMIT 5"
		count := &sqlCursorCount{"SELECT COUNT(*) AS `_raw_query_total_count` FROM (" + statement + ") AS `_raw_query_total`", 5}
		openedContexts := mysqlRawCursorRows(t, cs, statement, sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).AddRow(3).AddRow(4).AddRow(5), nil, count)
		firstCtx, cancelFirst := context.WithCancel(compileTestContext())
		defer cancelFirst()
		result, err := svc.Execute(firstCtx, &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}} WHERE created <= NOW(6) ORDER BY id LIMIT 5", NeedTotal: true, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2}})
		require.NoError(t, err)
		require.NotNil(t, result.Paging.NextCursor)
		token := *result.Paging.NextCursor
		cancelFirst()
		opened := <-openedContexts
		assert.NoError(t, opened.ctx.Err())
		assert.Equal(t, []map[string]any{{"id": int64(1)}, {"id": int64(2)}}, result.Entries)
		session, err := rawQueryCursorSessions.Acquire(compileTestContext(), token)
		require.NoError(t, err)
		retainedReadSession := session.ReadSession
		require.NotNil(t, retainedReadSession)
		var prefetchedID int64
		require.NoError(t, opened.rows.Scan(&prefetchedID))
		assert.EqualValues(t, 3, prefetchedID)
		require.NotNil(t, session.SQLQuery)
		assert.EqualValues(t, 5, *session.SQLQuery.LimitPart)
		assert.Zero(t, session.SQLQuery.OffsetPart)
		rawQueryCursorSessions.Release(session)
		expectPhysicalSQLCursorReady(rs, cs, cf, "mysql", resource)
		result, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
		require.NoError(t, err)
		assert.Len(t, result.Entries, 2)
		assert.Equal(t, token, *result.Paging.NextCursor)
		expectPhysicalSQLCursorReady(rs, cs, cf, "mysql", resource)
		assert.Same(t, retainedReadSession, session.ReadSession)
		assert.Equal(t, []map[string]any{{"id": int64(3)}, {"id": int64(4)}}, result.Entries)
		result, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
		require.NoError(t, err)
		assert.Nil(t, result.Paging.NextCursor)
		require.NotNil(t, result.TotalCount)
		assert.EqualValues(t, 5, *result.TotalCount)
		assert.Equal(t, []map[string]any{{"id": int64(5)}}, result.Entries)
		assert.EqualValues(t, 5, *session.SQLQuery.LimitPart)
		assert.Zero(t, session.SQLQuery.OffsetPart)
		assertCursorUnavailable(t, compileTestContext(), token)
	})
	for _, sql := range []string{"SELECT SLEEP(1) FROM {{orders}}", "SELECT custom_udf(id) FROM {{orders}}", "SELECT * FROM {{orders}}; DELETE FROM {{orders}}", "SELECT * FROM {{orders}} JOIN hidden_table ON 1=1", "SELECT * FROM {{orders}} FOR UPDATE", "WITH t AS (SELECT * FROM {{orders}}) SELECT * FROM t"} {
		t.Run("reject before connector: "+sql, func(t *testing.T) {
			svc, _, _, _ := mysqlRawServices(t)

			result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: sql})
			assert.Nil(t, result)
			assertHTTPError(t, err, http.StatusBadRequest)
		})
	}
	t.Run("unavailable View expansion is not bypassed", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		resource := builderTestResource()
		resource.Category = interfaces.ResourceCategoryLogicalView
		withoutLogicalViewService(t)
		expectRawQueryResources(rs, []string{resource.ID}, resource)
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT * FROM {{orders}}"})
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusBadRequest)
	})
	t.Run("permission denial stops before reading metadata", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		denial := httperrors.NewHTTPError(compileTestContext(), http.StatusForbidden, httperrors.PublicError_Forbidden)
		rs.EXPECT().GetAuthorizedResources(gomock.Any(), []string{"orders"}, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, denial)
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT * FROM {{orders}}"})
		assert.Nil(t, result)
		assert.ErrorIs(t, err, denial)
	})
	t.Run("initial cursor execution failure releases session", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		mysqlRawCursorRows(t, cs, "SELECT `id` FROM `sales.eu`.`order.items`", nil, errors.New("private source error"), nil)
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2}})
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusInternalServerError)
		assert.NotContains(t, err.Error(), "private source error")
		assert.Zero(t, rawQueryCursorSessions.ActiveCount())
	})
}

func TestRawQueryServiceValidateSQLBuilderCursor(t *testing.T) {
	for _, change := range []string{"permission", "resource version", "source identifier", "disabled", "missing", "Catalog"} {
		t.Run("UNION later branch "+change+" invalidates and releases retained Rows", func(t *testing.T) {
			svc, rs, cs, _ := mysqlRawServices(t)
			orders, archive := builderTestResource(), builderTestResource()
			archive.ID, archive.SourceIdentifier, archive.UpdateTime = "archive", "`archive`", 19
			unionRawMetadata(rs, cs, orders, archive)
			statement := "SELECT * FROM (SELECT `id` FROM `sales.eu`.`order.items` UNION ALL SELECT `id` FROM `archive`) AS `_union_result`"
			openedContexts := mysqlRawCursorRows(t, cs, statement, sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).AddRow(3), nil, nil)
			first, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
				Query: "SELECT id FROM {{orders}} UNION ALL SELECT id FROM {{archive}}", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2}})
			require.NoError(t, err)
			require.NotNil(t, first.Paging.NextCursor)
			token := *first.Paging.NextCursor
			session := retainedCursor(t, compileTestContext(), token)
			opened := <-openedContexts
			status := http.StatusConflict
			switch change {
			case "permission":
				status = http.StatusForbidden
				rs.EXPECT().GetAuthorizedResources(gomock.Any(), []string{"orders", "archive"}, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, httperrors.NewHTTPError(compileTestContext(), status, httperrors.PublicError_Forbidden))
			case "missing":
				status = http.StatusNotFound
				expectRawQueryResources(rs, []string{"orders", "archive"}, orders)
			case "disabled":
				archive.Enabled = false
				expectRawQueryResources(rs, []string{"orders", "archive"}, orders, archive)
			case "Catalog":
				status = http.StatusNotImplemented
				archive.CatalogID = "other-catalog"
				expectRawQueryResources(rs, []string{"orders", "archive"}, orders, archive)
			default:
				if change == "resource version" {
					archive.UpdateTime++
				} else {
					archive.SourceIdentifier = "`replacement_archive`"
				}
				expectRawQueryResources(rs, []string{orders.ID, archive.ID}, orders, archive)
				catalog := mysqlSQLExecutionTestCatalog(orders.CatalogID)
				catalog.UpdateTime = 7
				cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
			}

			result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})

			assert.Nil(t, result)
			assertHTTPError(t, err, status)
			assert.Equal(t, 2, session.PageOffset)
			assert.Zero(t, rawQueryCursorSessions.ActiveCount())
			assert.ErrorIs(t, opened.ctx.Err(), context.Canceled)
			assert.Error(t, opened.rows.Scan(new(any)))
		})
	}
	for _, change := range []string{"resource version", "source identifier", "catalog version", "connector type", "permission"} {
		t.Run(change, func(t *testing.T) {
			svc, rs, cs, _ := mysqlRawServices(t)
			resource := builderTestResource()
			mysqlRawMetadata(rs, cs, resource)
			openedCursors := mysqlRawCursorRows(t, cs, "SELECT `id` FROM `sales.eu`.`order.items`", sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).AddRow(3), nil, nil)
			result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2}})
			require.NoError(t, err)
			opened := <-openedCursors
			token := *result.Paging.NextCursor
			session, err := rawQueryCursorSessions.Acquire(compileTestContext(), token)
			require.NoError(t, err)
			rawQueryCursorSessions.Release(session)
			if change == "permission" {
				rs.EXPECT().GetAuthorizedResources(gomock.Any(), []string{"orders"}, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, httperrors.NewHTTPError(compileTestContext(), http.StatusForbidden, httperrors.PublicError_Forbidden))
			} else {
				if change == "resource version" {
					resource.UpdateTime++
				}
				if change == "source identifier" {
					resource.SourceIdentifier = "`other`"
				}
				expectRawQueryResources(rs, []string{"orders"}, resource)
				catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog"}, ConnectorType: "mysql", Enabled: true, UpdateTime: 7}
				if change == "catalog version" {
					catalog.UpdateTime++
				}
				if change == "connector type" {
					catalog.ConnectorType = "postgresql"
				}
				cs.EXPECT().InternalGetByID(gomock.Any(), "catalog", false).Return(catalog, nil)
			}
			result, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
			assert.Nil(t, result)
			code := http.StatusConflict
			if change == "permission" {
				code = http.StatusForbidden
			}
			assertHTTPError(t, err, code)
			assert.Equal(t, 2, session.PageOffset)
			assertCursorUnavailable(t, compileTestContext(), token)
			assert.Error(t, opened.rows.Scan(new(any)))
		})
	}
}

func TestSQLTableConnectorPreparationError(t *testing.T) {
	ctx := compileTestContext()
	t.Run("reports an unregistered connector without its diagnostics", func(t *testing.T) {
		err := sqlTableConnectorPreparationError(ctx, &interfaces.TableConnectorCreationError{
			Err: fmt.Errorf("private connector detail: %w", factory.ErrConnectorUnavailable),
		})
		assertHTTPError(t, err, http.StatusServiceUnavailable)
		assert.NotContains(t, err.Error(), "private connector detail")
	})
	t.Run("hides HTTP errors returned by the connector factory", func(t *testing.T) {
		err := sqlTableConnectorPreparationError(ctx, &interfaces.TableConnectorCreationError{
			Err: httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
				WithErrorDetails("private driver detail"),
		})
		assertHTTPError(t, err, http.StatusInternalServerError)
		assert.NotContains(t, err.Error(), "private driver detail")
	})
}

func TestRawQueryServiceExecuteSQLBuilder(t *testing.T) {
	for _, test := range []struct {
		name    string
		failure error
		status  int
		detail  string
	}{
		{name: "source read forbidden", failure: interfaces.NewSourceReadForbiddenError(errors.New("private source detail")), status: http.StatusForbidden},
		{name: "unknown column", failure: interfaces.NewSourceQueryInvalidParameterError(interfaces.SourceQueryInvalidParameterUnknownColumn, errors.New("private source detail")), status: http.StatusBadRequest, detail: "query references an unknown column"},
		{name: "other source parameter", failure: interfaces.NewSourceQueryInvalidParameterError("type_mismatch", errors.New("private source detail")), status: http.StatusBadRequest, detail: "invalid source query parameter"},
		{name: "source unavailable", failure: errors.New("private source detail"), status: http.StatusInternalServerError, detail: "query execution failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			connector := vmock.NewMockTableConnector(gomock.NewController(t))
			query := sb.Select(&sb.Column{Name: "id"})
			connector.EXPECT().ExecuteSQLBuilder(gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, got *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
					assert.Same(t, query, got)
					return nil, test.failure
				},
			)
			result, err := executeSQLBuilder(compileTestContext(), &interfaces.PreparedSQLQuery{
				Conn: connector, Query: query,
			}, nil, 0)
			assert.Nil(t, result)
			assertHTTPError(t, err, test.status)
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, test.detail, failure.ErrorDetails)
			assert.NotContains(t, err.Error(), "private source detail")
		})
	}

	for _, test := range []struct {
		name         string
		driverColumn string
		columns      map[string]string
		detail       string
	}{
		{name: "physical name mapped to public name", driverColumn: "native_name", columns: map[string]string{"native_name": "projectname"}, detail: `query references an unknown column "projectname"`},
		{name: "unmapped physical name is omitted", driverColumn: "native_name", columns: map[string]string{}, detail: "query references an unknown column"},
		{name: "ambiguous physical name is omitted", driverColumn: "native_name", columns: map[string]string{"native_name": ""}, detail: "query references an unknown column"},
	} {
		t.Run("driver unknown column: "+test.name, func(t *testing.T) {
			connector := vmock.NewMockTableConnector(gomock.NewController(t))
			query := sb.Select(&sb.Column{Name: "id"})
			pagedQuery := *query
			pagedQuery.Limit(0)
			failure := interfaces.NewDriverUnknownColumnError(test.driverColumn, errors.New("private source detail"))
			connector.EXPECT().ExecuteSQLBuilder(gomock.Any(), &pagedQuery).Return(nil, failure)
			_, err := executeSQLBuilder(compileTestContext(), &interfaces.PreparedSQLQuery{
				Conn: connector, Query: query,
			},
				&rawSQLBuildOptions{publicColumns: test.columns}, 0)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Equal(t, test.detail, httpErr.ErrorDetails)
			assert.NotContains(t, err.Error(), "private source detail")
		})
	}

	t.Run("invalid windows fail before connector execution", func(t *testing.T) {
		svc, _, _, _ := mysqlRawServices(t)
		query := sb.Select(&sb.Param{Value: 1})
		connector := vmock.NewMockTableConnector(gomock.NewController(t))
		for _, options := range []*rawSQLBuildOptions{{offset: -1, limit: 2}, {offset: 0, limit: -1}} {
			_, err := executeSQLBuilder(compileTestContext(), &interfaces.PreparedSQLQuery{Conn: connector, Query: query}, options, 0)
			assertHTTPError(t, err, http.StatusBadRequest)
		}
		session := &interfaces.CursorSession{SQLQuery: query, PageOffset: math.MaxInt, PageLimit: 2}
		_, err := svc.executeSQLCursorPage(compileTestContext(), session, nil, nil)
		assertHTTPError(t, err, http.StatusBadRequest)
		assert.Equal(t, math.MaxInt, session.PageOffset)
	})
	t.Run("an invalid page releases the prepared connector", func(t *testing.T) {
		svc, _, _, _ := mysqlRawServices(t)
		connector := vmock.NewMockTableConnector(gomock.NewController(t))
		connector.EXPECT().Close(gomock.Any()).Return(nil)
		result, err := svc.executePreparedSQL(compileTestContext(), &interfaces.PreparedSQLQuery{
			Conn: connector, Query: sb.Select(&sb.Param{Value: 1}),
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Offset: -1, Limit: 1},
		}, nil)
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusBadRequest)
	})

	t.Run("API offset beyond logical limit reads an empty window", func(t *testing.T) {
		connector := vmock.NewMockTableConnector(gomock.NewController(t))
		connector.EXPECT().ExecuteSQLBuilder(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, query *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
				statement, args, err := mysql.ToSql(query)
				require.NoError(t, err)
				assert.Equal(t, "SELECT `id` FROM `orders` ORDER BY `id` ASC LIMIT 0 OFFSET 7", statement)
				assert.Empty(t, args)
				return &interfaces.ResourceDataQueryResult{}, nil
			},
		)
		query := sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{SourceIdentifier: "`orders`"}).OrderBy(sb.Order{Expr: &sb.Column{Name: "id"}}).Limit(5).Offset(2)
		_, err := executeSQLBuilder(compileTestContext(), &interfaces.PreparedSQLQuery{
			Conn: connector, Query: query,
		}, &rawSQLBuildOptions{offset: 5, limit: 2}, 0)
		require.NoError(t, err)
		assert.EqualValues(t, 5, *query.LimitPart)
		assert.EqualValues(t, 2, query.OffsetPart)
	})
	t.Run("Rows read failure terminates cursor without returning a partial page", func(t *testing.T) {
		svc, rs, cs, cf := mysqlRawServices(t)
		resource := builderTestResource()
		mysqlRawMetadata(rs, cs, resource)
		mysqlRawCursorRows(t, cs, "SELECT `id` FROM `sales.eu`.`order.items`", sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).AddRow(3).AddRow(4).RowError(3, errors.New("private read failure")), nil, nil)
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2}})
		require.NoError(t, err)
		token := *result.Paging.NextCursor
		expectPhysicalSQLCursorReady(rs, cs, cf, "mysql", resource)
		result, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusInternalServerError)
		assert.NotContains(t, err.Error(), "private read failure")
		assertCursorUnavailable(t, compileTestContext(), token)
		_, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
		assertHTTPError(t, err, http.StatusNotFound)
	})
}

func TestRawQueryServiceOpenSQLCursor(t *testing.T) {
	t.Run("requires table read session support", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		connector := vmock.NewMockTableConnector(gomock.NewController(t))
		cs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalogWithConnectorType("mysql")).Return(connector, nil)
		connector.EXPECT().Close(gomock.Any()).Return(nil)

		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", NeedTotal: true,
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2},
		})

		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusBadRequest)
		assert.Zero(t, rawQueryCursorSessions.ActiveCount())
	})
	for _, tc := range []struct {
		name      string
		apiOffset int
		expected  string
		values    []any
	}{
		{"logical offset and API offset apply only when opening", 1, "SELECT `id` FROM `sales.eu`.`order.items` LIMIT 4 OFFSET 3", []any{int64(4), int64(5), int64(6)}},
		{"API offset beyond logical limit", 5, "SELECT `id` FROM `sales.eu`.`order.items` LIMIT 0 OFFSET 7", nil},
		{"empty result", 0, "SELECT `id` FROM `sales.eu`.`order.items` LIMIT 5 OFFSET 2", nil},
		{"exact page boundary closes without an empty continuation", 0, "SELECT `id` FROM `sales.eu`.`order.items` LIMIT 5 OFFSET 2", []any{int64(1), int64(2)}},
		{"bytes and null retain raw query representation", 0, "SELECT `id` FROM `sales.eu`.`order.items` LIMIT 5 OFFSET 2", []any{[]byte("value"), nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, rs, cs, cf := mysqlRawServices(t)
			resource := builderTestResource()
			mysqlRawMetadata(rs, cs, resource)
			source := sqlmock.NewRows([]string{"id"})
			for _, value := range tc.values {
				source.AddRow(value)
			}
			openedContexts := mysqlRawCursorRows(t, cs, tc.expected, source, nil, nil)
			result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}} LIMIT 5 OFFSET 2", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2, Offset: tc.apiOffset}})
			require.NoError(t, err)
			opened := <-openedContexts
			assert.Len(t, result.Entries, min(2, len(tc.values)))
			if len(tc.values) > 2 {
				token := *result.Paging.NextCursor
				expectPhysicalSQLCursorReady(rs, cs, cf, "mysql", resource)
				result, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
				require.NoError(t, err)
				assert.Equal(t, []map[string]any{{"id": int64(6)}}, result.Entries)
			}
			assert.Nil(t, result.Paging.NextCursor)
			assert.Zero(t, rawQueryCursorSessions.ActiveCount())
			assert.ErrorIs(t, opened.ctx.Err(), context.Canceled)
			if tc.name == "bytes and null retain raw query representation" {
				assert.Equal(t, []map[string]any{{"id": "value"}, {"id": nil}}, result.Entries)
			}
		})
	}
	t.Run("an ended request still supplies context values when opening the cursor", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource())
		openedContexts := mysqlRawCursorRows(t, cs, "SELECT `id` FROM `sales.eu`.`order.items`", sqlmock.NewRows([]string{"id"}).AddRow(1), nil, nil)
		requestCtx, cancel := context.WithCancel(compileTestContext())
		cancel()
		result, err := svc.Execute(requestCtx, &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2}})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": int64(1)}}, result.Entries)
		opened := <-openedContexts
		assert.Equal(t, requestCtx.Value(interfaces.ACCOUNT_INFO_KEY), opened.ctx.Value(interfaces.ACCOUNT_INFO_KEY))
		assert.ErrorIs(t, opened.ctx.Err(), context.Canceled)
		assert.Zero(t, rawQueryCursorSessions.ActiveCount())
	})
}

func TestRawQueryServiceSQLStatementTimeout(t *testing.T) {
	// 在假时钟之外启动日志轮转协程。
	logger.Infof("Testing SQL statement timeouts")

	for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
		for _, tc := range []struct {
			name       string
			countDelay time.Duration
			dataDelay  time.Duration
			elapsed    time.Duration
			wantError  bool
		}{
			{"independent budgets", 750 * time.Millisecond, 750 * time.Millisecond, 1500 * time.Millisecond, false},
			{"count timeout", 2 * time.Second, 0, time.Second, true},
			{"data timeout", 750 * time.Millisecond, 2 * time.Second, 1750 * time.Millisecond, true},
		} {
			t.Run(string(mode)+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					svc, rs, cs, _ := mysqlRawServices(t)
					mysqlRawMetadata(rs, cs, builderTestResource())
					const statement = "SELECT `id` FROM `sales.eu`.`order.items`"
					const count = "SELECT COUNT(*) AS `_raw_query_total_count` FROM (" + statement + ") AS `_raw_query_total`"
					isCursor := mode == interfaces.PagingModeCursor
					driver := nativeSQLConnectorMocks(t, cs, "mysql", 1)[0]
					elapsed := tc.elapsed
					if isCursor {
						begin := driver.ExpectBegin()
						if !tc.wantError {
							begin.WillDelayFor(750 * time.Millisecond)
							elapsed += 750 * time.Millisecond
						}
					}
					driver.ExpectQuery(count).WillDelayFor(tc.countDelay).
						WillReturnRows(sqlmock.NewRows([]string{rawQueryTotalCountColumn}).AddRow(1))
					if tc.dataDelay != 0 {
						dataStatement := statement
						if !isCursor {
							dataStatement += " LIMIT 2"
						}
						driver.ExpectQuery(dataStatement).WillDelayFor(tc.dataDelay).
							WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("BIGINT", int64(0))).AddRow(1))
					}
					if isCursor {
						driver.ExpectRollback()
					}
					driver.ExpectClose()

					started := time.Now()
					result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
						QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", QueryTimeoutSec: 1,
						NeedTotal: true, Paging: interfaces.PagingRequest{Mode: mode, Limit: 2},
					})
					assert.Equal(t, elapsed, time.Since(started))
					if tc.wantError {
						assertHTTPError(t, err, http.StatusInternalServerError)
						assert.Nil(t, result)
					} else {
						require.NoError(t, err)
						require.NotNil(t, result.TotalCount)
						assert.EqualValues(t, 1, *result.TotalCount)
						assert.Equal(t, []map[string]any{{"id": int64(1)}}, result.Entries)
					}
					assert.Zero(t, rawQueryCursorSessions.ActiveCount())
					synctest.Wait()
				})
			})
		}
	}

	t.Run("cursor times out while opening the read transaction", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			svc, rs, cs, _ := mysqlRawServices(t)
			mysqlRawMetadata(rs, cs, builderTestResource())
			driver := nativeSQLConnectorMocks(t, cs, "mysql", 1)[0]
			driver.ExpectBegin().WillDelayFor(3 * time.Second)
			driver.ExpectClose()

			started := time.Now()
			result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
				QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", QueryTimeoutSec: 1,
				Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2},
			})

			assert.Equal(t, time.Second, time.Since(started))
			assertHTTPError(t, err, http.StatusInternalServerError)
			assert.Nil(t, result)
			assert.Zero(t, rawQueryCursorSessions.ActiveCount())
		})
	})

	t.Run("cursor keeps its result set between pages and cancels it on a continuation timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			svc, rs, cs, cf := mysqlRawServices(t)
			resource := builderTestResource()
			mysqlRawMetadata(rs, cs, resource)
			db, driver, err := sqlmock.New()
			require.NoError(t, err)
			const statement = "SELECT id"
			driver.ExpectQuery(statement).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).AddRow(3)).
				RowsWillBeClosed()
			driver.ExpectClose()

			ctrl := gomock.NewController(t)
			base := vmock.NewMockTableConnector(ctrl)
			reader := vmock.NewMockTableReadSessionConnector(ctrl)
			var sourceDone <-chan struct{}
			connector := &sqlCursorConnector{
				TableConnector: base,
				open: func(ctx context.Context, _ *sb.SelectBuilder) (*sql.Rows, error) {
					sourceDone = ctx.Done()
					return db.QueryContext(ctx, statement)
				},
				scan: reader.ScanQueryRow,
			}
			options := table.PrepareQueryRowOptions([]interfaces.ColumnInfo{{Name: "id", Type: interfaces.DataType_Integer}},
				nil, interfaces.QueryRowOptions{RawSQL: true}, nil)
			gomock.InOrder(
				cs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalogWithConnectorType("mysql")).Return(connector, nil),
				reader.EXPECT().ScanQueryRow(gomock.Any(), gomock.Any(), options).
					DoAndReturn(new(mysql.MariaDBConnector).ScanQueryRow),
				reader.EXPECT().ScanQueryRow(gomock.Any(), gomock.Any(), options).DoAndReturn(
					func(*sql.Rows, []interfaces.ColumnInfo, interfaces.QueryRowOptions) (map[string]any, error) {
						select {
						case <-sourceDone:
							return nil, context.Canceled
						case <-time.After(2 * time.Second):
							return nil, errors.New("source read was not canceled")
						}
					}),
				base.EXPECT().Close(gomock.Any()).DoAndReturn(func(context.Context) error { return db.Close() }),
			)

			first, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
				QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", QueryTimeoutSec: 1,
				Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
			})
			require.NoError(t, err)
			require.NotNil(t, first.Paging.NextCursor)
			assert.Equal(t, []map[string]any{{"id": int64(1)}}, first.Entries)
			require.NotNil(t, sourceDone)
			time.Sleep(2 * time.Second)
			select {
			case <-sourceDone:
				t.Fatal("source result set was canceled between pages")
			default:
			}

			expectPhysicalSQLCursorReady(rs, cs, cf, "mysql", resource)
			started := time.Now()
			result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
				Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor},
			})
			assert.Equal(t, time.Second, time.Since(started))
			assertHTTPError(t, err, http.StatusInternalServerError)
			assert.Nil(t, result)
			assert.Zero(t, rawQueryCursorSessions.ActiveCount())
			synctest.Wait()
			require.NoError(t, driver.ExpectationsWereMet())
		})
	})
}

func TestRawQueryServiceSQLRowsCursorContinuation(t *testing.T) {
	t.Run("connector row conversion preserves decimal and NULL across pages", func(t *testing.T) {
		svc, rs, cs, cf := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{Name: "amount", Type: interfaces.DataType_Decimal})
		mysqlRawMetadata(rs, cs, resource)
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		mock.ExpectQuery("SELECT amount").WillReturnRows(sqlmock.NewRows([]string{"amount"}).AddRow("12.5000").AddRow(nil)).RowsWillBeClosed()
		rows, err := db.Query("SELECT amount")
		require.NoError(t, err)
		calls := 0
		base := vmock.NewMockTableConnector(gomock.NewController(t))
		base.EXPECT().Close(gomock.Any()).Return(nil)
		opened := 0
		connector := &sqlCursorConnector{TableConnector: base, open: func(context.Context, *sb.SelectBuilder) (*sql.Rows, error) {
			opened++
			return rows, nil
		}, scan: func(rows *sql.Rows, columns []interfaces.ColumnInfo, _ interfaces.QueryRowOptions) (map[string]any, error) {
			calls++
			var value any
			if err := rows.Scan(&value); err != nil {
				return nil, err
			}
			if value != nil {
				value = json.Number(value.(string))
			}
			return map[string]any{columns[0].Name: value}, nil
		}}
		cs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalogWithConnectorType("mysql")).Return(connector, nil)
		first, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Query: "SELECT amount FROM {{orders}}", QueryFormat: interfaces.QueryFormatSQL, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"amount": json.Number("12.5000")}}, first.Entries)
		require.NotNil(t, first.Paging.NextCursor)
		expectPhysicalSQLCursorReady(rs, cs, cf, "mysql", resource)
		second, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor}})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"amount": nil}}, second.Entries)
		assert.Nil(t, second.Paging.NextCursor)
		assert.Zero(t, rawQueryCursorSessions.ActiveCount())
		assert.Equal(t, 1, opened)
		assert.Equal(t, 2, calls)
		require.NoError(t, rows.Err())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("foreign owner and retryable preparation failures do not close Rows", func(t *testing.T) {
		svc, rs, cs, cf := mysqlRawServices(t)
		resource := builderTestResource()
		mysqlRawMetadata(rs, cs, resource)
		openedContexts := mysqlRawCursorRows(t, cs, "SELECT `id` FROM `sales.eu`.`order.items`", sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).AddRow(3), nil, nil)
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2}})
		require.NoError(t, err)
		token := *result.Paging.NextCursor
		opened := <-openedContexts
		foreign := context.WithValue(compileTestContext(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "other-account"})
		_, err = svc.Execute(foreign, &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
		assertHTTPError(t, err, http.StatusForbidden)
		assert.Empty(t, RawQueryErrorResourceIDs(err))
		assert.NoError(t, opened.ctx.Err())
		failure := httperrors.NewHTTPError(compileTestContext(), http.StatusInternalServerError, httperrors.PublicError_InternalServerError)
		rs.EXPECT().GetAuthorizedResources(gomock.Any(), []string{"orders"}, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, failure)
		_, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
		assert.ErrorIs(t, err, failure)
		assert.NoError(t, opened.ctx.Err())
		var prefetchedID int64
		require.NoError(t, opened.rows.Scan(&prefetchedID))
		assert.EqualValues(t, 3, prefetchedID)
		credentialErr := httperrors.NewHTTPError(compileTestContext(), http.StatusBadRequest, verrors.VegaBackend_Catalog_InvalidParameter_SensitiveFieldNotEncrypted)
		catalog := mysqlSQLExecutionTestCatalog(resource.CatalogID)
		catalog.UpdateTime = 7
		expectRawQueryResources(rs, []string{resource.ID}, resource)
		gomock.InOrder(
			cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil),
			cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
			cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(nil, credentialErr),
		)
		_, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
		assert.ErrorIs(t, err, credentialErr)
		assert.NoError(t, opened.ctx.Err())
		expectPhysicalSQLCursorReady(rs, cs, cf, "mysql", resource)
		result, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": int64(3)}}, result.Entries)
		assert.Nil(t, result.Paging.NextCursor)
	})
}

func TestReadSourceCursorPage(t *testing.T) {
	t.Run("source failure during lookahead closes the cursor", func(t *testing.T) {
		previousManager := rawQueryCursorSessions
		rawQueryCursorSessions = query_control.NewCursorSessionManager(10, 9)
		t.Cleanup(func() {
			rawQueryCursorSessions.CloseIdleSessions()
			rawQueryCursorSessions = previousManager
		})
		session, err := rawQueryCursorSessions.Create(cursorTestContext(t.Context(), "account"), "catalog", nil, 1, 0, 0)
		require.NoError(t, err)
		t.Cleanup(func() { rawQueryCursorSessions.Remove(session.ID) })

		db, driver, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		cause := errors.New("source read failed")
		driver.ExpectQuery("SELECT id").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).RowError(1, cause)).RowsWillBeClosed()
		rows, err := db.QueryContext(t.Context(), "SELECT id")
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()

		ctrl := gomock.NewController(t)
		base := vmock.NewMockTableConnector(ctrl)
		reader := vmock.NewMockTableReadSessionConnector(ctrl)
		query := sb.Select(&sb.Column{Name: "id"})
		options := table.PrepareQueryRowOptions([]interfaces.ColumnInfo{{Name: "id", Type: interfaces.DataType_Integer}},
			nil, interfaces.QueryRowOptions{RawSQL: true}, nil)
		gomock.InOrder(
			reader.EXPECT().ScanQueryRow(rows, gomock.Any(), options).
				DoAndReturn(new(mysql.MariaDBConnector).ScanQueryRow),
			base.EXPECT().Close(gomock.Any()).Return(nil),
		)
		connector := &sqlCursorConnector{
			TableConnector: base,
			open:           func(context.Context, *sb.SelectBuilder) (*sql.Rows, error) { return rows, nil },
			scan:           reader.ScanQueryRow,
		}
		stream, err := connector.OpenSQLRead(t.Context(), query, nil, 0)
		require.NoError(t, err)
		session.ReadSession = stream
		session.ReadConnector = connector

		page, err := rawQueryCursorSessions.ReadSourcePage(t.Context(), session)

		require.ErrorIs(t, err, cause)
		assert.Nil(t, page)
		assertCursorUnavailable(t, cursorTestContext(t.Context(), "account"), session.ID)
		require.ErrorIs(t, rows.Err(), cause)
		require.NoError(t, driver.ExpectationsWereMet())
	})
}

func TestRawQueryServiceMariaDBSQLBuilder(t *testing.T) {
	t.Run("MariaDB uses the native builder for the mariadb input alias", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		mysqlRawMetadata(rs, cs, builderTestResource(), "mariadb")
		mysqlRawRead(t, cs, "SELECT `id` FROM `sales.eu`.`order.items` LIMIT 2", nil, []map[string]any{{"id": 1}}, nil, "mariadb")
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", Paging: interfaces.PagingRequest{Limit: 2}})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": 1}}, result.Entries)
	})
	t.Run("MariaDB cursor retains Rows on the same native path", func(t *testing.T) {
		svc, rs, cs, cf := mysqlRawServices(t)
		resource := builderTestResource()
		mysqlRawMetadata(rs, cs, resource, "mariadb")
		mysqlRawCursorRows(t, cs, "SELECT `id` FROM `sales.eu`.`order.items`", sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2), nil, nil, "mariadb")
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}})
		require.NoError(t, err)
		token := *result.Paging.NextCursor
		expectPhysicalSQLCursorReady(rs, cs, cf, "mariadb", resource)
		result, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": int64(2)}}, result.Entries)
		assert.Nil(t, result.Paging.NextCursor)
	})
}

// TestRawQueryServicePostgreSQLSQLBuilder 覆盖生产 parser、PG 连接器、COUNT 及保留 Rows 的服务闭环。
func TestRawQueryServicePostgreSQLSQLBuilder(t *testing.T) {
	t.Run("expanded star converts only direct timestamps without time zone", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SourceIdentifier = `"public"."orders"`
		resource.SchemaDefinition = append(resource.SchemaDefinition,
			&interfaces.Property{Name: "instant", Type: interfaces.DataType_Timestamp, OriginalType: "timestamptz"})
		mysqlRawMetadata(rs, cs, resource, "postgresql")

		mock := nativeSQLConnectorMocks(t, cs, "postgresql", 1)[0]
		mock.ExpectQuery(`SELECT "o"."id", CAST("o"."created" AS pg_catalog.timestamptz) AS "created", "o"."instant", COALESCE("o"."created", "o"."created") AS "calculated" FROM "public"."orders" AS "o" LIMIT 1`).
			WithoutArgs().WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
			sqlmock.NewColumn("id").OfType("INT8", int64(0)),
			sqlmock.NewColumn("created").OfType("TIMESTAMPTZ", time.Time{}),
			sqlmock.NewColumn("instant").OfType("TIMESTAMPTZ", time.Time{}),
			sqlmock.NewColumn("calculated").OfType("TIMESTAMP", time.Time{}),
		)).RowsWillBeClosed()
		mock.ExpectClose()

		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL,
			Query:       "SELECT o.*, COALESCE(o.created, o.created) AS calculated FROM {{orders}} AS o",
			Paging:      interfaces.PagingRequest{Limit: 1},
		})
		require.NoError(t, err)
		require.Len(t, result.Columns, 4)
		assert.Equal(t, "TIMESTAMPTZ", result.Columns[1].NativeType)
		assert.Equal(t, "TIMESTAMPTZ", result.Columns[2].NativeType)
		assert.Equal(t, "TIMESTAMP", result.Columns[3].NativeType)
	})
	t.Run("nested passthrough converts only physical timestamps", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		svc, rs, cs, _ := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SourceIdentifier = `"public"."orders"`
		mysqlRawMetadata(rs, cs, resource, "postgresql")

		mock := nativeSQLConnectorMocks(t, cs, "postgresql", 1)[0]
		statement := `SELECT CAST("v"."wall" AS pg_catalog.timestamptz) AS "wall", "v"."calculated" FROM (SELECT "s"."source_wall" AS "wall", "s"."calc" AS "calculated" FROM (SELECT "o"."created" AS "source_wall", COALESCE("o"."created", "o"."created") AS "calc" FROM "public"."orders" AS "o") AS "s") AS "v" LIMIT 1`
		instant := time.Date(2026, time.January, 2, 9, 0, 0, 0, time.FixedZone("session", 3600))
		wall := time.Date(2026, time.January, 2, 9, 0, 0, 0, time.UTC)
		mock.ExpectQuery(statement).WithoutArgs().WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
			sqlmock.NewColumn("wall").OfType("TIMESTAMPTZ", time.Time{}),
			sqlmock.NewColumn("calculated").OfType("TIMESTAMP", time.Time{}),
		).AddRow(instant, wall)).RowsWillBeClosed()
		mock.ExpectClose()

		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL,
			Query: "SELECT v.wall, v.calculated FROM (SELECT s.source_wall AS wall, s.calc AS calculated " +
				"FROM (SELECT o.created AS source_wall, COALESCE(o.created, o.created) AS calc FROM {{orders}} AS o) AS s) AS v",
			Paging: interfaces.PagingRequest{Limit: 1},
		})
		require.NoError(t, err)
		require.Len(t, result.Columns, 2)
		assert.Equal(t, "TIMESTAMPTZ", result.Columns[0].NativeType)
		assert.Equal(t, "TIMESTAMP", result.Columns[1].NativeType)
		body, err := json.Marshal(result.Entries)
		require.NoError(t, err)
		assert.JSONEq(t, `[{"wall":"2026-01-02T16:00:00+08:00","calculated":"2026-01-02T09:00:00+08:00"}]`, string(body))
	})
	t.Run("union converts only direct timestamps in every branch", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		const left = `SELECT "created" AS "wall" FROM "public"."orders"`
		const right = `SELECT "created" AS "other" FROM "public"."orders"`
		const union = `(` + left + ` UNION ALL ` + right + `) AS "_union_result"`
		const query = "SELECT created AS wall FROM {{orders}} UNION ALL SELECT created AS other FROM {{orders}}"
		instant := time.Date(2026, time.January, 2, 9, 0, 0, 0, time.FixedZone("session", 3600))
		wall := time.Date(2026, time.January, 2, 9, 0, 0, 0, time.UTC)
		for _, tc := range []struct {
			name, query, statement, native, display string
			value                                   time.Time
		}{
			{"top-level order and limit", query + " ORDER BY 1 LIMIT 1",
				`SELECT CAST("_vega_source"."wall" AS pg_catalog.timestamptz) AS "wall" FROM (SELECT * FROM ` +
					union + ` ORDER BY 1 ASC NULLS FIRST LIMIT 1) AS "_vega_source"`,
				"TIMESTAMPTZ", "2026-01-02T16:00:00+08:00", instant},
			{"outer view", "SELECT v.wall FROM (" + query + ") AS v",
				`SELECT CAST("v"."wall" AS pg_catalog.timestamptz) AS "wall" FROM (SELECT * FROM ` + union + `) AS "v" LIMIT 1`,
				"TIMESTAMPTZ", "2026-01-02T16:00:00+08:00", instant},
			{"computed branch", "SELECT created AS wall FROM {{orders}} UNION ALL SELECT COALESCE(created, created) AS other FROM {{orders}}",
				`SELECT * FROM (` + left + ` UNION ALL SELECT COALESCE("created", "created") AS "other" FROM "public"."orders") AS "_union_result" LIMIT 1`,
				"TIMESTAMP", "2026-01-02T09:00:00+08:00", wall},
		} {
			t.Run(tc.name, func(t *testing.T) {
				svc, rs, cs, _ := mysqlRawServices(t)
				resource := builderTestResource()
				resource.SourceIdentifier = `"public"."orders"`
				mysqlRawMetadata(rs, cs, resource, "postgresql")
				mock := nativeSQLConnectorMocks(t, cs, "postgresql", 1)[0]
				column := sqlmock.NewColumn("wall").OfType(tc.native, time.Time{})
				mock.ExpectQuery(tc.statement).WithoutArgs().WillReturnRows(sqlmock.NewRowsWithColumnDefinition(column).AddRow(tc.value)).RowsWillBeClosed()
				mock.ExpectClose()
				result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
					QueryFormat: interfaces.QueryFormatSQL, Query: tc.query, Paging: interfaces.PagingRequest{Limit: 1},
				})
				require.NoError(t, err)
				require.Len(t, result.Columns, 1)
				assert.Equal(t, tc.native, result.Columns[0].NativeType)
				body, err := json.Marshal(result.Entries)
				require.NoError(t, err)
				assert.JSONEq(t, `[{"wall":"`+tc.display+`"}]`, string(body))
			})
		}
	})
	t.Run("datetime output uses the deployment zone for both SQL paging modes", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
			t.Run(string(mode), func(t *testing.T) {
				svc, rs, cs, cf := mysqlRawServices(t)
				resource := builderTestResource()
				resource.SourceIdentifier = `"public"."orders"`
				resource.SchemaDefinition = append(resource.SchemaDefinition,
					&interfaces.Property{Name: "instant", Type: interfaces.DataType_Timestamp, OriginalType: "timestamptz"})
				mysqlRawMetadata(rs, cs, resource, "postgresql")
				at := time.Date(2024, 2, 1, 5, 0, 0, 123456789, time.UTC)
				wall := time.Date(2024, 2, 1, 5, 0, 0, 123456789, time.Local)
				rows := sqlmock.NewRowsWithColumnDefinition(
					sqlmock.NewColumn("wall").OfType("TIMESTAMPTZ", time.Time{}),
					sqlmock.NewColumn("instant").OfType("TIMESTAMPTZ", time.Time{}),
				).AddRow(wall, at)
				paging := interfaces.PagingRequest{Limit: 1, Mode: mode}
				mock := nativeSQLConnectorMocks(t, cs, "postgresql", 1)[0]
				statement := `SELECT CAST("created" AS pg_catalog.timestamptz) AS "wall", "instant" AS "instant" FROM "public"."orders"`
				if mode == interfaces.PagingModeCursor {
					mock.ExpectBegin()
					rows.AddRow(wall.Add(time.Hour), at.Add(time.Hour))
				} else {
					statement += " LIMIT 1"
				}
				mock.ExpectQuery(statement).WithoutArgs().WillReturnRows(rows).RowsWillBeClosed()
				if mode == interfaces.PagingModeCursor {
					mock.ExpectRollback()
				}
				mock.ExpectClose()
				result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
					QueryFormat: interfaces.QueryFormatSQL,
					Query:       "SELECT created AS wall, instant AS instant FROM {{orders}}",
					Paging:      paging,
				})
				require.NoError(t, err)
				raw, err := json.Marshal(result.Entries)
				require.NoError(t, err)
				assert.JSONEq(t, `[{"wall":"2024-02-01T05:00:00.123+08:00","instant":"2024-02-01T13:00:00.123+08:00"}]`, string(raw))
				if mode == interfaces.PagingModeCursor {
					require.NotNil(t, result.Paging.NextCursor)
					expectPhysicalSQLCursorReady(rs, cs, cf, "postgresql", resource)
					next, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
						Paging: interfaces.PagingRequest{Cursor: *result.Paging.NextCursor},
					})
					require.NoError(t, err)
					raw, err := json.Marshal(next.Entries)
					require.NoError(t, err)
					assert.JSONEq(t, `[{"wall":"2024-02-01T06:00:00.123+08:00","instant":"2024-02-01T14:00:00.123+08:00"}]`, string(raw))
				}
			})
		}
	})
	for _, test := range []struct {
		name, input, expression, nativeType string
		value                               any
	}{
		{"zero", "0", "CAST(0 AS BIGINT)", "INT8", int64(0)},
		{"one", "1", "CAST(1 AS BIGINT)", "INT8", int64(1)},
		{"string", "'x'", "'x'", "TEXT", "x"},
		{"null", "NULL", "NULL", "TEXT", nil},
		{"true", "TRUE", "TRUE", "BOOL", true},
		{"false", "FALSE", "FALSE", "BOOL", false},
		{"decimal", "1.5", "CAST(1.5 AS NUMERIC)", "NUMERIC", "1.5"},
	} {
		for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
			t.Run(fmt.Sprintf("DISTINCT constant alias %s with total and %s paging", test.name, mode), func(t *testing.T) {
				svc, rs, cs, cf := mysqlRawServices(t)
				resource := builderTestResource()
				resource.SourceIdentifier = `"public"."orders"`
				mysqlRawMetadata(rs, cs, resource, "postgresql")
				mock := nativeSQLConnectorMocks(t, cs, "postgresql", 1)[0]
				if mode == interfaces.PagingModeCursor {
					mock.ExpectBegin()
				}
				base := fmt.Sprintf(`SELECT DISTINCT "id", %s AS "n" FROM "public"."orders" ORDER BY 2 ASC NULLS FIRST`, test.expression)
				mock.ExpectQuery(`SELECT COUNT(*) AS "_raw_query_total_count" FROM (` + base + `) AS "_raw_query_total"`).WithoutArgs().WillReturnRows(
					sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn(rawQueryTotalCountColumn).OfType("INT8", int64(0))).AddRow(2)).RowsWillBeClosed()
				rows := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("INT8", int64(0)), sqlmock.NewColumn("n").OfType(test.nativeType, ""))
				paging := interfaces.PagingRequest{Limit: 1, Offset: 1}
				statement, firstID := base+" LIMIT 1 OFFSET 1", int64(2)
				if mode == interfaces.PagingModeCursor {
					paging.Mode, paging.Offset = mode, 0
					statement, firstID = base, 1
					rows.AddRow(1, test.value)
				}
				rows.AddRow(2, test.value)
				mock.ExpectQuery(statement).WithoutArgs().WillReturnRows(rows).RowsWillBeClosed()
				if mode == interfaces.PagingModeCursor {
					mock.ExpectRollback()
				}
				mock.ExpectClose()
				result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
					QueryFormat: interfaces.QueryFormatSQL,
					Query:       fmt.Sprintf("SELECT DISTINCT id,%s AS n FROM {{orders}} ORDER BY n", test.input), NeedTotal: true, Paging: paging,
				})
				require.NoError(t, err)
				assert.Equal(t, []map[string]any{{"id": firstID, "n": test.value}}, result.Entries)
				require.NotNil(t, result.TotalCount)
				assert.EqualValues(t, 2, *result.TotalCount)
				if mode == interfaces.PagingModeCursor {
					require.NotNil(t, result.Paging.NextCursor)
					expectPhysicalSQLCursorReady(rs, cs, cf, "postgresql", resource)
					result, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: *result.Paging.NextCursor}})
					require.NoError(t, err)
					assert.Equal(t, []map[string]any{{"id": int64(2), "n": test.value}}, result.Entries)
				}
				assert.Nil(t, result.Paging.NextCursor)
				assert.Zero(t, rawQueryCursorSessions.ActiveCount())
			})
		}
	}
	for _, operator := range []string{"UNION", "UNION DISTINCT", "UNION ALL"} {
		for _, reversed := range []bool{false, true} {
			for _, window := range []struct {
				name, logical, dataWindow string
				limit, offset             int
				total                     int64
				full                      bool
			}{
				{"full result", "", " LIMIT 5", 5, 0, 2, true},
				{"API page", "", " LIMIT 1 OFFSET 1", 1, 1, 2, false},
				{"logical window", " LIMIT 1 OFFSET 1", " LIMIT 1 OFFSET 1", 5, 0, 1, false},
			} {
				name := operator + "/" + window.name
				if reversed {
					name += "/reversed"
				}
				t.Run("UNION NULL branch limits/"+name, func(t *testing.T) {
					svc, rs, cs, _ := mysqlRawServices(t)
					resource := builderTestResource()
					resource.SourceIdentifier = `"public"."orders"`
					mysqlRawMetadata(rs, cs, resource, "postgresql")
					mock := nativeSQLConnectorMocks(t, cs, "postgresql", 1)[0]
					left, right := "NULL", "1"
					leftSQL, rightSQL := "NULL", "CAST(1 AS BIGINT)"
					if reversed {
						left, right, leftSQL, rightSQL = right, left, rightSQL, leftSQL
					}
					quantifier := " UNION "
					if operator == "UNION ALL" {
						quantifier = " UNION ALL "
					}
					base := `SELECT * FROM ((SELECT ` + leftSQL + ` AS "v" FROM "public"."orders" LIMIT 1)` + quantifier + `(SELECT ` + rightSQL + ` AS "v" FROM "public"."orders" LIMIT 1)) AS "_union_result" ORDER BY "v" ASC NULLS FIRST`
					mock.ExpectQuery(`SELECT COUNT(*) AS "_raw_query_total_count" FROM (` + base + window.logical + `) AS "_raw_query_total"`).WithoutArgs().WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn(rawQueryTotalCountColumn).OfType("INT8", int64(0))).AddRow(window.total)).RowsWillBeClosed()

					rows := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("v").OfType("INT8", int64(0)))
					want := []map[string]any{{"v": int64(1)}}
					if window.full {
						rows.AddRow(nil)
						want = []map[string]any{{"v": nil}, {"v": int64(1)}}
					}
					rows.AddRow(1)
					mock.ExpectQuery(base + window.dataWindow).WithoutArgs().WillReturnRows(rows).RowsWillBeClosed()
					mock.ExpectClose()
					result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
						QueryFormat: interfaces.QueryFormatSQL,
						Query:       "(SELECT " + left + " AS v FROM {{orders}} LIMIT 1) " + operator + " (SELECT " + right + " AS v FROM {{orders}} LIMIT 1) ORDER BY v" + window.logical,
						NeedTotal:   true, Paging: interfaces.PagingRequest{Limit: window.limit, Offset: window.offset},
					})
					require.NoError(t, err)
					assert.Equal(t, want, result.Entries)
					require.NotNil(t, result.TotalCount)
					assert.Equal(t, window.total, *result.TotalCount)
					assert.Equal(t, []string{"orders"}, result.ResourceIDs)
					assert.Nil(t, result.Paging.NextCursor)
				})
			}
		}
	}
	t.Run("UNION NULL branch limits retain one cursor and transactional count", func(t *testing.T) {
		svc, rs, cs, cf := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SourceIdentifier = `"public"."orders"`
		mysqlRawMetadata(rs, cs, resource, "postgresql")
		mocks := nativeSQLConnectorMocks(t, cs, "postgresql", 1)
		base := `SELECT * FROM ((SELECT NULL AS "v" FROM "public"."orders" LIMIT 1) UNION ALL (SELECT CAST(1 AS BIGINT) AS "v" FROM "public"."orders" LIMIT 1)) AS "_union_result" ORDER BY "v" ASC NULLS FIRST LIMIT 2`
		mocks[0].ExpectBegin()
		mocks[0].ExpectQuery(`SELECT COUNT(*) AS "_raw_query_total_count" FROM (` + base + `) AS "_raw_query_total"`).WithoutArgs().WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn(rawQueryTotalCountColumn).OfType("INT8", int64(0))).AddRow(2)).RowsWillBeClosed()
		mocks[0].ExpectQuery(base).WithoutArgs().WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("v").OfType("INT8", int64(0))).AddRow(nil).AddRow(1)).RowsWillBeClosed()
		mocks[0].ExpectRollback()
		mocks[0].ExpectClose()
		first, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL,
			Query:       "(SELECT NULL AS v FROM {{orders}} LIMIT 1) UNION ALL (SELECT 1 AS v FROM {{orders}} LIMIT 1) ORDER BY v LIMIT 2",
			NeedTotal:   true, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
		})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"v": nil}}, first.Entries)
		require.NotNil(t, first.TotalCount)
		assert.EqualValues(t, 2, *first.TotalCount)
		require.NotNil(t, first.Paging.NextCursor)
		expectPhysicalSQLCursorReady(rs, cs, cf, "postgresql", resource)

		second, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor}})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"v": int64(1)}}, second.Entries)
		assert.Nil(t, second.Paging.NextCursor)
	})
	t.Run("mysql input generates PG constants and independent logical count", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SourceIdentifier = `"public"."orders"`
		mysqlRawMetadata(rs, cs, resource, "postgresql")
		mock := nativeSQLConnectorMocks(t, cs, "postgresql", 1)[0]
		base := `SELECT "id" FROM "public"."orders" WHERE ("id" > CAST(1 AS BIGINT)) ORDER BY "id" ASC NULLS FIRST LIMIT 5`
		mock.ExpectQuery(`SELECT COUNT(*) AS "_raw_query_total_count" FROM (` + base + `) AS "_raw_query_total"`).WithoutArgs().WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn(rawQueryTotalCountColumn).OfType("INT8", int64(0))).AddRow(5)).RowsWillBeClosed()
		mock.ExpectQuery(`SELECT "id" FROM "public"."orders" WHERE ("id" > CAST(1 AS BIGINT)) ORDER BY "id" ASC NULLS FIRST LIMIT 2 OFFSET 1`).WithoutArgs().WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("INT8", int64(0))).AddRow(3).AddRow(4)).RowsWillBeClosed()
		mock.ExpectClose()
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}} WHERE id>1 ORDER BY id LIMIT 5", NeedTotal: true, Paging: interfaces.PagingRequest{Offset: 1, Limit: 2}})
		require.NoError(t, err)
		assert.True(t, result.IsSorted)
		assert.Equal(t, []map[string]any{{"id": int64(3)}, {"id": int64(4)}}, result.Entries)
		require.NotNil(t, result.TotalCount)
		assert.Equal(t, int64(5), *result.TotalCount)
	})
	t.Run("PG cursor keeps one Rows across continuation with native binary values", func(t *testing.T) {
		svc, rs, cs, cf := mysqlRawServices(t)
		resource := builderTestResource()
		resource.SourceIdentifier = `"public"."orders"`
		resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{Name: "payload", Type: interfaces.DataType_Binary, OriginalType: "bytea"})
		mysqlRawMetadata(rs, cs, resource, "postgresql")
		mocks := nativeSQLConnectorMocks(t, cs, "postgresql", 1)
		mocks[0].ExpectBegin()
		mocks[0].ExpectQuery(`SELECT "id", "payload" FROM "public"."orders" ORDER BY "id" ASC NULLS FIRST`).WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("INT8", int64(0)), sqlmock.NewColumn("payload").OfType("BYTEA", []byte{})).AddRow(1, []byte{0, 255}).AddRow(2, []byte{}).AddRow(3, nil)).RowsWillBeClosed()
		mocks[0].ExpectRollback()
		mocks[0].ExpectClose()
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id,payload FROM {{orders}} ORDER BY id", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}})
		require.NoError(t, err)
		require.NotNil(t, result.Paging.NextCursor)
		assert.True(t, result.IsSorted)
		assert.Equal(t, []byte{0, 255}, result.Entries[0]["payload"])
		wantColumns := []interfaces.ColumnInfo{
			{Name: "id", Type: interfaces.DataType_Integer, NativeType: "INT8"},
			{Name: "payload", Type: interfaces.DataType_Binary, NativeType: "BYTEA"},
		}
		assert.Equal(t, wantColumns, result.Columns)
		for _, want := range []struct {
			id      int64
			payload any
		}{{2, []byte{}}, {3, nil}} {
			token := *result.Paging.NextCursor
			expectPhysicalSQLCursorReady(rs, cs, cf, "postgresql", resource)
			result, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}})
			require.NoError(t, err)
			require.Len(t, result.Entries, 1)
			assert.True(t, result.IsSorted)
			assert.Equal(t, want.id, result.Entries[0]["id"])
			assert.Equal(t, want.payload, result.Entries[0]["payload"])
			assert.Equal(t, wantColumns, result.Columns)
		}
		assert.Nil(t, result.Paging.NextCursor)
	})
}

func TestRawQueryServiceUnlimitedSourceCursor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset int
		want   []map[string]any
		next   bool
	}{
		{"push offset then continue", 1, []map[string]any{{"id": int64(2)}}, true},
		{"offset beyond end", 5, []map[string]any{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, rs, cs, cf := mysqlRawServices(t)
			source := builderTestResource()
			source.SourceIdentifier = `"APP"."ORDERS"`
			mysqlRawMetadata(rs, cs, source, "test-table")
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			resultRows := sqlmock.NewRows([]string{"id"})
			if tc.offset == 1 {
				resultRows.AddRow(int64(2)).AddRow(int64(3))
			}
			mock.ExpectQuery("SELECT retained").WillReturnRows(resultRows).RowsWillBeClosed()
			opened := 0
			connector := vmock.NewMockTableConnector(gomock.NewController(t))
			connector.EXPECT().Close(gomock.Any()).Return(nil).Times(1)
			bc := &sqlCursorConnector{TableConnector: connector, open: func(ctx context.Context, q *sb.SelectBuilder) (*sql.Rows, error) {
				opened++
				assert.EqualValues(t, tc.offset, q.OffsetPart, "API offset must be passed to the source renderer")
				assert.Nil(t, q.LimitPart, "the service leaves the source-specific sentinel to the renderer")
				return db.QueryContext(ctx, "SELECT retained")
			}}
			cs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalogWithConnectorType("test-table")).Return(bc, nil)
			result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Query: "SELECT id FROM {{orders}} ORDER BY id", QueryFormat: interfaces.QueryFormatSQL, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Offset: tc.offset, Limit: 1}})
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.Entries)
			if tc.next {
				require.NotEmpty(t, result.Paging.NextCursor)
				expectPhysicalSQLCursorReady(rs, cs, cf, "test-table", source)
				result, err = svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: *result.Paging.NextCursor}})
				require.NoError(t, err)
				assert.Equal(t, []map[string]any{{"id": int64(3)}}, result.Entries)
			}
			assert.Empty(t, result.Paging.NextCursor)
			assert.Equal(t, 1, opened)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestRawQueryServiceCursorRetainsRowsAndMetadata(t *testing.T) {
	for _, tc := range []struct{ name, sourceIdentifier string }{
		{"three-part backtick-quoted name", "`external`.`sales.eu`.`orders`"},
		{"two-part double-quoted name", `"APP"."ORDERS"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, rs, cs, cf := mysqlRawServices(t)
			resource := builderTestResource()
			resource.SourceIdentifier = tc.sourceIdentifier
			mysqlRawMetadata(rs, cs, resource, "test-table")
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			mock.ExpectQuery("SELECT retained").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(2).AddRow(3)).RowsWillBeClosed()
			base := vmock.NewMockTableConnector(gomock.NewController(t))
			base.EXPECT().Close(gomock.Any()).Return(nil)
			opened := 0
			connector := &sqlCursorConnector{TableConnector: base, open: func(ctx context.Context, q *sb.SelectBuilder) (*sql.Rows, error) {
				opened++
				assert.EqualValues(t, 1, q.OffsetPart)
				assert.Nil(t, q.LimitPart)
				assert.Equal(t, resource.SourceIdentifier, q.FromPart.(*sb.Table).SourceIdentifier)
				return db.QueryContext(ctx, "SELECT retained")
			}}
			cs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalogWithConnectorType("test-table")).Return(connector, nil)
			first, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Query: "SELECT id FROM {{orders}} ORDER BY id", QueryFormat: interfaces.QueryFormatSQL, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Offset: 1, Limit: 1}})
			require.NoError(t, err)
			require.NotNil(t, first.Paging.NextCursor)
			assert.Equal(t, []map[string]any{{"id": int64(2)}}, first.Entries)
			expectPhysicalSQLCursorReady(rs, cs, cf, "test-table", resource)
			second, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor}})
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"id": int64(3)}}, second.Entries)
			assert.Equal(t, first.Columns, second.Columns)
			assert.Nil(t, second.Paging.NextCursor)
			assert.Equal(t, 1, opened)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
	for _, tc := range []struct {
		name         string
		availability interfaces.ConnectorAvailability
		status       int
		code         string
	}{
		{"connector disabled", interfaces.ConnectorAvailability{Available: true}, http.StatusConflict, verrors.VegaBackend_Connector_Disabled},
		{"connector entitlement denied", interfaces.ConnectorAvailability{Enabled: true, RequiredEdition: licverify.EditionProfessional}, http.StatusForbidden, verrors.VegaBackend_Connector_EntitlementDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, rs, cs, cf := mysqlRawServices(t)
			resource := builderTestResource()
			mysqlRawMetadata(rs, cs, resource)
			openedContexts := mysqlRawCursorRows(t, cs, "SELECT `id` FROM `sales.eu`.`order.items`",
				sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).AddRow(3).AddRow(4), nil, nil)
			ctx := compileTestContext()
			first, err := svc.Execute(ctx, &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
				Query: "SELECT id FROM {{orders}}", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}})
			require.NoError(t, err)
			require.NotNil(t, first.Paging.NextCursor)
			opened := <-openedContexts
			session := retainedCursor(t, ctx, *first.Paging.NextCursor)

			expectRawQueryResources(rs, []string{resource.ID}, resource)
			catalog := mysqlSQLExecutionTestCatalog(resource.CatalogID)
			catalog.UpdateTime = 7
			cs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(catalog, nil)
			cf.EXPECT().GetConnectorAvailability("mysql").Return(tc.availability)
			request := &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor}}
			result, err := svc.Execute(ctx, request)
			assert.Nil(t, result)
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, tc.status, failure.HTTPCode)
			assert.Equal(t, tc.code, failure.ErrorCode)
			assert.Equal(t, 1, session.PageOffset)
			assert.Zero(t, rawQueryCursorSessions.ActiveCount())
			assert.ErrorIs(t, opened.ctx.Err(), context.Canceled)
			assert.Error(t, opened.rows.Scan(new(any)))
		})
	}
}

func (p *sqlTestViewService) PrepareSQLQuery(ctx context.Context, query *sb.SelectBuilder,
	direct []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
	if query == nil {
		return nil, errors.New("expected a SQL select builder")
	}
	if p.prepare == nil {
		return nil, errors.New("unexpected SQL view preparation")
	}
	return p.prepare(ctx, query, direct)
}

func (p *sqlTestViewService) ValidateSQLCursor(ctx context.Context, direct []*interfaces.Resource,
	binding any) error {
	if binding != sqlTestViewBinding {
		return fmt.Errorf("unexpected SQL view binding: %v", binding)
	}
	if p.validateView != nil {
		return p.validateView(ctx, direct)
	}
	return nil
}

func (p *sqlTestViewService) ValidateSQLCursorSources(ctx context.Context, direct []*interfaces.Resource,
	binding any, catalog *interfaces.Catalog, conn interfaces.TableConnector) error {
	if binding != sqlTestViewBinding {
		return fmt.Errorf("unexpected SQL view binding: %v", binding)
	}
	if p.validateSources != nil {
		return p.validateSources(ctx, direct, catalog, conn)
	}
	return nil
}

func (p *sqlTestViewService) NormalizeSQLViewData(ctx context.Context, view *interfaces.Resource, result *interfaces.ResourceDataQueryResult) error {
	if p.normalize != nil {
		return p.normalize(ctx, view, result)
	}
	return nil
}

func (p *sqlTestViewService) ApplySQLViewProbe(_ context.Context, _ *interfaces.SQLViewDraft,
	result *interfaces.ResourceDataQueryResult, queryErr error) (*interfaces.PreparedSQLQuery, error) {
	if p.applyProbe != nil {
		return nil, p.applyProbe(result, queryErr)
	}
	return nil, queryErr
}

func (*sqlTestViewService) FinishSQLViewDraft(context.Context, *interfaces.SQLViewDraft, *interfaces.ResourceDataQueryResult, error) error {
	return errors.New("SQL view draft completion is not expected")
}

func registerSQLTestViewService(t *testing.T, prepare func(context.Context, *sb.SelectBuilder, []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error)) *sqlTestViewService {
	t.Helper()
	previous := resourcelogic.GetLogicalViewService()
	service := &sqlTestViewService{prepare: prepare}
	resourcelogic.SetLogicalViewService(service)
	t.Cleanup(func() { resourcelogic.SetLogicalViewService(previous) })
	return service
}

func sqlExtensionTestResources() (*interfaces.Resource, *interfaces.Resource) {
	virtual := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "virtual"}, CatalogID: "logical", Category: interfaces.ResourceCategoryLogicalView,
		Enabled: true, Status: interfaces.ResourceStatusActive, UpdateTime: 21,
		SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}}}
	physical := builderTestResource()
	physical.ID, physical.SourceIdentifier = "hidden", "`hidden`"
	return virtual, physical
}

// sqlTestPrepare 模拟扩展交回改写后的查询和来源元数据。
func sqlTestPrepare(source *interfaces.Resource, catalog *interfaces.Catalog, conn interfaces.TableConnector) func(context.Context, *sb.SelectBuilder, []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
	return func(_ context.Context, query *sb.SelectBuilder, _ []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
		for _, table := range sqlBuilderTables(query) {
			if table.ResourceID == "virtual" {
				table.ResourceID = source.ID
			}
		}
		return &interfaces.PreparedSQLQuery{Query: query, Sources: []*interfaces.Resource{source}, ViewBinding: sqlTestViewBinding, Catalog: catalog, Conn: conn}, nil
	}
}

func TestRawQueryServicePrepareExtendedSQLBuilder(t *testing.T) {
	t.Run("requires a catalog from the SQL extension before creating a connector", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		virtual, physical := sqlExtensionTestResources()
		expectRawQueryResources(rs, []string{virtual.ID}, virtual)
		registerSQLTestViewService(t, sqlTestPrepare(physical, nil, nil))
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{virtual}}",
		})
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusBadRequest)
	})
	t.Run("requires the extension to supply its connector", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		virtual, physical := sqlExtensionTestResources()
		expectRawQueryResources(rs, []string{virtual.ID}, virtual)
		registerSQLTestViewService(t, sqlTestPrepare(physical, mysqlSQLExecutionTestCatalog(physical.CatalogID), nil))
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{virtual}}",
		})
		assert.Nil(t, prepared)
		assertHTTPError(t, err, http.StatusBadRequest)
	})
	t.Run("uses the extension connector to execute the expanded view", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		virtual, physical := sqlExtensionTestResources()
		expectRawQueryResources(rs, []string{virtual.ID}, virtual)
		conn := vmock.NewMockTableConnector(gomock.NewController(t))
		catalog := &interfaces.Catalog{
			EntityMetadata: interfaces.EntityMetadata{ID: physical.CatalogID},
			Enabled:        true, Category: interfaces.ConnectorCategoryTable, ConnectorType: "mysql",
		}
		registerSQLTestViewService(t, sqlTestPrepare(physical, catalog, conn))
		gomock.InOrder(
			conn.EXPECT().ExecuteSQLBuilder(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, query *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
					assert.Equal(t, physical.SourceIdentifier, query.FromPart.(*sb.Table).SourceIdentifier)
					return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": int64(1)}}}, nil
				}),
			conn.EXPECT().Close(gomock.Any()).Return(nil),
		)
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{virtual}}",
		})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": int64(1)}}, result.Entries)
	})
	t.Run("reports a non-table connector", func(t *testing.T) {
		svc, rs, catalogs, _ := mysqlRawServices(t)
		physical := builderTestResource()
		catalog := mysqlSQLExecutionTestCatalog(physical.CatalogID)
		expectRawQueryResources(rs, []string{physical.ID}, physical)
		expectRawSQLCatalog(catalogs, catalog)
		catalogs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalog).Return(nil, factory.ErrConnectorNotTable)
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{orders}}",
		})
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusInternalServerError)
		var failure *httperrors.HTTPError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, verrors.VegaBackend_Resource_InternalError, failure.ErrorCode)
	})
	t.Run("public preparation diagnostics survive the query response", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		virtual, _ := sqlExtensionTestResources()
		expectRawQueryResources(rs, []string{virtual.ID}, virtual)
		metadata := map[string]any{"FieldName": "customer_id", "FieldFeatureType": "keyword"}
		failure := httperrors.NewHTTPError(compileTestContext(), http.StatusBadRequest, verrors.VegaBackend_Resource_Duplicated_FieldFeatureType).
			WithMetadata(metadata).
			WithErrorDetails(map[string]any{"fields": []string{"customer_id"}, "reason": "source_field_mismatch"})
		registerSQLTestViewService(t, func(context.Context, *sb.SelectBuilder, []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
			return nil, failure
		})
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{virtual}}",
		})
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusBadRequest)
		var response map[string]any
		require.NoError(t, json.Unmarshal([]byte(err.Error()), &response))
		assert.Equal(t, failure.ErrorCode, response["error_code"])
		assert.Equal(t, metadata, response["metadata"])
		assert.Equal(t, map[string]any{"fields": []any{"customer_id"}, "reason": "source_field_mismatch"}, response["error_details"])
		assert.Contains(t, response["description"], "customer_id")
	})
	for _, tc := range []struct {
		name, input string
		directTable bool
		count       int
	}{
		{"single source", "SELECT id FROM {{virtual}}", false, 1},
		{"repeated sources", "SELECT a.id,b.id FROM {{virtual}} a JOIN {{virtual}} b ON a.id=b.id", false, 2},
		{"joined direct Table", "SELECT v.id,o.id FROM {{virtual}} v JOIN {{orders}} o ON v.id=o.id", true, 2},
		{"UNION direct Table", "SELECT id FROM {{virtual}} UNION ALL SELECT id FROM {{orders}}", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, rs, _, _ := mysqlRawServices(t)
			virtual, hidden := sqlExtensionTestResources()
			physical := builderTestResource()
			virtual.CatalogID = physical.CatalogID
			physical.SourceMetadata = map[string]any{"name": "orders"}
			ids, resources := []string{virtual.ID}, []*interfaces.Resource{virtual}
			if tc.directTable {
				ids, resources = append(ids, physical.ID), append(resources, physical)
			}
			expectRawQueryResources(rs, ids, resources...)
			catalog := mysqlSQLExecutionTestCatalog(hidden.CatalogID)
			connector := vmock.NewMockTableConnector(gomock.NewController(t))
			registerSQLTestViewService(t, func(ctx context.Context, query *sb.SelectBuilder, got []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
				assert.Equal(t, resources, got)
				if tc.directTable {
					for _, table := range sqlBuilderTables(query) {
						if table.ResourceID == physical.ID {
							assert.Equal(t, "orders", table.SourceName)
							assert.Equal(t, []string{"id", "created"}, table.ColumnNames)
							assert.Equal(t, physical.SourceIdentifier, table.SourceIdentifier)
						}
					}
				}
				return sqlTestPrepare(hidden, catalog, connector)(ctx, query, got)
			})
			prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: tc.input})
			require.NoError(t, err)
			assert.Same(t, connector, prepared.Conn)
			assert.Equal(t, ids, sqlResourceIDs(prepared.Resources))
			assert.Equal(t, hidden.CatalogID, prepared.Catalog.ID)
			assert.Equal(t, hidden.CatalogID, prepared.Catalog.ID)
			assert.Equal(t, sqlTestViewBinding, prepared.ViewBinding)
			states := map[string]interfaces.CursorResourceState{
				hidden.ID: {UpdateTime: hidden.UpdateTime, Category: hidden.Category},
			}
			if tc.directTable {
				states[physical.ID] = interfaces.CursorResourceState{UpdateTime: physical.UpdateTime, Category: physical.Category}
			}
			assert.Equal(t, states, sqlResourceStates(prepared.Sources))
			tables := sqlBuilderTables(prepared.Query)
			require.Len(t, tables, tc.count)
			for _, table := range tables {
				assert.NotEmpty(t, table.SourceIdentifier)
			}
			if tc.name == "repeated sources" {
				assert.NotSame(t, tables[0], tables[1])
				assert.Equal(t, hidden.SourceIdentifier, tables[0].SourceIdentifier)
				assert.Equal(t, hidden.SourceIdentifier, tables[1].SourceIdentifier)
			}
		})
	}
	t.Run("extension can reuse a direct Table without declaring it as a hidden source", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		virtual, _ := sqlExtensionTestResources()
		physical := builderTestResource()
		virtual.CatalogID = physical.CatalogID
		expectRawQueryResources(rs, []string{virtual.ID, physical.ID}, virtual, physical)
		catalog := mysqlSQLExecutionTestCatalog(physical.CatalogID)
		conn := vmock.NewMockTableConnector(gomock.NewController(t))
		registerSQLTestViewService(t, func(ctx context.Context, query *sb.SelectBuilder, direct []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
			prepared, err := sqlTestPrepare(physical, catalog, conn)(ctx, query, direct)
			prepared.Sources = nil
			return prepared, err
		})
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
			Query: "SELECT a.id,b.id FROM {{virtual}} a JOIN {{orders}} b ON a.id=b.id"})
		require.NoError(t, err)
		assert.Equal(t, map[string]interfaces.CursorResourceState{
			physical.ID: {UpdateTime: physical.UpdateTime, Category: physical.Category},
		}, sqlResourceStates(prepared.Sources))
		assert.Equal(t, sqlTestViewBinding, prepared.ViewBinding)
		assert.Len(t, sqlBuilderTables(prepared.Query), 2)
	})

	t.Run("all direct permissions precede extension invocation", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		registerSQLTestViewService(t, func(context.Context, *sb.SelectBuilder, []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
			t.Fatal("permission denial must stop before the extension")
			return nil, errors.New("unexpected extension invocation")
		})
		denial := httperrors.NewHTTPError(compileTestContext(), http.StatusForbidden, httperrors.PublicError_Forbidden)
		rs.EXPECT().GetAuthorizedResources(gomock.Any(), []string{"orders", "virtual"}, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, denial)
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
			Query: "SELECT id FROM {{orders}} UNION SELECT id FROM {{virtual}}"})
		assert.Nil(t, prepared)
		assert.ErrorIs(t, err, denial)
		assert.Equal(t, []string{"orders", "virtual"}, RawQueryErrorResourceIDs(err))
	})
	t.Run("rejects direct sources in different catalogs before invoking the extension", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		virtual, _ := sqlExtensionTestResources()
		physical := builderTestResource()
		physical.CatalogID = "other-catalog"
		expectRawQueryResources(rs, []string{virtual.ID, physical.ID}, virtual, physical)
		registerSQLTestViewService(t, func(context.Context, *sb.SelectBuilder, []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
			t.Fatal("cross-catalog query reached the extension")
			return nil, errors.New("unexpected extension invocation")
		})
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{virtual}} UNION SELECT id FROM {{orders}}",
		})
		assert.Nil(t, prepared)
		assertHTTPError(t, err, http.StatusNotImplemented)
		var failure *httperrors.HTTPError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, verrors.VegaBackend_Query_MultiCatalogNotSupported, failure.ErrorCode)
		assert.Equal(t, "unsupported_view_sql_source", failure.Metadata["reason"])
	})
	t.Run("unsupported direct categories paired with views are terminal", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		virtual, _ := sqlExtensionTestResources()
		index := builderTestResource()
		index.Category = interfaces.ResourceCategoryIndex
		expectRawQueryResources(rs, []string{virtual.ID, index.ID}, virtual, index)
		prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
			Query: "SELECT id FROM {{virtual}} UNION SELECT id FROM {{orders}}"})
		assert.Nil(t, prepared)
		var failure *httperrors.HTTPError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
		assert.Equal(t, "unsupported_view_sql_source", failure.Metadata["reason"])
	})
	for _, invalid := range []string{"nil result", "nil binding", "duplicate source", "undeclared source", "non Table", "disabled source", "built in source", "cross Catalog", "non-Table Catalog"} {
		t.Run("reject extension "+invalid, func(t *testing.T) {
			svc, rs, _, _ := mysqlRawServices(t)
			virtual, hidden := sqlExtensionTestResources()
			physical := builderTestResource()
			input := "SELECT id FROM {{virtual}}"
			status := http.StatusBadRequest
			ids, resources := []string{virtual.ID}, []*interfaces.Resource{virtual}
			if invalid == "cross Catalog" {
				virtual.CatalogID = physical.CatalogID
				hidden.CatalogID = "other"
				input += " UNION SELECT id FROM {{orders}}"
				ids, resources, status = append(ids, physical.ID), append(resources, physical), http.StatusNotImplemented
			}
			expectRawQueryResources(rs, ids, resources...)
			registerSQLTestViewService(t, func(ctx context.Context, query *sb.SelectBuilder, direct []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
				if invalid == "nil result" {
					return nil, nil //nolint:nilnil // 模拟扩展违反非空结果契约，验证执行器拒绝。
				}
				catalog := mysqlSQLExecutionTestCatalog(hidden.CatalogID)
				connector := vmock.NewMockTableConnector(gomock.NewController(t))
				connector.EXPECT().Close(gomock.Any()).Return(nil)
				prepared, err := sqlTestPrepare(hidden, catalog, connector)(ctx, query, direct)
				switch invalid {
				case "nil binding":
					prepared.ViewBinding = nil
				case "duplicate source":
					prepared.Sources = append(prepared.Sources, hidden)
				case "undeclared source":
					prepared.Sources = nil
				case "non Table":
					hidden.Category = interfaces.ResourceCategoryIndex
				case "disabled source":
					hidden.Enabled = false
					status = http.StatusConflict
				case "built in source":
					hidden.Builtin = true
					status = http.StatusForbidden
				case "non-Table Catalog":
					prepared.Catalog.Category = interfaces.ConnectorCategoryIndex
				}
				return prepared, err
			})
			prepared, err := svc.prepareSQLQuery(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: input})
			assert.Nil(t, prepared)
			assertHTTPError(t, err, status)
			if invalid == "cross Catalog" {
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, "unsupported_view_sql_source", failure.Metadata["reason"])
			}
		})
	}
	t.Run("hidden source warnings are not public response warnings", func(t *testing.T) {
		svc, rs, _, _ := mysqlRawServices(t)
		virtual, hidden := sqlExtensionTestResources()
		hidden.Name, hidden.Status = "private physical source", interfaces.ResourceStatusDeprecated
		expectRawQueryResources(rs, []string{virtual.ID}, virtual)
		base := vmock.NewMockTableConnector(gomock.NewController(t))
		base.EXPECT().Close(gomock.Any()).Return(nil)
		conn := &builderConnector{
			TableConnector: base,
			run: func(context.Context, *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": int64(1)}}}, nil
			},
		}
		catalog := mysqlSQLExecutionTestCatalog(hidden.CatalogID)
		registerSQLTestViewService(t, sqlTestPrepare(hidden, catalog, conn))
		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT id FROM {{virtual}}"})
		require.NoError(t, err)
		assert.Equal(t, []string{virtual.ID}, result.ResourceIDs)
		assert.Empty(t, result.Warnings)
	})
}

func newSQLExtensionCursorTest(t *testing.T) *sqlExtensionCursorTest {
	t.Helper()
	state := &sqlExtensionCursorTest{}
	state.svc, state.rs, state.cs, state.cf = mysqlRawServices(t)
	state.virtual, state.physical = sqlExtensionTestResources()
	state.catalog = mysqlSQLExecutionTestCatalog(state.physical.CatalogID)
	state.catalog.UpdateTime = 7
	conn, opened := newSQLTestCursorConnector(t, "mysql", "SELECT `id` FROM `hidden`", sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).AddRow(3), nil, nil)
	service := registerSQLTestViewService(t, sqlTestPrepare(state.physical, state.catalog, conn))
	service.validateView = func(_ context.Context, direct []*interfaces.Resource) error {
		assert.Equal(t, []*interfaces.Resource{state.virtual}, direct)
		return state.viewValidationErr
	}
	service.validateSources = func(_ context.Context, direct []*interfaces.Resource, catalog *interfaces.Catalog, cursorConn interfaces.TableConnector) error {
		assert.Same(t, conn, cursorConn)
		state.validatorCalls++
		require.Len(t, direct, 1)
		assert.Equal(t, state.virtual.ID, direct[0].ID)
		assert.Same(t, state.catalog, catalog)
		return state.validatorErr
	}
	expectRawQueryResources(state.rs, []string{state.virtual.ID}, state.virtual)
	first, err := state.svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
		Query: "SELECT id FROM {{virtual}}", Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2}})
	require.NoError(t, err)
	require.NotNil(t, first.Paging.NextCursor)
	assert.Equal(t, []string{state.virtual.ID}, first.ResourceIDs)
	assert.Equal(t, 0, state.validatorCalls)
	state.token = *first.Paging.NextCursor
	state.session = retainedCursor(t, compileTestContext(), state.token)
	assert.Equal(t, sqlTestViewBinding, state.session.ViewCursorBinding)
	state.opened = <-opened
	return state
}

func assertSQLExtensionCursorReleased(t *testing.T, state *sqlExtensionCursorTest) {
	t.Helper()
	assert.Zero(t, rawQueryCursorSessions.ActiveCount())
	assert.ErrorIs(t, state.opened.ctx.Err(), context.Canceled)
	assert.Error(t, state.opened.rows.Scan(new(any)))
	assert.Equal(t, 2, state.session.PageOffset)
}

func expectSQLExtensionRetry(state *sqlExtensionCursorTest) {
	expectRawQueryResources(state.rs, []string{state.virtual.ID}, state.virtual)
	gomock.InOrder(
		state.cs.EXPECT().InternalGetByID(gomock.Any(), state.catalog.ID, false).Return(state.catalog, nil),
		state.cf.EXPECT().GetConnectorAvailability(state.catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
		state.rs.EXPECT().InternalGetByID(gomock.Any(), nil, state.physical.ID).Return(state.physical, nil),
		state.cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), gomock.Cond(func(catalog *interfaces.Catalog) bool {
			return catalog == state.catalog
		})).Return(state.catalog, nil),
	)
}

func TestRawQueryServiceSQLViewCursorBinding(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			state := newSQLExtensionCursorTest(t)
			state.validatorErr = httperrors.NewHTTPError(compileTestContext(), status, verrors.VegaBackend_Query_ExecuteFailed).
				WithErrorDetails("private extension source diagnostics").
				WithMetadata(map[string]any{"source": "private hidden source"})
			expectRawQueryResources(state.rs, []string{state.virtual.ID}, state.virtual)
			state.cs.EXPECT().InternalGetByID(gomock.Any(), state.catalog.ID, gomock.Any()).
				DoAndReturn(func(ctx context.Context, _ string, decrypt bool) (*interfaces.Catalog, error) {
					if decrypt {
						return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Catalog_InvalidParameter_SensitiveFieldNotEncrypted)
					}
					return state.catalog, nil
				})
			state.cf.EXPECT().GetConnectorAvailability(state.catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
			result, err := state.svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: state.token}})
			assert.Nil(t, result)
			assertHTTPError(t, err, status)
			assert.NotContains(t, err.Error(), "private")
			assert.Equal(t, 1, state.validatorCalls)
			if status != http.StatusInternalServerError {
				assertSQLExtensionCursorReleased(t, state)
				return
			}
			_ = retainedCursor(t, compileTestContext(), state.token)
			assert.NoError(t, state.opened.ctx.Err())
			state.validatorErr = nil
			expectSQLExtensionRetry(state)
			result, err = state.svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: state.token}})
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"id": int64(3)}}, result.Entries)
			assert.Equal(t, 2, state.validatorCalls)
			assertSQLExtensionCursorReleased(t, state)
		})
	}
	t.Run("direct permission revocation precedes validator and metadata", func(t *testing.T) {
		state := newSQLExtensionCursorTest(t)
		denial := httperrors.NewHTTPError(compileTestContext(), http.StatusForbidden, httperrors.PublicError_Forbidden)
		state.rs.EXPECT().GetAuthorizedResources(gomock.Any(), []string{state.virtual.ID}, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, denial)
		result, err := state.svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: state.token}})
		assert.Nil(t, result)
		assert.ErrorIs(t, err, denial)
		assert.Equal(t, []string{state.virtual.ID}, RawQueryErrorResourceIDs(err))
		assert.Equal(t, 0, state.validatorCalls)
		assertSQLExtensionCursorReleased(t, state)
	})
	t.Run("view license revocation precedes a transient Catalog error", func(t *testing.T) {
		state := newSQLExtensionCursorTest(t)
		state.viewValidationErr = httperrors.NewHTTPError(compileTestContext(), http.StatusForbidden, httperrors.PublicError_Forbidden)
		expectRawQueryResources(state.rs, []string{state.virtual.ID}, state.virtual)
		catalogReads := 0
		state.cs.EXPECT().InternalGetByID(gomock.Any(), state.catalog.ID, false).
			DoAndReturn(func(context.Context, string, bool) (*interfaces.Catalog, error) {
				catalogReads++
				return nil, errors.New("Catalog metadata temporarily unavailable")
			}).AnyTimes()
		result, err := state.svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: state.token}})
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusForbidden)
		assert.Zero(t, catalogReads)
		assertSQLExtensionCursorReleased(t, state)
	})
	t.Run("connector disabled precedes a transient view dependency error", func(t *testing.T) {
		state := newSQLExtensionCursorTest(t)
		state.validatorErr = errors.New("physical Table metadata temporarily unavailable")
		expectRawQueryResources(state.rs, []string{state.virtual.ID}, state.virtual)
		state.cs.EXPECT().InternalGetByID(gomock.Any(), state.catalog.ID, false).Return(state.catalog, nil)
		state.cf.EXPECT().GetConnectorAvailability(state.catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true})
		result, err := state.svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: state.token}})
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusConflict)
		assert.Zero(t, state.validatorCalls)
		assertSQLExtensionCursorReleased(t, state)
	})
	t.Run("requires the view service on continuation", func(t *testing.T) {
		state := newSQLExtensionCursorTest(t)
		withoutLogicalViewService(t)
		expectRawQueryResources(state.rs, []string{state.virtual.ID}, state.virtual)
		result, err := state.svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: state.token}})
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusConflict)
		assert.Equal(t, 0, state.validatorCalls)
		assertSQLExtensionCursorReleased(t, state)
	})
	for _, phase := range []string{"Catalog", "physical Table", "Catalog credentials"} {
		t.Run(phase+" temporary read error is safe and retryable", func(t *testing.T) {
			state := newSQLExtensionCursorTest(t)
			expectRawQueryResources(state.rs, []string{state.virtual.ID}, state.virtual)
			switch phase {
			case "Catalog":
				failure := httperrors.NewHTTPError(compileTestContext(), http.StatusInternalServerError, verrors.VegaBackend_Catalog_InternalError_GetFailed).
					WithErrorDetails("private physical catalog database diagnostics")
				state.cs.EXPECT().InternalGetByID(gomock.Any(), state.catalog.ID, false).Return(nil, failure)
			case "physical Table":
				gomock.InOrder(
					state.cs.EXPECT().InternalGetByID(gomock.Any(), state.catalog.ID, false).Return(state.catalog, nil),
					state.cf.EXPECT().GetConnectorAvailability(state.catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
					state.rs.EXPECT().InternalGetByID(gomock.Any(), nil, state.physical.ID).Return(nil, errors.New("private physical Table metadata failure")),
				)
			case "Catalog credentials":
				failure := httperrors.NewHTTPError(compileTestContext(), http.StatusBadRequest, verrors.VegaBackend_Catalog_InvalidParameter_SensitiveFieldNotEncrypted).
					WithErrorDetails("private credential diagnostics")
				gomock.InOrder(
					state.cs.EXPECT().InternalGetByID(gomock.Any(), state.catalog.ID, false).Return(state.catalog, nil),
					state.cf.EXPECT().GetConnectorAvailability(state.catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
					state.rs.EXPECT().InternalGetByID(gomock.Any(), nil, state.physical.ID).Return(state.physical, nil),
					state.cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), state.catalog).Return(nil, failure),
				)
			}
			result, err := state.svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: state.token}})
			assert.Nil(t, result)
			assertHTTPError(t, err, http.StatusInternalServerError)
			assert.NotContains(t, err.Error(), "private")
			_ = retainedCursor(t, compileTestContext(), state.token)
			assert.NoError(t, state.opened.ctx.Err())
			expectSQLExtensionRetry(state)
			result, err = state.svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: state.token}})
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"id": int64(3)}}, result.Entries)
			assertSQLExtensionCursorReleased(t, state)
		})
	}
	t.Run("unregistered Table connector is retryable", func(t *testing.T) {
		state := newSQLExtensionCursorTest(t)
		expectRawQueryResources(state.rs, []string{state.virtual.ID}, state.virtual)
		state.cs.EXPECT().InternalGetByID(gomock.Any(), state.catalog.ID, false).Return(state.catalog, nil)
		state.cf.EXPECT().GetConnectorAvailability(state.catalog.ConnectorType).Return(interfaces.ConnectorAvailability{})
		result, err := state.svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: state.token}})
		assert.Nil(t, result)
		var failure *httperrors.HTTPError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, http.StatusServiceUnavailable, failure.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_InternalError, failure.ErrorCode)
		_ = retainedCursor(t, compileTestContext(), state.token)
		assert.NoError(t, state.opened.ctx.Err())

		expectSQLExtensionRetry(state)
		result, err = state.svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: state.token}})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": int64(3)}}, result.Entries)
		assertSQLExtensionCursorReleased(t, state)
	})
}

func TestRawQueryServiceSQLSourceAvailability(t *testing.T) {
	for _, change := range []string{"unavailable", "unavailable and disabled", "disabled", "nil factory", "physical version", "physical category", "physical missing", "Catalog version"} {
		t.Run(change+" invalidates retained Rows", func(t *testing.T) {
			state := newSQLExtensionCursorTest(t)
			expectRawQueryResources(state.rs, []string{state.virtual.ID}, state.virtual)
			status, code := http.StatusConflict, verrors.VegaBackend_Query_ExecuteFailed
			availability := interfaces.ConnectorAvailability{Available: true, Enabled: true}
			switch change {
			case "unavailable", "unavailable and disabled":
				availability.Available = false
				availability.Enabled = change == "unavailable"
				availability.RequiredEdition = licverify.EditionProfessional
				status, code = http.StatusForbidden, verrors.VegaBackend_Connector_EntitlementDenied
			case "disabled":
				availability.Enabled = false
				code = verrors.VegaBackend_Connector_Disabled
			case "nil factory":
				state.svc.cf = nil
				status, code = http.StatusForbidden, verrors.VegaBackend_Connector_EntitlementDenied
			case "physical version":
				state.physical.UpdateTime++
			case "physical category":
				state.physical.Category = interfaces.ResourceCategoryIndex
			case "Catalog version":
				state.catalog.UpdateTime++
			}
			state.cs.EXPECT().InternalGetByID(gomock.Any(), state.catalog.ID, false).Return(state.catalog, nil)
			physicalReads := 0
			switch change {
			case "unavailable", "unavailable and disabled", "disabled", "nil factory":
				state.rs.EXPECT().InternalGetByID(gomock.Any(), nil, state.physical.ID).
					DoAndReturn(func(context.Context, *sql.Tx, string) (*interfaces.Resource, error) {
						physicalReads++
						return nil, errors.New("physical Table metadata unavailable")
					}).AnyTimes()
				if change != "nil factory" {
					state.cf.EXPECT().GetConnectorAvailability(state.catalog.ConnectorType).Return(availability)
				}
			case "physical version", "physical category", "physical missing":
				physical := state.physical
				if change == "physical missing" {
					physical = nil
				}
				gomock.InOrder(
					state.cf.EXPECT().GetConnectorAvailability(state.catalog.ConnectorType).Return(availability),
					state.rs.EXPECT().InternalGetByID(gomock.Any(), nil, state.physical.ID).Return(physical, nil),
				)
			}
			result, err := state.svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: state.token}})
			assert.Nil(t, result)
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, status, failure.HTTPCode)
			assert.Equal(t, code, failure.ErrorCode)
			assert.Zero(t, physicalReads)
			assertSQLExtensionCursorReleased(t, state)
		})
	}
}

func TestRawQueryServiceSQLSourceCountAndLogicalLimits(t *testing.T) {
	svc, rs, _, _ := mysqlRawServices(t)
	virtual, hidden := sqlExtensionTestResources()
	hidden.SchemaDefinition = append(hidden.SchemaDefinition, &interfaces.Property{Name: "tenant", OriginalName: "tenant", Type: interfaces.DataType_String, OriginalType: "VARCHAR(32)"})
	physical := builderTestResource()
	virtual.CatalogID = physical.CatalogID
	expectRawQueryResources(rs, []string{virtual.ID, physical.ID}, virtual, physical)
	catalog := mysqlSQLExecutionTestCatalog(hidden.CatalogID)
	conn := vmock.NewMockTableConnector(gomock.NewController(t))
	registerSQLTestViewService(t, func(_ context.Context, query *sb.SelectBuilder, _ []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
		union := query.FromPart.(*sb.Union)
		union.Left.FromPart = &sb.Subquery{Alias: "prepared", Query: sb.Select(
			&sb.Alias{Expr: &sb.Column{Name: "order.id"}, Name: "id"},
		).From(&sb.Table{ResourceID: hidden.ID}).Where(
			&sb.Eq{Left: &sb.Column{Name: "tenant"}, Right: &sb.Param{Value: "bound"}},
		)}
		return &interfaces.PreparedSQLQuery{
			Query: query, Sources: []*interfaces.Resource{hidden}, ViewBinding: sqlTestViewBinding, Catalog: catalog, Conn: conn,
		}, nil
	})
	conn.EXPECT().Close(gomock.Any()).Return(nil)
	reads := 0
	conn.EXPECT().ExecuteSQLBuilder(gomock.Any(), gomock.Any()).Times(2).
		DoAndReturn(func(_ context.Context, query *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
			reads++
			text, args, err := mysql.ToSql(query)
			require.NoError(t, err)
			assert.Equal(t, []any{"bound"}, args)
			assert.Contains(t, text, "UNION ALL")
			assert.Contains(t, text, "WHERE (`tenant` = ?)")
			if reads == 1 {
				assert.True(t, strings.HasPrefix(text, "SELECT COUNT(*)"), text)
				inner := query.FromPart.(*sb.Subquery)
				assert.Equal(t, "_raw_query_total", inner.Alias)
				require.NotNil(t, inner.Query.LimitPart)
				assert.EqualValues(t, 3, *inner.Query.LimitPart)
				assert.Zero(t, inner.Query.OffsetPart)
				assert.Contains(t, text, "LIMIT 3")
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{rawQueryTotalCountColumn: int64(3)}}}, nil
			}
			assert.True(t, strings.HasSuffix(text, "LIMIT 1 OFFSET 1"), text)
			return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": int64(2)}}}, nil
		})
	result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{QueryFormat: interfaces.QueryFormatSQL,
		Query:     "SELECT id FROM {{virtual}} UNION ALL SELECT `order.id` AS id FROM {{orders}} ORDER BY id LIMIT 3",
		NeedTotal: true, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1, Offset: 1}})
	require.NoError(t, err)
	require.NotNil(t, result.TotalCount)
	assert.EqualValues(t, 3, *result.TotalCount)
	assert.Equal(t, []map[string]any{{"id": int64(2)}}, result.Entries)
	assert.Equal(t, []string{virtual.ID, physical.ID}, result.ResourceIDs)
}
