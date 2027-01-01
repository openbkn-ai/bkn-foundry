// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package resource_data

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

type queryViewService struct {
	resource *interfaces.Resource
	params   *interfaces.ResourceDataQueryParams
}

func (*queryViewService) ValidateRequest(context.Context, *interfaces.CreateResourceRequest) error {
	return nil
}

func (*queryViewService) Prepare(context.Context, *interfaces.CreateResourceRequest, *interfaces.Catalog) (*interfaces.PreparedLogicalView, error) {
	return nil, errors.New("preparation is not expected")
}

func (viewService *queryViewService) QueryWithPaging(_ context.Context, resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	viewService.resource = resource
	viewService.params = params
	return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": "row-1"}}, Paging: &interfaces.PagingResponse{}}, nil
}

func (*queryViewService) PreviewLogicalView(context.Context, *interfaces.CreateResourceRequest) (*interfaces.ResourcePreview, error) {
	return nil, errors.New("preview is not expected")
}

func (*queryViewService) DescribeLogicalView(*interfaces.Resource) interfaces.LogicalViewDetail {
	return interfaces.LogicalViewDetail{}
}

func (*queryViewService) LogicalViewChangedForBuild(*interfaces.Resource, *interfaces.PreparedLogicalView) bool {
	return false
}

func (*queryViewService) ValidateIndexSource(context.Context, *interfaces.Resource) error {
	return errors.New("index source validation is not expected")
}

func (*queryViewService) PrepareSQLQuery(ctx context.Context, _ *sb.SelectBuilder, _ []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
	return nil, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, httperrors.PublicError_NotImplemented)
}

func (*queryViewService) PrepareDSLQuery(ctx context.Context, _ map[string]any, _ *interfaces.Resource, _ interfaces.PagingMode) (*interfaces.PreparedDSLQuery, error) {
	return nil, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, httperrors.PublicError_NotImplemented)
}

func (*queryViewService) ValidateSQLCursor(context.Context, []*interfaces.Resource, any) error {
	return errors.New("SQL cursor validation is not expected")
}

func (*queryViewService) ValidateSQLCursorSources(context.Context, []*interfaces.Resource, any, *interfaces.Catalog, interfaces.TableConnector) error {
	return errors.New("SQL cursor source validation is not expected")
}

func (*queryViewService) ValidateRawDSLCursor(context.Context, *interfaces.Resource, any) error {
	return errors.New("DSL cursor validation is not expected")
}

func (*queryViewService) ValidateRawDSLCursorSource(context.Context, *interfaces.Resource, any) error {
	return errors.New("DSL cursor source validation is not expected")
}

func (*queryViewService) NormalizeSQLViewData(context.Context, *interfaces.Resource, *interfaces.ResourceDataQueryResult) error {
	return errors.New("SQL view result normalization is not expected")
}

func (*queryViewService) ApplySQLViewProbe(context.Context, *interfaces.SQLViewDraft, *interfaces.ResourceDataQueryResult, error) (*interfaces.PreparedSQLQuery, error) {
	return nil, errors.New("SQL view probe is not expected")
}

func (*queryViewService) FinishSQLViewDraft(context.Context, *interfaces.SQLViewDraft, *interfaces.ResourceDataQueryResult, error) error {
	return errors.New("SQL view draft completion is not expected")
}

func (*queryViewService) ProjectRawDSLResult(context.Context, any, *interfaces.ResourceDataQueryResult) (*interfaces.ResourceDataQueryResult, error) {
	return nil, errors.New("DSL result projection is not expected")
}

func TestResourceDataServiceQueryWithPagingUsesLogicalViewService(t *testing.T) {
	viewService := &queryViewService{}
	previous := resourcelogic.GetLogicalViewService()
	resourcelogic.SetLogicalViewService(viewService)
	t.Cleanup(func() { resourcelogic.SetLogicalViewService(previous) })

	ctrl := gomock.NewController(t)
	resources := vmock.NewMockResourceService(ctrl)
	resources.EXPECT().CheckResourcePermission(gomock.Any(), "view-1", interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
	service := &resourceDataService{rs: resources}
	view := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "view-1"}, Category: interfaces.ResourceCategoryLogicalView,
		Enabled: true, Status: interfaces.ResourceStatusActive,
		SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}},
	}
	params := &interfaces.ResourceDataQueryParams{}

	result, err := service.QueryWithPaging(context.Background(), view, params)

	require.NoError(t, err)
	assert.Same(t, view, viewService.resource)
	assert.Same(t, params, viewService.params)
	assert.Equal(t, []map[string]any{{"id": "row-1"}}, result.Entries)
}

func TestResourceDataServiceQueryWithPagingWithoutLogicalViewService(t *testing.T) {
	previous := resourcelogic.GetLogicalViewService()
	resourcelogic.SetLogicalViewService(nil)
	t.Cleanup(func() { resourcelogic.SetLogicalViewService(previous) })

	ctrl := gomock.NewController(t)
	resources := vmock.NewMockResourceService(ctrl)
	resources.EXPECT().CheckResourcePermission(gomock.Any(), "view-1", interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
	service := &resourceDataService{rs: resources}
	view := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "view-1"}, Category: interfaces.ResourceCategoryLogicalView,
		Enabled: true, Status: interfaces.ResourceStatusActive,
		SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}}}

	_, err := service.QueryWithPaging(context.Background(), view, &interfaces.ResourceDataQueryParams{})
	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusNotImplemented, httpErr.HTTPCode)
}
