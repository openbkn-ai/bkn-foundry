// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package vega_backend

import (
	"context"
	"net/http"
	"testing"

	rmock "github.com/openbkn-ai/bkn-foundry/comm-go/rest/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// writeContext is an action execution whose proxy may do operation on resource-1.
func writeContext(operation string) context.Context {
	return interfaces.WithTrustedProxyContext(context.Background(), &interfaces.TrustedProxyContext{
		Caller: interfaces.AccountInfo{ID: "user-1", Type: "user"},
		Proxy:  interfaces.AccountInfo{ID: "proxy-1", Type: interfaces.ProxyAccountTypeApp}, ProxyVersion: 1,
		Binding: interfaces.TrustedProxyBinding{KNID: "kn-1", ChildType: interfaces.PermissionResourceTypeActionType,
			ChildID: "create_order", TargetType: interfaces.ProxyTargetTypeResource, TargetID: "resource-1", Operation: operation},
	})
}

func TestDatasetRowsAreWrittenAsTheProxyForTheCaller(t *testing.T) {
	httpClient := rmock.NewMockHTTPClient(gomock.NewController(t))
	row := map[string]any{"id": "PO/1"}
	check := func(headers map[string]string) {
		require.Equal(t, "user-1", headers[interfaces.HTTP_HEADER_ACCOUNT_ID])
		require.Equal(t, "proxy-1", headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID])
	}
	httpClient.EXPECT().PutNoUnmarshal(gomock.Any(), "http://vega/proxy/resources/resource-1/data/PO%2F1", gomock.Any(), row).
		DoAndReturn(func(_ context.Context, _ string, headers map[string]string, _ any) (int, []byte, error) {
			check(headers)
			return http.StatusOK, []byte(`{"id":"PO/1"}`), nil
		})
	httpClient.EXPECT().DeleteNoUnmarshal(gomock.Any(), "http://vega/proxy/resources/resource-1/data/PO%2F1", gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, headers map[string]string) (int, []byte, error) {
			check(headers)
			return http.StatusNoContent, nil, nil
		})
	access, ctx := newTestAccess(httpClient), writeContext(interfaces.PermissionOperationDataWrite)
	require.NoError(t, access.WriteDatasetRow(ctx, "resource-1", "PO/1", row))
	require.NoError(t, access.DeleteDatasetRow(ctx, "resource-1", "PO/1"))
}

// Vega deletes every row a comma-separated ID names and trims each part: an ID it would read as
// other rows is not sent.
func TestADeleteNeverReachesOtherRows(t *testing.T) {
	access := newTestAccess(rmock.NewMockHTTPClient(gomock.NewController(t)))
	for _, id := range []string{"PO-1,PO-2", " PO-1", "PO-1\t", ""} {
		require.Error(t, access.DeleteDatasetRow(writeContext(interfaces.PermissionOperationDataWrite), "resource-1", id), "%q", id)
	}
}

// Only a binding that lets the action write this dataset does: nothing is sent otherwise.
func TestDatasetRowsNeedTheWriteBindingOfThatDataset(t *testing.T) {
	access := newTestAccess(rmock.NewMockHTTPClient(gomock.NewController(t)))
	for name, ctx := range map[string]context.Context{
		"no proxy":     context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "user-1", Type: "user"}),
		"read binding": writeContext(interfaces.PermissionOperationQueryData),
	} {
		require.Error(t, access.WriteDatasetRow(ctx, "resource-1", "PO-1", map[string]any{}), name)
		require.Error(t, access.DeleteDatasetRow(ctx, "resource-1", "PO-1"), name)
	}
	require.Error(t, access.WriteDatasetRow(writeContext(interfaces.PermissionOperationDataWrite), "resource-2", "PO-1", map[string]any{}))
}

// An action run on the draft or a history version has no proxy: it reads and writes as the caller.
func TestACallerIdentityExecutionReadsAndWritesAsTheCaller(t *testing.T) {
	httpClient := rmock.NewMockHTTPClient(gomock.NewController(t))
	httpClient.EXPECT().PostNoUnmarshal(gomock.Any(), "http://vega/resources/resource-1/data", gomock.Any(), gomock.Any()).
		Return(http.StatusOK, []byte(`{"entries":[]}`), nil)
	httpClient.EXPECT().PutNoUnmarshal(gomock.Any(), "http://vega/resources/resource-1/data/PO-1", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, headers map[string]string, _ any) (int, []byte, error) {
			require.Equal(t, "user-1", headers[interfaces.HTTP_HEADER_ACCOUNT_ID])
			require.NotContains(t, headers, interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID)
			return http.StatusOK, nil, nil
		})
	ctx := interfaces.WithCallerIdentityExecution(context.WithValue(context.Background(),
		interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "user-1", Type: "user"}))
	access := newTestAccess(httpClient)
	_, err := access.QueryResourceData(ctx, "resource-1", nil)
	require.NoError(t, err)
	require.NoError(t, access.WriteDatasetRow(ctx, "resource-1", "PO-1", map[string]any{"id": "PO-1"}))
}

// What is wrong with the values reaches the caller; what a refusal says of the dataset does not.
func TestARefusedDatasetWriteDisclosesOnlyWhatTheCallerCanFix(t *testing.T) {
	httpClient := rmock.NewMockHTTPClient(gomock.NewController(t))
	answer := func(status int, body string) {
		httpClient.EXPECT().PutNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(status, []byte(body), nil)
	}
	access, ctx := newTestAccess(httpClient), writeContext(interfaces.PermissionOperationDataWrite)

	answer(http.StatusBadRequest, `{"error_code":"VegaBackend.Resource.InvalidParameter","error_details":"field \"due\" must be a valid YYYY-MM-DD date"}`)
	downstream, ok := interfaces.AsVegaDownstreamError(access.WriteDatasetRow(ctx, "resource-1", "PO-1", map[string]any{}))
	require.True(t, ok)
	require.Contains(t, downstream.ClientMessage(), "YYYY-MM-DD")

	answer(http.StatusForbidden, `{"error_code":"VegaBackend.Forbidden","error_details":"resource-1 in catalog secret"}`)
	downstream, ok = interfaces.AsVegaDownstreamError(access.WriteDatasetRow(ctx, "resource-1", "PO-1", map[string]any{}))
	require.True(t, ok)
	require.Equal(t, http.StatusForbidden, downstream.StatusCode)
	require.NotContains(t, downstream.Error()+downstream.ClientMessage(), "secret")
}
