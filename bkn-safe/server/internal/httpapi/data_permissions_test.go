// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/openbkn-ai/licverify"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/datapolicy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/permdata"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/rowfilter"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/propertyaccess"
)

const dataPermissionPath = "/api/safe/v1/authz/data-permissions"

func combinedBody(version string) map[string]any {
	return map[string]any{
		"accessor_id": "user-1",
		"items": []map[string]any{{
			"object_type_ref": "kn-1/customer", "properties": []string{"name"}, "model_version": version,
		}},
	}
}

func TestDataPermissionsCommunityAndControlledFallback(t *testing.T) {
	r, e, db := newTestServer(t)
	seedEnabledUser(t, db, "user-1")
	if err := e.GrantObjectPermission("user-1", "object_type", "kn-1/customer", "query_data"); err != nil {
		t.Fatal(err)
	}
	response := do(t, r, http.MethodPost, dataPermissionPath, combinedBody(""))
	if response.Code != http.StatusOK {
		t.Fatalf("unmanaged decision = %d %s", response.Code, response.Body.String())
	}
	var body dataPermissionsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Entries) != 1 || body.Entries[0].Properties[0].Level != propertyaccess.Full ||
		body.Entries[0].Predicate.Kind != rowfilter.PredicateTrue || body.DecisionDigest == "" {
		t.Fatalf("unexpected community decision: %+v", body)
	}
	if err := db.Create(&datapolicy.ControlledObject{
		ObjectTypeRef: "kn-1/customer", RowManaged: true, Revision: "1", ModelVersion: "v1",
	}).Error; err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		path string
		body any
	}{
		{dataPermissionPath, combinedBody("v1")},
		{"/api/safe/v1/authz/row-filters", map[string]any{"accessor_id": "user-1", "object_type_refs": []string{"kn-1/customer"}}},
		{"/api/safe/v1/authz/property-levels", propertyLevelsBody("kn-1/customer", []string{"name"})},
	} {
		response := do(t, r, http.MethodPost, test.path, test.body)
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s returned %d, want unavailable: %s", test.path, response.Code, response.Body.String())
		}
	}
}

type dataPolicyResolverStub struct{ calls int }

func (s *dataPolicyResolverStub) Resolve(_ context.Context, _ *gorm.DB, request datapolicy.Request,
	_ map[string]datapolicy.ControlledObject) (datapolicy.Resolution, error) {
	s.calls++
	item := request.Properties.Items[0]
	return datapolicy.Resolution{
		Rows: rowfilter.Resolution{Decisions: []rowfilter.Decision{{
			ObjectTypeRef: item.ObjectTypeRef, Plan: rowfilter.Plan{Predicate: rowfilter.Predicate{Kind: rowfilter.PredicateTrue}},
		}}},
		Columns: permdata.Resolution{Entries: []permdata.ResolutionEntry{{
			ObjectTypeRef: item.ObjectTypeRef, Properties: []permdata.ResolvedProperty{{
				Name: "name", Level: propertyaccess.Full, Explicit: true,
			}},
		}}},
	}, nil
}

func TestDataPermissionsVersionAndBaseClamp(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionEnterprise))
	stub := &dataPolicyResolverStub{}
	datapolicy.Register(stub)
	t.Cleanup(func() {
		datapolicy.ResetForTest()
		entitlement.ResetForTest()
	})
	r, e, db := newTestServer(t)
	seedEnabledUser(t, db, "user-1")
	if err := e.GrantObjectPermission("user-1", "object_type", "kn-1/customer", "view_detail"); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&datapolicy.ControlledObject{
		ObjectTypeRef: "kn-1/customer", RowManaged: true, ColumnManaged: true, Revision: "1", ModelVersion: "v1",
	}).Error; err != nil {
		t.Fatal(err)
	}
	response := do(t, r, http.MethodPost, dataPermissionPath, combinedBody("other"))
	if response.Code != http.StatusConflict || stub.calls != 0 {
		t.Fatalf("wrong model decision = %d, resolver calls %d", response.Code, stub.calls)
	}
	response = do(t, r, http.MethodPost, dataPermissionPath, combinedBody("v1"))
	if response.Code != http.StatusOK {
		t.Fatalf("combined decision = %d %s", response.Code, response.Body.String())
	}
	var body dataPermissionsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Entries) != 1 || body.Entries[0].Properties[0].Level != propertyaccess.Schema ||
		body.Entries[0].Predicate.Kind != rowfilter.PredicateFalse || body.Entries[0].Control == nil {
		t.Fatalf("unexpected clamped decision: %+v", body)
	}
	retry := combinedBody("v1")
	retry["expected_decision_digest"] = body.DecisionDigest
	response = do(t, r, http.MethodPost, dataPermissionPath, retry)
	if response.Code != http.StatusOK {
		t.Fatalf("same decision refresh = %d %s", response.Code, response.Body.String())
	}
	if err := db.Model(&datapolicy.ControlledObject{}).Where("object_type_ref = ?", "kn-1/customer").
		Update("revision", "2").Error; err != nil {
		t.Fatal(err)
	}
	response = do(t, r, http.MethodPost, dataPermissionPath, retry)
	if response.Code != http.StatusConflict {
		t.Fatalf("changed decision refresh = %d %s", response.Code, response.Body.String())
	}
	if err := e.RemoveResourcePolicies(t.Context(), "object_type", "kn-1/customer"); err != nil {
		t.Fatal(err)
	}
	response = do(t, r, http.MethodPost, dataPermissionPath, combinedBody("v1"))
	if response.Code != http.StatusConflict {
		t.Fatalf("deleted controlled object accepted: %d %s", response.Code, response.Body.String())
	}
}

func TestDataPermissionsLicenseTransitionPreservesControl(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionEnterprise))
	stub := &dataPolicyResolverStub{}
	datapolicy.Register(stub)
	t.Cleanup(func() {
		datapolicy.ResetForTest()
		entitlement.ResetForTest()
	})
	r, e, db := newTestServer(t)
	seedEnabledUser(t, db, "user-1")
	for _, ref := range []string{"kn-1/customer", "kn-1/baseline"} {
		if err := e.GrantObjectPermission("user-1", "object_type", ref, "query_data"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&datapolicy.ControlledObject{
		ObjectTypeRef: "kn-1/customer", RowManaged: true, ColumnManaged: true,
		Revision: "1", ModelVersion: "v1",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if resp := do(t, r, http.MethodPost, dataPermissionPath, combinedBody("v1")); resp.Code != http.StatusOK {
		t.Fatalf("enterprise decision = %d %s", resp.Code, resp.Body.String())
	}
	calls := stub.calls
	for _, edition := range []licverify.Edition{licverify.EditionProfessional, licverify.EditionCommunity} {
		entitlement.SetGateForTest(entitlement.FixedGate(edition))
		if resp := do(t, r, http.MethodPost, dataPermissionPath, combinedBody("v1")); resp.Code != http.StatusServiceUnavailable {
			t.Fatalf("controlled object at %v = %d %s", edition, resp.Code, resp.Body.String())
		}
		baseline := combinedBody("")
		baseline["items"].([]map[string]any)[0]["object_type_ref"] = "kn-1/baseline"
		resp := do(t, r, http.MethodPost, dataPermissionPath, baseline)
		if resp.Code != http.StatusOK {
			t.Fatalf("unmanaged object at %v = %d %s", edition, resp.Code, resp.Body.String())
		}
		var decision dataPermissionsResponse
		if err := json.Unmarshal(resp.Body.Bytes(), &decision); err != nil {
			t.Fatal(err)
		}
		if decision.Entries[0].Properties[0].Level != propertyaccess.Full || decision.Entries[0].Predicate.Kind != rowfilter.PredicateTrue {
			t.Fatalf("unmanaged fallback at %v = %+v", edition, decision)
		}
		if stub.calls != calls {
			t.Fatalf("enterprise resolver invoked after downgrade at %v", edition)
		}
	}
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionEnterprise))
	if resp := do(t, r, http.MethodPost, dataPermissionPath, combinedBody("v1")); resp.Code != http.StatusOK || stub.calls != calls+1 {
		t.Fatalf("restored enterprise decision = %d %s", resp.Code, resp.Body.String())
	}
}

type basePolicyResolverStub struct {
	dataPolicyResolverStub
	grants []datapolicy.BaseGrant
}

func (s *basePolicyResolverStub) ResolveBase(_ context.Context, _ *gorm.DB, caller rowfilter.Caller, refs []string) ([]datapolicy.BaseGrant, error) {
	if caller.UserID != "user-1" {
		return nil, nil
	}
	var out []datapolicy.BaseGrant
	for _, grant := range s.grants {
		if refs == nil || slices.Contains(refs, grant.ObjectTypeRef) {
			out = append(out, grant)
		}
	}
	return out, nil
}

func TestAutomaticBaseGrantUsesUnifiedDecisionAndDataPermissions(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionEnterprise))
	stub := &basePolicyResolverStub{grants: []datapolicy.BaseGrant{
		{ObjectTypeRef: "kn-1/customer", Operation: "query_data", BindingID: "auto"},
		{ObjectTypeRef: "kn-1/customer", Operation: "view_detail", BindingID: "auto"},
	}}
	datapolicy.Register(stub)
	t.Cleanup(func() { datapolicy.ResetForTest(); entitlement.ResetForTest() })
	r, e, db := newTestServer(t)
	seedEnabledUser(t, db, "user-1")
	seedCatalogOps(t, db, "object_type", "view_detail", "query_data", "modify")
	if err := db.Create(&datapolicy.ControlledObject{ObjectTypeRef: "kn-1/customer", Revision: "1", ModelVersion: "v1"}).Error; err != nil {
		t.Fatal(err)
	}
	allowed, err := e.Check("user-1", "object_type", "kn-1/customer", "query_data")
	if err != nil || !allowed {
		t.Fatalf("template grant missing: %v %v", allowed, err)
	}
	ids, err := e.AccessibleResources("user-1", "object_type", "query_data")
	if err != nil || !slices.Contains(ids, "kn-1/customer") {
		t.Fatalf("template candidate missing: %v %v", ids, err)
	}
	allowed, err = e.Check("user-1", "object_type", "kn-1/other", "query_data")
	if err != nil || allowed {
		t.Fatalf("template leaked to sibling: %v %v", allowed, err)
	}
	response := do(t, r, http.MethodPost, dataPermissionPath, combinedBody("v1"))
	if response.Code != http.StatusOK {
		t.Fatalf("combined decision %d %s", response.Code, response.Body.String())
	}
	var body dataPermissionsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Entries[0].BaseLevel != propertyaccess.Full || body.Entries[0].Control != nil {
		t.Fatalf("base-only decision must use the base level and omit row/column control: %+v", body)
	}
	if err := e.DenyObjectPermission("user-1", "object_type", "kn-1/customer", "query_data"); err != nil {
		t.Fatal(err)
	}
	allowed, err = e.Check("user-1", "object_type", "kn-1/customer", "query_data")
	if err != nil || allowed {
		t.Fatalf("manual deny lost: %v %v", allowed, err)
	}
	stub.grants = nil
	allowed, err = e.Check("user-1", "object_type", "kn-1/customer", "view_detail")
	if err != nil || allowed {
		t.Fatalf("stopped template still grants: %v %v", allowed, err)
	}
}

func TestAutomaticBaseDenyOverridesManualAndTemplateAllows(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionEnterprise))
	stub := &basePolicyResolverStub{grants: []datapolicy.BaseGrant{
		{ObjectTypeRef: "kn-1/customer", Operation: "query_data", BindingID: "allow"},
		{ObjectTypeRef: "kn-1/customer", Operation: "query_data", BindingID: "deny", Effect: datapolicy.BaseEffectDeny},
	}}
	datapolicy.Register(stub)
	t.Cleanup(func() { datapolicy.ResetForTest(); entitlement.ResetForTest() })
	_, en, db := newTestServer(t)
	seedEnabledUser(t, db, "user-1")
	seedCatalogOps(t, db, "object_type", "view_detail", "query_data")
	control := datapolicy.ControlledObject{ObjectTypeRef: "kn-1/customer", Revision: "1", ModelVersion: "v1", BaseDenyManaged: true}
	if err := db.Create(&control).Error; err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"kn-1/customer", "kn-1/other"} {
		if err := en.GrantObjectPermission("user-1", "object_type", ref, "query_data"); err != nil {
			t.Fatal(err)
		}
	}
	check := func(ref string, want bool) {
		t.Helper()
		if got, err := en.Check("user-1", "object_type", ref, "query_data"); err != nil || got != want {
			t.Fatalf("check %s: got %v, want %v, err %v", ref, got, want, err)
		}
	}
	check("kn-1/customer", false)
	check("kn-1/other", true)
	ids, err := en.AccessibleResources("user-1", "object_type", "query_data")
	if err != nil || slices.Contains(ids, "kn-1/customer") || !slices.Contains(ids, "kn-1/other") {
		t.Fatalf("deny-aware resources: %v %v", ids, err)
	}
	explanation, err := en.ExplainOperation(t.Context(), "user-1", "object_type", "kn-1/customer", "query_data")
	if err != nil {
		t.Fatal(err)
	}
	foundDeny := false
	for _, step := range explanation.Steps {
		for _, grant := range step.MatchedGrants {
			if grant.GrantID == "deny" && grant.Effect == datapolicy.BaseEffectDeny {
				foundDeny = true
			}
		}
	}
	if !foundDeny {
		t.Fatalf("automatic deny missing from explanation: %+v", explanation)
	}
	stub.grants = []datapolicy.BaseGrant{{ObjectTypeRef: "kn-1/customer", Operation: "query_data", BindingID: "deny", Effect: "invalid"}}
	if allowed, err := en.Check("user-1", "object_type", "kn-1/customer", "query_data"); err == nil || allowed {
		t.Fatalf("invalid automatic effect did not fail closed: %v %v", allowed, err)
	}

	// The published control persists independently of the extension.
	datapolicy.ResetForTest()
	check("kn-1/customer", false)
	check("kn-1/other", true)
	if err := db.Model(&control).Update("base_deny_managed", false).Error; err != nil {
		t.Fatal(err)
	}
	check("kn-1/customer", true)
}
