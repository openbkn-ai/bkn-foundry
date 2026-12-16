// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package semantic_understanding_task

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

func TestSemanticUnderstandingTaskServiceList(t *testing.T) {
	t.Run("reports task query failure instead of permission filter failure", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		catalogService := vmock.NewMockCatalogService(ctrl)
		service := &semanticUnderstandingTaskService{suta: taskAccess, cs: catalogService}
		catalogService.EXPECT().ListPermittedCatalogIDs(gomock.Any(),
			[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, interfaces.VISIBILITY_MATCH_ALL,
			interfaces.CatalogsQueryParams{}).Return([]string{"catalog-1"}, nil)
		taskAccess.EXPECT().List(gomock.Any(), gomock.Any()).
			Return(nil, int64(0), errors.New("task query failed"))

		tasks, total, err := service.List(context.Background(), interfaces.SemanticUnderstandingTaskQueryParams{})

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
		assert.Equal(t, "VegaBackend.SemanticUnderstandingTask.InternalError.GetFailed", httpErr.ErrorCode)
		assert.Nil(t, tasks)
		assert.Zero(t, total)
	})

	t.Run("preserves permission filter failure", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		catalogService := vmock.NewMockCatalogService(ctrl)
		service := &semanticUnderstandingTaskService{suta: taskAccess, cs: catalogService}
		permissionErr := httperrors.NewHTTPError(context.Background(), http.StatusInternalServerError,
			verrors.VegaBackend_InternalError_FilterResourcesFailed)
		catalogService.EXPECT().ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil, permissionErr)

		tasks, total, err := service.List(context.Background(), interfaces.SemanticUnderstandingTaskQueryParams{})

		assert.Same(t, permissionErr, err)
		assert.Nil(t, tasks)
		assert.Zero(t, total)
	})
}

/* Catalog 输入组装暂停；保留原测试。
func TestBuildCatalogSemanticUnderstandingInput(t *testing.T) {
	threshold := 0.75
	input, _, err := buildCatalogSemanticUnderstandingInput(
		&interfaces.Catalog{ID: "catalog-1", Name: "电商目录", Description: "电商业务资源"},
		[]*interfaces.Resource{
			{
				ID:               "logic-view-1",
				Name:             "订单汇总",
				SourceIdentifier: "order_summary",
				Description:      "订单统计逻辑视图",
				Status:           interfaces.ResourceStatusActive,
				Category:         interfaces.ResourceCategoryLogicalView,
				LogicalViewDefinition:  json.RawMessage(`[{"id":"hidden"}]`),
			},
			{
				ID:               "resource-1",
				Name:             "订单",
				SourceIdentifier: "public.orders",
				Description:      "销售订单资源",
				Category:         interfaces.ResourceCategoryTable,
				Schema:           "ecommerce",
				SourceMetadata: map[string]any{
					"primary_keys": []any{"order_id"},
					"indices": []any{
						map[string]any{"unique": true, "primary": false, "columns": []any{"order_no"}},
						map[string]any{"unique": true, "primary": true, "columns": []any{"order_id"}},
					},
				},
				SchemaDefinition: []*interfaces.Property{{
					Name:                "order_id",
					DisplayName:         "订单ID",
					Type:                interfaces.DataType_Integer,
					Description:         "销售订单唯一标识",
					OriginalName:        "legacy_order_id",
					OriginalType:        "int8",
					OriginalDescription: "旧字段说明",
				}},
			},
		},
		&interfaces.CreateSemanticUnderstandingTaskRequest{
			ApplyMode:           interfaces.SemanticUnderstandingApplyModeDryRun,
			ConfidenceThreshold: &threshold,
		},
	)

	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(input), &got))
	assert.Equal(t, "电商业务资源", got["catalog"].(map[string]any)["description"])

	resources := got["resources"].([]any)
	require.Len(t, resources, 1)
	resource := resources[0].(map[string]any)
	assert.Equal(t, "ecommerce", resource["schema"])
	assert.NotContains(t, resource, "database")
	assert.NotContains(t, resource, "schema_definition")
	fields := resource["fields"].([]any)
	require.Len(t, fields, 1)
	field := fields[0].(map[string]any)
	assert.Equal(t, "订单ID", field["display_name"])
	assert.NotContains(t, field, "original_name")
	assert.NotContains(t, field, "original_type")
	assert.NotContains(t, field, "original_description")

	keys := resource["keys"].(map[string]any)
	assert.Equal(t, []any{"order_id"}, keys["primary"])
	assert.Equal(t, []any{[]any{"order_no"}}, keys["unique"])

	logicalViews := got["existing_logical_views"].([]any)
	require.Len(t, logicalViews, 1)
	logicalView := logicalViews[0].(map[string]any)
	assert.Equal(t, "order_summary", logicalView["source_identifier"])
	assert.NotContains(t, logicalView, "logical_view_definition")
}
*/

func TestMarshalSemanticUnderstandingInput(t *testing.T) {
	first := make(map[string]any)
	first["resource"] = "orders"
	first["description"] = "orders < archived"

	second := make(map[string]any)
	second["description"] = "orders < archived"
	second["resource"] = "orders"

	firstJSON, firstHash, err := marshalSemanticUnderstandingInput(first)
	require.NoError(t, err)
	secondJSON, secondHash, err := marshalSemanticUnderstandingInput(second)
	require.NoError(t, err)

	assert.Equal(t, firstJSON, secondJSON)
	assert.Equal(t, firstHash, secondHash)
	assert.Contains(t, firstJSON, `\u003c`)
}

func TestSemanticUnderstandingTaskServiceCreate(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		for _, includeSamples := range []bool{false, true} {
			t.Run(fmt.Sprintf("API resource allowed=%t include_samples=%t", allowed, includeSamples), func(t *testing.T) {
				ctrl := gomock.NewController(t)
				resourceService := vmock.NewMockResourceService(ctrl)
				catalogService := vmock.NewMockCatalogService(ctrl)
				service := &semanticUnderstandingTaskService{
					rs: resourceService, cs: catalogService,
					suta:   vmock.NewMockSemanticUnderstandingTaskAccess(ctrl),
					rds:    vmock.NewMockResourceDataService(ctrl),
					wakeCh: make(chan struct{}, semanticTaskWakeupBuffer),
				}
				resourceService.EXPECT().InternalGetByID(gomock.Any(), nil, "api-resource").
					Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api-resource"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryAPI}, nil)
				catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), "catalog-1",
					[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(allowed, nil, nil)

				task, err := service.CreateResourceTask(t.Context(), "api-resource", &interfaces.CreateSemanticUnderstandingTaskRequest{IncludeSampleRows: includeSamples})

				require.Nil(t, task)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				if allowed {
					assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
					assert.Equal(t, verrors.VegaBackend_InvalidParameter_Format, httpErr.ErrorCode)
					assert.Contains(t, httpErr.Error(), "API resources do not support semantic understanding")
				} else {
					assert.Equal(t, http.StatusForbidden, httpErr.HTTPCode)
				}
				assert.Empty(t, service.wakeCh)
			})
		}
	}

	for _, tc := range []struct {
		name, language  string
		contextLanguage i18n.Language
		expected        string
	}{
		{"English request", "en-US", "zh-CN", "en-US"},
		{"Chinese request", "zh-CN", "en-US", "zh-CN"},
		{"request language fallback", "", "en-US", "en-US"},
		{"Chinese context fallback", "", "zh-CN", "zh-CN"},
		{"invalid explicit language", "fr-FR", "en-US", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
			resourceService := vmock.NewMockResourceService(ctrl)
			catalogService := vmock.NewMockCatalogService(ctrl)
			service := &semanticUnderstandingTaskService{suta: taskAccess, rs: resourceService, cs: catalogService}
			ctx := i18n.WithLanguage(context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
				interfaces.AccountInfo{ID: "u1", Type: interfaces.ACCESSOR_TYPE_USER}), tc.contextLanguage)
			resourceService.EXPECT().InternalGetByID(gomock.Any(), nil, "resource-1").Return(sampleSemanticResource(), nil)
			catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), "catalog-1", gomock.Any(), true).Return(true, nil, nil)
			if tc.expected != "" {
				taskAccess.EXPECT().FindActiveByInputHash(gomock.Any(), interfaces.SemanticUnderstandingTaskScopeResource, gomock.Any()).Return(nil, nil)
				taskAccess.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, task *interfaces.SemanticUnderstandingTask) error {
					var input interfaces.SemanticUnderstandingResourceAgentInput
					require.NoError(t, jsoncodec.Unmarshal([]byte(task.Input), &input))
					assert.Equal(t, tc.expected, input.Options.Language)
					assert.Equal(t, "order_id", input.Resource.SchemaDefinition[0].Name)
					return nil
				})
			}
			var req interfaces.CreateSemanticUnderstandingTaskRequest
			require.NoError(t, jsoncodec.Unmarshal(fmt.Appendf(nil, `{"language":%q,"apply_mode":"dry_run"}`, tc.language), &req))
			got, err := service.CreateResourceTask(ctx, "resource-1", &req)
			if tc.expected == "" {
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.False(t, got.Applied)
			assert.Equal(t, "dry_run", got.ApplyMode)
		})
	}

	t.Run("creates pending resource task", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		resourceService := vmock.NewMockResourceService(ctrl)
		// 任务的授权判在它所属的目录上（bkn-studio#342）；这些用例验的是别的东西。
		resourceService.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil).AnyTimes()
		catalogService := vmock.NewMockCatalogService(ctrl)
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
			Return(true, nil, nil).AnyTimes()
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
			Return(true, nil, nil).AnyTimes()
		service := &semanticUnderstandingTaskService{suta: taskAccess, rs: resourceService, cs: catalogService}
		ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "u1", Type: interfaces.ACCESSOR_TYPE_USER})
		var createdTask *interfaces.SemanticUnderstandingTask
		var findHash string

		resourceService.EXPECT().InternalGetByID(gomock.Any(), nil, "resource-1").Return(sampleSemanticResource(), nil)
		taskAccess.EXPECT().
			FindActiveByInputHash(gomock.Any(), interfaces.SemanticUnderstandingTaskScopeResource, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ string, inputHash string) (*interfaces.SemanticUnderstandingTask, error) {
				findHash = inputHash
				return nil, nil //nolint:nilnil // Nil result represents an expected absence condition.
			})
		taskAccess.EXPECT().
			Create(gomock.Any(), gomock.AssignableToTypeOf(&interfaces.SemanticUnderstandingTask{})).
			DoAndReturn(func(_ context.Context, task *interfaces.SemanticUnderstandingTask) error {
				createdTask = task
				return nil
			})

		got, err := service.CreateResourceTask(ctx, "resource-1", &interfaces.CreateSemanticUnderstandingTaskRequest{
			ApplyMode: interfaces.SemanticUnderstandingApplyModeFillEmpty,
		})

		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Same(t, createdTask, got)
		assert.Equal(t, interfaces.SemanticUnderstandingTaskScopeResource, got.Scope)
		assert.Equal(t, "catalog-1", got.CatalogID)
		assert.Equal(t, "resource-1", got.ResourceID)
		assert.Equal(t, interfaces.SemanticUnderstandingTaskStatusPending, got.Status)
		assert.Equal(t, interfaces.SemanticUnderstandingResourceAgentID, got.AgentID)
		assert.Equal(t, "u1", got.Creator.ID)
		assert.NotEmpty(t, got.Input)
		assert.NotEmpty(t, got.InputHash)
		assert.Equal(t, got.InputHash, findHash)

	})

	/* Catalog 任务暂不支持；保留旧用例供后续恢复。
	t.Run("reuses active task with same input hash", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		active := &interfaces.SemanticUnderstandingTask{ID: "semantic-task-1"}
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		catalogService := vmock.NewMockCatalogService(ctrl)
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
			Return(true, &interfaces.Catalog{ID: "catalog-1", Name: "sales"}, nil)
		resourceService := vmock.NewMockResourceService(ctrl)
		// 任务的授权判在它所属的目录上（bkn-studio#342）；这些用例验的是别的东西。
		resourceService.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil).AnyTimes()
		service := &semanticUnderstandingTaskService{suta: taskAccess, cs: catalogService, rs: resourceService}
		var findScope string

		resourceService.EXPECT().InternalGetByCatalogID(gomock.Any(), "catalog-1").Return([]*interfaces.Resource{sampleSemanticResource()}, nil)
		taskAccess.EXPECT().
			FindActiveByInputHash(gomock.Any(), interfaces.SemanticUnderstandingTaskScopeCatalog, gomock.Any()).
			DoAndReturn(func(_ context.Context, scope string, _ string) (*interfaces.SemanticUnderstandingTask, error) {
				findScope = scope
				return active, nil
			})

		got, err := service.CreateCatalogTask(context.Background(), "catalog-1", &interfaces.CreateSemanticUnderstandingTaskRequest{
			ApplyMode: interfaces.SemanticUnderstandingApplyModeDryRun,
		})

		require.NoError(t, err)
		assert.Same(t, active, got)
		assert.Equal(t, interfaces.SemanticUnderstandingTaskScopeCatalog, findScope)
	})
	*/

	t.Run("catalog task creation is unavailable", func(t *testing.T) {
		service := &semanticUnderstandingTaskService{}
		got, err := service.CreateCatalogTask(context.Background(), "catalog-1", &interfaces.CreateSemanticUnderstandingTaskRequest{})
		require.Nil(t, got)
		require.ErrorContains(t, err, "catalog semantic understanding tasks are temporarily unavailable")
	})
}

func TestSemanticUnderstandingTaskSampleRows(t *testing.T) {
	t.Run("preserves schema fingerprints and numeric attributes when adding sample rows", func(t *testing.T) {
		for _, literal := range []string{"9007199254740993", "0.1234567890123456789", "1e3"} {
			t.Run(literal, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				resourceDataService := vmock.NewMockResourceDataService(ctrl)
				resource := sampleSemanticResource()
				resource.SchemaDefinition[0].Attributes = map[string]any{
					"limit": json.Number(literal),
					"nested": map[string]any{
						"bounds": []any{json.Number(literal)},
					},
				}
				task, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), resource, &interfaces.CreateSemanticUnderstandingTaskRequest{
					ApplyMode:         interfaces.SemanticUnderstandingApplyModeDryRun,
					IncludeSampleRows: true,
					SamplePolicy:      &interfaces.SemanticUnderstandingSamplePolicy{Masked: false, MaxRows: 2},
				})
				require.NoError(t, err)
				require.NoError(t, validateSemanticTaskSchema(task, resource))
				resourceDataService.EXPECT().QueryWithPaging(gomock.Any(), resource, gomock.Any()).Return(
					&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"order_id": "o-1"}}}, nil)
				service := &semanticUnderstandingTaskService{rds: resourceDataService}

				require.NoError(t, service.attachUnmaskedSampleRows(context.Background(), resource, task))

				var input interfaces.SemanticUnderstandingResourceAgentInput
				require.NoError(t, jsoncodec.Unmarshal([]byte(task.Input), &input))
				require.Len(t, input.Resource.SchemaDefinition, 1)
				assert.Equal(t, resource.SchemaDefinition[0].Attributes, input.Resource.SchemaDefinition[0].Attributes)
				assert.Equal(t, []map[string]any{{"order_id": "o-1"}}, input.SampleRows)
				assert.NoError(t, validateSemanticTaskSchema(task, resource))
				resource.SchemaDefinition[0].Attributes["limit"] = json.Number("0")
				assert.Error(t, validateSemanticTaskSchema(task, resource))
			})
		}
	})

	t.Run("writes queried rows to the task input and honors max rows", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		resourceDataService := vmock.NewMockResourceDataService(ctrl)
		resource := sampleSemanticResource()
		task, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), resource, &interfaces.CreateSemanticUnderstandingTaskRequest{
			IncludeSampleRows: true,
			SamplePolicy:      &interfaces.SemanticUnderstandingSamplePolicy{Masked: false, MaxRows: 2},
		})
		require.NoError(t, err)
		inputHash := task.InputHash
		resourceDataService.EXPECT().
			QueryWithPaging(gomock.Any(), resource, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				assert.Equal(t, 2, params.Paging.Limit)
				assert.Equal(t, []string{"order_id"}, params.OutputFields)
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"order_id": "o-1"}, {"order_id": "o-2"}}}, nil
			})

		service := &semanticUnderstandingTaskService{rds: resourceDataService}
		require.NoError(t, service.attachUnmaskedSampleRows(context.Background(), resource, task))
		var input interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(task.Input), &input))
		assert.Equal(t, []map[string]any{{"order_id": "o-1"}, {"order_id": "o-2"}}, input.SampleRows)
		assert.Equal(t, inputHash, task.InputHash)
	})

	t.Run("omits binary other and vector columns from the task input", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		resourceDataService := vmock.NewMockResourceDataService(ctrl)
		resource := sampleSemanticResource()
		resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{
			Name:         "attachmentBlob",
			OriginalName: "attachment_blob",
			OriginalType: "bytea",
			Type:         interfaces.DataType_Binary,
		}, &interfaces.Property{
			Name:         "shape",
			OriginalName: "shape",
			OriginalType: "geometry",
			Type:         interfaces.DataType_Other,
		}, &interfaces.Property{
			Name:         "embedding",
			OriginalName: "embedding_vector",
			OriginalType: "knn_vector",
			Type:         interfaces.DataType_Vector,
		})
		task, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), resource, &interfaces.CreateSemanticUnderstandingTaskRequest{
			IncludeSampleRows: true,
			SamplePolicy:      &interfaces.SemanticUnderstandingSamplePolicy{Masked: false, MaxRows: 2},
		})
		require.NoError(t, err)
		resourceDataService.EXPECT().
			QueryWithPaging(gomock.Any(), resource, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				assert.Equal(t, []string{"order_id"}, params.OutputFields)
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{
					"order_id":         "o-1",
					"embedding_vector": []float32{0.1, 0.2},
					"attachment_blob":  string([]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06}),
					"shape":            string([]byte{0x07, 0x08, 0x09}),
				}}}, nil
			})

		service := &semanticUnderstandingTaskService{rds: resourceDataService}
		require.NoError(t, service.attachUnmaskedSampleRows(context.Background(), resource, task))
		var input interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(task.Input), &input))
		require.Len(t, input.SampleRows, 1)
		assert.Equal(t, "o-1", input.SampleRows[0]["order_id"])
		assert.NotContains(t, input.SampleRows[0], "attachment_blob")
		assert.NotContains(t, input.SampleRows[0], "shape")
		assert.NotContains(t, input.SampleRows[0], "embedding_vector")
		assert.Equal(t, interfaces.SemanticUnderstandingSampleStatusAvailable, input.SampleContext.Status)
		assert.Equal(t, []interfaces.SemanticUnderstandingSampleOmission{
			{
				Name:         "attachmentBlob",
				OriginalName: "attachment_blob",
				Type:         interfaces.DataType_Binary,
				Reason:       interfaces.SemanticUnderstandingSampleOmissionReasonPolicy,
			},
			{
				Name:         "shape",
				OriginalName: "shape",
				Type:         interfaces.DataType_Other,
				Reason:       interfaces.SemanticUnderstandingSampleOmissionReasonPolicy,
			},
			{
				Name:         "embedding",
				OriginalName: "embedding_vector",
				Type:         interfaces.DataType_Vector,
				Reason:       interfaces.SemanticUnderstandingSampleOmissionReasonPolicy,
			},
		}, input.SampleContext.OmittedFields)
	})

	t.Run("includes enum columns mapped to string in the task input", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		resourceDataService := vmock.NewMockResourceDataService(ctrl)
		resource := sampleSemanticResource()
		resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{
			Name:         "status",
			OriginalName: "status",
			OriginalType: "enum",
			Type:         interfaces.DataType_String,
		})
		task, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), resource, &interfaces.CreateSemanticUnderstandingTaskRequest{
			IncludeSampleRows: true,
			SamplePolicy:      &interfaces.SemanticUnderstandingSamplePolicy{Masked: false, MaxRows: 2},
		})
		require.NoError(t, err)
		resourceDataService.EXPECT().
			QueryWithPaging(gomock.Any(), resource, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				assert.Equal(t, []string{"order_id", "status"}, params.OutputFields)
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"order_id": "o-1", "status": "pending"}}}, nil
			})

		service := &semanticUnderstandingTaskService{rds: resourceDataService}
		require.NoError(t, service.attachUnmaskedSampleRows(context.Background(), resource, task))
		var input interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(task.Input), &input))
		assert.Equal(t, []map[string]any{{"order_id": "o-1", "status": "pending"}}, input.SampleRows)
	})

	t.Run("marks samples as policy omitted when every schema field is excluded", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		resourceDataService := vmock.NewMockResourceDataService(ctrl)
		resource := sampleSemanticResource()
		resource.SchemaDefinition = []*interfaces.Property{
			{Name: "attachmentBlob", OriginalName: "attachment_blob", Type: interfaces.DataType_Binary},
			{Name: "shape", OriginalName: "shape", Type: interfaces.DataType_Other},
			{Name: "embedding", OriginalName: "embedding", Type: interfaces.DataType_Vector},
		}
		task, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), resource, &interfaces.CreateSemanticUnderstandingTaskRequest{
			IncludeSampleRows: true,
			SamplePolicy:      &interfaces.SemanticUnderstandingSamplePolicy{Masked: false, MaxRows: 2},
		})
		require.NoError(t, err)

		service := &semanticUnderstandingTaskService{rds: resourceDataService}
		require.NoError(t, service.attachUnmaskedSampleRows(context.Background(), resource, task))
		var input interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(task.Input), &input))
		assert.Empty(t, input.SampleRows)
		assert.Equal(t, interfaces.SemanticUnderstandingSampleStatusAllFieldsOmittedByPolicy, input.SampleContext.Status)
		require.Len(t, input.SampleContext.OmittedFields, 3)
	})

	t.Run("writes an empty sample_rows array when the query has no rows", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		resourceDataService := vmock.NewMockResourceDataService(ctrl)
		resource := sampleSemanticResource()
		task, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), resource, &interfaces.CreateSemanticUnderstandingTaskRequest{
			IncludeSampleRows: true,
			SamplePolicy:      &interfaces.SemanticUnderstandingSamplePolicy{Masked: false, MaxRows: 2},
		})
		require.NoError(t, err)
		resourceDataService.EXPECT().
			QueryWithPaging(gomock.Any(), resource, gomock.Any()).
			Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{}}, nil)

		service := &semanticUnderstandingTaskService{rds: resourceDataService}
		require.NoError(t, service.attachUnmaskedSampleRows(context.Background(), resource, task))
		var payload map[string]json.RawMessage
		require.NoError(t, jsoncodec.Unmarshal([]byte(task.Input), &payload))
		require.Contains(t, payload, "sample_rows")
		var sampleRows []map[string]any
		require.NoError(t, jsoncodec.Unmarshal(payload["sample_rows"], &sampleRows))
		assert.NotNil(t, sampleRows)
		assert.Empty(t, sampleRows)
		var input interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(task.Input), &input))
		assert.Equal(t, interfaces.SemanticUnderstandingSampleStatusNoRows, input.SampleContext.Status)
		assert.Empty(t, input.SampleContext.OmittedFields)
	})

	t.Run("treats nil entries from a successful query as no rows", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		resourceDataService := vmock.NewMockResourceDataService(ctrl)
		resource := sampleSemanticResource()
		task, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), resource, &interfaces.CreateSemanticUnderstandingTaskRequest{
			IncludeSampleRows: true,
			SamplePolicy:      &interfaces.SemanticUnderstandingSamplePolicy{Masked: false, MaxRows: 2},
		})
		require.NoError(t, err)
		resourceDataService.EXPECT().
			QueryWithPaging(gomock.Any(), resource, gomock.Any()).
			Return(&interfaces.ResourceDataQueryResult{Entries: nil}, nil)

		service := &semanticUnderstandingTaskService{rds: resourceDataService}
		require.NoError(t, service.attachUnmaskedSampleRows(context.Background(), resource, task))
		var input interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(task.Input), &input))
		assert.NotNil(t, input.SampleRows)
		assert.Empty(t, input.SampleRows)
		assert.Equal(t, interfaces.SemanticUnderstandingSampleStatusNoRows, input.SampleContext.Status)
	})

	t.Run("marks samples as payload limited when no queried row fits the payload cap", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		resourceDataService := vmock.NewMockResourceDataService(ctrl)
		resource := sampleSemanticResource()
		resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{
			Name:         "payload",
			OriginalName: "payload",
			Type:         interfaces.DataType_Json,
		})
		task, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), resource, &interfaces.CreateSemanticUnderstandingTaskRequest{
			IncludeSampleRows: true,
			SamplePolicy:      &interfaces.SemanticUnderstandingSamplePolicy{Masked: false, MaxRows: 2},
		})
		require.NoError(t, err)
		oversizedValue := make([]any, 2000)
		for index := range oversizedValue {
			oversizedValue[index] = strings.Repeat("a", interfaces.MaxSemanticUnderstandingSampleValueRunes)
		}
		resourceDataService.EXPECT().
			QueryWithPaging(gomock.Any(), resource, gomock.Any()).
			Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"payload": oversizedValue}}}, nil)

		service := &semanticUnderstandingTaskService{rds: resourceDataService}
		require.NoError(t, service.attachUnmaskedSampleRows(context.Background(), resource, task))
		var input interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(task.Input), &input))
		assert.NotNil(t, input.SampleRows)
		assert.Empty(t, input.SampleRows)
		assert.Equal(t, interfaces.SemanticUnderstandingSampleStatusPayloadLimited, input.SampleContext.Status)
	})

	assertTaskCreatedWithoutSamples := func(t *testing.T, service *semanticUnderstandingTaskService, resourceID string, expectedStatus string) {
		t.Helper()
		got, err := service.CreateResourceTask(context.Background(), resourceID, &interfaces.CreateSemanticUnderstandingTaskRequest{
			IncludeSampleRows: true,
			SamplePolicy:      &interfaces.SemanticUnderstandingSamplePolicy{Masked: false, MaxRows: 2},
		})

		require.NoError(t, err)
		require.NotNil(t, got)
		var input interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(got.Input), &input))
		assert.Empty(t, input.SampleRows)
		assert.Equal(t, expectedStatus, input.SampleContext.Status)
	}

	t.Run("creates a task when sample query fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		resourceService := vmock.NewMockResourceService(ctrl)
		// 任务的授权判在它所属的目录上（bkn-studio#342）；这些用例验的是别的东西。
		resourceService.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil).AnyTimes()
		catalogService := vmock.NewMockCatalogService(ctrl)
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
			Return(true, nil, nil).AnyTimes()
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
			Return(true, nil, nil).AnyTimes()
		resourceDataService := vmock.NewMockResourceDataService(ctrl)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		resource := sampleSemanticResource()
		resourceService.EXPECT().InternalGetByID(gomock.Any(), nil, resource.ID).Return(resource, nil)
		resourceDataService.EXPECT().QueryWithPaging(gomock.Any(), resource, gomock.Any()).
			Return(nil, errors.New("query unavailable"))
		taskAccess.EXPECT().FindActiveByInputHash(gomock.Any(), interfaces.SemanticUnderstandingTaskScopeResource, gomock.Any()).Return(nil, nil)
		taskAccess.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)

		service := &semanticUnderstandingTaskService{rs: resourceService, rds: resourceDataService, suta: taskAccess, cs: catalogService}
		assertTaskCreatedWithoutSamples(t, service, resource.ID, interfaces.SemanticUnderstandingSampleStatusUnavailable)
	})

	t.Run("creates a task when sample query returns an HTTP error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		resourceService := vmock.NewMockResourceService(ctrl)
		// 任务的授权判在它所属的目录上（bkn-studio#342）；这些用例验的是别的东西。
		resourceService.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil).AnyTimes()
		catalogService := vmock.NewMockCatalogService(ctrl)
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
			Return(true, nil, nil).AnyTimes()
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
			Return(true, nil, nil).AnyTimes()
		resourceDataService := vmock.NewMockResourceDataService(ctrl)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		resource := sampleSemanticResource()
		resourceService.EXPECT().InternalGetByID(gomock.Any(), nil, resource.ID).Return(resource, nil)
		resourceDataService.EXPECT().QueryWithPaging(gomock.Any(), resource, gomock.Any()).
			Return(nil, httperrors.NewHTTPError(context.Background(), http.StatusTooManyRequests, verrors.VegaBackend_Query_ConcurrencyLimitExceeded))
		taskAccess.EXPECT().FindActiveByInputHash(gomock.Any(), interfaces.SemanticUnderstandingTaskScopeResource, gomock.Any()).Return(nil, nil)
		taskAccess.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)

		service := &semanticUnderstandingTaskService{rs: resourceService, rds: resourceDataService, suta: taskAccess, cs: catalogService}
		assertTaskCreatedWithoutSamples(t, service, resource.ID, interfaces.SemanticUnderstandingSampleStatusUnavailable)
	})

	t.Run("creates a task when the resource is not queryable", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		resourceService := vmock.NewMockResourceService(ctrl)
		// 任务的授权判在它所属的目录上（bkn-studio#342）；这些用例验的是别的东西。
		resourceService.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil).AnyTimes()
		catalogService := vmock.NewMockCatalogService(ctrl)
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
			Return(true, nil, nil).AnyTimes()
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
			Return(true, nil, nil).AnyTimes()
		resourceDataService := vmock.NewMockResourceDataService(ctrl)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		resource := sampleSemanticResource()
		resource.Enabled = false
		resource.SchemaDefinition = []*interfaces.Property{
			{Name: "attachmentBlob", OriginalName: "attachment_blob", Type: interfaces.DataType_Binary},
			{Name: "shape", OriginalName: "shape", Type: interfaces.DataType_Other},
		}
		resourceService.EXPECT().InternalGetByID(gomock.Any(), nil, resource.ID).Return(resource, nil)
		taskAccess.EXPECT().FindActiveByInputHash(gomock.Any(), interfaces.SemanticUnderstandingTaskScopeResource, gomock.Any()).Return(nil, nil)
		taskAccess.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)

		service := &semanticUnderstandingTaskService{rs: resourceService, rds: resourceDataService, suta: taskAccess, cs: catalogService}
		assertTaskCreatedWithoutSamples(t, service, resource.ID, interfaces.SemanticUnderstandingSampleStatusAllFieldsOmittedByPolicy)
	})

	t.Run("reuses a degraded task for a later identical request", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		resourceService := vmock.NewMockResourceService(ctrl)
		// 任务的授权判在它所属的目录上（bkn-studio#342）；这些用例验的是别的东西。
		resourceService.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil).AnyTimes()
		catalogService := vmock.NewMockCatalogService(ctrl)
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
			Return(true, nil, nil).AnyTimes()
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
			Return(true, nil, nil).AnyTimes()
		resourceDataService := vmock.NewMockResourceDataService(ctrl)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		resource := sampleSemanticResource()
		resourceService.EXPECT().InternalGetByID(gomock.Any(), nil, resource.ID).Return(resource, nil).Times(2)

		queryCount := 0
		resourceDataService.EXPECT().QueryWithPaging(gomock.Any(), resource, gomock.Any()).
			DoAndReturn(func(context.Context, *interfaces.Resource, *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				queryCount++
				if queryCount == 1 {
					return nil, errors.New("query unavailable")
				}
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"order_id": "o-1"}}}, nil
			}).
			Times(2)

		var createdTask *interfaces.SemanticUnderstandingTask
		var firstInputHash string
		findCount := 0
		taskAccess.EXPECT().FindActiveByInputHash(gomock.Any(), interfaces.SemanticUnderstandingTaskScopeResource, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ string, inputHash string) (*interfaces.SemanticUnderstandingTask, error) {
				findCount++
				if findCount == 1 {
					firstInputHash = inputHash
					return nil, nil //nolint:nilnil // Nil result represents an expected absence condition.
				}
				assert.Equal(t, firstInputHash, inputHash)
				return createdTask, nil
			}).
			Times(2)
		taskAccess.EXPECT().Create(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, task *interfaces.SemanticUnderstandingTask) error {
				createdTask = task
				return nil
			})

		service := &semanticUnderstandingTaskService{rs: resourceService, rds: resourceDataService, suta: taskAccess, cs: catalogService}
		req := &interfaces.CreateSemanticUnderstandingTaskRequest{
			IncludeSampleRows: true,
			SamplePolicy:      &interfaces.SemanticUnderstandingSamplePolicy{Masked: false, MaxRows: 2},
		}
		firstTask, err := service.CreateResourceTask(context.Background(), resource.ID, req)
		require.NoError(t, err)
		var firstInput interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(firstTask.Input), &firstInput))
		assert.Empty(t, firstInput.SampleRows)

		secondTask, err := service.CreateResourceTask(context.Background(), resource.ID, req)
		require.NoError(t, err)
		assert.Same(t, firstTask, secondTask)
		var secondInput interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(secondTask.Input), &secondInput))
		assert.Empty(t, secondInput.SampleRows)
	})
}

func TestLimitSemanticUnderstandingSampleRows(t *testing.T) {
	t.Run("truncates long text and nested values", func(t *testing.T) {
		longValue := strings.Repeat("测", interfaces.MaxSemanticUnderstandingSampleValueRunes+1)
		rows, truncated, err := limitSemanticUnderstandingSampleRows([]map[string]any{{
			"text":  longValue,
			"bytes": []byte{0x01, 0x02, 0x03},
			"nested": map[string]any{
				"text":   longValue,
				"bytes":  []byte{0x01, 0x02, 0x03},
				"values": []any{longValue, []byte{0x01, 0x02, 0x03}},
			},
		}}, nil)

		require.NoError(t, err)
		assert.False(t, truncated)
		expectedText := strings.Repeat("测", interfaces.MaxSemanticUnderstandingSampleValueRunes-1) + "…"
		assert.Equal(t, expectedText, rows[0]["text"])
		assert.NotContains(t, rows[0], "bytes")
		nested := rows[0]["nested"].(map[string]any)
		assert.Equal(t, expectedText, nested["text"])
		assert.NotContains(t, nested, "bytes")
		assert.Equal(t, []any{expectedText}, nested["values"])
	})

	t.Run("omits binary schema fields regardless of their value encoding", func(t *testing.T) {
		schema := []*interfaces.Property{
			{Name: "attachment_blob", OriginalName: "attachment_blob", Type: interfaces.DataType_Binary},
			{Name: "legacy_blob", OriginalName: "legacy_blob", Type: interfaces.DataType_Binary},
			{Name: "note", OriginalName: "note", Type: interfaces.DataType_Text},
		}
		rows, truncated, err := limitSemanticUnderstandingSampleRows([]map[string]any{
			{"attachment_blob": string([]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06}), "legacy_blob": []byte{0x07}, "note": "kept"},
			{"attachment_blob": string([]byte{0x00, 0x01, 0xff}), "legacy_blob": []byte{0x08}, "note": "kept"},
			{"attachment_blob": []byte{0x01, 0x02, 0x03}, "legacy_blob": []byte{0x09}, "note": "kept"},
		}, schema)

		require.NoError(t, err)
		assert.False(t, truncated)
		require.Len(t, rows, 3)
		for _, row := range rows {
			assert.NotContains(t, row, "attachment_blob")
			assert.NotContains(t, row, "legacy_blob")
			assert.Equal(t, "kept", row["note"])
		}
	})

	t.Run("omits other schema fields", func(t *testing.T) {
		schema := []*interfaces.Property{
			{Name: "shape", OriginalName: "shape", OriginalType: "geometry", Type: interfaces.DataType_Other},
			{Name: "note", OriginalType: "text", Type: interfaces.DataType_Text},
		}
		rows, truncated, err := limitSemanticUnderstandingSampleRows([]map[string]any{{
			"shape": string([]byte{0x01, 0x02, 0x03}),
			"note":  "kept",
		}}, schema)

		require.NoError(t, err)
		assert.False(t, truncated)
		require.Len(t, rows, 1)
		assert.NotContains(t, rows[0], "shape")
		assert.Equal(t, "kept", rows[0]["note"])
	})

	t.Run("excludes vectors before enforcing the payload budget without mutating source rows", func(t *testing.T) {
		schema := []*interfaces.Property{
			{Name: "embedding", OriginalName: "embedding_vector", Type: interfaces.DataType_Vector},
		}
		source := []map[string]any{{
			"embedding_vector": make([]float32, interfaces.MaxSemanticUnderstandingSamplePayloadBytes),
			"note":             "kept",
		}}
		rows, truncated, err := limitSemanticUnderstandingSampleRows(source, schema)
		require.NoError(t, err)
		assert.False(t, truncated)
		require.Len(t, rows, 1)
		assert.Equal(t, map[string]any{"note": "kept"}, rows[0])
		assert.Contains(t, source[0], "embedding_vector")
	})

	t.Run("drops trailing rows when the payload exceeds the limit", func(t *testing.T) {
		rows := make([]map[string]any, interfaces.MaxSemanticUnderstandingSampleRows)
		for rowIndex := range rows {
			rows[rowIndex] = make(map[string]any, 60)
			for fieldIndex := 0; fieldIndex < 60; fieldIndex++ {
				rows[rowIndex][fmt.Sprintf("field_%d", fieldIndex)] = strings.Repeat("a", interfaces.MaxSemanticUnderstandingSampleValueRunes)
			}
		}

		limited, truncated, err := limitSemanticUnderstandingSampleRows(rows, nil)

		require.NoError(t, err)
		assert.True(t, truncated)
		assert.NotEmpty(t, limited)
		assert.Less(t, len(limited), len(rows))
		payload, err := jsoncodec.Marshal(limited, json.DefaultOptionsV1())
		require.NoError(t, err)
		assert.LessOrEqual(t, len(payload), interfaces.MaxSemanticUnderstandingSamplePayloadBytes)
	})

	t.Run("keeps no more than the configured row limit", func(t *testing.T) {
		rows := make([]map[string]any, interfaces.MaxSemanticUnderstandingSampleRows+1)
		for index := range rows {
			rows[index] = map[string]any{"id": index}
		}

		limited, truncated, err := limitSemanticUnderstandingSampleRows(rows, nil)

		require.NoError(t, err)
		assert.False(t, truncated)
		assert.Len(t, limited, interfaces.MaxSemanticUnderstandingSampleRows)
	})
}

func TestSemanticUnderstandingTaskServiceStatusUpdates(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
	permRS := vmock.NewMockResourceService(ctrl)
	permRS.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	permRS.EXPECT().InternalGetByID(gomock.Any(), nil, gomock.Any()).Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r-1"}}, nil).AnyTimes()
	permCS := vmock.NewMockCatalogService(ctrl)
	permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
	permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
	permCS.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c-1"}}, nil).AnyTimes()
	service := &semanticUnderstandingTaskService{suta: taskAccess, rs: permRS, cs: permCS}

	taskAccess.EXPECT().
		MarkRunning(gomock.Any(), "semantic-task-1", gomock.Any()).
		Return(true, nil)

	running, err := service.InternalMarkRunning(context.Background(), "semantic-task-1")
	require.NoError(t, err)
	assert.True(t, running)

	taskAccess.EXPECT().
		MarkCompleted(gomock.Any(), nil, "semantic-task-1", `{"confidence":0.8}`, 0.8, `{"fields":[]}`, gomock.Any()).
		Return(true, nil)

	completed, err := service.InternalMarkCompleted(context.Background(), nil, "semantic-task-1", `{"confidence":0.8}`, 0.8, `{"fields":[]}`)
	require.NoError(t, err)
	assert.True(t, completed)
}

func TestSemanticUnderstandingTaskServiceGetByID(t *testing.T) {
	t.Run("rejects detail without task_manage before checking query_data", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		catalogService := vmock.NewMockCatalogService(ctrl)
		resourceService := vmock.NewMockResourceService(ctrl)
		service := &semanticUnderstandingTaskService{suta: taskAccess, cs: catalogService, rs: resourceService}
		task := &interfaces.SemanticUnderstandingTask{ID: "task-1", CatalogID: "c-1", ResourceID: "r-1", Input: "stored input"}
		taskAccess.EXPECT().GetByID(gomock.Any(), nil, task.ID).Return(task, nil)
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), task.CatalogID,
			[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(false, nil, nil)

		got, err := service.GetByID(context.Background(), task.ID)

		require.Error(t, err)
		assert.True(t, interfaces.IsPermissionRefusal(err))
		assert.Nil(t, got)
		assert.Equal(t, "stored input", task.Input)
	})

	for _, tc := range []struct {
		name          string
		resourceID    string
		emptyInput    bool
		permissionErr error
		wantInput     bool
		wantErr       bool
	}{
		{name: "retains input with query_data", resourceID: "r-1", wantInput: true},
		{name: "clears input without query_data", resourceID: "r-1", permissionErr: httperrors.NewHTTPError(context.Background(), http.StatusForbidden, httperrors.PublicError_Forbidden)},
		{name: "clears input for deleted resource", resourceID: "r-1", permissionErr: httperrors.NewHTTPError(context.Background(), http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)},
		{name: "clears input for wrapped deleted resource error", resourceID: "r-1", permissionErr: fmt.Errorf("resource check: %w", httperrors.NewHTTPError(context.Background(), http.StatusNotFound, verrors.VegaBackend_Resource_NotFound))},
		{name: "propagates authorization failure", resourceID: "r-1", permissionErr: errors.New("authorization unavailable"), wantErr: true},
		{name: "propagates resource read failure", resourceID: "r-1", permissionErr: httperrors.NewHTTPError(context.Background(), http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_GetFailed), wantErr: true},
		{name: "propagates unrelated not found", resourceID: "r-1", permissionErr: httperrors.NewHTTPError(context.Background(), http.StatusNotFound, verrors.VegaBackend_Catalog_NotFound), wantErr: true},
		{name: "clears input without a resource"},
		{name: "skips query_data check for empty input", resourceID: "r-1", emptyInput: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
			resourceService := vmock.NewMockResourceService(ctrl)
			catalogService := vmock.NewMockCatalogService(ctrl)
			userService := vmock.NewMockUserMgmtService(ctrl)
			service := &semanticUnderstandingTaskService{suta: taskAccess, rs: resourceService, cs: catalogService, ums: userService}
			task := &interfaces.SemanticUnderstandingTask{
				ID: "task-1", CatalogID: "c-1", ResourceID: tc.resourceID,
				Input:  `{"sample_rows":[{"order_id":"sample-order"}]}`,
				Status: interfaces.SemanticUnderstandingTaskStatusPending,
			}
			if tc.emptyInput {
				task.Input = ""
			}
			originalInput := task.Input
			taskAccess.EXPECT().GetByID(gomock.Any(), nil, task.ID).Return(task, nil)
			catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), task.CatalogID,
				[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(true, nil, nil)
			if tc.resourceID != "" && !tc.emptyInput {
				resourceService.EXPECT().CheckResourcePermission(gomock.Any(), tc.resourceID,
					interfaces.OPERATION_TYPE_QUERY_DATA).Return(tc.permissionErr)
			}
			if !tc.wantErr {
				catalogService.EXPECT().InternalGetByIDs(gomock.Any(), []string{task.CatalogID}).Return(nil, nil)
				if tc.resourceID != "" {
					resourceService.EXPECT().InternalGetByIDs(gomock.Any(), []string{tc.resourceID}).Return(nil, nil)
				}
				userService.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
			}

			got, err := service.GetByID(context.Background(), task.ID)

			if tc.wantErr {
				assert.Equal(t, originalInput, task.Input)
				require.ErrorIs(t, err, tc.permissionErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Same(t, task, got)
			assert.Equal(t, "task-1", got.ID)
			assert.Equal(t, task.Status, got.Status)
			if tc.wantInput {
				assert.Equal(t, originalInput, got.Input)
			} else {
				assert.Empty(t, got.Input)
			}
		})
	}

	t.Run("enriches creator name", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		userMgmtService := vmock.NewMockUserMgmtService(ctrl)
		permRS := vmock.NewMockResourceService(ctrl)
		permRS.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		permRS.EXPECT().InternalGetByID(gomock.Any(), nil, gomock.Any()).Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r-1"}}, nil).AnyTimes()
		permCS := vmock.NewMockCatalogService(ctrl)
		permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
		permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
		permCS.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c-1"}}, nil).AnyTimes()
		service := &semanticUnderstandingTaskService{suta: taskAccess, ums: userMgmtService, rs: permRS, cs: permCS}
		task := &interfaces.SemanticUnderstandingTask{
			ID:      "semantic-task-1",
			Creator: interfaces.AccountInfo{ID: "u1", Type: interfaces.ACCESSOR_TYPE_USER},
		}

		taskAccess.EXPECT().GetByID(gomock.Any(), nil, "semantic-task-1").Return(task, nil)
		userMgmtService.EXPECT().
			GetAccountNames(gomock.Any(), []*interfaces.AccountInfo{&task.Creator}).
			DoAndReturn(func(_ context.Context, accountInfos []*interfaces.AccountInfo) error {
				accountInfos[0].Name = "Alice"
				return nil
			})

		got, err := service.GetByID(context.Background(), "semantic-task-1")

		require.NoError(t, err)
		require.Same(t, task, got)
		assert.Equal(t, "Alice", got.Creator.Name)
	})

	t.Run("returns not found when task is missing", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		permRS := vmock.NewMockResourceService(ctrl)
		permRS.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		permRS.EXPECT().InternalGetByID(gomock.Any(), nil, gomock.Any()).Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r-1"}}, nil).AnyTimes()
		permCS := vmock.NewMockCatalogService(ctrl)
		permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
		permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
		permCS.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c-1"}}, nil).AnyTimes()
		service := &semanticUnderstandingTaskService{suta: taskAccess, rs: permRS, cs: permCS}

		taskAccess.EXPECT().GetByID(gomock.Any(), nil, "missing").Return(nil, nil)

		got, err := service.GetByID(context.Background(), "missing")

		assert.Nil(t, got)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "NotFound")
	})

	t.Run("keeps task when account lookup fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		userMgmtService := vmock.NewMockUserMgmtService(ctrl)
		permRS := vmock.NewMockResourceService(ctrl)
		permRS.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		permRS.EXPECT().InternalGetByID(gomock.Any(), nil, gomock.Any()).Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r-1"}}, nil).AnyTimes()
		permCS := vmock.NewMockCatalogService(ctrl)
		permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
		permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
		permCS.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c-1"}}, nil).AnyTimes()
		service := &semanticUnderstandingTaskService{suta: taskAccess, ums: userMgmtService, rs: permRS, cs: permCS}
		task := &interfaces.SemanticUnderstandingTask{ID: "semantic-task-2"}

		taskAccess.EXPECT().GetByID(gomock.Any(), nil, "semantic-task-2").Return(task, nil)
		userMgmtService.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(errors.New("user service down"))

		got, err := service.GetByID(context.Background(), "semantic-task-2")

		require.NoError(t, err)
		assert.Equal(t, "semantic-task-2", got.ID)
	})
}

func TestSemanticUnderstandingTaskServicePopulatesReferenceNames(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
	catalogService := vmock.NewMockCatalogService(ctrl)
	catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
		Return(true, nil, nil).AnyTimes()
	catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
		Return(true, nil, nil).AnyTimes()
	catalogService.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-2"}}, nil).AnyTimes()
	resourceService := vmock.NewMockResourceService(ctrl)
	resourceService.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil).AnyTimes()
	resourceService.EXPECT().InternalGetByID(gomock.Any(), nil, gomock.Any()).
		Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-2"}}, nil).AnyTimes()
	// This case verifies name enrichment; list authorization returns its catalog.
	catalogService.EXPECT().ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"catalog-1"}, nil).AnyTimes()
	userMgmtService := vmock.NewMockUserMgmtService(ctrl)
	service := &semanticUnderstandingTaskService{
		suta: taskAccess,
		cs:   catalogService,
		rs:   resourceService,
		ums:  userMgmtService,
	}

	t.Run("list batches current page reference ids", func(t *testing.T) {
		tasks := []*interfaces.SemanticUnderstandingTaskSummary{
			{ID: "task-1", CatalogID: "catalog-1", ResourceID: "resource-1"},
			{ID: "task-2", CatalogID: "catalog-1", ResourceID: "resource-1"},
		}
		taskAccess.EXPECT().List(gomock.Any(), gomock.Any()).Return(tasks, int64(2), nil)
		catalogService.EXPECT().ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"catalog-1"}, nil).AnyTimes()
		catalogService.EXPECT().ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"catalog-1"}, nil).AnyTimes()
		resourceService.EXPECT().InternalGetByIDs(gomock.Any(), []string{"resource-1"}).Return(map[string]*interfaces.Resource{"resource-1": {EntityMetadata: interfaces.EntityMetadata{ID: "resource-1", Name: "资源一"}}}, nil)
		catalogService.EXPECT().InternalGetByIDs(gomock.Any(), []string{"catalog-1"}).Return(map[string]*interfaces.Catalog{"catalog-1": {EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1", Name: "目录一"}}}, nil)

		got, _, err := service.List(context.Background(), interfaces.SemanticUnderstandingTaskQueryParams{})

		require.NoError(t, err)
		assert.Equal(t, "资源一", got[0].ResourceName)
		assert.Equal(t, "目录一", got[1].CatalogName)
	})

	t.Run("get populates reference names", func(t *testing.T) {
		task := &interfaces.SemanticUnderstandingTask{ID: "task-3", CatalogID: "catalog-2", ResourceID: "resource-2"}
		taskAccess.EXPECT().GetByID(gomock.Any(), nil, "task-3").Return(task, nil)
		resourceService.EXPECT().InternalGetByIDs(gomock.Any(), []string{"resource-2"}).Return(map[string]*interfaces.Resource{"resource-2": {EntityMetadata: interfaces.EntityMetadata{ID: "resource-2", Name: "资源二"}}}, nil)
		catalogService.EXPECT().InternalGetByIDs(gomock.Any(), []string{"catalog-2"}).Return(map[string]*interfaces.Catalog{"catalog-2": {EntityMetadata: interfaces.EntityMetadata{ID: "catalog-2", Name: "目录二"}}}, nil)
		userMgmtService.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		got, err := service.GetByID(context.Background(), "task-3")

		require.NoError(t, err)
		assert.Equal(t, "资源二", got.ResourceName)
		assert.Equal(t, "目录二", got.CatalogName)
	})

	t.Run("list keeps tasks when reference lookup fails", func(t *testing.T) {
		tasks := []*interfaces.SemanticUnderstandingTaskSummary{{ID: "task-4", CatalogID: "catalog-3", ResourceID: "resource-3"}}
		taskAccess.EXPECT().List(gomock.Any(), gomock.Any()).Return(tasks, int64(1), nil)
		resourceService.EXPECT().InternalGetByIDs(gomock.Any(), []string{"resource-3"}).Return(nil, errors.New("resource service down"))
		catalogService.EXPECT().InternalGetByIDs(gomock.Any(), []string{"catalog-3"}).Return(map[string]*interfaces.Catalog{"catalog-3": {EntityMetadata: interfaces.EntityMetadata{ID: "catalog-3", Name: "目录三"}}}, nil)

		got, total, err := service.List(context.Background(), interfaces.SemanticUnderstandingTaskQueryParams{})

		require.NoError(t, err)
		assert.Equal(t, int64(1), total)
		assert.Equal(t, "task-4", got[0].ID)
		assert.Empty(t, got[0].ResourceName)
		assert.Equal(t, "目录三", got[0].CatalogName)
	})
}

func TestSemanticUnderstandingTaskServiceDeleteByIDs(t *testing.T) {
	t.Run("checks a shared catalog only once", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		catalogService := vmock.NewMockCatalogService(ctrl)
		service := &semanticUnderstandingTaskService{suta: taskAccess, cs: catalogService}

		ids := []string{"task-1", "task-2"}
		taskAccess.EXPECT().GetByIDs(gomock.Any(), ids).Return(map[string]*interfaces.SemanticUnderstandingTask{
			"task-1": {
				ID: "task-1", CatalogID: "catalog-1", Status: interfaces.SemanticUnderstandingTaskStatusCompleted,
			},
			"task-2": {
				ID: "task-2", CatalogID: "catalog-1", Status: interfaces.SemanticUnderstandingTaskStatusFailed,
			},
		}, nil)
		catalogService.EXPECT().CheckCatalogPermission(gomock.Any(), "catalog-1",
			[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(true, nil, nil).Times(1)
		taskAccess.EXPECT().DeleteByIDs(gomock.Any(), ids).Return(int64(2), nil)

		require.NoError(t, service.DeleteByIDs(context.Background(), ids, false))
	})

	t.Run("deletes completed tasks and ignores missing ids", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		permRS := vmock.NewMockResourceService(ctrl)
		permRS.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		permRS.EXPECT().InternalGetByID(gomock.Any(), nil, gomock.Any()).Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r-1"}}, nil).AnyTimes()
		permCS := vmock.NewMockCatalogService(ctrl)
		permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
		permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
		permCS.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c-1"}}, nil).AnyTimes()
		service := &semanticUnderstandingTaskService{suta: taskAccess, rs: permRS, cs: permCS}

		taskAccess.EXPECT().
			GetByIDs(gomock.Any(), []string{"task-1", "missing", "task-2"}).
			Return(map[string]*interfaces.SemanticUnderstandingTask{
				"task-1": {ID: "task-1", Status: interfaces.SemanticUnderstandingTaskStatusCompleted},
				"task-2": {ID: "task-2", Status: interfaces.SemanticUnderstandingTaskStatusFailed},
			}, nil)
		taskAccess.EXPECT().
			DeleteByIDs(gomock.Any(), []string{"task-1", "task-2"}).
			Return(int64(2), nil)

		err := service.DeleteByIDs(context.Background(), []string{"task-1", "missing", "task-2"}, true)

		require.NoError(t, err)
	})

	t.Run("rejects pending or running tasks", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		permRS := vmock.NewMockResourceService(ctrl)
		permRS.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		permRS.EXPECT().InternalGetByID(gomock.Any(), nil, gomock.Any()).Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r-1"}}, nil).AnyTimes()
		permCS := vmock.NewMockCatalogService(ctrl)
		permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
		permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
		permCS.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c-1"}}, nil).AnyTimes()
		service := &semanticUnderstandingTaskService{suta: taskAccess, rs: permRS, cs: permCS}

		taskAccess.EXPECT().
			GetByIDs(gomock.Any(), []string{"task-1", "task-2"}).
			Return(map[string]*interfaces.SemanticUnderstandingTask{
				"task-1": {ID: "task-1", Status: interfaces.SemanticUnderstandingTaskStatusPending},
				"task-2": {ID: "task-2", Status: interfaces.SemanticUnderstandingTaskStatusCompleted},
			}, nil)

		err := service.DeleteByIDs(context.Background(), []string{"task-1", "task-2"}, false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "HasRunningExecution")
	})

	t.Run("rejects missing tasks when ignore missing is false", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		taskAccess := vmock.NewMockSemanticUnderstandingTaskAccess(ctrl)
		permRS := vmock.NewMockResourceService(ctrl)
		permRS.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		permRS.EXPECT().InternalGetByID(gomock.Any(), nil, gomock.Any()).Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r-1"}}, nil).AnyTimes()
		permCS := vmock.NewMockCatalogService(ctrl)
		permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
		permCS.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(true, nil, nil).AnyTimes()
		permCS.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c-1"}}, nil).AnyTimes()
		service := &semanticUnderstandingTaskService{suta: taskAccess, rs: permRS, cs: permCS}

		taskAccess.EXPECT().
			GetByIDs(gomock.Any(), []string{"task-1", "missing"}).
			Return(map[string]*interfaces.SemanticUnderstandingTask{
				"task-1": {ID: "task-1", Status: interfaces.SemanticUnderstandingTaskStatusCompleted},
			}, nil)

		err := service.DeleteByIDs(context.Background(), []string{"task-1", "missing"}, false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "NotFound")
		assert.Contains(t, err.Error(), "missing")
	})
}

func TestNormalizeResourceSemanticUnderstandingRequest(t *testing.T) {
	t.Run("new task stores complete attribute snapshot with numeric precision", func(t *testing.T) {
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, CatalogID: "catalog-1", Category: "table", SourceIdentifier: "orders", SchemaDefinition: []*interfaces.Property{{Name: "id", Type: "integer", Attributes: map[string]any{"limit": json.Number("9007199254740993"), "nested": map[string]any{"nullable": true}}}}}
		task, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), resource, &interfaces.CreateSemanticUnderstandingTaskRequest{ApplyMode: "dry_run"})
		require.NoError(t, err)
		var snapshot interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(task.Input), &snapshot))
		require.Len(t, snapshot.Resource.SchemaDefinition, 1)
		assert.Equal(t, json.Number("9007199254740993"), snapshot.Resource.SchemaDefinition[0].Attributes["limit"])
		assert.Equal(t, map[string]any{"nullable": true}, snapshot.Resource.SchemaDefinition[0].Attributes["nested"])
	})

	t.Run("language is captured and included in the input hash for all apply modes", func(t *testing.T) {
		for _, mode := range []string{"dry_run", "fill_empty", "force"} {
			resource := sampleSemanticResource()
			var previousHash string
			for _, language := range []string{"en-US", "zh-CN"} {
				req := &interfaces.CreateSemanticUnderstandingTaskRequest{Language: language, ApplyMode: mode}
				got, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), resource, req)
				require.NoError(t, err)
				var input interfaces.SemanticUnderstandingResourceAgentInput
				require.NoError(t, jsoncodec.Unmarshal([]byte(got.Input), &input))
				assert.Equal(t, language, input.Options.Language)
				assert.Equal(t, mode, input.Options.ApplyMode)
				assert.Equal(t, resource.ID, input.Resource.ID)
				assert.Equal(t, resource.SchemaDefinition[0].Name, input.Resource.SchemaDefinition[0].Name)
				assert.Equal(t, "order table", input.Resource.Description)
				assert.Nil(t, req.ConfidenceThreshold)
				assert.NotEqual(t, previousHash, got.InputHash)
				previousHash = got.InputHash
			}
		}
	})

	t.Run("falls back to configured service language without a request context language", func(t *testing.T) {
		previous := i18n.DefaultLanguage
		t.Cleanup(func() { i18n.DefaultLanguage = previous })
		i18n.DefaultLanguage = i18n.AmericanEnglish
		got, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), sampleSemanticResource(), nil)
		require.NoError(t, err)
		var input interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(got.Input), &input))
		assert.Equal(t, "en-US", input.Options.Language)
	})

	t.Run("defaults optional values", func(t *testing.T) {
		got, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), sampleSemanticResource(), nil)

		require.NoError(t, err)
		assert.Equal(t, interfaces.SemanticUnderstandingTaskScopeResource, got.Scope)
		assert.Equal(t, "catalog-1", got.CatalogID)
		assert.Equal(t, "resource-1", got.ResourceID)
		assert.Equal(t, interfaces.SemanticUnderstandingApplyModeFillEmpty, got.ApplyMode)
		assert.Equal(t, interfaces.DefaultSemanticUnderstandingConfidenceThreshold, got.ConfidenceThreshold)
		assert.NotEmpty(t, got.Input)
		assert.NotEmpty(t, got.InputHash)
		var input interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(got.Input), &input))
		assert.Equal(t, interfaces.SemanticUnderstandingSampleStatusNotRequested, input.SampleContext.Status)
		assert.Empty(t, input.SampleContext.OmittedFields)
	})

	t.Run("accepts unmasked sample policy when including samples", func(t *testing.T) {
		got, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), sampleSemanticResource(), &interfaces.CreateSemanticUnderstandingTaskRequest{
			IncludeSampleRows: true,
			SamplePolicy:      &interfaces.SemanticUnderstandingSamplePolicy{Masked: false, MaxRows: 20},
		})

		require.NoError(t, err)
		assert.NotNil(t, got)
		var input interfaces.SemanticUnderstandingResourceAgentInput
		require.NoError(t, jsoncodec.Unmarshal([]byte(got.Input), &input))
		assert.Equal(t, interfaces.SemanticUnderstandingSampleStatusUnavailable, input.SampleContext.Status)
	})

	t.Run("rejects sample rows beyond the semantic understanding limit", func(t *testing.T) {
		got, err := normalizeResourceSemanticUnderstandingRequest(context.Background(), sampleSemanticResource(), &interfaces.CreateSemanticUnderstandingTaskRequest{
			IncludeSampleRows: true,
			SamplePolicy: &interfaces.SemanticUnderstandingSamplePolicy{
				Masked:  false,
				MaxRows: interfaces.MaxSemanticUnderstandingSampleRows + 1,
			},
		})

		require.Error(t, err)
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), "sample_policy.max_rows")
	})
}

func sampleSemanticResource() *interfaces.Resource {
	return &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{
			ID:          "resource-1",
			Name:        "orders",
			Description: "order table",
		},
		Enabled:          true,
		CatalogID:        "catalog-1",
		Category:         interfaces.ResourceCategoryTable,
		Schema:           "sales",
		SourceIdentifier: "orders",
		SchemaDefinition: []*interfaces.Property{
			{
				Name:                "order_id",
				Type:                interfaces.DataType_String,
				OriginalName:        "order_id",
				OriginalType:        "varchar",
				OriginalDescription: "order id",
			},
		},
	}
}
