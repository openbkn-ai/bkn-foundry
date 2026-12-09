// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package permission

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	mqclient "github.com/openbkn-ai/bkn-foundry/comm-go/mq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

type fakeMQClient struct {
	topic string
	msg   []byte
	err   error
}

func (f *fakeMQClient) Pub(topic string, msg []byte) error {
	f.topic = topic
	f.msg = msg
	return f.err
}

func (f *fakeMQClient) Sub(topic string, channel string, handler mqclient.MessageHandler,
	pollIntervalMilliseconds int64, maxInFlight int, opts ...mqclient.SubOpt) error {
	return nil
}

func (f *fakeMQClient) Close() {}

func TestPermissionServiceImplCheckPermission(t *testing.T) {
	t.Run("rejects missing account", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		svc := &PermissionServiceImpl{pa: access}

		err := svc.CheckPermission(context.Background(),
			interfaces.PermissionResource{ID: "catalog-1", Type: interfaces.AUTH_RESOURCE_TYPE_CATALOG},
			[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL})

		assertHTTPStatus(t, err, http.StatusForbidden)
	})

	t.Run("delegates account and resource to access", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		svc := &PermissionServiceImpl{pa: access}
		ctx := contextWithAccount("user-1", interfaces.ACCESSOR_TYPE_USER)
		resource := interfaces.PermissionResource{ID: "catalog-1", Type: interfaces.AUTH_RESOURCE_TYPE_CATALOG}
		var request interfaces.PermissionChecksRequest
		access.EXPECT().
			CheckPermissions(gomock.Any(), gomock.AssignableToTypeOf(interfaces.PermissionChecksRequest{})).
			DoAndReturn(func(_ context.Context, got interfaces.PermissionChecksRequest) (interfaces.PermissionChecksResponse, error) {
				request = got
				return interfaces.PermissionChecksResponse{Allowed: true, Results: []interfaces.PermissionCheckResult{{
					ResourceType: resource.Type, ResourceID: resource.ID,
					Operation: interfaces.OPERATION_TYPE_MODIFY, Allowed: true,
				}}}, nil
			})

		err := svc.CheckPermission(ctx, resource, []string{interfaces.OPERATION_TYPE_MODIFY})

		require.NoError(t, err)
		assert.Equal(t, "user-1", request.AccessorID)
		require.Len(t, request.Checks, 1)
		assert.Equal(t, resource, request.Checks[0].Resource)
		assert.Equal(t, interfaces.OPERATION_TYPE_MODIFY, request.Checks[0].Operation)
	})

	t.Run("proxy denial is final and preserves the original caller", func(t *testing.T) {
		access := vmock.NewMockPermissionAccess(gomock.NewController(t))
		svc := &PermissionServiceImpl{pa: access}
		caller := interfaces.AccountInfo{ID: "caller", Type: interfaces.ACCESSOR_TYPE_USER}
		ctx := interfaces.WithProxyAccount(contextWithAccount(caller.ID, caller.Type), interfaces.AccountInfo{ID: "proxy", Type: "app"})
		resource := interfaces.PermissionResource{ID: "resource-1", Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE}
		operation := interfaces.OPERATION_TYPE_QUERY_DATA
		access.EXPECT().CheckPermissions(gomock.Any(), interfaces.PermissionChecksRequest{
			AccessorID: "proxy",
			Checks:     []interfaces.PermissionRequirement{{Resource: resource, Operation: operation}},
		}).Return(interfaces.PermissionChecksResponse{Results: []interfaces.PermissionCheckResult{{
			ResourceID: resource.ID, ResourceType: resource.Type, Operation: operation, Allowed: false,
		}}}, nil)
		assertHTTPStatus(t, svc.CheckPermission(ctx, resource, []string{operation}), http.StatusForbidden)
		assert.Equal(t, caller, ctx.Value(interfaces.ACCOUNT_INFO_KEY))
	})

	const diagnostic = "synthetic-private-dependency"
	const dependencyURL = "http://" + diagnostic + ".invalid"
	unknownError := errors.New(diagnostic)
	for _, tc := range []struct {
		name      string
		accessErr error
		wantCause string
	}{
		{"connection refused", &url.Error{Op: "Post", URL: dependencyURL, Err: syscall.ECONNREFUSED},
			"dependency connection refused"},
		{"DNS lookup failure", &url.Error{Op: "Post", URL: dependencyURL, Err: &net.DNSError{Name: diagnostic}},
			"dependency DNS lookup failed"},
		{"other transport failure", &url.Error{Op: "Post", URL: dependencyURL, Err: unknownError},
			"dependency transport failure"},
		{"truncated body", fmt.Errorf("%s: %w", diagnostic, io.ErrUnexpectedEOF),
			"dependency response body truncated"},
		{"invalid JSON response", fmt.Errorf("%s: %w", diagnostic, interfaces.ErrInvalidSafeResponse),
			"invalid bkn-safe response"},
		{"unknown failure", unknownError, fmt.Sprintf("dependency error type: %T, error_hash=sha256:%x, error_length=%d",
			unknownError, sha256.Sum256([]byte(diagnostic)), len(diagnostic))},
	} {
		t.Run("logs "+tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.ErrorLevel)
			sharedLogger := logger.GetLogger()
			original := *sharedLogger
			*sharedLogger = *zap.New(core).Sugar()
			t.Cleanup(func() { *sharedLogger = original })

			access := vmock.NewMockPermissionAccess(gomock.NewController(t))
			access.EXPECT().CheckPermissions(gomock.Any(), gomock.Any()).Return(interfaces.PermissionChecksResponse{}, tc.accessErr)
			svc := &PermissionServiceImpl{pa: access}

			err := svc.CheckPermission(contextWithAccount("user-1", interfaces.ACCESSOR_TYPE_USER),
				interfaces.PermissionResource{ID: "catalog-1", Type: interfaces.AUTH_RESOURCE_TYPE_CATALOG},
				[]string{interfaces.OPERATION_TYPE_DELETE})

			assertHTTPStatus(t, err, http.StatusInternalServerError)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, verrors.VegaBackend_InternalError_CheckPermissionFailed, httpErr.ErrorCode)
			assert.Equal(t, map[string]any{}, httpErr.ErrorDetails)
			assert.NotContains(t, httpErr.Error(), diagnostic)
			entries := logs.All()
			require.Len(t, entries, 1)
			assert.Contains(t, entries[0].Message, "cause="+tc.wantCause)
			assert.NotContains(t, entries[0].Message, diagnostic)
		})
	}

	t.Run("rejects denied result", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		access.EXPECT().CheckPermissions(gomock.Any(), gomock.Any()).Return(interfaces.PermissionChecksResponse{
			Allowed: false, Results: []interfaces.PermissionCheckResult{{
				ResourceType: interfaces.AUTH_RESOURCE_TYPE_CATALOG, ResourceID: "catalog-1",
				Operation: interfaces.OPERATION_TYPE_AUTHORIZE, Allowed: false,
			}},
		}, nil)
		svc := &PermissionServiceImpl{pa: access}

		err := svc.CheckPermission(contextWithAccount("user-1", interfaces.ACCESSOR_TYPE_USER),
			interfaces.PermissionResource{ID: "catalog-1", Type: interfaces.AUTH_RESOURCE_TYPE_CATALOG},
			[]string{interfaces.OPERATION_TYPE_AUTHORIZE})

		assertHTTPStatus(t, err, http.StatusForbidden)
		assert.ErrorContains(t, err, "insufficient permissions")
	})
}

func TestPermissionServiceImplCreateResources(t *testing.T) {
	t.Run("builds policies for account resources and ops", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		svc := &PermissionServiceImpl{pa: access}
		resources := []interfaces.PermissionResource{
			{ID: "catalog-1", Type: interfaces.AUTH_RESOURCE_TYPE_CATALOG, Name: "Catalog 1"},
			{ID: "catalog-2", Type: interfaces.AUTH_RESOURCE_TYPE_CATALOG, Name: "Catalog 2"},
		}
		ops := []string{interfaces.OPERATION_TYPE_VIEW_DETAIL, interfaces.OPERATION_TYPE_MODIFY}
		var policies []interfaces.PermissionPolicy
		access.EXPECT().
			CreateResources(gomock.Any(), gomock.AssignableToTypeOf([]interfaces.PermissionPolicy{})).
			DoAndReturn(func(_ context.Context, got []interfaces.PermissionPolicy) error {
				policies = got
				return nil
			})

		err := svc.CreateResources(contextWithAccount("user-1", interfaces.ACCESSOR_TYPE_USER), resources, ops)

		require.NoError(t, err)
		require.Len(t, policies, 2)
		assert.Equal(t, resources[0], policies[0].Resource)
		assert.Equal(t, interfaces.PermissionAccessor{ID: "user-1", Type: interfaces.ACCESSOR_TYPE_USER},
			policies[0].Accessor)
		assert.Equal(t, []interfaces.PermissionOperation{
			{Operation: interfaces.OPERATION_TYPE_VIEW_DETAIL},
			{Operation: interfaces.OPERATION_TYPE_MODIFY},
		}, policies[0].Operations.Allow)
		assert.Empty(t, policies[0].Operations.Deny)
	})

	t.Run("rejects missing account before access call", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		svc := &PermissionServiceImpl{pa: access}

		err := svc.CreateResources(context.Background(),
			[]interfaces.PermissionResource{{ID: "catalog-1", Type: interfaces.AUTH_RESOURCE_TYPE_CATALOG}},
			[]string{interfaces.OPERATION_TYPE_CREATE})

		assertHTTPStatus(t, err, http.StatusForbidden)
	})

	t.Run("wraps access error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		access.EXPECT().CreateResources(gomock.Any(), gomock.Any()).Return(errors.New("create failed"))
		svc := &PermissionServiceImpl{pa: access}

		err := svc.CreateResources(contextWithAccount("user-1", interfaces.ACCESSOR_TYPE_USER),
			[]interfaces.PermissionResource{{ID: "catalog-1", Type: interfaces.AUTH_RESOURCE_TYPE_CATALOG}},
			[]string{interfaces.OPERATION_TYPE_CREATE})

		assertHTTPStatus(t, err, http.StatusInternalServerError)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, verrors.VegaBackend_InternalError_CreateResourcesFailed, httpErr.ErrorCode)
		assert.Equal(t, map[string]any{}, httpErr.ErrorDetails)
		assert.NotContains(t, httpErr.Error(), "create failed")
	})
}

func TestPermissionServiceImplDeleteResources(t *testing.T) {
	t.Run("skips empty ids", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		svc := &PermissionServiceImpl{pa: access}

		err := svc.DeleteResources(context.Background(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, nil)

		require.NoError(t, err)
	})

	t.Run("converts ids into resources", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		svc := &PermissionServiceImpl{pa: access}
		var resources []interfaces.PermissionResource
		access.EXPECT().
			DeleteResources(gomock.Any(), gomock.AssignableToTypeOf([]interfaces.PermissionResource{})).
			DoAndReturn(func(_ context.Context, got []interfaces.PermissionResource) error {
				resources = got
				return nil
			})

		err := svc.DeleteResources(context.Background(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, []string{"r1", "r2"})

		require.NoError(t, err)
		assert.Equal(t, []interfaces.PermissionResource{
			{ID: "r1", Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE},
			{ID: "r2", Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE},
		}, resources)
	})

	t.Run("wraps access error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		access.EXPECT().DeleteResources(gomock.Any(), gomock.Any()).Return(errors.New("delete failed"))
		svc := &PermissionServiceImpl{pa: access}

		err := svc.DeleteResources(context.Background(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, []string{"r1"})

		assertHTTPStatus(t, err, http.StatusInternalServerError)
	})
}

func TestPermissionServiceImplUpdateResource(t *testing.T) {
	t.Run("publishes resource name modification", func(t *testing.T) {
		mq := &fakeMQClient{}
		svc := &PermissionServiceImpl{mqClient: mq}

		err := svc.UpdateResource(context.Background(),
			interfaces.PermissionResource{ID: "catalog-1", Type: interfaces.AUTH_RESOURCE_TYPE_CATALOG, Name: "Catalog 1"})

		require.NoError(t, err)
		assert.Equal(t, interfaces.AUTHORIZATION_RESOURCE_NAME_MODIFY, mq.topic)
		assert.JSONEq(t, `{"id":"catalog-1","type":"catalog","name":"Catalog 1"}`, string(mq.msg))
	})

	t.Run("wraps publish error", func(t *testing.T) {
		mq := &fakeMQClient{err: errors.New("mq down")}
		svc := &PermissionServiceImpl{mqClient: mq}

		err := svc.UpdateResource(context.Background(),
			interfaces.PermissionResource{ID: "catalog-1", Type: interfaces.AUTH_RESOURCE_TYPE_CATALOG})

		assertHTTPStatus(t, err, http.StatusInternalServerError)
	})
}

func TestPermissionServiceImplFilterResources(t *testing.T) {
	t.Run("returns empty map for empty ids without access call", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		svc := &PermissionServiceImpl{pa: access}

		got, err := svc.FilterVisibleResourcesWithOperations(contextWithAccount("user-1", interfaces.ACCESSOR_TYPE_USER),
			interfaces.AUTH_RESOURCE_TYPE_CATALOG, nil, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL,
		)

		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("delegates filter request and maps result by id", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		var filter interfaces.PermissionResourcesFilter
		access.EXPECT().
			FilterResources(gomock.Any(), gomock.AssignableToTypeOf(interfaces.PermissionResourcesFilter{})).
			DoAndReturn(func(_ context.Context, got interfaces.PermissionResourcesFilter) (map[string]interfaces.PermissionResourceOps, error) {
				filter = got
				return map[string]interfaces.PermissionResourceOps{
					"ignored-key": {ResourceID: "catalog-2", Operations: []string{interfaces.OPERATION_TYPE_MODIFY}},
				}, nil
			})
		svc := &PermissionServiceImpl{pa: access}

		got, err := svc.FilterVisibleResources(contextWithAccount("user-1", interfaces.ACCESSOR_TYPE_USER),
			interfaces.AUTH_RESOURCE_TYPE_CATALOG, []string{"catalog-1", "catalog-2"},
			[]string{interfaces.OPERATION_TYPE_MODIFY}, interfaces.VISIBILITY_MATCH_ANY)

		require.NoError(t, err)
		assert.Equal(t, map[string]interfaces.PermissionResourceOps{
			"catalog-2": {ResourceID: "catalog-2", Operations: []string{interfaces.OPERATION_TYPE_MODIFY}},
		}, got)
		assert.Equal(t, interfaces.PermissionAccessor{ID: "user-1", Type: interfaces.ACCESSOR_TYPE_USER},
			filter.Accessor)
		assert.Equal(t, []interfaces.PermissionResource{
			{ID: "catalog-1", Type: interfaces.AUTH_RESOURCE_TYPE_CATALOG},
			{ID: "catalog-2", Type: interfaces.AUTH_RESOURCE_TYPE_CATALOG},
		}, filter.Resources)
		assert.Equal(t, []string{interfaces.OPERATION_TYPE_MODIFY}, filter.Operations)
		assert.Equal(t, interfaces.VISIBILITY_MATCH_ANY, filter.VisibilityMatch)
		assert.False(t, filter.IncludeOperations)
	})

	t.Run("rejects missing account", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		svc := &PermissionServiceImpl{pa: access}

		got, err := svc.FilterVisibleResourcesWithOperations(context.Background(),
			interfaces.AUTH_RESOURCE_TYPE_CATALOG, []string{"catalog-1"},
			[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL)

		assertHTTPStatus(t, err, http.StatusForbidden)
		assert.Nil(t, got)
	})

	t.Run("wraps access error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		access := vmock.NewMockPermissionAccess(ctrl)
		access.EXPECT().FilterResources(gomock.Any(), gomock.Any()).Return(nil, errors.New("filter failed"))
		svc := &PermissionServiceImpl{pa: access}

		got, err := svc.FilterVisibleResourcesWithOperations(contextWithAccount("user-1", interfaces.ACCESSOR_TYPE_USER),
			interfaces.AUTH_RESOURCE_TYPE_CATALOG, []string{"catalog-1"},
			[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL)

		assertHTTPStatus(t, err, http.StatusInternalServerError)
		assert.Nil(t, got)
	})
}

func contextWithAccount(id string, typ string) context.Context {
	return context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{
		ID:   id,
		Type: typ,
	})
}

func assertHTTPStatus(t *testing.T, err error, status int) {
	t.Helper()
	require.Error(t, err)

	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, status, httpErr.HTTPCode)
}
