// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// #3365: a dataset field can be readable while its data API refuses a
// condition on it (JSON, by default). The order's amount is stored that way.
func unfilterableAmount(fieldType string, features ...interfaces.PropertyFeature) map[string]*interfaces.VegaResource {
	filterable, unfilterable := true, false
	return map[string]*interfaces.VegaResource{
		"res_order": {ID: "res_order", Category: "dataset", SchemaDefinition: []*interfaces.Property{
			{Name: "f_id", Type: "string", Filterable: &filterable},
			{Name: "f_cust_code", Type: "string", Filterable: &filterable},
			{Name: "f_total", Type: fieldType, Filterable: &unfilterable, Features: features},
		}},
		"res_customer": {ID: "res_customer", Category: "dataset", SchemaDefinition: []*interfaces.Property{
			{Name: "f_code", Type: "string", Filterable: &filterable},
			{Name: "f_name", Type: "string", Filterable: &filterable},
		}},
	}
}

func unfilterableService(resources map[string]*interfaces.VegaResource) (*cypherQueryService, *datasetVega) {
	vega := &datasetVega{accountDataAPI: accountDataAPI{api: newFakeDataAPI(relationServiceData()), resources: resources}}
	return datasetService(vega), vega
}

// A condition on such a field is refused before anything is read, naming the
// property and its object type rather than failing as a dependency.
func TestQueryOutsideSQLRefusesAConditionOnAnUnfilterableProperty(t *testing.T) {
	for name, query := range map[string]string{
		"where":            "MATCH (o:Order) WHERE o.amount = 5 RETURN o.id AS id",
		"inline":           "MATCH (o:Order {amount: 5}) RETURN o.id AS id",
		"under or":         "MATCH (o:Order) WHERE o.amount = 5 OR o.id = 'o-1' RETURN o.id AS id",
		"null check":       "MATCH (o:Order) WHERE o.amount IS NULL RETURN o.id AS id",
		"across a link":    "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WHERE o.amount = 5 RETURN c.name AS name",
		"optional matched": "MATCH (c:Customer) OPTIONAL MATCH (c)<-[:PLACED_BY]-(o:Order) WHERE o.amount = 5 RETURN c.name AS name, o.id AS id",
	} {
		t.Run(name, func(t *testing.T) {
			service, vega := unfilterableService(unfilterableAmount("json"))
			_, err := service.Query(callerContext(), interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: query,
			})
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest ||
				httpErr.ErrorCode != "BknBackend.Cypher.Unsupported" {
				t.Fatalf("err = %v, want a 400 refusal", err)
			}
			details, _ := httpErr.ErrorDetails.(string)
			if !strings.Contains(details, "amount") || !strings.Contains(details, "Order") || strings.Contains(details, "f_total") {
				t.Errorf("details = %q, want the property and object type by name, not the column", details)
			}
			if len(vega.readers) != 0 {
				t.Errorf("read the data API %d times before refusing", len(vega.readers))
			}
		})
	}
}

// The field is still returned, and other fields of the same resource are
// still filtered on.
func TestQueryOutsideSQLStillReturnsAnUnfilterableProperty(t *testing.T) {
	for query, want := range map[string][]map[string]any{
		"MATCH (o:Order) RETURN DISTINCT o.amount AS v ORDER BY v": {{"v": 5}, {"v": 7}},
		"MATCH (o:Order) WHERE o.id = 'o-2' RETURN o.amount AS v":  {{"v": 7}},
	} {
		service, _ := unfilterableService(unfilterableAmount("json"))
		result, err := service.Query(callerContext(), interfaces.CypherQuery{
			KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: query,
		})
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		// Numbers come back as the executor reads them; the values are what count.
		if fmt.Sprint(result.Entries) != fmt.Sprint(want) {
			t.Errorf("%s: entries = %v, want %v", query, result.Entries, want)
		}
	}
}

// A dataset's text field whose own switch is off is still compared through its
// keyword subfield in the local index, which vega-backend checks instead, so it is
// not refused. Without a queryable index the field itself is checked, and refused;
// so is a table's, which Cypher reads from the data source even when it has an index.
func TestQueryOutsideSQLLeavesATextFieldWithAKeywordSubfield(t *testing.T) {
	for name, c := range map[string]struct {
		category, status string
		refused          bool
	}{
		"dataset available": {"dataset", interfaces.ResourceLocalIndexStatusAvailable, false},
		"dataset readonly":  {"dataset", interfaces.ResourceLocalIndexStatusReadOnly, false},
		"dataset no index":  {"dataset", "", true},
		"table available":   {"table", interfaces.ResourceLocalIndexStatusAvailable, true},
	} {
		t.Run(name, func(t *testing.T) {
			resources := unfilterableAmount("text",
				interfaces.PropertyFeature{FeatureName: "keyword", FeatureType: interfaces.FieldFeatureType_Keyword})
			resources["res_order"].Category = c.category
			resources["res_order"].LocalIndexStatus = c.status
			service, vega := unfilterableService(resources)
			_, err := service.Query(callerContext(), interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (o:Order) WHERE o.amount = 5 RETURN o.id AS id",
			})
			if c.refused {
				var httpErr *httperrors.HTTPError
				if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest ||
					httpErr.ErrorCode != "BknBackend.Cypher.Unsupported" || len(vega.readers) != 0 {
					t.Fatalf("err = %v after %d reads, want a 400 refusal before any read", err, len(vega.readers))
				}
				return
			}
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			if len(vega.readers) == 0 {
				t.Error("the condition never reached the data API")
			}
		})
	}
}

// rejectingVega refuses every resource data read as a bad request, as
// vega-backend refuses a condition it cannot evaluate.
type rejectingVega struct {
	datasetVega
	lookupFails bool
	readErr     error
}

func (v *rejectingVega) QueryResourceData(context.Context, string,
	*interfaces.ResourceDataQueryParams, bool) (*interfaces.DatasetQueryResponse, error) {
	return nil, v.readErr
}

func (v *rejectingVega) GetResourcesByIDs(ctx context.Context, ids []string, isProxyReq bool) ([]*interfaces.VegaResource, error) {
	if v.lookupFails {
		return nil, errors.New("vega-backend unavailable")
	}
	return v.datasetVega.GetResourcesByIDs(ctx, ids, isProxyReq)
}

// continuationRejectingVega serves every first page with a cursor to more
// rows and refuses every continuation as a bad request.
type continuationRejectingVega struct {
	datasetVega
	readErr error
}

func (v *continuationRejectingVega) QueryResourceData(_ context.Context, _ string,
	params *interfaces.ResourceDataQueryParams, _ bool) (*interfaces.DatasetQueryResponse, error) {
	if params.Paging.Cursor != "" {
		return nil, v.readErr
	}
	cursor := "next"
	return &interfaces.DatasetQueryResponse{
		Entries: []map[string]any{{"f_id": "o-1"}},
		Paging:  &interfaces.ResourceDataPagingResult{NextCursor: &cursor},
	}, nil
}

func readRejectedDetails(t *testing.T, objectType string) string {
	t.Helper()
	text, err := i18n.Render(i18n.GetLanguageByCtx(callerContext()),
		"BknBackend.Cypher.QueryFailed.Detail.ReadRejected", map[string]any{"objectType": objectType})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	return text
}

// A read that carried no condition and is still refused as a bad request is
// not the statement's doing: the caller is not sent to WHERE, and the object
// type whose resource refused it is named (the HTTP API resource case: no
// property filterable, the read refused for how it pages).
func TestQueryOutsideSQLReportsARejectedUnconditionedReadAsAFailedRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		readErr error
	}{
		{"generic bad request", interfaces.NewDependencyError("vega", "resource_data", interfaces.DependencyDownstreamError, http.StatusBadRequest)},
		{"known parameter error", &interfaces.VegaResourceQueryParameterError{PublicDetails: "field-specific detail"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vega := &rejectingVega{readErr: tc.readErr}
			vega.resources = map[string]*interfaces.VegaResource{"res_order": {ID: "res_order", Category: "dataset"}}
			service := datasetService(&vega.datasetVega)
			service.vba = vega
			_, err := service.Query(callerContext(), interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (o:Order) RETURN o.id AS id LIMIT 25",
			})
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusInternalServerError ||
				httpErr.ErrorCode != "BknBackend.Cypher.QueryFailed" {
				t.Fatalf("err = %v, want a 500 failed query", err)
			}
			if details, _ := httpErr.ErrorDetails.(string); details != readRejectedDetails(t, "Order") {
				t.Errorf("details = %q, want the refused read of Order", details)
			}
		})
	}
}

// A single-table window sorts its one page by the query's ORDER BY, so a
// refusal of that page may be the statement's to change: it stays a parameter
// error, as a refused condition is, and the caller is sent to ORDER BY as well
// as to any condition the page carried.
func TestQueryOutsideSQLReportsARejectedSortedWindowAsAParameterError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		query       string
		conditioned bool
	}{
		{"sort alone", "MATCH (o:Order) RETURN o.id AS id ORDER BY o.amount LIMIT 10", false},
		{"sort and condition", "MATCH (o:Order) WHERE o.amount > 5 RETURN o.id AS id ORDER BY o.amount LIMIT 10", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vega := &rejectingVega{readErr: &interfaces.VegaResourceQueryParameterError{PublicDetails: "field-specific detail"}}
			vega.resources = map[string]*interfaces.VegaResource{"res_order": {ID: "res_order", Category: "dataset"}}
			service := datasetService(&vega.datasetVega)
			service.vba = vega
			_, err := service.Query(callerContext(), interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: tc.query,
			})
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest ||
				httpErr.ErrorCode != "BknBackend.Cypher.InvalidParameter" {
				t.Fatalf("err = %v, want a 400 parameter error", err)
			}
			want, renderErr := i18n.Render(i18n.GetLanguageByCtx(callerContext()),
				"BknBackend.Cypher.InvalidParameter.Detail.SortedReadRejected", map[string]any{"conditioned": tc.conditioned})
			if renderErr != nil || want == "" {
				t.Fatalf("render: %q, %v", want, renderErr)
			}
			if details, _ := httpErr.ErrorDetails.(string); details != want {
				t.Errorf("details = %q, want %q", details, want)
			}
		})
	}
}

// A continuation page carries the cursor alone, so its refusal is not the
// condition's either, even when the query has one.
func TestQueryOutsideSQLReportsARejectedContinuationAsAFailedRead(t *testing.T) {
	vega := &continuationRejectingVega{
		readErr: interfaces.NewDependencyError("vega", "resource_data", interfaces.DependencyDownstreamError, http.StatusBadRequest),
	}
	vega.resources = map[string]*interfaces.VegaResource{
		"res_order":    {ID: "res_order", Category: "dataset"},
		"res_customer": {ID: "res_customer", Category: "dataset"},
	}
	service := datasetService(&vega.datasetVega)
	service.vba = vega
	_, err := service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH,
		Query: "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WHERE o.id = 'o-1' RETURN o.id AS id, c.name AS name",
	})
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusInternalServerError ||
		httpErr.ErrorCode != "BknBackend.Cypher.QueryFailed" {
		t.Fatalf("err = %v, want a 500 failed query", err)
	}
	details, _ := httpErr.ErrorDetails.(string)
	if details != readRejectedDetails(t, "Order") && details != readRejectedDetails(t, "Customer") {
		t.Errorf("details = %q, want the refused read of a node's object type", details)
	}
}

// A read the data source refuses as a bad request is the statement's to
// change: it reads as a parameter error, not as a failed dependency, whether
// or not the schemas could be checked first.
func TestQueryOutsideSQLReportsARejectedConditionAsAParameterError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		lookupFails bool
		readErr     error
	}{
		{"generic bad request", false, interfaces.NewDependencyError("vega", "resource_data", interfaces.DependencyDownstreamError, http.StatusBadRequest)},
		{"known parameter error", false, &interfaces.VegaResourceQueryParameterError{PublicDetails: "field-specific detail"}},
		{"known parameter error without schema", true, &interfaces.VegaResourceQueryParameterError{PublicDetails: "field-specific detail"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vega := &rejectingVega{lookupFails: tc.lookupFails, readErr: tc.readErr}
			vega.resources = map[string]*interfaces.VegaResource{"res_order": {ID: "res_order", Category: "dataset"}}
			service := datasetService(&vega.datasetVega)
			service.vba = vega
			_, err := service.Query(callerContext(), interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (o:Order) WHERE o.amount = 5 RETURN o.id AS id",
			})
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest ||
				httpErr.ErrorCode != "BknBackend.Cypher.InvalidParameter" {
				t.Fatalf("err = %v, want a 400 parameter error", err)
			}
			if details, _ := httpErr.ErrorDetails.(string); !strings.Contains(details, "WHERE") || strings.Contains(details, "field-specific detail") {
				t.Errorf("details = %q, want them to point at the condition", details)
			}
		})
	}
}

func TestQueryOutsideSQLReportsTemporalFailure(t *testing.T) {
	for _, tc := range []struct{ name, where string }{
		{"read with a condition", " WHERE o.amount = 5"},
		{"read without a condition", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vega := &rejectingVega{readErr: &interfaces.VegaResourceQueryParameterError{
				PublicDetails: "source detail",
				Kind:          interfaces.DependencyInvalidTemporalFormat,
			}}
			vega.resources = map[string]*interfaces.VegaResource{"res_order": {ID: "res_order", Category: "dataset"}}
			service := datasetService(&vega.datasetVega)
			service.vba = vega
			_, err := service.Query(callerContext(), interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (o:Order)" + tc.where + " RETURN o.id AS id",
			})
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest ||
				httpErr.ErrorCode != "BknBackend.Cypher.InvalidParameter" || httpErr.Metadata["reason"] != "invalid_temporal_format" {
				t.Fatalf("err = %v, want a 400 invalid_temporal_format error", err)
			}
			if detail := errorDetailsOf(t, err); !strings.Contains(detail, "YYYY-MM-DDTHH:mm:ss[.fraction]") || strings.Contains(detail, "source detail") {
				t.Errorf("details = %q, want the date format without upstream details", detail)
			}
		})
	}
}

// strictVega refuses, as vega-backend does, a read whose condition names a
// field the resource's data API cannot filter on.
type strictVega struct {
	datasetVega
}

func (v *strictVega) QueryResourceData(ctx context.Context, resourceID string,
	params *interfaces.ResourceDataQueryParams, isProxyReq bool) (*interfaces.DatasetQueryResponse, error) {
	if resource := v.resources[resourceID]; resource != nil && params.FilterCondition != nil {
		for _, property := range resource.SchemaDefinition {
			if property.Filterable != nil && !*property.Filterable && conditionNames(params.FilterCondition, property.Name) {
				return nil, &interfaces.VegaResourceQueryParameterError{
					PublicDetails: fmt.Sprintf("API field %q is not filterable", property.Name)}
			}
		}
	}
	return v.datasetVega.QueryResourceData(ctx, resourceID, params, isProxyReq)
}

func conditionNames(condition map[string]any, field string) bool {
	if condition["field"] == field {
		return true
	}
	subConditions, _ := condition["sub_conditions"].([]map[string]any)
	for _, sub := range subConditions {
		if conditionNames(sub, field) {
			return true
		}
	}
	return false
}

// unfilterableKey is the relation's key column, on one side or the other, made
// unfilterable, as an API resource's fields usually are.
func unfilterableKey(resourceID, column string) map[string]*interfaces.VegaResource {
	resources := unfilterableAmount("json")
	for _, property := range resources[resourceID].SchemaDefinition {
		if property.Name == column {
			unfilterable := false
			property.Filterable = &unfilterable
		}
	}
	return resources
}

// ee#1739: a link whose key the next table's resource cannot filter on is
// matched by reading that table whole and joining here, not refused. Its own
// conditions still go with the read.
func TestQueryOutsideSQLJoinsThroughAnUnfilterableKey(t *testing.T) {
	for name, c := range map[string]struct {
		resourceID, column, query string
		want                      []map[string]any
		// pushed is a column the read of the table still filters on.
		pushed string
	}{
		"customer key": {"res_customer", "f_code",
			"MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WHERE o.id = 'o-1' RETURN o.id AS id, c.name AS name",
			[]map[string]any{{"id": "o-1", "name": "Ann"}}, ""},
		"order key": {"res_order", "f_cust_code",
			"MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WHERE c.name = 'Ann' RETURN o.id AS id, c.name AS name",
			[]map[string]any{{"id": "o-1", "name": "Ann"}}, ""},
		// The customer's equality picks it to start from; the order is read
		// whole but for its own condition.
		"order key with its own condition": {"res_order", "f_cust_code",
			"MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WHERE c.name = 'Ann' AND o.id <> 'o-1' RETURN o.id AS id",
			[]map[string]any{}, "f_id"},
		"optional": {"res_customer", "f_code",
			"MATCH (o:Order) OPTIONAL MATCH (o)-[:PLACED_BY]->(c:Customer) RETURN o.id AS id, c.name AS name ORDER BY id",
			[]map[string]any{{"id": "o-1", "name": "Ann"}, {"id": "o-2", "name": nil}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			resources := unfilterableKey(c.resourceID, c.column)
			vega := &strictVega{datasetVega{accountDataAPI: accountDataAPI{
				api: newFakeDataAPI(relationServiceData()), resources: resources}}}
			service := datasetService(&vega.datasetVega)
			service.vba = vega
			result, err := service.Query(callerContext(), interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: c.query,
			})
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			if fmt.Sprint(result.Entries) != fmt.Sprint(c.want) {
				t.Errorf("entries = %v, want %v", result.Entries, c.want)
			}
			reads := vega.api.readsOf(c.resourceID)
			if len(reads) != 1 {
				t.Errorf("read %s %d times, want it read once", c.resourceID, len(reads))
			}
			for _, params := range reads {
				if params.FilterCondition != nil && conditionNames(params.FilterCondition, c.column) {
					t.Errorf("read %s with a condition on %s: %v", c.resourceID, c.column, params.FilterCondition)
				}
				if c.pushed != "" && (params.FilterCondition == nil || !conditionNames(params.FilterCondition, c.pushed)) {
					t.Errorf("read %s without its condition on %s: %v", c.resourceID, c.pushed, params.FilterCondition)
				}
			}
		})
	}
}

// Through a link table the same holds at each step: a link table or an object
// whose resource cannot filter on one column of a composite key is read whole,
// and the rows still meet on every column of it.
func TestQueryOutsideSQLJoinsThroughAnUnfilterableLinkKey(t *testing.T) {
	unfilterable := false
	resources := map[string]*interfaces.VegaResource{
		"res_member": {ID: "res_member", Category: "dataset", SchemaDefinition: []*interfaces.Property{
			{Name: "employee_org_code", Type: "string", Filterable: &unfilterable},
		}},
		"res_project": {ID: "res_project", Category: "dataset", SchemaDefinition: []*interfaces.Property{
			{Name: "f_org", Type: "string", Filterable: &unfilterable},
		}},
	}
	vega := &strictVega{datasetVega{accountDataAPI: accountDataAPI{
		api: newFakeDataAPI(indirectDatasetData()), resources: resources}}}
	service := indirectDatasetService(&vega.datasetVega)
	service.vba = vega
	result, err := service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH,
		Query: "MATCH (a:employee)-[:participates_in]->(b:project) RETURN a.employee_name AS e, b.project_name AS p ORDER BY e, p",
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	want := []string{"Ann|Apollo", "Ann|Borealis", "Ann|Cobalt", "Bob|Apollo", "Cid|Cobalt"}
	if got := entryStrings(result.Entries, "e", "p"); !reflect.DeepEqual(got, want) {
		t.Errorf("entries = %v, want %v", got, want)
	}
}
