// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package raw_query

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func mysqlSQLExecutionTestCatalog(id string) *interfaces.Catalog {
	return &interfaces.Catalog{
		EntityMetadata: interfaces.EntityMetadata{ID: id},
		Category:       interfaces.ConnectorCategoryTable,
		ConnectorType:  "mysql",
		Enabled:        true,
	}
}

func expectSQLExecutionConnector(catalogs *vmock.MockCatalogService, catalog *interfaces.Catalog, connector interfaces.TableConnector) {
	catalogs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalog).Return(connector, nil)
}

func TestRawQueryServiceRunSQLDraft(t *testing.T) {
	registerService := func(t *testing.T, ctrl *gomock.Controller) *vmock.MockLogicalViewService {
		t.Helper()
		previous := resourcelogic.GetLogicalViewService()
		service := vmock.NewMockLogicalViewService(ctrl)
		resourcelogic.SetLogicalViewService(service)
		t.Cleanup(func() { resourcelogic.SetLogicalViewService(previous) })
		return service
	}
	for _, tc := range []struct {
		name         string
		withPrepared bool
		err          error
	}{
		{name: "one connector for the schema and sample"},
		{name: "uses the supplied connector for the schema and sample", withPrepared: true},
		{name: "sample failure closes the supplied connector", withPrepared: true, err: errors.New("private driver error")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, cs, _ := mysqlRawServices(t)
			svc.cl = query_control.NewConcurrencyLimiter(query_control.ConcurrencyConfig{
				Enabled: true,
				Global:  query_control.GlobalConcurrencyConfig{MaxConcurrentQueries: 1},
			})
			source := builderTestResource()
			catalog := mysqlSQLExecutionTestCatalog(source.CatalogID)
			catalog.ConnectorCfg = interfaces.ConnectorConfig{"option": "stored"}
			ctrl := gomock.NewController(t)
			service := registerService(t, ctrl)
			conn := vmock.NewMockTableConnector(ctrl)
			sample := sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID})
			probe := sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}).Limit(0)
			draft := &interfaces.SQLViewDraft{Probe: &interfaces.PreparedSQLQuery{
				Query: probe, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1}, QueryTimeoutSec: 1,
				Resources: []*interfaces.Resource{source}, Sources: []*interfaces.Resource{source}, Catalog: catalog,
			}}
			followUp := &interfaces.PreparedSQLQuery{
				Query: sample, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 4}, QueryTimeoutSec: 1,
			}
			probeResult := &interfaces.ResourceDataQueryResult{Columns: []interfaces.ColumnInfo{{Name: "id"}}}
			sampleResult := &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": int64(1)}}}
			var calls []any
			if tc.withPrepared {
				draft.Probe.Conn = conn
			} else {
				calls = append(calls, cs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalog).Return(conn, nil))
			}
			calls = append(calls,
				conn.EXPECT().ExecuteSQLBuilder(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, query *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
						require.NotNil(t, query.LimitPart)
						assert.Zero(t, *query.LimitPart)
						return probeResult, nil
					}),
				service.EXPECT().ApplySQLViewProbe(gomock.Any(), draft, probeResult, nil).Return(followUp, nil),
				conn.EXPECT().ExecuteSQLBuilder(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, query *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
						require.NotNil(t, query.LimitPart)
						assert.EqualValues(t, 4, *query.LimitPart)
						return sampleResult, tc.err
					}),
				service.EXPECT().FinishSQLViewDraft(gomock.Any(), draft, gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, _ *interfaces.SQLViewDraft, result *interfaces.ResourceDataQueryResult, queryErr error) error {
						if tc.err == nil {
							assert.Same(t, sampleResult, result)
							assert.NoError(t, queryErr)
						} else {
							assert.Nil(t, result)
							assertHTTPError(t, queryErr, http.StatusInternalServerError)
						}
						return queryErr
					}),
				conn.EXPECT().Close(gomock.Any()).Return(nil),
			)
			gomock.InOrder(calls...)
			err := svc.RunSQLDraft(compileTestContext(), draft)
			if tc.err == nil {
				require.NoError(t, err)
			} else {
				assertHTTPError(t, err, http.StatusInternalServerError)
				assert.NotContains(t, err.Error(), tc.err.Error())
			}
			assert.Empty(t, sample.FromPart.(*sb.Table).SourceIdentifier)
			assert.Nil(t, draft.Probe.Conn)
			assert.Equal(t, interfaces.ConnectorConfig{"option": "stored"}, draft.Probe.Catalog.ConnectorCfg)
			assert.Zero(t, rawQueryCursorSessions.ActiveCount())
		})
	}
	t.Run("invalid draft closes its supplied connector", func(t *testing.T) {
		svc, _, _, _ := mysqlRawServices(t)
		conn := vmock.NewMockTableConnector(gomock.NewController(t))
		conn.EXPECT().Close(gomock.Any()).Return(nil)
		draft := &interfaces.SQLViewDraft{Probe: &interfaces.PreparedSQLQuery{Conn: conn}}
		assertHTTPError(t, svc.RunSQLDraft(compileTestContext(), draft), http.StatusBadRequest)
		assert.Nil(t, draft.Probe.Conn)
	})
	t.Run("a failed probe reaches the planner before the connector closes", func(t *testing.T) {
		svc, _, cs, _ := mysqlRawServices(t)
		ctx := compileTestContext()
		source := builderTestResource()
		catalog := mysqlSQLExecutionTestCatalog(source.CatalogID)
		ctrl := gomock.NewController(t)
		service := registerService(t, ctrl)
		conn := vmock.NewMockTableConnector(ctrl)
		expectSQLExecutionConnector(cs, catalog, conn)
		draft := &interfaces.SQLViewDraft{Probe: &interfaces.PreparedSQLQuery{
			Query:     sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
			Resources: []*interfaces.Resource{source}, Sources: []*interfaces.Resource{source}, Catalog: catalog,
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1},
		}}
		planErr := errors.New("source changed during probe")
		gomock.InOrder(
			conn.EXPECT().ExecuteSQLBuilder(gomock.Any(), gomock.Any()).Return(nil, errors.New("probe failed")),
			service.EXPECT().ApplySQLViewProbe(gomock.Any(), draft, nil, gomock.Any()).
				DoAndReturn(func(_ context.Context, _ *interfaces.SQLViewDraft, _ *interfaces.ResourceDataQueryResult, probeErr error) (*interfaces.PreparedSQLQuery, error) {
					assertHTTPError(t, probeErr, http.StatusInternalServerError)
					return nil, planErr
				}),
			conn.EXPECT().Close(gomock.Any()).Return(nil),
		)
		assert.ErrorIs(t, svc.RunSQLDraft(ctx, draft), planErr)
	})
}

func TestRawQueryServiceInternalExecuteSQL(t *testing.T) {
	t.Run("stored catalog credentials fail as a source execution error", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		view, source := sqlExtensionTestResources()
		catalog := mysqlSQLExecutionTestCatalog(source.CatalogID)
		ctx := compileTestContext()
		expectRawQueryResources(rs, []string{view.ID}, view)
		cs.EXPECT().PrepareTableConnectorForExecution(gomock.Any(), catalog).
			Return(nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Catalog_InvalidParameter_SensitiveFieldNotEncrypted).
				WithErrorDetails("private credential diagnostics"))
		result, err := svc.InternalExecuteSQL(ctx, &interfaces.PreparedSQLQuery{
			Query:       sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
			Sources:     []*interfaces.Resource{source},
			Resources:   []*interfaces.Resource{view},
			Catalog:     catalog,
			ViewBinding: sqlTestViewBinding,
		})

		assert.Nil(t, result)
		var failure *httperrors.HTTPError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, http.StatusInternalServerError, failure.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Query_ExecuteFailed, failure.ErrorCode)
		assert.NotContains(t, err.Error(), "private credential diagnostics")
	})

	t.Run("rejects a stale resource before executing its first page", func(t *testing.T) {
		for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
			t.Run(string(mode), func(t *testing.T) {
				svc, rs, _, _ := mysqlRawServices(t)
				view, source := sqlExtensionTestResources()
				expectRawQueryResources(rs, []string{view.ID}, view)
				stale := *view
				stale.UpdateTime--
				conn := vmock.NewMockTableConnector(gomock.NewController(t))
				conn.EXPECT().Close(gomock.Any()).Return(nil)
				result, err := svc.InternalExecuteSQL(compileTestContext(), &interfaces.PreparedSQLQuery{
					Query:       sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
					Sources:     []*interfaces.Resource{source},
					Catalog:     mysqlSQLExecutionTestCatalog(source.CatalogID),
					Conn:        conn,
					Paging:      interfaces.PagingRequest{Mode: mode, Limit: 1},
					Resources:   []*interfaces.Resource{&stale},
					ViewBinding: sqlTestViewBinding,
				})
				assert.Nil(t, result)
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, http.StatusConflict, failure.HTTPCode)
				assert.Equal(t, verrors.VegaBackend_Query_CursorResourceChanged, failure.ErrorCode)
				assert.Zero(t, rawQueryCursorSessions.ActiveCount())
			})
		}
	})

	t.Run("executes a draft against the supplied physical source", func(t *testing.T) {
		svc, _, cs, _ := mysqlRawServices(t)
		source := builderTestResource()
		service := registerSQLTestViewService(t, nil)
		service.applyProbe = func(result *interfaces.ResourceDataQueryResult, queryErr error) error {
			require.NoError(t, queryErr)
			assert.Equal(t, []map[string]any{{"id": int64(1)}}, result.Entries)
			assert.Equal(t, []string{source.ID}, result.ResourceIDs)
			return nil
		}
		catalog := mysqlSQLExecutionTestCatalog(source.CatalogID)
		conn := vmock.NewMockTableConnector(gomock.NewController(t))
		expectSQLExecutionConnector(cs, catalog, conn)
		conn.EXPECT().Close(gomock.Any()).Return(nil)
		conn.EXPECT().ExecuteSQLBuilder(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, query *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
				assert.Equal(t, source.SourceIdentifier, query.FromPart.(*sb.Table).SourceIdentifier)
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": int64(1)}}}, nil
			},
		)

		err := svc.RunSQLDraft(compileTestContext(), &interfaces.SQLViewDraft{Probe: &interfaces.PreparedSQLQuery{
			Query:     sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
			Resources: []*interfaces.Resource{source},
			Sources:   []*interfaces.Resource{source},
			Catalog:   catalog,
			Paging:    interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1},
		}})
		require.NoError(t, err)
	})

	t.Run("checks the build definition when the view revision has advanced", func(t *testing.T) {
		for _, changed := range []bool{false, true} {
			t.Run(fmt.Sprintf("definition changed %t", changed), func(t *testing.T) {
				svc, rs, _, _ := mysqlRawServices(t)
				view, source := sqlExtensionTestResources()
				catalog := mysqlSQLExecutionTestCatalog(source.CatalogID)
				expectRawQueryResources(rs, []string{view.ID}, view)
				validationCalls := 0
				service := registerSQLTestViewService(t, nil)
				service.validateView = func(ctx context.Context, resources []*interfaces.Resource) error {
					validationCalls++
					assert.Equal(t, []*interfaces.Resource{view}, resources)
					if changed {
						return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_CursorResourceChanged)
					}
					return nil
				}
				previous := *view
				previous.UpdateTime--
				prepared := &interfaces.PreparedSQLQuery{
					Query:          sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
					Sources:        []*interfaces.Resource{source},
					Catalog:        catalog,
					Paging:         interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
					Resources:      []*interfaces.Resource{&previous},
					FullIndexBuild: true,
					ViewBinding:    sqlTestViewBinding,
				}
				err := svc.prepareSQLExecution(compileTestContext(), prepared, true)
				assert.Equal(t, 1, validationCalls)
				if changed {
					assertHTTPError(t, err, http.StatusConflict)
				} else {
					require.NoError(t, err)
					assert.Equal(t, sqlTestViewBinding, prepared.ViewBinding)
				}
			})
		}
	})

	t.Run("executes two physical sources in the same catalog", func(t *testing.T) {
		svc, _, cs, _ := mysqlRawServices(t)
		first, second := builderTestResource(), builderTestResource()
		second.ID, second.SourceIdentifier = "archive", "archive_orders"
		service := registerSQLTestViewService(t, nil)
		service.applyProbe = func(result *interfaces.ResourceDataQueryResult, queryErr error) error {
			require.NoError(t, queryErr)
			assert.Equal(t, []string{first.ID, second.ID}, result.ResourceIDs)
			return nil
		}
		catalog := mysqlSQLExecutionTestCatalog(first.CatalogID)
		conn := vmock.NewMockTableConnector(gomock.NewController(t))
		expectSQLExecutionConnector(cs, catalog, conn)
		conn.EXPECT().Close(gomock.Any()).Return(nil)
		conn.EXPECT().ExecuteSQLBuilder(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, query *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
				tables := sqlBuilderTables(query)
				require.Len(t, tables, 2)
				assert.Equal(t, first.SourceIdentifier, tables[0].SourceIdentifier)
				assert.Equal(t, second.SourceIdentifier, tables[1].SourceIdentifier)
				return &interfaces.ResourceDataQueryResult{}, nil
			},
		)
		branch := func(resource *interfaces.Resource) *sb.SelectBuilder {
			return sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: resource.ID})
		}
		err := svc.RunSQLDraft(compileTestContext(), &interfaces.SQLViewDraft{Probe: &interfaces.PreparedSQLQuery{
			Query:     sb.UnionQuery(branch(first), branch(second), true),
			Sources:   []*interfaces.Resource{first, second},
			Resources: []*interfaces.Resource{first, second},
			Catalog:   catalog,
		}})
		require.NoError(t, err)
	})

	t.Run("requires valid physical sources and single-page paging for a draft", func(t *testing.T) {
		source := builderTestResource()
		for _, tc := range []struct {
			name    string
			sources []*interfaces.Resource
			mode    interfaces.PagingMode
		}{
			{name: "missing source"},
			{name: "duplicate sources", sources: []*interfaces.Resource{source, source}},
			{name: "cursor mode", sources: []*interfaces.Resource{source}, mode: interfaces.PagingModeCursor},
		} {
			t.Run(tc.name, func(t *testing.T) {
				svc, _, cs, _ := mysqlRawServices(t)
				registerSQLTestViewService(t, nil)
				catalog := mysqlSQLExecutionTestCatalog(source.CatalogID)
				if tc.name == "duplicate sources" {
					conn := vmock.NewMockTableConnector(gomock.NewController(t))
					expectSQLExecutionConnector(cs, catalog, conn)
					conn.EXPECT().Close(gomock.Any()).Return(nil)
				}
				err := svc.RunSQLDraft(compileTestContext(), &interfaces.SQLViewDraft{Probe: &interfaces.PreparedSQLQuery{
					Query:     sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
					Resources: []*interfaces.Resource{source},
					Sources:   tc.sources,
					Catalog:   catalog,
					Paging:    interfaces.PagingRequest{Mode: tc.mode, Limit: 1},
				}})
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
				assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, failure.ErrorCode)
				assert.Zero(t, rawQueryCursorSessions.ActiveCount())
			})
		}
	})
}

func TestRawQueryServiceSortMetadata(t *testing.T) {
	for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
		for _, implicit := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/implicit=%t", mode, implicit), func(t *testing.T) {
				svc, rs, cs, cf := mysqlRawServices(t)
				registerSQLTestViewService(t, nil)
				view, source := sqlExtensionTestResources()
				catalog := mysqlSQLExecutionTestCatalog(source.CatalogID)
				expectRawQueryResources(rs, []string{view.ID}, view)
				mock := nativeSQLConnectorMocks(t, cs, catalog.ConnectorType, 1)[0]
				statement := "SELECT `id` FROM `hidden` ORDER BY `id` ASC"
				rows := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("BIGINT", int64(0))).AddRow(1)
				if mode == interfaces.PagingModeCursor {
					mock.ExpectBegin()
					rows.AddRow(2)
				} else {
					statement += " LIMIT 1"
				}
				mock.ExpectQuery("SELECT COUNT(*) AS `_raw_query_total_count` FROM (SELECT `id` FROM `hidden`) AS `_raw_query_total`").
					WithoutArgs().WillReturnRows(sqlmock.NewRows([]string{rawQueryTotalCountColumn}).AddRow(2)).RowsWillBeClosed()
				mock.ExpectQuery(statement).WithoutArgs().WillReturnRows(rows).RowsWillBeClosed()
				if mode == interfaces.PagingModeCursor {
					mock.ExpectRollback()
				}
				mock.ExpectClose()

				column := &sb.Column{Name: "id"}
				query := sb.Select(column).From(&sb.Table{ResourceID: source.ID}).
					OrderBy(sb.Order{Expr: column, Implicit: implicit})
				result, err := svc.InternalExecuteSQL(compileTestContext(), &interfaces.PreparedSQLQuery{
					Sources: []*interfaces.Resource{source}, ViewBinding: sqlTestViewBinding,
					Catalog:   catalog,
					Query:     query,
					Resources: []*interfaces.Resource{view},
					NeedTotal: true, Paging: interfaces.PagingRequest{Mode: mode, Limit: 1},
				})
				require.NoError(t, err)
				require.NotNil(t, result.TotalCount)
				assert.EqualValues(t, 2, *result.TotalCount)
				assert.Equal(t, !implicit, result.IsSorted)
				assert.Empty(t, query.FromPart.(*sb.Table).SourceIdentifier)
				if mode == interfaces.PagingModeCursor {
					require.NotNil(t, result.Paging.NextCursor)
					// Later changes to the caller's builder do not affect the stored cursor.
					query.OrderByPart = nil
					expectRawQueryResources(rs, []string{view.ID}, view)
					cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
					cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
					cf.EXPECT().GetConnectorAvailability("mysql").Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
					rs.EXPECT().InternalGetByID(gomock.Any(), nil, source.ID).Return(source, nil)
					result, err = svc.ContinueResourceSQL(compileTestContext(), view, *result.Paging.NextCursor)
					require.NoError(t, err)
					require.NotNil(t, result.TotalCount)
					assert.EqualValues(t, 2, *result.TotalCount)
					assert.Equal(t, !implicit, result.IsSorted)
					assert.Nil(t, result.Paging.NextCursor)
				}
			})
		}
	}
}

func TestRawQueryServiceInternalSQLConcurrencyLimit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		globalLimit int
		saturate    func(*interfaces.Catalog) query_control.AcquireParams
	}{
		{"global", 1, func(*interfaces.Catalog) query_control.AcquireParams {
			return query_control.AcquireParams{CatalogID: "another-catalog"}
		}},
		{"physical catalog", 2, func(catalog *interfaces.Catalog) query_control.AcquireParams {
			return query_control.AcquireParams{CatalogID: catalog.ID, MaxConcurrentQueries: 1}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, rs, cs, cf := mysqlRawServices(t)
			registerSQLTestViewService(t, nil)
			view, source := sqlExtensionTestResources()
			view.CatalogID = "logical-catalog"
			catalog := mysqlSQLExecutionTestCatalog(source.CatalogID)
			catalog.ConnectorCfg = interfaces.ConnectorConfig{"concurrent": int64(1)}
			svc.cl = query_control.NewConcurrencyLimiter(query_control.ConcurrencyConfig{
				Enabled: true,
				Global:  query_control.GlobalConcurrencyConfig{MaxConcurrentQueries: tc.globalLimit},
			})
			ctx := compileTestContext()

			expectPage := func(continuation bool) {
				expectRawQueryResources(rs, []string{view.ID}, view)
				if continuation {
					cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
					cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
					cf.EXPECT().GetConnectorAvailability("mysql").Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
					rs.EXPECT().InternalGetByID(gomock.Any(), nil, source.ID).Return(source, nil)
				}
			}
			expectRateLimited := func(request *interfaces.PreparedSQLQuery) {
				t.Helper()
				release, err := svc.cl.Acquire(tc.saturate(catalog))
				require.NoError(t, err)
				defer release()

				var result *interfaces.ResourceDataQueryResult
				if request.ViewBinding == nil && request.Paging.Cursor == "" {
					conn := vmock.NewMockTableConnector(gomock.NewController(t))
					expectSQLExecutionConnector(cs, catalog, conn)
					conn.EXPECT().Close(gomock.Any()).Return(nil)
					err = svc.RunSQLDraft(ctx, &interfaces.SQLViewDraft{Probe: request})
				} else {
					expectPage(request.Paging.Cursor != "")
					if request.Paging.Cursor != "" {
						result, err = svc.ContinueResourceSQL(ctx, view, request.Paging.Cursor)
					} else {
						result, err = svc.InternalExecuteSQL(ctx, request)
					}
				}
				require.Nil(t, result)
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, http.StatusTooManyRequests, failure.HTTPCode)
				require.Equal(t, verrors.VegaBackend_Query_ConcurrencyLimitExceeded, failure.ErrorCode)
				require.NotContains(t, fmt.Sprint(failure.ErrorDetails), catalog.ID)
			}

			draft := &interfaces.PreparedSQLQuery{
				Query:     sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
				Sources:   []*interfaces.Resource{source},
				Resources: []*interfaces.Resource{source},
				Catalog:   catalog,
				Paging:    interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1},
			}
			expectRateLimited(draft) // 保存时的单行校验。
			draft.Query.Limit(0)
			expectRateLimited(draft) // 预览时的零行字段探测。
			draft.Query.RemoveLimit()
			draft.Paging.Limit = 20
			expectRateLimited(draft) // 预览时的样例查询。

			request := &interfaces.PreparedSQLQuery{
				Query:       sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
				Sources:     []*interfaces.Resource{source},
				Catalog:     catalog,
				Resources:   []*interfaces.Resource{view},
				ViewBinding: sqlTestViewBinding,
				Paging:      interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1},
			}
			expectRateLimited(request)
			request.Paging.Mode = interfaces.PagingModeCursor
			expectRateLimited(request)
			require.Zero(t, rawQueryCursorSessions.ActiveCount())

			expectPage(false)
			mock := nativeSQLConnectorMocks(t, cs, catalog.ConnectorType, 1)[0]
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT `id` FROM `hidden`").WithoutArgs().
				WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2)).RowsWillBeClosed()
			mock.ExpectRollback()
			mock.ExpectClose()

			first, err := svc.InternalExecuteSQL(ctx, request)
			require.NoError(t, err)
			require.Equal(t, []map[string]any{{"id": int64(1)}}, first.Entries)
			require.NotNil(t, first.Paging.NextCursor)
			cursor := *first.Paging.NextCursor
			expectRateLimited(&interfaces.PreparedSQLQuery{Paging: interfaces.PagingRequest{Cursor: cursor}})
			expectPage(true)
			second, err := svc.ContinueResourceSQL(ctx, view, cursor)
			require.NoError(t, err)
			require.Equal(t, []map[string]any{{"id": int64(2)}}, second.Entries)
			require.Nil(t, second.Paging.NextCursor)
		})
	}
}

func TestRawQueryServiceSQLViewCursorNormalization(t *testing.T) {
	for _, continuation := range []bool{false, true} {
		name := "first page"
		if continuation {
			name = "continuation"
		}
		t.Run(name, func(t *testing.T) {
			svc, rs, cs, cf := mysqlRawServices(t)
			viewService := registerSQLTestViewService(t, nil)
			ctx := compileTestContext()
			view, source := sqlExtensionTestResources()
			catalog := mysqlSQLExecutionTestCatalog(source.CatalogID)
			prepared := &interfaces.PreparedSQLQuery{
				Query:       sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
				Resources:   []*interfaces.Resource{view},
				Sources:     []*interfaces.Resource{source},
				Catalog:     catalog,
				Paging:      interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
				ViewBinding: sqlTestViewBinding,
			}

			ctrl := gomock.NewController(t)
			base := vmock.NewMockTableConnector(ctrl)
			opener := vmock.NewMockTableReadSessionConnector(ctrl)
			stream := vmock.NewMockQueryPageSession(ctrl)
			conn := &struct {
				*vmock.MockTableConnector
				*vmock.MockTableReadSessionConnector
			}{base, opener}
			expectRawQueryResources(rs, []string{view.ID}, view)
			expectSQLExecutionConnector(cs, catalog, conn)
			calls := []any{
				opener.EXPECT().OpenSQLRead(gomock.Any(), gomock.Any(), nil, time.Duration(0)).Return(stream, nil),
			}
			if continuation {
				calls = append(calls, stream.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{
					Entries: []map[string]any{{"id": int64(1)}},
					HasMore: true,
				}, nil))
			}
			badPage := &interfaces.QueryPage{Entries: []map[string]any{{"id": "invalid value"}}, HasMore: true}
			gomock.InOrder(append(calls,
				stream.EXPECT().ReadPage(gomock.Any(), 1).Return(badPage, nil),
				stream.EXPECT().Close().Return(nil),
				base.EXPECT().Close(gomock.Any()).Return(nil),
			)...)

			var cursor string
			var session *interfaces.CursorSession
			normalizeErr := httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError)
			normalize := func(_ context.Context, current *interfaces.Resource, result *interfaces.ResourceDataQueryResult) error {
				assert.Same(t, view, current)
				assert.Equal(t, badPage.Entries, result.Entries)
				assert.Nil(t, result.Paging)
				if continuation {
					assert.Equal(t, 1, session.PageOffset)
					acquired, err := rawQueryCursorSessions.Acquire(ctx, cursor)
					if err == nil {
						rawQueryCursorSessions.Release(acquired)
					}
					var failure *httperrors.HTTPError
					require.ErrorAs(t, err, &failure)
					assert.Equal(t, verrors.VegaBackend_Query_CursorInUse, failure.ErrorCode)
				}
				return normalizeErr
			}
			var result *interfaces.ResourceDataQueryResult
			var err error
			if continuation {
				viewService.normalize = func(_ context.Context, _ *interfaces.Resource, page *interfaces.ResourceDataQueryResult) error {
					page.QuerySource = interfaces.ResourceQueryFromSource
					return nil
				}
				first, firstErr := svc.InternalExecuteSQL(ctx, prepared)
				require.NoError(t, firstErr)
				assert.Equal(t, interfaces.ResourceQueryFromSource, first.QuerySource)
				require.NotNil(t, first.Paging.NextCursor)
				cursor = *first.Paging.NextCursor
				session = retainedCursor(t, ctx, cursor)
				expectRawQueryResources(rs, []string{view.ID}, view)
				cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
				cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
				rs.EXPECT().InternalGetByID(gomock.Any(), nil, source.ID).Return(source, nil)
				cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
				viewService.normalize = normalize
				result, err = svc.ContinueResourceSQL(ctx, view, cursor)
			} else {
				viewService.normalize = normalize
				result, err = svc.InternalExecuteSQL(ctx, prepared)
			}
			assert.Nil(t, result)
			assert.ErrorIs(t, err, normalizeErr)
			assert.Zero(t, rawQueryCursorSessions.ActiveCount())
			if continuation {
				retry, err := svc.ContinueResourceSQL(ctx, view, cursor)
				assert.Nil(t, retry)
				assertHTTPError(t, err, http.StatusNotFound)
			}
		})
	}
}

func TestRawQueryServiceResourceDataCursorOwner(t *testing.T) {
	svc, rs, cs, cf := mysqlRawServices(t)
	registerSQLTestViewService(t, nil)
	rawQueryCursorSessions = query_control.NewCursorSessionManager(10, 1)
	view, source := sqlExtensionTestResources()
	catalog := mysqlSQLExecutionTestCatalog(source.CatalogID)
	for range 3 {
		expectRawQueryResources(rs, []string{view.ID}, view)
	}
	ctx := compileTestContext()
	proxyContext := func(caller string) context.Context {
		original := context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: caller, Type: "user"})
		return interfaces.WithProxyAccount(original, interfaces.AccountInfo{ID: "proxy", Type: "app"})
	}
	openCursor := func(owner string) (*interfaces.ResourceDataQueryResult, error) {
		return svc.InternalExecuteSQL(proxyContext(owner), &interfaces.PreparedSQLQuery{
			Query:   sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
			Sources: []*interfaces.Resource{source}, ViewBinding: sqlTestViewBinding,
			Catalog:   catalog,
			Resources: []*interfaces.Resource{view},
			Paging:    interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
		})
	}
	mysqlRawCursorRows(t, cs, "SELECT `id` FROM `hidden`", sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2), nil, nil)
	first, err := openCursor("caller-a")
	require.NoError(t, err)
	require.NotNil(t, first.Paging.NextCursor)
	limited := vmock.NewMockTableConnector(gomock.NewController(t))
	expectSQLExecutionConnector(cs, catalog, limited)
	limited.EXPECT().Close(gomock.Any()).Return(nil)
	_, err = openCursor("caller-a")
	assertHTTPError(t, err, http.StatusTooManyRequests)
	mysqlRawCursorRows(t, cs, "SELECT `id` FROM `hidden`", sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2), nil, nil)
	second, err := openCursor("caller-b")
	require.NoError(t, err)
	require.NotNil(t, second.Paging.NextCursor)
	assert.Equal(t, interfaces.AccountInfo{ID: "caller-a", Type: "user"}, retainedCursor(t, proxyContext("caller-a"), *first.Paging.NextCursor).Owner)
	assert.Equal(t, interfaces.AccountInfo{ID: "caller-b", Type: "user"}, retainedCursor(t, proxyContext("caller-b"), *second.Paging.NextCursor).Owner)

	forbiddenCtx := context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "another-account"})
	_, err = svc.ContinueResourceSQL(forbiddenCtx, view, *first.Paging.NextCursor)
	assertHTTPError(t, err, http.StatusForbidden)

	cursor := *first.Paging.NextCursor
	differentType := context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "caller-a", Type: "app"})
	for _, wrongCaller := range []context.Context{proxyContext("caller-b"), ctx, differentType} {
		result, err := svc.ContinueResourceSQL(wrongCaller, view, cursor)
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusForbidden)
	}

	expectRawQueryResources(rs, []string{view.ID}, view)
	cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
	cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
	cf.EXPECT().GetConnectorAvailability("mysql").Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
	rs.EXPECT().InternalGetByID(gomock.Any(), nil, source.ID).Return(source, nil)
	currentProxyCtx := interfaces.WithProxyAccount(proxyContext("caller-a"), interfaces.AccountInfo{ID: "another-proxy", Type: "app"})
	result, err := svc.Execute(currentProxyCtx, &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: cursor}})
	assert.Nil(t, result)
	assertHTTPError(t, err, http.StatusConflict)
	result, err = svc.ContinueResourceSQL(currentProxyCtx, view, cursor)
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"id": int64(2)}}, result.Entries)
	assert.Nil(t, result.Paging.NextCursor)

	assertHTTPError(t, rawQueryCursorSessions.CloseCursorSession(ctx, *second.Paging.NextCursor), http.StatusForbidden)
	originalCtx := context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "caller-b", Type: "user"})
	require.NoError(t, rawQueryCursorSessions.CloseCursorSession(originalCtx, *second.Paging.NextCursor))
}

func TestSQLResourceDataCursorRejectsPublishedIndexRevision(t *testing.T) {
	svc, _, _, _ := mysqlRawServices(t)
	view, _ := sqlExtensionTestResources()
	ctx := cursorTestContext(t.Context(), "owner")
	session, err := rawQueryCursorSessions.Create(ctx, view.CatalogID, []string{view.ID}, 1, 0, 60)
	require.NoError(t, err)
	t.Cleanup(func() { rawQueryCursorSessions.Remove(session.ID) })
	reader := vmock.NewMockQueryPageSession(gomock.NewController(t))
	session.Lock()
	session.EntryPoint = interfaces.CursorEntryPointResourceData
	session.ResourceStates[view.ID] = interfaces.CursorResourceState{UpdateTime: view.UpdateTime}
	session.ReadSession = reader
	session.Unlock()

	published := *view
	published.LocalIndexName = "published"
	published.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
	published.UpdateTime++
	reader.EXPECT().Close().Return(nil)
	result, err := svc.ContinueResourceSQL(ctx, &published, session.ID)
	assert.Nil(t, result)
	var failure *httperrors.HTTPError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, http.StatusConflict, failure.HTTPCode)
	assert.Equal(t, verrors.VegaBackend_Query_CursorResourceChanged, failure.ErrorCode)

	_, err = svc.ContinueResourceSQL(ctx, &published, session.ID)
	assertHTTPError(t, err, http.StatusNotFound)
}

func TestResourceDataCursorAfterViewModeSwitch(t *testing.T) {
	for _, wasSQL := range []bool{true, false} {
		t.Run(fmt.Sprintf("opened in SQL mode: %t", wasSQL), func(t *testing.T) {
			svc, _, _, _ := mysqlRawServices(t)
			view, source := sqlExtensionTestResources()
			ctx := cursorTestContext(t.Context(), "owner")
			manager := query_control.SharedCursorSessions()
			isolatedManager := rawQueryCursorSessions
			rawQueryCursorSessions = manager
			t.Cleanup(func() { rawQueryCursorSessions = isolatedManager })
			reader := vmock.NewMockQueryPageSession(gomock.NewController(t))
			var cursor string
			if wasSQL {
				session, err := manager.Create(ctx, source.CatalogID, []string{view.ID}, 1, 0, 60)
				require.NoError(t, err)
				cursor = session.ID
				session.Lock()
				session.EntryPoint = interfaces.CursorEntryPointResourceData
				session.ResourceStates[view.ID] = interfaces.CursorResourceState{UpdateTime: view.UpdateTime}
				session.ReadSession = reader
				session.Unlock()
			} else {
				params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 1}}
				runner := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, _ *interfaces.ResourceDataQueryParams,
					session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
					session.ReadSession = reader
					return &interfaces.ResourceDataQueryResult{HasMore: true}, nil
				})
				first, err := query_control.ExecuteInitialResourceDataCursor(ctx, view, nil, interfaces.ResourceCategoryIndex, params, runner)
				require.NoError(t, err)
				require.NotNil(t, first.Paging.NextCursor)
				cursor = *first.Paging.NextCursor
			}
			t.Cleanup(func() { manager.Remove(cursor) })

			changed := *view
			changed.UpdateTime++
			continueView := func(caller context.Context, current *interfaces.Resource) (*interfaces.ResourceDataQueryResult, error) {
				if wasSQL {
					return query_control.ExecuteResourceDataCursorContinuation(caller, current, source, cursor, nil)
				}
				return svc.ContinueResourceSQL(caller, current, cursor)
			}
			_, err := continueView(ctx, view)
			assertHTTPError(t, err, http.StatusNotFound)
			_, err = continueView(cursorTestContext(ctx, "other"), &changed)
			assertHTTPError(t, err, http.StatusForbidden)

			reader.EXPECT().Close().Return(nil)
			result, err := continueView(ctx, &changed)
			assert.Nil(t, result)
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, http.StatusConflict, failure.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_Query_CursorResourceChanged, failure.ErrorCode)
			_, err = continueView(ctx, &changed)
			assertHTTPError(t, err, http.StatusNotFound)
		})
	}
}

func TestOpenSQLBuilderCursorPreparedConnector(t *testing.T) {
	t.Run("requires a prepared table connector", func(t *testing.T) {
		session := &interfaces.CursorSession{SQLQuery: sb.Select(&sb.Column{Name: "id"})}
		prepared := &interfaces.PreparedSQLQuery{Catalog: &interfaces.Catalog{ConnectorType: "mysql"}}
		err := openSQLBuilderCursor(t.Context(), session, prepared)
		assertHTTPError(t, err, http.StatusBadRequest)
		assert.Nil(t, session.ReadConnector)
		assert.Nil(t, session.ReadSession)
	})
	t.Run("transfers the supplied connector to the reader", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		base := vmock.NewMockTableConnector(ctrl)
		opener := vmock.NewMockTableReadSessionConnector(ctrl)
		connector := &struct {
			*vmock.MockTableConnector
			*vmock.MockTableReadSessionConnector
		}{base, opener}
		reader := vmock.NewMockQueryPageSession(ctrl)
		statement := sb.Select(&sb.Column{Name: "id"})
		prepared := &interfaces.PreparedSQLQuery{Query: statement, Conn: connector}
		session := &interfaces.CursorSession{SQLQuery: statement}
		opener.EXPECT().OpenSQLRead(gomock.Any(), gomock.Any(), nil, time.Duration(0)).Return(reader, nil)

		require.NoError(t, openSQLBuilderCursor(t.Context(), session, prepared))
		assert.Nil(t, prepared.Conn)
		assert.Same(t, connector, session.ReadConnector)
		assert.Same(t, reader, session.ReadSession)
	})
}

func TestRawQueryServiceCountFailure(t *testing.T) {
	t.Run("reopens resource data cursor after the count connection is discarded", func(t *testing.T) {
		svc, rs, cs, _ := mysqlRawServices(t)
		registerSQLTestViewService(t, nil)
		view, source := sqlExtensionTestResources()
		catalog := mysqlSQLExecutionTestCatalog(source.CatalogID)
		expectRawQueryResources(rs, []string{view.ID}, view)

		ctrl := gomock.NewController(t)
		base := vmock.NewMockTableConnector(ctrl)
		opener := vmock.NewMockTableReadSessionConnector(ctrl)
		connector := struct {
			*vmock.MockTableConnector
			*vmock.MockTableReadSessionConnector
		}{base, opener}
		count, rows := vmock.NewMockQueryPageSession(ctrl), vmock.NewMockQueryPageSession(ctrl)
		expectSQLExecutionConnector(cs, catalog, &connector)
		gomock.InOrder(
			opener.EXPECT().OpenSQLRead(gomock.Any(), gomock.Any(), gomock.Not(gomock.Nil()), time.Minute).Return(count, nil),
			count.EXPECT().ReadTotal(gomock.Any()).Return(nil, fmt.Errorf("count connection lost: %w", driver.ErrBadConn)),
			count.EXPECT().Close().Return(fmt.Errorf("rollback connection lost: %w", driver.ErrBadConn)),
			opener.EXPECT().OpenSQLRead(gomock.Any(), gomock.Any(), gomock.Nil(), time.Minute).Return(rows, nil),
			rows.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{Entries: []map[string]any{{"id": int64(1)}}}, nil),
			rows.EXPECT().Close().Return(nil),
			base.EXPECT().Close(gomock.Any()).Return(nil),
		)
		result, err := svc.InternalExecuteSQL(compileTestContext(), &interfaces.PreparedSQLQuery{
			NeedTotal: true,
			Query:     sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
			Sources:   []*interfaces.Resource{source}, ViewBinding: sqlTestViewBinding,
			Catalog:         catalog,
			Resources:       []*interfaces.Resource{view},
			QueryTimeoutSec: 60,
			Paging:          interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
		})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": int64(1)}}, result.Entries)
		assert.Nil(t, result.TotalCount)
		assert.Nil(t, result.Paging.NextCursor)
		assert.Zero(t, rawQueryCursorSessions.ActiveCount())
	})

	for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
		for _, resourceData := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/resource_data=%t", mode, resourceData), func(t *testing.T) {
				svc, rs, cs, cf := mysqlRawServices(t)
				view, source := sqlExtensionTestResources()
				catalog := mysqlSQLExecutionTestCatalog(source.CatalogID)
				expectRawQueryResources(rs, []string{view.ID}, view)
				mock := nativeSQLConnectorMocks(t, cs, catalog.ConnectorType, 1)[0]
				if resourceData {
					registerSQLTestViewService(t, nil)
				} else {
					registerSQLTestViewService(t, func(ctx context.Context, query *sb.SelectBuilder, direct []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
						conn, err := cs.PrepareTableConnectorForExecution(ctx, catalog)
						if err != nil {
							return nil, err
						}
						return sqlTestPrepare(source, catalog, conn)(ctx, query, direct)
					})
				}

				statement := "SELECT `id` FROM `hidden`"
				count := "SELECT COUNT(*) AS `_raw_query_total_count` FROM (" + statement + ") AS `_raw_query_total`"
				if mode == interfaces.PagingModeCursor {
					mock.ExpectBegin()
				}
				countErr := errors.New("count unavailable")
				if resourceData && mode == interfaces.PagingModeCursor {
					countErr = context.DeadlineExceeded
				}
				mock.ExpectQuery(count).WillReturnError(countErr)
				if mode == interfaces.PagingModeCursor {
					rollback := mock.ExpectRollback()
					if resourceData {
						// The MySQL driver closes the connection on a query timeout.
						rollback.WillReturnError(context.DeadlineExceeded)
					}
				}
				if resourceData {
					rows := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("BIGINT", int64(0))).AddRow(1)
					if mode == interfaces.PagingModeCursor {
						mock.ExpectBegin()
						rows.AddRow(2)
					} else {
						statement += " LIMIT 1"
					}
					mock.ExpectQuery(statement).WithoutArgs().WillReturnRows(rows).RowsWillBeClosed()
					if mode == interfaces.PagingModeCursor {
						mock.ExpectRollback()
					}
				}
				mock.ExpectClose()

				ctx := compileTestContext()
				paging := interfaces.PagingRequest{Mode: mode, Limit: 1}
				if !resourceData {
					result, err := svc.Execute(ctx, &interfaces.RawQueryRequest{
						Query:       sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: view.ID}),
						QueryFormat: interfaces.QueryFormatSQL, NeedTotal: true, Paging: paging,
					})
					assertHTTPError(t, err, http.StatusInternalServerError)
					assert.Nil(t, result)
					assert.Zero(t, rawQueryCursorSessions.ActiveCount())
					return
				}
				req := &interfaces.PreparedSQLQuery{
					Query:   sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
					Sources: []*interfaces.Resource{source}, ViewBinding: sqlTestViewBinding,
					Catalog:   catalog,
					Resources: []*interfaces.Resource{view},
					NeedTotal: true, Paging: paging,
				}
				if mode == interfaces.PagingModeCursor {
					req.QueryTimeoutSec = interfaces.DefaultResourceTableCursorTimeoutSec
				}
				result, err := svc.InternalExecuteSQL(ctx, req)
				require.NoError(t, err)
				assert.Nil(t, result.TotalCount)
				assert.Equal(t, []map[string]any{{"id": int64(1)}}, result.Entries)
				if mode == interfaces.PagingModeCursor {
					require.NotNil(t, result.Paging.NextCursor)
					expectRawQueryResources(rs, []string{view.ID}, view)
					cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
					cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
					cf.EXPECT().GetConnectorAvailability("mysql").Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
					rs.EXPECT().InternalGetByID(gomock.Any(), nil, source.ID).Return(source, nil)
					result, err = svc.ContinueResourceSQL(compileTestContext(), view, *result.Paging.NextCursor)
					require.NoError(t, err)
					assert.Nil(t, result.TotalCount)
					assert.Equal(t, []map[string]any{{"id": int64(2)}}, result.Entries)
				}
				assert.Nil(t, result.Paging.NextCursor)
				assert.Zero(t, rawQueryCursorSessions.ActiveCount())
			})
		}
	}
}

func TestRawQueryServiceMultiSourceViewCursor(t *testing.T) {
	svc, resources, catalogs, connectors := mysqlRawServices(t)
	view, firstSource := sqlExtensionTestResources()
	secondSource := *firstSource
	secondSource.ID = "second-source"
	secondSource.SourceIdentifier = "`second`"
	secondSource.UpdateTime++
	catalog := mysqlSQLExecutionTestCatalog(firstSource.CatalogID)
	statement := "SELECT `v`.`id` FROM (SELECT `h`.`id` FROM `hidden` AS `h` INNER JOIN `second` AS `s` ON (`h`.`id` = `s`.`id`)) AS `v`"
	count := &sqlCursorCount{statement: "SELECT COUNT(*) AS `_raw_query_total_count` FROM (" + statement + ") AS `_raw_query_total`", total: 3}
	rows := sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).AddRow(3)
	conn, opened := newSQLTestCursorConnector(t, catalog.ConnectorType, statement, rows, nil, count)
	validated := 0
	continuationCatalog := *catalog
	service := registerSQLTestViewService(t, func(_ context.Context, query *sb.SelectBuilder, direct []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
		require.Equal(t, []*interfaces.Resource{view}, direct)
		query.FromPart = &sb.Subquery{Alias: "v", Query: sb.Select(&sb.Column{Qualifier: "h", Name: "id"}).
			From(&sb.Table{ResourceID: firstSource.ID, Alias: "h"}).
			Join(&sb.Table{ResourceID: secondSource.ID, Alias: "s"}, &sb.Eq{
				Left: &sb.Column{Qualifier: "h", Name: "id"}, Right: &sb.Column{Qualifier: "s", Name: "id"},
			})}
		return &interfaces.PreparedSQLQuery{
			Query: query, Sources: []*interfaces.Resource{firstSource, &secondSource}, ViewBinding: sqlTestViewBinding,
			Catalog: catalog, Conn: conn,
		}, nil
	})
	service.validateSources = func(_ context.Context, direct []*interfaces.Resource, currentCatalog *interfaces.Catalog, cursorConn interfaces.TableConnector) error {
		assert.Same(t, conn, cursorConn)
		validated++
		assert.Equal(t, []*interfaces.Resource{view}, direct)
		assert.Same(t, &continuationCatalog, currentCatalog)
		return nil
	}
	expectRawQueryResources(resources, []string{view.ID}, view)
	ctx := compileTestContext()
	first, err := svc.Execute(ctx, &interfaces.RawQueryRequest{
		QueryFormat: interfaces.QueryFormatSQL, Query: "SELECT v.id FROM {{virtual}} AS v", NeedTotal: true,
		Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
	})
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"id": int64(1)}}, first.Entries)
	require.NotNil(t, first.TotalCount)
	assert.EqualValues(t, 3, *first.TotalCount)
	assert.Equal(t, []string{view.ID}, first.ResourceIDs)
	require.NotNil(t, first.Paging.NextCursor)
	cursor := *first.Paging.NextCursor
	read := <-opened
	assert.Zero(t, validated)

	expectContinuation := func(currentSecondSource *interfaces.Resource) {
		expectRawQueryResources(resources, []string{view.ID}, view)
		catalogs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(&continuationCatalog, nil)
		connectors.EXPECT().GetConnectorAvailability("mysql").Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
		resources.EXPECT().InternalGetByID(gomock.Any(), nil, firstSource.ID).Return(firstSource, nil)
		resources.EXPECT().InternalGetByID(gomock.Any(), nil, secondSource.ID).Return(currentSecondSource, nil)
	}
	expectContinuation(&secondSource)
	catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), &continuationCatalog).Return(&continuationCatalog, nil)
	second, err := svc.Execute(ctx, &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: cursor}})
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"id": int64(2)}}, second.Entries)
	assert.Equal(t, first.TotalCount, second.TotalCount)
	require.NotNil(t, second.Paging.NextCursor)
	assert.Equal(t, cursor, *second.Paging.NextCursor)
	assert.NoError(t, read.ctx.Err())

	changedSource := secondSource
	changedSource.UpdateTime++
	expectContinuation(&changedSource)
	last, err := svc.Execute(ctx, &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: cursor}})
	assert.Nil(t, last)
	assertHTTPError(t, err, http.StatusConflict)
	assert.NotContains(t, err.Error(), secondSource.ID)
	assert.Equal(t, 2, validated)
	assert.Zero(t, rawQueryCursorSessions.ActiveCount())
	assert.ErrorIs(t, read.ctx.Err(), context.Canceled)
}
