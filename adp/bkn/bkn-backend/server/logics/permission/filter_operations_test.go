// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package permission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	. "github.com/smartystreets/goconvey/convey"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/global"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	padapter "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/permission"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// Test_PermissionServiceImpl_FilterResources_FullOperationSet wires the service
// to the real bkn-safe adapter against a stub bkn-safe, and asserts the whole
// chain the knowledge-network detail responses depend on:
//
//   - no locally maintained operation set is sent, so bkn-safe uses its catalog;
//   - operation projection is explicitly enabled;
//   - view_detail, modify and delete come back together for an authorized
//     resource, which is what Studio reads to decide whether to show the
//     edit/delete entry points;
//   - the page costs one request, not one per resource per operation.
func Test_PermissionServiceImpl_FilterResources_FullOperationSet(t *testing.T) {
	Convey("Test FilterResources returns the full allowed operation set\n", t, func() {
		// Assertions stay out of the handler: goconvey's So panics when called
		// off the Convey goroutine, which would surface as a connection error
		// rather than a test failure.
		var requests []map[string]any
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			body, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			requests = append(requests, req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resources": []map[string]any{
					{
						"resource_type": interfaces.RESOURCE_TYPE_KN,
						"resource_id":   "kn1",
						"operations":    []string{"view_detail", "modify", "delete"},
					},
				},
			})
		}))
		defer srv.Close()

		svc := &PermissionServiceImpl{
			appSetting: &common.AppSetting{},
			mqClient:   &mockMQClient{},
			pa:         padapter.NewPermissionAccess(srv.URL),
		}

		ctx := withAccountInfo(context.Background(), "u1", "user")
		result, err := svc.FilterVisibleResourcesWithOperations(ctx, interfaces.RESOURCE_TYPE_KN, []string{"kn1", "kn2"},
			[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL})

		So(err, ShouldBeNil)
		So(paths, ShouldResemble, []string{"/api/safe/v1/authz/resource-filter"})
		So(len(requests), ShouldEqual, 1)

		So(requests[0]["include_operations"], ShouldEqual, true)
		visibility, _ := requests[0]["visibility_operations"].([]any)
		So(len(visibility), ShouldEqual, 1)

		// kn2 is absent from the reply: not visible, so it is filtered out.
		So(len(result), ShouldEqual, 1)
		So(result["kn1"].Operations, ShouldResemble, []string{"view_detail", "modify", "delete"})
	})
}

func TestFilterResourcesLogsSafeFailureCause(t *testing.T) {
	capture := capturePermissionLogs(t)

	const privateResponse = "private downstream response"
	const privateURL = "http://authz.example.invalid"
	for _, tc := range []struct {
		name      string
		transport error
		status    int
		truncated bool
		wantCause string
	}{
		{name: "HTTP failure", status: http.StatusServiceUnavailable, wantCause: "bkn-safe returned HTTP 503"},
		{name: "HTTP failure with truncated body", status: http.StatusServiceUnavailable, truncated: true, wantCause: "bkn-safe returned HTTP 503"},
		{name: "HTTP 200 with truncated body", status: http.StatusOK, truncated: true, wantCause: "bkn-safe response body truncated"},
		{name: "truncated response headers", transport: io.ErrUnexpectedEOF, wantCause: "bkn-safe transport failure: unavailable"},
		{name: "connection refused", transport: syscall.ECONNREFUSED, wantCause: "bkn-safe connection refused"},
		{name: "timeout", transport: context.DeadlineExceeded, wantCause: "bkn-safe transport failure: timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture.records = nil
			svc, _, mock, _ := newTestPermissionImpl(t)
			if tc.transport == nil {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tc.truncated {
						w.Header().Set("Content-Length", strconv.Itoa(len(privateResponse)+1))
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, privateResponse)
				}))
				t.Cleanup(server.Close)
				svc.pa = padapter.NewPermissionAccess(server.URL)
			} else {
				mock.EXPECT().FilterResources(gomock.Any(), gomock.Any()).Return(nil, &url.Error{
					Op: "Post", URL: privateURL, Err: tc.transport,
				})
			}

			ctx := withAccountInfo(t.Context(), "u1", "user")
			result, err := svc.FilterVisibleResources(ctx, interfaces.RESOURCE_TYPE_KN, []string{"kn1"},
				[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL})
			if result != nil {
				t.Fatalf("unexpected filter result: %v", result)
			}
			assertPermissionFailure(t, ctx, err, berrors.BknBackend_InternalError_FilterResourcesFailed,
				capture, tc.wantCause, privateURL, privateResponse)
		})
	}
}

func TestCheckPermissionLogsSafeFailureCause(t *testing.T) {
	capture := capturePermissionLogs(t)
	svc, _, mock, _ := newTestPermissionImpl(t)
	const privateURL = "http://authz.example.invalid"
	mock.EXPECT().CheckPermissions(gomock.Any(), gomock.Any()).Return(interfaces.PermissionChecksResponse{}, &url.Error{
		Op: "Post", URL: privateURL, Err: context.DeadlineExceeded,
	})

	ctx := withAccountInfo(t.Context(), "u1", "user")
	err := svc.CheckPermission(ctx, interfaces.PermissionResource{Type: interfaces.RESOURCE_TYPE_KN, ID: "kn1"},
		[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL})
	assertPermissionFailure(t, ctx, err, berrors.BknBackend_InternalError_CheckPermissionFailed,
		capture, "bkn-safe transport failure: timeout", privateURL)
}

func TestResolveRowFiltersLogsOperation(t *testing.T) {
	capture := capturePermissionLogs(t)
	svc, _, mock, _ := newTestPermissionImpl(t)
	refs := []string{"kn1/orders"}
	mock.EXPECT().ResolveRowFilters(gomock.Any(), interfaces.RowFiltersRequest{
		AccessorID: "u1", ObjectTypeRefs: refs,
	}).Return(interfaces.RowFiltersResponse{}, context.DeadlineExceeded)

	ctx := withAccountInfo(t.Context(), "u1", interfaces.ACCESSOR_TYPE_USER)
	_, err := svc.ResolveRowFilters(ctx, refs)

	assertPermissionFailure(t, ctx, err, berrors.BknBackend_InternalError_CheckPermissionFailed,
		capture, "bkn-safe transport failure: timeout")
	if operation := capture.records[0].Body().AsString(); operation != "ResolveRowFilters failed" {
		t.Errorf("unexpected failure log: %q", operation)
	}
}

func TestFilterVisiblePropertyAccessLogsPropertyLevelResolution(t *testing.T) {
	capture := capturePermissionLogs(t)
	svc, _, mock, _ := newTestPermissionImpl(t)
	mock.EXPECT().ResolvePropertyLevels(gomock.Any(), gomock.Any()).
		Return(interfaces.PropertyLevelsResponse{}, context.DeadlineExceeded)

	ctx := withAccountInfo(t.Context(), "u1", interfaces.ACCESSOR_TYPE_USER)
	_, err := svc.FilterVisiblePropertyAccess(ctx, "kn1/orders", []string{"region"})

	assertPermissionFailure(t, ctx, err, berrors.BknBackend_InternalError_CheckPermissionFailed,
		capture, "bkn-safe transport failure: timeout")
	if operation := capture.records[0].Body().AsString(); operation != "ResolvePropertyLevels failed" {
		t.Errorf("unexpected failure log: %q", operation)
	}
}

func TestUpdateResourceLogsSafePublishFailure(t *testing.T) {
	capture := capturePermissionLogs(t)
	svc, _, _, mq := newTestPermissionImpl(t)
	const diagnostic = "synthetic private broker failure"
	mq.pubErr = fmt.Errorf("publish failed: %w", errors.New(diagnostic))

	err := svc.UpdateResource(t.Context(), interfaces.PermissionResource{Type: interfaces.RESOURCE_TYPE_KN, ID: "kn1"})

	assertPermissionFailure(t, t.Context(), err, berrors.BknBackend_InternalError_UpdateResourceFailed,
		capture, common.SafeErrorSummary(mq.pubErr), diagnostic)
}

func capturePermissionLogs(t *testing.T) *filterLogExporter {
	t.Helper()
	previous := global.GetLoggerProvider()
	capture := &filterLogExporter{}
	provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(capture)))
	global.SetLoggerProvider(provider)
	t.Cleanup(func() {
		global.SetLoggerProvider(previous)
		_ = provider.Shutdown(context.Background())
	})
	return capture
}

func assertPermissionFailure(t *testing.T, ctx context.Context, err error, wantCode string, capture *filterLogExporter, wantCause string, privateValues ...string) {
	t.Helper()
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr == nil || httpErr.HTTPCode != http.StatusInternalServerError || httpErr.ErrorCode != wantCode {
		t.Fatalf("unexpected error: %v", err)
	}
	response := httptest.NewRecorder()
	ginContext, _ := gin.CreateTestContext(response)
	ginContext.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	rest.ReplyError(ginContext, httpErr)
	var publicError struct {
		Code        string         `json:"error_code"`
		Description string         `json:"description"`
		Details     map[string]any `json:"error_details"`
	}
	decodeErr := json.Unmarshal(response.Body.Bytes(), &publicError)
	if decodeErr != nil || response.Code != http.StatusInternalServerError ||
		publicError.Code != wantCode || publicError.Description == "" ||
		publicError.Details == nil || len(publicError.Details) != 0 {
		t.Errorf("unexpected public error response: %d %s (%v)", response.Code, response.Body, decodeErr)
	}
	if len(capture.records) != 1 || capture.records[0].Severity() != otellog.SeverityError {
		t.Fatalf("expected one error log, got %v", capture.records)
	}
	attrs := make(map[string]string)
	capture.records[0].WalkAttributes(func(attr attribute.KeyValue) bool {
		attrs[string(attr.Key)] = attr.Value.AsString()
		return true
	})
	if attrs["cause"] != wantCause || !strings.Contains(attrs["error.message"], wantCode) {
		t.Errorf("unexpected log attributes: %v", attrs)
	}
	for _, privateValue := range privateValues {
		if strings.Contains(response.Body.String(), privateValue) {
			t.Errorf("response exposed private dependency data: %s", response.Body)
		}
		for _, value := range attrs {
			if strings.Contains(value, privateValue) {
				t.Errorf("log exposed private dependency data: %q", value)
			}
		}
	}
}

type filterLogExporter struct {
	records []sdklog.Record
}

func (e *filterLogExporter) Export(_ context.Context, records []sdklog.Record) error {
	for _, record := range records {
		e.records = append(e.records, record.Clone())
	}
	return nil
}

func (*filterLogExporter) Shutdown(context.Context) error   { return nil }
func (*filterLogExporter) ForceFlush(context.Context) error { return nil }
