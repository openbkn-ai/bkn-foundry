// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package knowledge_network

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	. "github.com/smartystreets/goconvey/convey"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
	rootlogics "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/vega_backend"
)

type knEventCleanupStub struct {
	knIDs  []string
	withTx bool
	err    error
}

func (stub *knEventCleanupStub) DeleteKnEvents(_ context.Context, tx *sql.Tx, knID string) error {
	stub.knIDs = append(stub.knIDs, knID)
	stub.withTx = tx != nil
	return stub.err
}

type objectMetricIDsAccessStub struct {
	interfaces.ObjectMetricAccessV1
	ids []string
	err error
}

func (stub *objectMetricIDsAccessStub) ListObjectMetricIDs(context.Context, interfaces.ObjectMetricListQueryV1) ([]string, error) {
	return stub.ids, stub.err
}

func TestListOverviewGraphUsesAuthorizedBoundedSummaryQueries(t *testing.T) {
	ctrl := gomock.NewController(t)
	kna := bmock.NewMockKNAccess(ctrl)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	ots := bmock.NewMockObjectTypeService(ctrl)
	rta := bmock.NewMockRelationTypeAccess(ctrl)
	ps := bmock.NewMockPermissionService(ctrl)
	filterAllChildren(ps)
	service := &knowledgeNetworkService{kna: kna, ota: ota, ots: ots, rta: rta, ps: ps}
	ctx := context.Background()

	kna.EXPECT().GetKNByID(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH).Return(
		&interfaces.KN{KNID: "kn-1", Branch: interfaces.MAIN_BRANCH, UpdateTime: 1234}, nil)
	ps.EXPECT().ListAccessibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		interfaces.OPERATION_TYPE_VIEW_DETAIL).Return(interfaces.PermissionResourceScope{
		ResourceIDs: []string{"kn-1/orders", "kn-1/customers", "kn-2/ignored"},
	}, nil)
	ps.EXPECT().ListAccessibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_RELATION_TYPE,
		interfaces.OPERATION_TYPE_VIEW_DETAIL).Return(interfaces.PermissionResourceScope{
		ResourceIDs: []string{"kn-1/places"},
	}, nil)
	ota.EXPECT().GetObjectTypesTotal(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query interfaces.ObjectTypesQueryParams) (int, error) {
			if fmt.Sprint(query.OTIDS) != "[orders customers]" || query.Limit != 2 {
				t.Fatalf("unexpected object count query: %#v", query)
			}
			return 2, nil
		})
	rta.EXPECT().GetRelationTypesTotal(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query interfaces.RelationTypesQueryParams) (int, error) {
			if fmt.Sprint(query.RTIDS) != "[places]" || fmt.Sprint(query.SourceObjectTypeIDs) != "[orders customers]" ||
				fmt.Sprint(query.TargetObjectTypeIDs) != "[orders customers]" || query.Limit != 3 {
				t.Fatalf("unexpected relation count query: %#v", query)
			}
			return 1, nil
		})
	ota.EXPECT().ListObjectTypeSummaries(gomock.Any(), (*sql.Tx)(nil), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ *sql.Tx, query interfaces.ObjectTypesQueryParams) ([]*interfaces.ObjectType, error) {
			if query.Offset != 0 || query.Limit != 2 {
				t.Fatalf("unexpected object page query: %#v", query)
			}
			return []*interfaces.ObjectType{
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "orders", OTName: "Orders"}},
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "customers", OTName: "Customers"}},
			}, nil
		})
	rta.EXPECT().ListRelationTypeSummaries(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query interfaces.RelationTypesQueryParams) ([]*interfaces.RelationType, error) {
			if fmt.Sprint(query.SourceObjectTypeIDs) != "[orders customers]" ||
				fmt.Sprint(query.TargetObjectTypeIDs) != "[orders customers]" || query.Limit != 3 {
				t.Fatalf("unexpected relation page query: %#v", query)
			}
			return []*interfaces.RelationType{{
				RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
					RTID: "places", RTName: "places", SourceObjectTypeID: "customers", TargetObjectTypeID: "orders",
					Type: interfaces.RELATION_TYPE_INDIRECT,
				},
			}}, nil
		})
	ots.EXPECT().GetObjectTypesByIDs(gomock.Any(), (*sql.Tx)(nil), "kn-1", interfaces.MAIN_BRANCH,
		[]string{"orders", "customers"}).Return([]*interfaces.ObjectType{
		{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "orders"},
			IndexStatus: &interfaces.ObjectTypeIndexStatus{State: interfaces.ObjectTypeIndexStateAvailable},
			ConceptGroups: []*interfaces.ConceptGroup{
				{CGID: "group-visible", CGName: "Visible"},
				{CGID: "group-hidden", CGName: "Hidden"},
			}},
		{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "customers"},
			IndexStatus: &interfaces.ObjectTypeIndexStatus{State: interfaces.ObjectTypeIndexStateUnknown}},
	}, nil)
	ps.EXPECT().FilterVisibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_CONCEPT_GROUP,
		[]string{"kn-1/group-hidden", "kn-1/group-visible"}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).Return(
		map[string]interfaces.PermissionResourceOps{
			"kn-1/group-visible": {ResourceID: "kn-1/group-visible"},
		}, nil)

	result, err := service.ListOverviewGraph(ctx, "kn-1", interfaces.OverviewGraphQuery{
		Branch: interfaces.MAIN_BRANCH, NodeLimit: 2, EdgeLimit: 3, ExpandDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ObjectTypeTotal != 2 || result.RelationTypeTotal != 1 || len(result.Nodes) != 2 || len(result.Edges) != 1 {
		t.Fatalf("unexpected overview result: %#v", result)
	}
	if result.Edges[0].SourceID != "customers" || result.Edges[0].TargetID != "orders" ||
		result.Edges[0].MappingMode != interfaces.RELATION_TYPE_INDIRECT {
		t.Fatalf("unexpected overview edge: %#v", result.Edges[0])
	}
	if result.Nodes[0].IndexStatus == nil || result.Nodes[0].IndexStatus.State != interfaces.ObjectTypeIndexStateAvailable ||
		result.Nodes[1].IndexStatus == nil || result.Nodes[1].IndexStatus.State != interfaces.ObjectTypeIndexStateUnknown {
		t.Fatalf("overview index statuses = %#v", result.Nodes)
	}
	if fmt.Sprint(result.Nodes[0].ConceptGroups) != "[{group-visible Visible}]" {
		t.Fatalf("overview concept groups = %#v", result.Nodes[0].ConceptGroups)
	}
}

func TestListOverviewGraphScopesConceptGroupCountsBeforeApplyingLimits(t *testing.T) {
	ctrl := gomock.NewController(t)
	kna := bmock.NewMockKNAccess(ctrl)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	ots := bmock.NewMockObjectTypeService(ctrl)
	rta := bmock.NewMockRelationTypeAccess(ctrl)
	cga := bmock.NewMockConceptGroupAccess(ctrl)
	ps := bmock.NewMockPermissionService(ctrl)
	filterAllChildren(ps)
	service := &knowledgeNetworkService{kna: kna, ota: ota, ots: ots, rta: rta, cga: cga, ps: ps}

	kna.EXPECT().GetKNByID(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH).Return(
		&interfaces.KN{KNID: "kn-1", Branch: interfaces.MAIN_BRANCH, UpdateTime: 1234}, nil)
	ps.EXPECT().ListAccessibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		interfaces.OPERATION_TYPE_VIEW_DETAIL).Return(interfaces.PermissionResourceScope{
		ResourceIDs: []string{"kn-1/alpha", "kn-1/beta"},
	}, nil)
	ps.EXPECT().ListAccessibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_RELATION_TYPE,
		interfaces.OPERATION_TYPE_VIEW_DETAIL).Return(interfaces.PermissionResourceScope{
		ResourceIDs: []string{"kn-1/links"},
	}, nil)
	cga.EXPECT().GetConceptIDsByConceptGroupIDs(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH,
		[]string{"group-1"}, interfaces.MODULE_TYPE_OBJECT_TYPE).Return(
		[]string{"hidden", "beta", "alpha"}, nil)
	ota.EXPECT().GetObjectTypesTotal(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query interfaces.ObjectTypesQueryParams) (int, error) {
			if fmt.Sprint(query.OTIDS) != "[beta alpha]" || query.Limit != 1 {
				t.Fatalf("unexpected group object count query: %#v", query)
			}
			return 2, nil
		})
	rta.EXPECT().GetRelationTypesTotal(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query interfaces.RelationTypesQueryParams) (int, error) {
			if fmt.Sprint(query.RTIDS) != "[links]" || fmt.Sprint(query.SourceObjectTypeIDs) != "[beta alpha]" ||
				fmt.Sprint(query.TargetObjectTypeIDs) != "[beta alpha]" {
				t.Fatalf("unexpected group relation count query: %#v", query)
			}
			return 0, nil
		})
	ota.EXPECT().ListObjectTypeSummaries(gomock.Any(), (*sql.Tx)(nil), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ *sql.Tx, query interfaces.ObjectTypesQueryParams) ([]*interfaces.ObjectType, error) {
			if fmt.Sprint(query.OTIDS) != "[beta alpha]" || query.Limit != 1 || query.Sort != "f_name" {
				t.Fatalf("unexpected group object page query: %#v", query)
			}
			return []*interfaces.ObjectType{{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "alpha", OTName: "Alpha"},
			}}, nil
		})
	ots.EXPECT().GetObjectTypesByIDs(gomock.Any(), (*sql.Tx)(nil), "kn-1", interfaces.MAIN_BRANCH,
		[]string{"alpha"}).Return([]*interfaces.ObjectType{{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "alpha"},
		ConceptGroups:          []*interfaces.ConceptGroup{{CGID: "group-1", CGName: "Group 1"}},
	}}, nil)
	ps.EXPECT().FilterVisibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_CONCEPT_GROUP,
		[]string{"kn-1/group-1"}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).Return(
		map[string]interfaces.PermissionResourceOps{
			"kn-1/group-1": {ResourceID: "kn-1/group-1"},
		}, nil)

	result, err := service.ListOverviewGraph(context.Background(), "kn-1", interfaces.OverviewGraphQuery{
		Branch: interfaces.MAIN_BRANCH, ConceptGroupID: "group-1", NodeLimit: 1, EdgeLimit: 3,
		ExpandDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ObjectTypeTotal != 2 || result.RelationTypeTotal != 0 || result.ReturnedNodes != 1 ||
		result.ReturnedEdges != 0 || !result.Truncated {
		t.Fatalf("unexpected concept-group overview result: %#v", result)
	}
	if len(result.Nodes) != 1 || result.Nodes[0].ID != "alpha" {
		t.Fatalf("concept-group nodes = %#v", result.Nodes)
	}
	pageCursor, err := decodeOverviewCursor(result.NextCursor)
	if err != nil || pageCursor.NodeOffset != 1 || pageCursor.EdgeOffset != 0 ||
		pageCursor.Scope != "concept-group:group-1" {
		t.Fatalf("concept-group next cursor = %#v, err = %v", pageCursor, err)
	}
}

func TestListOverviewGraphDoesNotTruncateCompleteConceptGroupAtEdgeLimit(t *testing.T) {
	ctrl := gomock.NewController(t)
	kna := bmock.NewMockKNAccess(ctrl)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	ots := bmock.NewMockObjectTypeService(ctrl)
	rta := bmock.NewMockRelationTypeAccess(ctrl)
	cga := bmock.NewMockConceptGroupAccess(ctrl)
	ps := bmock.NewMockPermissionService(ctrl)
	filterAllChildren(ps)
	service := &knowledgeNetworkService{kna: kna, ota: ota, ots: ots, rta: rta, cga: cga, ps: ps}

	kna.EXPECT().GetKNByID(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH).Return(
		&interfaces.KN{KNID: "kn-1", Branch: interfaces.MAIN_BRANCH, UpdateTime: 1234}, nil)
	ps.EXPECT().ListAccessibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		interfaces.OPERATION_TYPE_VIEW_DETAIL).Return(interfaces.PermissionResourceScope{
		ResourceIDs: []string{"kn-1/alpha", "kn-1/beta"},
	}, nil)
	ps.EXPECT().ListAccessibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_RELATION_TYPE,
		interfaces.OPERATION_TYPE_VIEW_DETAIL).Return(interfaces.PermissionResourceScope{
		ResourceIDs: []string{"kn-1/links"},
	}, nil)
	cga.EXPECT().GetConceptIDsByConceptGroupIDs(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH,
		[]string{"group-1"}, interfaces.MODULE_TYPE_OBJECT_TYPE).Return([]string{"beta", "alpha"}, nil)
	ota.EXPECT().GetObjectTypesTotal(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query interfaces.ObjectTypesQueryParams) (int, error) {
			if fmt.Sprint(query.OTIDS) != "[beta alpha]" || query.Limit != 2 {
				t.Fatalf("unexpected group object count query: %#v", query)
			}
			return 2, nil
		})
	rta.EXPECT().GetRelationTypesTotal(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query interfaces.RelationTypesQueryParams) (int, error) {
			if fmt.Sprint(query.RTIDS) != "[links]" || fmt.Sprint(query.SourceObjectTypeIDs) != "[beta alpha]" ||
				fmt.Sprint(query.TargetObjectTypeIDs) != "[beta alpha]" || query.Limit != 1 {
				t.Fatalf("unexpected group relation count query: %#v", query)
			}
			return 1, nil
		})
	ota.EXPECT().ListObjectTypeSummaries(gomock.Any(), (*sql.Tx)(nil), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ *sql.Tx, query interfaces.ObjectTypesQueryParams) ([]*interfaces.ObjectType, error) {
			if fmt.Sprint(query.OTIDS) != "[beta alpha]" || query.Limit != 2 || query.Sort != "f_name" {
				t.Fatalf("unexpected group object page query: %#v", query)
			}
			return []*interfaces.ObjectType{
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "alpha", OTName: "Alpha"}},
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "beta", OTName: "Beta"}},
			}, nil
		})
	rta.EXPECT().ListRelationTypeSummaries(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query interfaces.RelationTypesQueryParams) ([]*interfaces.RelationType, error) {
			if fmt.Sprint(query.SourceObjectTypeIDs) != "[beta alpha]" ||
				fmt.Sprint(query.TargetObjectTypeIDs) != "[beta alpha]" || query.Limit != 1 {
				t.Fatalf("unexpected group relation page query: %#v", query)
			}
			return []*interfaces.RelationType{{
				RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
					RTID: "links", RTName: "Links", SourceObjectTypeID: "alpha", TargetObjectTypeID: "beta",
				},
			}}, nil
		})
	ots.EXPECT().GetObjectTypesByIDs(gomock.Any(), (*sql.Tx)(nil), "kn-1", interfaces.MAIN_BRANCH,
		[]string{"alpha", "beta"}).Return([]*interfaces.ObjectType{
		{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "alpha"},
			ConceptGroups: []*interfaces.ConceptGroup{{CGID: "group-1", CGName: "Group 1"}}},
		{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "beta"},
			ConceptGroups: []*interfaces.ConceptGroup{{CGID: "group-1", CGName: "Group 1"}}},
	}, nil)
	ps.EXPECT().FilterVisibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_CONCEPT_GROUP,
		[]string{"kn-1/group-1"}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).Return(
		map[string]interfaces.PermissionResourceOps{
			"kn-1/group-1": {ResourceID: "kn-1/group-1"},
		}, nil)

	result, err := service.ListOverviewGraph(context.Background(), "kn-1", interfaces.OverviewGraphQuery{
		Branch: interfaces.MAIN_BRANCH, ConceptGroupID: "group-1", NodeLimit: 2, EdgeLimit: 1,
		ExpandDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ObjectTypeTotal != 2 || result.RelationTypeTotal != 1 || result.ReturnedNodes != 2 ||
		result.ReturnedEdges != 1 || result.Truncated {
		t.Fatalf("unexpected complete concept-group overview result: %#v", result)
	}
	if result.NextCursor != "" {
		t.Fatalf("complete concept-group cursor = %q", result.NextCursor)
	}
}

func TestResolveOverviewObjectScopeFiltersWildcardCandidates(t *testing.T) {
	ctrl := gomock.NewController(t)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	ps := bmock.NewMockPermissionService(ctrl)
	filterAllChildren(ps)
	service := &knowledgeNetworkService{ota: ota, ps: ps}
	ota.EXPECT().ListObjectTypeSummaries(gomock.Any(), (*sql.Tx)(nil), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ *sql.Tx, query interfaces.ObjectTypesQueryParams) ([]*interfaces.ObjectType, error) {
			if query.KNID != "kn-1" || query.Branch != interfaces.MAIN_BRANCH || query.Limit != -1 {
				t.Fatalf("unexpected fallback query: %#v", query)
			}
			return []*interfaces.ObjectType{
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "denied"}},
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "visible"}},
			}, nil
		})
	ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		[]string{"kn-1/denied", "kn-1/visible"}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).Return(
		map[string]interfaces.PermissionResourceOps{
			"kn-1/visible": {ResourceID: "kn-1/visible", Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
		}, nil)

	scope, err := service.resolveOverviewObjectScope(context.Background(), "kn-1", interfaces.MAIN_BRANCH,
		interfaces.PermissionResourceScope{RequiresCandidateFilter: true})
	if err != nil {
		t.Fatal(err)
	}
	if scope.Unrestricted || scope.RequiresCandidateFilter || fmt.Sprint(scope.ResourceIDs) != "[kn-1/visible]" {
		t.Fatalf("resolved scope = %#v", scope)
	}
}

func TestListOverviewGraphDoesNotRepeatAnEmptyCursorPage(t *testing.T) {
	ctrl := gomock.NewController(t)
	kna := bmock.NewMockKNAccess(ctrl)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	rta := bmock.NewMockRelationTypeAccess(ctrl)
	ps := bmock.NewMockPermissionService(ctrl)
	filterAllChildren(ps)
	service := &knowledgeNetworkService{kna: kna, ota: ota, rta: rta, ps: ps}
	kna.EXPECT().GetKNByID(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH).Return(
		&interfaces.KN{KNID: "kn-1", Branch: interfaces.MAIN_BRANCH, UpdateTime: 1234}, nil)
	ps.EXPECT().ListAccessibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		interfaces.OPERATION_TYPE_VIEW_DETAIL).Return(interfaces.PermissionResourceScope{Unrestricted: true}, nil)
	ps.EXPECT().ListAccessibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_RELATION_TYPE,
		interfaces.OPERATION_TYPE_VIEW_DETAIL).Return(interfaces.PermissionResourceScope{Unrestricted: true}, nil)
	ota.EXPECT().GetObjectTypesTotal(gomock.Any(), gomock.Any()).Return(2, nil)
	rta.EXPECT().GetRelationTypesTotal(gomock.Any(), gomock.Any()).Return(0, nil)
	ota.EXPECT().ListObjectTypeSummaries(gomock.Any(), (*sql.Tx)(nil), gomock.Any()).Return(
		[]*interfaces.ObjectType{}, nil)

	result, err := service.ListOverviewGraph(context.Background(), "kn-1", interfaces.OverviewGraphQuery{
		Branch: interfaces.MAIN_BRANCH, NodeLimit: 2, EdgeLimit: 3, ExpandDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.NextCursor != "" {
		t.Fatalf("empty page next cursor = %q, want none", result.NextCursor)
	}
}

func TestRunExportLoadersLimitsConcurrency(t *testing.T) {
	var running int32
	var maxRunning int32
	started := make(chan struct{}, 6)
	release := make(chan struct{})
	loaders := make([]exportLoader, 6)
	for index := range loaders {
		loaders[index] = func(context.Context) error {
			current := atomic.AddInt32(&running, 1)
			for {
				maximum := atomic.LoadInt32(&maxRunning)
				if current <= maximum || atomic.CompareAndSwapInt32(&maxRunning, maximum, current) {
					break
				}
			}
			started <- struct{}{}
			<-release
			atomic.AddInt32(&running, -1)
			return nil
		}
	}

	done := make(chan error, 1)
	go func() {
		done <- runExportLoaders(context.Background(), 3, loaders...)
	}()

	for range 3 {
		<-started
	}
	if got := atomic.LoadInt32(&running); got != 3 {
		t.Fatalf("running loaders = %d, want 3", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("runExportLoaders() error = %v", err)
	}
	if got := atomic.LoadInt32(&maxRunning); got != 3 {
		t.Fatalf("maximum concurrent loaders = %d, want 3", got)
	}
	if got := len(started); got != 3 {
		t.Fatalf("remaining completed loaders = %d, want 3", got)
	}
}

func TestRunExportLoadersCancelsPendingLoadersAfterFirstError(t *testing.T) {
	expectedErr := errors.New("loader failed")
	var started [6]atomic.Bool
	loaders := make([]exportLoader, len(started))
	loaders[0] = func(context.Context) error {
		started[0].Store(true)
		return expectedErr
	}
	for index := 1; index < len(loaders); index++ {
		loaderIndex := index
		loaders[index] = func(ctx context.Context) error {
			started[loaderIndex].Store(true)
			<-ctx.Done()
			return ctx.Err()
		}
	}

	err := runExportLoaders(context.Background(), 3, loaders...)
	if !errors.Is(err, expectedErr) {
		t.Fatalf("runExportLoaders() error = %v, want %v", err, expectedErr)
	}
	for index := 3; index < len(started); index++ {
		if started[index].Load() {
			t.Fatalf("pending loader %d started after cancellation", index)
		}
	}
}

func TestRunExportLoadersDoesNotStartWithCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var started atomic.Bool

	err := runExportLoaders(ctx, 1, func(context.Context) error {
		started.Store(true)
		return nil
	})
	httpErr, ok := err.(*httperrors.HTTPError)
	if !ok {
		t.Fatalf("runExportLoaders() error type = %T, want *httperrors.HTTPError", err)
	}
	if httpErr.HTTPCode != http.StatusRequestTimeout {
		t.Fatalf("runExportLoaders() HTTP status = %d, want %d", httpErr.HTTPCode, http.StatusRequestTimeout)
	}
	if started.Load() {
		t.Fatal("loader started with an already canceled context")
	}
}

func TestRunExportLoadersWrapsCancellationReturnedByLoader(t *testing.T) {
	err := runExportLoaders(context.Background(), 1, func(context.Context) error {
		return context.Canceled
	})

	httpErr, ok := err.(*httperrors.HTTPError)
	if !ok {
		t.Fatalf("runExportLoaders() error type = %T, want *httperrors.HTTPError", err)
	}
	if httpErr.HTTPCode != http.StatusRequestTimeout {
		t.Fatalf("runExportLoaders() HTTP status = %d, want %d", httpErr.HTTPCode, http.StatusRequestTimeout)
	}
}

func TestEnrichExportObjectReferencesReusesLoadedObjectsAndFetchesMissingOnes(t *testing.T) {
	ctrl := gomock.NewController(t)
	objectTypes := bmock.NewMockObjectTypeService(ctrl)
	service := &knowledgeNetworkService{ots: objectTypes}
	kn := &interfaces.KN{
		KNID:   "kn-1",
		Branch: interfaces.MAIN_BRANCH,
		ObjectTypes: []*interfaces.ObjectType{{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot-loaded", OTName: "Loaded"},
			CommonInfo:             interfaces.CommonInfo{Icon: "loaded-icon", Color: "loaded-color"},
		}},
		RelationTypes: []*interfaces.RelationType{{
			RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
				SourceObjectTypeID: "ot-loaded",
				TargetObjectTypeID: "ot-missing",
			},
		}},
		ActionTypes: []*interfaces.ActionType{{
			ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{ObjectTypeID: "ot-missing"},
		}},
	}
	objectTypes.EXPECT().GetObjectTypesMapByIDs(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH,
		[]string{"ot-missing"}, false).Return(map[string]*interfaces.ObjectType{
		"ot-missing": {
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot-missing", OTName: "Missing"},
			CommonInfo:             interfaces.CommonInfo{Icon: "missing-icon", Color: "missing-color"},
		},
	}, nil)

	if err := service.enrichExportObjectReferences(context.Background(), kn); err != nil {
		t.Fatalf("enrichExportObjectReferences() error = %v", err)
	}
	if got, want := kn.RelationTypes[0].SourceObjectType.OTName, "Loaded"; got != want {
		t.Fatalf("source object name = %q, want %q", got, want)
	}
	if got, want := kn.RelationTypes[0].TargetObjectType.OTName, "Missing"; got != want {
		t.Fatalf("target object name = %q, want %q", got, want)
	}
	if got, want := kn.ActionTypes[0].ObjectType.OTName, "Missing"; got != want {
		t.Fatalf("action object name = %q, want %q", got, want)
	}
}

func TestFinalizeExportConceptGroupsReusesAuthorizedExportResources(t *testing.T) {
	ctrl := gomock.NewController(t)
	permissions := bmock.NewMockPermissionService(ctrl)
	filterAllChildren(permissions)
	service := &knowledgeNetworkService{ps: permissions}
	visibleObjectID := interfaces.KNChildResourceID("kn-1", "ot-visible")
	hiddenObjectID := interfaces.KNChildResourceID("kn-1", "ot-hidden")
	permissions.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		[]string{visibleObjectID, hiddenObjectID}, []string(nil)).Return(map[string]interfaces.PermissionResourceOps{
		visibleObjectID: {ResourceID: visibleObjectID, Operations: []string{interfaces.OPERATION_TYPE_QUERY_DATA}},
	}, nil)
	kn := &interfaces.KN{
		KNID:   "kn-1",
		Branch: interfaces.MAIN_BRANCH,
		ConceptGroups: []*interfaces.ConceptGroup{{
			CGID:          "cg-1",
			ObjectTypeIDs: []string{"ot-visible", "ot-hidden"},
		}},
		RelationTypes: []*interfaces.RelationType{{
			RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
				SourceObjectTypeID: "ot-visible",
				TargetObjectTypeID: "ot-visible",
			},
		}},
		ActionTypes: []*interfaces.ActionType{{
			ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{ObjectTypeID: "ot-visible"},
		}},
	}

	if err := service.finalizeExportConceptGroups(context.Background(), kn); err != nil {
		t.Fatalf("finalizeExportConceptGroups() error = %v", err)
	}
	if got, want := kn.ConceptGroups[0].ObjectTypeIDs, []string{"ot-visible"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("object type IDs = %v, want %v", got, want)
	}
	if got, want := *kn.ConceptGroups[0].Statistics, (interfaces.Statistics{OtTotal: 1, RtTotal: 1, AtTotal: 1}); got != want {
		t.Fatalf("statistics = %+v, want %+v", got, want)
	}
}

func Test_knowledgeNetworkService_CheckKNExistByID(t *testing.T) {
	Convey("Test CheckKNExistByID\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			kna:        kna,
			ps:         ps,
		}

		Convey("Success when KN exists\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			knName := "knowledge_network1"

			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(knName, true, nil)

			name, exist, err := service.CheckKNExistByID(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(exist, ShouldBeTrue)
			So(name, ShouldEqual, knName)
		})

		Convey("Success when KN does not exist\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH

			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)

			name, exist, err := service.CheckKNExistByID(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(exist, ShouldBeFalse)
			So(name, ShouldEqual, "")
		})

		Convey("Failed when access layer returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH

			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			name, exist, err := service.CheckKNExistByID(ctx, knID, branch)
			So(err, ShouldNotBeNil)
			So(exist, ShouldBeFalse)
			So(name, ShouldEqual, "")
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_InternalError_CheckKNIfExistFailed)
		})
	})
}

func Test_knowledgeNetworkService_CheckKNExistByName(t *testing.T) {
	Convey("Test CheckKNExistByName\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		kna := bmock.NewMockKNAccess(mockCtrl)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			kna:        kna,
		}

		Convey("Success when KN exists\n", func() {
			knName := "knowledge_network1"
			branch := interfaces.MAIN_BRANCH
			knID := "kn1"

			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return(knID, true, nil)

			id, exist, err := service.CheckKNExistByName(ctx, knName, branch)
			So(err, ShouldBeNil)
			So(exist, ShouldBeTrue)
			So(id, ShouldEqual, knID)
		})

		Convey("Success when KN does not exist\n", func() {
			knName := "knowledge_network1"
			branch := interfaces.MAIN_BRANCH

			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)

			id, exist, err := service.CheckKNExistByName(ctx, knName, branch)
			So(err, ShouldBeNil)
			So(exist, ShouldBeFalse)
			So(id, ShouldEqual, "")
		})

		Convey("Failed when access layer returns error\n", func() {
			knName := "knowledge_network1"
			branch := interfaces.MAIN_BRANCH

			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			id, exist, err := service.CheckKNExistByName(ctx, knName, branch)
			So(err, ShouldNotBeNil)
			So(exist, ShouldBeFalse)
			So(id, ShouldEqual, "")
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_InternalError_CheckKNIfExistFailed)
		})
	})
}

func Test_knowledgeNetworkService_UpdateKNDetail(t *testing.T) {
	Convey("Test UpdateKNDetail\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		kna := bmock.NewMockKNAccess(mockCtrl)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			kna:        kna,
		}

		Convey("Success updating KN detail\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			detail := "updated detail"

			kna.EXPECT().UpdateKNDetail(gomock.Any(), nil, knID, branch, detail).Return(nil)

			err := service.UpdateKNDetail(ctx, knID, branch, detail)
			So(err, ShouldBeNil)
		})

		Convey("Failed when access layer returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			detail := "updated detail"

			kna.EXPECT().UpdateKNDetail(gomock.Any(), nil, knID, branch, detail).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			err := service.UpdateKNDetail(ctx, knID, branch, detail)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_InternalError)
		})
	})
}

func Test_knowledgeNetworkService_GetStatByKN(t *testing.T) {
	Convey("Test GetStatByKN\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		rta := bmock.NewMockRelationTypeAccess(mockCtrl)
		ata := bmock.NewMockActionTypeAccess(mockCtrl)
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		rtA := bmock.NewMockRiskTypeAccess(mockCtrl)
		access := &objectMetricIDsAccessStub{ids: []string{"m1", "m2", "m3", "m4", "m5", "m6", "m7"}}
		previousAccess := rootlogics.OMA
		rootlogics.OMA = access
		defer func() { rootlogics.OMA = previousAccess }()
		cba := bmock.NewMockCapabilityBindingAccess(mockCtrl)
		cbs := bmock.NewMockCapabilityBindingService(mockCtrl)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			ota:        ota,
			rta:        rta,
			ata:        ata,
			cga:        cga,
			riskTypeA:  rtA,
			cba:        cba,
			cbs:        cbs,
		}

		Convey("Success getting statistics\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			ota.EXPECT().GetObjectTypesTotal(gomock.Any(), gomock.Any()).Return(10, nil)
			rta.EXPECT().GetRelationTypesTotal(gomock.Any(), gomock.Any()).Return(5, nil)
			// The recognition actions of event classes are not counted with the action types.
			ata.EXPECT().GetActionTypesTotal(gomock.Any(), interfaces.ActionTypesQueryParams{
				KNID: "kn1", Branch: interfaces.MAIN_BRANCH, ExcludeOperationKind: interfaces.ActionOperationEvent,
			}).Return(3, nil)
			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(2, nil)
			rtA.EXPECT().GetRiskTypesTotal(gomock.Any(), gomock.Any()).Return(4, nil)
			// The counts come from the service now: it splits function bindings into functions
			// and APIs, which needs the owning tool box's kind.
			cbs.EXPECT().GetCapabilityTotalsByType(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).
				Return(map[string]int{
					interfaces.CAPABILITY_TYPE_SKILL:    3,
					interfaces.CAPABILITY_TYPE_FUNCTION: 4,
					interfaces.CAPABILITY_TYPE_API:      2,
				}, nil)
			ota.EXPECT().GetObjectTypesTotal(gomock.Any(), interfaces.ObjectTypesQueryParams{
				KNID: "kn1", Branch: interfaces.MAIN_BRANCH, Kind: interfaces.ObjectTypeKindEvent,
			}).Return(2, nil)

			stats, err := service.GetStatByKN(ctx, kn)
			So(err, ShouldBeNil)
			So(stats, ShouldNotBeNil)
			So(stats.OtTotal, ShouldEqual, 10)
			So(stats.EventClassesTotal, ShouldNotBeNil)
			So(*stats.EventClassesTotal, ShouldEqual, 2)
			So(stats.RtTotal, ShouldEqual, 5)
			So(stats.AtTotal, ShouldEqual, 3)
			So(stats.CgTotal, ShouldEqual, 2)
			So(stats.RiskTypeTotal, ShouldEqual, 4)
			So(stats.MetricsTotal, ShouldEqual, 7)
			So(stats.SkillsTotal, ShouldEqual, 3)
			So(stats.FunctionsTotal, ShouldEqual, 4)
		})

		Convey("Failed when getting object types total returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			ota.EXPECT().GetObjectTypesTotal(gomock.Any(), gomock.Any()).Return(0, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			stats, err := service.GetStatByKN(ctx, kn)
			So(err, ShouldNotBeNil)
			So(stats, ShouldBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_InternalError_GetObjectTypesTotalFailed)
		})

		Convey("Failed when getting relation types total returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			ota.EXPECT().GetObjectTypesTotal(gomock.Any(), gomock.Any()).Return(10, nil)
			rta.EXPECT().GetRelationTypesTotal(gomock.Any(), gomock.Any()).Return(0, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			stats, err := service.GetStatByKN(ctx, kn)
			So(err, ShouldNotBeNil)
			So(stats, ShouldBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_InternalError_GetRelationTypesTotalFailed)
		})

		Convey("Failed when getting action types total returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			ota.EXPECT().GetObjectTypesTotal(gomock.Any(), gomock.Any()).Return(10, nil)
			rta.EXPECT().GetRelationTypesTotal(gomock.Any(), gomock.Any()).Return(5, nil)
			ata.EXPECT().GetActionTypesTotal(gomock.Any(), gomock.Any()).Return(0, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			stats, err := service.GetStatByKN(ctx, kn)
			So(err, ShouldNotBeNil)
			So(stats, ShouldBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_InternalError_GetRelationTypesTotalFailed)
		})

		Convey("Failed when getting concept groups total returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			ota.EXPECT().GetObjectTypesTotal(gomock.Any(), gomock.Any()).Return(10, nil)
			rta.EXPECT().GetRelationTypesTotal(gomock.Any(), gomock.Any()).Return(5, nil)
			ata.EXPECT().GetActionTypesTotal(gomock.Any(), gomock.Any()).Return(3, nil)
			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(0, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			stats, err := service.GetStatByKN(ctx, kn)
			So(err, ShouldNotBeNil)
			So(stats, ShouldBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_InternalError_GetRelationTypesTotalFailed)
		})

		Convey("Failed when getting risk types total returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			ota.EXPECT().GetObjectTypesTotal(gomock.Any(), gomock.Any()).Return(10, nil)
			rta.EXPECT().GetRelationTypesTotal(gomock.Any(), gomock.Any()).Return(5, nil)
			ata.EXPECT().GetActionTypesTotal(gomock.Any(), gomock.Any()).Return(3, nil)
			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(2, nil)
			rtA.EXPECT().GetRiskTypesTotal(gomock.Any(), gomock.Any()).Return(0, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			stats, err := service.GetStatByKN(ctx, kn)
			So(err, ShouldNotBeNil)
			So(stats, ShouldBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_InternalError_GetRiskTypesTotalFailed)
		})

		Convey("Failed when getting metrics total returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			ota.EXPECT().GetObjectTypesTotal(gomock.Any(), gomock.Any()).Return(10, nil)
			rta.EXPECT().GetRelationTypesTotal(gomock.Any(), gomock.Any()).Return(5, nil)
			ata.EXPECT().GetActionTypesTotal(gomock.Any(), gomock.Any()).Return(3, nil)
			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(2, nil)
			rtA.EXPECT().GetRiskTypesTotal(gomock.Any(), gomock.Any()).Return(4, nil)
			access.err = httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError)
			defer func() { access.err = nil }()

			stats, err := service.GetStatByKN(ctx, kn)
			So(err, ShouldNotBeNil)
			So(stats, ShouldBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_InternalError_GetMetricsTotalFailed)
		})
	})
}

func Test_knowledgeNetworkService_ListKNs(t *testing.T) {
	Convey("Test ListKNs\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)
		ums := bmock.NewMockUserMgmtService(mockCtrl)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			kna:        kna,
			ps:         ps,
			ums:        ums,
		}
		kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), gomock.Any(), gomock.Any()).
			Return([]interfaces.KNChildResourceCandidate{}, nil).AnyTimes()

		Convey("Success listing KNs\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 0,
				},
			}
			knArr := []*interfaces.KN{
				{
					KNID:   "kn1",
					KNName: "kn1",
				},
			}

			kna.EXPECT().ListKNs(gomock.Any(), gomock.Any()).Return(knArr, nil).AnyTimes()
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{
					"kn1": {
						Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL},
					},
				}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

			kns, total, err := service.ListKNs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 1)
			So(len(kns), ShouldEqual, 1)
		})

		Convey("Success with empty result\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 0,
				},
			}

			kna.EXPECT().ListKNs(gomock.Any(), gomock.Any()).Return([]*interfaces.KN{}, nil)

			kns, total, err := service.ListKNs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 0)
			So(len(kns), ShouldEqual, 0)
		})

		Convey("Failed when access layer returns error\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 0,
				},
			}

			kna.EXPECT().ListKNs(gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			kns, total, err := service.ListKNs(ctx, parameter)
			So(err, ShouldNotBeNil)
			So(total, ShouldEqual, 0)
			So(len(kns), ShouldEqual, 0)
		})

		Convey("Failed when FilterResources returns error\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 0,
				},
			}
			knArr := []*interfaces.KN{
				{
					KNID:   "kn1",
					KNName: "kn1",
				},
			}

			kna.EXPECT().ListKNs(gomock.Any(), gomock.Any()).Return(knArr, nil).AnyTimes()
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(),
				gomock.Any()).
				Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			kns, total, err := service.ListKNs(ctx, parameter)
			So(err, ShouldNotBeNil)
			So(total, ShouldEqual, 0)
			So(len(kns), ShouldEqual, 0)
		})

		Convey("Failed when GetAccountNames returns error\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 0,
				},
			}
			knArr := []*interfaces.KN{
				{
					KNID:   "kn1",
					KNName: "kn1",
				},
			}

			kna.EXPECT().ListKNs(gomock.Any(), gomock.Any()).Return(knArr, nil).AnyTimes()
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{
					"kn1": {
						Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL},
					},
				}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			kns, total, err := service.ListKNs(ctx, parameter)
			So(err, ShouldNotBeNil)
			So(total, ShouldEqual, 0)
			So(len(kns), ShouldEqual, 0)
		})

		Convey("Success with Limit = -1\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  -1,
					Offset: 0,
				},
			}
			knArr := []*interfaces.KN{
				{
					KNID:   "kn1",
					KNName: "kn1",
				},
			}

			kna.EXPECT().ListKNs(gomock.Any(), gomock.Any()).Return(knArr, nil).AnyTimes()
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{
					"kn1": {
						Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL},
					},
				}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

			kns, total, err := service.ListKNs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 1)
			So(len(kns), ShouldEqual, 1)
		})

		Convey("Returns empty result when no knowledge networks are visible", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  -1,
					Offset: 0,
				},
			}
			knArr := []*interfaces.KN{{KNID: "kn1", KNName: "kn1"}}
			candidateQuery := parameter
			candidateQuery.OnlyIDs = true

			kna.EXPECT().ListKNs(gomock.Any(), candidateQuery).Return(knArr, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{}, nil)

			kns, total, err := service.ListKNs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 0)
			So(kns, ShouldResemble, []*interfaces.KN{})
		})

		Convey("Success with Offset out of bounds\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 100,
				},
			}
			knArr := []*interfaces.KN{
				{
					KNID:   "kn1",
					KNName: "kn1",
				},
			}

			kna.EXPECT().ListKNs(gomock.Any(), gomock.Any()).Return(knArr, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{
					"kn1": {
						Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL},
					},
				}, nil)

			kns, total, err := service.ListKNs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 1)
			So(len(kns), ShouldEqual, 0)
		})

		Convey("Success with pagination\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  2,
					Offset: 1,
				},
			}
			knArr := []*interfaces.KN{
				{
					KNID:   "kn1",
					KNName: "kn1",
				},
				{
					KNID:   "kn2",
					KNName: "kn2",
				},
				{
					KNID:   "kn3",
					KNName: "kn3",
				},
			}

			candidateQuery := parameter
			candidateQuery.OnlyIDs = true
			candidateQuery.Limit = -1
			candidateQuery.Offset = 0
			detailQuery := parameter
			detailQuery.CandidateIDs = []string{"kn2", "kn3"}
			detailQuery.Offset = 0
			kna.EXPECT().ListKNs(gomock.Any(), candidateQuery).Return(knArr, nil)
			kna.EXPECT().ListKNs(gomock.Any(), detailQuery).Return(knArr[1:], nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{
					"kn1": {Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
					"kn2": {Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
					"kn3": {Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
				}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

			kns, total, err := service.ListKNs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 3)
			So(len(kns), ShouldEqual, 2)
			So(kns[0].KNID, ShouldEqual, "kn2")
		})
	})
}

func Test_knowledgeNetworkService_GetKNByID(t *testing.T) {
	Convey("Test GetKNByID\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)
		ums := bmock.NewMockUserMgmtService(mockCtrl)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			kna:        kna,
			ps:         ps,
			ums:        ums,
		}
		kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), gomock.Any(), gomock.Any()).
			Return([]interfaces.KNChildResourceCandidate{}, nil).AnyTimes()

		Convey("Success getting KN by ID\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			mode := ""
			kn := &interfaces.KN{
				KNID:   knID,
				KNName: "kn1",
			}

			kna.EXPECT().GetKNByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(kn, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{
					"kn1": {
						Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL},
					},
				}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

			result, err := service.GetKNByID(ctx, knID, branch, mode)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
			So(result.KNID, ShouldEqual, knID)
		})

		Convey("Failed when KN not found\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			mode := ""

			kna.EXPECT().GetKNByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)

			result, err := service.GetKNByID(ctx, knID, branch, mode)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_NotFound)
		})

		Convey("Failed when GetKNByID returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			mode := ""

			kna.EXPECT().GetKNByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			result, err := service.GetKNByID(ctx, knID, branch, mode)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_InternalError_GetKNByIDFailed)
		})

		Convey("Failed when FilterResources returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			mode := ""
			kn := &interfaces.KN{
				KNID:   knID,
				KNName: "kn1",
			}

			kna.EXPECT().GetKNByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(kn, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(),
				gomock.Any()).
				Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			result, err := service.GetKNByID(ctx, knID, branch, mode)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
		})

		Convey("Failed when no permission\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			mode := ""
			kn := &interfaces.KN{
				KNID:   knID,
				KNName: "kn1",
			}

			kna.EXPECT().GetKNByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(kn, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{}, nil)

			result, err := service.GetKNByID(ctx, knID, branch, mode)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, httperrors.PublicError_Forbidden)
		})

		Convey("Failed when GetAccountNames returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			mode := ""
			kn := &interfaces.KN{
				KNID:   knID,
				KNName: "kn1",
			}

			kna.EXPECT().GetKNByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(kn, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{
					"kn1": {
						Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL},
					},
				}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			result, err := service.GetKNByID(ctx, knID, branch, mode)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
		})

		Convey("Success with export mode\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			mode := interfaces.Mode_Export
			kn := &interfaces.KN{
				KNID:   knID,
				KNName: "kn1",
				Branch: branch,
			}
			cgs := bmock.NewMockConceptGroupService(mockCtrl)
			ots := bmock.NewMockObjectTypeService(mockCtrl)
			rts := bmock.NewMockRelationTypeService(mockCtrl)
			ats := bmock.NewMockActionTypeService(mockCtrl)

			service := &knowledgeNetworkService{
				appSetting: appSetting,
				kna:        kna,
				ps:         ps,
				ums:        ums,
				cgs:        cgs,
				ots:        ots,
				rts:        rts,
				ats:        ats,
			}

			kna.EXPECT().GetKNByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(kn, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{
					"kn1": {
						Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL},
					},
				}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
			cgs.EXPECT().ListConceptGroups(gomock.Any(), gomock.Any()).Return([]*interfaces.ConceptGroup{}, 0, nil)
			ots.EXPECT().ListObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*interfaces.ObjectType{}, 0, nil)
			rts.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.RelationType{}, 0, nil)
			ats.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.ActionType{}, 0, nil)
			result, err := service.GetKNByID(ctx, knID, branch, mode)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
			So(result.KNID, ShouldEqual, knID)
		})
	})
}

func Test_knowledgeNetworkService_ChildPermissionNavigation(t *testing.T) {
	Convey("A visible child exposes only a restricted knowledge network shell", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)
		service := &knowledgeNetworkService{kna: kna, ps: ps}
		parameter := interfaces.KNsQueryParams{
			PaginationQueryParameters: interfaces.PaginationQueryParameters{Limit: 10},
			Branch:                    interfaces.MAIN_BRANCH,
		}
		candidateQuery := parameter
		candidateQuery.OnlyIDs = true
		candidateQuery.Limit = -1
		detailQuery := parameter
		detailQuery.CandidateIDs = []string{"kn1"}
		detailQuery.Offset = 0
		detailQuery.Limit = 1

		candidateKNs := []*interfaces.KN{{KNID: "kn1"}}
		detailKNs := []*interfaces.KN{{
			KNID: "kn1", KNName: "Network 1", Branch: interfaces.MAIN_BRANCH,
			SkillContent: "private instructions",
			Creator:      interfaces.AccountInfo{ID: "creator-1"},
		}}
		childCandidates := []interfaces.KNChildResourceCandidate{
			{KNID: "kn1", ResourceID: "ot1", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE},
			{KNID: "kn1", ResourceID: "ot2", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE},
		}
		canonicalObjectIDs := []string{
			interfaces.KNChildResourceID("kn1", "ot1"),
			interfaces.KNChildResourceID("kn1", "ot2"),
		}

		gomock.InOrder(
			kna.EXPECT().ListKNs(gomock.Any(), candidateQuery).Return(candidateKNs, nil),
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{"kn1"},
				[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).
				Return(map[string]interfaces.PermissionResourceOps{}, nil),
			kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), []string{"kn1"}, interfaces.MAIN_BRANCH).
				Return(childCandidates, nil),
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE, canonicalObjectIDs,
				[]string(nil)).
				Return(map[string]interfaces.PermissionResourceOps{
					canonicalObjectIDs[0]: {ResourceID: canonicalObjectIDs[0], Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
					canonicalObjectIDs[1]: {ResourceID: canonicalObjectIDs[1], Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
				}, nil),
			kna.EXPECT().ListKNs(gomock.Any(), detailQuery).Return(detailKNs, nil),
		)

		kns, total, err := service.ListKNs(ctx, parameter)
		So(err, ShouldBeNil)
		So(total, ShouldEqual, 1)
		So(kns, ShouldHaveLength, 1)
		So(kns[0].KNName, ShouldEqual, "Network 1")
		So(kns[0].NavigationOnly, ShouldBeTrue)
		So(kns[0].Operations, ShouldBeEmpty)
		So(kns[0].SkillContent, ShouldBeEmpty)
		So(kns[0].Creator, ShouldResemble, interfaces.AccountInfo{})
	})

	Convey("Revoking the last visible child removes the knowledge network shell", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)
		service := &knowledgeNetworkService{kna: kna, ps: ps}
		parameter := interfaces.KNsQueryParams{
			PaginationQueryParameters: interfaces.PaginationQueryParameters{Limit: 10},
			Branch:                    interfaces.MAIN_BRANCH,
		}
		candidateQuery := parameter
		candidateQuery.OnlyIDs = true
		candidateQuery.Limit = -1
		canonicalObjectID := interfaces.KNChildResourceID("kn1", "ot1")

		gomock.InOrder(
			kna.EXPECT().ListKNs(gomock.Any(), candidateQuery).Return([]*interfaces.KN{{KNID: "kn1"}}, nil),
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{"kn1"},
				[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).
				Return(map[string]interfaces.PermissionResourceOps{}, nil),
			kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), []string{"kn1"}, interfaces.MAIN_BRANCH).
				Return([]interfaces.KNChildResourceCandidate{{
					KNID: "kn1", ResourceID: "ot1", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE,
				}}, nil),
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE, []string{canonicalObjectID},
				[]string(nil)).
				Return(map[string]interfaces.PermissionResourceOps{}, nil),
		)

		kns, total, err := service.ListKNs(ctx, parameter)
		So(err, ShouldBeNil)
		So(total, ShouldEqual, 0)
		So(kns, ShouldBeEmpty)
	})

	Convey("A child-visible network detail is reachable but cannot be exported", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)
		rta := bmock.NewMockRelationTypeAccess(mockCtrl)
		service := &knowledgeNetworkService{kna: kna, ps: ps, rta: rta}
		childCandidates := []interfaces.KNChildResourceCandidate{{
			KNID: "kn1", ResourceID: "rt1", Type: interfaces.RESOURCE_TYPE_RELATION_TYPE,
		}}
		canonicalRelationID := interfaces.KNChildResourceID("kn1", "rt1")
		expectVisibility := func() {
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{"kn1"},
				[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).
				Return(map[string]interfaces.PermissionResourceOps{}, nil)
			kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), []string{"kn1"}, interfaces.MAIN_BRANCH).
				Return(childCandidates, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_RELATION_TYPE, []string{canonicalRelationID},
				[]string(nil)).
				Return(map[string]interfaces.PermissionResourceOps{
					canonicalRelationID: {ResourceID: canonicalRelationID, Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
				}, nil)
			// The relation type opens the shell only because both of its ends are visible too.
			rta.EXPECT().GetRelationTypesByIDs(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, []string{"rt1"}).
				Return([]*interfaces.RelationType{{RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
					RTID: "rt1", SourceObjectTypeID: "ot1", TargetObjectTypeID: "ot2"}}}, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
				[]string{interfaces.KNChildResourceID("kn1", "ot1"), interfaces.KNChildResourceID("kn1", "ot2")},
				[]string(nil)).
				DoAndReturn(func(_ context.Context, _ string, ids, _ []string) (map[string]interfaces.PermissionResourceOps, error) {
					matched := map[string]interfaces.PermissionResourceOps{}
					for _, id := range ids {
						matched[id] = interfaces.PermissionResourceOps{ResourceID: id, Operations: []string{interfaces.OPERATION_TYPE_QUERY_DATA}}
					}
					return matched, nil
				})
		}

		kn := &interfaces.KN{KNID: "kn1", KNName: "Network 1", Branch: interfaces.MAIN_BRANCH, SkillContent: "private"}
		kna.EXPECT().GetKNByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return(kn, nil)
		expectVisibility()
		result, err := service.GetKNByID(ctx, "kn1", interfaces.MAIN_BRANCH, "")
		So(err, ShouldBeNil)
		So(result.NavigationOnly, ShouldBeTrue)
		So(result.SkillContent, ShouldBeEmpty)
		stats, err := service.GetStatByKN(ctx, result)
		So(err, ShouldBeNil)
		So(stats.RtTotal, ShouldEqual, 1)

		exportKN := &interfaces.KN{KNID: "kn1", KNName: "Network 1", Branch: interfaces.MAIN_BRANCH}
		kna.EXPECT().GetKNByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return(exportKN, nil)
		expectVisibility()
		result, err = service.GetKNByID(ctx, "kn1", interfaces.MAIN_BRANCH, interfaces.Mode_Export)
		So(result, ShouldBeNil)
		So(err, ShouldNotBeNil)
		So(err.(*httperrors.HTTPError).ErrorCode, ShouldEqual, httperrors.PublicError_Forbidden)
	})

	Convey("Restricted statistics count only visible child resources", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)
		service := &knowledgeNetworkService{kna: kna, ps: ps}
		kn := &interfaces.KN{KNID: "kn1", Branch: interfaces.MAIN_BRANCH, NavigationOnly: true}
		candidates := []interfaces.KNChildResourceCandidate{
			{KNID: "kn1", ResourceID: "ot1", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE},
			{KNID: "kn1", ResourceID: "ot2", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE},
			{KNID: "kn1", ResourceID: "metric1", Type: interfaces.RESOURCE_TYPE_METRIC},
		}

		ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{"kn1"},
			[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).
			Return(map[string]interfaces.PermissionResourceOps{}, nil)
		kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), []string{"kn1"}, interfaces.MAIN_BRANCH).
			Return(candidates, nil)
		ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(),
			[]string(nil)).
			DoAndReturn(func(_ context.Context, resourceType string, ids, _ []string) (map[string]interfaces.PermissionResourceOps, error) {
				matched := map[string]interfaces.PermissionResourceOps{}
				switch resourceType {
				case interfaces.RESOURCE_TYPE_OBJECT_TYPE:
					id := interfaces.KNChildResourceID("kn1", "ot1")
					matched[id] = interfaces.PermissionResourceOps{ResourceID: id, Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}}
				case interfaces.RESOURCE_TYPE_METRIC:
					matched[ids[0]] = interfaces.PermissionResourceOps{ResourceID: ids[0], Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}}
				}
				return matched, nil
			}).Times(2)

		stats, err := service.GetStatByKN(ctx, kn)
		So(err, ShouldBeNil)
		So(stats.OtTotal, ShouldEqual, 1)
		So(stats.MetricsTotal, ShouldEqual, 1)
		So(stats.RtTotal, ShouldEqual, 0)
		So(stats.SkillsTotal, ShouldEqual, 0)
	})
}

func Test_knowledgeNetworkService_ResolveKNReadAccess(t *testing.T) {
	Convey("Resolve knowledge network read access", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)
		service := &knowledgeNetworkService{kna: kna, ps: ps}
		knID := "kn1"
		branch := interfaces.MAIN_BRANCH

		Convey("A network detail reader receives full access", func() {
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{knID},
				[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).
				Return(map[string]interfaces.PermissionResourceOps{
					knID: {ResourceID: knID, Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
				}, nil)

			mode, err := service.ResolveKNReadAccess(ctx, knID, branch)

			So(err, ShouldBeNil)
			So(mode, ShouldEqual, interfaces.KN_READ_ACCESS_FULL)
		})

		Convey("A visible child receives navigation-only access", func() {
			canonicalID := interfaces.KNChildResourceID(knID, "ot1")
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{knID},
				[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).
				Return(map[string]interfaces.PermissionResourceOps{}, nil)
			kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), []string{knID}, branch).
				Return([]interfaces.KNChildResourceCandidate{{
					KNID: knID, ResourceID: "ot1", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE,
				}}, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE, []string{canonicalID},
				[]string(nil)).
				Return(map[string]interfaces.PermissionResourceOps{
					canonicalID: {ResourceID: canonicalID, Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
				}, nil)

			mode, err := service.ResolveKNReadAccess(ctx, knID, branch)

			So(err, ShouldBeNil)
			So(mode, ShouldEqual, interfaces.KN_READ_ACCESS_NAVIGATION_ONLY)
		})

		Convey("A query-only child receives navigation-only access", func() {
			canonicalID := interfaces.KNChildResourceID(knID, "ot1")
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{knID},
				[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).
				Return(map[string]interfaces.PermissionResourceOps{}, nil)
			kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), []string{knID}, branch).
				Return([]interfaces.KNChildResourceCandidate{{
					KNID: knID, ResourceID: "ot1", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE,
				}}, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE, []string{canonicalID},
				[]string(nil)).
				Return(map[string]interfaces.PermissionResourceOps{
					canonicalID: {ResourceID: canonicalID, Operations: []string{interfaces.OPERATION_TYPE_QUERY_DATA}},
				}, nil)

			mode, err := service.ResolveKNReadAccess(ctx, knID, branch)

			So(err, ShouldBeNil)
			So(mode, ShouldEqual, interfaces.KN_READ_ACCESS_NAVIGATION_ONLY)
		})

		Convey("A caller with neither network nor child visibility is forbidden", func() {
			canonicalID := interfaces.KNChildResourceID(knID, "ot1")
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{knID},
				[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).
				Return(map[string]interfaces.PermissionResourceOps{}, nil)
			kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), []string{knID}, branch).
				Return([]interfaces.KNChildResourceCandidate{{
					KNID: knID, ResourceID: "ot1", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE,
				}}, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE, []string{canonicalID},
				[]string(nil)).
				Return(map[string]interfaces.PermissionResourceOps{}, nil)

			mode, err := service.ResolveKNReadAccess(ctx, knID, branch)

			So(mode, ShouldBeEmpty)
			So(err, ShouldNotBeNil)
			So(err.(*httperrors.HTTPError).HTTPCode, ShouldEqual, http.StatusForbidden)
		})

		Convey("A permission dependency failure is not downgraded", func() {
			dependencyErr := httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, httperrors.PublicError_ServiceUnavailable)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{knID},
				[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).
				Return(nil, dependencyErr)

			mode, err := service.ResolveKNReadAccess(ctx, knID, branch)

			So(mode, ShouldBeEmpty)
			So(err, ShouldEqual, dependencyErr)
		})
	})
}

func Test_knowledgeNetworkService_ExportKNForProjectionDoesNotUseUserServices(t *testing.T) {
	Convey("Test projection export bypasses user authorization and enrichment\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		kna := bmock.NewMockKNAccess(mockCtrl)
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		rta := bmock.NewMockRelationTypeAccess(mockCtrl)
		ata := bmock.NewMockActionTypeAccess(mockCtrl)
		service := &knowledgeNetworkService{
			kna: kna, cga: cga, ota: ota, rta: rta, ata: ata,
		}

		kn := &interfaces.KN{KNID: "kn-allowed", KNName: "Allowed", Branch: interfaces.MAIN_BRANCH}
		kna.EXPECT().GetKNByID(gomock.Any(), "kn-allowed", interfaces.MAIN_BRANCH).Return(kn, nil)
		cga.EXPECT().ListConceptGroups(gomock.Any(), gomock.Any()).Return([]*interfaces.ConceptGroup{}, nil)
		ota.EXPECT().ListObjectTypes(gomock.Any(), nil, gomock.Any()).Return([]*interfaces.ObjectType{}, nil)
		rta.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.RelationType{}, nil)
		ata.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.ActionType{}, nil)

		result, err := service.ExportKNForProjection(ctx, "kn-allowed")
		So(err, ShouldBeNil)
		So(result, ShouldEqual, kn)
	})
}

func Test_knowledgeNetworkService_InsertDatasetData(t *testing.T) {
	Convey("Test InsertDatasetData\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			vbs:        vbs,
		}

		Convey("Success inserting dataset data\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(nil)

			err := service.InsertDatasetData(ctx, kn)
			So(err, ShouldBeNil)
		})

		Convey("Failed when WriteDatasetDocument returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			err := service.InsertDatasetData(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Success inserting dataset data with vector enabled\n", func() {
			appSettingWithVector := &common.AppSetting{
				ServerSetting: common.ServerSetting{
					DefaultSmallModelEnabled: true,
				},
			}
			vbaWithVector := bmock.NewMockVegaBackendService(mockCtrl)
			mfs := bmock.NewMockModelFactoryService(mockCtrl)

			serviceWithVector := &knowledgeNetworkService{
				appSetting: appSettingWithVector,
				vbs:        vbaWithVector,
				mfs:        mfs,
			}

			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				CommonInfo: interfaces.CommonInfo{
					Tags:          []string{"tag1"},
					Comment:       "comment",
					BKNRawContent: "detail",
				},
				Branch: interfaces.MAIN_BRANCH,
			}
			vectors := []*cond.VectorResp{
				{
					Vector: []float32{0.1, 0.2, 0.3},
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(vectors, nil)
			vbaWithVector.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(nil)

			err := serviceWithVector.InsertDatasetData(ctx, kn)
			So(err, ShouldBeNil)
		})

		Convey("Failed when GetDefaultModel returns error with vector enabled\n", func() {
			appSettingWithVector := &common.AppSetting{
				ServerSetting: common.ServerSetting{
					DefaultSmallModelEnabled: true,
				},
			}
			mfs := bmock.NewMockModelFactoryService(mockCtrl)

			serviceWithVector := &knowledgeNetworkService{
				appSetting: appSettingWithVector,
				mfs:        mfs,
			}

			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			err := serviceWithVector.InsertDatasetData(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when GetVector returns error with vector enabled\n", func() {
			appSettingWithVector := &common.AppSetting{
				ServerSetting: common.ServerSetting{
					DefaultSmallModelEnabled: true,
				},
			}
			mfs := bmock.NewMockModelFactoryService(mockCtrl)

			serviceWithVector := &knowledgeNetworkService{
				appSetting: appSettingWithVector,
				mfs:        mfs,
			}

			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			err := serviceWithVector.InsertDatasetData(ctx, kn)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_knowledgeNetworkService_UpdateKN(t *testing.T) {
	Convey("Test UpdateKN\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}
		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			kna:        kna,
			ps:         ps,
			vbs:        vbs,
			db:         db,
		}
		// A written network document keeps the creation info stored on its branch (#3433).
		kna.EXPECT().GetKNByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).
			Return(&interfaces.KN{KNID: "kn1", Branch: interfaces.MAIN_BRANCH}, nil).AnyTimes()
		Convey("Success updating KN\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().UpdateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().ListKNBranches(gomock.Any(), "kn1").Return([]string{interfaces.MAIN_BRANCH}, nil)
			smock.ExpectCommit()

			err := service.UpdateKN(ctx, nil, kn, false)
			So(err, ShouldBeNil)
		})

		Convey("Failed when permission check fails\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 403, berrors.BknBackend_KnowledgeNetwork_InternalError))

			err := service.UpdateKN(ctx, nil, kn, false)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when UpdateKN returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().UpdateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()

			err := service.UpdateKN(ctx, nil, kn, false)
			So(err, ShouldNotBeNil)
		})

		Convey("Returns not found when the network is not on the branch\n", func() {
			kn := &interfaces.KN{KNID: "kn1", KNName: "kn1", Branch: "dev"}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().UpdateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(common.ErrRowNotFound)
			smock.ExpectRollback()

			err := service.UpdateKN(ctx, nil, kn, false)
			httpErr := &httperrors.HTTPError{}
			So(errors.As(err, &httpErr), ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusNotFound)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_NotFound)
		})

		Convey("Failed when InsertDatasetData returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().UpdateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()

			err := service.UpdateKN(ctx, nil, kn, false)
			So(err, ShouldNotBeNil)
		})

		Convey("Success with IfNameModify true\n", func() {
			kn := &interfaces.KN{
				KNID:         "kn1",
				KNName:       "kn1",
				Branch:       interfaces.MAIN_BRANCH,
				IfNameModify: true,
			}
			ps2 := bmock.NewMockPermissionService(mockCtrl)
			filterAllChildren(ps2)

			service := &knowledgeNetworkService{
				appSetting: appSetting,
				kna:        kna,
				ps:         ps2,
				vbs:        vbs,
				db:         db,
			}

			smock.ExpectBegin()
			ps2.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().UpdateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().ListKNBranches(gomock.Any(), "kn1").Return([]string{interfaces.MAIN_BRANCH}, nil)
			ps2.EXPECT().UpdateResource(gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectCommit()

			err := service.UpdateKN(ctx, nil, kn, false)
			So(err, ShouldBeNil)
		})

		Convey("Failed when UpdateResource returns error\n", func() {
			kn := &interfaces.KN{
				KNID:         "kn1",
				KNName:       "kn1",
				Branch:       interfaces.MAIN_BRANCH,
				IfNameModify: true,
			}
			ps2 := bmock.NewMockPermissionService(mockCtrl)
			filterAllChildren(ps2)

			service := &knowledgeNetworkService{
				appSetting: appSetting,
				kna:        kna,
				ps:         ps2,
				vbs:        vbs,
				db:         db,
			}

			smock.ExpectBegin()
			ps2.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().UpdateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().ListKNBranches(gomock.Any(), "kn1").Return([]string{interfaces.MAIN_BRANCH}, nil)
			ps2.EXPECT().UpdateResource(gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectCommit()

			err := service.UpdateKN(ctx, nil, kn, false)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_knowledgeNetworkService_DeleteKN(t *testing.T) {
	Convey("Test DeleteKN\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		rts := bmock.NewMockRelationTypeService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		riskTypeS := bmock.NewMockRiskTypeService(mockCtrl)
		cgs := bmock.NewMockConceptGroupService(mockCtrl)
		cbs := bmock.NewMockCapabilityBindingService(mockCtrl)
		vts := bmock.NewMockValueTypeService(mockCtrl)

		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			kna:        kna,
			ps:         ps,
			vbs:        vbs,
			ots:        ots,
			rts:        rts,
			ats:        ats,
			riskTypeS:  riskTypeS,
			cgs:        cgs,
			cbs:        cbs,
			vts:        vts,
			db:         db,
		}
		kna.EXPECT().ListKNBranches(gomock.Any(), "kn1").Return([]string{interfaces.MAIN_BRANCH}, nil).AnyTimes()
		kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), []string{"kn1"}, interfaces.MAIN_BRANCH).
			Return(nil, nil).AnyTimes()

		Convey("Success deleting KN\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().DeleteKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(1), nil)
			ots.EXPECT().DeleteObjectTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().DeleteRelationTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			riskTypeS.EXPECT().DeleteRiskTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vts.EXPECT().DeleteValueTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cgs.EXPECT().DeleteConceptGroupsByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			// Deleting a network must clear its capability bindings: a knowledge network ID can
			// be supplied by the caller, so leftover rows would be inherited by a network
			// recreated under the same ID.
			cbs.EXPECT().DeleteCapabilitiesByKnID(gomock.Any(), gomock.Any(), "kn1", gomock.Any()).Return(nil)
			vbs.EXPECT().DeleteDatasetDocumentByID(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any()).Return(nil)
			vbs.EXPECT().DeleteDatasetDocumentsByQuery(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any()).Return(nil)
			ps.EXPECT().DeleteResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectCommit()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldBeNil)
		})

		Convey("Deleting KN removes its events in the same transaction\n", func() {
			kn := &interfaces.KN{KNID: "kn1", KNName: "kn1", Branch: interfaces.MAIN_BRANCH}
			cleanup := &knEventCleanupStub{}
			previous := rootlogics.KECA
			rootlogics.KECA = cleanup
			defer func() { rootlogics.KECA = previous }()

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().DeleteKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(1), nil)
			ots.EXPECT().DeleteObjectTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().DeleteRelationTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			riskTypeS.EXPECT().DeleteRiskTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vts.EXPECT().DeleteValueTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cgs.EXPECT().DeleteConceptGroupsByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cbs.EXPECT().DeleteCapabilitiesByKnID(gomock.Any(), gomock.Any(), "kn1", gomock.Any()).Return(nil)
			vbs.EXPECT().DeleteDatasetDocumentByID(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any()).Return(nil)
			vbs.EXPECT().DeleteDatasetDocumentsByQuery(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any()).Return(nil)
			ps.EXPECT().DeleteResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectCommit()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldBeNil)
			So(cleanup.knIDs, ShouldResemble, []string{"kn1"})
			So(cleanup.withTx, ShouldBeTrue)
		})

		Convey("Failed event cleanup rolls the deletion back\n", func() {
			kn := &interfaces.KN{KNID: "kn1", KNName: "kn1", Branch: interfaces.MAIN_BRANCH}
			previous := rootlogics.KECA
			cleanupErr := errors.New("events table unavailable")
			cleanup := &knEventCleanupStub{err: cleanupErr}
			rootlogics.KECA = cleanup
			defer func() { rootlogics.KECA = previous }()

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectRollback()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldEqual, cleanupErr)
			So(cleanup.knIDs, ShouldResemble, []string{"kn1"})
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("Failed when permission check fails\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 403, berrors.BknBackend_KnowledgeNetwork_InternalError))

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteKN returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().DeleteRelationTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			riskTypeS.EXPECT().DeleteRiskTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cgs.EXPECT().DeleteConceptGroupsByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ots.EXPECT().DeleteObjectTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vts.EXPECT().DeleteValueTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cbs.EXPECT().DeleteCapabilitiesByKnID(gomock.Any(), gomock.Any(), "kn1", gomock.Any()).Return(nil)
			vbs.EXPECT().DeleteDatasetDocumentByID(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any()).Return(nil)
			vbs.EXPECT().DeleteDatasetDocumentsByQuery(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any()).Return(nil)
			kna.EXPECT().DeleteKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(0), httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteObjectTypesByKnID returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().DeleteRelationTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			riskTypeS.EXPECT().DeleteRiskTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cgs.EXPECT().DeleteConceptGroupsByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ots.EXPECT().DeleteObjectTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteRelationTypesByKnID returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().DeleteRelationTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteActionTypesByKnID returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteConceptGroupsByKnID returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().DeleteRelationTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			riskTypeS.EXPECT().DeleteRiskTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cgs.EXPECT().DeleteConceptGroupsByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteDatasetDocumentByID returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ots.EXPECT().DeleteObjectTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().DeleteRelationTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			riskTypeS.EXPECT().DeleteRiskTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vts.EXPECT().DeleteValueTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cgs.EXPECT().DeleteConceptGroupsByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			// Deleting a network must clear its capability bindings: a knowledge network ID can
			// be supplied by the caller, so leftover rows would be inherited by a network
			// recreated under the same ID.
			cbs.EXPECT().DeleteCapabilitiesByKnID(gomock.Any(), gomock.Any(), "kn1", gomock.Any()).Return(nil)
			// The Vega client returns a plain error; the handler expects an HTTP error.
			vbs.EXPECT().DeleteDatasetDocumentByID(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any()).Return(errors.New("vega dependency request failed"))
			smock.ExpectRollback()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldNotBeNil)
			_, isHTTPError := err.(*httperrors.HTTPError)
			So(isHTTPError, ShouldBeTrue)
		})

		Convey("Failed when DeleteDatasetDocumentsByQuery returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ots.EXPECT().DeleteObjectTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().DeleteRelationTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			riskTypeS.EXPECT().DeleteRiskTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vts.EXPECT().DeleteValueTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cgs.EXPECT().DeleteConceptGroupsByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			// Deleting a network must clear its capability bindings: a knowledge network ID can
			// be supplied by the caller, so leftover rows would be inherited by a network
			// recreated under the same ID.
			cbs.EXPECT().DeleteCapabilitiesByKnID(gomock.Any(), gomock.Any(), "kn1", gomock.Any()).Return(nil)
			vbs.EXPECT().DeleteDatasetDocumentByID(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any()).Return(nil)
			vbs.EXPECT().DeleteDatasetDocumentsByQuery(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed after commit when DeleteResources returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().DeleteKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(1), nil)
			ots.EXPECT().DeleteObjectTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().DeleteRelationTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			riskTypeS.EXPECT().DeleteRiskTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vts.EXPECT().DeleteValueTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cgs.EXPECT().DeleteConceptGroupsByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			// Deleting a network must clear its capability bindings: a knowledge network ID can
			// be supplied by the caller, so leftover rows would be inherited by a network
			// recreated under the same ID.
			cbs.EXPECT().DeleteCapabilitiesByKnID(gomock.Any(), gomock.Any(), "kn1", gomock.Any()).Return(nil)
			vbs.EXPECT().DeleteDatasetDocumentByID(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any()).Return(nil)
			vbs.EXPECT().DeleteDatasetDocumentsByQuery(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any()).Return(nil)
			ps.EXPECT().DeleteResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectCommit()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteRiskTypesByKnID returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().DeleteRelationTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			riskTypeS.EXPECT().DeleteRiskTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteValueTypesByKnID returns error\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().DeleteRelationTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			riskTypeS.EXPECT().DeleteRiskTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cgs.EXPECT().DeleteConceptGroupsByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ots.EXPECT().DeleteObjectTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vts.EXPECT().DeleteValueTypesByKnID(gomock.Any(), gomock.Any(), "kn1", interfaces.MAIN_BRANCH).
				Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ValueType_InternalError))
			smock.ExpectRollback()

			err := service.DeleteKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})
	})
}

// Deleting a network removes every branch it has, and its action schedules, in one transaction.
// A network whose main row is gone (left by deletes before every branch was removed) is deleted
// through a branch it still has.
func Test_knowledgeNetworkService_DeleteKN_AllBranches(t *testing.T) {
	cases := []struct {
		name     string
		request  string
		branches []string
	}{
		{"main with a dev branch", interfaces.MAIN_BRANCH, []string{"dev", interfaces.MAIN_BRANCH}},
		{"dev left without main", "dev", []string{"dev"}},
	}
	for _, tc := range cases {
		Convey("DeleteKN removes every branch and the schedules: "+tc.name+"\n", t, func() {
			ctx := context.Background()
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			kna := bmock.NewMockKNAccess(mockCtrl)
			ps := bmock.NewMockPermissionService(mockCtrl)
			filterAllChildren(ps)
			vbs := bmock.NewMockVegaBackendService(mockCtrl)
			ots := bmock.NewMockObjectTypeService(mockCtrl)
			rts := bmock.NewMockRelationTypeService(mockCtrl)
			ats := bmock.NewMockActionTypeService(mockCtrl)
			riskTypeS := bmock.NewMockRiskTypeService(mockCtrl)
			cgs := bmock.NewMockConceptGroupService(mockCtrl)
			cbs := bmock.NewMockCapabilityBindingService(mockCtrl)
			vts := bmock.NewMockValueTypeService(mockCtrl)
			asa := bmock.NewMockActionScheduleAccess(mockCtrl)
			previous := rootlogics.ASA
			rootlogics.ASA = asa
			defer func() { rootlogics.ASA = previous }()

			db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			service := &knowledgeNetworkService{appSetting: &common.AppSetting{}, kna: kna, ps: ps, vbs: vbs,
				ots: ots, rts: rts, ats: ats, riskTypeS: riskTypeS, cgs: cgs, cbs: cbs, vts: vts, db: db}

			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().ListKNBranches(gomock.Any(), "kn1").Return(tc.branches, nil)
			for _, branch := range tc.branches {
				candidates := []interfaces.KNChildResourceCandidate(nil)
				if branch == "dev" {
					// An object type created only on dev still has a policy to remove.
					candidates = []interfaces.KNChildResourceCandidate{
						{KNID: "kn1", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE, ResourceID: "ot-dev"}}
				}
				kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), []string{"kn1"}, branch).Return(candidates, nil)
			}
			ps.EXPECT().DeleteResources(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
				[]string{"kn1/ot-dev"}).Return(nil)

			smock.ExpectBegin()
			asa.EXPECT().DeleteSchedulesByKnID(gomock.Any(), gomock.Not(gomock.Nil()), "kn1").Return(nil)
			for _, branch := range tc.branches {
				ats.EXPECT().DeleteActionTypesByKnID(gomock.Any(), gomock.Any(), "kn1", branch).Return(nil)
				rts.EXPECT().DeleteRelationTypesByKnID(gomock.Any(), gomock.Any(), "kn1", branch).Return(nil)
				riskTypeS.EXPECT().DeleteRiskTypesByKnID(gomock.Any(), gomock.Any(), "kn1", branch).Return(nil)
				cgs.EXPECT().DeleteConceptGroupsByKnID(gomock.Any(), gomock.Any(), "kn1", branch).Return(nil)
				ots.EXPECT().DeleteObjectTypesByKnID(gomock.Any(), gomock.Any(), "kn1", branch).Return(nil)
				vts.EXPECT().DeleteValueTypesByKnID(gomock.Any(), gomock.Any(), "kn1", branch).Return(nil)
				cbs.EXPECT().DeleteCapabilitiesByKnID(gomock.Any(), gomock.Any(), "kn1", branch).Return(nil)
				vbs.EXPECT().DeleteDatasetDocumentByID(gomock.Any(), interfaces.BKN_DATASET_ID,
					interfaces.GenerateConceptDocuemtnID("kn1", interfaces.MODULE_TYPE_KN, "kn1", branch)).Return(nil)
				vbs.EXPECT().DeleteDatasetDocumentsByQuery(gomock.Any(), interfaces.BKN_DATASET_ID, map[string]any{
					"operation": "and",
					"sub_conditions": []map[string]any{
						{"field": "kn_id", "operation": "==", "value": "kn1", "value_from": "const"},
						{"field": "branch", "operation": "==", "value": branch, "value_from": "const"},
					},
				}).Return(nil)
				kna.EXPECT().DeleteKN(gomock.Any(), gomock.Any(), "kn1", branch).Return(int64(1), nil)
			}
			smock.ExpectCommit()
			ps.EXPECT().DeleteResources(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{"kn1"}).Return(nil)

			err := service.DeleteKN(ctx, &interfaces.KN{KNID: "kn1", Branch: tc.request})
			So(err, ShouldBeNil)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})
	}
}

func TestCleanupKNChildAuthorizationFollowsDependencyOrder(t *testing.T) {
	ctrl := gomock.NewController(t)
	kna := bmock.NewMockKNAccess(ctrl)
	ps := bmock.NewMockPermissionService(ctrl)
	filterAllChildren(ps)
	service := &knowledgeNetworkService{kna: kna, ps: ps}

	kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), []string{"kn1"}, interfaces.MAIN_BRANCH).
		Return([]interfaces.KNChildResourceCandidate{
			{KNID: "kn1", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE, ResourceID: "object-1"},
			{KNID: "kn1", Type: interfaces.RESOURCE_TYPE_RELATION_TYPE, ResourceID: "relation-1"},
			{KNID: "other", Type: interfaces.RESOURCE_TYPE_ACTION_TYPE, ResourceID: "ignored"},
			{KNID: "kn1", Type: interfaces.RESOURCE_TYPE_METRIC, ResourceID: "metric-1"},
			{KNID: "kn1", Type: interfaces.RESOURCE_TYPE_METRIC, ResourceID: "metric-1"},
		}, nil)
	gomock.InOrder(
		ps.EXPECT().DeleteResources(gomock.Any(), interfaces.RESOURCE_TYPE_METRIC,
			[]string{"kn1/metric-1"}).Return(nil),
		ps.EXPECT().DeleteResources(gomock.Any(), interfaces.RESOURCE_TYPE_RELATION_TYPE,
			[]string{"kn1/relation-1"}).Return(nil),
		ps.EXPECT().DeleteResources(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
			[]string{"kn1/object-1"}).Return(nil),
	)

	if err := service.cleanupKNChildAuthorization(t.Context(), "kn1", interfaces.MAIN_BRANCH); err != nil {
		t.Fatalf("cleanupKNChildAuthorization() error = %v", err)
	}
}

func Test_knowledgeNetworkService_ListKnSrcs(t *testing.T) {
	Convey("Test ListKnSrcs\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			kna:        kna,
			ps:         ps,
		}

		Convey("Success listing KN sources\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 0,
				},
			}
			knList := []interfaces.PermissionResource{
				{
					ID:   "kn1",
					Name: "kn1",
				},
			}

			kna.EXPECT().ListKnSrcs(gomock.Any(), gomock.Any()).Return(knList, nil)
			ps.EXPECT().FilterVisibleResources(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{
					"kn1": {
						Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL},
					},
				}, nil)

			resources, total, err := service.ListKnSrcs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 1)
			So(len(resources), ShouldEqual, 1)
		})

		Convey("Success with empty result\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 0,
				},
			}

			kna.EXPECT().ListKnSrcs(gomock.Any(), gomock.Any()).Return([]interfaces.PermissionResource{}, nil)

			resources, total, err := service.ListKnSrcs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 0)
			So(len(resources), ShouldEqual, 0)
		})

		Convey("Failed when access layer returns error\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 0,
				},
			}

			kna.EXPECT().ListKnSrcs(gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			resources, total, err := service.ListKnSrcs(ctx, parameter)
			So(err, ShouldNotBeNil)
			So(total, ShouldEqual, 0)
			So(len(resources), ShouldEqual, 0)
		})

		Convey("Failed when FilterResources returns error\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 0,
				},
			}
			knList := []interfaces.PermissionResource{
				{
					ID:   "kn1",
					Name: "kn1",
				},
			}

			kna.EXPECT().ListKnSrcs(gomock.Any(), gomock.Any()).Return(knList, nil)
			ps.EXPECT().FilterVisibleResources(gomock.Any(), gomock.Any(),
				gomock.Any(), gomock.Any()).
				Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			resources, total, err := service.ListKnSrcs(ctx, parameter)
			So(err, ShouldNotBeNil)
			So(total, ShouldEqual, 0)
			So(len(resources), ShouldEqual, 0)
		})

		Convey("Success with Limit = -1\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  -1,
					Offset: 0,
				},
			}
			knList := []interfaces.PermissionResource{
				{
					ID:   "kn1",
					Name: "kn1",
				},
			}

			kna.EXPECT().ListKnSrcs(gomock.Any(), gomock.Any()).Return(knList, nil)
			ps.EXPECT().FilterVisibleResources(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{
					"kn1": {
						Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL},
					},
				}, nil)

			resources, total, err := service.ListKnSrcs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 1)
			So(len(resources), ShouldEqual, 1)
		})

		Convey("Success with Offset out of bounds\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 100,
				},
			}
			knList := []interfaces.PermissionResource{
				{
					ID:   "kn1",
					Name: "kn1",
				},
			}

			kna.EXPECT().ListKnSrcs(gomock.Any(), gomock.Any()).Return(knList, nil)
			ps.EXPECT().FilterVisibleResources(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{
					"kn1": {
						Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL},
					},
				}, nil)

			resources, total, err := service.ListKnSrcs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 1)
			So(len(resources), ShouldEqual, 0)
		})

		Convey("Success with pagination\n", func() {
			parameter := interfaces.KNsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  2,
					Offset: 1,
				},
			}
			knList := []interfaces.PermissionResource{
				{ID: "kn1", Name: "kn1"},
				{ID: "kn2", Name: "kn2"},
				{ID: "kn3", Name: "kn3"},
			}

			kna.EXPECT().ListKnSrcs(gomock.Any(), gomock.Any()).Return(knList, nil)
			ps.EXPECT().FilterVisibleResources(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(map[string]interfaces.PermissionResourceOps{
					"kn1": {Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
					"kn2": {Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
					"kn3": {Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
				}, nil)

			resources, total, err := service.ListKnSrcs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 3)
			So(len(resources), ShouldEqual, 2)
			So(resources[0].ID, ShouldEqual, "kn2")
		})
	})
}

func Test_knowledgeNetworkService_GetRelationTypePaths(t *testing.T) {
	Convey("Test GetRelationTypePaths\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		kna := bmock.NewMockKNAccess(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)
		rta := bmock.NewMockRelationTypeAccess(mockCtrl)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			kna:        kna,
			ots:        ots,
			ps:         ps,
			rta:        rta,
		}
		allowKNView := func() {
			ps.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
				Type: interfaces.RESOURCE_TYPE_KN,
				ID:   "kn1",
			}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).Return(nil)
		}

		Convey("Success getting relation type paths\n", func() {
			query := interfaces.RelationTypePathsBaseOnSource{
				KNID:              "kn1",
				Branch:            interfaces.MAIN_BRANCH,
				SourceObjecTypeId: "ot1",
				Direction:         "out",
				PathLength:        1,
			}
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "ot1",
				},
			}
			neighborPathsMap := map[string][]interfaces.RelationTypePath{
				"ot1": {
					{
						ObjectTypes: []interfaces.ObjectTypeWithKeyField{
							{OTID: "ot1"},
							{OTID: "ot2"},
						},
						TypeEdges: []interfaces.TypeEdge{
							{RelationTypeId: "rt1"},
						},
						Length: 1,
					},
				},
			}

			allowKNView()
			ots.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&objectType, nil).AnyTimes()
			kna.EXPECT().GetNeighborPathsBatch(gomock.Any(), gomock.Any(), gomock.Any()).Return(neighborPathsMap, nil)

			paths, err := service.GetRelationTypePaths(ctx, query)
			So(err, ShouldBeNil)
			So(len(paths), ShouldBeGreaterThanOrEqualTo, 0)
		})

		Convey("Success with path length 0\n", func() {
			query := interfaces.RelationTypePathsBaseOnSource{
				KNID:              "kn1",
				Branch:            interfaces.MAIN_BRANCH,
				SourceObjecTypeId: "ot1",
				Direction:         "out",
				PathLength:        0,
			}
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "ot1",
				},
			}

			allowKNView()
			ots.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&objectType, nil).AnyTimes()

			paths, err := service.GetRelationTypePaths(ctx, query)
			So(err, ShouldBeNil)
			So(len(paths), ShouldEqual, 1)
		})

		Convey("Failed when GetObjectTypesByIDs returns error\n", func() {
			query := interfaces.RelationTypePathsBaseOnSource{
				KNID:              "kn1",
				Branch:            interfaces.MAIN_BRANCH,
				SourceObjecTypeId: "ot1",
				Direction:         "out",
				PathLength:        1,
			}

			allowKNView()
			ots.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			paths, err := service.GetRelationTypePaths(ctx, query)
			So(err, ShouldNotBeNil)
			So(paths, ShouldBeNil)
		})

		Convey("Keeps not found when the source object type does not exist\n", func() {
			query := interfaces.RelationTypePathsBaseOnSource{
				KNID:              "kn1",
				Branch:            interfaces.MAIN_BRANCH,
				SourceObjecTypeId: "missing",
				Direction:         "bidirectional",
				PathLength:        1,
			}

			allowKNView()
			ots.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), "kn1", interfaces.MAIN_BRANCH, "missing").
				Return(nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound))

			paths, err := service.GetRelationTypePaths(ctx, query)
			So(paths, ShouldBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusNotFound)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_ObjectTypeNotFound)
		})

		Convey("Failed when GetNeighborPathsBatch returns error\n", func() {
			query := interfaces.RelationTypePathsBaseOnSource{
				KNID:              "kn1",
				Branch:            interfaces.MAIN_BRANCH,
				SourceObjecTypeId: "ot1",
				Direction:         "out",
				PathLength:        1,
			}
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "ot1",
				},
			}

			allowKNView()
			ots.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&objectType, nil).AnyTimes()
			kna.EXPECT().GetNeighborPathsBatch(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))

			paths, err := service.GetRelationTypePaths(ctx, query)
			So(err, ShouldNotBeNil)
			So(paths, ShouldBeNil)
		})

		Convey("Success with no neighbors\n", func() {
			query := interfaces.RelationTypePathsBaseOnSource{
				KNID:              "kn1",
				Branch:            interfaces.MAIN_BRANCH,
				SourceObjecTypeId: "ot1",
				Direction:         "out",
				PathLength:        1,
			}
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "ot1",
				},
			}
			neighborPathsMap := map[string][]interfaces.RelationTypePath{
				"ot1": {},
			}

			allowKNView()
			ots.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&objectType, nil).AnyTimes()
			kna.EXPECT().GetNeighborPathsBatch(gomock.Any(), gomock.Any(), gomock.Any()).Return(neighborPathsMap, nil)

			paths, err := service.GetRelationTypePaths(ctx, query)
			So(err, ShouldBeNil)
			So(len(paths), ShouldEqual, 1)
		})

		Convey("Child-only visibility without the source object type cannot read the relation graph\n", func() {
			query := interfaces.RelationTypePathsBaseOnSource{
				KNID:              "kn1",
				Branch:            interfaces.MAIN_BRANCH,
				SourceObjecTypeId: "ot1",
				Direction:         "out",
				PathLength:        1,
			}
			ps.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
				Type: interfaces.RESOURCE_TYPE_KN,
				ID:   "kn1",
			}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).
				Return(httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden))
			// The network has no relation type, and the caller holds no view_detail on the source
			// object type (#1553).
			rta.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.RelationType{}, nil)
			ps.EXPECT().FilterVisibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
				[]string{"kn1/ot1"}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).
				Return(map[string]interfaces.PermissionResourceOps{}, nil)

			paths, err := service.GetRelationTypePaths(ctx, query)
			So(err, ShouldNotBeNil)
			So(paths, ShouldBeNil)
			So(err.(*httperrors.HTTPError).ErrorCode, ShouldEqual, httperrors.PublicError_Forbidden)
		})
	})
}

func Test_knowledgeNetworkService_CreateKN(t *testing.T) {
	Convey("Test CreateKN\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}
		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		filterAllChildren(ps)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			kna:        kna,
			ps:         ps,
			vbs:        vbs,
			db:         db,
		}

		Convey("Success creating KN with normal mode\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			mode := interfaces.ImportMode_Normal

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(nil)
			ps.EXPECT().CreateResources(gomock.Any(), []interfaces.PermissionResource{{
				ID: "kn1", Type: interfaces.RESOURCE_TYPE_KN, Name: "kn1",
			}}, []string{interfaces.OPERATION_TYPE_FULL_BUSINESS_ACCESS,
				interfaces.OPERATION_TYPE_AUTHORIZE}).Return(nil)
			smock.ExpectCommit()

			knID, err := service.CreateKN(ctx, kn, mode, true)
			So(err, ShouldBeNil)
			So(knID, ShouldNotBeEmpty)
		})

		Convey("Commit failure compensates root authorization and dataset documents\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return("", false, nil)
			kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(nil)
			ps.EXPECT().CreateResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectCommit().WillReturnError(errors.New("commit failed"))
			ps.EXPECT().DeleteResources(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{"kn1"}).Return(nil)
			vbs.EXPECT().DeleteDatasetDocumentByID(gomock.Any(), interfaces.BKN_DATASET_ID,
				interfaces.GenerateConceptDocuemtnID("kn1", interfaces.MODULE_TYPE_KN, "kn1", interfaces.MAIN_BRANCH)).Return(nil)

			knID, err := service.CreateKN(ctx, kn, interfaces.ImportMode_Normal, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "kn1")
		})

		Convey("Failed when permission check fails\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			mode := interfaces.ImportMode_Normal

			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 403, berrors.BknBackend_KnowledgeNetwork_InternalError))

			knID, err := service.CreateKN(ctx, kn, mode, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
		})

		Convey("Failed when KN ID already exists in normal mode\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			mode := interfaces.ImportMode_Normal

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("kn1", true, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			smock.ExpectRollback()

			knID, err := service.CreateKN(ctx, kn, mode, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_KNIDExisted)
		})

		Convey("Success with empty KNID generates new ID\n", func() {
			kn := &interfaces.KN{
				KNID:   "",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			mode := interfaces.ImportMode_Normal

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Do(func(ctx, knID, branch interface{}) {
				So(knID, ShouldNotBeEmpty)
			}).Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(nil)
			ps.EXPECT().CreateResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectCommit()

			knID, err := service.CreateKN(ctx, kn, mode, true)
			So(err, ShouldBeNil)
			So(knID, ShouldNotBeEmpty)
		})

		Convey("Ignore skips conflicting child definitions when KN exists\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
				ConceptGroups: []*interfaces.ConceptGroup{{
					CGID: "cg1", ObjectTypes: []*interfaces.ObjectType{{
						ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "nested"},
					}},
				}},
				ObjectTypes: []*interfaces.ObjectType{{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "top-level"},
				}},
			}
			mode := interfaces.ImportMode_Ignore

			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("kn1", true, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)

			knID, err := service.CreateKN(ctx, kn, mode, true)
			So(err, ShouldBeNil)
			So(knID, ShouldEqual, "kn1")
			So(kn.ImportSkipped, ShouldBeTrue)
			So(kn.ObjectTypes[0].OTName, ShouldEqual, "top-level")
		})

		Convey("Ignore rejects a name owned by a different KN ID\n", func() {
			kn := &interfaces.KN{
				KNID:   "new-kn-id",
				KNName: "existing-name",
				Branch: interfaces.MAIN_BRANCH,
			}

			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), "new-kn-id", interfaces.MAIN_BRANCH).
				Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), "existing-name", interfaces.MAIN_BRANCH).
				Return("existing-kn-id", true, nil)

			knID, err := service.CreateKN(ctx, kn, interfaces.ImportMode_Ignore, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldBeEmpty)
			So(err.(*httperrors.HTTPError).ErrorCode,
				ShouldEqual, berrors.BknBackend_KnowledgeNetwork_KNNameExisted)
			So(kn.KNID, ShouldEqual, "new-kn-id")
		})

		Convey("Success with Overwrite mode when ID exists\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
				ConceptGroups: []*interfaces.ConceptGroup{{
					CGID: "cg1", KNID: "kn1", Branch: interfaces.MAIN_BRANCH,
				}},
			}
			mode := interfaces.ImportMode_Overwrite
			kna2 := bmock.NewMockKNAccess(mockCtrl)
			ots := bmock.NewMockObjectTypeService(mockCtrl)
			rts := bmock.NewMockRelationTypeService(mockCtrl)
			ats := bmock.NewMockActionTypeService(mockCtrl)
			cgs := bmock.NewMockConceptGroupService(mockCtrl)
			cga := bmock.NewMockConceptGroupAccess(mockCtrl)
			ota := bmock.NewMockObjectTypeAccess(mockCtrl)
			rta := bmock.NewMockRelationTypeAccess(mockCtrl)
			ata := bmock.NewMockActionTypeAccess(mockCtrl)

			service := &knowledgeNetworkService{
				appSetting: appSetting,
				kna:        kna2,
				ps:         ps,
				vbs:        vbs,
				db:         db,
				ots:        ots,
				rts:        rts,
				ats:        ats,
				cgs:        cgs,
				cga:        cga,
				ota:        ota,
				rta:        rta,
				ata:        ata,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			// CreateKN handleKNImportMode + UpdateKN(strict) → ValidateKN(..., Overwrite) → handleKNImportMode again
			kna2.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("kn1", true, nil).AnyTimes()
			kna2.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("kn1", true, nil).AnyTimes()
			// Once to validate the import, once to keep the stored creation info (#3433).
			kna2.EXPECT().GetKNByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return(&interfaces.KN{
				KNID: "kn1", Branch: interfaces.MAIN_BRANCH,
			}, nil).Times(2)
			cga.EXPECT().ListConceptGroups(gomock.Any(), gomock.Any()).Return(nil, nil)
			ota.EXPECT().ListObjectTypes(gomock.Any(), nil, gomock.Any()).Return(nil, nil)
			rta.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return(nil, nil)
			ata.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return(nil, nil)
			cgs.EXPECT().ValidateConceptGroups(gomock.Any(), "kn1", interfaces.MAIN_BRANCH,
				kn.ConceptGroups, true, gomock.Any(), interfaces.ImportMode_Overwrite).Return(nil)
			kna2.EXPECT().UpdateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna2.EXPECT().ListKNBranches(gomock.Any(), "kn1").Return([]string{interfaces.MAIN_BRANCH}, nil)
			cga.EXPECT().GetConceptIDsGroupedByConceptGroupIDs(gomock.Any(), "kn1", interfaces.MAIN_BRANCH,
				[]string{"cg1"}, interfaces.MODULE_TYPE_OBJECT_TYPE).Return(map[string][]string{}, nil)
			cgs.EXPECT().CreateConceptGroups(gomock.Any(), gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, true).
				DoAndReturn(func(childCtx context.Context, _ *sql.Tx, groups []*interfaces.ConceptGroup,
					_ string, _ bool) ([]string, error) {
					So(permission.KNImportPermissionPrechecked(childCtx), ShouldBeFalse)
					So(groups, ShouldHaveLength, 1)
					So(groups[0].CGID, ShouldEqual, "cg1")
					return []string{"cg1"}, nil
				})
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			smock.ExpectCommit()

			knID, err := service.CreateKN(ctx, kn, mode, true)
			So(err, ShouldBeNil)
			So(knID, ShouldEqual, "kn1")
		})

		Convey("Overwrite stops before mutation when its compensation snapshot fails\n", func() {
			kn := &interfaces.KN{KNID: "kn1", KNName: "kn1", Branch: interfaces.MAIN_BRANCH}
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return("kn1", true, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return("kn1", true, nil)
			kna.EXPECT().GetKNByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).
				Return(nil, errors.New("snapshot unavailable"))

			knID, err := service.CreateKN(ctx, kn, interfaces.ImportMode_Overwrite, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
		})

		Convey("Failed overwrite restores the preloaded knowledge network index\n", func() {
			kn := &interfaces.KN{KNID: "kn1", KNName: "new-name", Branch: interfaces.MAIN_BRANCH}
			old := &interfaces.KN{KNID: "kn1", KNName: "old-name", Branch: interfaces.MAIN_BRANCH}
			cga := bmock.NewMockConceptGroupAccess(mockCtrl)
			ota := bmock.NewMockObjectTypeAccess(mockCtrl)
			rta := bmock.NewMockRelationTypeAccess(mockCtrl)
			ata := bmock.NewMockActionTypeAccess(mockCtrl)
			serviceWithSnapshot := &knowledgeNetworkService{
				appSetting: appSetting, kna: kna, ps: ps, vbs: vbs, db: db,
				cga: cga, ota: ota, rta: rta, ata: ata,
			}

			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(2)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return("old-name", true, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), "new-name", interfaces.MAIN_BRANCH).Return("", false, nil)
			// The compensation snapshot, then the stored creation info for the new document (#3433).
			kna.EXPECT().GetKNByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return(old, nil).Times(2)
			cga.EXPECT().ListConceptGroups(gomock.Any(), gomock.Any()).Return(nil, nil)
			ota.EXPECT().ListObjectTypes(gomock.Any(), nil, gomock.Any()).Return(nil, nil)
			rta.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return(nil, nil)
			ata.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return(nil, nil)
			smock.ExpectBegin()
			kna.EXPECT().UpdateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, document map[string]any) error {
					So(document["name"], ShouldEqual, "new-name")
					return errors.New("index write failed")
				})
			smock.ExpectRollback()
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, _, _ string, document map[string]any) error {
					So(document["name"], ShouldEqual, "old-name")
					return nil
				})

			knID, err := serviceWithSnapshot.CreateKN(ctx, kn, interfaces.ImportMode_Overwrite, false)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
		})

		Convey("Failed when Begin transaction fails\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			mode := interfaces.ImportMode_Normal

			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return("", false, nil)
			// Simulate Begin failure.
			db2, _, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			_ = db2.Close() // Close the database connection to simulate Begin failure.
			service2 := &knowledgeNetworkService{
				appSetting: appSetting,
				kna:        kna,
				ps:         ps,
				vbs:        vbs,
				db:         db2,
			}

			knID, err := service2.CreateKN(ctx, kn, mode, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
		})

		Convey("Failed when CreateKN fails\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			mode := interfaces.ImportMode_Normal

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()

			knID, err := service.CreateKN(ctx, kn, mode, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
		})

		Convey("Failed when CreateConceptGroup fails\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
				ConceptGroups: []*interfaces.ConceptGroup{
					{
						CGID:   "cg1",
						CGName: "cg1",
					},
				},
			}
			mode := interfaces.ImportMode_Normal
			cgs := bmock.NewMockConceptGroupService(mockCtrl)

			service3 := &knowledgeNetworkService{
				appSetting: appSetting,
				kna:        kna,
				ps:         ps,
				vbs:        vbs,
				db:         db,
				cgs:        cgs,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cgs.EXPECT().CreateConceptGroups(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(childCtx context.Context, _ *sql.Tx, _ []*interfaces.ConceptGroup,
					_ string, _ bool) ([]string, error) {
					So(permission.KNImportPermissionPrechecked(childCtx), ShouldBeTrue)
					return nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError)
				})
			smock.ExpectRollback()

			knID, err := service3.CreateKN(ctx, kn, mode, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
		})

		Convey("Failed when CreateObjectTypes fails\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
				ObjectTypes: []*interfaces.ObjectType{
					{
						ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
							OTID:   "ot1",
							OTName: "ot1",
						},
					},
				},
			}
			mode := interfaces.ImportMode_Normal
			ots := bmock.NewMockObjectTypeService(mockCtrl)

			service4 := &knowledgeNetworkService{
				appSetting: appSetting,
				kna:        kna,
				ps:         ps,
				vbs:        vbs,
				db:         db,
				ots:        ots,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			childErr := rootlogics.MapDependencyError(ctx,
				interfaces.NewDependencyError("vega", "get_resource_schema", interfaces.DependencyTimeout, 0),
				false,
				httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter),
				berrors.BknBackend_ObjectType_InternalError)
			ots.EXPECT().CreateObjectTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, childErr)
			smock.ExpectRollback()

			knID, err := service4.CreateKN(ctx, kn, mode, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
			So(err, ShouldEqual, childErr)
			httpErr := err.(*httperrors.HTTPError)
			details := httpErr.ErrorDetails.(rootlogics.DependencyPublicErrorDetails)
			So(details.Kind, ShouldEqual, interfaces.DependencyTimeout)
		})

		Convey("Failed when CreateRelationTypes fails\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
				RelationTypes: []*interfaces.RelationType{
					{
						RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
							RTID:   "rt1",
							RTName: "rt1",
						},
					},
				},
			}
			mode := interfaces.ImportMode_Normal
			rts := bmock.NewMockRelationTypeService(mockCtrl)

			service5 := &knowledgeNetworkService{
				appSetting: appSetting,
				kna:        kna,
				ps:         ps,
				vbs:        vbs,
				db:         db,
				rts:        rts,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().CreateRelationTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()

			knID, err := service5.CreateKN(ctx, kn, mode, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
		})

		Convey("Failed when CreateActionTypes fails\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
				ActionTypes: []*interfaces.ActionType{
					{
						ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
							ATID:   "at1",
							ATName: "at1",
						},
					},
				},
			}
			mode := interfaces.ImportMode_Normal
			ats := bmock.NewMockActionTypeService(mockCtrl)

			service6 := &knowledgeNetworkService{
				appSetting: appSetting,
				kna:        kna,
				ps:         ps,
				vbs:        vbs,
				db:         db,
				ats:        ats,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().CreateActionTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()

			knID, err := service6.CreateKN(ctx, kn, mode, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
		})

		Convey("A later import stage failure compensates an earlier child dataset write\n", func() {
			requestCtx, cancelRequest := context.WithCancel(ctx)
			defer cancelRequest()
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
				ActionTypes: []*interfaces.ActionType{{
					ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{ATID: "at1", ATName: "at1"},
				}},
				RiskTypes: []*interfaces.RiskType{{RTID: "risk1", RTName: "risk1"}},
			}
			ats := bmock.NewMockActionTypeService(mockCtrl)
			riskTypes := bmock.NewMockRiskTypeService(mockCtrl)
			serviceWithChildren := &knowledgeNetworkService{
				appSetting: appSetting,
				kna:        kna,
				ps:         ps,
				vbs:        vbs,
				db:         db,
				ats:        ats,
				riskTypeS:  riskTypes,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return("", false, nil)
			kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ats.EXPECT().CreateActionTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(callCtx context.Context, _ *sql.Tx, _ []*interfaces.ActionType,
					_ string, _ bool) ([]string, error) {
					vega_backend.TrackDatasetWriteAttempt(callCtx, interfaces.BKN_DATASET_ID,
						interfaces.GenerateConceptDocuemtnID("kn1", interfaces.MODULE_TYPE_ACTION_TYPE, "at1", interfaces.MAIN_BRANCH))
					return []string{"at1"}, nil
				})
			riskTypes.EXPECT().CreateRiskTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, _ *sql.Tx, _ []*interfaces.RiskType,
					_ string) ([]string, error) {
					cancelRequest()
					return nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_RiskType_InternalError)
				})
			smock.ExpectRollback()
			vbs.EXPECT().DeleteDatasetDocumentByID(gomock.Any(), interfaces.BKN_DATASET_ID,
				interfaces.GenerateConceptDocuemtnID("kn1", interfaces.MODULE_TYPE_ACTION_TYPE, "at1", interfaces.MAIN_BRANCH)).
				DoAndReturn(func(cleanupCtx context.Context, _, _ string) error {
					So(cleanupCtx.Err(), ShouldBeNil)
					return nil
				})

			knID, err := serviceWithChildren.CreateKN(requestCtx, kn, interfaces.ImportMode_Normal, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
		})

		Convey("Failed when InsertDatasetData fails\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			mode := interfaces.ImportMode_Normal

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()
			vbs.EXPECT().DeleteDatasetDocumentByID(gomock.Any(), interfaces.BKN_DATASET_ID,
				interfaces.GenerateConceptDocuemtnID("kn1", interfaces.MODULE_TYPE_KN, "kn1", interfaces.MAIN_BRANCH)).Return(nil)

			knID, err := service.CreateKN(ctx, kn, mode, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
		})

		Convey("Failed when CreateResources fails\n", func() {
			kn := &interfaces.KN{
				KNID:   "kn1",
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			mode := interfaces.ImportMode_Normal

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), interfaces.BKN_DATASET_ID, gomock.Any(), gomock.Any()).Return(nil)
			ps.EXPECT().CreateResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_KnowledgeNetwork_InternalError))
			smock.ExpectRollback()
			ps.EXPECT().DeleteResources(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{"kn1"}).Return(nil)
			vbs.EXPECT().DeleteDatasetDocumentByID(gomock.Any(), interfaces.BKN_DATASET_ID,
				interfaces.GenerateConceptDocuemtnID("kn1", interfaces.MODULE_TYPE_KN, "kn1", interfaces.MAIN_BRANCH)).Return(nil)

			knID, err := service.CreateKN(ctx, kn, mode, true)
			So(err, ShouldNotBeNil)
			So(knID, ShouldEqual, "")
		})

	})
}

func TestValidateKNIgnoresExistingConflictingChildren(t *testing.T) {
	ctrl := gomock.NewController(t)
	kna := bmock.NewMockKNAccess(ctrl)
	service := &knowledgeNetworkService{kna: kna}
	kn := &interfaces.KN{
		KNID: "kn-1", KNName: "network", Branch: interfaces.MAIN_BRANCH,
		ConceptGroups: []*interfaces.ConceptGroup{{
			CGID: "cg-1", ObjectTypes: []*interfaces.ObjectType{{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot-1", OTName: "nested"},
			}},
		}},
		ObjectTypes: []*interfaces.ObjectType{{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot-1", OTName: "top-level"},
		}},
	}
	kna.EXPECT().CheckKNExistByID(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH).Return("network", true, nil)
	kna.EXPECT().CheckKNExistByName(gomock.Any(), "network", interfaces.MAIN_BRANCH).Return("kn-1", true, nil)
	if err := service.ValidateKN(context.Background(), kn, true, interfaces.ImportMode_Ignore); err != nil {
		t.Fatalf("ValidateKN() error = %v", err)
	}
}

func Test_knowledgeNetworkService_ValidateKN_preflightBatch(t *testing.T) {
	Convey("ValidateKN passes BatchIDIndex from payload to ValidateConceptGroups\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		kna := bmock.NewMockKNAccess(mockCtrl)
		cgs := bmock.NewMockConceptGroupService(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)

		kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
		kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			kna:        kna,
			cgs:        cgs,
			ots:        ots,
		}

		kn := &interfaces.KN{
			KNID:   "kn1",
			Branch: interfaces.MAIN_BRANCH,
			ConceptGroups: []*interfaces.ConceptGroup{
				{
					CGID: "cg1",
					ObjectTypes: []*interfaces.ObjectType{
						{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot_inner"}},
					},
				},
			},
		}

		cgs.EXPECT().ValidateConceptGroups(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, gomock.Any(), true, gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, knID, br string, groups []*interfaces.ConceptGroup, sm bool, b *interfaces.BatchIDIndex, mode string) error {
				if b == nil || b.ObjectTypes["ot_inner"] == nil {
					return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_KnowledgeNetwork_InternalError)
				}
				if len(groups) != 1 || len(groups[0].ObjectTypes) != 0 {
					return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_KnowledgeNetwork_InternalError)
				}
				return nil
			})
		ots.EXPECT().ValidateObjectTypes(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, gomock.Any(), true, gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, _, _ string, objects []*interfaces.ObjectType, _ bool,
				_ *interfaces.BatchIDIndex, _ string) error {
				if len(objects) != 1 || objects[0].OTID != "ot_inner" {
					return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_KnowledgeNetwork_InternalError)
				}
				return nil
			})

		err := service.ValidateKN(ctx, kn, true, interfaces.ImportMode_Normal)
		So(err, ShouldBeNil)
	})
}

func Test_knowledgeNetworkService_ValidateKN_strictMode_propagation(t *testing.T) {
	Convey("ValidateKN passes strictMode=false to all nested Validate calls\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		kna := bmock.NewMockKNAccess(mockCtrl)
		cgs := bmock.NewMockConceptGroupService(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		rts := bmock.NewMockRelationTypeService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)

		kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
		kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			kna:        kna,
			cgs:        cgs,
			ots:        ots,
			rts:        rts,
			ats:        ats,
		}

		kn := &interfaces.KN{
			KNID:   "kn1",
			Branch: interfaces.MAIN_BRANCH,
			ConceptGroups: []*interfaces.ConceptGroup{
				{CGID: "cg1"},
			},
			ObjectTypes: []*interfaces.ObjectType{
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "ot1"}},
			},
			RelationTypes: []*interfaces.RelationType{
				{RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{RTID: "rt1", RTName: "rt1"}},
			},
			ActionTypes: []*interfaces.ActionType{
				{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{ATID: "at1", ATName: "at1"}},
			},
		}

		cgs.EXPECT().ValidateConceptGroups(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, kn.ConceptGroups, false, gomock.Any(), gomock.Any()).Return(nil)
		ots.EXPECT().ValidateObjectTypes(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, kn.ObjectTypes, false, gomock.Any(), gomock.Any()).Return(nil)
		rts.EXPECT().ValidateRelationTypes(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, kn.RelationTypes, false, gomock.Any(), gomock.Any()).Return(nil)
		ats.EXPECT().ValidateActionTypes(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, kn.ActionTypes, false, gomock.Any(), gomock.Any()).Return(nil)

		err := service.ValidateKN(ctx, kn, false, interfaces.ImportMode_Normal)
		So(err, ShouldBeNil)
	})
}

// ValidateKN checks the value types of the payload and hands them to the object type checks, which
// cannot read them from storage yet.
func Test_knowledgeNetworkService_ValidateKN_valueTypes(t *testing.T) {
	Convey("ValidateKN validates value types and makes them resolvable\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		kna := bmock.NewMockKNAccess(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		vts := bmock.NewMockValueTypeService(mockCtrl)
		kna.EXPECT().CheckKNExistByID(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil).AnyTimes()
		kna.EXPECT().CheckKNExistByName(gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil).AnyTimes()
		service := &knowledgeNetworkService{appSetting: &common.AppSetting{}, kna: kna, ots: ots, vts: vts}

		valueType := &interfaces.ValueType{VTID: "amount_cny", VTName: "人民币金额", BaseType: "decimal"}
		kn := &interfaces.KN{
			KNID: "kn1", Branch: interfaces.MAIN_BRANCH,
			ValueTypes:  []*interfaces.ValueType{valueType},
			ObjectTypes: []*interfaces.ObjectType{{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "order"}}},
		}

		Convey("valid value types reach the object type checks\n", func() {
			vts.EXPECT().ValidateValueTypes(gomock.Any(), kn.ValueTypes).Return(nil)
			ots.EXPECT().ValidateObjectTypes(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, gomock.Any(), true, gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, _, _ string, _ []*interfaces.ObjectType, _ bool, _ *interfaces.BatchIDIndex, _ string) error {
					So(interfaces.PendingValueTypes(ctx), ShouldResemble, []*interfaces.ValueType{valueType})
					return nil
				})
			So(service.ValidateKN(ctx, kn, true, interfaces.ImportMode_Normal), ShouldBeNil)
			So(valueType.KNID, ShouldEqual, "kn1")
		})

		Convey("an invalid value type stops the validation\n", func() {
			vts.EXPECT().ValidateValueTypes(gomock.Any(), kn.ValueTypes).
				Return(httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ValueType_InvalidParameter))
			So(service.ValidateKN(ctx, kn, true, interfaces.ImportMode_Normal), ShouldNotBeNil)
		})
	})
}

// An overwrite import whose network update is refused for the request answers with the refusal,
// such as 400 for a value type that does not validate; a failure of the update itself stays 500.
func Test_updateKNFailure(t *testing.T) {
	Convey("updateKNFailure keeps a refusal and wraps a failure\n", t, func() {
		ctx := context.Background()
		refused := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ValueType_InvalidParameter)
		So(updateKNFailure(ctx, refused), ShouldEqual, refused)

		forbidden := httperrors.NewHTTPError(ctx, http.StatusForbidden, berrors.BknBackend_KnowledgeNetwork_InternalError)
		So(updateKNFailure(ctx, forbidden), ShouldEqual, forbidden)

		for _, failure := range []error{
			errors.New("connection reset"),
			httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_KnowledgeNetwork_InternalError),
		} {
			httpErr := updateKNFailure(ctx, failure).(*httperrors.HTTPError)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusInternalServerError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_KnowledgeNetwork_InternalError_UpdateKNFailed)
		}
	})
}

// filterAllChildren answers the caller's child grant scope as one bkn-safe cannot list, so a test
// keeps checking every child candidate through the per-resource filter.
func filterAllChildren(ps *bmock.MockPermissionService) {
	ps.EXPECT().ListAccessibleResourcesWithAnyOperation(gomock.Any(), gomock.Any()).
		Return(interfaces.PermissionResourceScope{RequiresCandidateFilter: true}, nil).AnyTimes()
}

func Test_knowledgeNetworkService_ListKNsNarrowsChildrenByGrants(t *testing.T) {
	Convey("Listing networks asks about only the children the caller was granted", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		kna := bmock.NewMockKNAccess(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		service := &knowledgeNetworkService{kna: kna, ps: ps}
		parameter := interfaces.KNsQueryParams{
			PaginationQueryParameters: interfaces.PaginationQueryParameters{Limit: 10},
			Branch:                    interfaces.MAIN_BRANCH,
		}
		candidateQuery := parameter
		candidateQuery.OnlyIDs = true
		candidateQuery.Limit = -1
		childCandidates := []interfaces.KNChildResourceCandidate{
			{KNID: "kn1", ResourceID: "ot1", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE},
			{KNID: "kn1", ResourceID: "ot2", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE},
			{KNID: "kn2", ResourceID: "ot3", Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE},
		}
		granted := interfaces.KNChildResourceID("kn1", "ot2")
		listAndHideNetworks := func() {
			kna.EXPECT().ListKNs(gomock.Any(), candidateQuery).Return([]*interfaces.KN{{KNID: "kn1"}, {KNID: "kn2"}}, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_KN, []string{"kn1", "kn2"},
				[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).Return(map[string]interfaces.PermissionResourceOps{}, nil)
			kna.EXPECT().ListKNChildResourceCandidates(gomock.Any(), []string{"kn1", "kn2"}, interfaces.MAIN_BRANCH).
				Return(childCandidates, nil)
		}

		Convey("a grant on one child filters that child alone and opens its network\n", func() {
			listAndHideNetworks()
			ps.EXPECT().ListAccessibleResourcesWithAnyOperation(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE).
				Return(interfaces.PermissionResourceScope{ResourceIDs: []string{granted, "other/ot9"}}, nil)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
				[]string{granted}, []string(nil)).
				Return(map[string]interfaces.PermissionResourceOps{
					granted: {ResourceID: granted, Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
				}, nil)
			detailQuery := parameter
			detailQuery.CandidateIDs = []string{"kn1"}
			detailQuery.Offset = 0
			detailQuery.Limit = 1
			kna.EXPECT().ListKNs(gomock.Any(), detailQuery).Return([]*interfaces.KN{{KNID: "kn1", KNName: "Network 1",
				Branch: interfaces.MAIN_BRANCH}}, nil)

			kns, total, err := service.ListKNs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 1)
			So(kns, ShouldHaveLength, 1)
			So(kns[0].NavigationOnly, ShouldBeTrue)
		})

		Convey("no grant on any child asks bkn-safe nothing per child and lists nothing\n", func() {
			listAndHideNetworks()
			ps.EXPECT().ListAccessibleResourcesWithAnyOperation(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE).
				Return(interfaces.PermissionResourceScope{}, nil)

			kns, total, err := service.ListKNs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 0)
			So(kns, ShouldBeEmpty)
		})

		Convey("a type-wide grant still checks every child\n", func() {
			listAndHideNetworks()
			ps.EXPECT().ListAccessibleResourcesWithAnyOperation(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE).
				Return(interfaces.PermissionResourceScope{Unrestricted: true}, nil)
			all := []string{interfaces.KNChildResourceID("kn1", "ot1"), granted, interfaces.KNChildResourceID("kn2", "ot3")}
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
				all, []string(nil)).Return(map[string]interfaces.PermissionResourceOps{}, nil)

			_, total, err := service.ListKNs(ctx, parameter)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 0)
		})

		Convey("a scope bkn-safe cannot answer fails the list rather than widening it\n", func() {
			listAndHideNetworks()
			ps.EXPECT().ListAccessibleResourcesWithAnyOperation(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE).
				Return(interfaces.PermissionResourceScope{}, errors.New("safe down"))

			_, _, err := service.ListKNs(ctx, parameter)
			So(err, ShouldNotBeNil)
		})
	})
}
