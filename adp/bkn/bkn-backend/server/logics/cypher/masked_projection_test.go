// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	modelmaskrule "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/maskrule"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

const rawPhone = "13812345678"

// phoneRule keeps the first three and the last four characters of a phone.
func phoneRule() *modelmaskrule.Rule {
	keepStart, keepEnd := 3, 4
	return &modelmaskrule.Rule{Kind: modelmaskrule.KindPartial, KeepStart: &keepStart, KeepEnd: &keepEnd, Replacement: "*"}
}

// maskedPhoneService is relationService with a phone on Customer that the
// caller may see only masked, masked by rule.
func maskedPhoneService(vega interfaces.VegaBackendAccess, rule *modelmaskrule.Rule) *cypherQueryService {
	permission := &stubPermission{levels: map[string]string{
		interfaces.KNChildResourceID("kn_1", "ot_customer") + ".phone": interfaces.PROPERTY_ACCESS_MASKED,
	}}
	service := relationService(nil, permission, &stubProxies{mapping: readyProxy()})
	service.vba = vega
	customer := service.schema.(*fakeSchemaSource).objectTypes[1]
	phone := dataProperty("phone", "f_phone")
	phone.MaskRule = rule
	customer.DataProperties = append(customer.DataProperties, phone)
	return service
}

func phoneImpacts() []interfaces.CypherPermissionImpact {
	return []interfaces.CypherPermissionImpact{{ObjectTypeID: "ot_customer", Properties: []string{"phone"}}}
}

// #3711: a property the caller may see only masked, returned as it is, comes
// back masked by the property's own rule, under the name the query gave it,
// next to the properties the caller reads in full.
func TestQueryReturnsMaskedPropertyMasked(t *testing.T) {
	vega := &recordingVega{response: &interfaces.RawQueryResponse{
		Columns: []interfaces.RawQueryColumn{{Name: "c.name", Type: "varchar"}, {Name: "phone", Type: "varchar"}},
		Entries: []map[string]any{
			{"c.name": "Ann", "phone": rawPhone},
			{"c.name": "Bob", "phone": nil},
		},
	}}
	service := maskedPhoneService(vega, phoneRule())

	result, err := service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (c:Customer) RETURN c.name, c.phone AS phone",
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	want := []map[string]any{
		{"c.name": "Ann", "phone": "138****5678"},
		{"c.name": "Bob", "phone": nil},
	}
	if !reflect.DeepEqual(result.Entries, want) {
		t.Fatalf("entries = %v, want %v", result.Entries, want)
	}
	if !reflect.DeepEqual(result.PermissionImpacts, phoneImpacts()) {
		t.Fatalf("permission impacts = %+v, want %+v", result.PermissionImpacts, phoneImpacts())
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), rawPhone) {
		t.Fatalf("result carries the raw value: %s", encoded)
	}

	// Explaining it is allowed too: it would run.
	if _, err := service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (c:Customer) RETURN c.phone", Explain: true,
	}); err != nil {
		t.Fatalf("explain: %v", err)
	}
}

// Every column that returns it is masked, and the row filter that narrowed
// the same object type is still reported beside it.
func TestQueryMasksEveryColumnReturningTheProperty(t *testing.T) {
	vega := &recordingVega{response: &interfaces.RawQueryResponse{
		Entries: []map[string]any{{"a": rawPhone, "b": rawPhone}},
	}}
	service := maskedPhoneService(vega, phoneRule())
	acme := "Acme"
	service.ps.(*stubPermission).rowFilters = map[string]interfaces.RowFilterPredicate{
		"kn_1/ot_customer": {
			Kind: "in", Property: "name",
			Values: []interfaces.RowFilterValue{{Type: "string", String: &acme}},
		},
	}

	result, err := service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (c:Customer) RETURN c.phone AS a, c.phone AS b LIMIT 5",
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if want := []map[string]any{{"a": "138****5678", "b": "138****5678"}}; !reflect.DeepEqual(result.Entries, want) {
		t.Fatalf("entries = %v, want %v", result.Entries, want)
	}
	want := []interfaces.CypherPermissionImpact{{ObjectTypeID: "ot_customer", Properties: []string{"phone"}, RowFilterApplied: true}}
	if !reflect.DeepEqual(result.PermissionImpacts, want) {
		t.Fatalf("permission impacts = %+v, want %+v", result.PermissionImpacts, want)
	}
}

// The bind-join executor reads the raw rows itself; what it returns is masked
// all the same.
func TestQueryMasksMaskedPropertyOnTheBindJoinPath(t *testing.T) {
	data := relationServiceData()
	data["res_customer"][0]["f_phone"] = rawPhone
	vega := &accountDataAPI{api: newFakeDataAPI(data)}
	service := maskedPhoneService(vega, phoneRule())
	service.appSetting = bindJoinService(nil, nil).appSetting

	result, err := service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH,
		Query: "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) RETURN o.id AS id, c.phone AS phone",
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if want := []map[string]any{{"id": "o-1", "phone": "138****5678"}}; !reflect.DeepEqual(result.Entries, want) {
		t.Fatalf("entries = %v, want %v", result.Entries, want)
	}
	if vega.sqlRequest != nil {
		t.Fatal("the query ran as SQL, not through the bind-join executor")
	}
	if !reflect.DeepEqual(result.PermissionImpacts, phoneImpacts()) {
		t.Fatalf("permission impacts = %+v, want %+v", result.PermissionImpacts, phoneImpacts())
	}
}

// A pattern with several relation types is read through branches, each of
// which names the property again; returning it is still only returning it.
func TestQueryMasksMaskedPropertyReadThroughBranches(t *testing.T) {
	source := altSchemaSource()
	team := source.objectTypes[1]
	for _, property := range team.DataProperties {
		if property.Name == "name" {
			property.MaskRule = phoneRule()
		}
	}
	vega := &recordingVega{response: &interfaces.RawQueryResponse{
		Entries: []map[string]any{{"id": 1, "name": "Arsenal"}},
	}}
	service := &cypherQueryService{
		ps: &stubPermission{levels: map[string]string{
			interfaces.KNChildResourceID("kn_1", "ot_team") + ".name": interfaces.PROPERTY_ACCESS_MASKED,
		}},
		schema: source,
		vba:    vega,
	}

	result, err := service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH,
		Query: "MATCH (m:matches)-[:home_team|away_team]->(t:teams) RETURN m.id AS id, t.name AS name",
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if want := []map[string]any{{"id": 1, "name": "Ars*nal"}}; !reflect.DeepEqual(result.Entries, want) {
		t.Fatalf("entries = %v, want %v", result.Entries, want)
	}

	_, err = service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH,
		Query: "MATCH (m:matches)-[:home_team|away_team]->(t:teams) WHERE t.name = 'Arsenal' RETURN t.name AS name",
	})
	if got := errorCodeOf(t, err); got != berrors.BknBackend_Cypher_PropertyForbidden {
		t.Fatalf("code = %s, want %s", got, berrors.BknBackend_Cypher_PropertyForbidden)
	}
}

// Anything but returning the property as it is lets its raw value shape the
// answer -- which rows match, their order, how they group, which are equal --
// and is refused before anything is read, whether or not the query also
// returns the property.
func TestQueryRefusesMaskedPropertyBeyondItsReturn(t *testing.T) {
	queries := []struct {
		name  string
		query string
	}{
		{name: "filtered", query: "MATCH (c:Customer) WHERE c.phone = '1' RETURN c.name"},
		{name: "filtered and returned", query: "MATCH (c:Customer) WHERE c.phone STARTS WITH '138' RETURN c.phone"},
		{name: "filtered inline", query: "MATCH (c:Customer {phone: '1'}) RETURN c.phone"},
		{name: "null-checked", query: "MATCH (c:Customer) WHERE c.phone IS NULL RETURN c.phone"},
		{name: "sorted", query: "MATCH (c:Customer) RETURN c.phone ORDER BY c.phone"},
		{name: "sorted by its alias", query: "MATCH (c:Customer) RETURN c.phone AS p ORDER BY p"},
		{name: "sorted by an expression", query: "MATCH (c:Customer) RETURN c.phone AS p ORDER BY toUpper(c.phone)"},
		{name: "de-duplicated", query: "MATCH (c:Customer) RETURN DISTINCT c.phone"},
		{name: "grouped", query: "MATCH (c:Customer) RETURN c.phone, count(*) AS n"},
		{name: "counted", query: "MATCH (c:Customer) RETURN count(DISTINCT c.phone) AS n"},
		{name: "computed", query: "MATCH (c:Customer) RETURN toUpper(c.phone) AS p"},
		{name: "coalesced", query: "MATCH (c:Customer) RETURN coalesce(c.phone, 'none') AS p"},
		{name: "in a CASE", query: "MATCH (c:Customer) RETURN CASE WHEN c.phone = '1' THEN 1 ELSE 0 END AS p"},
		{name: "passed on by a semi-join", query: "MATCH (c:Customer) WITH DISTINCT c.phone AS p " +
			"MATCH (o:Order) WHERE o.customer_code = p RETURN o.id"},
		{name: "in a UNION", query: "MATCH (c:Customer) RETURN c.phone AS p UNION MATCH (c:Customer) RETURN c.name AS p"},
	}
	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			vega := &recordingVega{}
			_, err := maskedPhoneService(vega, phoneRule()).Query(callerContext(), interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: tc.query,
			})
			if err == nil {
				t.Fatal("Query succeeded, want it refused")
			}
			if got := statusOf(t, err); got != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (%v)", got, err)
			}
			if got := errorCodeOf(t, err); got != berrors.BknBackend_Cypher_PropertyForbidden {
				t.Fatalf("code = %s, want %s", got, berrors.BknBackend_Cypher_PropertyForbidden)
			}
			if !strings.Contains(err.Error(), "ot_customer.phone") {
				t.Fatalf("error = %v, want it to name the property", err)
			}
			if vega.request != nil || vega.proxyRequest != nil {
				t.Fatal("a query using a masked property's raw value still reached vega-backend")
			}
		})
	}
}

// Without a rule that fits the property, there is nothing to mask its values
// with, and returning it is refused as it was before masking existed.
func TestQueryRefusesMaskedPropertyWithoutAUsableRule(t *testing.T) {
	step := 10.0
	rules := map[string]*modelmaskrule.Rule{
		"no rule":                 nil,
		"a rule for another type": {Kind: modelmaskrule.KindRound, Step: &step},
		"an unknown kind":         {Kind: "scramble"},
	}
	for name, rule := range rules {
		t.Run(name, func(t *testing.T) {
			vega := &recordingVega{}
			_, err := maskedPhoneService(vega, rule).Query(callerContext(), interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (c:Customer) RETURN c.phone AS phone",
			})
			if got := errorCodeOf(t, err); got != berrors.BknBackend_Cypher_PropertyForbidden {
				t.Fatalf("code = %s, want %s", got, berrors.BknBackend_Cypher_PropertyForbidden)
			}
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %T, want *httperrors.HTTPError", err)
			}
			if vega.request != nil {
				t.Fatal("a property with nothing to mask it still reached vega-backend")
			}
		})
	}
}

// A value the rule cannot mask is left out of its row, as an object type read
// leaves it out, and never returned as it is.
func TestQueryOmitsAValueItsRuleCannotMask(t *testing.T) {
	vega := &recordingVega{response: &interfaces.RawQueryResponse{
		Entries: []map[string]any{{"id": "c-1", "phone": 13812345678.0}, {"id": "c-2", "phone": rawPhone}},
	}}
	result, err := maskedPhoneService(vega, phoneRule()).Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (c:Customer) RETURN c.code AS id, c.phone AS phone",
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	want := []map[string]any{{"id": "c-1"}, {"id": "c-2", "phone": "138****5678"}}
	if !reflect.DeepEqual(result.Entries, want) {
		t.Fatalf("entries = %v, want %v", result.Entries, want)
	}
}

// A property the caller reads in full, or may see only as schema, is
// untouched by masking: the first is returned as it is, the second refused.
func TestQueryKeepsFullAndSchemaLevels(t *testing.T) {
	vega := &recordingVega{response: &interfaces.RawQueryResponse{Entries: []map[string]any{{"phone": rawPhone}}}}
	service := maskedPhoneService(vega, phoneRule())
	service.ps.(*stubPermission).levels = nil
	result, err := service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (c:Customer) RETURN c.phone AS phone",
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if want := []map[string]any{{"phone": rawPhone}}; !reflect.DeepEqual(result.Entries, want) {
		t.Fatalf("entries = %v, want %v", result.Entries, want)
	}
	if len(result.PermissionImpacts) != 0 {
		t.Fatalf("permission impacts = %+v, want none", result.PermissionImpacts)
	}

	service.ps.(*stubPermission).levels = map[string]string{
		interfaces.KNChildResourceID("kn_1", "ot_customer") + ".phone": interfaces.PROPERTY_ACCESS_SCHEMA,
	}
	_, err = service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (c:Customer) RETURN c.phone AS phone",
	})
	if got := errorCodeOf(t, err); got != berrors.BknBackend_Cypher_PropertyForbidden {
		t.Fatalf("code = %s, want %s", got, berrors.BknBackend_Cypher_PropertyForbidden)
	}
}

// Each shape that collapses, combines or reorders rows by raw value keeps a
// returned property from being masked on its own, whatever else the compiler
// happens to add to the plan for it.
func TestMaskableReturnsRefusesRowsShapedByRawValues(t *testing.T) {
	phone := PlanProperty{ObjectTypeID: "ot_customer", Property: "phone"}
	base := func() *compiledQuery {
		return &compiledQuery{plan: &Plan{
			Tables:     []PlanTable{{ObjectTypeID: "ot_customer"}},
			Select:     []PlanColumn{{Table: 0, Column: "f_phone", Property: "phone", Alias: "p"}},
			Properties: []PlanProperty{phone},
		}}
	}
	if got := maskableReturns(base()); !reflect.DeepEqual(got, map[PlanProperty][]string{phone: {"p"}}) {
		t.Fatalf("plain return: maskable = %v", got)
	}

	shapes := map[string]func(*compiledQuery){
		"UNION parts":      func(c *compiledQuery) { c.parts = []*compiledQuery{base()} },
		"graph read":       func(c *compiledQuery) { c.graph = &graphRead{} },
		"UNION":            func(c *compiledQuery) { c.plan.Union = &PlanUnion{} },
		"intersection":     func(c *compiledQuery) { c.plan.Intersection = &PlanIntersection{} },
		"carried stage":    func(c *compiledQuery) { c.plan.Carried = &PlanCarried{} },
		"DISTINCT":         func(c *compiledQuery) { c.plan.Distinct = true },
		"grouped":          func(c *compiledQuery) { c.plan.Grouped = true },
		"grouped by it":    func(c *compiledQuery) { c.plan.GroupBy = c.plan.Select },
		"totals":           func(c *compiledQuery) { c.plan.Totals = []PlanTotal{{}} },
		"HAVING":           func(c *compiledQuery) { c.plan.Having = PlanNever{} },
		"sorted by column": func(c *compiledQuery) { c.plan.OrderBy = []PlanOrder{{Table: 0, Column: "f_phone"}} },
		"sorted by alias":  func(c *compiledQuery) { c.plan.OrderBy = []PlanOrder{{Alias: "p"}} },
		"aggregate beside it": func(c *compiledQuery) {
			c.plan.Select = append(c.plan.Select, PlanColumn{Alias: "n", Aggregate: &PlanAggregate{Function: "count", Star: true}})
		},
		"named once more": func(c *compiledQuery) { c.plan.Properties = append(c.plan.Properties, phone) },
	}
	for name, shape := range shapes {
		t.Run(name, func(t *testing.T) {
			compiled := base()
			shape(compiled)
			if got := maskableReturns(compiled); len(got) != 0 {
				t.Fatalf("maskable = %v, want none", got)
			}
		})
	}
}

// Masking finds a column by its alias. A data source that hands a column back
// under another name -- PostgreSQL truncates an identifier past 63 bytes --
// would leave it unmasked, so such a result is refused instead.
func TestQueryRefusesAMaskedResultWithAColumnItDidNotName(t *testing.T) {
	alias := strings.Repeat("phone_", 12)
	for name, response := range map[string]*interfaces.RawQueryResponse{
		"in a row": {Entries: []map[string]any{{alias[:63]: rawPhone}}},
		"in the column list": {
			Columns: []interfaces.RawQueryColumn{{Name: alias[:63], Type: "string"}},
			Entries: []map[string]any{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			vega := &recordingVega{response: response}
			_, err := maskedPhoneService(vega, phoneRule()).Query(callerContext(), interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (c:Customer) RETURN c.phone AS " + alias,
			})
			if err == nil {
				t.Fatal("Query succeeded, want it refused")
			}
			if got := statusOf(t, err); got != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500 (%v)", got, err)
			}
			if got := errorCodeOf(t, err); got != berrors.BknBackend_Cypher_InternalError {
				t.Fatalf("code = %s, want %s", got, berrors.BknBackend_Cypher_InternalError)
			}
			if strings.Contains(err.Error(), rawPhone) {
				t.Fatalf("error carries the raw value: %v", err)
			}
		})
	}
}
