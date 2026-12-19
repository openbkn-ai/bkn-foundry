// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package resource_data

import (
	"context"
	"net/http"

	"github.com/mitchellh/mapstructure"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

func relationFilterNodes(cfg *interfaces.FilterCondCfg, found *[]*interfaces.FilterCondCfg) {
	if cfg == nil {
		return
	}
	if cfg.Operation == filter_condition.OperationRelationIn {
		*found = append(*found, cfg)
	}
	for _, child := range cfg.SubConds {
		relationFilterNodes(child, found)
	}
}

func relationQueryError(ctx context.Context, detail string) error {
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).WithErrorDetails(detail)
}

// configureRelationQuery selects the source execution channel before paging
// and schema validation. A local index cannot execute a relational constraint.
func configureRelationQuery(ctx context.Context, resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) error {
	cfg := params.FilterCondCfg
	if cfg == nil && params.FilterCondition != nil {
		if err := mapstructure.Decode(params.FilterCondition, &cfg); err != nil {
			// Existing validation reports invalid ordinary conditions.
			return nil
		}
	}
	var nodes []*interfaces.FilterCondCfg
	relationFilterNodes(cfg, &nodes)
	if len(nodes) == 0 {
		return nil
	}
	if resource.Category != interfaces.ResourceCategoryTable {
		return relationQueryError(ctx, "relation membership requires a physical table resource")
	}
	params.IgnoreLocalIndex = new(true)
	params.FilterCondCfg = cfg
	params.ActualFilterCond = nil
	return nil
}

// authorizeRelationFilters resolves all referenced resources through the
// normal query authorization checks. Only resolved source identifiers are
// available to the SQL condition builder.
func (rds *resourceDataService) authorizeRelationFilters(ctx context.Context, resource *interfaces.Resource, catalog *interfaces.Catalog, params *interfaces.ResourceDataQueryParams) (context.Context, error) {
	var nodes []*interfaces.FilterCondCfg
	relationFilterNodes(params.FilterCondCfg, &nodes)
	if len(nodes) == 0 {
		return ctx, nil
	}
	if resource.Category != interfaces.ResourceCategoryTable || (catalog.ConnectorType != "mysql" && catalog.ConnectorType != "mariadb" && catalog.ConnectorType != "postgresql") {
		return ctx, relationQueryError(ctx, "relation membership requires a supported SQL table catalog")
	}
	resources := map[string]*interfaces.Resource{}
	for _, node := range nodes {
		scope, err := filter_condition.ParseRelationFilter(node.Value)
		if err != nil || scope.TargetResourceID != resource.ID {
			return ctx, relationQueryError(ctx, "invalid relation membership scope")
		}
		for _, stage := range scope.Stages {
			if _, exists := resources[stage.ResourceID]; exists {
				continue
			}
			if err := rds.rs.CheckResourcePermission(ctx, stage.ResourceID, interfaces.OPERATION_TYPE_QUERY_DATA); err != nil {
				return ctx, err
			}
			source, err := rds.rs.InternalGetByID(ctx, nil, stage.ResourceID)
			if err != nil {
				return ctx, err
			}
			if source == nil || source.CatalogID != resource.CatalogID || source.Category != interfaces.ResourceCategoryTable {
				return ctx, relationQueryError(ctx, "relation membership sources must be physical tables in the target catalog")
			}
			if _, err := resourcelogic.EnsureResourceQueryable(ctx, source); err != nil {
				return ctx, err
			}
			resources[stage.ResourceID] = source
		}
	}
	params.ActualFilterCond = nil
	return filter_condition.WithRelationResources(ctx, resource.ID, resources), nil
}
