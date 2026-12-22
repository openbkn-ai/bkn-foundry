// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package relation_permission

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/stretchr/testify/require"
)

type models struct {
	interfaces.ObjectTypeService
	objects map[string]*interfaces.ObjectType
}

func (m models) GetObjectTypeByID(_ context.Context, _ *sql.Tx, _, _, id string) (*interfaces.ObjectType, error) {
	return m.objects[id], nil
}
func (m models) EnrichDataPermissionModels(_ context.Context, _ []*interfaces.ObjectType) error {
	return nil
}

type relations struct {
	interfaces.RelationTypeAccess
	edges map[string]*interfaces.RelationType
}

func (m relations) GetRelationTypeByID(_ context.Context, _, _, id string) (*interfaces.RelationType, error) {
	return m.edges[id], nil
}

type permissions struct{ interfaces.PermissionService }

func (permissions) CheckPermission(context.Context, interfaces.PermissionResource, []string) error {
	return nil
}

type proxies struct{}

func (proxies) ResolveKNProxyBindings(_ context.Context, _ string, bindings []interfaces.KNProxyBinding) (*interfaces.KNProxyAccount, []interfaces.KNProxyBinding, error) {
	return &interfaces.KNProxyAccount{ProxyAccountID: "proxy", ProxyAccountType: "app"}, bindings, nil
}

type data struct {
	interfaces.VegaBackendAccess
	reads      int
	overBudget bool
	native     bool
	page       bool
	closed     []string
}

func (d *data) CloseResourceDataCursor(_ context.Context, cursor string, proxy bool) error {
	if !proxy {
		return errors.New("expected managed proxy when closing cursor")
	}
	d.closed = append(d.closed, cursor)
	return nil
}

func (d *data) GetResourcesByIDs(_ context.Context, ids []string, proxy bool) ([]*interfaces.VegaResource, error) {
	if !proxy || !d.native {
		return nil, errors.New("same-source execution unavailable")
	}
	resources := make([]*interfaces.VegaResource, 0, len(ids))
	for _, id := range ids {
		resources = append(resources, &interfaces.VegaResource{ID: id, Category: "table", CatalogID: "catalog"})
	}
	return resources, nil
}

func (*data) GetCatalogByID(context.Context, string) (*interfaces.Catalog, error) {
	return &interfaces.Catalog{ID: "catalog", Enabled: true, ConnectorType: "mysql"}, nil
}

func (d *data) QueryResourceData(ctx context.Context, id string, params *interfaces.ResourceDataQueryParams, proxy bool) (*interfaces.DatasetQueryResponse, error) {
	d.reads++
	if !proxy {
		return nil, errors.New("expected managed proxy")
	}
	if _, ok := interfaces.ProxyAccountFromContext(ctx); !ok {
		return nil, errors.New("missing proxy context")
	}
	if params.Paging.Cursor == "" && len(params.Sort) == 0 {
		return nil, errors.New("cursor query requires deterministic sorting")
	}
	if d.page {
		count := int64(3)
		cursor := "second-page"
		if params.Paging.Cursor == "" {
			return &interfaces.DatasetQueryResponse{
				Entries:    []map[string]any{{"result": "a"}, {"result": "a"}},
				TotalCount: &count, Paging: &interfaces.ResourceDataPagingResult{NextCursor: &cursor},
			}, nil
		}
		if params.Paging.Cursor != cursor || params.FilterCondition != nil || len(params.Sort) != 0 {
			return nil, errors.New("invalid continuation")
		}
		return &interfaces.DatasetQueryResponse{Entries: []map[string]any{{"result": "b"}}}, nil
	}
	if d.overBudget {
		count := int64(100001)
		return &interfaces.DatasetQueryResponse{TotalCount: &count}, nil
	}
	if id == "dep" {
		return &interfaces.DatasetQueryResponse{Entries: []map[string]any{{"region": "north"}, {"region": "north"}}}, nil
	}
	if id == "region" {
		return &interfaces.DatasetQueryResponse{Entries: []map[string]any{{"customer": "c1"}, {"customer": "c2"}}}, nil
	}
	return nil, errors.New("the final join key should not read target instances")
}

func object(id string, fields ...string) *interfaces.ObjectType {
	x := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: id, DataSource: &interfaces.ResourceInfo{Type: "resource", ID: id}}}
	for _, f := range fields {
		x.DataProperties = append(x.DataProperties, &interfaces.DataProperty{Name: f, Type: "string", MappedField: &interfaces.Field{Name: f, Type: "string"}, ConditionOperations: []string{"in"}})
	}
	return x
}
func relation(id, source, target, left, right string) *interfaces.RelationType {
	return &interfaces.RelationType{RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{RTID: id, SourceObjectTypeID: source, TargetObjectTypeID: target, Type: "direct", MappingRules: []interfaces.Mapping{{SourceProp: interfaces.SimpleProperty{Name: left}, TargetProp: interfaces.SimpleProperty{Name: right}}}}}
}
func TestBoundedPathUsesCompleteKeysAndFinalSemijoin(t *testing.T) {
	ctx := t.Context()
	d := &data{}
	s := Service{Objects: models{objects: map[string]*interfaces.ObjectType{"dep": object("dep", "dept", "region"), "region": object("region", "region", "customer"), "customer": object("customer", "customer")}}, Relations: relations{edges: map[string]*interfaces.RelationType{"r1": relation("r1", "dep", "region", "region", "region"), "r2": relation("r2", "region", "customer", "customer", "customer")}}, Permissions: permissions{}, Proxies: proxies{}, Vega: d}
	req := Request{ObjectTypeRef: "kn/customer", Property: "customer", Type: "string", Path: Path{StartObjectTypeID: "dep", StartProperty: "dept", StartType: "string", Edges: []Edge{{RelationTypeID: "r1", Direction: "forward"}, {RelationTypeID: "r2", Direction: "forward"}}}, ValidateOnly: true}
	model, err := s.Resolve(ctx, req)
	require.NoError(t, err)
	require.NotEmpty(t, model.Version)
	require.Zero(t, d.reads)
	req.ValidateOnly = false
	req.Path.Version = model.Version
	req.Values = []string{"D"}
	req.RowBudget = 100000
	result, err := s.Resolve(ctx, req)
	require.NoError(t, err)
	require.Equal(t, []string{"c1", "c2"}, result.Values)
	require.Equal(t, 4, result.RowsRead)
	require.Equal(t, 2, d.reads)
	req.Path.Version = "wrong"
	_, err = s.Resolve(ctx, req)
	require.ErrorIs(t, err, ErrInvalidPath)
	require.Equal(t, 2, d.reads)
	req.Path.Version = model.Version
	d.overBudget = true
	_, err = s.Resolve(ctx, req)
	require.ErrorIs(t, err, ErrBudget)
	d.native = true
	result, err = s.Resolve(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, result.Relation)
	require.Empty(t, result.Values)
	require.Equal(t, "customer", result.Relation.TargetResourceID)
	require.Equal(t, "dep", result.Relation.Stages[0].ObjectTypeID)
	require.Equal(t, []string{"D"}, result.Relation.Values)
	require.Len(t, result.Relation.Stages, 2)

	// A published same-source strategy validates source metadata and skips key expansion.
	d.reads = 0
	req.Path = Path{StartObjectTypeID: req.Path.StartObjectTypeID, StartProperty: req.Path.StartProperty, StartType: req.Path.StartType, Edges: req.Path.Edges, Strategy: "same_source"}
	req.ValidateOnly = true
	req.Values = nil
	nativeModel, err := s.Resolve(ctx, req)
	require.NoError(t, err)
	require.NotEqual(t, model.Version, nativeModel.Version)
	require.Zero(t, d.reads)
	req.Path.Version = nativeModel.Version
	req.ValidateOnly = false
	req.Values = []string{"D"}
	result, err = s.Resolve(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, result.Relation)
	require.Zero(t, result.RowsRead)
	require.Zero(t, d.reads)
	d.native = false
	_, err = s.Resolve(ctx, req)
	require.Error(t, err)
	require.Zero(t, d.reads)
}

func TestReadKeysCompletesCursorBeforeReturningDistinctSet(t *testing.T) {
	d := &data{page: true}
	s := Service{Vega: d}
	ctx := interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"})
	step := stage{object: object("department", "dept", "result"), filter: field{"dept", "string"}, output: field{"result", "string"}}
	budget := 3
	values, err := s.readKeys(ctx, step, []string{"d"}, &budget, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, values)
	require.Zero(t, budget)
	require.Equal(t, 2, d.reads)
	budget = 2
	_, err = s.readKeys(ctx, step, []string{"d"}, &budget, nil)
	require.ErrorIs(t, err, ErrBudget)
	require.Equal(t, []string{"second-page"}, d.closed)
}
