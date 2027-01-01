// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package resource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/agiledragon/gomonkey/v2"
	"github.com/mohae/deepcopy"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
)

// newTestService 使用 mockgen 生成的 mock 构建 resourceService
func newTestService(t *testing.T) (*resourceService,
	*vmock.MockResourceAccess,
	*vmock.MockPermissionService,
	*vmock.MockDatasetService,
	*vmock.MockUserMgmtService,
	*vmock.MockCatalogService,
	*vmock.MockBuildTaskAccess) {

	ctrl := gomock.NewController(t)
	mockRA := vmock.NewMockResourceAccess(ctrl)
	mockPS := vmock.NewMockPermissionService(ctrl)
	mockDS := vmock.NewMockDatasetService(ctrl)
	mockUMS := vmock.NewMockUserMgmtService(ctrl)
	mockCS := vmock.NewMockCatalogService(ctrl)
	mockBTA := vmock.NewMockBuildTaskAccess(ctrl)
	mockDTA := vmock.NewMockDiscoverTaskAccess(ctrl)
	mockCF := vmock.NewMockConnectorFactory(ctrl)
	mockLIM := vmock.NewMockLocalIndexManager(ctrl)

	rs := &resourceService{
		ra:  mockRA,
		ps:  mockPS,
		ds:  mockDS,
		ums: mockUMS,
		cs:  mockCS,
		bta: mockBTA,
		dta: mockDTA,
		cf:  mockCF,
		lim: mockLIM,
	}

	// Unrelated service fixtures delegate successful capability checks; dedicated tests replace these providers.
	mockCF.EXPECT().ValidateFilterability(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockLIM.EXPECT().ValidateFilterability(gomock.Any()).Return(nil).AnyTimes()
	mockCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(),
		[]string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, true).
		DoAndReturn(func(_ context.Context, id string, _ []string, _ bool) (bool, *interfaces.Catalog, error) {
			return true, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: id}, ConnectorType: "test-table"}, nil
		}).AnyTimes()
	mockDTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	mockPS.EXPECT().UpsertResourceParents(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockPS.EXPECT().DeleteResourceParents(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	return rs, mockRA, mockPS, mockDS, mockUMS, mockCS, mockBTA
}

type parentAwarePermissionService struct {
	*vmock.MockPermissionService
	upsertParentCalls int
	deleteParentCalls int
	onUpsertParents   func(resourceType, parentType string, items []interfaces.PermissionResourceParent) error
	onDeleteParents   func(resourceType string, resourceIDs []string) error
	onDeleteResources func(ctx context.Context, resourceType string, resourceIDs []string) error
}

func (ps *parentAwarePermissionService) UpsertResourceParents(_ context.Context,
	resourceType, parentType string, items []interfaces.PermissionResourceParent) error {
	ps.upsertParentCalls++
	if ps.onUpsertParents != nil {
		return ps.onUpsertParents(resourceType, parentType, items)
	}
	return nil
}

func (ps *parentAwarePermissionService) DeleteResourceParents(_ context.Context,
	resourceType string, resourceIDs []string) error {
	ps.deleteParentCalls++
	if ps.onDeleteParents != nil {
		return ps.onDeleteParents(resourceType, resourceIDs)
	}
	return nil
}

func (ps *parentAwarePermissionService) DeleteResources(ctx context.Context,
	resourceType string, resourceIDs []string) error {
	if ps.onDeleteResources != nil {
		return ps.onDeleteResources(ctx, resourceType, resourceIDs)
	}
	return ps.MockPermissionService.DeleteResources(ctx, resourceType, resourceIDs)
}

func TestResourceServiceCheckResourcePermission(t *testing.T) {
	for _, accountID := range []string{interfaces.ADMIN_ACCOUNT_ID, "test-user"} {
		t.Run(accountID, func(t *testing.T) {
			ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: accountID})
			for _, operation := range []string{interfaces.OPERATION_TYPE_QUERY_DATA, interfaces.OPERATION_TYPE_DATA_WRITE} {
				t.Run(operation, func(t *testing.T) {
					t.Run("missing resource returns not found without authorization", func(t *testing.T) {
						service, access, permissions, _, _, _, _ := newTestService(t)
						access.EXPECT().GetSummariesByIDs(gomock.Any(), []string{"deleted-resource"}).Return(nil, nil)
						permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

						err := service.CheckResourcePermission(ctx, "deleted-resource", operation)

						var httpErr *httperrors.HTTPError
						require.ErrorAs(t, err, &httpErr)
						assert.Equal(t, http.StatusNotFound, httpErr.HTTPCode)
						assert.Equal(t, verrors.VegaBackend_Resource_NotFound, httpErr.ErrorCode)
					})

					for _, denied := range []bool{false, true} {
						t.Run(fmt.Sprintf("existing resource denied=%t", denied), func(t *testing.T) {
							service, access, permissions, _, _, _, _ := newTestService(t)
							resource := &interfaces.ResourceSummary{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, Category: interfaces.ResourceCategoryAPI}
							access.EXPECT().GetSummariesByIDs(gomock.Any(), []string{resource.ID}).
								Return(map[string]*interfaces.ResourceSummary{resource.ID: resource}, nil)
							var permissionErr error
							if denied {
								permissionErr = httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
							}
							permissions.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
								Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ID: resource.ID,
							}, []string{operation}).DoAndReturn(func(gotCtx context.Context, _ interfaces.PermissionResource, _ []string) error {
								assert.Equal(t, ctx.Value(interfaces.ACCOUNT_INFO_KEY), gotCtx.Value(interfaces.ACCOUNT_INFO_KEY))
								return permissionErr
							})

							err := service.CheckResourcePermission(ctx, resource.ID, operation)

							if denied {
								assert.Same(t, permissionErr, err)
								assert.True(t, interfaces.IsPermissionRefusal(err))
							} else {
								require.NoError(t, err)
							}
						})
					}
				})
			}
		})
	}

	t.Run("managed proxy cannot read built-in resources even when caller is admin", func(t *testing.T) {
		service, access, permissions, _, _, _, _ := newTestService(t)
		resource := &interfaces.ResourceSummary{EntityMetadata: interfaces.EntityMetadata{ID: "internal-resource"}, Builtin: true}
		access.EXPECT().GetSummariesByIDs(gomock.Any(), []string{resource.ID}).
			Return(map[string]*interfaces.ResourceSummary{resource.ID: resource}, nil)
		permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{
			ID: interfaces.ADMIN_ACCOUNT_ID, Type: interfaces.ADMIN_ACCOUNT_TYPE,
		})
		ctx = interfaces.WithProxyAccount(ctx, interfaces.AccountInfo{ID: "kn-proxy", Type: interfaces.ProxyAccountTypeApp})

		err := service.CheckResourcePermission(ctx, resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA)
		assert.True(t, interfaces.IsPermissionRefusal(err))
	})

	t.Run("empty id does not read or authorize", func(t *testing.T) {
		service, access, permissions, _, _, _, _ := newTestService(t)
		access.EXPECT().GetSummariesByIDs(gomock.Any(), gomock.Any()).Times(0)
		permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		err := service.CheckResourcePermission(context.Background(), "", interfaces.OPERATION_TYPE_QUERY_DATA)

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_InvalidParameter_ID, httpErr.ErrorCode)
	})

	t.Run("read failure does not authorize or become not found", func(t *testing.T) {
		service, access, permissions, _, _, _, _ := newTestService(t)
		access.EXPECT().GetSummariesByIDs(gomock.Any(), []string{"resource-1"}).Return(nil, errors.New("read failed"))
		permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		err := service.CheckResourcePermission(context.Background(), "resource-1", interfaces.OPERATION_TYPE_QUERY_DATA)

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_InternalError_GetFailed, httpErr.ErrorCode)
		assert.Empty(t, httpErr.ErrorDetails)
	})

	t.Run("built-in resource remains restricted", func(t *testing.T) {
		service, access, permissions, _, _, _, _ := newTestService(t)
		access.EXPECT().GetSummariesByIDs(gomock.Any(), []string{"resource-1"}).Return(map[string]*interfaces.ResourceSummary{
			"resource-1": {EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, Builtin: true},
		}, nil)
		permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "test-user"})

		err := service.CheckResourcePermission(ctx, "resource-1", interfaces.OPERATION_TYPE_QUERY_DATA)

		assert.True(t, interfaces.IsPermissionRefusal(err))
	})
}

func TestResourceServiceGetAuthorizedResource(t *testing.T) {
	t.Run("permission refusal does not load the stored schema", func(t *testing.T) {
		service, access, permissions, _, _, _, _ := newTestService(t)
		ctx := t.Context()
		summary := &interfaces.ResourceSummary{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}}
		ops := []string{interfaces.OPERATION_TYPE_QUERY_DATA}
		refusal := httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
		gomock.InOrder(
			access.EXPECT().GetSummariesByIDs(gomock.Any(), []string{summary.ID}).
				Return(map[string]*interfaces.ResourceSummary{summary.ID: summary}, nil),
			permissions.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
				Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ID: summary.ID,
			}, ops).Return(refusal),
		)
		access.EXPECT().GetByID(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		access.EXPECT().GetByIDs(gomock.Any(), gomock.Any()).Times(0)

		authorized, err := service.GetAuthorizedResource(ctx, summary.ID, ops...)

		assert.Nil(t, authorized)
		assert.Same(t, refusal, err)
	})

	t.Run("all operations are authorized before completing the resource", func(t *testing.T) {
		service, access, permissions, _, _, _, _ := newTestService(t)
		resource := &interfaces.Resource{ID: "api", Category: interfaces.ResourceCategoryAPI, LogicType: interfaces.APIEffectRead,
			LogicDefinitionStr: `{"request":{"method":"GET","path":"orders"}}`}
		ids := []string{resource.ID}
		operations := []string{interfaces.OPERATION_TYPE_MODIFY, interfaces.OPERATION_TYPE_QUERY_DATA}
		gomock.InOrder(
			access.EXPECT().GetSummariesByIDs(gomock.Any(), ids).Return(map[string]*interfaces.ResourceSummary{
				resource.ID: {EntityMetadata: resource.EntityMetadata, Category: resource.Category},
			}, nil),
			permissions.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
				Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ID: resource.ID,
			}, operations).Return(nil),
			access.EXPECT().GetByIDs(gomock.Any(), ids).Return(map[string]*interfaces.Resource{resource.ID: resource}, nil),
		)

		authorized, err := service.GetAuthorizedResource(t.Context(), resource.ID, operations...)

		require.NoError(t, err)
		assert.Same(t, resource, authorized)
		require.NotNil(t, authorized.APIDefinition)
		assert.Equal(t, "orders", authorized.APIDefinition.Request.Path)
	})

	summary := &interfaces.ResourceSummary{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, UpdateTime: 1}
	for _, tc := range []struct {
		name       string
		resource   *interfaces.Resource
		readError  error
		wantStatus int
		wantCode   string
	}{
		{
			name:       "schema read failure is sanitized after authorization",
			readError:  errors.New("invalid schema in storage"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   verrors.VegaBackend_Resource_InternalError_GetFailed,
		},
		{
			name:       "a changed snapshot is rejected",
			resource:   &interfaces.Resource{EntityMetadata: summary.EntityMetadata, UpdateTime: summary.UpdateTime + 1},
			wantStatus: http.StatusConflict,
			wantCode:   verrors.VegaBackend_Resource_UpdateConflict,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, access, permissions, _, _, _, _ := newTestService(t)
			ids := []string{summary.ID}
			ops := []string{interfaces.OPERATION_TYPE_QUERY_DATA}
			gomock.InOrder(
				access.EXPECT().GetSummariesByIDs(gomock.Any(), ids).Return(map[string]*interfaces.ResourceSummary{summary.ID: summary}, nil),
				permissions.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
					Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ID: summary.ID,
				}, ops).Return(nil),
				access.EXPECT().GetByIDs(gomock.Any(), ids).Return(map[string]*interfaces.Resource{summary.ID: tc.resource}, tc.readError),
			)

			authorized, err := service.GetAuthorizedResource(t.Context(), summary.ID, ops...)

			assert.Nil(t, authorized)
			failure := requireResourceHTTPError(t, err, tc.wantCode)
			assert.Equal(t, tc.wantStatus, failure.HTTPCode)
			if tc.readError != nil {
				assert.Empty(t, failure.ErrorDetails)
			}
		})
	}
}

func TestResourceServiceGetAuthorizedResources(t *testing.T) {
	t.Run("first refusal prevents loading complete schemas", func(t *testing.T) {
		service, access, permissions, _, _, _, _ := newTestService(t)
		ids := []string{"first", "second"}
		op := interfaces.OPERATION_TYPE_QUERY_DATA
		refusal := httperrors.NewHTTPError(t.Context(), http.StatusForbidden, httperrors.PublicError_Forbidden)
		gomock.InOrder(
			access.EXPECT().GetSummariesByIDs(gomock.Any(), ids).Return(map[string]*interfaces.ResourceSummary{
				"first":  {EntityMetadata: interfaces.EntityMetadata{ID: "first"}},
				"second": {EntityMetadata: interfaces.EntityMetadata{ID: "second"}},
			}, nil),
			permissions.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
				Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ID: "first",
			}, []string{op}).Return(refusal),
		)
		access.EXPECT().GetByIDs(gomock.Any(), gomock.Any()).Times(0)

		authorized, err := service.GetAuthorizedResources(t.Context(), ids, op)

		require.ErrorIs(t, err, refusal)
		assert.Nil(t, authorized)
	})

	t.Run("a changed authorization snapshot is rejected", func(t *testing.T) {
		service, access, permissions, _, _, _, _ := newTestService(t)
		ids := []string{"first"}
		op := interfaces.OPERATION_TYPE_QUERY_DATA
		summary := &interfaces.ResourceSummary{EntityMetadata: interfaces.EntityMetadata{ID: ids[0]}}
		resource := &interfaces.Resource{EntityMetadata: summary.EntityMetadata, Builtin: true}
		gomock.InOrder(
			access.EXPECT().GetSummariesByIDs(gomock.Any(), ids).Return(map[string]*interfaces.ResourceSummary{summary.ID: summary}, nil),
			permissions.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
				Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ID: summary.ID,
			}, []string{op}).Return(nil),
			access.EXPECT().GetByIDs(gomock.Any(), ids).Return(map[string]*interfaces.Resource{resource.ID: resource}, nil),
		)

		authorized, err := service.GetAuthorizedResources(t.Context(), ids, op)

		failure := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_UpdateConflict)
		assert.Equal(t, http.StatusConflict, failure.HTTPCode)
		assert.Nil(t, authorized)
	})

	t.Run("schema read errors are sanitized after authorization", func(t *testing.T) {
		service, access, permissions, _, _, _, _ := newTestService(t)
		ids := []string{"first"}
		op := interfaces.OPERATION_TYPE_QUERY_DATA
		summary := &interfaces.ResourceSummary{EntityMetadata: interfaces.EntityMetadata{ID: ids[0]}}
		cause := errors.New("invalid schema while reading storage")
		gomock.InOrder(
			access.EXPECT().GetSummariesByIDs(gomock.Any(), ids).Return(map[string]*interfaces.ResourceSummary{summary.ID: summary}, nil),
			permissions.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
				Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ID: summary.ID,
			}, []string{op}).Return(nil),
			access.EXPECT().GetByIDs(gomock.Any(), ids).Return(nil, cause),
		)

		authorized, err := service.GetAuthorizedResources(t.Context(), ids, op)

		failure := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InternalError_GetFailed)
		assert.Equal(t, http.StatusInternalServerError, failure.HTTPCode)
		assert.NotContains(t, failure.Error(), cause.Error())
		assert.Nil(t, authorized)
	})

	for _, denySecond := range []bool{false, true} {
		t.Run(fmt.Sprintf("deny second=%t", denySecond), func(t *testing.T) {
			service, access, permissions, _, _, _, _ := newTestService(t)
			ids := []string{"first", "second"}
			first := &interfaces.Resource{ID: ids[0]}
			second := &interfaces.Resource{ID: ids[1]}
			var denial error
			if denySecond {
				denial = httperrors.NewHTTPError(t.Context(), http.StatusForbidden, httperrors.PublicError_Forbidden)
			}
			ops := []string{interfaces.OPERATION_TYPE_QUERY_DATA}
			ordered := []any{
				access.EXPECT().GetSummariesByIDs(gomock.Any(), ids).Return(map[string]*interfaces.ResourceSummary{
					first.ID:  {EntityMetadata: first.EntityMetadata},
					second.ID: {EntityMetadata: second.EntityMetadata},
				}, nil),
				permissions.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
					Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ID: first.ID,
				}, ops).Return(nil),
				permissions.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
					Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ID: second.ID,
				}, ops).Return(denial),
			}
			if !denySecond {
				ordered = append(ordered, access.EXPECT().GetByIDs(gomock.Any(), ids).
					Return(map[string]*interfaces.Resource{first.ID: first, second.ID: second}, nil))
			}
			gomock.InOrder(ordered...)

			authorized, err := service.GetAuthorizedResources(t.Context(), ids, interfaces.OPERATION_TYPE_QUERY_DATA)

			if denySecond {
				require.ErrorIs(t, err, denial)
				assert.Nil(t, authorized)
				return
			}
			require.NoError(t, err)
			assert.Same(t, first, authorized[first.ID])
			assert.Same(t, second, authorized[second.ID])
		})
	}
}

func TestResourceServiceInternalLocalIndexTransaction(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockRA := vmock.NewMockResourceAccess(ctrl)
	service := &resourceService{ra: mockRA}
	tx := &sql.Tx{}
	resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, UpdateTime: 42}
	mockRA.EXPECT().GetByID(gomock.Any(), tx, "resource-1").Return(resource, nil)
	mockRA.EXPECT().UpdateLocalIndexState(
		gomock.Any(), tx, "resource-1",
		interfaces.ResourceLocalIndexStatusAvailable,
		"index-v1",
		`{"mode":"batch","cursor":[10]}`,
		resource.UpdateTime,
		gomock.Cond(func(version int64) bool { return version > resource.UpdateTime }),
	).Return(true, nil)

	got, err := service.InternalGetByID(context.Background(), tx, "resource-1")
	require.NoError(t, err)
	assert.Same(t, resource, got)
	updated, err := service.InternalPublishLocalIndex(
		context.Background(), tx, "resource-1",
		"index-v1",
		`{"mode":"batch","cursor":[10]}`,
		resource.UpdateTime,
	)
	require.NoError(t, err)
	assert.True(t, updated)
}

func expectResourceServiceTransaction(t *testing.T, rs *resourceService, commit bool) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	rs.db = db
	mock.ExpectBegin()
	if commit {
		mock.ExpectCommit()
	} else {
		mock.ExpectRollback()
	}
	mock.ExpectClose()
	t.Cleanup(func() {
		require.NoError(t, db.Close())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestValidatePropertyFeaturesRejectsDuplicateFeatureTypes(t *testing.T) {
	err := validatePropertyFeatures(context.Background(), &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{
		Name: "code",
		Features: []interfaces.PropertyFeature{
			{FeatureType: interfaces.PropertyFeatureType_Keyword},
			{FeatureType: interfaces.PropertyFeatureType_Keyword},
		},
	}}})

	httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
	assert.Contains(t, httpErr.ErrorDetails, `property "code" has more than one "keyword" feature`)
}

func TestValidatePropertyFeaturesRejectsDefaultFeatureNameCollision(t *testing.T) {
	schema := []*interfaces.Property{{
		Name: "body",
		Type: interfaces.DataType_Text,
		Features: []interfaces.PropertyFeature{{
			FeatureName: interfaces.LocalIndexKeywordSubfieldName,
			FeatureType: interfaces.PropertyFeatureType_Fulltext,
		}},
	}}
	AddDefaultStringAndTextFeatures(schema, nil)

	err := validatePropertyFeatures(context.Background(), &interfaces.Resource{SchemaDefinition: schema})

	httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
	assert.Contains(t, httpErr.ErrorDetails, `property "body" has more than one feature named "keyword"`)
}

func TestValidatePropertyFeaturesRejectsQualifiedFeatureName(t *testing.T) {
	err := validatePropertyFeatures(context.Background(), &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{
		Name: "title",
		Type: interfaces.DataType_Text,
		Features: []interfaces.PropertyFeature{{
			FeatureName: "title.keyword",
			FeatureType: interfaces.PropertyFeatureType_Keyword,
		}},
	}}})

	httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
	assert.Contains(t, httpErr.ErrorDetails, `feature name "title.keyword" must be relative to property "title"`)
}

func TestValidateLocalIndexVectorOutputs(t *testing.T) {
	err := validateLocalIndexVectorOutputs(context.Background(), []*interfaces.Property{
		{
			Name: "content",
			Type: interfaces.DataType_Text,
			Features: []interfaces.PropertyFeature{{
				FeatureType: interfaces.PropertyFeatureType_Vector,
			}},
		},
		{Name: "content_vector", Type: interfaces.DataType_String},
	})

	httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
	assert.Contains(t, httpErr.ErrorDetails, `generated vector field "content_vector" conflicts with a logical property "content_vector"`)
}

func TestValidateDatasetVectorOutputsRejectsObjectParent(t *testing.T) {
	err := validateDatasetVectorOutputs(t.Context(), []*interfaces.Property{
		{
			Name: "a.content",
			Type: interfaces.DataType_Text,
			Features: []interfaces.PropertyFeature{{
				FeatureType: interfaces.PropertyFeatureType_Vector,
			}},
		},
		{Name: "a.content_vector.value", Type: interfaces.DataType_String},
	})
	httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
	assert.Equal(t, "a.content_vector", httpErr.Metadata["FieldName"])
}

func TestResourceServiceInternalMetadataUpdateConflict(t *testing.T) {
	t.Run("semantic metadata", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		expectedUpdateTime := int64(42)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, UpdateTime: 43}
		mockRA.EXPECT().UpdateSemanticMetadata(gomock.Any(), nil, resource, expectedUpdateTime).
			Return(int64(0), nil)

		err := rs.InternalUpdateSemanticMetadata(context.Background(), nil, resource, expectedUpdateTime)
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_UpdateConflict)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	})

	t.Run("discovery metadata", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		expectedUpdateTime := int64(42)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, UpdateTime: 43, SchemaDefinition: []*interfaces.Property{{Name: "id"}}}
		current := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, UpdateTime: expectedUpdateTime, SchemaDefinition: []*interfaces.Property{{Name: "id"}}}
		tx := &sql.Tx{}
		mockRA.EXPECT().GetByID(gomock.Any(), tx, "r1").Return(current, nil)
		mockRA.EXPECT().UpdateDiscoveryMetadata(gomock.Any(), tx, resource, expectedUpdateTime).
			Return(int64(0), nil)

		err := rs.InternalUpdateDiscoveryMetadata(context.Background(), tx, resource, expectedUpdateTime)
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_UpdateConflict)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	})
}

func TestResourceServicePrepareResourceIndex(t *testing.T) {
	rs := &resourceService{}
	for _, kind := range []string{"api", "query", "composite"} {
		t.Run(kind, func(t *testing.T) {
			r := &interfaces.Resource{Category: interfaces.ResourceCategoryLogicalView, LogicalType: kind,
				SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}, {Name: "line", Type: interfaces.DataType_String}},
			}
			if kind == "api" {
				r.Category = interfaces.ResourceCategoryAPI
			}
			require.NoError(t, rs.prepareResourceIndex(t.Context(), r, false))
			require.Empty(t, FieldsWithoutRequiredDefaultFeatures(r.SchemaDefinition))
			assert.Nil(t, r.IndexConfig)
			r.IndexConfig = &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"id", "line"}}
			require.NoError(t, rs.prepareResourceIndex(t.Context(), r, false))
			r.IndexConfig.IncrementalFields = []string{"id"}
			err := rs.prepareResourceIndex(t.Context(), r, false)
			assert.NotNil(t, requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter_IncrementalFields))
			r.IndexConfig = &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"private"}}
			err = rs.prepareResourceIndex(t.Context(), r, false)
			assert.NotNil(t, requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter_PrimaryKeyFields))
		})
	}
}

func TestIndexSourceDefinitionChanged(t *testing.T) {
	type sqlView struct {
		QueryFormat string `json:"query_format"`
		Query       string `json:"query"`
	}
	r := &interfaces.Resource{
		Category: interfaces.ResourceCategoryLogicalView, LogicalType: "query",
		LogicalViewDefinition: sqlView{QueryFormat: "sql", Query: "SELECT id FROM {{orders}}"},
		SourceMetadata:        map[string]any{"sql_inputs": map[string]any{"orders": "input-v1"}},
	}
	original := *r
	r.LogicalViewDefinition = json.RawMessage(`{"query":"SELECT id FROM {{orders}}","query_format":"sql"}`)
	r.Name = "renamed"
	changed, err := IndexSourceDefinitionChanged(&original, r)
	require.NoError(t, err)
	assert.False(t, changed, "storage and prepared definition must agree")
	r.SourceMetadata = map[string]any{"sql_inputs": map[string]any{"orders": "input-v2"}}
	changed, err = IndexSourceDefinitionChanged(&original, r)
	require.NoError(t, err)
	assert.True(t, changed, "new source bindings change the definition")

	t.Run("API column positions are source bindings", func(t *testing.T) {
		first := &interfaces.Property{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer}
		second := &interfaces.Property{Name: "amount", OriginalName: "amount", Type: interfaces.DataType_Integer}
		before := &interfaces.Resource{
			Category: interfaces.ResourceCategoryAPI, APIDefinition: &interfaces.APIDefinition{},
			IndexConfig:      &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"id"}},
			SchemaDefinition: []*interfaces.Property{first, second},
		}
		after := *before
		after.SchemaDefinition = []*interfaces.Property{second, first}
		beforeConfig, err := ResourceIndexConfigFingerprint(before)
		require.NoError(t, err)
		afterConfig, err := ResourceIndexConfigFingerprint(&after)
		require.NoError(t, err)
		require.Equal(t, beforeConfig, afterConfig)

		changed, err := IndexSourceDefinitionChanged(before, &after)
		require.NoError(t, err)
		assert.True(t, changed)
	})
}

func TestValidateIndexConfigKeyFields(t *testing.T) {
	schema := []*interfaces.Property{
		{Name: "id", Type: interfaces.DataType_Integer},
		{Name: "updated_at", Type: interfaces.DataType_Timestamp},
		{Name: "body", Type: interfaces.DataType_Text},
	}

	t.Run("allows an empty key configuration", func(t *testing.T) {
		require.NoError(t, ValidateIndexConfigKeyFields(context.Background(), &interfaces.Resource{SchemaDefinition: schema}, nil))
	})

	t.Run("allows configured primary and incremental fields", func(t *testing.T) {
		err := ValidateIndexConfigKeyFields(context.Background(), &interfaces.Resource{SchemaDefinition: schema}, &interfaces.ResourceIndexConfig{
			PrimaryKeyFields:  []string{"id"},
			IncrementalFields: []string{"updated_at", "id"},
		})
		require.NoError(t, err)
	})

	t.Run("allows temporal primary keys", func(t *testing.T) {
		schema := []*interfaces.Property{
			{Name: "day", Type: interfaces.DataType_Date},
			{Name: "created", Type: interfaces.DataType_Datetime},
			{Name: "updated", Type: interfaces.DataType_Timestamp},
		}
		for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryAPI, interfaces.ResourceCategoryLogicalView} {
			resource := &interfaces.Resource{Category: category, SchemaDefinition: schema}
			for _, fields := range [][]string{{"day"}, {"created"}, {"updated"}, {"day", "created", "updated"}} {
				require.NoError(t, ValidateIndexConfigKeyFields(t.Context(), resource, &interfaces.ResourceIndexConfig{PrimaryKeyFields: fields}))
			}
		}
	})

	t.Run("rejects primary keys absent from schema", func(t *testing.T) {
		err := ValidateIndexConfigKeyFields(context.Background(), &interfaces.Resource{SchemaDefinition: schema}, &interfaces.ResourceIndexConfig{
			PrimaryKeyFields: []string{"missing_id"},
		})
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter_PrimaryKeyFields)
		require.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		require.Contains(t, httpErr.ErrorDetails, `primary_key_fields field "missing_id"`)
	})

	t.Run("rejects unsupported primary key types", func(t *testing.T) {
		err := ValidateIndexConfigKeyFields(context.Background(), &interfaces.Resource{SchemaDefinition: schema}, &interfaces.ResourceIndexConfig{
			PrimaryKeyFields: []string{"body"},
		})
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter_PrimaryKeyFields)
		require.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		require.Contains(t, httpErr.ErrorDetails, `unsupported type "text"`)
	})

	t.Run("rejects duplicate primary keys and unsupported incremental types", func(t *testing.T) {
		err := ValidateIndexConfigKeyFields(context.Background(), &interfaces.Resource{SchemaDefinition: schema}, &interfaces.ResourceIndexConfig{
			PrimaryKeyFields: []string{"id", "id"},
		})
		_ = requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter_PrimaryKeyFields)

		err = ValidateIndexConfigKeyFields(context.Background(), &interfaces.Resource{SchemaDefinition: schema}, &interfaces.ResourceIndexConfig{
			IncrementalFields: []string{"body"},
		})
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter_IncrementalFields)
		assert.Contains(t, httpErr.ErrorDetails, `unsupported type "text"`)
	})
	t.Run("allows exact integer decimal keys regardless of connector", func(t *testing.T) {
		for _, test := range []struct {
			name, nativeType, originalName, originalType string
			precision, scale                             int
			attributes                                   map[string]any
			eligible                                     bool
		}{
			{name: "integer NUMBER", nativeType: "number", originalName: "ID", precision: 38, eligible: true},
			{name: "bare NUMBER", nativeType: "number", originalName: "ID"},
			{name: "source positive scale wins over attributes", nativeType: "number", originalName: "ID", precision: 18, scale: 2,
				attributes: map[string]any{"precision": 18, "scale": 0}},
			{name: "negative scale", nativeType: "numeric", originalName: "ID", precision: 18, scale: -2, eligible: true},
			{name: "zero scale", nativeType: "decimal", originalName: "ID", precision: 18, eligible: true},
			{name: "unmatched source column", nativeType: "number", originalName: "OTHER_ID", precision: 18},
			{name: "effective attribute fallback", nativeType: "numeric", originalName: "ID", originalType: "numeric(18,3)",
				attributes: map[string]any{"precision": 10, "scale": -2}, eligible: true},
			{name: "original type alone does not supply precision", nativeType: "numeric", originalName: "ID", originalType: "numeric(18,-3)"},
		} {
			t.Run(test.name, func(t *testing.T) {
				config := &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"key"}, IncrementalFields: []string{"key"}}
				resource := &interfaces.Resource{
					Category:    interfaces.ResourceCategoryTable,
					IndexConfig: config,
					SchemaDefinition: []*interfaces.Property{{Name: "key", OriginalName: test.originalName, OriginalType: test.originalType,
						Type: interfaces.DataType_Decimal, Attributes: test.attributes}},
					SourceMetadata: map[string]any{"columns": []interfaces.TableColumnMeta{{Name: "ID", Type: test.nativeType, NumPrecision: test.precision, NumScale: test.scale}}},
				}
				originalAttributes := maps.Clone(test.attributes)
				err := ValidateIndexConfigKeyFields(t.Context(), resource, config)
				assert.Equal(t, originalAttributes, resource.SchemaDefinition[0].Attributes)
				if test.eligible {
					require.NoError(t, err)
					return
				}
				primaryError := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter_PrimaryKeyFields)
				assert.Equal(t, http.StatusBadRequest, primaryError.HTTPCode)
				config.PrimaryKeyFields = nil
				err = ValidateIndexConfigKeyFields(t.Context(), resource, config)
				incrementalError := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter_IncrementalFields)
				assert.Equal(t, http.StatusBadRequest, incrementalError.HTTPCode)
			})
		}
	})
}

func TestResourceServiceCheckExistByID(t *testing.T) {
	t.Run("check exist by idfound", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		mockRA.EXPECT().GetByID(gomock.Any(), nil, "r1").
			Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}}, nil)

		exists, err := rs.checkExistByID(context.Background(), "r1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !exists {
			t.Error("expected resource to exist")
		}
	})
	t.Run("check exist by idnot found", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		mockRA.EXPECT().GetByID(gomock.Any(), nil, "missing").
			Return(nil, nil)

		exists, err := rs.checkExistByID(context.Background(), "missing")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if exists {
			t.Error("expected resource to not exist")
		}
	})
	t.Run("check exist by iderror", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		mockRA.EXPECT().GetByID(gomock.Any(), nil, "r1").
			Return(nil, fmt.Errorf("db error"))

		_, err := rs.checkExistByID(context.Background(), "r1")
		if err == nil {
			t.Fatal("expected error")
		}
	})
}

func TestResourceServiceGetByID(t *testing.T) {
	t.Run("API public reads redact copies while internal reads retain ciphertext", func(t *testing.T) {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
				rs, ra, ps, _, ums, _, _ := newTestService(t)
				req := apiResourceLifecycleRequest()
				req.APIDefinition.Variables = map[string]interfaces.CatalogVariable{"credential": {Value: "ENC:fixture-ciphertext", Sensitive: true}, "timeout": {Value: "30"}}
				encoded, err := json.Marshal(req.APIDefinition)
				require.NoError(t, err)
				raw := apiResourceLifecycleStored(req, string(encoded))
				require.NoError(t, json.Unmarshal([]byte("{}"), &raw.IndexConfig))
				if batch {
					ra.EXPECT().GetByIDs(gomock.Any(), []string{req.ID}).Return(map[string]*interfaces.Resource{req.ID: raw}, nil).Times(2)
				} else {
					ra.EXPECT().GetByID(gomock.Any(), nil, req.ID).Return(raw, nil).Times(2)
				}
				ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, []string{req.ID}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL).
					Return(map[string]interfaces.PermissionResourceOps{req.ID: {ResourceID: req.ID}}, nil)
				ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
				var public, internal *interfaces.Resource
				if batch {
					items, err := rs.GetByIDs(t.Context(), []string{req.ID}, false)
					require.NoError(t, err)
					public = items[0]
					stored, err := rs.InternalGetByIDs(t.Context(), []string{req.ID})
					require.NoError(t, err)
					internal = stored[req.ID]
				} else {
					public, err = rs.GetByID(t.Context(), req.ID)
					require.NoError(t, err)
					internal, err = rs.InternalGetByID(t.Context(), nil, req.ID)
					require.NoError(t, err)
				}
				assert.Nil(t, public.APIDefinition.Variables["credential"].Value)
				assert.True(t, public.APIDefinition.Variables["credential"].Sensitive)
				assert.Equal(t, "30", public.APIDefinition.Variables["timeout"].Value)
				serialized, err := json.Marshal(public)
				require.NoError(t, err)
				assert.NotContains(t, string(serialized), "fixture-ciphertext")
				assert.NotContains(t, string(serialized), `"index_config"`)
				assert.Contains(t, string(serialized), `"credential":{"sensitive":true}`)
				assert.Equal(t, "ENC:fixture-ciphertext", internal.APIDefinition.Variables["credential"].Value)
				assert.Nil(t, internal.IndexConfig)
				assert.Equal(t, string(encoded), raw.LogicDefinitionStr)
			})
		}
	})
	t.Run("completes historical filterability without persisting a read", func(t *testing.T) {
		rs, ra, ps, _, ums, _, _ := newTestService(t)
		const stored = `[{"name":"id","type":"integer"},{"name":"payload","type":"json"},{"name":"disabled","type":"integer","filterable":false},{"name":"explicit","type":"json","filterable":true}]`
		var schema []*interfaces.Property
		require.NoError(t, json.Unmarshal([]byte(stored), &schema))
		ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(&interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: interfaces.ResourceCategoryTable, SchemaDefinition: schema,
		}, nil)
		ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			[]string{"r1"}, gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{"r1": {ResourceID: "r1", Operations: []string{"view_detail"}}}, nil)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		got, err := rs.GetByID(t.Context(), "r1")
		require.NoError(t, err)
		require.Len(t, got.SchemaDefinition, 4)
		for i, expected := range []bool{true, false, false, true} {
			require.NotNil(t, got.SchemaDefinition[i].Filterable)
			assert.Equal(t, expected, *got.SchemaDefinition[i].Filterable)
		}
		encoded, err := json.Marshal(got.SchemaDefinition)
		require.NoError(t, err)
		assert.Contains(t, string(encoded), `"filterable":false`)
		// No access-layer write is expected: the stored JSON remains historical.
		var persisted []*interfaces.Property
		require.NoError(t, json.Unmarshal([]byte(stored), &persisted))
		assert.Nil(t, persisted[0].Filterable)
		assert.Nil(t, persisted[1].Filterable)
	})

	t.Run("proxy account cannot bypass internal resource guard", func(t *testing.T) {
		rs, mockRA, _, _ := newResourcePermissionTestService(t)
		mockRA.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat-int", Builtin: true}, nil)

		_, err := rs.GetByID(interfaces.WithProxyAccount(context.Background(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), "r1")
		require.Error(t, err)
	})

	t.Run("keeps resource when account name lookup fails", func(t *testing.T) {
		rs, mockRA, mockPS, _, mockUMS, _, _ := newTestService(t)
		mockRA.EXPECT().GetByID(gomock.Any(), nil, "r1").
			Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "test"}}, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			[]string{"r1"}, gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{
				"r1": {ResourceID: "r1", Operations: []string{"view_detail"}},
			}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(errors.New("user management unavailable"))

		resource, err := rs.GetByID(context.Background(), "r1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resource.ID != "r1" {
			t.Errorf("expected ID 'r1', got '%s'", resource.ID)
		}
	})
	t.Run("does not query dataset row count for generic service reads", func(t *testing.T) {
		rs, mockRA, mockPS, _, mockUMS, _, _ := newTestService(t)
		mockRA.EXPECT().GetByID(gomock.Any(), nil, "dataset-1").
			Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, Category: interfaces.ResourceCategoryDataset}, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			[]string{"dataset-1"}, gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{
				"dataset-1": {ResourceID: "dataset-1", Operations: []string{"view_detail"}},
			}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		resource, err := rs.GetByID(context.Background(), "dataset-1")

		require.NoError(t, err)
		assert.Nil(t, resource.ColumnCount)
		assert.Nil(t, resource.RowCount)
	})
	t.Run("get by idnot found", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		mockRA.EXPECT().GetByID(gomock.Any(), nil, "missing").
			Return(nil, nil)

		_, err := rs.GetByID(context.Background(), "missing")
		if err == nil {
			t.Fatal("expected error for not found resource")
		}
	})
	t.Run("get by iddberror", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		mockRA.EXPECT().GetByID(gomock.Any(), nil, "r1").
			Return(nil, fmt.Errorf("db error"))

		_, err := rs.GetByID(context.Background(), "r1")
		if err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("built-in admin reads internal resource through resource hierarchy", func(t *testing.T) {
		rs, ra, ps, ums := newResourcePermissionTestService(t)
		ra.EXPECT().GetByID(gomock.Any(), nil, "r1").
			Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat-int", Builtin: true}, nil)
		ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			[]string{"r1"}, gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{"r1": {ResourceID: "r1", Operations: interfaces.COMMON_OPERATIONS}}, nil)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
			interfaces.AccountInfo{ID: interfaces.ADMIN_ACCOUNT_ID})
		res, err := rs.GetByID(ctx, "r1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res == nil || len(res.Operations) == 0 {
			t.Fatalf("expected operations to be filled, got %+v", res)
		}
	})
	t.Run("non-admin cannot read internal resource", func(t *testing.T) {
		rs, ra, _, _ := newResourcePermissionTestService(t)
		ra.EXPECT().GetByID(gomock.Any(), nil, "r1").
			Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat-int", Builtin: true}, nil)

		_, err := rs.GetByID(context.Background(), "r1")
		if err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("rejects a non-internal resource without account permission", func(t *testing.T) {
		rs, ra, ps, _ := newResourcePermissionTestService(t)
		ra.EXPECT().GetByID(gomock.Any(), nil, "r1").
			Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat-user"}, nil)
		ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			gomock.Any(), gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{}, nil)
		// 同上：回落到目录，目录也没批。

		_, err := rs.GetByID(context.Background(), "r1")
		if err == nil {
			t.Fatal("expected error")
		}
	})
}

func TestResourceServiceInternalGetByIDs(t *testing.T) {
	rs, mockRA, _, _, _, _, _ := newTestService(t)
	empty, err := rs.InternalGetByIDs(context.Background(), nil)
	require.NoError(t, err)
	assert.Empty(t, empty)

	ids := []string{"missing", "r2", "r1"}
	rows := map[string]*interfaces.Resource{
		"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SchemaDefinition: []*interfaces.Property{{Name: "id"}}},
		"r2": {EntityMetadata: interfaces.EntityMetadata{ID: "r2"}},
	}
	mockRA.EXPECT().GetByIDs(gomock.Any(), ids).Return(rows, nil)
	got, err := rs.InternalGetByIDs(context.Background(), ids)
	require.NoError(t, err)
	assert.Equal(t, rows, got)
	assert.NotContains(t, got, "missing")
	require.NotNil(t, got["r1"].ColumnCount)
	assert.Equal(t, 1, *got["r1"].ColumnCount)
}

func TestResourceServiceGetByIDs(t *testing.T) {
	t.Run("public read preserves requested order from keyed access results", func(t *testing.T) {
		rs, mockRA, mockPS, _, mockUMS, _, _ := newTestService(t)
		ids := []string{"r1", "r2"}
		mockRA.EXPECT().GetByIDs(gomock.Any(), ids).
			Return(map[string]*interfaces.Resource{"r2": {EntityMetadata: interfaces.EntityMetadata{ID: "r2"}}, "r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}}}, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			ids, gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{
				"r1": {ResourceID: "r1"}, "r2": {ResourceID: "r2"},
			}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		resources, err := rs.GetByIDs(context.Background(), ids, false)
		require.NoError(t, err)
		require.Len(t, resources, 2)
		assert.Equal(t, ids, []string{resources[0].ID, resources[1].ID})
	})
	t.Run("proxy read still requires resource authorization", func(t *testing.T) {
		rs, mockRA, mockPS, _, mockUMS, _, _ := newTestService(t)
		want := []*interfaces.Resource{{
			EntityMetadata:   interfaces.EntityMetadata{ID: "r1"},
			CatalogID:        "cat-user",
			SchemaDefinition: []*interfaces.Property{{Name: "id"}},
		}}
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).Return(map[string]*interfaces.Resource{"r1": want[0]}, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, []string{"r1"}, gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).Return(map[string]interfaces.PermissionResourceOps{"r1": {ResourceID: "r1"}}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		got, err := rs.GetByIDs(interfaces.WithProxyAccount(context.Background(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), []string{"r1"}, false)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		require.NotNil(t, got[0].ColumnCount)
		assert.Equal(t, 1, *got[0].ColumnCount)
	})

	t.Run("proxy read preserves requested order after authorization", func(t *testing.T) {
		rs, mockRA, mockPS, _, mockUMS, _, _ := newTestService(t)
		ids := []string{"r2", "missing", "r1"}
		mockRA.EXPECT().GetByIDs(gomock.Any(), ids).Return(map[string]*interfaces.Resource{
			"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}}, "r2": {EntityMetadata: interfaces.EntityMetadata{ID: "r2"}},
		}, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ids, gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).Return(map[string]interfaces.PermissionResourceOps{"r1": {ResourceID: "r1"}, "r2": {ResourceID: "r2"}}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		got, err := rs.GetByIDs(interfaces.WithProxyAccount(context.Background(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), ids, false)
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, []string{"r2", "r1"}, []string{got[0].ID, got[1].ID})
	})

	t.Run("includes stored and dataset row counts when requested", func(t *testing.T) {
		count := int64(42)
		rs, mockRA, mockPS, mockDS, mockUMS, _, _ := newTestService(t)
		table := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "table-1"},
			RowCount:       &count,
			Category:       interfaces.ResourceCategoryTable,
			SourceMetadata: map[string]any{"properties": map[string]any{"row_count": float64(42), "estimated_row_count": float64(41)}},
		}
		fileset := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "fileset-1"},
			Category:       interfaces.ResourceCategoryFileset,
			SourceMetadata: map[string]any{"properties": map[string]any{"estimated_row_count": json.Number("9007199254740993")}},
		}
		withoutMetadata := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api-1"}, Category: interfaces.ResourceCategoryAPI}
		staleTime := int64(100)
		dataset := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, Category: interfaces.ResourceCategoryDataset, RowCountTime: &staleTime}
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"table-1", "fileset-1", "api-1", "dataset-1"}).
			Return(map[string]*interfaces.Resource{"table-1": table, "fileset-1": fileset, "api-1": withoutMetadata, "dataset-1": dataset}, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, gomock.Any(), gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).Return(map[string]interfaces.PermissionResourceOps{"table-1": {ResourceID: "table-1"}, "fileset-1": {ResourceID: "fileset-1"}, "api-1": {ResourceID: "api-1"}, "dataset-1": {ResourceID: "dataset-1"}}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
		mockDS.EXPECT().CountDocuments(gomock.Any(), dataset).Return(int64(7), nil)

		resources, err := rs.GetByIDs(
			interfaces.WithProxyAccount(context.Background(), interfaces.AccountInfo{ID: "proxy", Type: "app"}),
			[]string{"table-1", "fileset-1", "api-1", "dataset-1"},
			true,
		)

		require.NoError(t, err)
		require.NotNil(t, resources[0].RowCount)
		assert.Equal(t, int64(42), *resources[0].RowCount)
		require.NotNil(t, resources[0].EstimatedRowCount)
		assert.Equal(t, int64(41), *resources[0].EstimatedRowCount)
		assert.Nil(t, resources[1].RowCount)
		require.NotNil(t, resources[1].EstimatedRowCount)
		assert.Equal(t, int64(9007199254740993), *resources[1].EstimatedRowCount)
		assert.Nil(t, resources[2].RowCount)
		require.NotNil(t, resources[3].RowCount)
		assert.Equal(t, int64(7), *resources[3].RowCount)
	})

	t.Run("omits table and dataset row counts when not requested", func(t *testing.T) {
		rs, mockRA, mockPS, _, mockUMS, _, _ := newTestService(t)
		tableRows := int64(42)
		datasetRows := int64(7)
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"table-1", "dataset-1"}).
			Return(map[string]*interfaces.Resource{
				"table-1":   {EntityMetadata: interfaces.EntityMetadata{ID: "table-1"}, Category: interfaces.ResourceCategoryTable, RowCount: &tableRows},
				"dataset-1": {EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, Category: interfaces.ResourceCategoryDataset, RowCount: &datasetRows},
			}, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, gomock.Any(), gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).Return(map[string]interfaces.PermissionResourceOps{"table-1": {ResourceID: "table-1"}, "dataset-1": {ResourceID: "dataset-1"}}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		resources, err := rs.GetByIDs(
			interfaces.WithProxyAccount(context.Background(), interfaces.AccountInfo{ID: "proxy", Type: "app"}),
			[]string{"table-1", "dataset-1"},
			false,
		)

		require.NoError(t, err)
		assert.Nil(t, resources[0].RowCount)
		assert.Nil(t, resources[1].RowCount)
	})

	t.Run("keeps dataset details available when counting rows fails", func(t *testing.T) {
		rs, mockRA, mockPS, mockDS, mockUMS, _, _ := newTestService(t)
		staleTime := int64(100)
		dataset := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, Category: interfaces.ResourceCategoryDataset, RowCountTime: &staleTime}
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"dataset-1"}).
			Return(map[string]*interfaces.Resource{"dataset-1": dataset}, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, gomock.Any(), gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).Return(map[string]interfaces.PermissionResourceOps{"dataset-1": {ResourceID: "dataset-1"}}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
		mockDS.EXPECT().CountDocuments(gomock.Any(), dataset).Return(int64(0), errors.New("count failed"))

		resources, err := rs.GetByIDs(
			interfaces.WithProxyAccount(context.Background(), interfaces.AccountInfo{ID: "proxy", Type: "app"}),
			[]string{"dataset-1"},
			true,
		)

		require.NoError(t, err)
		assert.Nil(t, resources[0].RowCount)
		assert.Nil(t, resources[0].RowCountTime)
	})

	t.Run("get by ids success", func(t *testing.T) {
		rs, mockRA, mockPS, _, mockUMS, _, _ := newTestService(t)
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1", "r2"}).
			Return(map[string]*interfaces.Resource{"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}}, "r2": {EntityMetadata: interfaces.EntityMetadata{ID: "r2"}}}, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			[]string{"r1", "r2"}, gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{
				"r1": {ResourceID: "r1", Operations: []string{"view_detail"}},
				"r2": {ResourceID: "r2", Operations: []string{"view_detail"}},
			}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		resources, err := rs.GetByIDs(context.Background(), []string{"r1", "r2"}, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resources) != 2 {
			t.Errorf("expected 2 resources, got %d", len(resources))
		}
	})
}

func TestResourceUpdateUsesFeatureSemanticsForEverySupportedCategory(t *testing.T) {
	current := []interfaces.PropertyFeature{
		{FeatureName: "fulltext", FeatureType: interfaces.PropertyFeatureType_Fulltext},
		{
			FeatureName: "keyword",
			FeatureType: interfaces.PropertyFeatureType_Keyword,
			Config:      map[string]any{"ignore_above": 256},
		},
	}
	requested := []interfaces.PropertyFeature{
		{
			FeatureName: "keyword",
			FeatureType: interfaces.PropertyFeatureType_Keyword,
			Description: "Exact match",
			IsDefault:   true,
			Config:      map[string]any{"ignore_above": 256},
		},
		{
			FeatureName: "fulltext",
			FeatureType: interfaces.PropertyFeatureType_Fulltext,
			Description: "Search",
			IsDefault:   true,
			IsNative:    true,
		},
	}

	for _, category := range []string{
		interfaces.ResourceCategoryTable,
		interfaces.ResourceCategoryDataset,
	} {
		t.Run(category, func(t *testing.T) {
			changed, _, err := (&resourceService{}).validateResourceUpdateScope(
				context.Background(),
				&interfaces.Resource{
					CatalogID: "catalog-1",
					Category:  category,
					SchemaDefinition: []*interfaces.Property{{
						Name: "content", OriginalName: "content", Type: interfaces.DataType_Text, Features: current,
					}},
				},
				&interfaces.UpdateResourceRequest{
					SchemaDefinition: []*interfaces.Property{{
						Name: "content", OriginalName: "content", Type: interfaces.DataType_Text, Features: requested,
					}},
				},
			)

			require.NoError(t, err)
			assert.False(t, changed)
		})
	}
}

func TestValidateResourceUpdateScopeRejectsPreparedLogicalTypeChange(t *testing.T) {
	views := vmock.NewMockLogicalViewService(gomock.NewController(t))
	previous := GetLogicalViewService()
	SetLogicalViewService(views)
	t.Cleanup(func() { SetLogicalViewService(previous) })

	resource := &interfaces.Resource{
		CatalogID: "catalog-1", Category: interfaces.ResourceCategoryLogicalView, LogicalType: "derived",
	}
	req := &interfaces.UpdateResourceRequest{}
	rs, _, _, _, _, catalogs, _ := newTestService(t)
	catalog := &interfaces.Catalog{ID: resource.CatalogID, ConnectorType: "test-table", Enabled: true}
	catalogs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
	views.EXPECT().Prepare(gomock.Any(), logicalViewUpdateDraft(resource, req), catalog).Return(&interfaces.PreparedLogicalView{LogicalType: "composite"}, nil)

	changed, _, err := rs.validateResourceUpdateScope(t.Context(), resource, req)
	assert.False(t, changed)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "logical_type cannot be changed")
}

func TestSourceMetadataRowCountHandlesMissingMetadata(t *testing.T) {
	for _, metadata := range []map[string]any{
		nil,
		{},
		{"properties": map[string]any{}},
	} {
		properties, _ := metadata["properties"].(map[string]any)
		assert.Nil(t, sourceMetadataRowCount(properties["estimated_row_count"]))
	}
}

func TestResourceServiceInternalGetByCatalogID(t *testing.T) {
	rs, mockRA, _, _, _, _, _ := newTestService(t)
	mockRA.EXPECT().GetByCatalogID(gomock.Any(), "cat1").
		Return([]*interfaces.Resource{{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1"}}, nil)

	resources, err := rs.InternalGetByCatalogID(context.Background(), "cat1")

	require.NoError(t, err)
	require.Len(t, resources, 1)
	assert.Equal(t, "r1", resources[0].ID)
}

func TestResourceServiceList(t *testing.T) {
	t.Run("preserves page prefixes and covers authorized resources with tied timestamps", func(t *testing.T) {
		allIDs := []string{"r4", "r3", "r2", "r1"}
		listPage := func(offset, limit int) []string {
			rs, mockRA, mockPS, _, mockUMS, _, _ := newTestService(t)
			params := interfaces.ResourcesQueryParams{
				PaginationQueryParams: interfaces.PaginationQueryParams{
					Sort: interfaces.ResourceSortUpdateTime, Direction: interfaces.DESC_DIRECTION,
					Offset: offset, Limit: limit,
				},
			}
			// The access layer supplies the full order including the ID tiebreaker.
			refs := []interfaces.ResourcePermissionRef{{ResourceID: "r4"}, {ResourceID: "hidden"},
				{ResourceID: "r3"}, {ResourceID: "r2"}, {ResourceID: "r1"}}
			mockRA.EXPECT().ListPermissionRefs(gomock.Any(), params).Return(refs, nil)
			mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(),
				[]string{"r4", "hidden", "r3", "r2", "r1"}, gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
				Return(map[string]interfaces.PermissionResourceOps{
					"r1": {ResourceID: "r1"}, "r3": {ResourceID: "r3"},
					"r2": {ResourceID: "r2"}, "r4": {ResourceID: "r4"},
				}, nil)
			end := offset + limit
			if end > len(allIDs) {
				end = len(allIDs)
			}
			pageIDs := allIDs[offset:end]
			mockRA.EXPECT().GetSummariesByIDs(gomock.Any(), pageIDs).
				DoAndReturn(func(_ context.Context, ids []string) (map[string]*interfaces.ResourceSummary, error) {
					result := make(map[string]*interfaces.ResourceSummary, len(ids))
					for i := len(ids) - 1; i >= 0; i-- {
						result[ids[i]] = &interfaces.ResourceSummary{EntityMetadata: interfaces.EntityMetadata{ID: ids[i]}, UpdateTime: 100}
					}
					return result, nil
				})
			mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
			result, total, err := rs.List(context.Background(), params)
			require.NoError(t, err)
			assert.Equal(t, int64(len(allIDs)), total)
			ids := make([]string, 0, len(result))
			for _, summary := range result {
				ids = append(ids, summary.ID)
			}
			return ids
		}
		full := listPage(0, 4)
		assert.Equal(t, allIDs, full)
		for _, limit := range []int{1, 2, 3} {
			assert.Equal(t, full[:limit], listPage(0, limit))
			var traversed []string
			for offset := 0; offset < len(allIDs); offset += limit {
				traversed = append(traversed, listPage(offset, limit)...)
			}
			assert.Equal(t, allIDs, traversed)
		}
	})

	t.Run("includes internal candidates for built-in admin", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		mockRA.EXPECT().ListPermissionRefs(gomock.Any(), interfaces.ResourcesQueryParams{IncludeBuiltin: true}).
			Return(nil, nil)
		ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
			interfaces.AccountInfo{ID: interfaces.ADMIN_ACCOUNT_ID})

		resources, total, err := rs.List(ctx, interfaces.ResourcesQueryParams{})

		require.NoError(t, err)
		assert.Empty(t, resources)
		assert.Zero(t, total)
	})
	t.Run("restores descending order from keyed summary lookup", func(t *testing.T) {
		rs, mockRA, mockPS, _, mockUMS, _, _ := newTestService(t)
		params := interfaces.ResourcesQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Sort: interfaces.ResourceSortName, Direction: interfaces.DESC_DIRECTION, Limit: 2},
		}
		refs := []interfaces.ResourcePermissionRef{{ResourceID: "r3"}, {ResourceID: "r2"}, {ResourceID: "r1"}}
		mockRA.EXPECT().ListPermissionRefs(gomock.Any(), params).Return(refs, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{
				"r3": {ResourceID: "r3"}, "r2": {ResourceID: "r2"}, "r1": {ResourceID: "r1"},
			}, nil)
		mockRA.EXPECT().GetSummariesByIDs(gomock.Any(), []string{"r3", "r2"}).
			Return(map[string]*interfaces.ResourceSummary{"r2": {EntityMetadata: interfaces.EntityMetadata{ID: "r2"}}, "r3": {EntityMetadata: interfaces.EntityMetadata{ID: "r3"}}}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		result, total, err := rs.List(context.Background(), params)
		require.NoError(t, err)
		assert.Equal(t, int64(3), total)
		require.Len(t, result, 2)
		assert.Equal(t, []string{"r3", "r2"}, []string{result[0].ID, result[1].ID})
	})
	t.Run("restores name order from keyed summary lookup", func(t *testing.T) {
		rs, mockRA, mockPS, _, mockUMS, _, _ := newTestService(t)
		params := interfaces.ResourcesQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Sort: interfaces.ResourceSortName, Direction: interfaces.ASC_DIRECTION, Offset: 1, Limit: 2},
			CatalogID:             "catalog-1",
		}
		refs := []interfaces.ResourcePermissionRef{
			{ResourceID: "r1", CatalogID: "catalog-1"},
			{ResourceID: "r2", CatalogID: "catalog-1"},
			{ResourceID: "r3", CatalogID: "catalog-1"},
			{ResourceID: "r4", CatalogID: "catalog-1"},
		}
		mockRA.EXPECT().ListPermissionRefs(gomock.Any(), params).Return(refs, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{
				"r1": {ResourceID: "r1"}, "r2": {ResourceID: "r2"}, "r3": {ResourceID: "r3"}, "r4": {ResourceID: "r4"},
			}, nil)
		mockRA.EXPECT().GetSummariesByIDs(gomock.Any(), []string{"r2", "r3"}).
			Return(map[string]*interfaces.ResourceSummary{"r3": {EntityMetadata: interfaces.EntityMetadata{ID: "r3"}}, "r2": {EntityMetadata: interfaces.EntityMetadata{ID: "r2"}}}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		result, total, err := rs.List(context.Background(), params)
		require.NoError(t, err)
		assert.Equal(t, int64(4), total)
		require.Len(t, result, 2)
		assert.Equal(t, []string{"r2", "r3"}, []string{result[0].ID, result[1].ID})
	})
	t.Run("list pagination", func(t *testing.T) {
		rs, mockRA, mockPS, _, mockUMS, _, _ := newTestService(t)
		refs := []interfaces.ResourcePermissionRef{{ResourceID: "r1"}, {ResourceID: "r2"}, {ResourceID: "r3"}, {ResourceID: "r4"}}
		mockRA.EXPECT().ListPermissionRefs(gomock.Any(), gomock.Any()).Return(refs, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{
				"r1": {ResourceID: "r1"}, "r2": {ResourceID: "r2"}, "r3": {ResourceID: "r3"}, "r4": {ResourceID: "r4"},
			}, nil)
		summaries := []*interfaces.ResourceSummary{{EntityMetadata: interfaces.EntityMetadata{ID: "r2"}}, {EntityMetadata: interfaces.EntityMetadata{ID: "r3"}}}
		mockRA.EXPECT().GetSummariesByIDs(gomock.Any(), gomock.Any()).Return(map[string]*interfaces.ResourceSummary{"r2": summaries[0], "r3": summaries[1]}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		result, total, err := rs.List(context.Background(), interfaces.ResourcesQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Offset: 1, Limit: 2},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if total != 4 {
			t.Errorf("expected total 4, got %d", total)
		}
		if len(result) != 2 {
			t.Errorf("expected 2 results, got %d", len(result))
		}
		if result[0].ID != "r2" {
			t.Errorf("expected first item 'r2', got '%s'", result[0].ID)
		}
	})
	t.Run("list return all", func(t *testing.T) {
		rs, mockRA, mockPS, _, mockUMS, _, _ := newTestService(t)
		refs := []interfaces.ResourcePermissionRef{{ResourceID: "r1"}, {ResourceID: "r2"}}
		summaries := []*interfaces.ResourceSummary{
			{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: interfaces.ResourceCategoryDataset, LocalIndexName: "index-1"},
			{EntityMetadata: interfaces.EntityMetadata{ID: "r2"}},
		}
		mockRA.EXPECT().ListPermissionRefs(gomock.Any(), gomock.Any()).Return(refs, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{
				"r1": {ResourceID: "r1"}, "r2": {ResourceID: "r2"},
			}, nil)
		mockRA.EXPECT().GetSummariesByIDs(gomock.Any(), gomock.Any()).Return(map[string]*interfaces.ResourceSummary{"r1": summaries[0], "r2": summaries[1]}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		result, total, err := rs.List(context.Background(), interfaces.ResourcesQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Limit: -1},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if total != 2 {
			t.Errorf("expected total 2, got %d", total)
		}
		if len(result) != 2 {
			t.Errorf("expected 2 results, got %d", len(result))
		}
	})
	t.Run("list offset beyond total", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, _ := newTestService(t)

		refs := []interfaces.ResourcePermissionRef{{ResourceID: "c1"}}
		mockRA.EXPECT().ListPermissionRefs(gomock.Any(), gomock.Any()).Return(refs, nil)
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{"c1": {ResourceID: "c1"}}, nil)

		result, total, err := rs.List(context.Background(), interfaces.ResourcesQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Offset: 10, Limit: 5},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if total != 1 {
			t.Errorf("expected total 1, got %d", total)
		}
		if len(result) != 0 {
			t.Errorf("expected 0 results, got %d", len(result))
		}
	})
	t.Run("list excludes internal resources for non-admin", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockRA := vmock.NewMockResourceAccess(ctrl)
		mockPS := vmock.NewMockPermissionService(ctrl)
		mockCS := vmock.NewMockCatalogService(ctrl)
		mockUMS := vmock.NewMockUserMgmtService(ctrl)
		rs := &resourceService{ra: mockRA, ps: mockPS, cs: mockCS, ums: mockUMS}

		mockRA.EXPECT().ListPermissionRefs(gomock.Any(), interfaces.ResourcesQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Limit: -1},
		}).Return([]interfaces.ResourcePermissionRef{{ResourceID: "r1"}}, nil)
		// Access 层已排除 internal Resource，仅普通资源送入 bkn-safe。
		mockPS.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			[]string{"r1"}, gomock.Any(), interfaces.VISIBILITY_MATCH_ALL).
			Return(map[string]interfaces.PermissionResourceOps{"r1": {ResourceID: "r1"}}, nil)
		mockRA.EXPECT().GetSummariesByIDs(gomock.Any(), []string{"r1"}).
			Return(map[string]*interfaces.ResourceSummary{"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}}}, nil)
		mockUMS.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		result, total, err := rs.List(context.Background(), interfaces.ResourcesQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Limit: -1},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if total != 1 {
			t.Errorf("expected total 1, got %d", total)
		}
		if len(result) != 1 || result[0].ID != "r1" {
			t.Errorf("expected only 'r1' visible, got %v", result)
		}
	})
}

func TestValidateIndexConfigAnalyzers(t *testing.T) {
	schema := []*interfaces.Property{
		{Name: "title", Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Fulltext}}},
		{Name: "summary", Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Fulltext, Config: map[string]any{"analyzer": "english"}}}},
	}
	res := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, SchemaDefinition: schema,
		IndexConfig: &interfaces.ResourceIndexConfig{DefaultFulltextAnalyzer: "standard"}}

	t.Run("accepts defaults and field overrides in the capability snapshot", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := vmock.NewMockLocalIndexManager(ctrl)
		lim.EXPECT().ValidateAnalyzer(gomock.Any(), "standard").Return(true, nil)
		lim.EXPECT().ValidateAnalyzer(gomock.Any(), "english").Return(true, nil)
		rs := &resourceService{lim: lim}

		err := rs.validateIndexConfigAnalyzers(context.Background(), res)
		require.NoError(t, err)
	})

	t.Run("rejects an unavailable analyzer with affected fields", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := vmock.NewMockLocalIndexManager(ctrl)
		lim.EXPECT().ValidateAnalyzer(gomock.Any(), "standard").Return(true, nil)
		lim.EXPECT().ValidateAnalyzer(gomock.Any(), "english").Return(false, nil)
		rs := &resourceService{lim: lim}

		err := rs.validateIndexConfigAnalyzers(context.Background(), res)
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter_Analyzer)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Contains(t, httpErr.ErrorDetails, "english")
		assert.Contains(t, httpErr.ErrorDetails, "summary")
	})

	t.Run("returns capability unavailable when the startup probe failed", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := vmock.NewMockLocalIndexManager(ctrl)
		lim.EXPECT().ValidateAnalyzer(gomock.Any(), "standard").Return(false, &interfaces.IndexCapabilitiesUnavailableError{Cause: errors.New("connection refused")})
		rs := &resourceService{lim: lim}

		err := rs.validateIndexConfigAnalyzers(context.Background(), res)
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_IndexCapability_InternalError_Unavailable)
		assert.Equal(t, http.StatusServiceUnavailable, httpErr.HTTPCode)
		assert.Contains(t, httpErr.ErrorDetails, "connection refused")
	})

	t.Run("returns an internal error for other analyzer validation failures", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := vmock.NewMockLocalIndexManager(ctrl)
		lim.EXPECT().ValidateAnalyzer(gomock.Any(), "standard").Return(false, errors.New("unexpected validation failure"))
		rs := &resourceService{lim: lim}

		err := rs.validateIndexConfigAnalyzers(context.Background(), res)
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InternalError)
		assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
		assert.Contains(t, httpErr.ErrorDetails, "unexpected validation failure")
	})

	t.Run("validates each configured fulltext feature without collection", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := vmock.NewMockLocalIndexManager(ctrl)
		lim.EXPECT().ValidateAnalyzer(gomock.Any(), "standard").Return(true, nil)
		lim.EXPECT().ValidateAnalyzer(gomock.Any(), "english").Return(true, nil)
		rs := &resourceService{lim: lim}
		multiFeatureSchema := []*interfaces.Property{{
			Name: "title",
			Features: []interfaces.PropertyFeature{
				{FeatureType: interfaces.PropertyFeatureType_Fulltext, Config: map[string]any{"analyzer": "standard"}},
				{FeatureType: interfaces.PropertyFeatureType_Fulltext, Config: map[string]any{"analyzer": "english"}},
			},
		}}

		require.NoError(t, rs.validateIndexConfigAnalyzers(context.Background(), &interfaces.Resource{SchemaDefinition: multiFeatureSchema}))
	})
}

func TestPrepareResourceIndexNativeFeatures(t *testing.T) {
	for _, schemaSubmitted := range []bool{false, true} {
		t.Run(fmt.Sprintf("submit schema %t", schemaSubmitted), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			lim := vmock.NewMockLocalIndexManager(ctrl)
			rs := &resourceService{lim: lim}
			res := &interfaces.Resource{
				Category: interfaces.ResourceCategoryIndex, SchemaDefinition: nativeIndexFeatureTestSchema(),
				IndexConfig: &interfaces.ResourceIndexConfig{DefaultFulltextAnalyzer: "unused"},
			}
			if schemaSubmitted {
				req := &interfaces.UpdateResourceRequest{SchemaDefinition: nativeIndexFeatureTestSchema()}
				require.NoError(t, validateResourceUpdateSchema(t.Context(), res, req))
				res.SchemaDefinition = applyMutableSchemaFields(res.SchemaDefinition, req.SchemaDefinition, res.Category)
			}
			want := nativeIndexFeatureTestSchema()[0].Features
			require.NoError(t, rs.prepareResourceIndex(t.Context(), res, schemaSubmitted))
			assert.Equal(t, want, res.SchemaDefinition[0].Features)
		})
	}

	t.Run("validates a business analyzer on a source index", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := vmock.NewMockLocalIndexManager(ctrl)
		lim.EXPECT().ValidateAnalyzer(gomock.Any(), "managed_default").Return(false, nil)
		rs := &resourceService{lim: lim}
		res := &interfaces.Resource{
			Category: interfaces.ResourceCategoryIndex, SchemaDefinition: nativeIndexFeatureTestSchema(),
			IndexConfig: &interfaces.ResourceIndexConfig{DefaultFulltextAnalyzer: "managed_default"},
		}
		req := &interfaces.UpdateResourceRequest{SchemaDefinition: nativeIndexFeatureTestSchema()}
		field := req.SchemaDefinition[0]
		field.Features = append(field.Features, interfaces.PropertyFeature{
			FeatureName: "business_search", FeatureType: interfaces.PropertyFeatureType_Fulltext, IsNative: true,
		})
		require.NoError(t, validateResourceUpdateSchema(t.Context(), res, req))
		assert.False(t, field.Features[len(field.Features)-1].IsNative)
		res.SchemaDefinition = applyMutableSchemaFields(res.SchemaDefinition, req.SchemaDefinition, res.Category)
		err := rs.prepareResourceIndex(t.Context(), res, true)
		assert.Contains(t, requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter_Analyzer).ErrorDetails, "managed_default")
	})
}

func TestResourceServiceUpdateNativeIndexDefaults(t *testing.T) {
	for _, schemaSubmitted := range []bool{false, true} {
		t.Run(fmt.Sprintf("submit schema %t", schemaSubmitted), func(t *testing.T) {
			rs, access, permissions, _, _, catalogs, builds := newTestService(t)
			expectResourceServiceTransaction(t, rs, true)
			res := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "source-index", Name: "source index"},
				Category:       interfaces.ResourceCategoryIndex, CatalogID: "catalog", UpdateTime: 1,
				SchemaDefinition: nativeIndexFeatureTestSchema(),
				IndexConfig:      &interfaces.ResourceIndexConfig{DefaultKeywordIgnoreAbove: new(256)},
			}
			storedFeatures := res.SchemaDefinition[0].Features
			storedFeatures[0], storedFeatures[1] = storedFeatures[1], storedFeatures[0]
			want := slices.Clone(storedFeatures)
			res.SchemaDefinition[0].Filterable = new(false)
			req := &interfaces.UpdateResourceRequest{EntityMetadata: res.EntityMetadata, ExpectedUpdateTime: res.UpdateTime,
				IndexConfig: &interfaces.ResourceIndexConfig{DefaultKeywordIgnoreAbove: new(512)}}
			if schemaSubmitted {
				req.SchemaDefinition = nativeIndexFeatureTestSchema()
				req.SchemaDefinition[0].Filterable = new(false)
			}

			permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			access.EXPECT().GetByID(gomock.Any(), nil, res.ID).Return(res, nil)
			builds.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
			catalogs.EXPECT().CheckExistByID(gomock.Any(), res.CatalogID).Return(true, nil)
			access.EXPECT().Update(gomock.Any(), gomock.Not(nil), res, req.ExpectedUpdateTime).Return(int64(1), nil)

			require.NoError(t, rs.Update(t.Context(), req))
			assert.Equal(t, 512, *res.IndexConfig.DefaultKeywordIgnoreAbove)
			assert.Equal(t, want, res.SchemaDefinition[0].Features)
		})
	}
}

func requireResourceHTTPError(t *testing.T, err error, wantCode string) *httperrors.HTTPError {
	t.Helper()
	require.Error(t, err)
	var httpErr *httperrors.HTTPError
	ok := errors.As(err, &httpErr)
	require.Truef(t, ok, "expected HTTPError, got %T", err)
	assert.Equal(t, wantCode, httpErr.ErrorCode)
	return httpErr
}

func TestResourceServiceValidateIndexConfigModelsRejectsReferencedVectorConfig(t *testing.T) {
	rs := &resourceService{}
	schema := []*interfaces.Property{
		{
			Name: "content",
			Type: interfaces.DataType_Text,
			Features: []interfaces.PropertyFeature{{
				FeatureType: interfaces.PropertyFeatureType_Vector,
				RefProperty: "embedding",
				Config:      map[string]any{"embedding_model": "content-model"},
			}},
		},
		{
			Name: "embedding",
			Type: interfaces.DataType_Vector,
			Features: []interfaces.PropertyFeature{{
				FeatureType: interfaces.PropertyFeatureType_Vector,
				Config:      map[string]any{"embedding_model": "embedding-model"},
			}},
		},
	}

	err := rs.validateIndexConfigModels(context.Background(), schema, nil, interfaces.ResourceCategoryTable, false)

	httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
	assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
	assert.Contains(t, httpErr.ErrorDetails, `vector feature on field "content" that references "embedding" must not define config`)
}

func TestResourceServiceValidateIndexConfigModelsDimension(t *testing.T) {
	for _, tc := range []struct {
		name           string
		config         map[string]any
		schemaSupplied bool
		wantError      bool
	}{
		{name: "new model supplies its dimension", config: map[string]any{"embedding_model": "new-model", "dimension": json.Number("768")}, schemaSupplied: true},
		{name: "omitted dimension is derived", config: map[string]any{"embedding_model": "new-model"}, schemaSupplied: true},
		{name: "old dimension cannot be sent with a new model", config: map[string]any{"embedding_model": "new-model", "dimension": 512}, schemaSupplied: true, wantError: true},
		{name: "stored dimension is recomputed after a default model change", config: map[string]any{"dimension": 512}},
		{name: "supplied dimension must match the inherited model", config: map[string]any{"embedding_model": "", "dimension": 512}, schemaSupplied: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			models := vmock.NewMockModelFactoryService(gomock.NewController(t))
			models.EXPECT().GetModelByID(gomock.Any(), "new-model").Return(&interfaces.SmallModel{EmbeddingDim: 768}, nil)
			rs := &resourceService{mfs: models}
			schema := []*interfaces.Property{{Name: "body", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{
				{FeatureName: "embedding", FeatureType: interfaces.PropertyFeatureType_Vector, Config: tc.config},
			}}}
			err := rs.validateIndexConfigModels(t.Context(), schema, &interfaces.ResourceIndexConfig{
				DefaultEmbeddingModel: "new-model",
			}, interfaces.ResourceCategoryDataset, tc.schemaSupplied)
			if tc.wantError {
				httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Contains(t, httpErr.ErrorDetails, "effective embedding model dimension (768)")
				assert.Equal(t, 512, schema[0].Features[0].Config["dimension"])
				return
			}
			require.NoError(t, err)
			assert.EqualValues(t, 768, schema[0].Features[0].Config["dimension"])
		})
	}
}

func TestResourceServiceValidateIndexConfigModelsNativeVector(t *testing.T) {
	for _, tt := range []struct {
		name      string
		dimension any
		features  []interfaces.PropertyFeature
		def       string
		model     string
		modelDim  int
		wantErr   string
	}{
		{
			name:      "does not bind an unconfigured field to the default",
			dimension: 768, def: "model-512",
		},
		{
			name:     "accepts an empty binding without a default or dimension",
			features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"embedding_model": ""}}},
		},
		{
			name:      "accepts same dimension and retains business model without a dimension copy",
			dimension: json.Number("768"), def: "other", model: "new", modelDim: 768,
			features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"embedding_model": "new"}}},
		},
		{
			name:      "rejects a different model dimension",
			dimension: float64(768), model: "new", modelDim: 512, wantErr: "dimension 512",
			features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"embedding_model": "new"}}},
		},
		{
			name:      "checks the inherited default for an existing binding",
			dimension: 768, def: "default", model: "default", modelDim: 512, wantErr: "dimension 512",
			features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"embedding_model": ""}}},
		},
		{
			name:      "requires known physical dimension for a bound model",
			dimension: "768", wantErr: "dimension is missing or invalid",
			features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"embedding_model": "new"}}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			models := vmock.NewMockModelFactoryService(gomock.NewController(t))
			if tt.model != "" {
				models.EXPECT().GetModelByID(gomock.Any(), tt.model).Return(&interfaces.SmallModel{EmbeddingDim: tt.modelDim}, nil)
			}
			rs := &resourceService{mfs: models}
			field := &interfaces.Property{
				Name: "profile.embedding", OriginalName: "profile.embedding", Type: interfaces.DataType_Vector, OriginalType: "knn_vector",
				Attributes: map[string]any{"dimension": tt.dimension}, Features: tt.features,
			}
			err := rs.validateIndexConfigModels(t.Context(), []*interfaces.Property{field},
				&interfaces.ResourceIndexConfig{DefaultEmbeddingModel: tt.def}, interfaces.ResourceCategoryIndex, true)
			if tt.wantErr != "" {
				httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
				assert.Contains(t, httpErr.ErrorDetails, "profile.embedding")
				assert.Contains(t, httpErr.ErrorDetails, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if len(field.Features) != 0 {
				assert.NotContains(t, field.Features[0].Config, "dimension")
			}
			assert.Equal(t, tt.dimension, field.Attributes["dimension"])
		})
	}

	t.Run("accepts reference to a physical vector with no feature", func(t *testing.T) {
		rs := &resourceService{}
		schema := []*interfaces.Property{
			{Name: "content", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{
				FeatureType: interfaces.PropertyFeatureType_Vector, RefProperty: "embedding",
			}}},
			{Name: "embedding", Type: interfaces.DataType_Vector, OriginalType: "knn_vector", Attributes: map[string]any{"dimension": 768}},
		}
		require.NoError(t, rs.validateIndexConfigModels(t.Context(), schema, nil, interfaces.ResourceCategoryIndex, true))
		require.ErrorContains(t, rs.validateIndexConfigModels(t.Context(), schema, nil, interfaces.ResourceCategoryTable, true), "own positive integer dimension")
	})
}

func TestResourceServiceUpdateNativeIndexVectorBinding(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy binding %t", legacy), func(t *testing.T) {
			stored := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "source-index", Name: "source index"},
				Category:       interfaces.ResourceCategoryIndex, CatalogID: "catalog", UpdateTime: 1,
				SchemaDefinition: []*interfaces.Property{{
					Name: "profile.embedding", OriginalName: "profile.embedding", Type: interfaces.DataType_Vector, OriginalType: "knn_vector",
					Attributes: map[string]any{"dimension": 768}, Filterable: new(false),
				}},
			}
			if legacy {
				stored.SchemaDefinition[0].Features = []interfaces.PropertyFeature{{
					FeatureName: "vector", FeatureType: interfaces.PropertyFeatureType_Vector, IsNative: true,
					Config: map[string]any{"embedding_model": "old", "dimension": 512},
				}}
			}
			want := []interfaces.PropertyFeature{{
				FeatureName: "vector", FeatureType: interfaces.PropertyFeatureType_Vector,
				Config: map[string]any{"embedding_model": "new"},
			}}
			for _, first := range []bool{true, false} {
				rs, access, permissions, _, _, catalogs, builds := newTestService(t)
				expectResourceServiceTransaction(t, rs, true)
				models := vmock.NewMockModelFactoryService(gomock.NewController(t))
				models.EXPECT().GetModelByID(gomock.Any(), "new").Return(&interfaces.SmallModel{EmbeddingDim: 768}, nil)
				rs.mfs = models
				requested := deepcopy.Copy(stored.SchemaDefinition).([]*interfaces.Property)
				if first {
					binding := want[0]
					binding.Config = maps.Clone(binding.Config)
					if legacy {
						binding.IsNative = true
						binding.Config["dimension"] = 512
					}
					requested[0].Features = []interfaces.PropertyFeature{binding}
					builds.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
				}
				req := &interfaces.UpdateResourceRequest{
					EntityMetadata: stored.EntityMetadata, ExpectedUpdateTime: stored.UpdateTime, SchemaDefinition: requested,
				}
				permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				access.EXPECT().GetByID(gomock.Any(), nil, stored.ID).Return(stored, nil)
				catalogs.EXPECT().CheckExistByID(gomock.Any(), stored.CatalogID).Return(true, nil)
				access.EXPECT().Update(gomock.Any(), gomock.Not(nil), stored, req.ExpectedUpdateTime).Return(int64(1), nil)

				require.NoError(t, rs.Update(t.Context(), req))
				assert.Equal(t, 768, stored.SchemaDefinition[0].Attributes["dimension"])
				assert.Equal(t, want, stored.SchemaDefinition[0].Features)
			}
		})
	}
}

func TestResourceServiceCreateChecksDimensionAfterAPIFieldRename(t *testing.T) {
	api := vmock.NewMockAPIResourceService(gomock.NewController(t))
	previous := GetAPIResourceService()
	SetAPIResourceService(api)
	t.Cleanup(func() { SetAPIResourceService(previous) })
	api.EXPECT().PrepareCreate(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, candidate *interfaces.Resource, req *interfaces.CreateResourceRequest) (*interfaces.Resource, error) {
			field := *req.SchemaDefinition[0]
			field.Name = "_score_source"
			candidate.SchemaDefinition = []*interfaces.Property{&field}
			candidate.APIEffectType = req.APIEffectType
			candidate.APIDefinition = req.APIDefinition
			return candidate, nil
		})
	models := vmock.NewMockModelFactoryService(gomock.NewController(t))
	models.EXPECT().GetModelByID(gomock.Any(), "model").Return(&interfaces.SmallModel{EmbeddingDim: 768}, nil)
	rs := &resourceService{mfs: models}
	req := &interfaces.CreateResourceRequest{
		Category:      interfaces.ResourceCategoryAPI,
		APIEffectType: interfaces.APIEffectRead,
		APIDefinition: &interfaces.APIDefinition{},
		SchemaDefinition: []*interfaces.Property{{Name: "_score", OriginalName: "_score", Type: interfaces.DataType_Vector,
			Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector,
				Config: map[string]any{"embedding_model": "model", "dimension": 512}}},
		}},
	}
	_, err := rs.prepareNewResource(t.Context(), req, nil)
	httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
	assert.Contains(t, httpErr.ErrorDetails, `field "_score_source"`)
	assert.Contains(t, httpErr.ErrorDetails, "effective embedding model dimension (768)")
}

func TestResourceServiceUpdateRecomputesVectorDimensionWithoutSchema(t *testing.T) {
	rs, resources, permissions, _, _, catalogs, buildTasks := newTestService(t)
	expectResourceServiceTransaction(t, rs, true)
	models := vmock.NewMockModelFactoryService(gomock.NewController(t))
	rs.mfs = models
	models.EXPECT().GetModelByID(gomock.Any(), "new-model").Return(&interfaces.SmallModel{EmbeddingDim: 768}, nil)
	current := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "vectors"},
		Category:       interfaces.ResourceCategoryTable,
		CatalogID:      "cat1",
		IndexConfig:    &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "old-model"},
		SchemaDefinition: []*interfaces.Property{{Name: "embedding", OriginalName: "embedding", Type: interfaces.DataType_Vector,
			Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector,
				Config: map[string]any{"dimension": 512}}},
		}},
	}
	permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	buildTasks.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
	catalogs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
	resources.EXPECT().GetByID(gomock.Any(), nil, current.ID).Return(current, nil)
	resources.EXPECT().Update(gomock.Any(), gomock.Not(nil), current, int64(0)).DoAndReturn(
		func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
			assert.Equal(t, 768, got.SchemaDefinition[0].Features[0].Config["dimension"])
			return 1, nil
		})
	require.NoError(t, rs.Update(t.Context(), &interfaces.UpdateResourceRequest{
		EntityMetadata: current.EntityMetadata,
		IndexConfig:    &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "new-model"},
	}))
}

func TestResourceServiceValidateIndexConfigModelsLogicalViewHiddenVectorReference(t *testing.T) {
	schema := []*interfaces.Property{{
		Name: "content_alias",
		Type: interfaces.DataType_Text,
		Features: []interfaces.PropertyFeature{{
			FeatureType: interfaces.PropertyFeatureType_Vector,
			RefProperty: "source_embedding",
		}},
	}}
	rs := &resourceService{}

	// The EE view preparation has already checked the reference against the full
	// source schema. The target may be omitted from the public view schema.
	require.NoError(t, rs.validateIndexConfigModels(context.Background(), schema, nil,
		interfaces.ResourceCategoryLogicalView, false))

	err := rs.validateIndexConfigModels(context.Background(), schema, nil,
		interfaces.ResourceCategoryTable, false)
	httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
	assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
	assert.Contains(t, httpErr.ErrorDetails, "references invalid vector field")

	schema[0].Features[0].Config = map[string]any{"embedding_model": "invalid"}
	err = rs.validateIndexConfigModels(context.Background(), schema, nil,
		interfaces.ResourceCategoryLogicalView, false)
	httpErr = requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
	assert.Contains(t, httpErr.ErrorDetails, "must not define config")
}

func TestValidateKeywordConfig(t *testing.T) {
	t.Run("accepts boundary values", func(t *testing.T) {
		minimum, maximum := 1, interfaces.MaxKeywordIgnoreAbove
		for _, value := range []*int{&minimum, &maximum} {
			err := validateKeywordConfig(context.Background(), []*interfaces.Property{{
				Name: "title", Type: interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{{
					FeatureType: interfaces.PropertyFeatureType_Keyword,
					Config:      map[string]any{"ignore_above": *value},
				}},
			}}, &interfaces.ResourceIndexConfig{DefaultKeywordIgnoreAbove: value})
			require.NoError(t, err)
		}
	})

	t.Run("rejects invalid resource and field values", func(t *testing.T) {
		zero := 0
		err := validateKeywordConfig(context.Background(), nil,
			&interfaces.ResourceIndexConfig{DefaultKeywordIgnoreAbove: &zero})
		assert.Error(t, err)

		for _, value := range []any{0, 1.5, 8192} {
			err = validateKeywordConfig(context.Background(), []*interfaces.Property{{
				Name: "title", Features: []interfaces.PropertyFeature{{
					FeatureType: interfaces.PropertyFeatureType_Keyword,
					Config:      map[string]any{"ignore_above": value},
				}},
			}}, nil)
			assert.Error(t, err)
		}
	})
}

func TestJSONNumbersEqual(t *testing.T) {
	stored := json.RawMessage(`{"source_resource_id":"source-1","filter_condition":{"operation":"eq","value":1}}`)
	prepared := map[string]any{
		"source_resource_id": "source-1",
		"filter_condition":   map[string]any{"operation": "eq", "value": json.Number("1.0")},
	}
	assert.True(t, common.JSONNumbersEqual(stored, prepared))
	prepared["source_resource_id"] = "source-2"
	assert.False(t, common.JSONNumbersEqual(stored, prepared))
	assert.False(t, common.JSONNumbersEqual(
		map[string]any{"filter_condition": map[string]any{"value": json.Number("9007199254740993")}},
		map[string]any{"filter_condition": map[string]any{"value": json.Number("9007199254740992")}},
	))
}

func TestResourceServiceCreateUserCategories(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryIndex, interfaces.ResourceCategoryFileset} {
		t.Run(category, func(t *testing.T) {
			rs, _, _, _, _, _, _ := newTestService(t)
			got, err := rs.Create(t.Context(), &interfaces.CreateResourceRequest{CatalogID: "cat1", Category: category})
			assert.Nil(t, got)
			failure := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_CategoryNotCreatable)
			assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
		})
	}
}

func TestResourceServicePrepareNewResource(t *testing.T) {
	rs := &resourceService{}
	metadata := interfaces.EntityMetadata{
		Name:        "orders",
		Tags:        []string{"sales"},
		Description: "Customer orders",
	}
	req := &interfaces.CreateResourceRequest{
		EntityMetadata: metadata,
		CatalogID:      "cat1",
		Category:       interfaces.ResourceCategoryTable,
	}
	resource, err := rs.prepareNewResource(t.Context(), req, nil)
	require.NoError(t, err)
	id, err := uuid.Parse(resource.ID)
	require.NoError(t, err)
	assert.Equal(t, byte(7), id[6]>>4)
	assert.Equal(t, metadata, req.EntityMetadata)
	metadata.ID = resource.ID
	assert.Equal(t, metadata, resource.EntityMetadata)
}

func TestResourceServiceInternalCreate(t *testing.T) {
	t.Run("physical registration owns its transaction without user modeling", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		ra := vmock.NewMockResourceAccess(ctrl)
		ps := vmock.NewMockPermissionService(ctrl)
		rs := &resourceService{ra: ra, ps: ps}
		expectResourceServiceTransaction(t, rs, true)
		source := map[string]any{"columns": []interfaces.TableColumnMeta{{Name: "source", Type: "varchar"}}}
		ra.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, r *interfaces.Resource) error {
			assert.Equal(t, "physical-id", r.ID)
			assert.Equal(t, interfaces.ResourceStatusActive, r.Status)
			assert.True(t, r.Builtin)
			assert.True(t, r.Enabled)
			assert.Equal(t, source, r.SourceMetadata)
			assert.Equal(t, "public.source", r.SourceIdentifier)
			require.Len(t, r.SchemaDefinition, 1)
			assert.Nil(t, r.SchemaDefinition[0].Filterable)
			assert.Empty(t, r.SchemaDefinition[0].Features)
			assert.Equal(t, "scanner", r.Creator.ID)
			assert.Equal(t, r.Creator, r.Updater)
			assert.Positive(t, r.CreateTime)
			assert.Equal(t, r.CreateTime, r.UpdateTime)
			return nil
		})
		ps.EXPECT().UpsertResourceParents(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, interfaces.AUTH_RESOURCE_TYPE_CATALOG, []interfaces.PermissionResourceParent{{ResourceID: "physical-id", ParentID: "cat1"}}).Return(nil)
		ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "scanner"})
		builtin := true
		got, err := rs.InternalCreate(ctx, &interfaces.CreateResourceRequest{EntityMetadata: interfaces.EntityMetadata{ID: "physical-id"}, CatalogID: "cat1", Builtin: &builtin, Category: interfaces.ResourceCategoryTable, SourceIdentifier: "public.source", SourceMetadata: source, SchemaDefinition: []*interfaces.Property{{Name: "source", Type: interfaces.DataType_String, OriginalType: "varchar"}}})
		require.NoError(t, err)
		assert.Equal(t, "physical-id", got.ID)
	})
	t.Run("dataset definition validation cannot be bypassed", func(t *testing.T) {
		for _, internal := range []bool{false, true} {
			t.Run(map[bool]string{false: "user", true: "internal"}[internal], func(t *testing.T) {
				rs, _, _, _, _, _, _ := newTestService(t)
				req := &interfaces.CreateResourceRequest{CatalogID: "cat1", Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{{Name: "body", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector}}}}}
				var got *interfaces.Resource
				var err error
				if internal {
					got, err = rs.InternalCreate(t.Context(), req)
				} else {
					got, err = rs.Create(t.Context(), req)
				}
				assert.Nil(t, got)
				failure := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
				assert.Contains(t, failure.ErrorDetails, "embedding model is required")
			})
		}
	})

	t.Run("owned parent publication precedes commit", func(t *testing.T) {
		for _, internal := range []bool{false, true} {
			t.Run(map[bool]string{false: "user", true: "internal"}[internal], func(t *testing.T) {
				const catalogID = "cat1"
				rs, ra, _, _, _, _, _ := newTestService(t)
				ctrl := gomock.NewController(t)
				ps := vmock.NewMockPermissionService(ctrl)
				ds := vmock.NewMockDatasetService(ctrl)
				rs.ps = ps
				rs.ds = ds
				db, sqlMock, err := sqlmock.New()
				require.NoError(t, err)
				rs.db = db
				t.Cleanup(func() {
					sqlMock.ExpectClose()
					require.NoError(t, db.Close())
					require.NoError(t, sqlMock.ExpectationsWereMet())
				})
				sqlMock.ExpectBegin()
				rowWritten := false
				ds.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, r *interfaces.Resource) error { r.LocalIndexName = "owned-index"; return nil })
				ra.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, resource *interfaces.Resource) error {
					rowWritten = true
					require.Len(t, resource.SchemaDefinition, 3)
					assert.Equal(t, "strict_date", resource.SchemaDefinition[0].Attributes["format"])
					assert.Equal(t, "strict_date_optional_time", resource.SchemaDefinition[1].Attributes["format"])
					assert.Equal(t, map[string]any{"label": "UTC", "format": "strict_date_optional_time"}, resource.SchemaDefinition[2].Attributes)
					return nil
				})
				ps.EXPECT().UpsertResourceParents(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, interfaces.AUTH_RESOURCE_TYPE_CATALOG, []interfaces.PermissionResourceParent{{ResourceID: "dataset-id", ParentID: catalogID}}).DoAndReturn(func(_ context.Context, _ string, _ string, _ []interfaces.PermissionResourceParent) error {
					assert.True(t, rowWritten)
					sqlMock.ExpectCommit()
					return nil
				})
				ra.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				ps.EXPECT().DeleteResourceParents(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				ds.EXPECT().Delete(gomock.Any(), gomock.Any()).Times(0)
				req := &interfaces.CreateResourceRequest{
					EntityMetadata: interfaces.EntityMetadata{ID: "dataset-id"}, CatalogID: catalogID, Category: interfaces.ResourceCategoryDataset,
					SchemaDefinition: []*interfaces.Property{
						{Name: "day", Type: interfaces.DataType_Date},
						{Name: "created_at", Type: interfaces.DataType_Datetime},
						{Name: "recorded_at", Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"label": "UTC"}},
					},
				}
				var got *interfaces.Resource
				if internal {
					got, err = rs.InternalCreate(t.Context(), req)
				} else {
					ra.EXPECT().GetByID(gomock.Any(), nil, "dataset-id").Return(nil, nil)
					got, err = rs.Create(t.Context(), req)
				}
				require.NoError(t, err)
				assert.Equal(t, "owned-index", got.LocalIndexName)
				assert.Equal(t, catalogID, got.CatalogID)
				assert.Equal(t, "strict_date_optional_time", got.SchemaDefinition[1].Attributes["format"])
				assert.NotContains(t, req.SchemaDefinition[2].Attributes, "format")
			})
		}
	})
	t.Run("owned transaction failures compensate only known created datasets", func(t *testing.T) {
		for _, internal := range []bool{false, true} {
			for _, phase := range []string{"physical", "begin", "create", "commit", "parent"} {
				t.Run(map[bool]string{false: "user ", true: "internal "}[internal]+phase, func(t *testing.T) {
					rs, ra, _, _, _, _, _ := newTestService(t)
					ctrl := gomock.NewController(t)
					ds := vmock.NewMockDatasetService(ctrl)
					ps := vmock.NewMockPermissionService(ctrl)
					rs.ds = ds
					rs.ps = ps
					db, sqlMock, err := sqlmock.New()
					require.NoError(t, err)
					rs.db = db
					t.Cleanup(func() {
						sqlMock.ExpectClose()
						require.NoError(t, db.Close())
						require.NoError(t, sqlMock.ExpectationsWereMet())
					})
					ra.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
					creationCtx, cancelCreation := context.WithCancel(t.Context())
					defer cancelCreation()
					failure := errors.New("creation failed at " + phase)
					ds.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, r *interfaces.Resource) error {
						if phase == "physical" {
							return failure
						}
						r.LocalIndexName = "owned-index"
						return nil
					})
					if phase != "physical" {
						ds.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, r *interfaces.Resource) error {
							assert.NoError(t, ctx.Err())
							deadline, ok := ctx.Deadline()
							require.True(t, ok)
							remaining := time.Until(deadline)
							assert.Positive(t, remaining)
							assert.LessOrEqual(t, remaining, resourceParentCleanupTimeout)
							assert.Equal(t, "owned-index", r.LocalIndexName)
							return nil
						})
						if phase == "begin" {
							sqlMock.ExpectBegin().WillReturnError(failure)
						} else {
							sqlMock.ExpectBegin()
							var createErr error
							if phase == "create" {
								createErr = failure
							}
							ra.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).Return(createErr)
							switch phase {
							case "create":
								sqlMock.ExpectRollback()
							case "commit":
								sqlMock.ExpectCommit().WillReturnError(failure)
								ps.EXPECT().UpsertResourceParents(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
								ps.EXPECT().DeleteResourceParents(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, []string{"dataset-id"}).DoAndReturn(func(ctx context.Context, _ string, _ []string) error {
									cancelCreation()
									assert.NoError(t, ctx.Err())
									require.NoError(t, sqlMock.ExpectationsWereMet())
									return errors.New("parent cleanup failed")
								})
							case "parent":
								sqlMock.ExpectRollback()
								ps.EXPECT().UpsertResourceParents(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(failure)
								ps.EXPECT().DeleteResourceParents(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, []string{"dataset-id"}).DoAndReturn(func(ctx context.Context, _ string, _ []string) error {
									cancelCreation()
									assert.NoError(t, ctx.Err())
									require.NoError(t, sqlMock.ExpectationsWereMet())
									return errors.New("parent cleanup failed")
								})
							}
						}
					}
					req := &interfaces.CreateResourceRequest{EntityMetadata: interfaces.EntityMetadata{ID: "dataset-id"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryDataset}
					var got *interfaces.Resource
					if internal {
						got, err = rs.InternalCreate(creationCtx, req)
					} else {
						ra.EXPECT().GetByID(gomock.Any(), nil, "dataset-id").Return(nil, nil)
						got, err = rs.Create(creationCtx, req)
					}
					assert.Nil(t, got)
					require.Error(t, err)
					if phase == "physical" || phase == "parent" {
						assert.ErrorIs(t, err, failure)
					} else {
						httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InternalError_CreateFailed)
						assert.NotContains(t, httpErr.ErrorDetails, "creation failed")
					}
				})
			}
		}
	})
	t.Run("row failure deletes the successful dataset target snapshot", func(t *testing.T) {
		rs, ra, _, _, _, _, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, false)
		ds := vmock.NewMockDatasetService(gomock.NewController(t))
		rs.ds = ds
		ds.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, r *interfaces.Resource) error { r.LocalIndexName = "created-index"; return nil })
		ra.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, r *interfaces.Resource) error {
			r.LocalIndexName = "later-mutation"
			return errors.New("insert failed")
		})
		ds.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, r *interfaces.Resource) error {
			assert.Equal(t, "created-index", r.LocalIndexName)
			return nil
		})
		got, err := rs.InternalCreate(t.Context(), &interfaces.CreateResourceRequest{CatalogID: "cat1", EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: interfaces.ResourceCategoryDataset})
		assert.Nil(t, got)
		failure := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InternalError_CreateFailed)
		assert.Equal(t, http.StatusInternalServerError, failure.HTTPCode)
	})

}

func TestResourceServiceCreateLogicalViewPreparation(t *testing.T) {
	for _, internal := range []bool{false, true} {
		for _, missingSchema := range []bool{false, true} {
			t.Run(map[bool]string{false: "user", true: "internal"}[internal]+map[bool]string{false: " invalid schema", true: " missing schema"}[missingSchema], func(t *testing.T) {
				view := vmock.NewMockLogicalViewService(gomock.NewController(t))
				previous := GetLogicalViewService()
				SetLogicalViewService(view)
				t.Cleanup(func() { SetLogicalViewService(previous) })
				prepareError := httperrors.NewHTTPError(t.Context(), http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
					WithErrorDetails("schema_definition is required")
				catalog := &interfaces.Catalog{ID: "cat1", ConnectorType: "test-table", Enabled: true}
				view.EXPECT().Prepare(gomock.Any(), gomock.Any(), catalog).DoAndReturn(func(_ context.Context, req *interfaces.CreateResourceRequest, gotCatalog *interfaces.Catalog) (*interfaces.PreparedLogicalView, error) {
					assert.Nil(t, req.SourceMetadata)
					assert.Same(t, catalog, gotCatalog)
					if missingSchema {
						return nil, prepareError
					}
					return &interfaces.PreparedLogicalView{
						LogicalType: "derived",
						Definition:  json.RawMessage(`{"source_resource_id":"source-id"}`),
						SchemaDefinition: []*interfaces.Property{{Name: "body", Features: []interfaces.PropertyFeature{
							{FeatureName: "first", FeatureType: interfaces.PropertyFeatureType_Keyword},
							{FeatureName: "second", FeatureType: interfaces.PropertyFeatureType_Keyword},
						}}},
					}, nil
				})
				rs, _, _, _, _, catalogs, _ := newTestService(t)
				req := &interfaces.CreateResourceRequest{CatalogID: "cat1", EntityMetadata: interfaces.EntityMetadata{ID: ""}, Category: interfaces.ResourceCategoryLogicalView, SourceMetadata: map[string]any{"injected": true}}
				var got *interfaces.Resource
				var err error
				if internal {
					catalogs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
					got, err = rs.InternalCreate(t.Context(), req)
				} else {
					catalogs.EXPECT().GetAuthorizedCatalog(gomock.Any(), catalog.ID, []string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, false).Return(catalog, nil)
					got, err = rs.Create(t.Context(), req)
				}
				assert.Nil(t, got)
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				if missingSchema {
					assert.ErrorIs(t, err, prepareError)
				}
				assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
			})
		}
	}
}

func TestResourceServiceCreateRejectsDatasetDateFormat(t *testing.T) {
	for _, tc := range []struct {
		name, fieldType string
		attributes      map[string]any
	}{
		{"custom format", interfaces.DataType_Timestamp, map[string]any{"format": "epoch_second"}},
		{"removed datetime format", interfaces.DataType_Datetime, map[string]any{"format": "strict_date_time"}},
		{"removed numeric format", interfaces.DataType_Date, map[string]any{"format": "epoch_millis"}},
		{"empty format", interfaces.DataType_Date, map[string]any{"format": ""}},
		{"null format", interfaces.DataType_Timestamp, map[string]any{"format": nil}},
		{"non-string format", interfaces.DataType_Datetime, map[string]any{"format": false}},
		{"nanosecond format with implicit millisecond precision", interfaces.DataType_Datetime, map[string]any{"format": "strict_date_optional_time_nanos"}},
		{"millisecond format with explicit microsecond precision", interfaces.DataType_Timestamp,
			map[string]any{"datetime_precision": json.Number("6"), "format": "strict_date_optional_time"}},
		{"negative precision", interfaces.DataType_Datetime, map[string]any{"datetime_precision": json.Number("-1")}},
		{"precision above nine", interfaces.DataType_Timestamp, map[string]any{"datetime_precision": json.Number("10")}},
		{"fractional precision", interfaces.DataType_Datetime, map[string]any{"datetime_precision": json.Number("4.5")}},
		{"string precision", interfaces.DataType_Timestamp, map[string]any{"datetime_precision": "6"}},
		{"null precision", interfaces.DataType_Datetime, map[string]any{"datetime_precision": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs, _, _, _, _, _, _ := newTestService(t)
			requested := &interfaces.CreateResourceRequest{
				CatalogID: "catalog",
				Category:  interfaces.ResourceCategoryDataset,
				SchemaDefinition: []*interfaces.Property{{
					Name: "recorded_at", DisplayName: "Recorded at", Type: tc.fieldType,
					Attributes: tc.attributes,
				}},
			}

			_, err := rs.Create(t.Context(), requested)
			httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Equal(t, "recorded_at", httpErr.Metadata["FieldName"])
		})
	}
}

func TestResourceServiceCreateAcceptsDatasetDefaultDateFormats(t *testing.T) {
	rs, ra, _, ds, _, _, _ := newTestService(t)
	expectResourceServiceTransaction(t, rs, true)
	ds.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
	ra.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).Return(nil)
	requested := &interfaces.CreateResourceRequest{
		CatalogID: "catalog",
		Category:  interfaces.ResourceCategoryDataset,
		SchemaDefinition: []*interfaces.Property{
			{Name: "day", Type: interfaces.DataType_Date},
			{Name: "created_at", Type: interfaces.DataType_Datetime, Attributes: map[string]any{"format": "strict_date_optional_time"}},
			{Name: "updated_at", Type: interfaces.DataType_Timestamp},
			{Name: "microseconds", Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"datetime_precision": json.Number("6")}},
			{Name: "nanoseconds", Type: interfaces.DataType_Datetime, Attributes: map[string]any{
				"datetime_precision": json.Number("9"), "format": "strict_date_optional_time_nanos",
			}},
		},
	}
	resource, err := rs.Create(t.Context(), requested)
	require.NoError(t, err)
	require.Len(t, resource.SchemaDefinition, 5)
	assert.Equal(t, "strict_date", resource.SchemaDefinition[0].Attributes["format"])
	assert.Equal(t, "strict_date_optional_time", resource.SchemaDefinition[1].Attributes["format"])
	assert.Equal(t, "strict_date_optional_time", resource.SchemaDefinition[2].Attributes["format"])
	assert.Equal(t, "strict_date_optional_time_nanos", resource.SchemaDefinition[3].Attributes["format"])
	assert.Equal(t, "strict_date_optional_time_nanos", resource.SchemaDefinition[4].Attributes["format"])
}

func TestResourceServiceCreate(t *testing.T) {
	t.Run("server managed status", func(t *testing.T) {
		t.Run("omitted status starts active", func(t *testing.T) {
			rs, ra, _, ds, _, _, _ := newTestService(t)
			expectResourceServiceTransaction(t, rs, true)
			req := &interfaces.CreateResourceRequest{CatalogID: "cat1", Category: interfaces.ResourceCategoryDataset}
			ds.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
			ra.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, resource *interfaces.Resource) error {
				assert.Equal(t, interfaces.ResourceStatusActive, resource.Status)
				assert.True(t, resource.Enabled)
				return nil
			})
			got, err := rs.Create(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, interfaces.ResourceStatusActive, got.Status)
		})

	})
	t.Run("API delegates preparation before the generic transaction", func(t *testing.T) {
		for _, outcome := range []string{"success", "explicit source identifier", "explicit resource ID", "extension failure", "unavailable"} {
			t.Run(outcome, func(t *testing.T) {
				success := outcome != "extension failure" && outcome != "unavailable"
				rs, ra, ps, _, _, _, _ := newTestService(t)
				cs := vmock.NewMockCatalogService(gomock.NewController(t))
				rs.cs = cs
				previous := GetAPIResourceService()
				SetAPIResourceService(nil)
				t.Cleanup(func() { SetAPIResourceService(previous) })
				req := apiResourceLifecycleRequest()
				if outcome != "explicit resource ID" {
					req.ID = ""
				} else {
					ra.EXPECT().GetByID(gomock.Any(), nil, req.ID).Return(nil, nil)
				}
				if outcome == "explicit source identifier" || outcome == "explicit resource ID" {
					req.SourceIdentifier = "client-source"
				}
				req.Schema = "client-schema"
				req.SourceMetadata = map[string]any{"client": true}
				req.IndexConfig = &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"id"}}
				req.LogicalType = "foreign-type"
				req.LogicalViewDefinition = map[string]any{"foreign": true}
				req.APIDefinition.Variables = map[string]interfaces.CatalogVariable{"credential": {Value: "fixture-private-value", Sensitive: true}}
				cs.EXPECT().CheckCatalogPermission(gomock.Any(), req.CatalogID, []string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, true).Return(true, apiResourceLifecycleCatalog(), nil)
				ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				var prepared *interfaces.Resource
				var extensionErr error
				if outcome != "unavailable" {
					extension := vmock.NewMockAPIResourceService(gomock.NewController(t))
					SetAPIResourceService(extension)
					if outcome == "extension failure" {
						extensionErr = httperrors.NewHTTPError(t.Context(), http.StatusBadGateway, verrors.VegaBackend_Query_ExecuteFailed)
					}
					extension.EXPECT().PrepareCreate(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, candidate *interfaces.Resource, received *interfaces.CreateResourceRequest) (*interfaces.Resource, error) {
						assert.Empty(t, candidate.Schema)
						assert.Nil(t, candidate.SourceMetadata)
						assert.Nil(t, candidate.IndexConfig)
						assert.NotEmpty(t, candidate.ID)
						if req.ID != "" {
							assert.Equal(t, req.ID, candidate.ID)
						}
						assert.Positive(t, candidate.CreateTime)
						assert.Equal(t, candidate.CreateTime, candidate.UpdateTime)
						assert.Equal(t, req.CatalogID, candidate.CatalogID)
						assert.Nil(t, candidate.APIDefinition, "API definition preparation belongs to the extension")
						assert.Equal(t, candidate.ID, candidate.SourceIdentifier)
						if extensionErr != nil {
							return nil, extensionErr
						}
						prepared = deepcopy.Copy(candidate).(*interfaces.Resource)
						prepared.APIEffectType = interfaces.APIEffectRead
						definition := *received.APIDefinition
						definition.Variables = map[string]interfaces.CatalogVariable{"credential": {Value: "ENC:fixture-protected", Sensitive: true}}
						prepared.APIDefinition = &definition
						prepared.Status = interfaces.ResourceStatusActive
						return prepared, nil
					})
				}
				if success {
					expectResourceServiceTransaction(t, rs, true)
					ra.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, stored *interfaces.Resource) error {
						assert.Same(t, prepared, stored)
						assert.Equal(t, stored.ID, stored.SourceIdentifier)
						assert.Equal(t, req.IndexConfig, stored.IndexConfig)
						assert.Equal(t, interfaces.APIEffectRead, stored.LogicType)
						assert.Contains(t, stored.LogicDefinitionStr, "ENC:fixture-protected")
						assert.NotContains(t, stored.LogicDefinitionStr, "fixture-private-value")
						return nil
					})
				} else {
					ra.EXPECT().Create(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				}
				got, err := rs.Create(t.Context(), req)
				assert.Equal(t, "client-schema", req.Schema)
				assert.NotNil(t, req.IndexConfig)
				assert.Equal(t, "foreign-type", req.LogicalType)
				if success {
					require.NoError(t, err)
					assert.Equal(t, got.ID, got.SourceIdentifier)
					assert.Nil(t, got.APIDefinition.Variables["credential"].Value)
					assert.Empty(t, got.LogicDefinitionStr)
					assert.Equal(t, "ENC:fixture-protected", prepared.APIDefinition.Variables["credential"].Value)
					assert.Equal(t, "fixture-private-value", req.APIDefinition.Variables["credential"].Value)
				} else {
					assert.Nil(t, got)
					if extensionErr != nil {
						assert.Same(t, extensionErr, err)
					} else {
						failure := requireResourceHTTPError(t, err, httperrors.PublicError_NotImplemented)
						assert.Equal(t, http.StatusNotImplemented, failure.HTTPCode)
					}
				}
			})
		}
	})
	t.Run("persists and reads explicit filterability and type defaults", func(t *testing.T) {
		rs, ra, _, _, _, _, _ := newTestService(t)
		dataset := vmock.NewMockDatasetService(gomock.NewController(t))
		rs.ds = dataset
		dataset.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
		expectResourceServiceTransaction(t, rs, true)
		allowed, disabled := true, false
		var stored []byte
		ra.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).DoAndReturn(
			func(_ context.Context, _ *sql.Tx, got *interfaces.Resource) error {
				var err error
				stored, err = json.Marshal(got)
				return err
			})
		created, err := rs.Create(t.Context(), &interfaces.CreateResourceRequest{
			CatalogID: "cat1", Category: interfaces.ResourceCategoryDataset, EntityMetadata: interfaces.EntityMetadata{Name: "table"},
			SchemaDefinition: []*interfaces.Property{
				{Name: "default", Type: interfaces.DataType_Integer},
				{Name: "disabled", Type: interfaces.DataType_Integer, Filterable: &disabled},
				{Name: "explicit", Type: interfaces.DataType_Integer, OriginalType: "int", Filterable: &allowed},
				{Name: "payload", Type: interfaces.DataType_Json},
			},
		})
		require.NoError(t, err)
		var persisted interfaces.Resource
		require.NoError(t, json.Unmarshal(stored, &persisted))
		ra.EXPECT().GetByID(gomock.Any(), nil, created.ID).Return(&persisted, nil)
		read, err := rs.InternalGetByID(t.Context(), nil, created.ID)
		require.NoError(t, err)
		for i, expected := range []bool{true, false, true, false} {
			require.NotNil(t, read.SchemaDefinition[i].Filterable)
			assert.Equal(t, expected, *read.SchemaDefinition[i].Filterable)
		}
		assert.Contains(t, string(stored), `"filterable":false`)
	})

	// Prepare owns definition validation; this test checks propagation and prevents persistence.
	t.Run("propagates prepare temporal validation error before persistence", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		viewService := vmock.NewMockLogicalViewService(ctrl)
		previous := GetLogicalViewService()
		SetLogicalViewService(viewService)
		t.Cleanup(func() { SetLogicalViewService(previous) })
		req := &interfaces.CreateResourceRequest{CatalogID: "cat1", EntityMetadata: interfaces.EntityMetadata{Name: "view"}, Category: interfaces.ResourceCategoryLogicalView,
			LogicalType: "derived", LogicalViewDefinition: map[string]any{
				"source_resource_id": "source", "filter_condition": map[string]any{
					"field": "created", "operation": ">=", "value": "2026-10-19",
				},
			}}
		invalid := httperrors.NewHTTPError(context.Background(), http.StatusBadRequest,
			verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails("field created: invalid datetime value 2026-10-19")
		rs, _, _, _, _, catalogs, _ := newTestService(t)
		catalog := &interfaces.Catalog{ID: req.CatalogID, ConnectorType: "test-table", Enabled: true}
		catalogs.EXPECT().GetAuthorizedCatalog(gomock.Any(), catalog.ID, []string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, false).Return(catalog, nil)
		viewService.EXPECT().Prepare(gomock.Any(), req, catalog).Return(nil, invalid)
		created, err := rs.Create(context.Background(), req)
		assert.Same(t, invalid, err)
		assert.Nil(t, created)
	})

	t.Run("create dataset category", func(t *testing.T) {
		rs, mockRA, _, mockDS, _, _, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockRA.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).DoAndReturn(
			func(_ context.Context, _ *sql.Tx, got *interfaces.Resource) error {
				assert.Empty(t, got.LogicType)
				assert.Empty(t, got.LogicDefinitionStr)
				return nil
			})
		mockDS.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, got *interfaces.Resource) error {
				require.Len(t, got.SchemaDefinition, 2)
				require.Len(t, got.SchemaDefinition[0].Features, 1)
				assert.Equal(t, interfaces.PropertyFeatureType_Keyword, got.SchemaDefinition[0].Features[0].FeatureType)
				require.Len(t, got.SchemaDefinition[1].Features, 2)
				return nil
			})

		resource, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{CatalogID: "cat1",
			EntityMetadata: interfaces.EntityMetadata{Name: "test-dataset"},
			Category:       interfaces.ResourceCategoryDataset,
			SchemaDefinition: []*interfaces.Property{
				{Name: "code", Type: interfaces.DataType_String},
				{Name: "body", Type: interfaces.DataType_Text},
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		require.NotNil(t, resource)
	})
	t.Run("cleans attempted parent when the resource transaction cannot commit", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockRA := vmock.NewMockResourceAccess(ctrl)
		mockPS := vmock.NewMockPermissionService(ctrl)
		mockCS := vmock.NewMockCatalogService(ctrl)
		db, sqlMock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, db.Close())
			require.NoError(t, sqlMock.ExpectationsWereMet())
		})
		rs := &resourceService{db: db, ra: mockRA, ps: mockPS, cs: mockCS}
		dataset := vmock.NewMockDatasetService(gomock.NewController(t))
		rs.ds = dataset
		dataset.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
		dataset.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil)

		sqlMock.ExpectBegin()
		sqlMock.ExpectCommit().WillReturnError(errors.New("commit failed"))
		sqlMock.ExpectClose()
		mockCS.EXPECT().CheckCatalogPermission(gomock.Any(), "cat1",
			[]string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, true).
			Return(true, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat1"}}, nil)
		mockPS.EXPECT().UpsertResourceParents(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockPS.EXPECT().DeleteResourceParents(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockRA.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).Return(nil)
		_, err = rs.Create(context.Background(), &interfaces.CreateResourceRequest{
			CatalogID:      "cat1",
			EntityMetadata: interfaces.EntityMetadata{Name: "resource"},
			Category:       interfaces.ResourceCategoryDataset,
		})

		require.Error(t, err)
	})
	t.Run("rolls back resource when parent publication fails", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, _ := newTestService(t)
		dataset := vmock.NewMockDatasetService(gomock.NewController(t))
		rs.ds = dataset
		dataset.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
		dataset.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil)
		parentPS := &parentAwarePermissionService{
			MockPermissionService: mockPS,
			onUpsertParents: func(resourceType, parentType string,
				items []interfaces.PermissionResourceParent) error {
				assert.Equal(t, interfaces.AUTH_RESOURCE_TYPE_RESOURCE, resourceType)
				assert.Equal(t, interfaces.AUTH_RESOURCE_TYPE_CATALOG, parentType)
				require.Len(t, items, 1)
				assert.NotEmpty(t, items[0].ResourceID)
				assert.Equal(t, "cat1", items[0].ParentID)
				return errors.New("parent unavailable")
			},
		}
		rs.ps = parentPS
		expectResourceServiceTransaction(t, rs, false)
		mockRA.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).Return(nil)
		mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		_, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{
			CatalogID: "cat1", EntityMetadata: interfaces.EntityMetadata{Name: "resource"}, Category: interfaces.ResourceCategoryDataset,
		})

		require.ErrorContains(t, err, "parent unavailable")
	})
	t.Run("create success", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		dataset := vmock.NewMockDatasetService(gomock.NewController(t))
		rs.ds = dataset
		dataset.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
		expectResourceServiceTransaction(t, rs, true)
		mockRA.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, resource *interfaces.Resource) error {
				assert.False(t, resource.Builtin)
				assert.Empty(t, resource.LogicType)
				assert.Empty(t, resource.LogicDefinitionStr)
				return nil
			})

		resource, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{CatalogID: "cat1",
			EntityMetadata: interfaces.EntityMetadata{Name: "test-resource"},
			Category:       interfaces.ResourceCategoryDataset,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		require.NotNil(t, resource)
		assert.False(t, resource.Builtin)
	})
	t.Run("rejects internal resource in a normal catalog", func(t *testing.T) {
		rs, _, _, _, _, _, _ := newTestService(t)
		internal := true

		_, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{
			CatalogID:      "cat-normal",
			EntityMetadata: interfaces.EntityMetadata{Name: "invalid-internal-resource"},
			Category:       interfaces.ResourceCategoryTable,
			Builtin:        &internal,
		})

		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Contains(t, httpErr.ErrorDetails, "must match its catalog")
	})
	t.Run("rejects normal resource in an internal catalog", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := vmock.NewMockCatalogService(ctrl)
		rs := &resourceService{cs: mockCS}
		mockCS.EXPECT().CheckCatalogPermission(gomock.Any(), "cat-internal",
			[]string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, true).
			Return(true, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat-internal"}, Builtin: true}, nil)
		ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
			interfaces.AccountInfo{ID: interfaces.ADMIN_ACCOUNT_ID})

		_, err := rs.Create(ctx, &interfaces.CreateResourceRequest{
			CatalogID:      "cat-internal",
			EntityMetadata: interfaces.EntityMetadata{Name: "invalid-normal-resource"},
			Category:       interfaces.ResourceCategoryTable,
		})

		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Contains(t, httpErr.ErrorDetails, "must match its catalog")
	})
	t.Run("returns internal catalog visibility error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := vmock.NewMockCatalogService(ctrl)
		rs := &resourceService{cs: mockCS}
		visibilityErr := httperrors.NewHTTPError(context.Background(), http.StatusForbidden,
			httperrors.PublicError_Forbidden).WithErrorDetails("internal catalogs are restricted to the built-in administrator")
		mockCS.EXPECT().CheckCatalogPermission(gomock.Any(), "cat-internal",
			[]string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, true).
			Return(false, nil, visibilityErr)
		internal := true

		_, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{
			CatalogID:      "cat-internal",
			EntityMetadata: interfaces.EntityMetadata{Name: "internal-resource"},
			Category:       interfaces.ResourceCategoryTable,
			Builtin:        &internal,
		})

		httpErr := requireResourceHTTPError(t, err, httperrors.PublicError_Forbidden)
		assert.Equal(t, http.StatusForbidden, httpErr.HTTPCode)
	})
	t.Run("rejects missing catalog resource manage permission", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := vmock.NewMockCatalogService(ctrl)
		rs := &resourceService{cs: mockCS}
		mockCS.EXPECT().CheckCatalogPermission(gomock.Any(), "cat1",
			[]string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, true).
			Return(false, nil, nil)

		_, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "probe-existing-resource",
				Name: "resource",
			},
			CatalogID: "cat1",
			Category:  interfaces.ResourceCategoryTable,
		})

		httpErr := requireResourceHTTPError(t, err, httperrors.PublicError_Forbidden)
		assert.Equal(t, http.StatusForbidden, httpErr.HTTPCode)
	})
	t.Run("rejects duplicate explicit id after catalog permission", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		mockRA.EXPECT().GetByID(gomock.Any(), nil, "duplicate-id").Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "duplicate-id"}}, nil)

		_, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{ID: "duplicate-id", Name: "resource"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
		})

		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_IDExists)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	})
	t.Run("registers parent as part of normal resource creation", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		dataset := vmock.NewMockDatasetService(gomock.NewController(t))
		rs.ds = dataset
		dataset.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
		expectResourceServiceTransaction(t, rs, true)
		mockRA.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, resource *interfaces.Resource) error {
				assert.False(t, resource.Builtin)
				return nil
			})

		resource, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{
			CatalogID: "cat-1", EntityMetadata: interfaces.EntityMetadata{Name: "test-resource"}, Category: interfaces.ResourceCategoryDataset,
		})
		require.NoError(t, err)
		assert.NotNil(t, resource)
	})
	t.Run("create dataset adds required default features to text fields", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		dataset := vmock.NewMockDatasetService(gomock.NewController(t))
		rs.ds = dataset
		dataset.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
		expectResourceServiceTransaction(t, rs, true)
		mockRA.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).Return(nil)

		resource, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{CatalogID: "cat1",
			EntityMetadata: interfaces.EntityMetadata{Name: "test-resource"},
			Category:       interfaces.ResourceCategoryDataset,
			SchemaDefinition: []*interfaces.Property{{
				Name: "body",
				Type: interfaces.DataType_Text,
			}},
		})

		require.NoError(t, err)
		require.Len(t, resource.SchemaDefinition[0].Features, 2)
		keyword := resource.SchemaDefinition[0].Features[0]
		assert.Equal(t, interfaces.PropertyFeatureType_Keyword, keyword.FeatureType)
		assert.Equal(t, interfaces.LocalIndexKeywordSubfieldName, keyword.FeatureName)
		assert.Equal(t, interfaces.DefaultTextKeywordIgnoreAbove, keyword.Config["ignore_above"])
		assert.Equal(t, interfaces.PropertyFeatureType_Fulltext, resource.SchemaDefinition[0].Features[1].FeatureType)
	})
	t.Run("create with explicit id", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		dataset := vmock.NewMockDatasetService(gomock.NewController(t))
		rs.ds = dataset
		dataset.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
		expectResourceServiceTransaction(t, rs, true)
		mockRA.EXPECT().GetByID(gomock.Any(), nil, "custom-id").Return(nil, nil)
		mockRA.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).Return(nil)

		resource, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{CatalogID: "cat1",
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "custom-id",
				Name: "test-resource",
			},
			Category: interfaces.ResourceCategoryDataset,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resource == nil || resource.ID != "custom-id" {
			t.Errorf("expected 'custom-id', got '%s'", resource.ID)
		}
	})
	t.Run("create dberror", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		dataset := vmock.NewMockDatasetService(gomock.NewController(t))
		rs.ds = dataset
		dataset.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
		dataset.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil)
		expectResourceServiceTransaction(t, rs, false)
		mockRA.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).Return(fmt.Errorf("db error"))

		_, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{CatalogID: "cat1",
			EntityMetadata: interfaces.EntityMetadata{Name: "test-resource"}, Category: interfaces.ResourceCategoryDataset,
		})
		if err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("deletes dataset index when resource persistence fails", func(t *testing.T) {
		rs, mockRA, _, mockDS, _, _, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, false)
		mockDS.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
		mockRA.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).Return(errors.New("insert failed"))
		mockDS.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil)

		_, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{CatalogID: "cat1",
			EntityMetadata: interfaces.EntityMetadata{Name: "test-dataset"},
			Category:       interfaces.ResourceCategoryDataset,
		})

		require.Error(t, err)
	})
	t.Run("create rejects missing feature embedding model ID", func(t *testing.T) {
		rs, _, _, _, _, _, _ := newTestService(t)
		ctrl := gomock.NewController(t)
		mockMFS := vmock.NewMockModelFactoryService(ctrl)
		rs.mfs = mockMFS
		mockMFS.EXPECT().GetModelByID(gomock.Any(), "missing-model-id").Return(nil, fmt.Errorf("model not found"))

		_, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{
			CatalogID:        "cat1",
			EntityMetadata:   interfaces.EntityMetadata{Name: "table"},
			Category:         interfaces.ResourceCategoryDataset,
			SourceIdentifier: "public.orders",
			SchemaDefinition: []*interfaces.Property{
				{
					Name: "title", Type: interfaces.DataType_String,
					Features: []interfaces.PropertyFeature{
						{
							FeatureType: interfaces.PropertyFeatureType_Vector,
							Config:      map[string]any{"embedding_model": "missing-model-id"},
						},
					},
				},
			},
		})

		var httpErr *httperrors.HTTPError
		ok := errors.As(err, &httpErr)
		if !ok {
			t.Fatalf("expected HTTPError, got %T", err)
		}
		if httpErr.HTTPCode != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", httpErr.HTTPCode)
		}
		if httpErr.ErrorCode != verrors.VegaBackend_InvalidParameter_RequestBody {
			t.Fatalf("expected %s, got %s", verrors.VegaBackend_InvalidParameter_RequestBody, httpErr.ErrorCode)
		}
	})
	t.Run("create rejects vector feature without an embedding model", func(t *testing.T) {
		rs, _, _, _, _, _, _ := newTestService(t)

		_, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{
			CatalogID:        "cat1",
			EntityMetadata:   interfaces.EntityMetadata{Name: "table"},
			Category:         interfaces.ResourceCategoryDataset,
			SourceIdentifier: "public.orders",
			SchemaDefinition: []*interfaces.Property{{
				Name: "title", Type: interfaces.DataType_String,
				Features: []interfaces.PropertyFeature{{
					FeatureType: interfaces.PropertyFeatureType_Vector,
				}},
			}},
		})

		var httpErr *httperrors.HTTPError
		ok := errors.As(err, &httpErr)
		if !ok {
			t.Fatalf("expected HTTPError, got %T", err)
		}
		if httpErr.HTTPCode != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", httpErr.HTTPCode)
		}
		if httpErr.ErrorCode != verrors.VegaBackend_InvalidParameter_RequestBody {
			t.Fatalf("expected %s, got %s", verrors.VegaBackend_InvalidParameter_RequestBody, httpErr.ErrorCode)
		}
		if !strings.Contains(httpErr.Error(), "embedding model is required") {
			t.Fatalf("expected actionable missing-model error, got %v", httpErr)
		}
	})
	t.Run("create internal catalog resource requires admin and records parent", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockRA := vmock.NewMockResourceAccess(ctrl)
		mockPS := vmock.NewMockPermissionService(ctrl)
		mockCS := vmock.NewMockCatalogService(ctrl)
		rs := &resourceService{ra: mockRA, ps: mockPS, cs: mockCS}
		dataset := vmock.NewMockDatasetService(gomock.NewController(t))
		rs.ds = dataset
		dataset.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
		expectResourceServiceTransaction(t, rs, true)

		mockCS.EXPECT().CheckCatalogPermission(gomock.Any(), "cat-internal",
			[]string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, true).
			Return(true, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat-internal"}, Builtin: true}, nil)
		mockRA.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, resource *interfaces.Resource) error {
				assert.True(t, resource.Builtin)
				return nil
			})
		mockPS.EXPECT().UpsertResourceParents(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			interfaces.AUTH_RESOURCE_TYPE_CATALOG, gomock.Any()).Return(nil)

		ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
			interfaces.AccountInfo{ID: interfaces.ADMIN_ACCOUNT_ID})
		internal := true
		_, err := rs.Create(ctx, &interfaces.CreateResourceRequest{
			CatalogID:      "cat-internal",
			EntityMetadata: interfaces.EntityMetadata{Name: "internal-res"},
			Category:       interfaces.ResourceCategoryDataset,
			Builtin:        &internal,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

// expectDeleteGrantedByCatalog 通过 bkn-safe 的 resource 判定装配删除授权。
func expectDeleteGrantedByCatalog(_ *vmock.MockResourceAccess,
	mockPS *vmock.MockPermissionService, ids []string, _ string) {

	granted := make([]interfaces.PermissionCheckResult, 0, len(ids))
	for _, id := range ids {
		granted = append(granted, interfaces.PermissionCheckResult{
			ResourceType: interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			ResourceID:   id,
			Operation:    interfaces.OPERATION_TYPE_DELETE,
			Allowed:      true,
		})
	}
	mockPS.EXPECT().CheckPermissions(gomock.Any(), gomock.Any()).
		Return(granted, nil)
}

func TestResourceServiceDeleteTransaction(t *testing.T) {
	failure := errors.New("database unavailable")
	for _, tc := range []struct {
		name        string
		onlyIfStale bool
		beginErr    error
		resourceErr error
		scheduleErr error
		commitErr   error
		rollbackErr error
	}{
		{name: "ordinary deletion"},
		{name: "guarded deletion", onlyIfStale: true},
		{name: "begin failure", beginErr: failure},
		{name: "resource failure", resourceErr: failure},
		{name: "schedule failure", scheduleErr: failure},
		{name: "guarded schedule failure", onlyIfStale: true, scheduleErr: failure},
		{name: "commit failure", commitErr: failure},
		{name: "condition conflict", onlyIfStale: true, resourceErr: interfaces.ErrResourceDeleteConditionNotMet},
		{name: "condition rollback failure", onlyIfStale: true, resourceErr: interfaces.ErrResourceDeleteConditionNotMet, rollbackErr: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
			mockBSA := vmock.NewMockBuildScheduleAccess(gomock.NewController(t))
			rs.bsa = mockBSA
			db, dbMock, err := sqlmock.New()
			require.NoError(t, err)
			rs.db = db
			t.Cleanup(func() {
				assert.NoError(t, db.Close())
				assert.NoError(t, dbMock.ExpectationsWereMet())
			})

			ids := []string{"r1", "r2"}
			expectDeleteGrantedByCatalog(mockRA, mockPS, ids, "cat1")
			mockRA.EXPECT().GetByIDs(gomock.Any(), ids).Return(map[string]*interfaces.Resource{
				"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
					Status: interfaces.ResourceStatusStale, LastDiscoverStatus: interfaces.DiscoverStatusMissing},
				"r2": {EntityMetadata: interfaces.EntityMetadata{ID: "r2"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
					Status: interfaces.ResourceStatusStale, LastDiscoverStatus: interfaces.DiscoverStatusMissing},
			}, nil)
			for _, id := range ids {
				expectResourceBuildTasksForDelete(t, mockBTA, id, nil)
			}
			dbMock.ExpectBegin().WillReturnError(tc.beginErr)
			var deletionTx *sql.Tx
			if tc.beginErr == nil {
				deleteResources := mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Not(gomock.Nil()), ids, tc.onlyIfStale).
					DoAndReturn(func(_ context.Context, tx *sql.Tx, _ []string, _ bool) error {
						deletionTx = tx
						return tc.resourceErr
					})
				if tc.resourceErr == nil {
					mockBSA.EXPECT().DeleteByResourceIDs(gomock.Any(), gomock.Not(gomock.Nil()), ids).
						After(deleteResources).
						DoAndReturn(func(_ context.Context, tx *sql.Tx, _ []string) error {
							assert.Same(t, deletionTx, tx)
							return tc.scheduleErr
						})
				}
				if tc.resourceErr != nil || tc.scheduleErr != nil {
					dbMock.ExpectRollback().WillReturnError(tc.rollbackErr)
				} else {
					dbMock.ExpectCommit().WillReturnError(tc.commitErr)
				}
			}
			dbMock.ExpectClose()
			success := tc.beginErr == nil && tc.resourceErr == nil && tc.scheduleErr == nil && tc.commitErr == nil
			parentPS := &parentAwarePermissionService{MockPermissionService: mockPS}
			rs.ps = parentPS
			if success {
				parentPS.onDeleteParents = func(string, []string) error {
					assert.ErrorIs(t, deletionTx.Rollback(), sql.ErrTxDone)
					return nil
				}
				mockPS.EXPECT().DeleteResources(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ids).Return(nil)
			}

			err = rs.DeleteByIDs(context.Background(), ids, false, tc.onlyIfStale)
			if success {
				require.NoError(t, err)
				assert.Equal(t, 1, parentPS.deleteParentCalls)
			} else {
				code := verrors.VegaBackend_Resource_InternalError_DeleteFailed
				status := http.StatusInternalServerError
				if errors.Is(tc.resourceErr, interfaces.ErrResourceDeleteConditionNotMet) && tc.rollbackErr == nil {
					code = verrors.VegaBackend_Resource_DeleteConflict
					status = http.StatusConflict
				}
				httpErr := requireResourceHTTPError(t, err, code)
				assert.Equal(t, status, httpErr.HTTPCode)
				assert.Zero(t, parentPS.deleteParentCalls)
			}
		})
	}
}

func TestResourceServiceDeleteByIDs(t *testing.T) {
	t.Run("rejects incompatible delete options", func(t *testing.T) {
		rs, _, _, _, _, _, _ := newTestService(t)
		err := rs.DeleteByIDs(context.Background(), []string{"r1"}, true, true)
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
	})
	t.Run("delete by ids empty", func(t *testing.T) {
		rs, _, _, _, _, _, _ := newTestService(t)
		err := rs.DeleteByIDs(context.Background(), []string{}, false, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("delete by ids success", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockBSA := vmock.NewMockBuildScheduleAccess(gomock.NewController(t))
		rs.bsa = mockBSA
		mockBSA.EXPECT().DeleteByResourceIDs(gomock.Any(), gomock.Not(gomock.Nil()), []string{"r1"}).Return(nil)
		ctrl := gomock.NewController(t)
		mockLIM := vmock.NewMockLocalIndexManager(ctrl)
		rs.lim = mockLIM
		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).
			Return(map[string]*interfaces.Resource{"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: "table", LocalIndexName: "vega-build-r1-t1"}}, nil)
		expectResourceBuildTasksForDelete(t, mockBTA, "r1", nil)
		mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), []string{"r1"}, false).Return(nil)
		mockPS.EXPECT().DeleteResources(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, []string{"r1"}).Return(nil)
		err := rs.DeleteByIDs(context.Background(), []string{"r1"}, false, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("rejects before loading resources when delete permission is missing", func(t *testing.T) {
		rs, _, mockPS, _, _, _, _ := newTestService(t)
		mockPS.EXPECT().CheckPermissions(gomock.Any(), gomock.Any()).
			Return([]interfaces.PermissionCheckResult{{
				ResourceType: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ResourceID: "probe",
				Operation: interfaces.OPERATION_TYPE_DELETE, Allowed: false,
			}}, nil)

		httpErr := requireResourceHTTPError(t,
			rs.DeleteByIDs(context.Background(), []string{"probe"}, false, false),
			httperrors.PublicError_Forbidden)
		assert.Equal(t, http.StatusForbidden, httpErr.HTTPCode)
	})
	t.Run("ignores missing resources after authorizing existing resources", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockBSA := vmock.NewMockBuildScheduleAccess(gomock.NewController(t))
		rs.bsa = mockBSA
		mockBSA.EXPECT().DeleteByResourceIDs(gomock.Any(), gomock.Not(gomock.Nil()), []string{"r1"}).Return(nil)
		mockPS.EXPECT().CheckPermissions(gomock.Any(), gomock.Any()).
			Return([]interfaces.PermissionCheckResult{
				{ResourceType: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ResourceID: "r1", Operation: interfaces.OPERATION_TYPE_DELETE, Allowed: true},
				{ResourceType: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ResourceID: "missing", Operation: interfaces.OPERATION_TYPE_DELETE, Allowed: false},
			}, nil)
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1", "missing"}).Return(map[string]*interfaces.Resource{
			"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable},
		}, nil)
		expectResourceBuildTasksForDelete(t, mockBTA, "r1", nil)
		mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), []string{"r1"}, false).Return(nil)
		mockPS.EXPECT().DeleteResources(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, []string{"r1"}).Return(nil)

		require.NoError(t, rs.DeleteByIDs(context.Background(), []string{"r1", "missing"}, true, false))
	})
	t.Run("returns missing only after authorizing existing resources", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, _ := newTestService(t)
		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1", "missing"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1", "missing"}).Return(map[string]*interfaces.Resource{
			"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1"},
		}, nil)

		httpErr := requireResourceHTTPError(t,
			rs.DeleteByIDs(context.Background(), []string{"r1", "missing"}, false, false),
			verrors.VegaBackend_Resource_NotFound)
		assert.Equal(t, http.StatusNotFound, httpErr.HTTPCode)
	})
	t.Run("does not touch parent edge when local deletion fails", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, false)
		parentPS := &parentAwarePermissionService{
			MockPermissionService: mockPS,
		}
		rs.ps = parentPS

		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).Return(map[string]*interfaces.Resource{
			"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1"},
		}, nil)
		expectResourceBuildTasksForDelete(t, mockBTA, "r1", nil)
		mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), []string{"r1"}, false).Return(errors.New("delete resource failed"))

		err := rs.DeleteByIDs(context.Background(), []string{"r1"}, false, false)
		require.Error(t, err)
		assert.Zero(t, parentPS.deleteParentCalls)
		assert.Zero(t, parentPS.upsertParentCalls)
	})
	t.Run("deletes parent edge after local resource deletion", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockBSA := vmock.NewMockBuildScheduleAccess(gomock.NewController(t))
		rs.bsa = mockBSA
		mockBSA.EXPECT().DeleteByResourceIDs(gomock.Any(), gomock.Not(gomock.Nil()), []string{"r1"}).Return(nil)
		localDeleted := false
		parentPS := &parentAwarePermissionService{
			MockPermissionService: mockPS,
			onDeleteParents: func(resourceType string, resourceIDs []string) error {
				assert.True(t, localDeleted)
				assert.Equal(t, interfaces.AUTH_RESOURCE_TYPE_RESOURCE, resourceType)
				assert.Equal(t, []string{"r1"}, resourceIDs)
				return nil
			},
		}
		rs.ps = parentPS

		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).Return(map[string]*interfaces.Resource{
			"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1"},
		}, nil)
		expectResourceBuildTasksForDelete(t, mockBTA, "r1", nil)
		mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), []string{"r1"}, false).DoAndReturn(
			func(_ context.Context, _ *sql.Tx, _ []string, _ bool) error {
				localDeleted = true
				return nil
			})
		mockPS.EXPECT().DeleteResources(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			[]string{"r1"}).Return(nil)

		require.NoError(t, rs.DeleteByIDs(context.Background(), []string{"r1"}, false, false))
		assert.Equal(t, 1, parentPS.deleteParentCalls)
	})
	t.Run("finishes external cleanup after request cancellation", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockBSA := vmock.NewMockBuildScheduleAccess(gomock.NewController(t))
		rs.bsa = mockBSA
		mockBSA.EXPECT().DeleteByResourceIDs(gomock.Any(), gomock.Not(gomock.Nil()), []string{"r1"}).Return(nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		parentPS := &parentAwarePermissionService{
			MockPermissionService: mockPS,
			onDeleteParents: func(string, []string) error {
				cancel()
				return nil
			},
			onDeleteResources: func(ctx context.Context, resourceType string, resourceIDs []string) error {
				assert.NoError(t, ctx.Err())
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				assert.Greater(t, time.Until(deadline), 25*time.Second)
				assert.Equal(t, interfaces.AUTH_RESOURCE_TYPE_RESOURCE, resourceType)
				assert.Equal(t, []string{"r1"}, resourceIDs)
				return nil
			},
		}
		rs.ps = parentPS

		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).Return(map[string]*interfaces.Resource{
			"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1"},
		}, nil)
		expectResourceBuildTasksForDelete(t, mockBTA, "r1", nil)
		mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), []string{"r1"}, false).Return(nil)

		require.NoError(t, rs.DeleteByIDs(ctx, []string{"r1"}, false, false))
	})
	t.Run("does not fail after durable deletion when permission cleanup fails", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockBSA := vmock.NewMockBuildScheduleAccess(gomock.NewController(t))
		rs.bsa = mockBSA
		mockBSA.EXPECT().DeleteByResourceIDs(gomock.Any(), gomock.Not(gomock.Nil()), []string{"r1"}).Return(nil)
		parentPS := &parentAwarePermissionService{
			MockPermissionService: mockPS,
			onDeleteResources: func(context.Context, string, []string) error {
				return errors.New("permission cleanup failed")
			},
		}
		rs.ps = parentPS

		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).Return(map[string]*interfaces.Resource{
			"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1"},
		}, nil)
		expectResourceBuildTasksForDelete(t, mockBTA, "r1", nil)
		mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), []string{"r1"}, false).Return(nil)

		require.NoError(t, rs.DeleteByIDs(context.Background(), []string{"r1"}, false, false))
	})
	t.Run("rejects deletion while resource refresh is pending or running", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, _ := newTestService(t)
		ctrl := gomock.NewController(t)
		mockDTA := vmock.NewMockDiscoverTaskAccess(ctrl)
		rs.dta = mockDTA
		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).
			Return(map[string]*interfaces.Resource{"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}}}, nil)
		mockDTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, params interfaces.DiscoverTaskQueryParams) ([]*interfaces.DiscoverTaskSummary, error) {
				assert.Equal(t, "r1", params.ResourceID)
				assert.Equal(t, []string{interfaces.DiscoverTaskStatusPending, interfaces.DiscoverTaskStatusRunning}, params.Statuses)
				assert.Equal(t, 1, params.Limit)
				return []*interfaces.DiscoverTaskSummary{{ID: "discover-1", ResourceID: "r1"}}, nil
			})

		httpErr := requireResourceHTTPError(t, rs.DeleteByIDs(context.Background(), []string{"r1"}, false, false),
			verrors.VegaBackend_DiscoverTask_ResourceRefreshInProgress)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	})
	t.Run("deletes resource before dataset", func(t *testing.T) {
		rs, mockRA, mockPS, mockDS, _, _, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockBSA := vmock.NewMockBuildScheduleAccess(gomock.NewController(t))
		rs.bsa = mockBSA
		mockBSA.EXPECT().DeleteByResourceIDs(gomock.Any(), gomock.Not(gomock.Nil()), []string{"r1"}).Return(nil)
		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		gomock.InOrder(
			mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).
				Return(map[string]*interfaces.Resource{"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: interfaces.ResourceCategoryDataset, LocalIndexName: "vega-dataset-index-1"}}, nil),
			mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, params interfaces.BuildTasksQueryParams) ([]*interfaces.BuildTaskSummary, error) {
					assert.Equal(t, "r1", params.ResourceID)
					assert.Equal(t, []string{interfaces.BuildTaskStatusRunning, interfaces.BuildTaskStatusStopping}, params.Statuses)
					assert.Equal(t, 1, params.Limit)
					return nil, nil
				}),
			mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), []string{"r1"}, false).Return(nil),
			mockDS.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil),
			mockPS.EXPECT().DeleteResources(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, []string{"r1"}).Return(nil),
		)

		require.NoError(t, rs.DeleteByIDs(context.Background(), []string{"r1"}, false, false))
	})
	t.Run("does not delete dataset when resource deletion fails", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, false)
		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).
			Return(map[string]*interfaces.Resource{"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: interfaces.ResourceCategoryDataset}}, nil)
		expectResourceBuildTasksForDelete(t, mockBTA, "r1", nil)
		mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), []string{"r1"}, false).Return(errors.New("delete resource failed"))

		err := rs.DeleteByIDs(context.Background(), []string{"r1"}, false, false)
		require.Error(t, err)
	})
	t.Run("rejects deletion while build task is active", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).
			Return(map[string]*interfaces.Resource{"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}}}, nil)
		expectResourceBuildTasksForDelete(t, mockBTA, "r1", []*interfaces.BuildTaskSummary{{
			ID: "task-1", ResourceID: "r1", Status: interfaces.BuildTaskStatusRunning,
		}})

		httpErr := requireResourceHTTPError(t, rs.DeleteByIDs(context.Background(), []string{"r1"}, false, false), verrors.VegaBackend_BuildTask_HasRunningExecution)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	})
	t.Run("allows deletion while build task is pending", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockBSA := vmock.NewMockBuildScheduleAccess(gomock.NewController(t))
		rs.bsa = mockBSA
		mockBSA.EXPECT().DeleteByResourceIDs(gomock.Any(), gomock.Not(gomock.Nil()), []string{"r1"}).Return(nil)
		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).
			Return(map[string]*interfaces.Resource{"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}}}, nil)
		// The access query excludes pending tasks when deleting a resource.
		expectResourceBuildTasksForDelete(t, mockBTA, "r1", nil)
		mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), []string{"r1"}, false).Return(nil)
		mockPS.EXPECT().DeleteResources(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, []string{"r1"}).Return(nil)

		require.NoError(t, rs.DeleteByIDs(context.Background(), []string{"r1"}, false, false))
	})
	t.Run("rejects a resource that became active before deletion", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, _ := newTestService(t)
		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).Return(map[string]*interfaces.Resource{
			"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
				Status: interfaces.ResourceStatusActive, LastDiscoverStatus: interfaces.DiscoverStatusRestored},
		}, nil)

		err := rs.DeleteByIDs(context.Background(), []string{"r1"}, false, true)
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_DeleteConflict)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	})

	t.Run("does not clean up when the SQL condition no longer matches", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, false)
		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).Return(map[string]*interfaces.Resource{
			"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
				Status: interfaces.ResourceStatusStale, LastDiscoverStatus: interfaces.DiscoverStatusMissing},
		}, nil)
		expectResourceBuildTasksForDelete(t, mockBTA, "r1", nil)
		mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), []string{"r1"}, true).
			Return(interfaces.ErrResourceDeleteConditionNotMet)

		err := rs.DeleteByIDs(context.Background(), []string{"r1"}, false, true)
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_DeleteConflict)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	})

	t.Run("deletes a still-missing resource", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockBSA := vmock.NewMockBuildScheduleAccess(gomock.NewController(t))
		rs.bsa = mockBSA
		mockBSA.EXPECT().DeleteByResourceIDs(gomock.Any(), gomock.Not(gomock.Nil()), []string{"r1"}).Return(nil)
		expectDeleteGrantedByCatalog(mockRA, mockPS, []string{"r1"}, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).Return(map[string]*interfaces.Resource{
			"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
				Status: interfaces.ResourceStatusStale, LastDiscoverStatus: interfaces.DiscoverStatusMissing},
		}, nil)
		expectResourceBuildTasksForDelete(t, mockBTA, "r1", nil)
		mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), []string{"r1"}, true).Return(nil)
		mockPS.EXPECT().DeleteResources(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE, []string{"r1"}).Return(nil)

		require.NoError(t, rs.DeleteByIDs(context.Background(), []string{"r1"}, false, true))
	})

	t.Run("does not clean up a partially matched batch", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, _, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, false)
		ids := []string{"r1", "r2"}
		expectDeleteGrantedByCatalog(mockRA, mockPS, ids, "cat1")
		mockRA.EXPECT().GetByIDs(gomock.Any(), ids).Return(map[string]*interfaces.Resource{
			"r1": {EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
				Status: interfaces.ResourceStatusStale, LastDiscoverStatus: interfaces.DiscoverStatusMissing},
			"r2": {EntityMetadata: interfaces.EntityMetadata{ID: "r2"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
				Status: interfaces.ResourceStatusStale, LastDiscoverStatus: interfaces.DiscoverStatusMissing},
		}, nil)
		expectResourceBuildTasksForDelete(t, mockBTA, "r1", nil)
		expectResourceBuildTasksForDelete(t, mockBTA, "r2", nil)
		mockRA.EXPECT().DeleteByIDs(gomock.Any(), gomock.Any(), ids, true).
			Return(interfaces.ErrResourceDeleteConditionNotMet)

		err := rs.DeleteByIDs(context.Background(), ids, false, true)
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_DeleteConflict)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	})
}

func expectResourceBuildTasksForDelete(t *testing.T, mockBTA *vmock.MockBuildTaskAccess,
	resourceID string, tasks []*interfaces.BuildTaskSummary) {
	t.Helper()
	mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, params interfaces.BuildTasksQueryParams) ([]*interfaces.BuildTaskSummary, error) {
			assert.Equal(t, resourceID, params.ResourceID)
			assert.Equal(t, []string{interfaces.BuildTaskStatusRunning, interfaces.BuildTaskStatusStopping}, params.Statuses)
			assert.Equal(t, 1, params.Limit)
			return tasks, nil
		})
}

func TestResourceServiceRejectBuildRelevantUpdateWhenActiveBuildTask(t *testing.T) {
	t.Run("rejects pending task when requested", func(t *testing.T) {
		rs, _, _, _, _, _, mockBTA := newTestService(t)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, params interfaces.BuildTasksQueryParams) ([]*interfaces.BuildTaskSummary, error) {
				assert.Equal(t, "r1", params.ResourceID)
				assert.Equal(t, []string{
					interfaces.BuildTaskStatusPending,
					interfaces.BuildTaskStatusRunning,
					interfaces.BuildTaskStatusStopping,
				}, params.Statuses)
				return []*interfaces.BuildTaskSummary{{Status: interfaces.BuildTaskStatusPending}}, nil
			})

		httpErr := requireResourceHTTPError(t,
			rs.rejectResourceOperationWhenActiveBuildTask(context.Background(), "r1", true),
			verrors.VegaBackend_BuildTask_Exist)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	})

	t.Run("excludes pending task when not requested", func(t *testing.T) {
		rs, _, _, _, _, _, mockBTA := newTestService(t)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, params interfaces.BuildTasksQueryParams) ([]*interfaces.BuildTaskSummary, error) {
				assert.Equal(t, []string{
					interfaces.BuildTaskStatusRunning,
					interfaces.BuildTaskStatusStopping,
				}, params.Statuses)
				return nil, nil
			})

		require.NoError(t, rs.rejectResourceOperationWhenActiveBuildTask(context.Background(), "r1", false))
	})
}

func TestResourceServiceUpdateStatus(t *testing.T) {
	t.Run("update status success", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		mockRA.EXPECT().UpdateStatus(gomock.Any(), nil, "r1", "active", "").Return(nil)

		err := rs.UpdateStatus(context.Background(), "r1", "active", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("update status error", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		mockRA.EXPECT().UpdateStatus(gomock.Any(), nil, "r1", "active", "").
			Return(fmt.Errorf("db error"))

		err := rs.UpdateStatus(context.Background(), "r1", "active", "")
		if err == nil {
			t.Fatal("expected error")
		}
	})
}

func TestResourceServiceUpdateDiscoverStatus(t *testing.T) {
	t.Run("update discover status success", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		mockRA.EXPECT().UpdateDiscoverStatus(gomock.Any(), "r1", interfaces.DiscoverStatusUpdated).Return(nil)

		err := rs.UpdateDiscoverStatus(context.Background(), "r1", interfaces.DiscoverStatusUpdated)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("update discover status error", func(t *testing.T) {
		rs, mockRA, _, _, _, _, _ := newTestService(t)
		mockRA.EXPECT().UpdateDiscoverStatus(gomock.Any(), "r1", interfaces.DiscoverStatusUpdated).
			Return(fmt.Errorf("db error"))

		err := rs.UpdateDiscoverStatus(context.Background(), "r1", interfaces.DiscoverStatusUpdated)
		if err == nil {
			t.Fatal("expected error")
		}
	})
}

func updateResourceForTest(t *testing.T, rs *resourceService, resource *interfaces.Resource,
	req *interfaces.UpdateResourceRequest) error {
	t.Helper()
	// Existing update scenarios submit a complete, valid field contract. Tests
	// for omitted filterable deliberately call Update directly instead.
	for _, property := range req.SchemaDefinition {
		property.SetDefaultFilterable()
	}
	id := "r1"
	if resource != nil {
		id = resource.ID
	}
	req.ID = id
	mockRA, ok := rs.ra.(*vmock.MockResourceAccess)
	require.True(t, ok)
	// Model an access-layer row when existing fixtures describe public view fields.
	if resource != nil && resource.Category == interfaces.ResourceCategoryLogicalView && resource.LogicalType != "" {
		encoded, err := json.Marshal(resource.LogicalViewDefinition)
		require.NoError(t, err)
		resource.LogicType = resource.LogicalType
		resource.LogicDefinitionStr = string(encoded)
		resource.LogicalType = ""
		resource.LogicalViewDefinition = nil
	}
	// These tests exercise other update contracts with an available capability provider.
	if cs, ok := rs.cs.(*vmock.MockCatalogService); ok {
		cs.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), false).Return(&interfaces.Catalog{ConnectorType: "test-table"}, nil).AnyTimes()
	}
	if lim, ok := rs.lim.(*vmock.MockLocalIndexManager); ok {
		lim.EXPECT().ValidateFilterability(gomock.Any()).Return(nil).AnyTimes()
	}
	mockRA.EXPECT().GetByID(gomock.Any(), nil, id).Return(resource, nil)
	return rs.Update(context.Background(), req)
}

func TestResourceServiceUpdateRejectsInvalidSchema(t *testing.T) {
	for _, test := range []struct {
		name       string
		category   string
		property   *interfaces.Property
		wantCode   string
		wantDetail string
	}{
		{
			name:       "missing filterable",
			property:   &interfaces.Property{Name: "amount", Type: interfaces.DataType_Integer},
			wantCode:   verrors.VegaBackend_InvalidParameter_RequestBody,
			wantDetail: "schema_definition fields require a boolean filterable",
		},
		{
			name:       "invalid Dataset field type",
			category:   interfaces.ResourceCategoryDataset,
			property:   &interfaces.Property{Name: "amount", Type: "unknown", Filterable: new(false)},
			wantCode:   verrors.VegaBackend_Dataset_InvalidParameter_FieldType,
			wantDetail: "Dataset field 'amount' type 'unknown' is invalid",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			rs, resources, permissions, _, _, _, _ := newTestService(t)
			permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			meta := interfaces.EntityMetadata{ID: "r1", Name: "orders"}
			if test.category != "" {
				resources.EXPECT().GetByID(gomock.Any(), nil, meta.ID).Return(&interfaces.Resource{
					EntityMetadata: meta, CatalogID: "cat1", Category: test.category,
				}, nil)
			}

			err := rs.Update(t.Context(), &interfaces.UpdateResourceRequest{
				EntityMetadata: meta, SchemaDefinition: []*interfaces.Property{test.property},
			})
			httpErr := requireResourceHTTPError(t, err, test.wantCode)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Equal(t, test.wantDetail, httpErr.ErrorDetails)
		})
	}
}

func TestResourceServiceUpdate(t *testing.T) {
	t.Run("index aliases cannot take the name of an empty source object", func(t *testing.T) {
		rs, ra, ps, _, _, _, _ := newTestService(t)
		res := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "places"},
			Category:       interfaces.ResourceCategoryIndex,
			UpdateTime:     42,
			SourceMetadata: map[string]any{"object_fields": []any{"address"}},
			SchemaDefinition: []*interfaces.Property{
				{Name: "summary", OriginalName: "summary", Type: interfaces.DataType_String, Filterable: new(false)},
			},
		}
		req := &interfaces.UpdateResourceRequest{
			EntityMetadata: res.EntityMetadata, ExpectedUpdateTime: res.UpdateTime,
			SchemaDefinition: []*interfaces.Property{
				{Name: "address", OriginalName: "summary", Type: interfaces.DataType_String, Filterable: new(false)},
			},
		}
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		ra.EXPECT().GetByID(gomock.Any(), nil, res.ID).Return(res, nil)

		failure := requireResourceHTTPError(t, rs.Update(t.Context(), req), verrors.VegaBackend_InvalidParameter_RequestBody)
		assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
		assert.Equal(t, "address", failure.Metadata["FieldName"])
	})

	for _, tc := range []struct {
		name string
		req  *interfaces.UpdateResourceRequest
	}{
		{name: "nil request"},
		{name: "empty ID", req: &interfaces.UpdateResourceRequest{}},
	} {
		t.Run(tc.name+" is rejected before authorization", func(t *testing.T) {
			rs, _, _, _, _, _, _ := newTestService(t)
			err := rs.Update(t.Context(), tc.req)
			httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_ID)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		})
	}

	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryIndex} {
		t.Run(category+" rejects a public name change to a saved field", func(t *testing.T) {
			rs, ra, ps, _, _, _, _ := newTestService(t)
			res := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "orders"}, Category: category, UpdateTime: 42,
				SchemaDefinition: []*interfaces.Property{
					{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer, Filterable: new(false)},
				},
			}
			req := &interfaces.UpdateResourceRequest{
				EntityMetadata: res.EntityMetadata, ExpectedUpdateTime: res.UpdateTime,
				SchemaDefinition: []*interfaces.Property{
					{Name: "order_id", OriginalName: "id", Type: interfaces.DataType_Integer, Filterable: new(false)},
				},
			}
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(res, nil)

			failure := requireResourceHTTPError(t, rs.Update(t.Context(), req), verrors.VegaBackend_InvalidParameter_RequestBody)
			assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
			assert.Equal(t, "order_id", failure.Metadata["FieldName"])
			assert.Equal(t, "id", res.SchemaDefinition[0].Name)
		})
	}
	t.Run("update with an index key awaiting repair after a rename", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			submitSchema bool
			submitConfig bool
		}{
			{name: "resource description is saved"},
			{name: "field description is saved", submitSchema: true},
			{name: "submitted index keys are validated", submitSchema: true, submitConfig: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rs, ra, ps, _, _, cs, _ := newTestService(t)
				res := &interfaces.Resource{
					EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "orders"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
					IndexConfig: &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{interfaces.FieldID}}, UpdateTime: 42,
					LocalIndexName: "index-r1", LocalIndexStatus: interfaces.ResourceLocalIndexStatusStale,
					SchemaDefinition: []*interfaces.Property{
						{Name: "field_id", DisplayName: "Identifier", OriginalName: interfaces.FieldID, Type: interfaces.DataType_Integer, Filterable: new(false)},
					},
				}
				meta := res.EntityMetadata
				meta.Description = "Updated description"
				req := &interfaces.UpdateResourceRequest{EntityMetadata: meta, ExpectedUpdateTime: res.UpdateTime}
				if tc.submitSchema {
					prop := *res.SchemaDefinition[0]
					prop.Description = "Updated identifier description"
					req.SchemaDefinition = []*interfaces.Property{&prop}
				}
				if tc.submitConfig {
					req.IndexConfig = &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{interfaces.FieldID}}
				}

				ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(res, nil)
				if tc.submitConfig {
					err := requireResourceHTTPError(t, rs.Update(t.Context(), req), verrors.VegaBackend_Resource_InvalidParameter_PrimaryKeyFields)
					assert.Equal(t, http.StatusBadRequest, err.HTTPCode)
					return
				}
				cs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
				expectResourceServiceTransaction(t, rs, true)
				ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), res, int64(42)).Return(int64(1), nil)

				require.NoError(t, rs.Update(t.Context(), req))
				assert.Equal(t, meta.Description, res.Description)
				if tc.submitSchema {
					assert.Equal(t, req.SchemaDefinition[0].Description, res.SchemaDefinition[0].Description)
				}
				assert.Equal(t, []string{interfaces.FieldID}, res.IndexConfig.PrimaryKeyFields)
				assert.Equal(t, interfaces.ResourceLocalIndexStatusStale, res.LocalIndexStatus)
			})
		}
	})
	t.Run("metadata update preserves server managed lifecycle", func(t *testing.T) {
		for _, current := range []string{"active", "deprecated", "stale", "__legacy__"} {
			t.Run(current, func(t *testing.T) {
				rs, ra, ps, _, _, cs, _ := newTestService(t)
				req := &interfaces.UpdateResourceRequest{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "renamed"}, ExpectedUpdateTime: 42}
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "original"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable, Enabled: true, Status: current, StatusMessage: "lifecycle message", LastDiscoverStatus: interfaces.DiscoverStatusUnchanged, UpdateTime: 42}
				before := *resource
				ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(resource, nil)
				expectResourceServiceTransaction(t, rs, true)
				cs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
				ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(42)).DoAndReturn(func(_ context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) (int64, error) {
					assert.Equal(t, current, saved.Status)
					assert.Equal(t, before.StatusMessage, saved.StatusMessage)
					assert.Equal(t, before.LastDiscoverStatus, saved.LastDiscoverStatus)
					assert.True(t, saved.Enabled)
					assert.Equal(t, "renamed", saved.Name)
					assert.Greater(t, saved.UpdateTime, before.UpdateTime)
					return 1, nil
				})
				require.NoError(t, rs.Update(t.Context(), req))
			})
		}
	})
	t.Run("API preparation preserves Core authorization versioning and exact storage", func(t *testing.T) {
		for _, outcome := range []string{"metadata", "prepared definition", "public field rename", "extension failure", "unavailable", "modify denied", "stale version", "optimistic conflict", "same millisecond"} {
			t.Run(outcome, func(t *testing.T) {
				rs, ra, ps, _, _, cs, bta := newTestService(t)
				previous := GetAPIResourceService()
				SetAPIResourceService(nil)
				t.Cleanup(func() { SetAPIResourceService(previous) })
				create := apiResourceLifecycleRequest()
				create.APIDefinition.Variables = map[string]interfaces.CatalogVariable{"credential": {Value: "ENC:fixture-protected", Sensitive: true}}
				stored, err := json.Marshal(create.APIDefinition)
				require.NoError(t, err)
				raw := apiResourceLifecycleStored(create, " "+string(stored)+"\n")
				req := &interfaces.UpdateResourceRequest{
					EntityMetadata: interfaces.EntityMetadata{ID: raw.ID, Name: "renamed"}, SchemaDefinition: create.SchemaDefinition, ExpectedUpdateTime: raw.UpdateTime,
				}
				require.NoError(t, json.Unmarshal([]byte("{}"), &raw.IndexConfig))
				if outcome == "public field rename" {
					raw.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
					raw.LocalIndexName = "index-api"
					renamed := *req.SchemaDefinition[0]
					renamed.Name = "aliased_order_id"
					req.SchemaDefinition = []*interfaces.Property{&renamed}
					bta.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
					ra.EXPECT().UpdateLocalIndexState(gomock.Any(), gomock.Not(nil), raw.ID, interfaces.ResourceLocalIndexStatusStale,
						raw.LocalIndexName, "", gomock.Any(), gomock.Any()).Return(true, nil)
				}
				if outcome == "same millisecond" {
					fixed := time.UnixMilli(raw.UpdateTime)
					t.Cleanup(gomonkey.ApplyFunc(time.Now, func() time.Time { return fixed }).Reset)
				}
				if outcome == "metadata" {
					raw.SourceIdentifier = "legacy-source"
					raw.IndexConfig.PrimaryKeyFields = []string{"legacy_missing_key"}
					bta.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
					raw.Schema = "stored-schema"
					raw.SourceMetadata = map[string]any{"stored": true}
					req.IndexConfig = &interfaces.ResourceIndexConfig{}
					req.LogicalViewDefinition = map[string]any{"foreign": true}
				}
				if outcome == "prepared definition" {
					raw.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
					raw.LocalIndexName = "old-index"
					bta.EXPECT().InternalList(gomock.Any(), gomock.Cond(func(params interfaces.BuildTasksQueryParams) bool {
						return slices.Equal(params.Statuses, []string{interfaces.BuildTaskStatusRunning, interfaces.BuildTaskStatusStopping})
					})).Return(nil, nil)
					ra.EXPECT().UpdateLocalIndexState(gomock.Any(), gomock.Not(nil), req.ID, interfaces.ResourceLocalIndexStatusStale,
						"old-index", "", gomock.Any(), gomock.Any()).Return(true, nil)
					req.APIDefinition = apiResourceLifecycleRequest().APIDefinition
					req.APIDefinition.Request.Path = "prepared"
				}
				var permissionErr error
				if outcome == "modify denied" {
					permissionErr = httperrors.NewHTTPError(t.Context(), http.StatusForbidden, httperrors.PublicError_Forbidden)
				}
				ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), []string{interfaces.OPERATION_TYPE_MODIFY}).Return(permissionErr)
				ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), []string{interfaces.OPERATION_TYPE_QUERY_DATA}).Times(0)
				if permissionErr == nil {
					ra.EXPECT().GetByID(gomock.Any(), nil, raw.ID).Return(raw, nil)
				} else {
					ra.EXPECT().GetByID(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				}
				if outcome == "stale version" {
					req.ExpectedUpdateTime = 41
				}
				var extensionErr error
				expectedRaw := raw.LogicDefinitionStr
				if outcome != "unavailable" {
					extension := vmock.NewMockAPIResourceService(gomock.NewController(t))
					SetAPIResourceService(extension)
					if permissionErr != nil || outcome == "stale version" {
						extension.EXPECT().PrepareUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
					} else {
						if outcome == "extension failure" {
							extensionErr = httperrors.NewHTTPError(t.Context(), http.StatusGatewayTimeout, verrors.VegaBackend_Query_ExecuteFailed)
						}
						extension.EXPECT().PrepareUpdate(gomock.Any(), raw, gomock.Any()).DoAndReturn(func(_ context.Context, current *interfaces.Resource, received *interfaces.UpdateResourceRequest) (*interfaces.Resource, error) {
							if outcome == "metadata" {
								assert.Equal(t, []string{"legacy_missing_key"}, current.IndexConfig.PrimaryKeyFields)
							} else {
								assert.Nil(t, current.IndexConfig)
							}
							assert.Equal(t, "ENC:fixture-protected", current.APIDefinition.Variables["credential"].Value)
							if extensionErr != nil {
								return nil, extensionErr
							}
							prepared := deepcopy.Copy(current).(*interfaces.Resource)
							prepared.IndexConfig = nil
							if outcome == "metadata" {
								prepared.SourceIdentifier = "extension-source"
							}
							if outcome == "prepared definition" {
								prepared.APIDefinition = received.APIDefinition
								encoded, err := json.Marshal(prepared.APIDefinition)
								require.NoError(t, err)
								expectedRaw = "\n" + string(encoded) + " "
								prepared.LogicDefinitionStr = expectedRaw
							}
							if outcome == "public field rename" {
								prepared.SchemaDefinition = received.SchemaDefinition
							}
							return prepared, nil
						})
					}
				}
				persists := outcome == "metadata" || outcome == "prepared definition" || outcome == "public field rename" || outcome == "optimistic conflict" || outcome == "same millisecond"
				if persists {
					expectResourceServiceTransaction(t, rs, outcome != "optimistic conflict")
					cs.EXPECT().CheckExistByID(gomock.Any(), raw.CatalogID).Return(true, nil)
					ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(42)).DoAndReturn(func(_ context.Context, _ *sql.Tx, prepared *interfaces.Resource, _ int64) (int64, error) {
						assert.Equal(t, req.IndexConfig, prepared.IndexConfig)
						assert.Equal(t, raw.SourceIdentifier, prepared.SourceIdentifier)
						assert.Equal(t, raw.Schema, prepared.Schema)
						assert.Equal(t, raw.SourceMetadata, prepared.SourceMetadata)
						assert.Equal(t, expectedRaw, prepared.LogicDefinitionStr, "Core must retain the extension's exact protected storage definition")
						assert.Equal(t, interfaces.APIEffectRead, prepared.LogicType)
						assert.Equal(t, "renamed", prepared.Name)
						if outcome == "public field rename" {
							assert.Equal(t, "aliased_order_id", prepared.SchemaDefinition[0].Name)
							assert.Equal(t, raw.SchemaDefinition[0].OriginalName, prepared.SchemaDefinition[0].OriginalName)
						}
						if outcome == "optimistic conflict" {
							return 0, nil
						}
						if outcome == "same millisecond" {
							assert.Equal(t, req.ExpectedUpdateTime+1, prepared.UpdateTime)
							raw.UpdateTime = prepared.UpdateTime
						}
						return 1, nil
					})
				} else {
					ra.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				}
				err = rs.Update(t.Context(), req)
				switch outcome {
				case "metadata", "prepared definition", "public field rename":
					require.NoError(t, err)
				case "same millisecond":
					require.NoError(t, err)
					ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), []string{interfaces.OPERATION_TYPE_MODIFY}).Return(nil)
					ra.EXPECT().GetByID(gomock.Any(), nil, raw.ID).Return(raw, nil)
					failure := requireResourceHTTPError(t, rs.Update(t.Context(), req), verrors.VegaBackend_Resource_UpdateConflict)
					assert.Equal(t, http.StatusConflict, failure.HTTPCode)
				case "modify denied":
					assert.Same(t, permissionErr, err)
				case "extension failure":
					assert.Same(t, extensionErr, err)
				case "unavailable":
					failure := requireResourceHTTPError(t, err, httperrors.PublicError_NotImplemented)
					assert.Equal(t, http.StatusNotImplemented, failure.HTTPCode)
				default:
					failure := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_UpdateConflict)
					assert.Equal(t, http.StatusConflict, failure.HTTPCode)
				}
				assert.Equal(t, " "+string(stored)+"\n", raw.LogicDefinitionStr)
			})
		}
	})
	t.Run("rejects missing or null filterable before reading or persisting", func(t *testing.T) {
		for _, wire := range []string{
			`{"id":"r1","schema_definition":[{"name":"id","type":"integer"}]}`,
			`{"id":"r1","schema_definition":[{"name":"id","type":"integer","filterable":null}]}`,
		} {
			t.Run(wire, func(t *testing.T) {
				rs, _, ps, _, _, _, _ := newTestService(t)
				ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				var req interfaces.UpdateResourceRequest
				require.NoError(t, json.Unmarshal([]byte(wire), &req))
				err := rs.Update(t.Context(), &req)
				httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Contains(t, httpErr.ErrorDetails, "filterable")
			})
		}
	})
	t.Run("filterability alone changes no index state or build configuration", func(t *testing.T) {
		for _, next := range []bool{true, false} {
			t.Run(fmt.Sprint(next), func(t *testing.T) {
				rs, ra, ps, _, _, cs, _ := newTestService(t)
				expectResourceServiceTransaction(t, rs, true)
				cs.EXPECT().InternalGetByID(gomock.Any(), "cat1", false).Return(&interfaces.Catalog{ConnectorType: "test-table"}, nil).AnyTimes()
				previous := !next
				stored := &interfaces.Resource{
					EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "table"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
					LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, LocalIndexName: "index-r1", SyncMark: "checkpoint",
					SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer, Filterable: &previous}},
				}
				ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				cs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
				ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(stored, nil)
				ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).DoAndReturn(
					func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
						require.NotNil(t, got.SchemaDefinition[0].Filterable)
						assert.Equal(t, next, *got.SchemaDefinition[0].Filterable)
						assert.Equal(t, interfaces.ResourceLocalIndexStatusAvailable, got.LocalIndexStatus)
						assert.Equal(t, "index-r1", got.LocalIndexName)
						assert.Equal(t, "checkpoint", got.SyncMark)
						encoded, err := json.Marshal(got.SchemaDefinition)
						require.NoError(t, err)
						var persisted []*interfaces.Property
						require.NoError(t, json.Unmarshal(encoded, &persisted))
						assert.Equal(t, next, *persisted[0].Filterable)
						return 1, nil
					})
				err := rs.Update(t.Context(), &interfaces.UpdateResourceRequest{
					EntityMetadata:   interfaces.EntityMetadata{ID: "r1", Name: "table"},
					SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer, Filterable: &next}},
				})
				require.NoError(t, err)
			})
		}
	})
	t.Run("unrelated update preserves explicit values and persists historical defaults", func(t *testing.T) {
		rs, ra, ps, _, _, cs, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		allowed, disabled := true, false
		stored := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "table"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
			SchemaDefinition: []*interfaces.Property{
				{Name: "id", Type: interfaces.DataType_Integer},
				{Name: "payload", Type: interfaces.DataType_Json},
				{Name: "disabled", Type: interfaces.DataType_Integer, Filterable: &disabled},
				{Name: "explicit", Type: interfaces.DataType_Json, Filterable: &allowed},
			},
		}
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		cs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(stored, nil)
		ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).DoAndReturn(
			func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
				for i, expected := range []bool{true, false, false, true} {
					require.NotNil(t, got.SchemaDefinition[i].Filterable)
					assert.Equal(t, expected, *got.SchemaDefinition[i].Filterable)
				}
				assert.Equal(t, "renamed", got.Name)
				return 1, nil
			})
		require.NoError(t, rs.Update(t.Context(), &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "renamed"},
		}))
	})

	t.Run("persists the inherited keyword limit for large integer fields", func(t *testing.T) {
		for _, limit := range []int{interfaces.DefaultTextKeywordIgnoreAbove, 512} {
			t.Run(fmt.Sprint(limit), func(t *testing.T) {
				rs, mockRA, mockPS, _, _, mockCS, mockBTA := newTestService(t)
				expectResourceServiceTransaction(t, rs, true)
				mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
				mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
				mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).
					DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
						require.Len(t, got.SchemaDefinition, 1)
						require.Len(t, got.SchemaDefinition[0].Features, 1)
						keyword := got.SchemaDefinition[0].Features[0]
						assert.Equal(t, "raw", keyword.FeatureName)
						assert.Equal(t, limit, keyword.Config["ignore_above"])
						return 1, nil
					})
				resource := &interfaces.Resource{
					EntityMetadata: interfaces.EntityMetadata{
						ID:   "r1",
						Name: "table",
					}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
					SourceIdentifier: "public.materials",
					SchemaDefinition: []*interfaces.Property{{Name: "wide", OriginalName: "wide", Type: interfaces.DataType_LargeInteger}},
				}
				if limit != interfaces.DefaultTextKeywordIgnoreAbove {
					resource.IndexConfig = &interfaces.ResourceIndexConfig{DefaultKeywordIgnoreAbove: &limit}
				}
				err := updateResourceForTest(t, rs, resource, &interfaces.UpdateResourceRequest{
					EntityMetadata: interfaces.EntityMetadata{Name: "table"},
					SchemaDefinition: []*interfaces.Property{{
						Name: "wide", OriginalName: "wide", Type: interfaces.DataType_LargeInteger,
						Features: []interfaces.PropertyFeature{{FeatureName: "raw", FeatureType: interfaces.PropertyFeatureType_Keyword}},
					}},
				})
				require.NoError(t, err)
			})
		}
	})

	t.Run("rejects a stale SQL view update before probing its source", func(t *testing.T) {
		viewService := vmock.NewMockLogicalViewService(gomock.NewController(t))
		previous := GetLogicalViewService()
		SetLogicalViewService(viewService)
		t.Cleanup(func() { SetLogicalViewService(previous) })

		rs, _, permissions, _, _, _, _ := newTestService(t)
		permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		stored := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "view", Name: "original"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
			LogicType: "query", UpdateTime: 42, Enabled: true,
		}
		req := &interfaces.UpdateResourceRequest{
			EntityMetadata:        interfaces.EntityMetadata{Name: "renamed"},
			ExpectedUpdateTime:    41,
			LogicalViewDefinition: map[string]any{"query_format": "sql", "query": "SELECT id FROM {{source}}"},
			SchemaDefinition: []*interfaces.Property{{
				Name: "id", Type: interfaces.DataType_String, Filterable: new(true),
			}},
		}
		viewService.EXPECT().ValidateRequest(gomock.Any(), gomock.Any()).Return(nil)
		err := updateResourceForTest(t, rs, stored, req)
		failure := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_UpdateConflict)
		assert.Equal(t, http.StatusConflict, failure.HTTPCode)
	})

	t.Run("preserves the saved SQL view when the output schema no longer matches", func(t *testing.T) {
		viewService := vmock.NewMockLogicalViewService(gomock.NewController(t))
		previous := GetLogicalViewService()
		SetLogicalViewService(viewService)
		t.Cleanup(func() { SetLogicalViewService(previous) })

		rs, _, permissions, _, _, catalogs, _ := newTestService(t)
		permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		storedSchema := []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}}
		stored := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "view", Name: "original"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
			LogicType: "query", UpdateTime: 42, Enabled: true, SchemaDefinition: storedSchema,
		}
		req := &interfaces.UpdateResourceRequest{
			EntityMetadata:        interfaces.EntityMetadata{Name: "renamed"},
			ExpectedUpdateTime:    stored.UpdateTime,
			LogicalViewDefinition: map[string]any{"query_format": "sql", "query": "SELECT id FROM {{source}}"},
			SchemaDefinition: []*interfaces.Property{{
				Name: "id", Type: interfaces.DataType_Integer, Filterable: new(false),
			}},
		}
		mismatch := httperrors.NewHTTPError(t.Context(), http.StatusConflict, verrors.VegaBackend_Resource_UpdateConflict).
			WithErrorDetails("submitted fields differ from the current SQL output")
		viewService.EXPECT().ValidateRequest(gomock.Any(), gomock.Any()).Return(nil)
		catalog := &interfaces.Catalog{ID: stored.CatalogID, ConnectorType: "test-table", Enabled: true}
		catalogs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
		viewService.EXPECT().Prepare(gomock.Any(), gomock.Any(), catalog).Return(nil, mismatch)

		require.Same(t, mismatch, updateResourceForTest(t, rs, stored, req))
		assert.Equal(t, "original", stored.Name)
		assert.Equal(t, storedSchema, stored.SchemaDefinition)
		assert.EqualValues(t, 42, stored.UpdateTime)
	})

	// Prepare owns definition validation; this test checks propagation and prevents persistence.
	t.Run("propagates prepare temporal validation error before persistence", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		viewService := vmock.NewMockLogicalViewService(ctrl)
		previous := GetLogicalViewService()
		SetLogicalViewService(viewService)
		t.Cleanup(func() { SetLogicalViewService(previous) })
		req := &interfaces.UpdateResourceRequest{EntityMetadata: interfaces.EntityMetadata{Name: "view"},
			LogicalViewDefinition: map[string]any{
				"source_resource_id": "source", "filter_condition": map[string]any{
					"field": "created", "operation": ">=", "value": "2026-10-19",
				},
			}}
		invalid := httperrors.NewHTTPError(context.Background(), http.StatusBadRequest,
			verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails("field created: invalid datetime value 2026-10-19")
		viewService.EXPECT().ValidateRequest(gomock.Any(), gomock.Any()).Return(nil)
		rs, _, permissions, _, _, catalogs, _ := newTestService(t)
		permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		stored := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{
			ID:   "view",
			Name: "original",
		}, CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
			LogicalType: "derived"}
		catalog := &interfaces.Catalog{ID: stored.CatalogID, ConnectorType: "test-table", Enabled: true}
		catalogs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
		viewService.EXPECT().Prepare(gomock.Any(), gomock.Any(), catalog).Return(nil, invalid)
		err := updateResourceForTest(t, rs, stored, req)
		assert.Same(t, invalid, err)
		assert.Equal(t, "original", stored.Name)
		assert.Nil(t, stored.LogicalViewDefinition)
	})

	t.Run("rejects existing dataset analyzer changes before side effects", func(t *testing.T) {
		for _, tc := range []struct {
			name, current, next string
		}{
			{"standard to english", "standard", "english"},
			{"default mapping to english", "", "english"},
			{"default mapping to explicit standard", "", "standard"},
			{"english to standard", "english", "standard"},
			{"standard to ik_max_word", "standard", "ik_max_word"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rs, _, mockPS, _, _, _, _ := newTestService(t)
				mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				property := func(analyzer string) *interfaces.Property {
					return &interfaces.Property{Name: "content", Type: interfaces.DataType_String, Features: []interfaces.PropertyFeature{
						{FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{"ignore_above": interfaces.DefaultTextKeywordIgnoreAbove}},
						{FeatureName: "fulltext", FeatureType: interfaces.PropertyFeatureType_Fulltext, Config: map[string]any{"analyzer": analyzer}},
					}}
				}
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryDataset,
					LocalIndexName: "dataset-index", SchemaDefinition: []*interfaces.Property{property(tc.current)}}
				req := &interfaces.UpdateResourceRequest{SchemaDefinition: []*interfaces.Property{property(tc.next)}}
				err := updateResourceForTest(t, rs, resource, req)
				httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
				assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
				assert.Contains(t, httpErr.ErrorDetails, "content")
				assert.Contains(t, httpErr.ErrorDetails, "rebuild")
				assert.Equal(t, "dataset-index", resource.LocalIndexName)
				assert.Equal(t, tc.current, resource.SchemaDefinition[0].Features[1].Config["analyzer"])
			})
		}
	})
	t.Run("allows changing only the default analyzer on an empty dataset", func(t *testing.T) {
		rs, mockRA, mockPS, mockDS, _, mockCS, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		lim := vmock.NewMockLocalIndexManager(gomock.NewController(t))
		rs.lim = lim
		lim.EXPECT().ValidateAnalyzer(gomock.Any(), "english").Return(true, nil)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryDataset,
			LocalIndexName: "dataset-index", IndexConfig: &interfaces.ResourceIndexConfig{DefaultFulltextAnalyzer: "standard"},
			SchemaDefinition: []*interfaces.Property{{Name: "content", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{
				{FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{"ignore_above": interfaces.DefaultTextKeywordIgnoreAbove}},
				{FeatureName: "fulltext", FeatureType: interfaces.PropertyFeatureType_Fulltext},
			}}}}
		mockDS.EXPECT().ListDocuments(gomock.Any(), resource, gomock.Any()).Return(&interfaces.ResourceDataQueryResult{Entries: nil, TotalCount: new(int64(0))}, nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), resource, int64(0)).Return(int64(1), nil)
		mockDS.EXPECT().Update(gomock.Any(), resource, resource.SchemaDefinition).DoAndReturn(func(_ context.Context, updated *interfaces.Resource, _ []*interfaces.Property) error {
			assert.Equal(t, "dataset-index", updated.LocalIndexName)
			assert.Equal(t, "", fulltextAnalyzerConfigValue(updated.SchemaDefinition[0].Features[1].Config))
			return nil
		})
		err := updateResourceForTest(t, rs, resource, &interfaces.UpdateResourceRequest{
			IndexConfig: &interfaces.ResourceIndexConfig{DefaultFulltextAnalyzer: "english"}})
		require.NoError(t, err)
		assert.Equal(t, "english", resource.IndexConfig.DefaultFulltextAnalyzer)
	})
	t.Run("allows dataset feature metadata and order changes without rebuilding the index", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "dataset",
			},
			CatalogID:      "cat1",
			Category:       interfaces.ResourceCategoryDataset,
			LocalIndexName: "vega-dataset-index-1",
			SchemaDefinition: []*interfaces.Property{{
				Name: "content",
				Type: interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{
					{FeatureName: "fulltext", FeatureType: interfaces.PropertyFeatureType_Fulltext},
					{FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{"ignore_above": 256}},
				},
			}},
		}
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), resource, int64(1)).Return(int64(1), nil)

		err := updateResourceForTest(t, rs, resource, &interfaces.UpdateResourceRequest{
			EntityMetadata:     interfaces.EntityMetadata{Name: "dataset"},
			ExpectedUpdateTime: 1,
			SchemaDefinition: []*interfaces.Property{{
				Name: "content",
				Type: interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{
					{FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword, Description: "Exact match", IsDefault: true, Config: map[string]any{"ignore_above": 256}},
					{FeatureName: "fulltext", FeatureType: interfaces.PropertyFeatureType_Fulltext, Description: "Search", IsDefault: true, IsNative: true},
				},
			}},
		})

		require.NoError(t, err)
		assert.Equal(t, "Exact match", resource.SchemaDefinition[0].Features[0].Description)
	})

	t.Run("update missing resource", func(t *testing.T) {
		rs, _, mockPS, _, _, _, _ := newTestService(t)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		err := updateResourceForTest(t, rs, nil, &interfaces.UpdateResourceRequest{})
		if err == nil {
			t.Fatal("expected error for missing resource")
		}
	})
	t.Run("does not query resource when permission is denied", func(t *testing.T) {
		rs, _, mockPS, _, _, _, _ := newTestService(t)
		permissionErr := httperrors.NewHTTPError(context.Background(), http.StatusForbidden, httperrors.PublicError_Forbidden)
		mockPS.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
			Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			ID:   "r1",
		}, []string{interfaces.OPERATION_TYPE_MODIFY}).Return(permissionErr)

		err := rs.Update(context.Background(), &interfaces.UpdateResourceRequest{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}})

		assert.ErrorIs(t, err, permissionErr)
	})
	t.Run("update success", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, _ := newTestService(t)
		parentPS := &parentAwarePermissionService{
			MockPermissionService: mockPS,
			onUpsertParents: func(resourceType, parentType string,
				items []interfaces.PermissionResourceParent) error {
				assert.Equal(t, interfaces.AUTH_RESOURCE_TYPE_RESOURCE, resourceType)
				assert.Equal(t, interfaces.AUTH_RESOURCE_TYPE_CATALOG, parentType)
				assert.Equal(t, []interfaces.PermissionResourceParent{{
					ResourceID: "r1",
					ParentID:   "cat1",
				}}, items)
				return nil
			},
		}
		rs.ps = parentPS
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), gomock.Any()).Return(true, nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).Return(int64(1), nil)

		err := updateResourceForTest(t, rs, &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "updated"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "updated"},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assert.Equal(t, 1, parentPS.upsertParentCalls)
	})
	t.Run("re-saving a table persists the default keyword feature for text fields", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
				require.Len(t, got.SchemaDefinition, 1)
				require.Len(t, got.SchemaDefinition[0].Features, 2)
				keyword := got.SchemaDefinition[0].Features[1]
				assert.Equal(t, interfaces.PropertyFeatureType_Keyword, keyword.FeatureType)
				assert.Equal(t, interfaces.LocalIndexKeywordSubfieldName, keyword.FeatureName)
				assert.Equal(t, interfaces.DefaultTextKeywordIgnoreAbove, keyword.Config["ignore_above"])
				return 1, nil
			})

		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "table",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			SourceIdentifier: "public.materials",
			SchemaDefinition: []*interfaces.Property{{
				Name:         "material_number",
				OriginalName: "material_number",
				Type:         interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{{
					FeatureName: "fulltext",
					FeatureType: interfaces.PropertyFeatureType_Fulltext,
				}},
			}},
		}
		err := updateResourceForTest(t, rs, resource, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "table"},
			SchemaDefinition: []*interfaces.Property{{
				Name:         "material_number",
				OriginalName: "material_number",
				Type:         interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{{
					FeatureName: "fulltext",
					FeatureType: interfaces.PropertyFeatureType_Fulltext,
				}},
			}},
		})

		require.NoError(t, err)
	})
	t.Run("updates dataset index mapping before persisting a schema change", func(t *testing.T) {
		rs, mockRA, mockPS, mockDS, _, mockCS, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "dataset",
			},
			CatalogID:      "cat1",
			Category:       interfaces.ResourceCategoryDataset,
			LocalIndexName: "vega-dataset-index-1",
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String, Features: []interfaces.PropertyFeature{{
				FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword,
				Config: map[string]any{"ignore_above": interfaces.DefaultTextKeywordIgnoreAbove},
			}}}},
		}
		mockDS.EXPECT().ListDocuments(gomock.Any(), resource, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				assert.Equal(t, 1, params.Paging.Limit)
				return &interfaces.ResourceDataQueryResult{Entries: nil, TotalCount: new(int64(0))}, nil
			})
		mockDS.EXPECT().Update(gomock.Any(), resource, resource.SchemaDefinition).Return(nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), resource, int64(0)).Return(int64(1), nil)

		err := updateResourceForTest(t, rs, resource, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "dataset"},
			SchemaDefinition: []*interfaces.Property{
				{Name: "id", Type: interfaces.DataType_String},
				{Name: "content", Type: interfaces.DataType_Text},
			},
		})

		require.NoError(t, err)
	})
	t.Run("updates the dataset mapping when completing a legacy vector dimension", func(t *testing.T) {
		rs, mockRA, mockPS, mockDS, _, mockCS, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		ctrl := gomock.NewController(t)
		mockMFS := vmock.NewMockModelFactoryService(ctrl)
		rs.mfs = mockMFS
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		mockMFS.EXPECT().GetModelByID(gomock.Any(), "embedding-1").
			Return(&interfaces.SmallModel{ModelID: "embedding-1", EmbeddingDim: 3}, nil)
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "dataset",
			},
			CatalogID:      "cat1",
			Category:       interfaces.ResourceCategoryDataset,
			LocalIndexName: "vega-dataset-index-1",
			SchemaDefinition: []*interfaces.Property{{
				Name: "content", Type: interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{{FeatureName: "embedding", FeatureType: interfaces.PropertyFeatureType_Vector}},
			}},
			IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "embedding-1"},
		}
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), resource, int64(0)).Return(int64(1), nil)
		mockDS.EXPECT().Update(gomock.Any(), resource, resource.SchemaDefinition).Return(nil)

		err := updateResourceForTest(t, rs, resource, &interfaces.UpdateResourceRequest{
			EntityMetadata:   interfaces.EntityMetadata{Name: "dataset"},
			SchemaDefinition: resource.SchemaDefinition,
			IndexConfig:      resource.IndexConfig,
		})

		require.NoError(t, err)
		assert.Equal(t, 3, resource.SchemaDefinition[0].Features[0].Config["dimension"])
	})
	t.Run("does not update dataset mapping when the resource version is stale", func(t *testing.T) {
		rs, mockRA, mockPS, mockDS, _, mockCS, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, false)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "dataset",
			},
			CatalogID:      "cat1",
			Category:       interfaces.ResourceCategoryDataset,
			LocalIndexName: "vega-dataset-index-1",
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String, Features: []interfaces.PropertyFeature{{
				FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword,
				Config: map[string]any{"ignore_above": interfaces.DefaultTextKeywordIgnoreAbove},
			}}}},
		}
		mockDS.EXPECT().ListDocuments(gomock.Any(), resource, gomock.Any()).Return(&interfaces.ResourceDataQueryResult{Entries: nil, TotalCount: new(int64(0))}, nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), resource, int64(42)).Return(int64(0), nil)

		err := updateResourceForTest(t, rs, resource, &interfaces.UpdateResourceRequest{
			EntityMetadata:     interfaces.EntityMetadata{Name: "dataset"},
			ExpectedUpdateTime: 42,
			SchemaDefinition: []*interfaces.Property{
				{Name: "id", Type: interfaces.DataType_String},
				{Name: "content", Type: interfaces.DataType_Text},
			},
		})

		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_UpdateConflict)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	})
	t.Run("rejects dataset index structure changes when documents exist", func(t *testing.T) {
		rs, _, mockPS, mockDS, _, _, mockBTA := newTestService(t)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "dataset",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryDataset,
			LocalIndexName:   "vega-dataset-index-1",
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}},
		}
		mockDS.EXPECT().ListDocuments(gomock.Any(), resource, gomock.Any()).
			Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": "doc-1"}}, TotalCount: new(int64(1))}, nil)

		err := updateResourceForTest(t, rs, resource, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "dataset"},
			SchemaDefinition: []*interfaces.Property{
				{Name: "id", Type: interfaces.DataType_String},
				{Name: "content", Type: interfaces.DataType_Text},
			},
		})

		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	})
	t.Run("returns conflict for stale resource", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, false)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), gomock.Any()).Return(true, nil)
		expectedUpdateTime := int64(42)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), expectedUpdateTime).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, resource *interfaces.Resource, expected int64) (int64, error) {
				assert.Equal(t, expectedUpdateTime, expected)
				assert.Greater(t, resource.UpdateTime, expectedUpdateTime)
				return 0, nil
			})

		err := updateResourceForTest(t, rs, &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "updated"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable}, &interfaces.UpdateResourceRequest{
			EntityMetadata:     interfaces.EntityMetadata{Name: "updated"},
			ExpectedUpdateTime: expectedUpdateTime,
		})

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_UpdateConflict, httpErr.ErrorCode)
	})
	t.Run("returns conflict when no resource is updated", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, false)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), gomock.Any()).Return(true, nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).Return(int64(0), nil)

		err := updateResourceForTest(t, rs, &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "updated"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "updated"},
		})

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_UpdateConflict, httpErr.ErrorCode)
	})
	t.Run("update rejects build relevant change when active build task exists", func(t *testing.T) {
		rs, _, mockPS, _, _, _, mockBTA := newTestService(t)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, params interfaces.BuildTasksQueryParams) ([]*interfaces.BuildTaskSummary, error) {
				if params.ResourceID != "r1" {
					t.Fatalf("expected resource r1, got %q", params.ResourceID)
				}
				return []*interfaces.BuildTaskSummary{{
					ID:         "task-1",
					ResourceID: "r1",
					Status:     interfaces.BuildTaskStatusRunning,
				}}, nil
			})

		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "table",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			SourceIdentifier: "public.orders",
			SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_String}},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "table"},
			SchemaDefinition: []*interfaces.Property{{
				Name:         "id",
				OriginalName: "id",
				Type:         interfaces.DataType_String,
				Features: []interfaces.PropertyFeature{{
					FeatureName: "fulltext",
					FeatureType: interfaces.PropertyFeatureType_Fulltext,
				}},
			}},
		})

		var httpErr *httperrors.HTTPError
		ok := errors.As(err, &httpErr)
		if !ok {
			t.Fatalf("expected HTTPError, got %T", err)
		}
		if httpErr.HTTPCode != http.StatusConflict {
			t.Fatalf("expected 409, got %d", httpErr.HTTPCode)
		}
		if httpErr.ErrorCode != verrors.VegaBackend_BuildTask_HasRunningExecution {
			t.Fatalf("expected %s, got %s", verrors.VegaBackend_BuildTask_HasRunningExecution, httpErr.ErrorCode)
		}
	})
	t.Run("update allows non build relevant change when active build task exists", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
				if got.LocalIndexName != "vega-build-r1-task-1" {
					t.Fatalf("expected LocalIndexName to be preserved, got %q", got.LocalIndexName)
				}
				return 1, nil
			})
		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:          "r1",
				Name:        "table",
				Description: "old",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			LocalIndexName:   "vega-build-r1-task-1",
			LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			SyncMark:         `{"mode":"batch","cursor":[]}`,
			SourceIdentifier: "public.orders",
			SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_String, Features: []interfaces.PropertyFeature{{
				FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword,
				Config: map[string]any{"ignore_above": interfaces.DefaultTextKeywordIgnoreAbove},
			}}}},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{
				Name:        "table",
				Description: "new",
			},
			SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_String, Features: []interfaces.PropertyFeature{{
				FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword,
				Config: map[string]any{"ignore_above": interfaces.DefaultTextKeywordIgnoreAbove},
			}}}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("update marks available local index stale when build relevant fields change", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, params interfaces.BuildTasksQueryParams) ([]*interfaces.BuildTaskSummary, error) {
				if params.ResourceID != "r1" {
					t.Fatalf("expected resource r1, got %q", params.ResourceID)
				}
				return nil, nil
			})
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		var version int64
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
				if got.LocalIndexName != "vega-build-r1-task-1" {
					t.Fatalf("expected LocalIndexName to be preserved, got %q", got.LocalIndexName)
				}
				if len(got.SchemaDefinition) != 1 || len(got.SchemaDefinition[0].Features) != 2 {
					t.Fatalf("expected updated schema features, got %#v", got.SchemaDefinition)
				}
				version = got.UpdateTime
				return 1, nil
			})
		mockRA.EXPECT().UpdateLocalIndexState(
			gomock.Any(), gomock.Not(nil), "r1",
			interfaces.ResourceLocalIndexStatusStale,
			"vega-build-r1-task-1", "", gomock.Any(), gomock.Any(),
		).DoAndReturn(func(_ context.Context, _ *sql.Tx, _, _, _, _ string, expected, updated int64) (bool, error) {
			assert.Positive(t, version)
			assert.Equal(t, version, expected)
			assert.Equal(t, version, updated)
			return true, nil
		})
		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "table",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			LocalIndexName:   "vega-build-r1-task-1",
			SyncMark:         `{"mode":"batch","cursor":[1]}`,
			SourceIdentifier: "public.orders",
			SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_String, Features: []interfaces.PropertyFeature{{
				FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword,
				Config: map[string]any{"ignore_above": interfaces.DefaultTextKeywordIgnoreAbove},
			}}}},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "table"},
			SchemaDefinition: []*interfaces.Property{{
				Name:         "id",
				OriginalName: "id",
				Type:         interfaces.DataType_String,
				Features: []interfaces.PropertyFeature{{
					FeatureName: "fulltext",
					FeatureType: interfaces.PropertyFeatureType_Fulltext,
				}},
			}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("update invalidates a read-only local index when key fields and schema features both change", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).Return(int64(1), nil)
		mockRA.EXPECT().UpdateLocalIndexState(
			gomock.Any(), gomock.Not(nil), "r1",
			interfaces.ResourceLocalIndexStatusStale,
			"vega-build-r1-task-1", "", gomock.Any(), gomock.Any(),
		).Return(true, nil)

		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "table",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			LocalIndexStatus: interfaces.ResourceLocalIndexStatusReadOnly,
			LocalIndexName:   "vega-build-r1-task-1",
			SyncMark:         `{"mode":"batch","cursor":[1]}`,
			SourceIdentifier: "public.orders",
			SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_String, Features: []interfaces.PropertyFeature{{
				FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword,
				Config: map[string]any{"ignore_above": interfaces.DefaultTextKeywordIgnoreAbove},
			}}}},
			IndexConfig: &interfaces.ResourceIndexConfig{
				PrimaryKeyFields: []string{"id"}, IncrementalFields: []string{"id"},
			},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "table"},
			SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_String, Features: []interfaces.PropertyFeature{{
				FeatureName: "fulltext", FeatureType: interfaces.PropertyFeatureType_Fulltext,
			}}}},
			IndexConfig: &interfaces.ResourceIndexConfig{
				PrimaryKeyFields: []string{"id"}, IncrementalFields: nil,
			},
		})
		require.NoError(t, err)
	})
	t.Run("update distinguishes primary keys from incremental keys", func(t *testing.T) {
		for _, tc := range []struct {
			name, status, previousMark, wantStatus string
			primary, incremental                   []string
			writeState                             bool
		}{
			{"new primary key makes a published index read-only even without a checkpoint", "available", "", "readonly", []string{"new_id"}, nil, true},
			{"new incremental key clears the checkpoint while keeping the index writable", "available", "previous", "available", []string{"id"}, []string{"new_id"}, true},
			{"new incremental key cannot make a read-only index writable", "readonly", "", "readonly", []string{"id"}, []string{"new_id"}, false},
			{"changing keys on an unavailable index keeps it unavailable", "unavailable", "", "unavailable", []string{"new_id"}, nil, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rs, ra, ps, _, _, cs, bta := newTestService(t)
				expectResourceServiceTransaction(t, rs, true)
				ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				bta.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
				cs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
				ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).Return(int64(1), nil)
				if tc.writeState {
					ra.EXPECT().UpdateLocalIndexState(gomock.Any(), gomock.Not(nil), "r1",
						tc.wantStatus, "old-index", "", gomock.Any(), gomock.Any()).Return(true, nil)
				}
				resource := &interfaces.Resource{
					EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "table"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable,
					LocalIndexStatus: tc.status, LocalIndexName: "old-index", SyncMark: tc.previousMark,
					SourceIdentifier: "public.orders",
					SchemaDefinition: []*interfaces.Property{
						{Name: "id", Type: interfaces.DataType_Integer}, {Name: "new_id", Type: interfaces.DataType_Integer},
					},
					IndexConfig: &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"id"}},
				}
				err := updateResourceForTest(t, rs, resource, &interfaces.UpdateResourceRequest{
					EntityMetadata: interfaces.EntityMetadata{Name: "table"},
					IndexConfig:    &interfaces.ResourceIndexConfig{PrimaryKeyFields: tc.primary, IncrementalFields: tc.incremental},
				})
				require.NoError(t, err)
				assert.Equal(t, tc.wantStatus, resource.LocalIndexStatus)
				assert.Equal(t, "old-index", resource.LocalIndexName)
				assert.Empty(t, resource.SyncMark)
			})
		}
	})
	t.Run("update rejects index config change when active build task exists", func(t *testing.T) {
		rs, _, mockPS, _, _, _, mockBTA := newTestService(t)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, params interfaces.BuildTasksQueryParams) ([]*interfaces.BuildTaskSummary, error) {
				if params.ResourceID != "r1" {
					t.Fatalf("expected resource r1, got %q", params.ResourceID)
				}
				return []*interfaces.BuildTaskSummary{{
					ID:         "task-1",
					ResourceID: "r1",
					Status:     interfaces.BuildTaskStatusRunning,
				}}, nil
			})

		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "table",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			SourceIdentifier: "public.orders",
			IndexConfig: &interfaces.ResourceIndexConfig{
				PrimaryKeyFields:  []string{"id"},
				IncrementalFields: []string{"id"},
			},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "table"},
			IndexConfig: &interfaces.ResourceIndexConfig{
				PrimaryKeyFields:  []string{"id"},
				IncrementalFields: []string{"updated_at", "id"},
			},
		})

		var httpErr *httperrors.HTTPError
		ok := errors.As(err, &httpErr)
		if !ok {
			t.Fatalf("expected HTTPError, got %T", err)
		}
		if httpErr.HTTPCode != http.StatusConflict {
			t.Fatalf("expected 409, got %d", httpErr.HTTPCode)
		}
		if httpErr.ErrorCode != verrors.VegaBackend_BuildTask_HasRunningExecution {
			t.Fatalf("expected %s, got %s", verrors.VegaBackend_BuildTask_HasRunningExecution, httpErr.ErrorCode)
		}
	})
	t.Run("update clears local index name when index config changes", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
				if got.LocalIndexName != "vega-build-r1-task-1" {
					t.Fatalf("expected LocalIndexName to be preserved, got %q", got.LocalIndexName)
				}
				if got.IndexConfig == nil || len(got.IndexConfig.IncrementalFields) != 2 {
					t.Fatalf("expected updated index config, got %#v", got.IndexConfig)
				}
				return 1, nil
			})
		mockRA.EXPECT().UpdateLocalIndexState(gomock.Any(), gomock.Not(nil), "r1",
			interfaces.ResourceLocalIndexStatusAvailable, "vega-build-r1-task-1", "", gomock.Any(), gomock.Any()).Return(true, nil)
		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "table",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			LocalIndexName:   "vega-build-r1-task-1",
			LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			SyncMark:         `{"mode":"batch","cursor":[]}`,
			SourceIdentifier: "public.orders",
			SchemaDefinition: []*interfaces.Property{
				{Name: "id", Type: interfaces.DataType_Integer},
				{Name: "updated_at", Type: interfaces.DataType_Timestamp},
			},
			IndexConfig: &interfaces.ResourceIndexConfig{
				PrimaryKeyFields:  []string{"id"},
				IncrementalFields: []string{"id"},
			},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "table"},
			IndexConfig: &interfaces.ResourceIndexConfig{
				PrimaryKeyFields:        []string{"id"},
				IncrementalFields:       []string{"updated_at", "id"},
				DefaultFulltextAnalyzer: "ik_max_word",
				DefaultEmbeddingModel:   "embedding",
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("update key fields without a checkpoint does not update local index state", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).Return(int64(1), nil)

		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "table",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			LocalIndexName:   "vega-build-r1-task-1",
			LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			SourceIdentifier: "public.orders",
			SchemaDefinition: []*interfaces.Property{
				{Name: "id", Type: interfaces.DataType_Integer},
				{Name: "updated_at", Type: interfaces.DataType_Timestamp},
			},
			IndexConfig: &interfaces.ResourceIndexConfig{
				PrimaryKeyFields:  []string{"id"},
				IncrementalFields: []string{"id"},
			},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "table"},
			IndexConfig: &interfaces.ResourceIndexConfig{
				PrimaryKeyFields:  []string{"id"},
				IncrementalFields: []string{"updated_at", "id"},
			},
		})

		require.NoError(t, err)
	})
	t.Run("update rejects missing default embedding model ID", func(t *testing.T) {
		rs, _, mockPS, _, _, _, mockBTA := newTestService(t)
		ctrl := gomock.NewController(t)
		mockMFS := vmock.NewMockModelFactoryService(ctrl)
		rs.mfs = mockMFS
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
		mockMFS.EXPECT().GetModelByID(gomock.Any(), "missing-model-id").Return(nil, fmt.Errorf("model not found"))

		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "table",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			SourceIdentifier: "public.orders",
			SchemaDefinition: []*interfaces.Property{
				{
					Name: "title",
					Features: []interfaces.PropertyFeature{
						{FeatureType: interfaces.PropertyFeatureType_Vector, RefProperty: "title"},
					},
				},
			},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "table"},
			IndexConfig: &interfaces.ResourceIndexConfig{
				DefaultEmbeddingModel: "missing-model-id",
			},
		})

		var httpErr *httperrors.HTTPError
		ok := errors.As(err, &httpErr)
		if !ok {
			t.Fatalf("expected HTTPError, got %T", err)
		}
		if httpErr.HTTPCode != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", httpErr.HTTPCode)
		}
		if httpErr.ErrorCode != verrors.VegaBackend_InvalidParameter_RequestBody {
			t.Fatalf("expected %s, got %s", verrors.VegaBackend_InvalidParameter_RequestBody, httpErr.ErrorCode)
		}
	})
	t.Run("update allows unused default embedding model", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		ctrl := gomock.NewController(t)
		mockMFS := vmock.NewMockModelFactoryService(ctrl)
		rs.mfs = mockMFS
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).Return(int64(1), nil)
		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "table",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			SourceIdentifier: "public.orders",
			SchemaDefinition: []*interfaces.Property{
				{
					Name: "title",
					Features: []interfaces.PropertyFeature{
						{FeatureType: interfaces.PropertyFeatureType_Fulltext, RefProperty: "title"},
					},
				},
			},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "table"},
			IndexConfig: &interfaces.ResourceIndexConfig{
				DefaultEmbeddingModel: "missing-model",
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("update allows schema display fields without clearing local index", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
				if got.LocalIndexName != "vega-build-r1-task-1" {
					t.Fatalf("expected LocalIndexName to be preserved, got %q", got.LocalIndexName)
				}
				if got.SchemaDefinition[0].DisplayName != "Order ID" || got.SchemaDefinition[0].Description != "business id" {
					t.Fatalf("schema display fields were not updated: %#v", got.SchemaDefinition[0])
				}
				return 1, nil
			})
		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "table",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			LocalIndexName:   "vega-build-r1-task-1",
			SourceIdentifier: "public.orders",
			SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_String, Features: []interfaces.PropertyFeature{{
				FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword,
				Config: map[string]any{"ignore_above": interfaces.DefaultTextKeywordIgnoreAbove},
			}}}},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "table"},
			SchemaDefinition: []*interfaces.Property{{
				Name:         "id",
				OriginalName: "id",
				DisplayName:  "Order ID",
				Type:         interfaces.DataType_String,
				Description:  "business id",
				Features: []interfaces.PropertyFeature{{
					FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword,
					Config: map[string]any{"ignore_above": interfaces.DefaultTextKeywordIgnoreAbove},
				}},
			}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("update preserves stored resource properties", func(t *testing.T) {
		rs, mockRA, mockPS, _, _, mockCS, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, resource *interfaces.Resource, _ int64) (int64, error) {
				assert.Equal(t, "public.orders", resource.SourceIdentifier)
				assert.Equal(t, map[string]any{"owner": "discovery"}, resource.SourceMetadata)
				assert.Equal(t, "public", resource.Schema)
				assert.Equal(t, interfaces.ResourceStatusActive, resource.Status)
				assert.Equal(t, "cat1", resource.CatalogID)
				assert.Equal(t, interfaces.ResourceCategoryTable, resource.Category)
				assert.True(t, resource.Enabled)
				assert.False(t, resource.Builtin)
				return 1, nil
			})

		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "table",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			Status:           interfaces.ResourceStatusActive,
			Enabled:          true,
			Schema:           "public",
			SourceIdentifier: "public.orders",
			SourceMetadata:   map[string]any{"owner": "discovery"},
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "renamed"},
		})

		require.NoError(t, err)
	})
	t.Run("update rejects schema structure changes", func(t *testing.T) {
		rs, _, mockPS, _, _, _, _ := newTestService(t)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "table",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryTable,
			SourceIdentifier: "public.orders",
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "table"},
			SchemaDefinition: []*interfaces.Property{
				{Name: "id", Type: interfaces.DataType_String},
				{Name: "title", Type: interfaces.DataType_String},
			},
		})

		var httpErr *httperrors.HTTPError
		ok := errors.As(err, &httpErr)
		if !ok {
			t.Fatalf("expected HTTPError, got %T", err)
		}
		if httpErr.HTTPCode != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", httpErr.HTTPCode)
		}
	})
	t.Run("dataset update allows adding properties", func(t *testing.T) {
		rs, mockRA, mockPS, mockDS, _, mockCS, mockBTA := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
		mockDS.EXPECT().ListDocuments(gomock.Any(), gomock.Any(), gomock.Any()).Return(&interfaces.ResourceDataQueryResult{Entries: nil, TotalCount: new(int64(0))}, nil)
		mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		mockDS.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
				if got.LocalIndexName != "vega-build-r1-task-1" {
					t.Fatalf("expected LocalIndexName to be preserved, got %q", got.LocalIndexName)
				}
				if len(got.SchemaDefinition) != 2 || got.SchemaDefinition[1].Name != "title" {
					t.Fatalf("expected added dataset property, got %#v", got.SchemaDefinition)
				}
				return 1, nil
			})
		err := updateResourceForTest(t, rs, &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "r1",
				Name: "dataset",
			},
			CatalogID:        "cat1",
			Category:         interfaces.ResourceCategoryDataset,
			LocalIndexName:   "vega-build-r1-task-1",
			SourceIdentifier: "dataset-r1",
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}},
		}, &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "dataset"},
			SchemaDefinition: []*interfaces.Property{
				{Name: "id", Type: interfaces.DataType_String},
				{Name: "title", Type: interfaces.DataType_Text},
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestResourceServiceSetEnabledAuthorizesIdempotentRequest(t *testing.T) {
	t.Run("API enable and no-op responses omit sensitive values", func(t *testing.T) {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
				rs, ra, ps, _, _, _, _ := newTestService(t)
				req := apiResourceLifecycleRequest()
				req.APIDefinition.Variables = map[string]interfaces.CatalogVariable{"credential": {Value: "ENC:fixture-secret", Sensitive: true}}
				encoded, err := json.Marshal(req.APIDefinition)
				require.NoError(t, err)
				raw := apiResourceLifecycleStored(req, string(encoded))
				ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), []string{interfaces.OPERATION_TYPE_MODIFY}).Return(nil)
				ra.EXPECT().GetByID(gomock.Any(), nil, req.ID).Return(raw, nil)
				if !enabled {
					fixed := time.UnixMilli(raw.UpdateTime)
					t.Cleanup(gomonkey.ApplyFunc(time.Now, func() time.Time { return fixed }).Reset)
					ra.EXPECT().UpdateEnabled(gomock.Any(), req.ID, false, raw.UpdateTime, raw.UpdateTime+1, gomock.Any()).Return(int64(1), nil)
				}
				got, err := rs.SetEnabled(t.Context(), req.ID, enabled)
				require.NoError(t, err)
				assert.Nil(t, got.APIDefinition.Variables["credential"].Value)
				assert.Equal(t, string(encoded), raw.LogicDefinitionStr)
				assert.Empty(t, got.LogicDefinitionStr)
			})
		}
	})
	t.Run("reports conflict if PUT commits after the resource is read", func(t *testing.T) {
		rs, ra, ps, _, _, _, _ := newTestService(t)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Enabled: true, UpdateTime: 42}
		fixed := time.UnixMilli(42)
		t.Cleanup(gomonkey.ApplyFunc(time.Now, func() time.Time { return fixed }).Reset)
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), []string{interfaces.OPERATION_TYPE_MODIFY}).Return(nil)
		ra.EXPECT().GetByID(gomock.Any(), nil, resource.ID).Return(resource, nil)
		ra.EXPECT().UpdateEnabled(gomock.Any(), resource.ID, false, int64(42), int64(43), gomock.Any()).Return(int64(0), nil)

		got, err := rs.SetEnabled(t.Context(), resource.ID, false)
		failure := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_UpdateConflict)
		assert.Equal(t, http.StatusConflict, failure.HTTPCode)
		assert.Nil(t, got)
	})
	rs, mockRA, mockPS, _, _, _, _ := newTestService(t)
	resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Enabled: true}
	mockPS.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
		Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
		ID:   "r1",
	}, []string{interfaces.OPERATION_TYPE_MODIFY}).Return(nil)
	mockRA.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(resource, nil)

	got, err := rs.SetEnabled(context.Background(), "r1", true)

	require.NoError(t, err)
	assert.Same(t, resource, got)
}

func TestResourceServiceSetEnabledDoesNotQueryWhenPermissionDenied(t *testing.T) {
	rs, _, mockPS, _, _, _, _ := newTestService(t)
	permissionErr := httperrors.NewHTTPError(context.Background(), http.StatusForbidden, httperrors.PublicError_Forbidden)
	mockPS.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
		Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
		ID:   "r1",
	}, []string{interfaces.OPERATION_TYPE_MODIFY}).Return(permissionErr)

	resource, err := rs.SetEnabled(context.Background(), "r1", true)

	assert.Nil(t, resource)
	assert.ErrorIs(t, err, permissionErr)
}

func TestResourceServiceListAuthResourcesDoesNotFilterByPermission(t *testing.T) {
	ctrl := gomock.NewController(t)
	ra := vmock.NewMockResourceAccess(ctrl)
	rs := &resourceService{ra: ra}
	params := interfaces.AuthResourceQueryParams{
		PaginationQueryParams: interfaces.PaginationQueryParams{Offset: 2, Limit: 1},
	}
	want := []*interfaces.AuthResourceEntry{{ID: "resource-1", Name: "Resource One"}}
	ra.EXPECT().ListAuthResourceEntries(gomock.Any(), params).Return(want, int64(3), nil)

	got, total, err := rs.ListAuthResourceEntries(context.Background(), params)

	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	assert.Equal(t, want, got)
}

func TestResourceServiceListAuthResourcesIncludesInternalForBuiltinAdmin(t *testing.T) {
	ctrl := gomock.NewController(t)
	ra := vmock.NewMockResourceAccess(ctrl)
	rs := &resourceService{ra: ra}
	ra.EXPECT().ListAuthResourceEntries(gomock.Any(), interfaces.AuthResourceQueryParams{IncludeBuiltin: true}).
		Return([]*interfaces.AuthResourceEntry{}, int64(3), nil)
	ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: interfaces.ADMIN_ACCOUNT_ID})

	entries, total, err := rs.ListAuthResourceEntries(ctx, interfaces.AuthResourceQueryParams{})

	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.Equal(t, int64(3), total)
}

// 删资源时任务在运行中：级联拒绝，资源不删。
func newResourcePermissionTestService(t *testing.T) (
	*resourceService, *vmock.MockResourceAccess, *vmock.MockPermissionService, *vmock.MockUserMgmtService) {
	ctrl := gomock.NewController(t)
	ra := vmock.NewMockResourceAccess(ctrl)
	ps := vmock.NewMockPermissionService(ctrl)
	ums := vmock.NewMockUserMgmtService(ctrl)
	rs := &resourceService{ra: ra, ps: ps, ums: ums}
	return rs, ra, ps, ums
}

func TestResourceServicePopulateResourceRowCounts(t *testing.T) {
	for _, includeCount := range []bool{true, false} {
		t.Run(fmt.Sprintf("include_count_%t", includeCount), func(t *testing.T) {
			rs, _, _, ds, _, _, _ := newTestService(t)
			staleTime, zero, legacyCount := int64(100), int64(0), int64(42)
			table := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, RowCount: &zero, RowCountTime: &staleTime, SourceMetadata: map[string]any{
				"properties": map[string]any{"row_count": 888, "estimated_row_count": 12, "row_count_time": 777},
			}}
			legacy := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, RowCount: &legacyCount, SourceMetadata: map[string]any{
				"properties": map[string]any{"row_count": 42},
			}}
			dataset := &interfaces.Resource{Category: interfaces.ResourceCategoryDataset, RowCountTime: &staleTime, SourceMetadata: table.SourceMetadata}
			if includeCount {
				ds.EXPECT().CountDocuments(gomock.Any(), dataset).Return(int64(0), nil)
			}
			before := time.Now().UnixMilli()
			rs.populateResourceRowCounts(context.Background(), []*interfaces.Resource{table, legacy, dataset}, includeCount)
			after := time.Now().UnixMilli()
			assert.Nil(t, legacy.RowCountTime)
			assert.Nil(t, dataset.EstimatedRowCount)
			if includeCount {
				require.NotNil(t, table.RowCountTime)
				assert.Equal(t, staleTime, *table.RowCountTime)
				require.NotNil(t, table.RowCount)
				assert.Zero(t, *table.RowCount)
				require.NotNil(t, table.EstimatedRowCount)
				assert.Equal(t, int64(12), *table.EstimatedRowCount)
				require.NotNil(t, legacy.RowCount)
				assert.Equal(t, int64(42), *legacy.RowCount)
				require.NotNil(t, dataset.RowCount)
				assert.Zero(t, *dataset.RowCount)
				require.NotNil(t, dataset.RowCountTime)
				assert.GreaterOrEqual(t, *dataset.RowCountTime, before)
				assert.LessOrEqual(t, *dataset.RowCountTime, after)
				assert.Equal(t, 777, dataset.SourceMetadata["properties"].(map[string]any)["row_count_time"])
			} else {
				assert.Nil(t, dataset.RowCountTime)
				for _, resource := range []*interfaces.Resource{table, legacy, dataset} {
					assert.Nil(t, resource.RowCount)
					assert.Nil(t, resource.EstimatedRowCount)
					assert.Nil(t, resource.RowCountTime)
				}
			}
		})
	}
}

func TestResourceServiceInternalUpdateRowCount(t *testing.T) {
	for _, scenario := range []string{"atomic merge", "logical view", "dataset", "unknown category", "nil metadata", "missing properties", "invalid properties", "resource changed or deleted", "write failure"} {
		t.Run(scenario, func(t *testing.T) {
			ra := vmock.NewMockResourceAccess(gomock.NewController(t))
			rs := &resourceService{ra: ra}
			source := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "res"}, CatalogID: "cat", Category: interfaces.ResourceCategoryTable, SourceIdentifier: "app.orders", UpdateTime: 10, LastDiscoverTime: 5, Updater: interfaces.AccountInfo{ID: "user"}, SourceMetadata: map[string]any{
				"properties": map[string]any{"estimated_row_count": int64(99), "row_count": int64(40), "row_count_time": int64(100)}, "custom": "keep",
			}}
			switch scenario {
			case "logical view":
				source.Category = interfaces.ResourceCategoryLogicalView
			case "dataset":
				source.Category = interfaces.ResourceCategoryDataset
			case "unknown category":
				source.Category = "unknown"
			case "nil metadata":
				source.SourceMetadata = nil
			case "missing properties":
				delete(source.SourceMetadata, "properties")
			case "invalid properties":
				source.SourceMetadata["properties"] = "invalid"
			}
			beforeMetadata, marshalErr := json.Marshal(source.SourceMetadata)
			require.NoError(t, marshalErr)
			ra.EXPECT().UpdateRowCount(gomock.Any(), nil, gomock.Any(), int64(10)).DoAndReturn(func(_ context.Context, _ *sql.Tx, res *interfaces.Resource, _ int64) (int64, error) {
				assert.Same(t, source, res)
				props, _ := res.SourceMetadata["properties"].(map[string]any)
				assert.Equal(t, int64(0), *res.RowCount)
				assert.Equal(t, int64(1234), *res.RowCountTime)
				if scenario != "nil metadata" {
					assert.Equal(t, "keep", res.SourceMetadata["custom"])
				}
				if scenario != "nil metadata" && scenario != "missing properties" && scenario != "invalid properties" {
					assert.Equal(t, int64(99), props["estimated_row_count"])
				}
				assert.Equal(t, int64(5), res.LastDiscoverTime)
				assert.Equal(t, interfaces.AccountInfo{ID: "user"}, res.Updater)
				assert.Equal(t, "cat", res.CatalogID)
				assert.Equal(t, "app.orders", res.SourceIdentifier)
				assert.Equal(t, int64(10), res.UpdateTime)
				switch scenario {
				case "resource changed or deleted":
					return 0, nil
				case "write failure":
					return 0, errors.New("write failed")
				default:
					return 1, nil
				}
			})
			err := rs.InternalUpdateRowCount(context.Background(), nil, source, 0, 1234)
			switch scenario {
			case "resource changed or deleted":
				httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_UpdateConflict)
				assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
			case "write failure":
				require.ErrorContains(t, err, strings.Split(scenario, " ")[0]+" failed")
			default:
				require.NoError(t, err)
			}
			assert.Equal(t, int64(0), *source.RowCount)
			assert.Equal(t, int64(1234), *source.RowCountTime)
			afterMetadata, marshalErr := json.Marshal(source.SourceMetadata)
			require.NoError(t, marshalErr)
			assert.Equal(t, string(beforeMetadata), string(afterMetadata))
			assert.Equal(t, int64(10), source.UpdateTime)
		})
	}
	t.Run("invalid input", func(t *testing.T) {
		rs := &resourceService{}
		for _, tt := range []struct {
			source           *interfaces.Resource
			count, timestamp int64
		}{
			{nil, 0, 1}, {&interfaces.Resource{Category: interfaces.ResourceCategoryTable}, -1, 1},
			{&interfaces.Resource{Category: interfaces.ResourceCategoryTable}, 0, 0},
		} {
			err := rs.InternalUpdateRowCount(context.Background(), nil, tt.source, tt.count, tt.timestamp)
			httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		}
	})
}

func TestResourceServiceDiscoveryDoesNotSaveStatistics(t *testing.T) {
	rs, ra, _, _, _, _, _ := newTestService(t)
	expectResourceServiceTransaction(t, rs, true)
	count, timestamp := int64(0), int64(1234)
	resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, UpdateTime: 43, RowCount: &count, RowCountTime: &timestamp,
		SchemaDefinition: []*interfaces.Property{{Name: "id"}}}
	current := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, UpdateTime: 42, SchemaDefinition: resource.SchemaDefinition}
	ra.EXPECT().GetByID(gomock.Any(), gomock.Not(gomock.Nil()), "r1").Return(current, nil)
	ra.EXPECT().UpdateDiscoveryMetadata(gomock.Any(), gomock.Not(gomock.Nil()), resource, int64(42)).Return(int64(1), nil)
	require.NoError(t, rs.InternalUpdateDiscoveryMetadata(context.Background(), nil, resource, 42))
}

func TestResolvePublicPropertyNames(t *testing.T) {
	t.Run("keeps original paths and lengths", func(t *testing.T) {
		longPath := strings.Repeat("path.", 80) + "name"
		originals := []string{"_source_record", "source_record", "measurements.cpu.number", longPath}
		saved := map[string]*interfaces.Property{"_source_record": {Name: "source_record", OriginalName: "_source_record"}}
		assert.Equal(t, map[string]string{
			"_source_record":          "_source_record",
			"source_record":           "source_record",
			"measurements.cpu.number": "measurements.cpu.number",
			longPath:                  longPath,
		},
			ResolvePublicPropertyNames(originals, saved))
	})

	t.Run("reserves generated aliases without changing other source names", func(t *testing.T) {
		originals := []string{"_id", "_score", "field_score", "metric", "order._id", "field_id"}
		saved := map[string]*interfaces.Property{"metric": {Name: "metric", OriginalName: "metric"}}
		assert.Equal(t, map[string]string{
			"_id":         "field_id_2",
			"_score":      "field_score_2",
			"field_score": "field_score",
			"metric":      "metric",
			"order._id":   "order._id",
			"field_id":    "field_id",
		},
			ResolvePublicPropertyNames(originals, saved))
	})

	t.Run("ignores a saved name that is outside the discovery rules", func(t *testing.T) {
		originals := []string{"source", "old-alias"}
		saved := map[string]*interfaces.Property{"source": {Name: "old-alias", OriginalName: "source"}}
		assert.Equal(t, map[string]string{"source": "source", "old-alias": "old-alias"},
			ResolvePublicPropertyNames(originals, saved))
	})

	t.Run("keeps dotted original names as literal keys", func(t *testing.T) {
		originals := []string{"summary", "address.city"}
		saved := map[string]*interfaces.Property{"summary": {Name: "address", OriginalName: "summary"}}
		assert.Equal(t, map[string]string{"summary": "summary", "address.city": "address.city"},
			ResolvePublicPropertyNames(originals, saved))
	})
}

func TestResolveIndexPublicPropertyNames(t *testing.T) {
	t.Run("keeps original paths when an object conflicts with a saved system name", func(t *testing.T) {
		originals := []string{"_score", "field_score.city", "field_score_2"}
		saved := map[string]*interfaces.Property{
			"_score": {Name: "field_score", OriginalName: "_score"},
		}
		assert.Equal(t, map[string]string{
			"_score": "field_score_3", "field_score.city": "field_score.city", "field_score_2": "field_score_2",
		}, ResolveIndexPublicPropertyNames(originals, saved, nil))
	})
}

func TestResourceServiceInternalUpdateDiscoveryMetadata(t *testing.T) {
	t.Run("index refresh preserves the active keyword subfield", func(t *testing.T) {
		rs, ra, _, _, _, _, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		current := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "source-index"}, Category: interfaces.ResourceCategoryIndex,
			UpdateTime: 42, SchemaDefinition: nativeIndexFeatureTestSchema(),
		}
		refreshed := *current
		refreshed.SchemaDefinition = nativeIndexFeatureTestSchema()
		field := refreshed.SchemaDefinition[0]
		raw, folded, search := field.Features[0], field.Features[1], field.Features[2]
		folded.Config["ignore_above"] = 512
		added := interfaces.PropertyFeature{
			FeatureName: "exact", FeatureType: interfaces.PropertyFeatureType_Keyword, IsNative: true,
		}
		field.Features = []interfaces.PropertyFeature{added, folded, raw, search}

		ra.EXPECT().GetByID(gomock.Any(), gomock.Not(nil), current.ID).Return(current, nil)
		ra.EXPECT().UpdateDiscoveryMetadata(gomock.Any(), gomock.Not(nil), &refreshed, int64(42)).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
				assert.Equal(t, []interfaces.PropertyFeature{raw, folded, search, added}, got.SchemaDefinition[0].Features)
				return 1, nil
			})

		require.NoError(t, rs.InternalUpdateDiscoveryMetadata(t.Context(), nil, &refreshed, 42))
	})

	for _, tc := range []struct {
		label, savedOriginalName string
	}{
		{"matches the saved binding", "filename"},
		{"repairs the empty saved binding", ""},
	} {
		t.Run("fileset "+tc.label, func(t *testing.T) {
			rs, ra, _, _, _, _, _ := newTestService(t)
			expectResourceServiceTransaction(t, rs, true)
			current := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "fileset-1"}, Category: interfaces.ResourceCategoryFileset, UpdateTime: 42,
				SchemaDefinition: []*interfaces.Property{
					{Name: "filename", OriginalName: tc.savedOriginalName, Type: interfaces.DataType_String, Filterable: new(false)},
				},
			}
			refreshed := *current
			refreshed.SchemaDefinition = []*interfaces.Property{
				{Name: "filename", OriginalName: "filename", Type: interfaces.DataType_String, Filterable: new(true)},
			}
			ra.EXPECT().GetByID(gomock.Any(), gomock.Not(nil), current.ID).Return(current, nil)
			ra.EXPECT().UpdateDiscoveryMetadata(gomock.Any(), gomock.Not(nil), &refreshed, int64(42)).
				DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
					assert.Equal(t, "filename", got.SchemaDefinition[0].OriginalName)
					assert.False(t, *got.SchemaDefinition[0].Filterable)
					return 1, nil
				})

			require.NoError(t, rs.InternalUpdateDiscoveryMetadata(t.Context(), nil, &refreshed, 42))
		})
	}

	t.Run("refresh disables filtering for a field that becomes other", func(t *testing.T) {
		rs, ra, _, _, _, _, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		current := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "table"}, Category: interfaces.ResourceCategoryTable, UpdateTime: 42,
			SchemaDefinition: []*interfaces.Property{
				{Name: "value", OriginalName: "value", Type: interfaces.DataType_String, Filterable: new(true)},
				{Name: "label", OriginalName: "label", Type: interfaces.DataType_String, Filterable: new(false)},
			},
		}
		refreshed := *current
		refreshed.SchemaDefinition = []*interfaces.Property{
			{Name: "value", OriginalName: "value", Type: interfaces.DataType_Other, Filterable: new(false)},
			{Name: "label", OriginalName: "label", Type: interfaces.DataType_String, Filterable: new(true)},
		}
		ra.EXPECT().GetByID(gomock.Any(), gomock.Not(nil), current.ID).Return(current, nil)
		ra.EXPECT().UpdateDiscoveryMetadata(gomock.Any(), gomock.Not(nil), &refreshed, int64(42)).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
				require.NotNil(t, got.SchemaDefinition[0].Filterable)
				assert.False(t, *got.SchemaDefinition[0].Filterable)
				assert.False(t, *got.SchemaDefinition[1].Filterable)
				return 1, nil
			})

		require.NoError(t, rs.InternalUpdateDiscoveryMetadata(t.Context(), nil, &refreshed, 42))
		assert.True(t, *current.SchemaDefinition[0].Filterable)
	})

	t.Run("rename preserves filterability and stale key configuration", func(t *testing.T) {
		rs, ra, _, _, _, _, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		current := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: interfaces.ResourceCategoryTable, UpdateTime: 42,
			LocalIndexName: "index-r1", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			IndexConfig: &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"_id"}},
			SchemaDefinition: []*interfaces.Property{
				{Name: "_id", OriginalName: "_id", Type: interfaces.DataType_Integer, Filterable: new(false)},
			},
		}
		refreshed := *current
		refreshed.SchemaDefinition = []*interfaces.Property{
			{Name: "field_id", OriginalName: "_id", Type: interfaces.DataType_Integer, Filterable: new(true)},
		}
		ra.EXPECT().GetByID(gomock.Any(), gomock.Not(nil), current.ID).Return(current, nil)
		ra.EXPECT().UpdateDiscoveryMetadata(gomock.Any(), gomock.Not(nil), &refreshed, int64(42)).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
				assert.False(t, *got.SchemaDefinition[0].Filterable)
				assert.Equal(t, []string{"_id"}, got.IndexConfig.PrimaryKeyFields)
				return 1, nil
			})
		ra.EXPECT().UpdateLocalIndexState(gomock.Any(), gomock.Not(nil), current.ID, interfaces.ResourceLocalIndexStatusStale,
			current.LocalIndexName, "", int64(43), int64(43)).Return(true, nil)

		require.NoError(t, rs.InternalUpdateDiscoveryMetadata(t.Context(), nil, &refreshed, 42))
		assert.Equal(t, interfaces.ResourceLocalIndexStatusStale, refreshed.LocalIndexStatus)
	})
	t.Run("discovery based on a superseded version cannot invalidate a newly published index", func(t *testing.T) {
		rs, ra, _, _, _, _, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, false)
		current := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, UpdateTime: 42, LocalIndexName: "old-index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
		}
		refreshed := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: current.ID}, UpdateTime: 42, LocalIndexName: current.LocalIndexName, LocalIndexStatus: current.LocalIndexStatus,
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}},
		}
		gomock.InOrder(
			ra.EXPECT().GetByID(gomock.Any(), gomock.Not(nil), current.ID).Return(current, nil),
			// A full build advances the version after the discovery read.
			ra.EXPECT().UpdateDiscoveryMetadata(gomock.Any(), gomock.Not(nil), refreshed, current.UpdateTime).Return(int64(0), nil),
		)

		err := rs.InternalUpdateDiscoveryMetadata(t.Context(), nil, refreshed, current.UpdateTime)

		failure := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_UpdateConflict)
		assert.Equal(t, http.StatusConflict, failure.HTTPCode)
		assert.Equal(t, int64(43), refreshed.UpdateTime)
	})

	t.Run("API resources are not updated by discovery", func(t *testing.T) {
		rs, ra, _, _, _, _, _ := newTestService(t)
		ra.EXPECT().GetByID(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		ra.EXPECT().UpdateDiscoveryMetadata(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		err := rs.InternalUpdateDiscoveryMetadata(t.Context(), &sql.Tx{}, &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api"}, Category: interfaces.ResourceCategoryAPI}, 42)
		failure := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter)
		assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
	})

	t.Run("fresh scan repairs unreadable previous metadata and invalidates uncertain indexes", func(t *testing.T) {
		for _, raw := range []struct {
			name  string
			value any
		}{
			{"invalid shape", "corrupt-old-columns"}, {"explicit null", nil},
			{"typed nil", []interfaces.TableColumnMeta(nil)}, {"JSON null", json.RawMessage("null")},
		} {
			for _, status := range []string{interfaces.ResourceLocalIndexStatusUnavailable, interfaces.ResourceLocalIndexStatusAvailable, interfaces.ResourceLocalIndexStatusReadOnly} {
				readable := status != interfaces.ResourceLocalIndexStatusUnavailable
				for _, owned := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/status=%s/owned=%t", raw.name, status, owned), func(t *testing.T) {
						service, access, _, _, _, _, _ := newTestService(t)
						var tx *sql.Tx
						var txMatcher any
						if owned {
							expectResourceServiceTransaction(t, service, true)
							txMatcher = gomock.Not(nil)
						} else {
							tx = &sql.Tx{}
							txMatcher = tx
						}
						current := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: interfaces.ResourceCategoryTable, LocalIndexStatus: status, LocalIndexName: "index-r1", SyncMark: "old-checkpoint",
							SourceMetadata: map[string]any{"columns": raw.value}, SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", OriginalType: "int", Type: interfaces.DataType_Integer, Filterable: new(false)}},
						}
						refreshed := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: interfaces.ResourceCategoryTable, LocalIndexStatus: status, LocalIndexName: "index-r1", SyncMark: "old-checkpoint",
							SourceMetadata: map[string]any{"columns": []interfaces.TableColumnMeta{{Name: "id", Type: "int", Filterable: new(true)}}}, SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", OriginalType: "int", Type: interfaces.DataType_Integer, Filterable: new(true)}},
						}
						access.EXPECT().GetByID(gomock.Any(), txMatcher, "r1").Return(current, nil)
						access.EXPECT().UpdateDiscoveryMetadata(gomock.Any(), txMatcher, refreshed, int64(42)).DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
							assert.Same(t, current.SchemaDefinition[0].Filterable, got.SchemaDefinition[0].Filterable)
							assert.False(t, *got.SchemaDefinition[0].Filterable, "a scan must preserve an explicit user flag")
							columns, ok := got.SourceMetadata["columns"].([]interfaces.TableColumnMeta)
							require.True(t, ok)
							require.Len(t, columns, 1)
							assert.Equal(t, "int", columns[0].Type)
							return 1, nil
						})
						if readable {
							access.EXPECT().UpdateLocalIndexState(gomock.Any(), txMatcher, "r1",
								interfaces.ResourceLocalIndexStatusStale, "index-r1", "", int64(43), int64(43)).Return(true, nil)
						}
						require.NoError(t, service.InternalUpdateDiscoveryMetadata(t.Context(), tx, refreshed, 42))
						if readable {
							assert.Equal(t, interfaces.ResourceLocalIndexStatusStale, refreshed.LocalIndexStatus)
							assert.Empty(t, refreshed.SyncMark)
						} else {
							assert.Equal(t, status, refreshed.LocalIndexStatus)
							assert.Equal(t, "old-checkpoint", refreshed.SyncMark)
						}
						assert.Equal(t, "index-r1", refreshed.LocalIndexName)
						assert.Equal(t, raw.value, current.SourceMetadata["columns"], "do not fabricate a comparable old contract")
					})
				}
			}
		}
	})
	t.Run("invalid fresh metadata is never written even when previous metadata is corrupt", func(t *testing.T) {
		for _, oldCorrupt := range []bool{false, true} {
			t.Run(fmt.Sprintf("old corrupt %t", oldCorrupt), func(t *testing.T) {
				service, access, _, _, _, _, _ := newTestService(t)
				expectResourceServiceTransaction(t, service, false)
				current := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, LocalIndexName: "index-r1",
					SourceMetadata: map[string]any{"columns": []interfaces.TableColumnMeta{{Name: "id", Type: "int"}}}, SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalType: "int", Type: interfaces.DataType_Integer}},
				}
				if oldCorrupt {
					current.SourceMetadata["columns"] = "old-corrupt"
				}
				refreshed := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, LocalIndexStatus: current.LocalIndexStatus, LocalIndexName: current.LocalIndexName,
					SourceMetadata: map[string]any{"columns": "new-corrupt"}, SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalType: "int", Type: interfaces.DataType_Integer}},
				}
				access.EXPECT().GetByID(gomock.Any(), gomock.Not(nil), "r1").Return(current, nil)
				err := service.InternalUpdateDiscoveryMetadata(t.Context(), nil, refreshed, 42)
				require.Error(t, err)
				assert.Equal(t, interfaces.ResourceLocalIndexStatusAvailable, refreshed.LocalIndexStatus)
				assert.Equal(t, "index-r1", refreshed.LocalIndexName)
			})
		}
	})
	t.Run("uncertain index state failure rolls back the repaired metadata", func(t *testing.T) {
		service, access, _, _, _, _, _ := newTestService(t)
		expectResourceServiceTransaction(t, service, false)
		current := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, LocalIndexName: "index-r1", SourceMetadata: map[string]any{"columns": "old-corrupt"}, SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}}}
		refreshed := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SourceMetadata: map[string]any{"columns": []interfaces.TableColumnMeta{{Name: "id", Type: "int"}}}, SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}}}
		access.EXPECT().GetByID(gomock.Any(), gomock.Not(nil), "r1").Return(current, nil)
		access.EXPECT().UpdateDiscoveryMetadata(gomock.Any(), gomock.Not(nil), refreshed, int64(42)).Return(int64(1), nil)
		access.EXPECT().UpdateLocalIndexState(gomock.Any(), gomock.Not(nil), "r1",
			interfaces.ResourceLocalIndexStatusStale, "index-r1", "", int64(43), int64(43)).Return(false, errors.New("state write failed"))
		err := service.InternalUpdateDiscoveryMetadata(t.Context(), nil, refreshed, 42)
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InternalError_UpdateFailed)
		assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
	})
	for _, addFields := range []bool{false, true} {
		t.Run(fmt.Sprintf("add fields %t", addFields), func(t *testing.T) {
			rs, ra, _, _, _, _, _ := newTestService(t)
			allowed, disabled := true, false
			current := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: interfaces.ResourceCategoryTable,
				UpdateTime: 42, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
				LocalIndexName: "index-r1", SyncMark: "checkpoint",
				SchemaDefinition: []*interfaces.Property{
					{Name: "disabled", OriginalName: "disabled", Type: interfaces.DataType_Integer, Filterable: &disabled},
					{Name: "explicit", OriginalName: "explicit", Type: interfaces.DataType_Binary, Filterable: &allowed},
					{Name: "legacy", OriginalName: "legacy", Type: interfaces.DataType_Boolean},
				},
			}
			refreshed := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: current.Category, UpdateTime: 43,
				LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, LocalIndexName: "index-r1", SyncMark: "checkpoint",
				SchemaDefinition: []*interfaces.Property{
					{Name: "disabled", OriginalName: "disabled", Type: interfaces.DataType_Integer, Filterable: &allowed},
					{Name: "explicit", OriginalName: "explicit", Type: interfaces.DataType_Binary, Filterable: &disabled},
					{Name: "legacy", OriginalName: "legacy", Type: interfaces.DataType_Boolean, Filterable: &allowed},
				},
			}
			if addFields {
				refreshed.SchemaDefinition = append(refreshed.SchemaDefinition,
					&interfaces.Property{Name: "new_number", OriginalName: "new_number", Type: interfaces.DataType_Integer},
					&interfaces.Property{Name: "new_unknown", OriginalName: "new_unknown", Type: "future_type"},
				)
			}
			tx := &sql.Tx{}
			ra.EXPECT().GetByID(gomock.Any(), tx, "r1").Return(current, nil)
			ra.EXPECT().UpdateDiscoveryMetadata(gomock.Any(), tx, refreshed, int64(42)).DoAndReturn(
				func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
					for i, expected := range []bool{false, true, true} {
						require.NotNil(t, got.SchemaDefinition[i].Filterable)
						assert.Equal(t, expected, *got.SchemaDefinition[i].Filterable)
					}
					if addFields {
						require.NotNil(t, got.SchemaDefinition[3].Filterable)
						require.NotNil(t, got.SchemaDefinition[4].Filterable)
						assert.True(t, *got.SchemaDefinition[3].Filterable)
						assert.False(t, *got.SchemaDefinition[4].Filterable)
					}
					return 1, nil
				})
			if addFields {
				ra.EXPECT().UpdateLocalIndexState(gomock.Any(), tx, "r1",
					interfaces.ResourceLocalIndexStatusStale, "index-r1", "", int64(43), int64(43)).Return(true, nil)
			}
			require.NoError(t, rs.InternalUpdateDiscoveryMetadata(t.Context(), tx, refreshed, 42))
			if addFields {
				assert.Equal(t, interfaces.ResourceLocalIndexStatusStale, refreshed.LocalIndexStatus)
			} else {
				assert.Equal(t, interfaces.ResourceLocalIndexStatusAvailable, refreshed.LocalIndexStatus)
				assert.Equal(t, "checkpoint", refreshed.SyncMark)
			}
		})
	}
}

func TestResourceServiceRowCountReusesCallerTransaction(t *testing.T) {
	for _, scenario := range []string{"success", "write failure", "conflict"} {
		t.Run(scenario, func(t *testing.T) {
			rs, ra, _, _, _, _, _ := newTestService(t)
			tx := &sql.Tx{}
			source := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, UpdateTime: 43}
			rows := int64(1)
			var writeErr error
			if scenario == "write failure" {
				writeErr = errors.New("write failed")
			}
			if scenario == "conflict" {
				rows = 0
			}
			ra.EXPECT().UpdateRowCount(gomock.Any(), tx, source, int64(43)).Return(rows, writeErr)
			err := rs.InternalUpdateRowCount(context.Background(), tx, source, 0, 1234)
			if scenario == "success" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestApplyMutableSchemaFields(t *testing.T) {
	for _, attributes := range []map[string]any{nil, {"enabled": true}, {"enabled": false}} {
		t.Run(fmt.Sprintf("existing attributes %v", attributes), func(t *testing.T) {
			originalEnabled := attributes["enabled"]
			existing := &interfaces.Property{Name: "payload", OriginalName: "payload", Type: interfaces.DataType_Json, Attributes: attributes}
			requested := []*interfaces.Property{
				{Name: "payload", OriginalName: "payload", Type: interfaces.DataType_Json, DisplayName: "Updated", Attributes: map[string]any{"enabled": originalEnabled != true}},
				{Name: "new_payload", OriginalName: "new_payload", Type: interfaces.DataType_Json, Attributes: map[string]any{"enabled": true, "source": "jsonb"}},
				{Name: "new_without_attributes", OriginalName: "new_without_attributes", Type: interfaces.DataType_Json},
			}
			got := applyMutableSchemaFields([]*interfaces.Property{existing}, requested, interfaces.ResourceCategoryDataset)
			require.Len(t, got, 3)
			assert.Equal(t, attributes, got[0].Attributes)
			assert.Equal(t, originalEnabled, got[0].Attributes["enabled"])
			assert.Equal(t, "Updated", got[0].DisplayName)
			assert.Equal(t, map[string]any{"enabled": false, "source": "jsonb"}, got[1].Attributes)
			assert.Equal(t, map[string]any{"enabled": false}, got[2].Attributes)
		})
	}
	t.Run("table updates cannot add properties", func(t *testing.T) {
		got := applyMutableSchemaFields(nil, []*interfaces.Property{{Name: "payload", OriginalName: "payload", Type: interfaces.DataType_Json}}, interfaces.ResourceCategoryTable)
		assert.Empty(t, got)
	})
}

// The source field names test is licensed under the OpenBKN License.
// See LICENSE-OPENBKN.txt in the project root.

func TestValidateMutableSchemaUpdateSourceFieldNames(t *testing.T) {
	t.Run("keeps system names when discovery added a conflicting original name", func(t *testing.T) {
		stored := []*interfaces.Property{
			{Name: "field_score", OriginalName: "_score"},
			{Name: "field_score_2", OriginalName: "field_score"},
		}
		requested := []*interfaces.Property{
			{Name: "field_score", OriginalName: "_score", DisplayName: "Score"},
			{Name: "field_score_2", OriginalName: "field_score"},
		}
		res := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, SchemaDefinition: stored}
		changed, err := validateMutableSchemaUpdate(t.Context(), res, requested)
		require.NoError(t, err)
		assert.False(t, changed)
	})

	longRawName := strings.Repeat("x", interfaces.MaxLength_PropertyName+1)
	for _, tc := range []struct {
		label     string
		current   interfaces.Property
		requested interfaces.Property
		category  string
		changed   bool
		allowed   bool
	}{
		{label: "raw Unicode path", current: interfaces.Property{Name: "源.键", OriginalName: "源.键"}, requested: interfaces.Property{Name: "源.键", OriginalName: "源.键"}, category: interfaces.ResourceCategoryTable, allowed: true},
		{label: "long raw path", current: interfaces.Property{Name: longRawName, OriginalName: longRawName}, requested: interfaces.Property{Name: longRawName, OriginalName: longRawName}, category: interfaces.ResourceCategoryTable, allowed: true},
		{label: "Table reserved public name requires rediscovery", current: interfaces.Property{Name: "_score", OriginalName: "_score"}, requested: interfaces.Property{Name: "field_score", OriginalName: "_score"}, category: interfaces.ResourceCategoryTable},
		{label: "Index field name cannot change", current: interfaces.Property{Name: "payload.id", OriginalName: "payload.id"}, requested: interfaces.Property{Name: "source_id", OriginalName: "payload.id"}, category: interfaces.ResourceCategoryIndex},
		{label: "Index rejects a saved name outside the discovery rules", current: interfaces.Property{Name: "source-id", OriginalName: "payload.id"}, requested: interfaces.Property{Name: "source-id", OriginalName: "payload.id", DisplayName: "Source ID"}, category: interfaces.ResourceCategoryIndex},
		{label: "Table rejects a saved name outside the discovery rules", current: interfaces.Property{Name: "source-id", OriginalName: "id"}, requested: interfaces.Property{Name: "source-id", OriginalName: "id", DisplayName: "Source ID"}, category: interfaces.ResourceCategoryTable},
		{label: "index alias cannot cover the parent of its only source field", current: interfaces.Property{Name: "payload.id", OriginalName: "payload.id"}, requested: interfaces.Property{Name: "payload", OriginalName: "payload.id"}, category: interfaces.ResourceCategoryIndex},
		{label: "stored field requires original name", current: interfaces.Property{Name: "_id"}, requested: interfaces.Property{Name: "field_id", OriginalName: "_id"}, category: interfaces.ResourceCategoryTable},
		{label: "legacy origin required for alias", current: interfaces.Property{Name: "_id"}, requested: interfaces.Property{Name: "field_id"}, category: interfaces.ResourceCategoryTable},
		{label: "cannot change raw binding", current: interfaces.Property{Name: "id", OriginalName: "col"}, requested: interfaces.Property{Name: "alias", OriginalName: "id"}, category: interfaces.ResourceCategoryTable},
		{label: "request requires original name", current: interfaces.Property{Name: "id", OriginalName: "id"}, requested: interfaces.Property{Name: "id"}, category: interfaces.ResourceCategoryTable},
		{label: "column binding does not exempt a custom public name", current: interfaces.Property{Name: "id", OriginalName: "id"}, requested: interfaces.Property{Name: "bad-name", OriginalName: "id"}, category: interfaces.ResourceCategoryTable},
		{label: "exact reserved raw names cannot be saved", current: interfaces.Property{Name: "_id", OriginalName: "_id"}, requested: interfaces.Property{Name: "_id", OriginalName: "_id"}, category: interfaces.ResourceCategoryTable},
		{label: "Dataset field cannot be renamed", category: interfaces.ResourceCategoryDataset, current: interfaces.Property{Name: "col", OriginalName: "col"}, requested: interfaces.Property{Name: "alias", OriginalName: "col"}},
		{label: "Fileset keeps the saved binding", category: interfaces.ResourceCategoryFileset, current: interfaces.Property{Name: "filename", OriginalName: "filename"}, requested: interfaces.Property{Name: "filename", OriginalName: "filename"}, allowed: true},
		{label: "Fileset rejects a name that differs from its source field", category: interfaces.ResourceCategoryFileset, current: interfaces.Property{Name: "file", OriginalName: "filename"}, requested: interfaces.Property{Name: "file", OriginalName: "filename"}},
		{label: "Fileset saved property requires an original name", category: interfaces.ResourceCategoryFileset, current: interfaces.Property{Name: "filename"}, requested: interfaces.Property{Name: "filename"}},
		{label: "Fileset request requires an original name", category: interfaces.ResourceCategoryFileset, current: interfaces.Property{Name: "filename", OriginalName: "filename"}, requested: interfaces.Property{Name: "filename"}},
		{label: "Fileset original name cannot change", category: interfaces.ResourceCategoryFileset, current: interfaces.Property{Name: "filename", OriginalName: "filename"}, requested: interfaces.Property{Name: "filename", OriginalName: "other"}},
		{label: "Fileset property cannot be renamed", category: interfaces.ResourceCategoryFileset, current: interfaces.Property{Name: "filename", OriginalName: "filename"}, requested: interfaces.Property{Name: "alias", OriginalName: "filename"}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			stored := []*interfaces.Property{&tc.current}
			request := []*interfaces.Property{&tc.requested}
			res := &interfaces.Resource{Category: tc.category, SchemaDefinition: stored}
			changed, err := validateMutableSchemaUpdate(t.Context(), res, request)
			if !tc.allowed {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.changed, changed)
			got := applyMutableSchemaFields(stored, request, tc.category)
			require.Len(t, got, 1)
			assert.Equal(t, tc.requested.Name, got[0].Name)
			assert.Equal(t, tc.requested.OriginalName, got[0].OriginalName)
		})
	}
}

func TestValidateMutableSchemaUpdateDatasetDateFormat(t *testing.T) {
	stored := &interfaces.Property{Name: "created_at", OriginalName: "created_at", Type: interfaces.DataType_Datetime,
		Attributes: map[string]any{"format": "epoch_second"}}
	resource := &interfaces.Resource{Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{stored}}

	t.Run("rejects a custom format on a new field", func(t *testing.T) {
		added := &interfaces.Property{Name: "recorded_at", OriginalName: "recorded_at", Type: interfaces.DataType_Date,
			Attributes: map[string]any{"format": "yyyyMMdd"}}
		changed, err := validateMutableSchemaUpdate(t.Context(), resource, []*interfaces.Property{stored, added})
		assert.False(t, changed)
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
		assert.Equal(t, "recorded_at", httpErr.Metadata["FieldName"])
	})

	t.Run("allows new fields with implicit and explicit defaults", func(t *testing.T) {
		returned := *stored
		returned.DisplayName = "Created at"
		added := &interfaces.Property{Name: "recorded_at", OriginalName: "recorded_at", Type: interfaces.DataType_Timestamp}
		day := &interfaces.Property{Name: "day", OriginalName: "day", Type: interfaces.DataType_Date,
			Attributes: map[string]any{"format": "strict_date"}}
		nanos := &interfaces.Property{Name: "nanos", OriginalName: "nanos", Type: interfaces.DataType_Timestamp,
			Attributes: map[string]any{"datetime_precision": json.Number("9")}}
		legacy := &interfaces.Property{Name: "legacy_at", OriginalName: "legacy_at", Type: interfaces.DataType_Datetime}
		current := &interfaces.Resource{Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{stored, legacy}}
		requested := []*interfaces.Property{&returned, legacy, added, day, nanos}
		changed, err := validateMutableSchemaUpdate(t.Context(), current, requested)
		require.NoError(t, err)
		assert.True(t, changed)
		updated := applyMutableSchemaFields(current.SchemaDefinition, requested, current.Category)
		require.Len(t, updated, 5)
		assert.Equal(t, "epoch_second", updated[0].Attributes["format"])
		assert.NotContains(t, updated[1].Attributes, "format")
		assert.Equal(t, "strict_date_optional_time", updated[2].Attributes["format"])
		assert.Equal(t, "strict_date", updated[3].Attributes["format"])
		assert.Equal(t, "strict_date_optional_time_nanos", updated[4].Attributes["format"])
		assert.NotContains(t, added.Attributes, "format")
	})

	strict := map[string]any{"format": "strict_date_time"}
	for _, tc := range []struct {
		name               string
		current, requested map[string]any
		wantError          bool
	}{
		{"keeps missing format", nil, nil, false},
		{"keeps saved format", strict, strict, false},
		{"rejects adding a format", nil, strict, true},
		{"rejects adding a null format", nil, map[string]any{"format": nil}, true},
		{"rejects omitting the saved format", strict, nil, true},
		{"rejects clearing the saved format", strict, map[string]any{"format": ""}, true},
		{"rejects replacing the saved format", strict, map[string]any{"format": "epoch_millis"}, true},
		{"rejects changing saved datetime precision", map[string]any{"datetime_precision": 6}, map[string]any{"datetime_precision": 3}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := &interfaces.Property{Name: "created_at", OriginalName: "created_at", Type: interfaces.DataType_Datetime, Attributes: tc.current}
			resource := &interfaces.Resource{Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{current}}
			edited := *current
			edited.DisplayName = "Created at"
			edited.Attributes = tc.requested
			requested := []*interfaces.Property{&edited}
			changed, err := validateMutableSchemaUpdate(t.Context(), resource, requested)
			assert.False(t, changed)
			if tc.wantError {
				httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				return
			}
			require.NoError(t, err)
			updated := applyMutableSchemaFields(resource.SchemaDefinition, requested, resource.Category)
			assert.Equal(t, "Created at", updated[0].DisplayName)
			assert.Equal(t, tc.current, updated[0].Attributes)
		})
	}
}

func TestValidateMutableSchemaUpdateJSONEnabled(t *testing.T) {
	for _, tc := range []struct {
		name               string
		current, requested map[string]any
		wantError          bool
	}{
		{"omitted attributes", map[string]any{"enabled": false}, nil, true},
		{"empty attributes", map[string]any{"enabled": false}, map[string]any{}, true},
		{"explicit unchanged", map[string]any{"enabled": false}, map[string]any{"enabled": false}, false},
		{"explicit change", map[string]any{"enabled": false}, map[string]any{"enabled": true}, true},
		{"legacy unchanged", nil, nil, false},
		{"legacy enabled omitted", map[string]any{"enabled": true}, nil, true},
		{"legacy explicit change", nil, map[string]any{"enabled": false}, true},
		{"omitted enabled", map[string]any{"enabled": false, "source": "jsonb"}, map[string]any{"source": "jsonb"}, true},
		{"preserves all attributes", map[string]any{"enabled": false, "source": "jsonb"}, map[string]any{"enabled": false, "source": "jsonb"}, false},
		{"rejects other attribute change", map[string]any{"enabled": false, "source": "jsonb"}, map[string]any{"source": "json"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalAttributes, err := json.Marshal(tc.current)
			require.NoError(t, err)
			current := []*interfaces.Property{{Name: "payload", OriginalName: "payload", Type: interfaces.DataType_Json, Attributes: tc.current}}
			requested := []*interfaces.Property{{Name: "payload", OriginalName: "payload", Type: interfaces.DataType_Json, Attributes: tc.requested, DisplayName: "Updated"}}
			res := &interfaces.Resource{Category: interfaces.ResourceCategoryDataset, SchemaDefinition: current}
			changed, err := validateMutableSchemaUpdate(t.Context(), res, requested)
			if tc.wantError {
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			} else {
				require.NoError(t, err)
				assert.False(t, changed)
				updated := applyMutableSchemaFields(current, requested, interfaces.ResourceCategoryDataset)
				assert.Equal(t, tc.current, updated[0].Attributes)
				assert.Equal(t, "Updated", updated[0].DisplayName)
			}
			assert.Equal(t, tc.current, current[0].Attributes)
			actualAttributes, err := json.Marshal(current[0].Attributes)
			require.NoError(t, err)
			assert.Equal(t, string(originalAttributes), string(actualAttributes))
		})
	}
}

func TestChangedDatasetFulltextAnalyzer(t *testing.T) {
	property := func(name, fieldType, analyzer string) *interfaces.Property {
		return &interfaces.Property{Name: name, Type: fieldType, Features: []interfaces.PropertyFeature{{
			FeatureName: "fulltext", FeatureType: interfaces.PropertyFeatureType_Fulltext,
			Config: map[string]any{"analyzer": analyzer},
		}}}
	}
	for _, tc := range []struct {
		name                        string
		current, requested          []*interfaces.Property
		currentDefault, nextDefault string
		changedField                string
	}{
		{name: "same explicit analyzer", current: []*interfaces.Property{property("content", "string", "english")}, requested: []*interfaces.Property{property("content", "string", "english")}},
		{name: "description only", current: []*interfaces.Property{property("content", "string", "english")}},
		{name: "explicit override ignores default change", current: []*interfaces.Property{property("content", "string", "english")}, currentDefault: "standard", nextDefault: "ik_max_word"},
		{name: "unused default", current: []*interfaces.Property{{Name: "id", Type: "integer"}}, currentDefault: "standard", nextDefault: "english"},
		{name: "default change does not change dataset mapping", current: []*interfaces.Property{property("content", "text", "")}, currentDefault: "english", nextDefault: "standard"},
		{name: "text analyzer change", current: []*interfaces.Property{property("content", "text", "standard")}, requested: []*interfaces.Property{property("content", "text", "english")}, changedField: "content"},
		{name: "new fulltext field", current: []*interfaces.Property{{Name: "content", Type: "string"}}, requested: []*interfaces.Property{property("content", "string", "english")}},
		{name: "removes feature", current: []*interfaces.Property{property("content", "string", "standard")}, requested: []*interfaces.Property{{Name: "content", Type: "string"}}},
		{name: "normalizes whitespace", current: []*interfaces.Property{property("content", "string", "english")}, requested: []*interfaces.Property{property("content", "string", " english ")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource := &interfaces.Resource{SchemaDefinition: tc.current, IndexConfig: &interfaces.ResourceIndexConfig{DefaultFulltextAnalyzer: tc.currentDefault}}
			req := &interfaces.UpdateResourceRequest{SchemaDefinition: tc.requested}
			if tc.nextDefault != "" {
				req.IndexConfig = &interfaces.ResourceIndexConfig{DefaultFulltextAnalyzer: tc.nextDefault}
			}
			assert.Equal(t, tc.changedField, changedDatasetFulltextAnalyzer(resource, req))
		})
	}
}

func TestResourceServiceReadsRawLogicFields(t *testing.T) {
	const stored = `{"source_resource_id":"source-1","filter_condition":{"field":"amount","operation":">","value":9007199254740993}}`
	for _, category := range []string{interfaces.ResourceCategoryLogicalView, interfaces.ResourceCategoryAPI} {
		for _, path := range []string{"detail", "details", "internal-detail", "internal-details", "catalog", "enable", "enable-noop"} {
			t.Run(category+"/"+path, func(t *testing.T) {
				rs, ra, ps, _, ums, _, _ := newTestService(t)
				raw := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: category, LogicType: "derived", LogicDefinitionStr: stored}
				if category == interfaces.ResourceCategoryLogicalView &&
					(path == "detail" || path == "details" || path == "enable" || path == "enable-noop") {
					views := vmock.NewMockLogicalViewService(gomock.NewController(t))
					previous := GetLogicalViewService()
					SetLogicalViewService(views)
					t.Cleanup(func() { SetLogicalViewService(previous) })
					views.EXPECT().DescribeLogicalView(gomock.Any()).DoAndReturn(func(view *interfaces.Resource) interfaces.LogicalViewDetail {
						assert.Equal(t, json.RawMessage(stored), view.LogicalViewDefinition)
						return interfaces.LogicalViewDetail{
							Definition: json.RawMessage(stored), SourceResourceIDs: []string{"source-1"},
						}
					})
				}
				var got *interfaces.Resource
				var err error
				if path == "detail" || path == "details" {
					ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), []string{"r1"}, gomock.Any(), gomock.Any()).
						Return(map[string]interfaces.PermissionResourceOps{"r1": {ResourceID: "r1"}}, nil)
					ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
					if category == interfaces.ResourceCategoryLogicalView {
						ra.EXPECT().GetSummariesByIDs(gomock.Any(), []string{"source-1"}).Return(nil, nil)
					}
				}
				switch path {
				case "detail", "internal-detail", "enable", "enable-noop":
					ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(raw, nil)
					switch path {
					case "detail":
						got, err = rs.GetByID(t.Context(), "r1")
					case "internal-detail":
						got, err = rs.InternalGetByID(t.Context(), nil, "r1")
					default:
						ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
						if path == "enable" {
							ra.EXPECT().UpdateEnabled(gomock.Any(), "r1", true, raw.UpdateTime, gomock.Any(), gomock.Any()).Return(int64(1), nil)
						}
						got, err = rs.SetEnabled(t.Context(), "r1", path == "enable")
					}
				case "details", "internal-details":
					ra.EXPECT().GetByIDs(gomock.Any(), []string{"r1"}).Return(map[string]*interfaces.Resource{"r1": raw}, nil)
					if path == "details" {
						var result []*interfaces.Resource
						result, err = rs.GetByIDs(t.Context(), []string{"r1"}, false)
						require.Len(t, result, 1)
						got = result[0]
					} else {
						var result map[string]*interfaces.Resource
						result, err = rs.InternalGetByIDs(t.Context(), []string{"r1"})
						got = result["r1"]
					}
				case "catalog":
					ra.EXPECT().GetByCatalogID(gomock.Any(), "cat1").Return([]*interfaces.Resource{raw}, nil)
					var result []*interfaces.Resource
					result, err = rs.InternalGetByCatalogID(t.Context(), "cat1")
					require.Len(t, result, 1)
					got = result[0]
				}
				require.NoError(t, err)
				require.NotNil(t, got)
				if category == interfaces.ResourceCategoryAPI && (path == "detail" || path == "details" || path == "enable" || path == "enable-noop") {
					assert.Empty(t, got.LogicDefinitionStr)
				} else {
					assert.Equal(t, stored, got.LogicDefinitionStr)
				}
				encoded, err := json.Marshal(got)
				require.NoError(t, err)
				assert.NotContains(t, string(encoded), `"logic_type"`)
				assert.NotContains(t, string(encoded), "LogicDefinitionStr")
				if category == interfaces.ResourceCategoryLogicalView {
					assert.Equal(t, "derived", got.LogicalType)
					assert.Equal(t, json.RawMessage(stored), got.LogicalViewDefinition)
					assert.Contains(t, string(encoded), `"logical_type":"derived"`)
					assert.Contains(t, string(encoded), "9007199254740993")
					if path == "detail" || path == "details" {
						assert.Equal(t, []interfaces.ResourceSource{{ID: "source-1"}}, got.SourceResources)
					}
				} else {
					assert.Empty(t, got.LogicalType)
					assert.Nil(t, got.LogicalViewDefinition)
					assert.NotContains(t, string(encoded), `"logical_type"`)
					assert.NotContains(t, string(encoded), `"logical_view_definition"`)
				}
			})
		}
	}
}

func TestResourceQueryViewSourcesInDetail(t *testing.T) {
	rs, ra, ps, _, ums, _, _ := newTestService(t)
	views := vmock.NewMockLogicalViewService(gomock.NewController(t))
	previous := GetLogicalViewService()
	SetLogicalViewService(views)
	t.Cleanup(func() { SetLogicalViewService(previous) })
	views.EXPECT().DescribeLogicalView(gomock.Any()).DoAndReturn(describeQueryViewFixture)
	resource := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "view"}, Category: interfaces.ResourceCategoryLogicalView,
		LogicalType: "query",
		LogicalViewDefinition: map[string]any{
			"query_format":        "sql",
			"query":               "SELECT 1 AS value FROM {{orders}} CROSS JOIN {{restricted}} CROSS JOIN {{deleted}}",
			"source_resource_ids": []string{"orders", "restricted", "deleted"},
		},
		SourceMetadata: map[string]any{
			"properties": map[string]any{},
			"sql_inputs": map[string]any{"restricted": map[string]any{"identifier": "private_table"}},
			"columns":    []map[string]any{{"name": "private_column"}},
		},
	}
	require.NoError(t, encodeResourceLogicFields(resource))
	assert.Contains(t, resource.LogicDefinitionStr, `"source_resource_ids":["orders","restricted","deleted"]`)

	ra.EXPECT().GetByIDs(gomock.Any(), []string{"view"}).Return(map[string]*interfaces.Resource{"view": resource}, nil)
	ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
		[]string{"view"}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL).
		Return(map[string]interfaces.PermissionResourceOps{"view": {}}, nil)
	ra.EXPECT().GetSummariesByIDs(gomock.Any(), []string{"orders", "restricted", "deleted"}).Return(map[string]*interfaces.ResourceSummary{
		"orders": {EntityMetadata: interfaces.EntityMetadata{ID: "orders", Name: "Renamed Orders"}}, "restricted": {EntityMetadata: interfaces.EntityMetadata{ID: "restricted", Name: "Private"}},
	}, nil)
	ps.EXPECT().FilterVisibleResources(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
		[]string{"orders", "restricted"}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL).
		Return(map[string]interfaces.PermissionResourceOps{"orders": {}}, nil)
	ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

	got, err := rs.GetByIDs(t.Context(), []string{"view"}, false)
	require.NoError(t, err)
	require.Len(t, got, 1)
	body, err := json.Marshal(got[0])
	require.NoError(t, err)
	assert.NotContains(t, string(body), "source_resource_ids")
	assert.NotContains(t, string(body), "Private")
	assert.NotContains(t, string(body), "private_table")
	assert.NotContains(t, string(body), "private_column")
	assert.Contains(t, string(body), `"source_metadata":{"properties":{}}`)
	assert.Contains(t, resource.SourceMetadata, "sql_inputs")
	assert.Contains(t, string(body), `"source_resources":[{"id":"orders","name":"Renamed Orders"},{"id":"restricted"},{"id":"deleted"}]`)
}

func TestResourceCompositeViewSourcesInDetail(t *testing.T) {
	rs, ra, ps, _, ums, _, _ := newTestService(t)
	definition := json.RawMessage(`{"id":"root","type":"left_join","left":{"id":"orders","type":"resource","resource_id":"table","columns":[{"source_field":"order_id","output_field":"order_id"}]},"right":{"id":"same-source","type":"resource","resource_id":"table","columns":[]},"on":[{"left_field":"parent_id","right_field":"order_id"}]}`)
	views := vmock.NewMockLogicalViewService(gomock.NewController(t))
	previous := GetLogicalViewService()
	SetLogicalViewService(views)
	t.Cleanup(func() { SetLogicalViewService(previous) })
	views.EXPECT().DescribeLogicalView(gomock.Any()).DoAndReturn(func(view *interfaces.Resource) interfaces.LogicalViewDetail {
		assert.Equal(t, definition, view.LogicalViewDefinition)
		return interfaces.LogicalViewDetail{Definition: definition, SourceResourceIDs: []string{"table", "table"}}
	})
	resource := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "view"}, Category: interfaces.ResourceCategoryLogicalView,
		LogicalType: "composite", LogicalViewDefinition: definition,
		SourceMetadata: map[string]any{"columns": []map[string]any{{"name": "private_column"}}},
	}
	require.NoError(t, encodeResourceLogicFields(resource))
	assert.Contains(t, resource.LogicDefinitionStr, `"columns":[]`)
	ra.EXPECT().GetByIDs(gomock.Any(), []string{"view"}).Return(map[string]*interfaces.Resource{"view": resource}, nil)
	ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
		[]string{"view"}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL).
		Return(map[string]interfaces.PermissionResourceOps{"view": {}}, nil)
	ra.EXPECT().GetSummariesByIDs(gomock.Any(), []string{"table"}).
		Return(map[string]*interfaces.ResourceSummary{"table": {EntityMetadata: interfaces.EntityMetadata{ID: "table", Name: "Private"}}}, nil)
	ps.EXPECT().FilterVisibleResources(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
		[]string{"table"}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL).
		Return(nil, nil)
	ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

	got, err := rs.GetByIDs(t.Context(), []string{"view"}, false)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, definition, got[0].LogicalViewDefinition)
	assert.Equal(t, []interfaces.ResourceSource{{ID: "table"}}, got[0].SourceResources)
	assert.Nil(t, got[0].SourceMetadata)
}

func TestResourceLogicalViewDetailWithoutExtension(t *testing.T) {
	previous := GetLogicalViewService()
	SetLogicalViewService(nil)
	t.Cleanup(func() { SetLogicalViewService(previous) })
	rs, ra, ps, _, ums, _, _ := newTestService(t)
	const stored = `{"private_definition":"internal only"}`
	resource := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "view"}, Category: interfaces.ResourceCategoryLogicalView,
		LogicType: "query", LogicDefinitionStr: stored,
		SourceMetadata: map[string]any{
			"properties": map[string]any{"row_count": 6},
			"sql_inputs": map[string]any{"private": "private table"},
		},
	}
	ra.EXPECT().GetByID(gomock.Any(), nil, "view").Return(resource, nil)
	ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
		[]string{"view"}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL).
		Return(map[string]interfaces.PermissionResourceOps{"view": {}}, nil)
	ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

	got, err := rs.GetByID(t.Context(), "view")
	require.NoError(t, err)
	assert.Equal(t, "query", got.LogicalType)
	assert.Nil(t, got.LogicalViewDefinition)
	assert.Empty(t, got.SourceResources)
	assert.Equal(t, map[string]any{"properties": map[string]any{"row_count": 6}}, got.SourceMetadata)
	assert.Equal(t, json.RawMessage(stored), resource.LogicalViewDefinition)
	assert.Contains(t, resource.SourceMetadata, "sql_inputs")
}

func TestResourceServiceListsRawLogicType(t *testing.T) {
	for _, internal := range []bool{false, true} {
		t.Run(fmt.Sprint(internal), func(t *testing.T) {
			rs, ra, ps, _, ums, _, _ := newTestService(t)
			summaries := []*interfaces.ResourceSummary{
				{EntityMetadata: interfaces.EntityMetadata{ID: "view"}, Category: interfaces.ResourceCategoryLogicalView, LogicType: "derived"},
				{EntityMetadata: interfaces.EntityMetadata{ID: "api"}, Category: interfaces.ResourceCategoryAPI, LogicType: "read"},
			}
			params := interfaces.ResourcesQueryParams{PaginationQueryParams: interfaces.PaginationQueryParams{Limit: -1}}
			var got []*interfaces.ResourceSummary
			var err error
			if internal {
				ra.EXPECT().List(gomock.Any(), gomock.Any()).Return(summaries, int64(2), nil)
				got, err = rs.InternalList(t.Context(), params)
			} else {
				ra.EXPECT().ListPermissionRefs(gomock.Any(), gomock.Any()).Return([]interfaces.ResourcePermissionRef{{ResourceID: "view"}, {ResourceID: "api"}}, nil)
				ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(map[string]interfaces.PermissionResourceOps{"view": {ResourceID: "view"}, "api": {ResourceID: "api"}}, nil)
				ra.EXPECT().GetSummariesByIDs(gomock.Any(), gomock.Any()).Return(map[string]*interfaces.ResourceSummary{"view": summaries[0], "api": summaries[1]}, nil)
				ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
				got, _, err = rs.List(t.Context(), params)
			}
			require.NoError(t, err)
			require.Len(t, got, 2)
			assert.Equal(t, "derived", got[0].LogicalType)
			assert.Empty(t, got[1].LogicalType)
			assert.Equal(t, interfaces.APIEffectRead, got[1].APIEffectType)
			assert.Empty(t, got[0].APIEffectType)
			encoded, err := json.Marshal(got)
			require.NoError(t, err)
			assert.NotContains(t, string(encoded), `"logic_type"`)
		})
	}
}

func TestResourceServiceSemanticUpdateEncodesLogicFields(t *testing.T) {
	t.Run("API schema and definition remain user managed", func(t *testing.T) {
		rs, ra, _, _, _, _, _ := newTestService(t)
		ra.EXPECT().UpdateSemanticMetadata(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		err := rs.InternalUpdateSemanticMetadata(t.Context(), nil, &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api"}, Category: interfaces.ResourceCategoryAPI}, 42)
		failure := requireResourceHTTPError(t, err, verrors.VegaBackend_Resource_InvalidParameter)
		assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
	})
	for _, category := range []string{interfaces.ResourceCategoryLogicalView} {
		t.Run(category, func(t *testing.T) {
			rs, ra, _, _, _, _, _ := newTestService(t)
			const stored = `{ "stored": 1 }`
			resource := &interfaces.Resource{
				Category: category, LogicType: "stored-type", LogicDefinitionStr: stored,
				LogicalType:           "derived",
				LogicalViewDefinition: map[string]any{"value": json.Number("9007199254740993"), "enabled": false, "count": 0},
			}
			ra.EXPECT().UpdateSemanticMetadata(gomock.Any(), nil, resource, int64(2)).
				DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
					if category == interfaces.ResourceCategoryLogicalView {
						assert.Equal(t, "derived", got.LogicType)
						assert.Equal(t, `{"count":0,"enabled":false,"value":9007199254740993}`, got.LogicDefinitionStr)
					} else {
						assert.Equal(t, "stored-type", got.LogicType)
						assert.Equal(t, stored, got.LogicDefinitionStr)
					}
					return 1, nil
				})
			require.NoError(t, rs.InternalUpdateSemanticMetadata(t.Context(), nil, resource, 2))
		})
	}
	for _, tc := range []struct {
		name       string
		definition any
		errText    string
	}{
		{"missing definition", nil, "logical_view_definition is required"},
		{"nil pointer", (*json.RawMessage)(nil), "logical_view_definition is required"},
		{"nil map", map[string]any(nil), "logical_view_definition is required"},
		{"nil slice", []any(nil), "logical_view_definition is required"},
		{"JSON null", json.RawMessage(" \nnull\t"), "logical_view_definition is required"},
		{"encoding failure", make(chan int), "unsupported type"},
	} {
		t.Run(tc.name+" does not write", func(t *testing.T) {
			rs, ra, _, _, _, _, _ := newTestService(t)
			ra.EXPECT().UpdateSemanticMetadata(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			resource := &interfaces.Resource{Category: interfaces.ResourceCategoryLogicalView,
				LogicType: "stored-type", LogicDefinitionStr: "stored-definition",
				LogicalType: "derived", LogicalViewDefinition: tc.definition}
			require.ErrorContains(t, rs.InternalUpdateSemanticMetadata(t.Context(), nil, resource, 2), tc.errText)
			assert.Equal(t, "stored-type", resource.LogicType)
			assert.Equal(t, "stored-definition", resource.LogicDefinitionStr)
		})
	}
}

func TestResourceServiceUpdatePreservesOtherCategoriesLogicFields(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryMetric} {
		t.Run(category, func(t *testing.T) {
			rs, ra, ps, _, _, cs, _ := newTestService(t)
			expectResourceServiceTransaction(t, rs, true)
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
			const stored = `{ "value": 9007199254740993, "enabled": false }`
			raw := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: category,
				LogicType: "stored-type", LogicDefinitionStr: stored}
			ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).
				DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
					assert.Equal(t, "renamed", got.Name)
					assert.Equal(t, "stored-type", got.LogicType)
					assert.Equal(t, stored, got.LogicDefinitionStr)
					assert.Empty(t, got.LogicalType)
					assert.Nil(t, got.LogicalViewDefinition)
					return 1, nil
				})
			require.NoError(t, updateResourceForTest(t, rs, raw, &interfaces.UpdateResourceRequest{
				EntityMetadata: interfaces.EntityMetadata{Name: "renamed"},
			}))
		})
	}
}

func TestResourceServiceReadsCompositeAndEmptyStoredDefinitions(t *testing.T) {
	for _, stored := range []string{`[{"id":"source","type":"resource"}]`, "", "null", "invalid-json"} {
		t.Run(stored, func(t *testing.T) {
			rs, ra, _, _, _, _, _ := newTestService(t)
			ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(&interfaces.Resource{
				Category:  interfaces.ResourceCategoryLogicalView,
				LogicType: "composite", LogicDefinitionStr: stored,
			}, nil)
			got, err := rs.InternalGetByID(t.Context(), nil, "r1")
			require.NoError(t, err)
			assert.Equal(t, "composite", got.LogicalType)
			assert.Equal(t, stored, got.LogicDefinitionStr)
			if strings.HasPrefix(stored, "[") {
				encoded, err := json.Marshal(got.LogicalViewDefinition)
				require.NoError(t, err)
				assert.JSONEq(t, stored, string(encoded))
			} else {
				assert.Nil(t, got.LogicalViewDefinition)
			}
		})
	}
}

func TestMapFilterabilityError(t *testing.T) {
	require.NoError(t, mapFilterabilityError(t.Context(), nil))
	for _, tc := range []struct {
		name     string
		err      error
		status   int
		code     string
		metadata map[string]any
	}{
		{name: "invalid condition", err: interfaces.NewConditionBuildError("field id does not support filterable=true"), status: http.StatusBadRequest, code: verrors.VegaBackend_InvalidParameter_RequestBody},
		{name: "decimal input", err: fmt.Errorf("private source details: %w", interfaces.NewDecimalIndexError("amount", "missing_precision_scale")), status: http.StatusBadRequest, code: verrors.VegaBackend_Resource_InvalidParameter, metadata: map[string]any{"field": "amount", "reason": "missing_precision_scale"}},
		{name: "decimal aggregate failure", err: fmt.Errorf("private source details: %w", interfaces.NewDecimalIndexError("amount", "invalid_aggregate_value")), status: http.StatusInternalServerError, code: verrors.VegaBackend_Resource_InternalError, metadata: map[string]any{"field": "amount", "reason": "invalid_aggregate_value"}},
		{name: "entitlement denied", err: fmt.Errorf("private entitlement details: %w", factory.ErrConnectorEntitlementDenied), status: http.StatusForbidden, code: verrors.VegaBackend_Connector_EntitlementDenied},
		{name: "disabled", err: fmt.Errorf("private connector details: %w", factory.ErrConnectorDisabled), status: http.StatusConflict, code: verrors.VegaBackend_Connector_Disabled},
		{name: "unavailable", err: factory.ErrConnectorUnavailable, status: http.StatusInternalServerError, code: verrors.VegaBackend_Resource_InternalError},
		{name: "unknown", err: errors.New("private connection data"), status: http.StatusInternalServerError, code: verrors.VegaBackend_Resource_InternalError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpErr := requireResourceHTTPError(t, mapFilterabilityError(t.Context(), tc.err), tc.code)
			assert.Equal(t, tc.status, httpErr.HTTPCode)
			assert.NotContains(t, httpErr.ErrorDetails, "private")
			if tc.metadata != nil {
				assert.Equal(t, tc.metadata, httpErr.Metadata)
			}
		})
	}
}

func TestResourceServiceUpdateFilterabilityCapability(t *testing.T) {
	flag := func(v bool) *bool { return &v }

	t.Run("historical IP read can be saved with filtering disabled", func(t *testing.T) {
		rs, ra, ps, ds, _, cs, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		rs.lim = vmock.NewMockLocalIndexManager(gomock.NewController(t))
		const stored = `{"id":"r1","name":"addresses","catalog_id":"cat1","category":"dataset","update_time":7,"schema_definition":[{"name":"address","type":"ip","original_name":"address","original_type":"ip","attributes":{"format":"ipv4"}}]}`
		ra.EXPECT().GetByID(gomock.Any(), nil, "r1").DoAndReturn(func(context.Context, *sql.Tx, string) (*interfaces.Resource, error) {
			var resource interfaces.Resource
			err := json.Unmarshal([]byte(stored), &resource)
			return &resource, err
		}).Times(2)
		writes := 0
		ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(7)).DoAndReturn(func(_ context.Context, _ *sql.Tx, resource *interfaces.Resource, _ int64) (int64, error) {
			writes++
			require.Len(t, resource.SchemaDefinition, 1)
			property := resource.SchemaDefinition[0]
			require.NotNil(t, property.Filterable)
			assert.False(t, *property.Filterable)
			assert.Equal(t, interfaces.DataType_Ip, property.Type)
			assert.Equal(t, "address", property.Name)
			assert.Equal(t, "address", property.OriginalName)
			assert.Equal(t, "ip", property.OriginalType)
			assert.Equal(t, map[string]any{"format": "ipv4"}, property.Attributes)
			return 1, nil
		})
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		cs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		cs.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		ds.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		read, err := rs.InternalGetByID(t.Context(), nil, "r1")
		require.NoError(t, err)
		require.Len(t, read.SchemaDefinition, 1)
		require.NotNil(t, read.SchemaDefinition[0].Filterable)
		assert.False(t, *read.SchemaDefinition[0].Filterable)
		assert.Zero(t, writes, "reading must not backfill the stored resource")
		var historical interfaces.Resource
		require.NoError(t, json.Unmarshal([]byte(stored), &historical))
		assert.Nil(t, historical.SchemaDefinition[0].Filterable)
		require.NoError(t, rs.Update(t.Context(), &interfaces.UpdateResourceRequest{
			EntityMetadata:   interfaces.EntityMetadata{ID: read.ID, Name: read.Name},
			SchemaDefinition: read.SchemaDefinition, ExpectedUpdateTime: read.UpdateTime,
		}))
		assert.Equal(t, 1, writes)
	})

	t.Run("logical view preparation loads the catalog and other updates only check existence", func(t *testing.T) {
		for _, tc := range []struct {
			name, category  string
			schema, enabled bool
		}{
			{"source without schema", interfaces.ResourceCategoryTable, false, true},
			{"table all false", interfaces.ResourceCategoryTable, true, false},
			{"index all false", interfaces.ResourceCategoryIndex, true, false},
			{"fileset all false", interfaces.ResourceCategoryFileset, true, false},
			{"dataset enabled", interfaces.ResourceCategoryDataset, true, true},
			{"dataset all false", interfaces.ResourceCategoryDataset, true, false},
			{"logical view", interfaces.ResourceCategoryLogicalView, true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rs, ra, ps, _, _, cs, _ := newTestService(t)
				expectResourceServiceTransaction(t, rs, true)
				cf := vmock.NewMockConnectorFactory(gomock.NewController(t))
				rs.cf = cf
				lim := vmock.NewMockLocalIndexManager(gomock.NewController(t))
				rs.lim = lim
				stored := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: tc.category, SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer, OriginalType: "int", Filterable: flag(true)}}}
				req := &interfaces.UpdateResourceRequest{EntityMetadata: interfaces.EntityMetadata{ID: stored.ID}}
				if tc.schema {
					requested := *stored.SchemaDefinition[0]
					requested.Filterable = flag(tc.enabled)
					req.SchemaDefinition = []*interfaces.Property{&requested}
				}
				if tc.category == interfaces.ResourceCategoryLogicalView {
					cs.EXPECT().InternalGetByID(gomock.Any(), "cat1", false).Return(
						&interfaces.Catalog{ID: "cat1", ConnectorType: "test-table", Enabled: true}, nil)
					stored.LogicType = "derived"
					stored.LogicDefinitionStr = `{"source_resource_id":"source-1"}`
					req.LogicalViewDefinition = map[string]any{"source_resource_id": "source-1"}
					viewService := &prepareViewService{sourceMetadata: map[string]any{"source_resource": map[string]any{"id": "source-1"}}, schemaDefinition: req.SchemaDefinition}
					previous := GetLogicalViewService()
					SetLogicalViewService(viewService)
					t.Cleanup(func() { SetLogicalViewService(previous) })
				} else {
					cs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
				}
				if tc.category == interfaces.ResourceCategoryDataset && tc.enabled {
					lim.EXPECT().ValidateFilterability(req.SchemaDefinition).Return(nil)
				}
				ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(stored, nil)
				ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).DoAndReturn(func(_ context.Context, _ *sql.Tx, r *interfaces.Resource, _ int64) (int64, error) {
					assert.Equal(t, tc.enabled, *r.SchemaDefinition[0].Filterable)
					return 1, nil
				})
				require.NoError(t, rs.Update(t.Context(), req))
			})
		}
	})
	t.Run("catalog lookup failures stop validation and writes", func(t *testing.T) {
		for _, missing := range []bool{false, true} {
			t.Run(map[bool]string{false: "lookup error", true: "missing catalog"}[missing], func(t *testing.T) {
				rs, ra, ps, ds, _, cs, _ := newTestService(t)
				rs.cf = vmock.NewMockConnectorFactory(gomock.NewController(t))
				rs.lim = vmock.NewMockLocalIndexManager(gomock.NewController(t))
				rs.mfs = vmock.NewMockModelFactoryService(gomock.NewController(t))
				stored := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer, Filterable: flag(false)}, {Name: "other", OriginalName: "other", Type: interfaces.DataType_Integer, Filterable: flag(false)}}}
				req := &interfaces.UpdateResourceRequest{
					EntityMetadata: interfaces.EntityMetadata{ID: stored.ID},
					SchemaDefinition: []*interfaces.Property{
						{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer, Filterable: flag(true)},
						{Name: "other", OriginalName: "other", Type: interfaces.DataType_Integer, Filterable: flag(true)},
					},
				}
				ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(stored, nil)
				var failure error
				if !missing {
					failure = errors.New("catalog lookup failed")
				}
				cs.EXPECT().InternalGetByID(gomock.Any(), "cat1", false).Return(nil, failure)
				ra.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				ds.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				err := rs.Update(t.Context(), req)
				if missing {
					httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Catalog_NotFound)
					assert.Equal(t, http.StatusNotFound, httpErr.HTTPCode)
				} else {
					assert.ErrorIs(t, err, failure)
				}
			})
		}
	})
	t.Run("rejects unsupported source before model or persistence with trusted metadata", func(t *testing.T) {
		rs, ra, ps, ds, _, cs, _ := newTestService(t)
		cf := vmock.NewMockConnectorFactory(gomock.NewController(t))
		rs.cf = cf
		ra.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		ds.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		rs.mfs = vmock.NewMockModelFactoryService(gomock.NewController(t))
		stored := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{{Name: "payload", Type: interfaces.DataType_Json, OriginalName: "payload", OriginalType: "json", Filterable: flag(false)}}, SourceMetadata: map[string]any{"columns": []interfaces.TableColumnMeta{{Name: "payload", Type: "json"}}}}
		requested := *stored.SchemaDefinition[0]
		requested.Filterable = flag(true)
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(stored, nil)
		cs.EXPECT().InternalGetByID(gomock.Any(), "cat1", false).Return(&interfaces.Catalog{ConnectorType: "source"}, nil)
		cf.EXPECT().ValidateFilterability("source", gomock.Any()).DoAndReturn(func(_ string, r *interfaces.Resource) error {
			assert.Equal(t, stored.SourceMetadata, r.SourceMetadata)
			assert.Equal(t, "json", r.SchemaDefinition[0].OriginalType)
			return interfaces.NewConditionBuildError("field payload does not support filterable=true")
		})
		err := rs.Update(context.Background(), &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{ID: stored.ID}, SchemaDefinition: []*interfaces.Property{&requested},
		})
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
	})
	t.Run("dataset rejects before any physical writes", func(t *testing.T) {
		rs, ra, ps, ds, _, _, _ := newTestService(t)
		lim := vmock.NewMockLocalIndexManager(gomock.NewController(t))
		rs.lim = lim
		ra.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		ds.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		rs.mfs = vmock.NewMockModelFactoryService(gomock.NewController(t))
		stored := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{{Name: "payload", Type: interfaces.DataType_Json, Filterable: flag(false)}}}
		requested := *stored.SchemaDefinition[0]
		requested.Filterable = flag(true)
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(stored, nil)
		lim.EXPECT().ValidateFilterability(gomock.Any()).Return(interfaces.NewConditionBuildError("unsupported main field"))
		err := rs.Update(context.Background(), &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{ID: stored.ID}, SchemaDefinition: []*interfaces.Property{&requested},
		})
		httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
	})
	t.Run("supported source field can be reopened from saved false", func(t *testing.T) {
		rs, ra, ps, _, _, cs, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		cf := vmock.NewMockConnectorFactory(gomock.NewController(t))
		rs.cf = cf
		stored := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer, OriginalType: "int", Filterable: flag(false)}}}
		requested := *stored.SchemaDefinition[0]
		requested.Filterable = flag(true)
		other := &interfaces.Property{Name: "other", OriginalName: "other", Type: interfaces.DataType_Integer, OriginalType: "int", Filterable: flag(false)}
		stored.SchemaDefinition = append(stored.SchemaDefinition, other)
		requestedOther := *other
		requestedOther.Filterable = flag(true)
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(stored, nil)
		cs.EXPECT().InternalGetByID(gomock.Any(), "cat1", false).Return(&interfaces.Catalog{ConnectorType: "source"}, nil)
		cs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		cf.EXPECT().ValidateFilterability("source", gomock.Any()).DoAndReturn(func(_ string, r *interfaces.Resource) error {
			assert.True(t, *r.SchemaDefinition[0].Filterable)
			require.Len(t, r.SchemaDefinition, 2)
			assert.True(t, *r.SchemaDefinition[1].Filterable)
			assert.Equal(t, "int", r.SchemaDefinition[0].OriginalType)
			assert.False(t, *stored.SchemaDefinition[0].Filterable)
			assert.False(t, *stored.SchemaDefinition[1].Filterable)
			return nil
		})
		ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).DoAndReturn(func(_ context.Context, _ *sql.Tx, r *interfaces.Resource, _ int64) (int64, error) {
			assert.True(t, *r.SchemaDefinition[0].Filterable)
			require.Len(t, r.SchemaDefinition, 2)
			assert.True(t, *r.SchemaDefinition[1].Filterable)
			return 1, nil
		})
		require.NoError(t, rs.Update(context.Background(), &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{ID: stored.ID}, SchemaDefinition: []*interfaces.Property{&requested, &requestedOther},
		}))
	})
	t.Run("unrelated legacy update does not require native metadata or capability checks", func(t *testing.T) {
		rs, ra, ps, _, _, cs, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		rs.cf = vmock.NewMockConnectorFactory(gomock.NewController(t))
		rs.lim = vmock.NewMockLocalIndexManager(gomock.NewController(t))
		stored := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}}}
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		ra.EXPECT().GetByID(gomock.Any(), nil, "r1").Return(stored, nil)
		cs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
		ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).DoAndReturn(func(_ context.Context, _ *sql.Tx, r *interfaces.Resource, _ int64) (int64, error) {
			assert.Equal(t, "renamed", r.Name)
			assert.True(t, *r.SchemaDefinition[0].Filterable)
			return 1, nil
		})
		require.NoError(t, rs.Update(context.Background(), &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{ID: stored.ID, Name: "renamed"},
		}))
	})

}

func TestResourceServiceCreateFilterabilityCapability(t *testing.T) {
	for _, entry := range []string{"user", "internal"} {
		for _, explicit := range []bool{false, true} {
			t.Run(entry+" "+map[bool]string{false: "default enabled", true: "explicit enabled"}[explicit], func(t *testing.T) {
				rs, ra, _, ds, _, cs, _ := newTestService(t)
				rs.cf = vmock.NewMockConnectorFactory(gomock.NewController(t))
				cs.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				ra.EXPECT().Create(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				ds.EXPECT().Create(gomock.Any(), gomock.Any()).Times(0)
				lim := vmock.NewMockLocalIndexManager(gomock.NewController(t))
				rs.lim = lim
				rs.mfs = vmock.NewMockModelFactoryService(gomock.NewController(t))
				property := &interfaces.Property{Name: "body", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{
					{FeatureType: interfaces.PropertyFeatureType_Fulltext, Config: map[string]any{"analyzer": "standard"}},
					{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"embedding_model": "model"}},
				}}
				if explicit {
					value := true
					property.Filterable = &value
				}
				lim.EXPECT().ValidateFilterability(gomock.Any()).DoAndReturn(func(schema []*interfaces.Property) error {
					require.NotNil(t, schema[0].Filterable)
					assert.True(t, *schema[0].Filterable)
					assert.Equal(t, "standard", schema[0].Features[0].Config["analyzer"])
					return interfaces.NewConditionBuildError("field body does not support filterable=true")
				})
				req := &interfaces.CreateResourceRequest{CatalogID: "cat1", Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{property}}
				var created *interfaces.Resource
				var err error
				switch entry {
				case "user":
					created, err = rs.Create(t.Context(), req)
				case "internal":
					created, err = rs.InternalCreate(t.Context(), req)
				}
				assert.Nil(t, created)
				httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			})
		}
	}
}

func TestResourceServiceCreateClosedFilterability(t *testing.T) {
	for _, internal := range []bool{false, true} {
		t.Run(map[bool]string{false: "user", true: "internal"}[internal], func(t *testing.T) {
			rs, ra, _, ds, _, cs, _ := newTestService(t)
			expectResourceServiceTransaction(t, rs, true)
			rs.cf = vmock.NewMockConnectorFactory(gomock.NewController(t))
			rs.lim = vmock.NewMockLocalIndexManager(gomock.NewController(t))
			cs.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			closed := false
			req := &interfaces.CreateResourceRequest{CatalogID: "cat1", Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer, Filterable: &closed}, {Name: "payload", Type: interfaces.DataType_Json}, {Name: "address", Type: interfaces.DataType_Ip}}}
			ds.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, r *interfaces.Resource) error {
				for _, field := range r.SchemaDefinition {
					require.NotNil(t, field.Filterable)
					assert.False(t, *field.Filterable)
				}
				return nil
			})
			ra.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).Return(nil)
			var created *interfaces.Resource
			var err error
			if internal {
				created, err = rs.InternalCreate(t.Context(), req)
			} else {
				created, err = rs.Create(t.Context(), req)
			}
			require.NoError(t, err)
			assert.Equal(t, "cat1", created.CatalogID)
		})
	}
}

func apiResourceLifecycleCatalog() *interfaces.Catalog {
	return &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "api-catalog"}, Type: interfaces.CatalogTypePhysical, Category: interfaces.ResourceCategoryAPI, ConnectorType: "http", Enabled: true}
}

func apiResourceLifecycleRequest() *interfaces.CreateResourceRequest {
	disabled := false
	rows := ""
	return &interfaces.CreateResourceRequest{EntityMetadata: interfaces.EntityMetadata{ID: "api-resource", Name: "items"}, CatalogID: "api-catalog", Category: interfaces.ResourceCategoryAPI, Enabled: true,
		APIEffectType:    interfaces.APIEffectRead,
		SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer, Filterable: &disabled}},
		APIDefinition: &interfaces.APIDefinition{
			HTTPOperationDefinition: interfaces.HTTPOperationDefinition{
				Request:     &interfaces.HTTPRequestDefinition{Method: "GET", Path: "items", Parameters: []map[string]any{{"name": "sequence", "value": json.Number("9007199254740993")}}},
				Response:    &interfaces.HTTPResponsesDefinition{ContentType: "application/json", Statuses: map[string]*interfaces.HTTPResponseDefinition{"200": {Description: "items", Schema: map[string]any{"type": "array", "items": map[string]any{"type": "object"}}, ResultRows: &rows}, "default": {Description: "rejected", Schema: false}}},
				SuccessRule: &interfaces.HTTPSuccessRule{HTTPStatus: []any{200}},
			},
		},
	}
}

func apiResourceLifecycleStored(req *interfaces.CreateResourceRequest, definition string) *interfaces.Resource {
	return &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: req.ID, Name: req.Name}, CatalogID: req.CatalogID, Category: interfaces.ResourceCategoryAPI, Enabled: true, Status: interfaces.ResourceStatusActive, SourceIdentifier: req.ID, LogicType: interfaces.APIEffectRead, LogicDefinitionStr: definition, SchemaDefinition: req.SchemaDefinition, UpdateTime: 42}
}

func TestEncodeResourceLogicFields(t *testing.T) {
	t.Run("API storage round trip preserves exact values and category isolation", func(t *testing.T) {
		req := apiResourceLifecycleRequest()
		resource := &interfaces.Resource{Category: interfaces.ResourceCategoryAPI, APIEffectType: interfaces.APIEffectRead, APIDefinition: req.APIDefinition}
		require.NoError(t, encodeResourceLogicFields(resource))
		assert.Equal(t, interfaces.APIEffectRead, resource.LogicType)
		assert.Contains(t, resource.LogicDefinitionStr, "9007199254740993")
		resource.APIDefinition = nil
		resource.LogicalType = "conflicting"
		resource.LogicalViewDefinition = map[string]any{"conflicting": true}
		decodeResourceLogicFields(resource)
		require.NotNil(t, resource.APIDefinition)
		assert.Equal(t, json.Number("9007199254740993"), resource.APIDefinition.Request.Parameters[0]["value"])
		assert.Equal(t, interfaces.APIEffectRead, resource.APIEffectType)
		assert.Empty(t, resource.LogicalType)
		assert.Nil(t, resource.LogicalViewDefinition)
		encoded, err := json.Marshal(resource)
		require.NoError(t, err)
		assert.NotContains(t, string(encoded), "logical_view_definition")
		assert.NotContains(t, string(encoded), "f_logic_definition")
	})
	t.Run("missing or unencodable API definition leaves storage intact", func(t *testing.T) {
		for _, broken := range []bool{false, true} {
			resource := &interfaces.Resource{Category: interfaces.ResourceCategoryAPI, APIEffectType: interfaces.APIEffectRead, LogicType: "old", LogicDefinitionStr: "old definition"}
			if broken {
				resource.APIDefinition = &interfaces.APIDefinition{Variables: map[string]interfaces.CatalogVariable{"bad": {Value: make(chan int)}}}
			}
			require.Error(t, encodeResourceLogicFields(resource))
			assert.Equal(t, "old", resource.LogicType)
			assert.Equal(t, "old definition", resource.LogicDefinitionStr)
		}
	})
}

func TestDecodeResourceLogicFieldsPreservesIndexConfiguration(t *testing.T) {
	config := &interfaces.ResourceIndexConfig{DefaultFulltextAnalyzer: "standard"}
	api := &interfaces.Resource{Category: interfaces.ResourceCategoryAPI, IndexConfig: config}
	decodeResourceLogicFields(api)
	assert.Same(t, config, api.IndexConfig)

	emptyConfig := &interfaces.ResourceIndexConfig{}
	table := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, IndexConfig: emptyConfig}
	decodeResourceLogicFields(table)
	assert.Same(t, emptyConfig, table.IndexConfig)
}
