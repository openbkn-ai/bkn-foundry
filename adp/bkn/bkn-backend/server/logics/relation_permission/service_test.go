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
	page       bool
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
}

func TestReadKeysCompletesCursorBeforeReturningDistinctSet(t *testing.T) {
	d := &data{page: true}
	s := Service{Vega: d}
	ctx := interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"})
	step := stage{object: object("department", "dept", "result"), filter: field{"dept", "string"}, output: field{"result", "string"}}
	budget := 3
	values, err := s.readKeys(ctx, step, []string{"d"}, &budget)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, values)
	require.Zero(t, budget)
	require.Equal(t, 2, d.reads)
	budget = 2
	_, err = s.readKeys(ctx, step, []string{"d"}, &budget)
	require.ErrorIs(t, err, ErrBudget)
}
