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
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func TestRawQueryServiceInternalExecuteSQL(t *testing.T) {
	t.Run("rejects a stale resource before executing its first page", func(t *testing.T) {
		for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
			t.Run(string(mode), func(t *testing.T) {
				svc, rs, _, _ := mysqlRawServices(t)
				view, source := sqlExtensionTestResources()
				expectRawQueryResources(rs, []string{view.ID}, view)
				result, err := svc.InternalExecuteSQL(compileTestContext(), &interfaces.SQLExecutionRequest{
					Query:                  sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
					Sources:                []*interfaces.Resource{source},
					Paging:                 interfaces.PagingRequest{Mode: mode, Limit: 1},
					ResourceDataResourceID: view.ID,
					ResourceDataUpdateTime: view.UpdateTime - 1,
					ViewBinding:            sqlTestViewBinding,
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
		svc, _, cs, cf := mysqlRawServices(t)
		source := builderTestResource()
		catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: source.CatalogID}, Enabled: true, ConnectorType: "mysql"}
		cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
		base := vmock.NewMockTableConnector(gomock.NewController(t))
		base.EXPECT().Close(gomock.Any()).Return(nil)
		cf.EXPECT().CreateConnectorInstance(gomock.Any(), "mysql", gomock.Any()).Return(&builderConnector{
			TableConnector: base,
			run: func(_ context.Context, query *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
				assert.Equal(t, source.SourceIdentifier, query.FromPart.(*sb.Table).SourceIdentifier)
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": int64(1)}}}, nil
			},
		}, nil)

		result, err := svc.InternalExecuteSQL(compileTestContext(), &interfaces.SQLExecutionRequest{
			Query:   sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
			Sources: []*interfaces.Resource{source},
			Paging:  interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1},
		})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": int64(1)}}, result.Entries)
		assert.Equal(t, []string{source.ID}, result.ResourceIDs)
	})

	t.Run("checks the build definition when the view revision has advanced", func(t *testing.T) {
		for _, changed := range []bool{false, true} {
			t.Run(fmt.Sprintf("definition changed %t", changed), func(t *testing.T) {
				svc, rs, cs, _ := mysqlRawServices(t)
				view, source := sqlExtensionTestResources()
				expectRawQueryResources(rs, []string{view.ID}, view)
				if !changed {
					catalog := &interfaces.Catalog{
						EntityMetadata: interfaces.EntityMetadata{ID: source.CatalogID}, Enabled: true, ConnectorType: "mysql",
					}
					cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
				}
				validationCalls := 0
				service := registerSQLTestViewService(t, nil)
				service.validate = func(ctx context.Context, resources []*interfaces.Resource) error {
					validationCalls++
					assert.Equal(t, []*interfaces.Resource{view}, resources)
					if changed {
						return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_CursorResourceChanged)
					}
					return nil
				}
				prepared, err := svc.prepareSQLExecution(compileTestContext(), &interfaces.SQLExecutionRequest{
					Query:                  sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
					Sources:                []*interfaces.Resource{source},
					Paging:                 interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
					ResourceDataResourceID: view.ID,
					ResourceDataUpdateTime: view.UpdateTime - 1,
					FullIndexBuild:         true,
					ViewBinding:            sqlTestViewBinding,
				})
				assert.Equal(t, 1, validationCalls)
				if changed {
					assert.Nil(t, prepared)
					assertHTTPError(t, err, http.StatusConflict)
				} else {
					require.NoError(t, err)
					assert.Equal(t, sqlTestViewBinding, prepared.viewBinding)
				}
			})
		}
	})

	t.Run("executes two physical sources in the same catalog", func(t *testing.T) {
		svc, _, cs, cf := mysqlRawServices(t)
		first, second := builderTestResource(), builderTestResource()
		second.ID, second.SourceIdentifier = "archive", "archive_orders"
		catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: first.CatalogID}, Enabled: true, ConnectorType: "mysql"}
		cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
		base := vmock.NewMockTableConnector(gomock.NewController(t))
		base.EXPECT().Close(gomock.Any()).Return(nil)
		cf.EXPECT().CreateConnectorInstance(gomock.Any(), "mysql", gomock.Any()).Return(&builderConnector{
			TableConnector: base,
			run: func(_ context.Context, query *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
				tables := sqlBuilderTables(query)
				require.Len(t, tables, 2)
				assert.Equal(t, first.SourceIdentifier, tables[0].SourceIdentifier)
				assert.Equal(t, second.SourceIdentifier, tables[1].SourceIdentifier)
				return &interfaces.ResourceDataQueryResult{}, nil
			},
		}, nil)
		branch := func(resource *interfaces.Resource) *sb.SelectBuilder {
			return sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: resource.ID})
		}
		res, err := svc.InternalExecuteSQL(compileTestContext(), &interfaces.SQLExecutionRequest{
			Query:        sb.UnionQuery(branch(first), branch(second), true),
			Sources:      []*interfaces.Resource{first, second},
			DraftSources: []*interfaces.Resource{first, second},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{first.ID, second.ID}, res.ResourceIDs)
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
				svc, _, _, _ := mysqlRawServices(t)
				result, err := svc.InternalExecuteSQL(compileTestContext(), &interfaces.SQLExecutionRequest{
					Query:   sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
					Sources: tc.sources,
					Paging:  interfaces.PagingRequest{Mode: tc.mode, Limit: 1},
				})
				assert.Nil(t, result)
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
				catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: source.CatalogID}, Enabled: true, ConnectorType: "mysql"}
				expectRawQueryResources(rs, []string{view.ID}, view)
				cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
				connections := 1
				if mode == interfaces.PagingModeSingle {
					connections = 2
				}
				mocks := nativeSQLConnectorMocks(t, cf, "mysql", connections)
				statement := "SELECT `id` FROM `hidden` ORDER BY `id` ASC"
				rows := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("BIGINT", int64(0))).AddRow(1)
				if mode == interfaces.PagingModeCursor {
					mocks[0].ExpectBegin()
					rows.AddRow(2)
				} else {
					statement += " LIMIT 1"
				}
				mocks[0].ExpectQuery("SELECT COUNT(*) AS `_raw_query_total_count` FROM (SELECT `id` FROM `hidden`) AS `_raw_query_total`").
					WithoutArgs().WillReturnRows(sqlmock.NewRows([]string{rawQueryTotalCountColumn}).AddRow(2)).RowsWillBeClosed()
				if mode == interfaces.PagingModeSingle {
					mocks[0].ExpectClose()
				}
				mock := mocks[connections-1]
				mock.ExpectQuery(statement).WithoutArgs().WillReturnRows(rows).RowsWillBeClosed()
				if mode == interfaces.PagingModeCursor {
					mock.ExpectRollback()
				}
				mock.ExpectClose()

				column := &sb.Column{Name: "id"}
				query := sb.Select(column).From(&sb.Table{ResourceID: source.ID}).
					OrderBy(sb.Order{Expr: column, Implicit: implicit})
				result, err := svc.InternalExecuteSQL(compileTestContext(), &interfaces.SQLExecutionRequest{
					Sources: []*interfaces.Resource{source}, ViewBinding: sqlTestViewBinding,
					Query:                  query,
					ResourceDataResourceID: view.ID, ResourceDataUpdateTime: view.UpdateTime,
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
					cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
					cf.EXPECT().GetConnectorAvailability("mysql").Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
					rs.EXPECT().InternalGetByID(gomock.Any(), nil, source.ID).Return(source, nil)
					result, err = svc.InternalExecuteSQL(compileTestContext(), &interfaces.SQLExecutionRequest{
						ResourceDataResourceID: view.ID, ResourceDataUpdateTime: view.UpdateTime,
						Paging: interfaces.PagingRequest{Cursor: *result.Paging.NextCursor},
					})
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
			catalog := &interfaces.Catalog{
				EntityMetadata: interfaces.EntityMetadata{ID: source.CatalogID}, Enabled: true, ConnectorType: "mysql",
				ConnectorCfg: interfaces.ConnectorConfig{"concurrent": int64(1)},
			}
			svc.cl = query_control.NewConcurrencyLimiter(query_control.ConcurrencyConfig{
				Enabled: true,
				Global:  query_control.GlobalConcurrencyConfig{MaxConcurrentQueries: tc.globalLimit},
			})
			ctx := compileTestContext()

			expectPage := func(continuation bool) {
				expectRawQueryResources(rs, []string{view.ID}, view)
				cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
				if continuation {
					cf.EXPECT().GetConnectorAvailability("mysql").Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
					rs.EXPECT().InternalGetByID(gomock.Any(), nil, source.ID).Return(source, nil)
				}
			}
			expectRateLimited := func(request *interfaces.SQLExecutionRequest) {
				t.Helper()
				release, err := svc.cl.Acquire(tc.saturate(catalog))
				require.NoError(t, err)
				defer release()

				if request.ResourceDataResourceID == "" {
					cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
				} else {
					expectPage(request.Paging.Cursor != "")
				}
				result, err := svc.InternalExecuteSQL(ctx, request)
				require.Nil(t, result)
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, http.StatusTooManyRequests, failure.HTTPCode)
				require.Equal(t, verrors.VegaBackend_Query_ConcurrencyLimitExceeded, failure.ErrorCode)
				require.NotContains(t, fmt.Sprint(failure.ErrorDetails), catalog.ID)
			}

			draft := &interfaces.SQLExecutionRequest{
				Query:        sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
				Sources:      []*interfaces.Resource{source},
				DraftSources: []*interfaces.Resource{source},
				Paging:       interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1},
			}
			expectRateLimited(draft) // 保存时的单行校验。
			draft.Query.Limit(0)
			expectRateLimited(draft) // 预览时的零行字段探测。
			draft.Query.RemoveLimit()
			draft.Paging.Limit = 20
			expectRateLimited(draft) // 预览时的样例查询。

			request := &interfaces.SQLExecutionRequest{
				Query:                  sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
				Sources:                []*interfaces.Resource{source},
				ResourceDataResourceID: view.ID,
				ResourceDataUpdateTime: view.UpdateTime,
				ViewBinding:            sqlTestViewBinding,
				Paging:                 interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1},
			}
			expectRateLimited(request)
			request.Paging.Mode = interfaces.PagingModeCursor
			expectRateLimited(request)
			require.Zero(t, rawQueryCursorSessions.ActiveCount())

			expectPage(false)
			mock := nativeSQLConnectorMocks(t, cf, "mysql", 1)[0]
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT `id` FROM `hidden`").WithoutArgs().
				WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2)).RowsWillBeClosed()
			mock.ExpectRollback()
			mock.ExpectClose()

			first, err := svc.InternalExecuteSQL(ctx, request)
			require.NoError(t, err)
			require.Equal(t, []map[string]any{{"id": int64(1)}}, first.Entries)
			require.NotNil(t, first.Paging.NextCursor)
			continuation := &interfaces.SQLExecutionRequest{
				ResourceDataResourceID: view.ID,
				ResourceDataUpdateTime: view.UpdateTime,
				Paging:                 interfaces.PagingRequest{Cursor: *first.Paging.NextCursor},
			}
			expectRateLimited(continuation)
			expectPage(true)
			second, err := svc.InternalExecuteSQL(ctx, continuation)
			require.NoError(t, err)
			require.Equal(t, []map[string]any{{"id": int64(2)}}, second.Entries)
			require.Nil(t, second.Paging.NextCursor)
		})
	}
}

func TestRawQueryServiceResourceDataCursorOwner(t *testing.T) {
	svc, rs, cs, cf := mysqlRawServices(t)
	registerSQLTestViewService(t, nil)
	rawQueryCursorSessions = query_control.NewCursorSessionManager(10, 1)
	view, source := sqlExtensionTestResources()
	catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: source.CatalogID}, Enabled: true, ConnectorType: "mysql"}
	for range 3 {
		expectRawQueryResources(rs, []string{view.ID}, view)
	}
	cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil).Times(3)
	for _, mock := range nativeSQLConnectorMocks(t, cf, "mysql", 2) {
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT `id` FROM `hidden`").WithoutArgs().
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2)).RowsWillBeClosed()
		mock.ExpectRollback()
		mock.ExpectClose()
	}

	ctx := compileTestContext()
	proxyContext := func(caller string) context.Context {
		original := context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: caller, Type: "user"})
		return interfaces.WithProxyAccount(original, interfaces.AccountInfo{ID: "proxy", Type: "app"})
	}
	openCursor := func(owner string) (*interfaces.ResourceDataQueryResult, error) {
		return svc.InternalExecuteSQL(proxyContext(owner), &interfaces.SQLExecutionRequest{
			Query:   sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
			Sources: []*interfaces.Resource{source}, ViewBinding: sqlTestViewBinding,
			ResourceDataResourceID: view.ID, ResourceDataUpdateTime: view.UpdateTime,
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
		})
	}
	first, err := openCursor("caller-a")
	require.NoError(t, err)
	require.NotNil(t, first.Paging.NextCursor)
	_, err = openCursor("caller-a")
	assertHTTPError(t, err, http.StatusTooManyRequests)
	second, err := openCursor("caller-b")
	require.NoError(t, err)
	require.NotNil(t, second.Paging.NextCursor)
	assert.Equal(t, interfaces.AccountInfo{ID: "caller-a", Type: "user"}, retainedCursor(t, proxyContext("caller-a"), *first.Paging.NextCursor).Owner)
	assert.Equal(t, interfaces.AccountInfo{ID: "caller-b", Type: "user"}, retainedCursor(t, proxyContext("caller-b"), *second.Paging.NextCursor).Owner)

	forbiddenCtx := context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "another-account"})
	_, err = svc.InternalExecuteSQL(forbiddenCtx, &interfaces.SQLExecutionRequest{
		ResourceDataResourceID: view.ID, ResourceDataUpdateTime: view.UpdateTime,
		Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor},
	})
	assertHTTPError(t, err, http.StatusForbidden)

	continuation := &interfaces.SQLExecutionRequest{
		ResourceDataResourceID: view.ID, ResourceDataUpdateTime: view.UpdateTime,
		Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor},
	}
	differentType := context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "caller-a", Type: "app"})
	for _, wrongCaller := range []context.Context{proxyContext("caller-b"), ctx, differentType} {
		result, err := svc.InternalExecuteSQL(wrongCaller, continuation)
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusForbidden)
	}

	expectRawQueryResources(rs, []string{view.ID}, view)
	cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
	cf.EXPECT().GetConnectorAvailability("mysql").Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
	rs.EXPECT().InternalGetByID(gomock.Any(), nil, source.ID).Return(source, nil)
	currentProxyCtx := interfaces.WithProxyAccount(proxyContext("caller-a"), interfaces.AccountInfo{ID: "another-proxy", Type: "app"})
	result, err := svc.Execute(currentProxyCtx, &interfaces.RawQueryRequest{Paging: continuation.Paging})
	assert.Nil(t, result)
	assertHTTPError(t, err, http.StatusConflict)
	result, err = svc.InternalExecuteSQL(currentProxyCtx, continuation)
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
	request := &interfaces.SQLExecutionRequest{
		ResourceDataResourceID: published.ID, ResourceDataUpdateTime: published.UpdateTime,
		Paging: interfaces.PagingRequest{Cursor: session.ID},
	}
	reader.EXPECT().Close().Return(nil)
	result, err := svc.InternalExecuteSQL(ctx, request)
	assert.Nil(t, result)
	var failure *httperrors.HTTPError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, http.StatusConflict, failure.HTTPCode)
	assert.Equal(t, verrors.VegaBackend_Query_CursorResourceChanged, failure.ErrorCode)

	_, err = svc.InternalExecuteSQL(ctx, request)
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
				return svc.InternalExecuteSQL(caller, &interfaces.SQLExecutionRequest{
					ResourceDataResourceID: current.ID, ResourceDataUpdateTime: current.UpdateTime,
					Paging: interfaces.PagingRequest{Cursor: cursor},
				})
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

func TestRawQueryServiceCountFailure(t *testing.T) {
	t.Run("reopens resource data cursor after the count connection is discarded", func(t *testing.T) {
		svc, rs, cs, cf := mysqlRawServices(t)
		view, source := sqlExtensionTestResources()
		catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: source.CatalogID}, Enabled: true, ConnectorType: "mysql"}
		expectRawQueryResources(rs, []string{view.ID}, view)
		cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)

		ctrl := gomock.NewController(t)
		base := vmock.NewMockTableConnector(ctrl)
		opener := vmock.NewMockTableReadSessionConnector(ctrl)
		connector := struct {
			*vmock.MockTableConnector
			*vmock.MockTableReadSessionConnector
		}{base, opener}
		count, rows := vmock.NewMockQueryPageSession(ctrl), vmock.NewMockQueryPageSession(ctrl)
		cf.EXPECT().CreateConnectorInstance(gomock.Any(), "mysql", gomock.Any()).Return(&connector, nil)
		gomock.InOrder(
			opener.EXPECT().OpenSQLRead(gomock.Any(), gomock.Any(), gomock.Not(gomock.Nil()), time.Minute).Return(count, nil),
			count.EXPECT().ReadTotal(gomock.Any()).Return(nil, fmt.Errorf("count connection lost: %w", driver.ErrBadConn)),
			count.EXPECT().Close().Return(fmt.Errorf("rollback connection lost: %w", driver.ErrBadConn)),
			opener.EXPECT().OpenSQLRead(gomock.Any(), gomock.Any(), gomock.Nil(), time.Minute).Return(rows, nil),
			rows.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{Entries: []map[string]any{{"id": int64(1)}}}, nil),
			rows.EXPECT().Close().Return(nil),
			base.EXPECT().Close(gomock.Any()).Return(nil),
		)
		result, err := svc.InternalExecuteSQL(compileTestContext(), &interfaces.SQLExecutionRequest{
			NeedTotal: true,
			Query:     sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
			Sources:   []*interfaces.Resource{source}, ViewBinding: sqlTestViewBinding,
			ResourceDataResourceID: view.ID, ResourceDataUpdateTime: view.UpdateTime, QueryTimeoutSec: 60,
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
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
				catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: source.CatalogID}, Enabled: true, ConnectorType: "mysql"}
				expectRawQueryResources(rs, []string{view.ID}, view)
				if resourceData {
					registerSQLTestViewService(t, nil)
				} else {
					registerSQLTestViewService(t, sqlTestPrepare(source))
				}
				cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)

				statement := "SELECT `id` FROM `hidden`"
				count := "SELECT COUNT(*) AS `_raw_query_total_count` FROM (" + statement + ") AS `_raw_query_total`"
				connections := 1
				if resourceData && mode == interfaces.PagingModeSingle {
					connections = 2
				}
				mocks := nativeSQLConnectorMocks(t, cf, "mysql", connections)
				if mode == interfaces.PagingModeCursor {
					mocks[0].ExpectBegin()
				}
				countErr := errors.New("count unavailable")
				if resourceData && mode == interfaces.PagingModeCursor {
					countErr = context.DeadlineExceeded
				}
				mocks[0].ExpectQuery(count).WillReturnError(countErr)
				if mode == interfaces.PagingModeCursor {
					rollback := mocks[0].ExpectRollback()
					if resourceData {
						// The MySQL driver closes the connection on a query timeout.
						rollback.WillReturnError(context.DeadlineExceeded)
					}
				}
				if !resourceData || mode == interfaces.PagingModeSingle {
					mocks[0].ExpectClose()
				}
				if resourceData {
					rows := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("BIGINT", int64(0))).AddRow(1)
					if mode == interfaces.PagingModeCursor {
						mocks[0].ExpectBegin()
						rows.AddRow(2)
					} else {
						statement += " LIMIT 1"
					}
					dataMock := mocks[connections-1]
					dataMock.ExpectQuery(statement).WithoutArgs().WillReturnRows(rows).RowsWillBeClosed()
					if mode == interfaces.PagingModeCursor {
						dataMock.ExpectRollback()
					}
					dataMock.ExpectClose()
				}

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
				req := &interfaces.SQLExecutionRequest{
					Query:   sb.Select(&sb.Column{Name: "id"}).From(&sb.Table{ResourceID: source.ID}),
					Sources: []*interfaces.Resource{source}, ViewBinding: sqlTestViewBinding,
					ResourceDataResourceID: view.ID, ResourceDataUpdateTime: view.UpdateTime,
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
					cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
					cf.EXPECT().GetConnectorAvailability("mysql").Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
					rs.EXPECT().InternalGetByID(gomock.Any(), nil, source.ID).Return(source, nil)
					result, err = svc.InternalExecuteSQL(compileTestContext(), &interfaces.SQLExecutionRequest{
						ResourceDataResourceID: view.ID, ResourceDataUpdateTime: view.UpdateTime,
						Paging: interfaces.PagingRequest{Cursor: *result.Paging.NextCursor},
					})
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
	catalog := &interfaces.Catalog{
		EntityMetadata: interfaces.EntityMetadata{ID: firstSource.CatalogID}, Enabled: true, ConnectorType: "mysql",
	}
	validated := 0
	service := registerSQLTestViewService(t, func(_ context.Context, query *sb.SelectBuilder, direct []*interfaces.Resource) (*interfaces.PreparedQuerySources, error) {
		require.Equal(t, []*interfaces.Resource{view}, direct)
		query.FromPart = &sb.Subquery{Alias: "v", Query: sb.Select(&sb.Column{Qualifier: "h", Name: "id"}).
			From(&sb.Table{ResourceID: firstSource.ID, Alias: "h"}).
			Join(&sb.Table{ResourceID: secondSource.ID, Alias: "s"}, &sb.Eq{
				Left: &sb.Column{Qualifier: "h", Name: "id"}, Right: &sb.Column{Qualifier: "s", Name: "id"},
			})}
		return &interfaces.PreparedQuerySources{Sources: []*interfaces.Resource{firstSource, &secondSource}, SQLBinding: sqlTestViewBinding}, nil
	})
	service.validate = func(_ context.Context, direct []*interfaces.Resource) error {
		validated++
		assert.Equal(t, []*interfaces.Resource{view}, direct)
		return nil
	}
	expectRawQueryResources(resources, []string{view.ID}, view)
	catalogs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
	statement := "SELECT `v`.`id` FROM (SELECT `h`.`id` FROM `hidden` AS `h` INNER JOIN `second` AS `s` ON (`h`.`id` = `s`.`id`)) AS `v`"
	count := &sqlCursorCount{statement: "SELECT COUNT(*) AS `_raw_query_total_count` FROM (" + statement + ") AS `_raw_query_total`", total: 3}
	rows := sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2).AddRow(3)
	opened := mysqlRawCursorRows(t, connectors, statement, rows, nil, count)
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
		catalogs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
		connectors.EXPECT().GetConnectorAvailability("mysql").Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
		resources.EXPECT().InternalGetByID(gomock.Any(), nil, firstSource.ID).Return(firstSource, nil)
		resources.EXPECT().InternalGetByID(gomock.Any(), nil, secondSource.ID).Return(currentSecondSource, nil)
	}
	expectContinuation(&secondSource)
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
