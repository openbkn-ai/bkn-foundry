// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package resource_data

import (
	"errors"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	mock_interfaces "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestAuthorizeRelationFilters(t *testing.T) {
	target := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "customer"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable}
	scope := interfaces.RelationFilter{TargetResourceID: "customer", InputType: "string", Values: []string{"d"}, Stages: []interfaces.RelationFilterStage{{ResourceID: "department", FilterField: "dept", OutputField: "customer_id"}}}
	params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "customer_id", Operation: filter_condition.OperationRelationIn, Value: scope}}
	catalog := &interfaces.Catalog{ConnectorType: "mysql"}
	t.Run("authorize each source before resolving it", func(t *testing.T) {
		rs := mock_interfaces.NewMockResourceService(gomock.NewController(t))
		denied := errors.New("denied")
		rs.EXPECT().CheckResourcePermission(gomock.Any(), "department", interfaces.OPERATION_TYPE_QUERY_DATA).Return(denied)
		service := &resourceDataService{rs: rs}
		_, err := service.authorizeRelationFilters(t.Context(), target, catalog, params)
		require.ErrorIs(t, err, denied)
	})
	t.Run("different catalogs cannot execute a relational predicate", func(t *testing.T) {
		rs := mock_interfaces.NewMockResourceService(gomock.NewController(t))
		rs.EXPECT().CheckResourcePermission(gomock.Any(), "department", interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
		rs.EXPECT().InternalGetByID(gomock.Any(), nil, "department").Return(&interfaces.Resource{CatalogID: "other", Category: interfaces.ResourceCategoryTable}, nil)
		service := &resourceDataService{rs: rs}
		_, err := service.authorizeRelationFilters(t.Context(), target, catalog, params)
		require.Error(t, err)
	})
	t.Run("source query selects physical channel", func(t *testing.T) {
		params := *params
		require.NoError(t, configureRelationQuery(t.Context(), target, &params))
		require.NotNil(t, params.IgnoreLocalIndex)
		require.True(t, *params.IgnoreLocalIndex)
	})
}
