// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.

package driveradapters

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common/operationaudit"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

func TestCaptureOperationAuditRequestRestoresOversizedBody(t *testing.T) {
	body := strings.Repeat("x", maximumOperationAuditRequestBody+1)
	request := httptest.NewRequest(http.MethodPost, "/api/vega-backend/v1/catalogs", strings.NewReader(body))
	request.ContentLength = -1 // chunked body: the middleware must restore its consumed prefix.

	if captured := captureOperationAuditRequest(request); captured != nil {
		t.Fatalf("captured oversized body = %#v, want nil", captured)
	}
	restored, err := io.ReadAll(request.Body)
	if err != nil {
		t.Fatalf("read restored request body: %v", err)
	}
	if string(restored) != body {
		t.Fatalf("request body was not restored: got %d bytes, want %d", len(restored), len(body))
	}
}

type capturedOperationAuditRecorder struct{ entries []operationaudit.Entry }

type operationAuditUserMgmtStub struct{}

func (operationAuditUserMgmtStub) GetAccountNames(_ context.Context, accounts []*interfaces.AccountInfo) error {
	for _, account := range accounts {
		account.Name = "User " + account.ID
	}
	return nil
}

type unresolvedOperationAuditUserMgmtStub struct{}

func (unresolvedOperationAuditUserMgmtStub) GetAccountNames(_ context.Context, accounts []*interfaces.AccountInfo) error {
	for _, account := range accounts {
		account.Name = "-"
	}
	return nil
}

func newOperationAuditTestHandler(recorder operationAuditRecorder) *restHandler {
	return &restHandler{auditRecorder: recorder, ums: operationAuditUserMgmtStub{}}
}

func TestOperationAuditRejectsUnresolvedActorName(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	recorder := &capturedOperationAuditRecorder{}
	handler := &restHandler{auditRecorder: recorder, ums: unresolvedOperationAuditUserMgmtStub{}}
	engine := gin.New()
	engine.Use(handler.OperationAudit())
	engine.POST("/api/vega-backend/v1/catalogs", func(c *gin.Context) {
		c.Set(operationAuditVisitorKey, hydra.Visitor{ID: "user-1", Type: hydra.VisitorType("user")})
		c.Set(operationAuditTargetIDKey, "actual-catalog-id")
		c.Status(http.StatusCreated)
	})
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/vega-backend/v1/catalogs", strings.NewReader(`{"name":"catalog"}`)))
	require.Empty(t, recorder.entries)
}

func TestNormalizeDisabledOperationAuditRecorder(t *testing.T) {
	var disabled *operationaudit.KafkaRecorder
	if normalized := normalizeOperationAuditRecorder(disabled); normalized != nil {
		t.Fatalf("disabled recorder remains a non-nil interface: %T", normalized)
	}
}

func (r *capturedOperationAuditRecorder) Record(_ context.Context, entry operationaudit.Entry) error {
	r.entries = append(r.entries, entry)
	return nil
}

func TestOperationAuditGeneratesUUIDv7IDs(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	recorder := &capturedOperationAuditRecorder{}
	handler := newOperationAuditTestHandler(recorder)
	engine := gin.New()
	engine.Use(handler.OperationAudit())
	engine.POST("/api/vega-backend/v1/catalogs", func(c *gin.Context) {
		c.Set(operationAuditVisitorKey, hydra.Visitor{ID: "user-1", Type: hydra.VisitorType("user")})
		c.Set(operationAuditTargetIDKey, "actual-catalog-id")
		c.Status(http.StatusCreated)
	})

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/vega-backend/v1/catalogs", strings.NewReader(`{"name":"audit-test"}`))
	engine.ServeHTTP(response, request)

	require.Equal(t, http.StatusCreated, response.Code)
	require.Len(t, recorder.entries, 1)
	entry := recorder.entries[0]
	assert.Equal(t, entry.RequestID, response.Header().Get(common.HeaderBKNRequestID))
	requestID, hasPrefix := strings.CutPrefix(entry.RequestID, "req_")
	require.True(t, hasPrefix)
	for _, id := range []string{requestID, entry.EventID} {
		parsed, err := uuid.Parse(id)
		require.NoError(t, err)
		assert.Equal(t, byte(7), parsed[6]>>4)
	}
	assert.NotEqual(t, requestID, entry.EventID)
}

func TestOperationAuditRecordsBoundedManagementFact(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	recorder := &capturedOperationAuditRecorder{}
	handler := newOperationAuditTestHandler(recorder)
	engine := gin.New()
	engine.Use(handler.OperationAudit())
	engine.POST("/api/vega-backend/v1/catalogs", func(c *gin.Context) {
		c.Set(operationAuditVisitorKey, hydra.Visitor{ID: "user-1", Type: hydra.VisitorType("user")})
		c.Set(operationAuditTargetIDKey, "actual-catalog-id")
		c.Status(http.StatusCreated)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/vega-backend/v1/catalogs", strings.NewReader(`{"name":"供应链数据源","connector_config":{"password":"secret"}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("bkn-request-id", "req-a")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	require.Equal(t, http.StatusCreated, w.Code)
	require.Len(t, recorder.entries, 1)
	entry := recorder.entries[0]
	assert.Equal(t, "create", entry.Action)
	assert.Equal(t, "catalog", entry.TargetType)
	assert.Equal(t, "供应链数据源", entry.TargetName)
	assert.Equal(t, "success", entry.Outcome)
	assert.Equal(t, http.StatusCreated, entry.HTTPStatus)
	assert.Equal(t, []string{"connector_config", "name"}, entry.ChangedFields)
	assert.NotContains(t, entry.TargetName, "secret")
}

func TestOperationAuditReusedClientRequestIDCreatesDistinctEvents(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	recorder := &capturedOperationAuditRecorder{}
	handler := newOperationAuditTestHandler(recorder)
	engine := gin.New()
	engine.Use(handler.OperationAudit())
	engine.POST("/api/vega-backend/v1/catalogs", func(c *gin.Context) {
		c.Set(operationAuditVisitorKey, hydra.Visitor{ID: "user-1", Type: hydra.VisitorType("user")})
		c.Set(operationAuditTargetIDKey, "actual-catalog-id")
		c.Status(http.StatusCreated)
	})
	for range 2 {
		request := httptest.NewRequest(http.MethodPost, "/api/vega-backend/v1/catalogs", strings.NewReader(`{"name":"audit-test"}`))
		request.Header.Set("bkn-request-id", "reused-client-request-id")
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		require.Equal(t, http.StatusCreated, response.Code)
	}
	require.Len(t, recorder.entries, 2)
	assert.NotEqual(t, recorder.entries[0].EventID, recorder.entries[1].EventID)
	assert.Equal(t, recorder.entries[0].RequestID, recorder.entries[1].RequestID)
}

func TestOperationAuditUsesCreatedResourceID(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	recorder := &capturedOperationAuditRecorder{}
	handler := newOperationAuditTestHandler(recorder)
	engine := gin.New()
	engine.Use(handler.OperationAudit())
	engine.POST("/api/vega-backend/v1/catalogs", func(c *gin.Context) {
		c.Set(operationAuditVisitorKey, hydra.Visitor{ID: "user-1", Type: hydra.VisitorType("user")})
		c.Set(operationAuditTargetIDKey, "created-catalog-1")
		c.Status(http.StatusCreated)
	})
	request := httptest.NewRequest(http.MethodPost, "/api/vega-backend/v1/catalogs", strings.NewReader(`{"name":"audit-e2e"}`))
	request.Header.Set("bkn-request-id", "req-create")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	require.Equal(t, http.StatusCreated, response.Code)
	require.Len(t, recorder.entries, 1)
	assert.Equal(t, "created-catalog-1", recorder.entries[0].TargetID)
}

func TestOperationAuditChangedFieldsUsesStructureAndSourceOwnedSensitiveFields(t *testing.T) {
	// #nosec G101 -- these are field names, not credential values.
	fields := operationAuditChangedFields(map[string]any{
		"name": "safe", "Bearer abcdefghi": "invalid structure", "bkn_abcdefgh": "kept", "bak_abcdefghijkl": "kept", "password_hint": "kept",
	})
	assert.Equal(t, []string{"bak_abcdefghijkl", "bkn_abcdefgh", "name", "password_hint"}, fields)
}

func TestOperationAuditNormalizesOversizedRequestID(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	recorder := &capturedOperationAuditRecorder{}
	handler := newOperationAuditTestHandler(recorder)
	engine := gin.New()
	engine.Use(handler.TraceContextMiddleware(), handler.OperationAudit())
	engine.PUT("/api/vega-backend/v1/catalogs/:id", func(c *gin.Context) {
		c.Set(operationAuditVisitorKey, hydra.Visitor{ID: "user-1", Type: hydra.VisitorType("user")})
		c.Set("operation_audit_target_names", []string{"采购目录"})
		c.Status(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodPut, "/api/vega-backend/v1/catalogs/catalog-1", nil)
	request.Header.Set("bkn-request-id", "req_"+strings.Repeat("a", 128))
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	require.Equal(t, http.StatusNoContent, response.Code)
	require.Len(t, recorder.entries, 1)
	assert.LessOrEqual(t, len(recorder.entries[0].RequestID), 128)
	_, err := operationaudit.BuildKafkaAuditRecord(recorder.entries[0], "test")
	assert.NoError(t, err)
}

func TestOperationAuditPreservesValidRequestIDRegardlessOfContent(t *testing.T) {
	requestID := "req_bkn_abcdefghijkl"
	alias := operationAuditCorrelationID(requestID)
	assert.Equal(t, requestID, alias)
	assert.Equal(t, alias, operationAuditCorrelationID(requestID))
	entry := operationaudit.Entry{
		EventID: uuid.NewV7().String(), EventTime: time.Now().UTC(), ActorID: "user-1", ActorName: "Alice",
		RequestID: alias, SourceChannel: "api", Method: "PUT", HTTPStatus: 204,
		Action: "update", TargetType: "catalog", TargetID: "catalog-1", TargetName: "采购目录", Outcome: "success",
	}
	_, err := operationaudit.BuildKafkaAuditRecord(entry, "test")
	assert.NoError(t, err)
}

func TestOperationAuditRecordsInternalManagementActor(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	recorder := &capturedOperationAuditRecorder{}
	handler := newOperationAuditTestHandler(recorder)
	engine := gin.New()
	engine.Use(handler.OperationAudit())
	engine.PUT("/api/vega-backend/in/v1/catalogs/:id", func(c *gin.Context) {
		c.Set("operation_audit_target_names", []string{"采购目录"})
		c.Status(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodPut, "/api/vega-backend/in/v1/catalogs/catalog-1", nil)
	request.Header.Set("x-account-id", "internal-service-1")
	request.Header.Set("x-account-type", "service")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	require.Equal(t, http.StatusNoContent, response.Code)
	require.Len(t, recorder.entries, 1)
	assert.Equal(t, "internal-service-1", recorder.entries[0].ActorID)
	assert.Equal(t, "api", recorder.entries[0].SourceChannel)
	assert.Equal(t, "internal_forwarded_header", recorder.entries[0].AuthMethod)
}

func TestOperationAuditTargetUsesBoundedBatchIdentity(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Params = gin.Params{{Key: "ids", Value: strings.Repeat("a", 180) + "," + strings.Repeat("b", 180)}}
	context.Set("operation_audit_target_names", []string{"采购", "库存"})
	id, name := operationAuditTarget(context, "index_task", nil, "req-a")
	assert.LessOrEqual(t, len(id), 256)
	assert.Contains(t, id, "batch:")
	assert.Contains(t, name, "2")
}

func TestOperationAuditTargetUsesConnectorType(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Params = gin.Params{{Key: "type", Value: "mysql"}}
	id, _ := operationAuditTarget(context, "connector_type", nil, "req-a")
	assert.Equal(t, "mysql", id)
}

func TestOperationAuditTargetPreservesValidInputRegardlessOfContent(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Params = gin.Params{{Key: "id", Value: "bkn_abcdefghijklm"}}
	id, name := operationAuditTarget(context, "catalog", map[string]any{"name": "Bearer abcdefghi"}, "req-a")
	assert.Equal(t, "bkn_abcdefghijklm", id)
	assert.Equal(t, "Bearer abcdefghi", name)
	entry := operationaudit.Entry{
		EventID: uuid.NewV7().String(), EventTime: time.Now().UTC(), ActorID: "user-1", ActorName: "Alice",
		RequestID: "req-a", SourceChannel: "api", Method: "PUT", HTTPStatus: 204,
		Action: "update", TargetType: "catalog", TargetID: id, TargetName: name, Outcome: "success",
	}
	_, err := operationaudit.BuildKafkaAuditRecord(entry, "test")
	assert.NoError(t, err)
	context.Params = gin.Params{{Key: "id", Value: "bak_abcdefghijkl"}}
	id, name = operationAuditTarget(context, "catalog", map[string]any{"name": "bak_abcdefghijkl"}, "req-a")
	assert.Equal(t, "bak_abcdefghijkl", id)
	assert.Equal(t, "bak_abcdefghijkl", name)
}

func TestOperationAuditDoesNotFetchDisplayNameDuringBusinessRequest(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	var safeCalls atomic.Int32
	safe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		safeCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer safe.Close()
	t.Setenv("BKN_SAFE_URL", safe.URL)
	recorder := &capturedOperationAuditRecorder{}
	handler := newOperationAuditTestHandler(recorder)
	engine := gin.New()
	engine.Use(handler.OperationAudit())
	engine.PUT("/api/vega-backend/v1/catalogs/:id", func(c *gin.Context) {
		c.Set(operationAuditVisitorKey, hydra.Visitor{ID: "user-1", Type: hydra.VisitorType("user")})
		c.Set("operation_audit_target_names", []string{"采购目录"})
		c.Status(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodPut, "/api/vega-backend/v1/catalogs/catalog-1", nil)
	request.Header.Set("Authorization", "Bearer test-token")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	require.Equal(t, http.StatusNoContent, response.Code)
	require.Len(t, recorder.entries, 1)
	assert.Zero(t, safeCalls.Load(), "Audit metadata must not add an external request to the business path")
}

func TestOperationAuditSkipsPreviewAndUncommittedRequests(t *testing.T) {
	for _, status := range []int{200, 400, 401, 403, 409, 422, 500} {
		recorder := &capturedOperationAuditRecorder{}
		handler := newOperationAuditTestHandler(recorder)
		engine := gin.New()
		engine.Use(handler.OperationAudit())
		engine.DELETE("/api/vega-backend/v1/catalogs/:id", func(c *gin.Context) {
			c.Set(operationAuditVisitorKey, hydra.Visitor{ID: "user-1", Type: hydra.VisitorType("user")})
			if status == 200 {
				c.Set("operation_audit_preview", true)
			}
			c.Status(status)
		})
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, httptest.NewRequest("DELETE", "/api/vega-backend/v1/catalogs/a", nil))
		require.Equal(t, status, response.Code)
		require.Empty(t, recorder.entries)
	}
}

func TestOperationAuditCatalogDeletionUsesRealHandlerSnapshot(t *testing.T) {
	for _, preview := range []bool{true, false} {
		controller := gomock.NewController(t)
		catalogs := vmock.NewMockCatalogService(controller)
		recorder := &capturedOperationAuditRecorder{}
		handler := newOperationAuditTestHandler(recorder)
		handler.cs = catalogs
		if preview {
			catalogs.EXPECT().GetDeletionImpact(gomock.Any(), "catalog-a").Return(&interfaces.CatalogDeletionImpact{}, nil)
		} else {
			catalogs.EXPECT().GetByID(gomock.Any(), "catalog-a", false).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-a", Name: "采购目录"}}, nil)
			catalogs.EXPECT().DeleteByID(gomock.Any(), "catalog-a").Return(nil)
		}
		visitor := hydra.Visitor{ID: "user-1", Type: hydra.VisitorType("user")}
		engine := gin.New()
		engine.Use(handler.OperationAudit())
		engine.DELETE("/api/vega-backend/v1/catalogs/:id", func(c *gin.Context) { c.Set(operationAuditVisitorKey, visitor); handler.deleteCatalog(c, visitor) })
		path := "/api/vega-backend/v1/catalogs/catalog-a"
		if preview {
			path += "?dry_run=true"
		}
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, httptest.NewRequest("DELETE", path, nil))
		if preview {
			require.Equal(t, 200, response.Code)
			require.Empty(t, recorder.entries)
		} else {
			require.Equal(t, 204, response.Code)
			require.Len(t, recorder.entries, 1)
			require.Equal(t, "采购目录", recorder.entries[0].TargetName)
			require.Equal(t, "catalog-a", recorder.entries[0].TargetID)
		}
		controller.Finish()
	}
}

func TestOperationAuditBuildDeletionRealHandler(t *testing.T) {
	ctrl := gomock.NewController(t)
	tasks := vmock.NewMockBuildTaskService(ctrl)
	store := &capturedOperationAuditRecorder{}
	handler := newOperationAuditTestHandler(store)
	handler.bts = tasks
	gomock.InOrder(
		tasks.EXPECT().GetByID(gomock.Any(), "task-1").Return(&interfaces.BuildTask{ID: "task-1", CatalogName: "Sales", ResourceName: "Orders"}, nil),
		tasks.EXPECT().DeleteByIDs(gomock.Any(), []string{"task-1"}, false).Return(nil),
	)
	v := hydra.Visitor{ID: "user-1", Type: "user"}
	engine := gin.New()
	engine.Use(handler.OperationAudit())
	engine.DELETE("/api/vega-backend/v1/build-tasks/:ids", func(c *gin.Context) { c.Set(operationAuditVisitorKey, v); handler.deleteBuildTasks(c, v) })
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest("DELETE", "/api/vega-backend/v1/build-tasks/task-1", nil))
	require.Equal(t, 204, response.Code)
	require.Len(t, store.entries, 1)
	require.Equal(t, "Sales / Orders", store.entries[0].TargetName)
}

func TestOperationAuditHealthScheduleRealHandler(t *testing.T) {
	for _, lookupFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("lookupFails=%v", lookupFails), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			schedules := vmock.NewMockCatalogHealthCheckScheduleService(ctrl)
			catalogs := vmock.NewMockCatalogService(ctrl)
			store := &capturedOperationAuditRecorder{}
			handler := newOperationAuditTestHandler(store)
			handler.hcss = schedules
			handler.cs = catalogs
			schedules.EXPECT().Update(gomock.Any(), "catalog-1", gomock.Any()).Return(&interfaces.CatalogHealthCheckSchedule{CatalogID: "catalog-1"}, nil)
			if lookupFails {
				catalogs.EXPECT().GetByID(gomock.Any(), "catalog-1", false).Return(nil, fmt.Errorf("unavailable"))
			} else {
				catalogs.EXPECT().GetByID(gomock.Any(), "catalog-1", false).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{Name: "Sales"}}, nil)
			}
			v := hydra.Visitor{ID: "user-1", Type: "user"}
			engine := gin.New()
			engine.Use(handler.OperationAudit())
			engine.PUT("/api/vega-backend/v1/catalogs/:id/health-check-schedule", func(c *gin.Context) {
				c.Set(operationAuditVisitorKey, v)
				handler.updateCatalogHealthCheckSchedule(c, v)
			})
			response := httptest.NewRecorder()
			req := httptest.NewRequest("PUT", "/api/vega-backend/v1/catalogs/catalog-1/health-check-schedule", strings.NewReader(`{"mode":"enabled","expected_update_time":1}`))
			req.Header.Set("Content-Type", "application/json")
			engine.ServeHTTP(response, req)
			require.Equal(t, 200, response.Code)
			if lookupFails {
				require.Empty(t, store.entries)
			} else {
				require.Len(t, store.entries, 1)
				require.Equal(t, "Sales", store.entries[0].TargetName)
			}
		})
	}
}

func TestOperationAuditTaskScopeIsOneItem(t *testing.T) {
	if name := operationAuditNames([]string{operationAuditTaskName("Sales", "Orders")}); name != "Sales / Orders" {
		t.Fatal(name)
	}
	if name := operationAuditNames([]string{operationAuditTaskName("Sales", "Orders"), operationAuditTaskName("Sales", "Invoices")}); !strings.Contains(name, "Sales / Orders") || !strings.Contains(name, "Sales / Invoices") || !strings.Contains(name, "共2个") {
		t.Fatal(name)
	}
}

func TestOperationAuditBuildControlRealHandler(t *testing.T) {
	for _, action := range []string{"start", "stop"} {
		for _, tc := range []struct {
			name                            string
			disabled, denied, lookupFailure bool
		}{{name: "committed"}, {name: "disabled", disabled: true}, {name: "denied", denied: true}, {name: "lookup_failure", lookupFailure: true}} {
			t.Run(action+"/"+tc.name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				tasks := vmock.NewMockBuildTaskService(ctrl)
				store := &capturedOperationAuditRecorder{}
				h := newOperationAuditTestHandler(store)
				h.bts = tasks
				if tc.disabled {
					h.auditRecorder = nil
				}
				if !tc.disabled {
					var err error
					if tc.lookupFailure {
						err = fmt.Errorf("metadata unavailable")
					}
					tasks.EXPECT().GetByID(gomock.Any(), "task-1").Return(&interfaces.BuildTask{ID: "task-1", CatalogName: "Sales", ResourceName: "Orders"}, err)
				}
				var err error
				if tc.denied {
					err = httperrors.NewHTTPError(context.Background(), http.StatusForbidden, httperrors.PublicError_Forbidden)
				}
				if action == "start" {
					tasks.EXPECT().Start(gomock.Any(), "task-1", false).Return(err)
				} else {
					tasks.EXPECT().Stop(gomock.Any(), "task-1").Return(err)
				}
				v := hydra.Visitor{ID: "user-1", Type: "user"}
				engine := gin.New()
				engine.Use(h.OperationAudit())
				engine.POST("/api/vega-backend/v1/build-tasks/:id/"+action, func(c *gin.Context) {
					c.Set(operationAuditVisitorKey, v)
					if action == "start" {
						h.startBuildTask(c, v)
					} else {
						h.stopBuildTask(c, v)
					}
				})
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, httptest.NewRequest("POST", "/api/vega-backend/v1/build-tasks/task-1/"+action, strings.NewReader(`{"name":"forged name"}`)))
				status := http.StatusAccepted
				if tc.denied {
					status = http.StatusForbidden
				}
				require.Equal(t, status, response.Code)
				if tc.disabled || tc.denied || tc.lookupFailure {
					require.Empty(t, store.entries)
					return
				}
				require.Len(t, store.entries, 1)
				require.Equal(t, "Sales / Orders", store.entries[0].TargetName)
				require.Equal(t, action, store.entries[0].Action)
			})
		}
	}
}

func TestOperationAuditAcceptedWithoutCommitDoesNotRecord(t *testing.T) {
	store := &capturedOperationAuditRecorder{}
	h := newOperationAuditTestHandler(store)
	engine := gin.New()
	engine.Use(h.OperationAudit())
	engine.POST("/api/vega-backend/v1/build-tasks/:id/start", func(c *gin.Context) {
		c.Set(operationAuditVisitorKey, hydra.Visitor{ID: "user-1", Type: "user"})
		c.Set("operation_audit_target_names", []string{"Sales / Orders"})
		c.Status(http.StatusAccepted)
	})
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest("POST", "/api/vega-backend/v1/build-tasks/task-1/start", nil))
	require.Equal(t, http.StatusAccepted, response.Code)
	require.Empty(t, store.entries)
}

func TestOperationAuditRenameRealHandlers(t *testing.T) {
	for _, kind := range []string{"catalog", "resource"} {
		for _, tc := range []struct {
			name             string
			disabled, denied bool
		}{{name: "committed"}, {name: "disabled", disabled: true}, {name: "denied", denied: true}} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				store := &capturedOperationAuditRecorder{}
				h := newOperationAuditTestHandler(store)
				if tc.disabled {
					h.auditRecorder = nil
				}
				var err error
				if tc.denied {
					err = httperrors.NewHTTPError(context.Background(), http.StatusForbidden, httperrors.PublicError_Forbidden)
				}
				body := `{"name":"New Name","expected_update_time":1,"connector_type":"mariadb","connector_config":{}}`
				if kind == "catalog" {
					catalogs := vmock.NewMockCatalogService(ctrl)
					h.cs = catalogs

					catalogs.EXPECT().Update(gomock.Any(), gomock.Any(), false).DoAndReturn(func(_ context.Context, req *interfaces.CatalogRequest, _ bool) error {
						require.Equal(t, "New Name", req.Name)
						return err
					})
				} else {
					body = `{"id":"object-1","name":"New Name","expected_update_time":1,"schema_definition":[{"name":"title","type":"string","filterable":false}]}`
					resources := vmock.NewMockResourceService(ctrl)
					h.rs = resources

					resources.EXPECT().Update(gomock.Any(), matchResourceUpdateID("object-1")).DoAndReturn(func(_ context.Context, req *interfaces.UpdateResourceRequest) error {
						require.Equal(t, "New Name", req.Name)
						return err
					})
				}
				v := hydra.Visitor{ID: "user-1", Type: "user"}
				engine := gin.New()
				engine.Use(h.OperationAudit())
				engine.PUT("/api/vega-backend/v1/"+kind+"s/:id", func(c *gin.Context) {
					c.Set(operationAuditVisitorKey, v)
					if kind == "catalog" {
						h.updateCatalog(c, v)
					} else {
						h.updateResource(c, v)
					}
				})
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, httptest.NewRequest("PUT", "/api/vega-backend/v1/"+kind+"s/object-1", strings.NewReader(body)))
				status := http.StatusNoContent
				if tc.denied {
					status = http.StatusForbidden
				}
				require.Equal(t, status, response.Code)
				if tc.disabled || tc.denied {
					require.Empty(t, store.entries)
					return
				}
				require.Len(t, store.entries, 1)
				require.Equal(t, "New Name", store.entries[0].TargetName)
				require.Equal(t, "update", store.entries[0].Action)
			})
		}
	}
}

func TestOperationAuditSemanticApplyRealHandler(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		changed, missingActor, failed bool
	}{
		{name: "committed", changed: true},
		{name: "already applied"},
		{name: "no resource changes"},
		{name: "missing actor", changed: true, missingActor: true},
		{name: "application rejected", failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			service := vmock.NewMockSemanticUnderstandingTaskService(ctrl)
			store := &capturedOperationAuditRecorder{}
			h := newOperationAuditTestHandler(store)
			h.suts = service
			var applyErr error
			if tc.failed {
				applyErr = httperrors.NewHTTPError(context.Background(), http.StatusConflict, "VegaBackend.SemanticUnderstandingTask.SchemaMismatch")
			}
			service.EXPECT().Apply(gomock.Any(), "task-1", gomock.Any()).Return(&interfaces.SemanticUnderstandingTask{ID: "task-1", ResourceID: "resource-1", ResourceName: "Business Orders", Applied: !tc.failed}, tc.changed, applyErr)
			actor := hydra.Visitor{ID: "actor-1", Type: "user"}
			if tc.missingActor {
				actor.ID = ""
			}
			engine := gin.New()
			engine.Use(h.OperationAudit())
			engine.POST(semanticUnderstandingTaskExternalURL+"/:id/apply", func(c *gin.Context) {
				c.Set(operationAuditVisitorKey, actor)
				h.applySemanticUnderstandingTask(c, actor)
			})
			response := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, semanticUnderstandingTaskExternalURL+"/task-1/apply", strings.NewReader(`{"apply_mode":"force","name":"forged name"}`))
			req.Header.Set("Content-Type", "application/json")
			engine.ServeHTTP(response, req)
			if tc.failed {
				assert.Equal(t, http.StatusConflict, response.Code)
			} else {
				assert.Equal(t, http.StatusOK, response.Code)
				var returnedTask interfaces.SemanticUnderstandingTask
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &returnedTask))
				assert.True(t, returnedTask.Applied)
			}
			if !tc.changed || tc.failed || tc.missingActor {
				assert.Empty(t, store.entries)
				return
			}
			require.Len(t, store.entries, 1)
			assert.Equal(t, "update", store.entries[0].Action)
			assert.Equal(t, "resource", store.entries[0].TargetType)
			assert.Equal(t, "resource-1", store.entries[0].TargetID)
			assert.Equal(t, "Business Orders", store.entries[0].TargetName)
			assert.Equal(t, "actor-1", store.entries[0].ActorID)
		})
	}
}
