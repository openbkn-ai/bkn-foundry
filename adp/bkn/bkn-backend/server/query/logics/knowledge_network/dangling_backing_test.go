// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knowledge_network

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// failingBackingVega answers every read of the backing resource with a Vega client error.
type failingBackingVega struct {
	backingTableVega
	status int
}

func (v *failingBackingVega) QueryResourceData(context.Context, string,
	*interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
	return nil, interfaces.NewVegaDownstreamError(v.status, "")
}

// danglingFixture is the campaign -> customer relation whose backing resource Vega answers with status.
func danglingFixture(status int) *indirectFixture {
	fixture := newIndirectFixture(campaignCustomerPairs())
	fixture.service.vba = &failingBackingVega{status: status}
	fixture.edge.Direction = interfaces.DIRECTION_FORWARD
	return fixture
}

func danglingTypePath(fixture *indirectFixture) interfaces.RelationTypePath {
	return interfaces.RelationTypePath{
		ID: 1,
		ObjectTypes: []interfaces.ObjectTypeWithKeyField{{OTID: "campaign", DataSource: resourceBacking("campaigns")},
			{OTID: "customer", DataSource: resourceBacking("customers"), PageQuery: interfaces.PageQuery{Limit: 10}}},
		TypeEdges: []interfaces.TypeEdge{*fixture.edge},
	}
}

func danglingStartObjects() interfaces.Objects {
	return interfaces.Objects{
		Datas: []map[string]any{{
			"campaign_id":                                104,
			interfaces.SYSTEM_PROPERTY_INSTANCE_ID:       "campaign-104",
			interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY: map[string]any{"campaign_id": 104},
		}},
		ObjectType: &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID: "campaign", PrimaryKeys: []string{"campaign_id"}}},
	}
}

func asHTTPError(t *testing.T, err error) *httperrors.HTTPError {
	t.Helper()
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want an HTTP error", err)
	}
	return httpErr
}

// A Vega 404 on the backing resource has its own code and names the relation type and the
// resource; a refusal or any other 4xx keeps its pass-through code (#3436).
func TestIndirectRelationNamesAMissingBackingResource(t *testing.T) {
	cases := []struct {
		status   int
		wantCode string
	}{
		{http.StatusNotFound, oerrors.OntologyQuery_KnowledgeNetwork_RelationDataSourceNotFound},
		{http.StatusForbidden, httperrors.PublicError_Forbidden},
		{http.StatusUnauthorized, httperrors.PublicError_Unauthorized},
		{http.StatusBadRequest, oerrors.OntologyQuery_KnowledgeNetwork_InvalidParameter},
	}
	for _, c := range cases {
		fixture := danglingFixture(c.status)
		_, err := fixture.service.getNextObjectsBatchByRelation(context.Background(), pathQuery(),
			campaignObjects(104), fixture.edge, exactCustomer(1))
		httpErr := asHTTPError(t, err)
		if httpErr.HTTPCode != c.status || httpErr.ErrorCode != c.wantCode {
			t.Fatalf("vega %d: error = %d %s, want %s", c.status, httpErr.HTTPCode, httpErr.ErrorCode, c.wantCode)
		}
		if c.status != http.StatusNotFound {
			continue
		}
		details, _ := httpErr.ErrorDetails.(string)
		if !strings.Contains(details, "campaign_customers") || !strings.Contains(details, "campaign_reaches_customer") ||
			httpErr.Metadata["resource_id"] != "campaign_customers" || httpErr.Metadata["relation_type_id"] != "campaign_reaches_customer" {
			t.Fatalf("details %q, metadata %v: want the relation type and resource ids", details, httpErr.Metadata)
		}
	}
}

// An exploration discovers its relation types, so one whose backing resource is gone is walked
// past and listed; the same step with a relation type the caller named fails with the 404.
func TestExpandSkipsAMissingBackingResourceOnlyWhenExploring(t *testing.T) {
	fixture := danglingFixture(http.StatusNotFound)
	typePath := danglingTypePath(fixture)

	exploring := pathQuery()
	exploring.SkippedRelations = &interfaces.SkippedRelations{}
	paths, err := fixture.service.expandObjectPathsBatch(context.Background(), exploring, typePath, danglingStartObjects(),
		map[string]interfaces.ObjectInfoInSubgraph{})
	if err != nil || len(paths) != 0 {
		t.Fatalf("exploration = %v paths, err %v; want it to walk past the edge", paths, err)
	}
	skipped := exploring.SkippedRelations.List()
	if len(skipped) != 1 || skipped[0].RelationTypeID != "campaign_reaches_customer" ||
		skipped[0].Reason.Kind != "resource_not_found" || skipped[0].Reason.ResourceID != "campaign_customers" {
		t.Fatalf("skipped = %+v", skipped)
	}

	named := pathQuery()
	_, err = fixture.service.expandObjectPathsBatch(context.Background(), named, typePath, danglingStartObjects(),
		map[string]interfaces.ObjectInfoInSubgraph{})
	if httpErr := asHTTPError(t, err); httpErr.ErrorCode != oerrors.OntologyQuery_KnowledgeNetwork_RelationDataSourceNotFound ||
		httpErr.Metadata["relation_type_id"] != "campaign_reaches_customer" {
		t.Fatalf("named relation type error = %v", err)
	}
}

// A relation that no resource is bound to yet relates no objects, as a direct one without a
// mapping does: an exploration finds nothing behind it, keeps what it found before it and reads
// nothing. The caller who names the relation is told what is missing.
func TestExpandFindsNothingBehindARelationWithoutABackingResource(t *testing.T) {
	for name, backing := range map[string]*interfaces.ResourceInfo{"no resource": nil, "empty resource id": resourceBacking("")} {
		t.Run(name, func(t *testing.T) {
			fixture := newIndirectFixture(campaignCustomerPairs())
			fixture.edge.Direction = interfaces.DIRECTION_FORWARD
			typePath := danglingTypePath(fixture)
			typePath.ObjectTypes[1] = exactCustomer(10001)
			unbound := *fixture.edge
			unbound.RelationTypeId, unbound.RelationType.RTID = "planned", "planned"
			unbound.Direction = interfaces.DIRECTION_BACKWARD
			unbound.RelationType.MappingRules = &interfaces.InDirectMapping{BackingDataSource: backing}
			typePath.ObjectTypes = append(typePath.ObjectTypes, typePath.ObjectTypes[0])
			typePath.TypeEdges = append(typePath.TypeEdges, unbound)

			exploring := pathQuery()
			exploring.Visited = map[string]bool{}
			exploring.IncludeIncompletePath = true
			exploring.SkippedRelations = &interfaces.SkippedRelations{}
			paths, err := fixture.service.expandObjectPathsBatch(context.Background(), exploring, typePath,
				danglingStartObjects(), map[string]interfaces.ObjectInfoInSubgraph{})
			if err != nil || len(paths) != 1 || len(paths[0].Relations) != 1 {
				t.Fatalf("paths = %v, err = %v; want the one campaign 104 -> customer 10001 path", paths, err)
			}
			if skipped := exploring.SkippedRelations.List(); skipped != nil {
				t.Fatalf("skipped = %+v, want none: no resource is missing", skipped)
			}

			named := pathQuery()
			named.Visited = map[string]bool{}
			_, err = fixture.service.expandObjectPathsBatch(context.Background(), named, typePath,
				danglingStartObjects(), map[string]interfaces.ObjectInfoInSubgraph{})
			if httpErr := asHTTPError(t, err); httpErr.HTTPCode != http.StatusBadRequest {
				t.Fatalf("named relation type error = %v", err)
			}
		})
	}
}

// ideaWithoutData reports a read of the object type idea, which no data is bound to.
type ideaWithoutData struct {
	interfaces.ObjectTypeService
	t *testing.T
}

func (o ideaWithoutData) GetObjectsByObjectTypeID(ctx context.Context,
	query *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
	if query.ObjectTypeID == "idea" {
		o.t.Error("idea was read, which has no data")
		return interfaces.Objects{}, nil
	}
	return o.ObjectTypeService.GetObjectsByObjectTypeID(ctx, query)
}

// An object type that no data is bound to yet has no objects: an exploration finds nothing there
// without reading it, and keeps what it found on the way.
func TestExpandFindsNothingInAnObjectTypeWithoutData(t *testing.T) {
	fixture := newIndirectFixture(campaignCustomerPairs())
	fixture.service.ots = ideaWithoutData{fixture.service.ots, t}
	fixture.edge.Direction = interfaces.DIRECTION_FORWARD
	typePath := danglingTypePath(fixture)
	typePath.ObjectTypes[1] = exactCustomer(10001)
	key := interfaces.SimpleProperty{Name: "customer_id"}
	typePath.ObjectTypes = append(typePath.ObjectTypes, interfaces.ObjectTypeWithKeyField{OTID: "idea"})
	typePath.TypeEdges = append(typePath.TypeEdges, interfaces.TypeEdge{RelationTypeId: "has", Direction: interfaces.DIRECTION_FORWARD,
		RelationType: interfaces.RelationType{RTID: "has", Type: interfaces.RELATION_TYPE_DIRECT,
			SourceObjectTypeID: "customer", TargetObjectTypeID: "idea",
			MappingRules: []interfaces.Mapping{{SourceProp: key, TargetProp: key}}}})

	exploring := pathQuery()
	exploring.Visited = map[string]bool{}
	exploring.IncludeIncompletePath = true
	exploring.SkippedRelations = &interfaces.SkippedRelations{}
	paths, err := fixture.service.expandObjectPathsBatch(context.Background(), exploring, typePath,
		danglingStartObjects(), map[string]interfaces.ObjectInfoInSubgraph{})
	if err != nil || len(paths) != 1 || len(paths[0].Relations) != 1 {
		t.Fatalf("paths = %v, err = %v; want the one campaign 104 -> customer 10001 path", paths, err)
	}
	if skipped := exploring.SkippedRelations.List(); skipped != nil {
		t.Fatalf("skipped = %+v, want none: no resource is missing", skipped)
	}
}

// Only "resource not found" is walked past: a refusal still fails the exploration.
func TestExpandStillFailsOnARefusedBackingResourceWhenExploring(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusUnauthorized, http.StatusBadRequest} {
		fixture := danglingFixture(status)
		exploring := pathQuery()
		exploring.SkippedRelations = &interfaces.SkippedRelations{}
		_, err := fixture.service.expandObjectPathsBatch(context.Background(), exploring, danglingTypePath(fixture),
			danglingStartObjects(), map[string]interfaces.ObjectInfoInSubgraph{})
		if httpErr := asHTTPError(t, err); httpErr.HTTPCode != status {
			t.Fatalf("vega %d: error = %v", status, err)
		}
		if skipped := exploring.SkippedRelations.List(); len(skipped) != 0 {
			t.Fatalf("vega %d: skipped %+v", status, skipped)
		}
	}
}

// With every backing resource present nothing is skipped and the edge is walked as before.
func TestExpandWalksAHealthyBackingResourceWhenExploring(t *testing.T) {
	fixture := newIndirectFixture(campaignCustomerPairs())
	fixture.edge.Direction = interfaces.DIRECTION_FORWARD
	exploring := pathQuery()
	exploring.Visited = map[string]bool{}
	exploring.SkippedRelations = &interfaces.SkippedRelations{}
	typePath := danglingTypePath(fixture)
	typePath.ObjectTypes[1] = exactCustomer(10001)
	paths, err := fixture.service.expandObjectPathsBatch(context.Background(), exploring, typePath, danglingStartObjects(),
		map[string]interfaces.ObjectInfoInSubgraph{})
	if err != nil || len(paths) != 1 {
		t.Fatalf("paths = %v, err = %v; want the one campaign 104 -> customer 10001 path", paths, err)
	}
	if skipped := exploring.SkippedRelations.List(); skipped != nil {
		t.Fatalf("skipped = %+v, want none", skipped)
	}
}

// The skipped list is deduplicated and ordered, so the response is stable.
func TestSkippedRelationsAreDeduplicatedAndOrdered(t *testing.T) {
	skipped := &interfaces.SkippedRelations{}
	skipped.Add("rt-b", "res-2")
	skipped.Add("rt-a", "res-1")
	skipped.Add("rt-b", "res-2")
	list := skipped.List()
	if len(list) != 2 || list[0].RelationTypeID != "rt-a" || list[1].RelationTypeID != "rt-b" {
		t.Fatalf("list = %+v", list)
	}
}

var _ = cond.OperationAnd
