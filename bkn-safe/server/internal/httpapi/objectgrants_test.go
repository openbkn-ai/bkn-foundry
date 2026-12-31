// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authz"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/managedproxy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"
)

// seedCatalogOps registers operation ids for a resource type so the
// object-grant op-validation has a catalog to check against.
func seedCatalogOps(t *testing.T, db *gorm.DB, resourceType string, ops ...string) {
	t.Helper()
	if err := db.FirstOrCreate(&model.ResourceType{ID: resourceType, Name: resourceType}).Error; err != nil {
		t.Fatalf("seed resource type %s: %v", resourceType, err)
	}
	for _, op := range ops {
		row := model.Operation{ResourceTypeID: resourceType, ID: op, Name: op}
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("seed op %s/%s: %v", resourceType, op, err)
		}
	}
}

type ogEntry struct {
	AccessorType       string `json:"accessor_type"`
	AccessorName       string `json:"accessor_name"`
	IncludeDescendants bool   `json:"include_descendants"`
	AccessorID         string `json:"accessor_id"`
	Resource           struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	} `json:"resource"`
	Operations       []string `json:"operations"`
	DeniedOperations []string `json:"denied_operations"`
	Grants           []struct {
		GrantID         string `json:"grant_id"`
		Operation       string `json:"operation"`
		PolicySource    string `json:"policy_source"`
		AuthoritySource string `json:"authority_source"`
		CreatedBy       string `json:"created_by"`
		CreatedAt       string `json:"created_at"`
		Active          bool   `json:"active"`
		Inherited       bool   `json:"inherited"`
	} `json:"grants"`
}

func listObjectGrants(t *testing.T, r *gin.Engine, query string) []ogEntry {
	t.Helper()
	body := listObjectGrantsBody(t, r, query)
	return body.Entries
}

func listObjectGrantsBody(t *testing.T, r *gin.Engine, query string) struct {
	Entries []ogEntry `json:"entries"`
	Total   int       `json:"total"`
	Summary *struct {
		Grants   int `json:"grants"`
		Objects  int `json:"objects"`
		Grantees int `json:"grantees"`
	} `json:"summary"`
} {
	t.Helper()
	w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/object-grants"+query, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list grants: want 200, got %d (%s)", w.Code, w.Body.String())
	}
	var body struct {
		Entries []ogEntry `json:"entries"`
		Total   int       `json:"total"`
		Summary *struct {
			Grants   int `json:"grants"`
			Objects  int `json:"objects"`
			Grantees int `json:"grantees"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode grants: %v", err)
	}
	return body
}

func oneGrantID(t *testing.T, e *authz.Enforcer, filter authz.PolicyFilter) string {
	t.Helper()
	records, err := e.PolicyRecords(filter)
	if err != nil || len(records) != 1 {
		t.Fatalf("grant lookup = %+v, %v; want exactly one", records, err)
	}
	return records[0].GrantID
}

func TestObjectGrantsSetListRevoke(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	ctx := t.Context()
	if err := users.CreateLocalUser(ctx, &model.User{ID: "u-1", Account: "alice", Name: "Alice", Enabled: true}, "pw-init0"); err != nil {
		t.Fatal(err)
	}
	seedCatalogOps(t, db, "catalog", "view_detail", "modify")

	// set: grant u-1 two ops on catalog c1
	w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id":      "u-1",
		"resource":         map[string]any{"type": "catalog", "id": "c1"},
		"operations":       []string{"view_detail", "modify"},
		"policy_source":    "community_bundle",
		"authority_source": "owner_delegate",
	})
	if w.Code != http.StatusNoContent {
		t.Fatalf("grant: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, _ := e.Check("u-1", "catalog", "c1", "modify"); !ok {
		t.Fatal("grant did not take effect at enforce time")
	}
	// Provenance is derived by the trusted route. Unknown client fields cannot
	// forge either source dimension.
	records, err := e.PolicyRecords(authz.PolicyFilter{AccessorID: "u-1", Object: "catalog:c1"})
	if err != nil || len(records) != 2 {
		t.Fatalf("policy provenance = %+v, %v; want two server-derived rows", records, err)
	}
	for _, record := range records {
		if record.PolicySource != authz.PolicySourceProfessionalRule || record.AuthoritySource != authz.AuthoritySourceAdminAuthz {
			t.Fatalf("ordinary request forged policy provenance: %+v", record)
		}
	}

	// list (no filter) returns the grant
	entries := listObjectGrants(t, r, "")
	if len(entries) != 1 || entries[0].AccessorID != "u-1" || entries[0].Resource.ID != "c1" || len(entries[0].Operations) != 2 {
		t.Fatalf("unexpected list: %+v", entries)
	}
	if len(entries[0].Grants) != 2 || entries[0].Grants[0].GrantID == "" ||
		entries[0].Grants[0].PolicySource != string(authz.PolicySourceProfessionalRule) ||
		entries[0].Grants[0].AuthoritySource != string(authz.AuthoritySourceAdminAuthz) ||
		!entries[0].Grants[0].Active || entries[0].Grants[0].Inherited {
		t.Fatalf("direct grant metadata = %+v", entries[0].Grants)
	}
	// filtered lists
	if got := listObjectGrants(t, r, "?accessor_id=u-1"); len(got) != 1 {
		t.Fatalf("accessor filter: %+v", got)
	}
	if got := listObjectGrants(t, r, "?resource_type=catalog&resource_id=c1"); len(got) != 1 {
		t.Fatalf("resource filter: %+v", got)
	}
	if got := listObjectGrants(t, r, "?resource_id=other"); len(got) != 0 {
		t.Fatalf("resource filter (miss): %+v", got)
	}

	// set again with a smaller op set: replace semantics drop "modify"
	w = adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id": "u-1",
		"resource":    map[string]any{"type": "catalog", "id": "c1"},
		"operations":  []string{"view_detail"},
	})
	if w.Code != http.StatusNoContent {
		t.Fatalf("re-grant: want 204, got %d", w.Code)
	}
	if ok, _ := e.Check("u-1", "catalog", "c1", "modify"); ok {
		t.Fatal("replace did not prune the dropped op")
	}
	if ok, _ := e.Check("u-1", "catalog", "c1", "view_detail"); !ok {
		t.Fatal("replace dropped the kept op")
	}

	// revoke
	grantID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "u-1", Object: "catalog:c1", Operation: "view_detail",
		PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceAdminAuthz,
	})
	w = adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/object-grants", map[string]any{"grant_id": grantID})
	if w.Code != http.StatusNoContent {
		t.Fatalf("revoke: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, _ := e.Check("u-1", "catalog", "c1", "view_detail"); ok {
		t.Fatal("revoke did not remove the grant")
	}
	if got := listObjectGrants(t, r, ""); len(got) != 0 {
		t.Fatalf("list after revoke: %+v", got)
	}
}

func TestObjectGrantRejectsNonGrantableOperation(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	if err := users.CreateLocalUser(t.Context(), &model.User{
		ID: "summary-reader", Account: "summary-reader", Name: "Summary Reader", Enabled: true,
	}, "pw-init0"); err != nil {
		t.Fatal(err)
	}
	seedCatalogOps(t, db, "report", "summary")
	if err := db.Model(&model.Operation{}).
		Where("resource_type_id = ? AND id = ?", "report", "summary").
		Update("grantable", false).Error; err != nil {
		t.Fatal(err)
	}

	w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id": "summary-reader",
		"resource":    map[string]any{"type": "report", "id": "r-1"},
		"operations":  []string{"summary"},
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("non-grantable object grant = %d body=%s, want 400", w.Code, w.Body.String())
	}
	if allowed, err := e.Check("summary-reader", "report", "r-1", "summary"); err != nil || allowed {
		t.Fatalf("non-grantable object grant persisted: allowed=%v err=%v", allowed, err)
	}
}

func TestObjectGrantsHideAndRejectModelPermissions(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	if err := users.CreateLocalUser(t.Context(), &model.User{ID: "model-user", Account: "model-user", Enabled: true}, "pw-init0"); err != nil {
		t.Fatal(err)
	}
	seedCatalogOps(t, db, "large_model", "display", "modify", "execute")
	if err := e.GrantObjectPermission("model-user", "large_model", "model-1", "modify"); err != nil {
		t.Fatal(err)
	}

	if entries := listObjectGrants(t, r, ""); len(entries) != 0 {
		t.Fatalf("model grants leaked into object grant inventory: %+v", entries)
	}
	write := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id": "model-user",
		"resource":    map[string]any{"type": "large_model", "id": "model-1"},
		"operations":  []string{"modify"},
	})
	if write.Code != http.StatusNotFound {
		t.Fatalf("model object-grant write = %d %s, want 404", write.Code, write.Body.String())
	}
	policies := adminReq(t, r, http.MethodGet,
		"/api/safe/v1/admin/policies?resource_type=large_model&resource_id=model-1", nil)
	if policies.Code != http.StatusNotFound {
		t.Fatalf("model policy review = %d %s, want 404", policies.Code, policies.Body.String())
	}
}

func TestObjectGrantsListHidesManagedProxyAccounts(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	ctx := t.Context()
	if err := users.CreateLocalUser(ctx, &model.User{ID: "u-visible", Account: "visible", Enabled: true}, "pw-init0"); err != nil {
		t.Fatal(err)
	}
	seedCatalogOps(t, db, "resource", "query_data")
	if err := e.GrantObjectPermission("u-visible", "resource", "r-1", "query_data"); err != nil {
		t.Fatal(err)
	}

	proxy, _, err := managedproxy.New(db).Create(ctx, managedproxy.CreateRequest{
		ManagedResourceType: managedproxy.ResourceKnowledgeNetwork,
		ManagedResourceID:   "kn-hidden-proxy-grant",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.GrantObjectPermission(proxy.ProxyAccountID, "resource", "r-1", "query_data"); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ProxyGrantSource{
		ID: "source-hidden-proxy-grant", ProxyAccountID: proxy.ProxyAccountID,
		ResourceType: "resource", ResourceID: "r-1", Operation: "query_data",
		SourceType: model.ProxyGrantSourceTypeManual, SourceID: "hidden-proxy-grant",
		LifecycleStatus: model.ProxyGrantSourceStatusActive,
	}).Error; err != nil {
		t.Fatal(err)
	}

	body := listObjectGrantsBody(t, r, "?include_summary=true")
	if body.Total != 1 || len(body.Entries) != 1 || body.Entries[0].AccessorID != "u-visible" {
		t.Fatalf("flat object grants = total %d entries %+v, want only the visible user", body.Total, body.Entries)
	}
	if body.Summary == nil || body.Summary.Grants != 1 || body.Summary.Objects != 1 || body.Summary.Grantees != 1 {
		t.Fatalf("summary = %+v, want one visible user grant", body.Summary)
	}

	w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/object-grants?group_by=grantee", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("grouped grants = %d body=%s", w.Code, w.Body.String())
	}
	var grouped struct {
		Groups []struct {
			AccessorID  string `json:"accessor_id"`
			ObjectCount int64  `json:"object_count"`
		} `json:"groups"`
		Total int64 `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &grouped); err != nil {
		t.Fatal(err)
	}
	if grouped.Total != 1 || len(grouped.Groups) != 1 || grouped.Groups[0].AccessorID != "u-visible" || grouped.Groups[0].ObjectCount != 1 {
		t.Fatalf("grouped grants = %+v, want only the visible user", grouped)
	}

	w = adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/object-grants?group_by=object", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("grouped objects = %d body=%s", w.Code, w.Body.String())
	}
	var groupedObjects struct {
		Groups []struct {
			Object struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"object"`
			GranteeCount int64 `json:"grantee_count"`
		} `json:"groups"`
		Total int64 `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &groupedObjects); err != nil {
		t.Fatal(err)
	}
	if groupedObjects.Total != 1 || len(groupedObjects.Groups) != 1 ||
		groupedObjects.Groups[0].Object.Type != "resource" || groupedObjects.Groups[0].Object.ID != "r-1" ||
		groupedObjects.Groups[0].GranteeCount != 1 {
		t.Fatalf("grouped objects = %+v, want one visible user on resource/r-1", groupedObjects)
	}
}

func TestObjectGrantAllowAtomicallyAddsDirectRequirements(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	if err := users.CreateLocalUser(t.Context(), &model.User{
		ID: "required-user", Account: "required-user", Enabled: true,
	}, "pw-init0"); err != nil {
		t.Fatal(err)
	}
	seedCatalogOps(t, db, "catalog", "view_detail", "modify")
	if err := db.Model(&model.Operation{}).
		Where("resource_type_id = ? AND id = ?", "catalog", "modify").
		Update("implied_operation_ids", "view_detail").Error; err != nil {
		t.Fatal(err)
	}
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id": "required-user",
		"resource":    map[string]any{"type": "catalog", "id": "c-required"},
		"operations":  []string{"modify"},
	}); w.Code != http.StatusNoContent {
		t.Fatalf("normalized grant = %d %s", w.Code, w.Body.String())
	}
	records, err := e.PolicyRecords(authz.PolicyFilter{
		AccessorID: "required-user", Object: "catalog:c-required",
		PolicySource: authz.PolicySourceProfessionalRule,
	})
	if err != nil || len(records) != 2 {
		t.Fatalf("normalized records = %+v, %v; want modify and view_detail", records, err)
	}
	for _, operation := range []string{"modify", "view_detail"} {
		if allowed, err := e.Check("required-user", "catalog", "c-required", operation); err != nil || !allowed {
			t.Fatalf("normalized %s decision = %v, %v", operation, allowed, err)
		}
	}
}

func TestCommunityObjectGrantCompatibilityWriteIsImmediatelyEffective(t *testing.T) {
	r, e, db, _ := newAdminServer(t)
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(entitlement.ResetForTest)
	seedCatalogOps(t, db, "catalog", "view_detail", "modify")
	if err := db.Create(&model.User{ID: "community-user", Account: "community-user", Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}

	w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id": "community-user",
		"resource":    map[string]any{"type": "catalog", "id": "c-community"},
		"bundle":      authz.ActFullBusinessAccess,
	})
	if w.Code != http.StatusNoContent {
		t.Fatalf("Community grant = %d %s; want 204", w.Code, w.Body.String())
	}
	for _, operation := range []string{"view_detail", "modify", "query_data", "data_write", "resource_manage"} {
		allowed, err := e.Check("community-user", "catalog", "c-community", operation)
		if err != nil || !allowed {
			t.Fatalf("Community grant Check(%q) = %v, %v; want true", operation, allowed, err)
		}
	}
	grants := listObjectGrants(t, r, "?accessor_id=community-user&resource_type=catalog&resource_id=c-community")
	if len(grants) != 1 || len(grants[0].Operations) != 7 {
		t.Fatalf("Community grant listing = %+v; want one projected bundle grant", grants)
	}
}

func TestBundlePreviewAndLegacyRevokePreserveSiblingSource(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	if err := users.CreateLocalUser(t.Context(), &model.User{
		ID: "legacy-user", Account: "legacy-user", Enabled: true,
	}, "pw-init0"); err != nil {
		t.Fatal(err)
	}
	seedCatalogOps(t, db, "catalog", "view_detail", "modify", "delete", "query_data", "resource_manage", "task_manage")
	if err := e.GrantObjectPermission("legacy-user", "catalog", "c-legacy", "view_detail"); err != nil {
		t.Fatal(err)
	}
	legacyID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "legacy-user", Object: "catalog:c-legacy", Operation: "view_detail",
		PolicySource: authz.PolicySourceLegacy,
	})

	preview := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants/preview", map[string]any{
		"accessor_id": "legacy-user",
		"resource":    map[string]any{"type": "catalog", "id": "c-legacy"},
		"bundle":      authz.ActFullBusinessAccess,
	})
	if preview.Code != http.StatusOK || !strings.Contains(preview.Body.String(), legacyID) ||
		strings.Contains(preview.Body.String(), `"added_operations":["view_detail"`) {
		t.Fatalf("bundle preview = %d %s", preview.Code, preview.Body.String())
	}

	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id": "legacy-user",
		"resource":    map[string]any{"type": "catalog", "id": "c-legacy"},
		"bundle":      authz.ActFullBusinessAccess,
	}); w.Code != http.StatusNoContent {
		t.Fatalf("bundle grant = %d %s", w.Code, w.Body.String())
	}
	records, err := e.PolicyRecords(authz.PolicyFilter{AccessorID: "legacy-user", Object: "catalog:c-legacy"})
	if err != nil || len(records) != 2 {
		t.Fatalf("coexisting sources = %+v, %v", records, err)
	}
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/object-grants", map[string]any{
		"grant_id": legacyID,
	}); w.Code != http.StatusNoContent {
		t.Fatalf("legacy revoke = %d %s", w.Code, w.Body.String())
	}
	if allowed, err := e.Check("legacy-user", "catalog", "c-legacy", "view_detail"); err != nil || !allowed {
		t.Fatalf("bundle sibling after legacy revoke = %v, %v", allowed, err)
	}
}

func TestAdminObjectGrantDenyIsBackwardCompatible(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	if err := users.CreateLocalUser(t.Context(), &model.User{
		ID: "alice", Account: "alice-deny", Name: "Alice", Enabled: true,
	}, "pw-init0"); err != nil {
		t.Fatal(err)
	}
	seedCatalogOps(t, db, "catalog", "view_detail", "modify")
	const reader = "reader-role"
	if err := e.GrantRolePermission(reader, "catalog", "*", "view_detail"); err != nil {
		t.Fatal(err)
	}
	if err := e.AssignRole("alice", reader); err != nil {
		t.Fatal(err)
	}

	w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id": "alice",
		"resource":    map[string]any{"type": "catalog", "id": "c1"},
		"operations":  []string{"view_detail"},
		"effect":      "deny",
	})
	if w.Code != http.StatusNoContent {
		t.Fatalf("deny: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, err := e.Check("alice", "catalog", "c1", "view_detail"); err != nil || ok {
		t.Fatalf("denied check = %v, %v; want false", ok, err)
	}
	if ok, err := e.Check("alice", "catalog", "c2", "view_detail"); err != nil || !ok {
		t.Fatalf("sibling check = %v, %v; want true", ok, err)
	}
	entries := listObjectGrants(t, r, "?accessor_id=alice&resource_type=catalog&resource_id=c1")
	if len(entries) != 1 || len(entries[0].Operations) != 0 ||
		len(entries[0].DeniedOperations) != 1 || entries[0].DeniedOperations[0] != "view_detail" {
		t.Fatalf("deny-only grant listing = %+v", entries)
	}

	// A legacy request without effect still means allow and changes only allows;
	// it must not silently erase the independently managed deny exception.
	w = adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id": "alice",
		"resource":    map[string]any{"type": "catalog", "id": "c1"},
		"operations":  []string{"modify"},
	})
	if w.Code != http.StatusNoContent {
		t.Fatalf("legacy allow: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	entries = listObjectGrants(t, r, "?accessor_id=alice&resource_type=catalog&resource_id=c1")
	if len(entries) != 1 || len(entries[0].DeniedOperations) != 1 || entries[0].DeniedOperations[0] != "view_detail" {
		t.Fatalf("deny was not exposed separately: %+v", entries)
	}

	denyGrantID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "alice", Object: "catalog:c1", Operation: "view_detail",
		Effect: authz.EffectDeny, PolicySource: authz.PolicySourceProfessionalRule,
		AuthoritySource: authz.AuthoritySourceAdminAuthz,
	})
	w = adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/object-grants", map[string]any{"grant_id": denyGrantID})
	if w.Code != http.StatusNoContent {
		t.Fatalf("remove deny: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, err := e.Check("alice", "catalog", "c1", "view_detail"); err != nil || !ok {
		t.Fatalf("role allow was not restored after removing deny: %v, %v", ok, err)
	}
}

func TestObjectGrantsValidation(t *testing.T) {
	r, _, db, users := newAdminServer(t)
	ctx := t.Context()
	if err := users.CreateLocalUser(ctx, &model.User{ID: "u-1", Account: "alice", Enabled: true}, "pw-init0"); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Department{ID: "dep-1", Name: "Data"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Role{ID: "role-1", Name: "Readers", Source: "custom"}).Error; err != nil {
		t.Fatal(err)
	}
	seedCatalogOps(t, db, "catalog", "view_detail")

	cases := []struct {
		name string
		body map[string]any
	}{
		{"department grantee", map[string]any{"accessor_id": "dep-1", "resource": map[string]any{"type": "catalog", "id": "c1"}, "operations": []string{"view_detail"}}},
		{"role grantee", map[string]any{"accessor_id": "role-1", "resource": map[string]any{"type": "catalog", "id": "c1"}, "operations": []string{"view_detail"}}},
		{"unknown user", map[string]any{"accessor_id": "ghost", "resource": map[string]any{"type": "catalog", "id": "c1"}, "operations": []string{"view_detail"}}},
		{"wildcard id", map[string]any{"accessor_id": "u-1", "resource": map[string]any{"type": "catalog", "id": "*"}, "operations": []string{"view_detail"}}},
		{"unknown type", map[string]any{"accessor_id": "u-1", "resource": map[string]any{"type": "nope", "id": "c1"}, "operations": []string{"view_detail"}}},
		{"unknown op", map[string]any{"accessor_id": "u-1", "resource": map[string]any{"type": "catalog", "id": "c1"}, "operations": []string{"bogus"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", tc.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("want 400, got %d (%s)", w.Code, w.Body.String())
			}
		})
	}
}

// Role-subject and type-wide grants must not surface on the user object-grant
// listing (that surface is users-on-concrete-objects only).
func TestObjectGrantsExcludesRolesAndWildcards(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	ctx := t.Context()
	if err := users.CreateLocalUser(ctx, &model.User{ID: "u-1", Account: "alice", Enabled: true}, "pw-init0"); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Role{ID: "role-x", Name: "x", Source: "custom"}).Error; err != nil {
		t.Fatal(err)
	}
	// a concrete grant to a ROLE (should be excluded)
	_ = e.GrantRolePermission("role-x", "catalog", "c9", "view_detail")
	roleGrantID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "role-x", Object: "catalog:c9", Operation: "view_detail",
		PolicySource: authz.PolicySourceRolePermission,
	})
	// a type-wide grant to the user (id "*", should be excluded)
	_ = e.GrantRolePermission("u-1", "catalog", "*", "view_detail")
	// a concrete grant to the USER (should be included)
	_ = e.GrantObjectPermission("u-1", "catalog", "c1", "view_detail")

	entries := listObjectGrants(t, r, "")
	if len(entries) != 1 || entries[0].AccessorID != "u-1" || entries[0].Resource.ID != "c1" {
		t.Fatalf("listing must contain only the user concrete grant, got %+v", entries)
	}
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/object-grants", map[string]any{
		"grant_id": roleGrantID,
	}); w.Code != http.StatusForbidden {
		t.Fatalf("generic role revoke = %d %s; want dedicated role API", w.Code, w.Body.String())
	}
	if allowed, err := e.Check("role-x", "catalog", "c9", "view_detail"); err != nil || !allowed {
		t.Fatalf("generic object route removed a role permission: allowed=%v err=%v", allowed, err)
	}
}

func TestObjectGrantsPaginationAndSearch(t *testing.T) {
	r, _, db, users := newAdminServer(t)
	ctx := t.Context()
	for _, u := range []model.User{
		{ID: "u-1", Account: "alice", Name: "Alice", Enabled: true},
		{ID: "u-2", Account: "bob", Name: "Bob", Enabled: true},
	} {
		if err := users.CreateLocalUser(ctx, &u, "pw-init0"); err != nil {
			t.Fatal(err)
		}
	}
	seedCatalogOps(t, db, "catalog", "view_detail", "modify")

	grant := func(accessorID, id string) {
		t.Helper()
		w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
			"accessor_id": accessorID,
			"resource":    map[string]any{"type": "catalog", "id": id},
			"operations":  []string{"view_detail"},
		})
		if w.Code != http.StatusNoContent {
			t.Fatalf("grant %s/%s: want 204, got %d (%s)", accessorID, id, w.Code, w.Body.String())
		}
	}
	grant("u-1", "c1")
	grant("u-1", "c2")
	grant("u-2", "c3")

	body := listObjectGrantsBody(t, r, "?limit=1&offset=0&include_summary=true")
	if body.Total != 3 || len(body.Entries) != 1 {
		t.Fatalf("pagination page 1: total=%d entries=%d", body.Total, len(body.Entries))
	}
	if body.Summary == nil || body.Summary.Grants != 3 || body.Summary.Objects != 3 || body.Summary.Grantees != 2 {
		t.Fatalf("unexpected summary: %+v", body.Summary)
	}
	body = listObjectGrantsBody(t, r, "?limit=1&offset=2")
	if body.Total != 3 || len(body.Entries) != 1 {
		t.Fatalf("pagination page 3: total=%d entries=%d", body.Total, len(body.Entries))
	}

	if got := listObjectGrants(t, r, "?search=alice"); len(got) != 2 {
		t.Fatalf("search by user: %+v", got)
	}
	if got := listObjectGrants(t, r, "?search=c3"); len(got) != 1 || got[0].Resource.ID != "c3" {
		t.Fatalf("search by resource id: %+v", got)
	}
	if got := listObjectGrants(t, r, "?obj_type=catalog&obj_id=c1"); len(got) != 1 {
		t.Fatalf("obj_* aliases: %+v", got)
	}
}

func TestObjectGrantsGroupedViews(t *testing.T) {
	r, _, db, users := newAdminServer(t)
	ctx := t.Context()
	for _, u := range []model.User{
		{ID: "u-1", Account: "alice", Name: "Alice", Enabled: true},
		{ID: "u-2", Account: "bob", Name: "Bob", Enabled: true},
	} {
		if err := users.CreateLocalUser(ctx, &u, "pw-init0"); err != nil {
			t.Fatal(err)
		}
	}
	seedCatalogOps(t, db, "catalog", "view_detail", "modify")

	grant := func(accessorID, id string, ops ...string) {
		t.Helper()
		w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
			"accessor_id": accessorID,
			"resource":    map[string]any{"type": "catalog", "id": id},
			"operations":  ops,
		})
		if w.Code != http.StatusNoContent {
			t.Fatalf("grant %s/%s: %d (%s)", accessorID, id, w.Code, w.Body.String())
		}
	}
	// c1: granted to both u-1 and u-2; c2: only u-1.
	grant("u-1", "c1", "view_detail", "modify")
	grant("u-2", "c1", "view_detail")
	grant("u-1", "c2", "view_detail")

	decode := func(query string) struct {
		Groups []map[string]any `json:"groups"`
		Total  int              `json:"total"`
	} {
		t.Helper()
		w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/object-grants"+query, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("grouped list %s: %d (%s)", query, w.Code, w.Body.String())
		}
		var body struct {
			Groups []map[string]any `json:"groups"`
			Total  int              `json:"total"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return body
	}

	// group_by=object: 2 distinct objects (c1, c2); c1 has 2 grantees, c2 has 1.
	byObj := decode("?group_by=object")
	if byObj.Total != 2 || len(byObj.Groups) != 2 {
		t.Fatalf("group_by=object: total=%d groups=%d", byObj.Total, len(byObj.Groups))
	}
	for _, g := range byObj.Groups {
		obj := g["object"].(map[string]any)
		want := 1.0
		if obj["id"] == "c1" {
			want = 2.0
		}
		if g["grantee_count"].(float64) != want {
			t.Fatalf("object %v grantee_count = %v, want %v", obj["id"], g["grantee_count"], want)
		}
	}

	// group_by=grantee: 2 distinct grantees; u-1 on 2 objects, u-2 on 1.
	byGrantee := decode("?group_by=grantee")
	if byGrantee.Total != 2 || len(byGrantee.Groups) != 2 {
		t.Fatalf("group_by=grantee: total=%d groups=%d", byGrantee.Total, len(byGrantee.Groups))
	}
	for _, g := range byGrantee.Groups {
		want := 1.0
		if g["accessor_id"] == "u-1" {
			want = 2.0
		}
		if g["object_count"].(float64) != want {
			t.Fatalf("grantee %v object_count = %v, want %v", g["accessor_id"], g["object_count"], want)
		}
	}

	// grouped pagination: 1 object per page, total still 2.
	page := decode("?group_by=object&limit=1&offset=0")
	if page.Total != 2 || len(page.Groups) != 1 {
		t.Fatalf("grouped pagination: total=%d groups=%d", page.Total, len(page.Groups))
	}
}

// ownerGrantFixture builds the situation the owner path exists for: a builder
// who created a knowledge network (and therefore holds the Community business
// bundle plus a separate system-derived authorize grant) but holds no
// admin-authz permission at all.
func ownerGrantFixture(t *testing.T) (*gin.Engine, *authz.Enforcer) {
	r, e, _ := ownerGrantFixtureWithDB(t)
	return r, e
}

func ownerGrantFixtureWithDB(t *testing.T) (*gin.Engine, *authz.Enforcer, *gorm.DB) {
	t.Helper()
	r, e, db, users := newAdminServer(t)
	ctx := t.Context()
	for _, u := range []struct {
		id, account string
		enabled     bool
	}{
		{"u-owner", "builder", true},
		{"u-mate", "teammate", true},
		{"u-stranger", "stranger", true},
		{"u-disabled", "disabled", false},
	} {
		if err := users.CreateLocalUser(ctx, &model.User{ID: u.id, Account: u.account, Name: u.account, Enabled: u.enabled}, "pw-init0"); err != nil {
			t.Fatal(err)
		}
	}
	// Create is registered for the type but deliberately not granted on the
	// instance, so a test can ask for an operation that is valid yet unheld.
	seedCatalogOps(t, db, "knowledge_network",
		"view_detail", "create", "modify", "delete", "query_data", "authorize", "task_manage")
	if err := db.Model(&model.Operation{}).
		Where("resource_type_id = ? AND id = ?", "knowledge_network", "authorize").
		Update("implied_operation_ids", "view_detail").Error; err != nil {
		t.Fatal(err)
	}
	// The new-resource contract keeps business access and management authority
	// in independently managed sources.
	if err := e.GrantCommunityBundle("u-owner", "knowledge_network", "kn-mine",
		authz.AuthoritySourceSystem); err != nil {
		t.Fatal(err)
	}
	if err := e.GrantSystemObjectPermission("u-owner", "knowledge_network", "kn-mine", "authorize"); err != nil {
		t.Fatal(err)
	}
	return r, e, db
}

// The regression: the creator of a knowledge network can share it, without any
// admin-authz permission. Before, opAuthorize was written on create and then
// never consulted, so this was a flat 403 (bkn-studio#478).
func TestObjectGrantsOwnerMayShareOwnObject(t *testing.T) {
	r, e := ownerGrantFixture(t)

	w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"view_detail", "query_data"},
	}, "u-owner")
	if w.Code != http.StatusNoContent {
		t.Fatalf("owner share: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "view_detail"); !ok {
		t.Error("shared grant did not take effect at enforce time")
	}

	// POST is replacement, not merge.
	w = tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"view_detail"},
	}, "u-owner")
	if w.Code != http.StatusNoContent {
		t.Fatalf("owner replacement share: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "query_data"); ok {
		t.Error("replacement share retained an omitted operation")
	}

	// And can take it back.
	grantID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "u-mate", Object: "knowledge_network:kn-mine", Operation: "view_detail",
		PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceOwnerDelegate,
	})
	w = tokReq(t, r, http.MethodDelete, "/api/safe/v1/me/object-grants", map[string]any{
		"grant_id": grantID,
	}, "u-owner")
	if w.Code != http.StatusNoContent {
		t.Fatalf("owner revoke: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "view_detail"); ok {
		t.Error("owner revoke did not remove the grant")
	}
	// After the source row is gone, a delegated caller cannot prove that the
	// opaque id belonged to an object it manages. Only platform administrators
	// receive idempotent success for an already-absent id.
	w = tokReq(t, r, http.MethodDelete, "/api/safe/v1/me/object-grants", map[string]any{
		"grant_id": grantID,
	}, "u-owner")
	if w.Code != http.StatusForbidden {
		t.Fatalf("repeat owner revoke: want 403, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestObjectGrantsOwnerBatchRevokeIsAllOrNothing(t *testing.T) {
	r, e, db := ownerGrantFixtureWithDB(t)
	if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"view_detail", "modify"},
	}, "u-owner"); w.Code != http.StatusNoContent {
		t.Fatalf("owner share = %d %s; want 204", w.Code, w.Body.String())
	}
	ownerViewID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "u-mate", Object: "knowledge_network:kn-mine", Operation: "view_detail",
		PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceOwnerDelegate,
		CreatedBy: "u-owner",
	})
	ownerModifyID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "u-mate", Object: "knowledge_network:kn-mine", Operation: "modify",
		PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceOwnerDelegate,
		CreatedBy: "u-owner",
	})
	if err := e.GrantProfessionalObjectPermission("u-mate", "knowledge_network", "kn-mine",
		"task_manage", authz.EffectAllow, authz.AuthoritySourceAdminAuthz); err != nil {
		t.Fatal(err)
	}
	adminID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "u-mate", Object: "knowledge_network:kn-mine", Operation: "task_manage",
		PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceAdminAuthz,
	})

	// A foreign source in the request rejects the entire operation. In
	// particular, the owner-managed record preceding it must remain intact.
	w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants/revoke", map[string]any{
		"grant_ids": []string{ownerViewID, adminID},
	}, "u-owner")
	if w.Code != http.StatusForbidden {
		t.Fatalf("mixed-owner batch revoke = %d %s; want 403", w.Code, w.Body.String())
	}
	if ok, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "view_detail"); !ok {
		t.Fatal("rejected batch partially removed the owner source")
	}

	clearAuditLog(t, db)
	w = tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants/revoke", map[string]any{
		"grant_ids": []string{ownerViewID, ownerModifyID},
	}, "u-owner")
	if w.Code != http.StatusNoContent {
		t.Fatalf("owner batch revoke = %d %s; want 204", w.Code, w.Body.String())
	}
	rows := objectGrantRevokeAuditRows(t, db, w.Header().Get("x-request-id"))
	if len(rows) != 1 {
		t.Fatalf("owner batch revoke audit rows = %d, want 1", len(rows))
	}
	outcome := objectGrantRevokeAuditOutcome(t, rows[0])
	grantIDsValue, _ := outcome["grant_ids"].([]any)
	if !strings.Contains(rows[0].TargetName, "authorization for") || outcome["grant_count"] != float64(2) || outcome["removed_count"] != float64(2) || len(grantIDsValue) != 2 || outcome["grant_ids_truncated"] != false {
		t.Fatalf("owner batch revoke audit fact = %+v outcome=%v", rows[0], outcome)
	}
	if ok, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "view_detail"); ok {
		t.Fatal("successful batch retained view_detail")
	}
	if ok, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "modify"); ok {
		t.Fatal("successful batch retained modify")
	}
	if ok, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "task_manage"); !ok {
		t.Fatal("owner batch removed the administrator source")
	}
}

func TestObjectGrantsMixedBatchRevokeDoesNotMislabelFirstTarget(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	for _, user := range []model.User{
		{ID: "u-one", Account: "one", Name: "User One", Enabled: true},
		{ID: "u-two", Account: "two", Name: "User Two", Enabled: true},
	} {
		if err := users.CreateLocalUser(t.Context(), &user, "pw-init0"); err != nil {
			t.Fatal(err)
		}
	}
	seedCatalogOps(t, db, "knowledge_network", "view_detail")
	for _, accessorID := range []string{"u-one", "u-two"} {
		if err := e.GrantProfessionalObjectPermission(accessorID, "knowledge_network", "kn-mine",
			"view_detail", authz.EffectAllow, authz.AuthoritySourceAdminAuthz); err != nil {
			t.Fatal(err)
		}
	}
	grantIDs := make([]string, 0, 2)
	for _, accessorID := range []string{"u-one", "u-two"} {
		grantIDs = append(grantIDs, oneGrantID(t, e, authz.PolicyFilter{
			AccessorID: accessorID, Object: "knowledge_network:kn-mine", Operation: "view_detail",
			PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceAdminAuthz,
		}))
	}

	clearAuditLog(t, db)
	w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants/revoke", map[string]any{
		"grant_ids": grantIDs,
	})
	if w.Code != http.StatusNoContent {
		t.Fatalf("mixed batch revoke = %d %s; want 204", w.Code, w.Body.String())
	}
	rows := objectGrantRevokeAuditRows(t, db, w.Header().Get("x-request-id"))
	if len(rows) != 1 {
		t.Fatalf("mixed batch audit rows = %d, want 1", len(rows))
	}
	if rows[0].TargetName != "2 object grants across multiple subjects or resources" {
		t.Fatalf("mixed batch target name = %q", rows[0].TargetName)
	}
}

func TestObjectGrantsLargeBatchRevokeCreatesOneAuditFact(t *testing.T) {
	r, e, db := ownerGrantFixtureWithDB(t)
	operations := make([]string, 0, 20)
	for i := 0; i < cap(operations); i++ {
		operations = append(operations, fmt.Sprintf("batch_op_%02d", i))
	}
	if err := e.SetProfessionalObjectPermissionsBy("u-mate", "knowledge_network", "kn-mine",
		operations, authz.EffectAllow, authz.AuthoritySourceOwnerDelegate, "u-owner"); err != nil {
		t.Fatal(err)
	}
	records, err := e.PolicyRecords(authz.PolicyFilter{
		AccessorID: "u-mate", Object: "knowledge_network:kn-mine", Effect: authz.EffectAllow,
		PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceOwnerDelegate,
		CreatedBy: "u-owner",
	})
	if err != nil || len(records) != len(operations) {
		t.Fatalf("batch source records = %d err=%v, want %d", len(records), err, len(operations))
	}
	grantIDs := make([]string, 0, len(records))
	for _, record := range records {
		grantIDs = append(grantIDs, record.GrantID)
	}

	clearAuditLog(t, db)
	w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants/revoke",
		map[string]any{"grant_ids": grantIDs}, "u-owner")
	if w.Code != http.StatusNoContent {
		t.Fatalf("large owner batch revoke = %d %s; want 204", w.Code, w.Body.String())
	}
	rows := objectGrantRevokeAuditRows(t, db, w.Header().Get("x-request-id"))
	if len(rows) != 1 {
		t.Fatalf("large batch audit rows = %d, want 1", len(rows))
	}
	outcome := objectGrantRevokeAuditOutcome(t, rows[0])
	grantIDsValue, _ := outcome["grant_ids"].([]any)
	if !strings.Contains(rows[0].TargetName, "authorization for") || outcome["grant_count"] != float64(20) || outcome["removed_count"] != float64(20) || len(grantIDsValue) != 12 || outcome["grant_ids_truncated"] != true {
		t.Fatalf("large batch audit fact = %+v outcome=%v", rows[0], outcome)
	}
	remaining, err := e.PolicyRecords(authz.PolicyFilter{
		AccessorID: "u-mate", Object: "knowledge_network:kn-mine",
		PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceOwnerDelegate,
		CreatedBy: "u-owner",
	})
	if err != nil || len(remaining) != 0 {
		t.Fatalf("large batch remaining records = %d err=%v, want none", len(remaining), err)
	}
}

func objectGrantRevokeAuditRows(t *testing.T, db *gorm.DB, requestID string) []model.AuditLog {
	t.Helper()
	var rows []model.AuditLog
	if err := db.Where("request_id = ?", requestID).Order("seq ASC").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func objectGrantRevokeAuditOutcome(t *testing.T, row model.AuditLog) map[string]any {
	t.Helper()
	if len(row.Detail) > maxAuditDetail || !json.Valid([]byte(row.Detail)) {
		t.Fatalf("audit detail is not valid bounded JSON (%d bytes): %s", len(row.Detail), row.Detail)
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(row.Detail), &detail); err != nil {
		t.Fatal(err)
	}
	outcome, ok := detail["_outcome"].(map[string]any)
	if !ok {
		t.Fatalf("audit detail has no outcome: %s", row.Detail)
	}
	return outcome
}

func TestObjectGrantsUseKnowledgeNetworkAsChildAuthorizationRoot(t *testing.T) {
	r, e, db := ownerGrantFixtureWithDB(t)
	if err := db.Create(&model.ResourceType{
		ID: "object_type", Name: "object_type", ParentTypeID: "knowledge_network",
	}).Error; err != nil {
		t.Fatal(err)
	}
	seedCatalogOps(t, db, "object_type", "view_detail", "modify", "delete", "query_data", "authorize")
	if err := db.Model(&model.Operation{}).
		Where("resource_type_id = ? AND id = ?", "object_type", "view_detail").
		Update("parent_operation_id", "view_detail").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResourceParent{
		ResourceTypeID: "object_type", ResourceID: "kn-mine/order",
		ParentTypeID: "knowledge_network", ParentID: "kn-mine",
	}).Error; err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"view_detail", "modify", "query_data"} {
		if err := e.GrantObjectPermission("u-owner", "object_type", "kn-mine/order", operation); err != nil {
			t.Fatal(err)
		}
	}

	w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "object_type", "id": "kn-mine/order"},
		"operations":  []string{"modify"},
	}, "u-owner")
	if w.Code != http.StatusNoContent {
		t.Fatalf("child grant via KN authorize = %d %s", w.Code, w.Body.String())
	}
	if allowed, _ := e.Check("u-mate", "object_type", "kn-mine/order", "modify"); !allowed {
		t.Fatal("child grant did not become effective")
	}
	if err := e.GrantProfessionalObjectPermission("u-mate", "knowledge_network", "kn-mine", "query_data",
		authz.EffectDeny, authz.AuthoritySourceAdminAuthz); err != nil {
		t.Fatal(err)
	}
	if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "object_type", "id": "kn-mine/order"},
		"operations":  []string{"query_data"},
	}, "u-owner"); w.Code != http.StatusNoContent {
		t.Fatalf("owner child allow over parent admin deny = %d %s; want 204", w.Code, w.Body.String())
	}
	if allowed, err := e.Check("u-mate", "object_type", "kn-mine/order", "query_data"); err != nil || !allowed {
		t.Fatalf("specific child allow did not override parent deny: allowed=%v err=%v", allowed, err)
	}

	if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "object_type", "id": "kn-mine/order"},
		"operations":  []string{"query_data"},
		"effect":      authz.EffectDeny,
	}, "u-owner"); w.Code != http.StatusNoContent {
		t.Fatalf("delegated child deny = %d %s; want 204", w.Code, w.Body.String())
	}
	if allowed, err := e.Check("u-mate", "object_type", "kn-mine/order", "query_data"); err != nil || allowed {
		t.Fatalf("delegated child deny did not take effect: allowed=%v err=%v", allowed, err)
	}
	denyID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "u-mate", Object: "object_type:kn-mine/order",
		Operation: "query_data", Effect: authz.EffectDeny,
	})
	if w := tokReq(t, r, http.MethodDelete, "/api/safe/v1/me/object-grants", map[string]any{
		"grant_id": denyID,
	}, "u-owner"); w.Code != http.StatusNoContent {
		t.Fatalf("delegated child deny revoke = %d %s; want 204", w.Code, w.Body.String())
	}
	if allowed, err := e.Check("u-mate", "object_type", "kn-mine/order", "query_data"); err != nil || !allowed {
		t.Fatalf("separate allow was not restored: allowed=%v err=%v", allowed, err)
	}

	if err := db.Create(&model.ResourceParent{
		ResourceTypeID: "object_type", ResourceID: "kn-mine/hidden",
		ParentTypeID: "knowledge_network", ParentID: "kn-mine",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.DenyObjectPermission("u-owner", "object_type", "kn-mine/hidden", "view_detail"); err != nil {
		t.Fatal(err)
	}
	if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "object_type", "id": "kn-mine/hidden"},
		"operations":  []string{"query_data"},
	}, "u-owner"); w.Code != http.StatusForbidden {
		t.Fatalf("grant on invisible child = %d %s; want 403", w.Code, w.Body.String())
	}
	if w := tokReq(t, r, http.MethodGet,
		"/api/safe/v1/me/object-grants?resource_type=object_type&resource_id=kn-mine/hidden",
		nil, "u-owner"); w.Code != http.StatusForbidden {
		t.Fatalf("read grants on invisible child = %d %s; want 403", w.Code, w.Body.String())
	}
	if err := db.Model(&model.Operation{}).
		Where("resource_type_id = ? AND id = ?", "object_type", "modify").
		Update("implied_operation_ids", "delete").Error; err != nil {
		t.Fatal(err)
	}
	if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "object_type", "id": "kn-mine/order"},
		"operations":  []string{"modify"},
	}, "u-owner"); w.Code != http.StatusForbidden {
		t.Fatalf("grant with an unheld runtime requirement = %d %s; want 403", w.Code, w.Body.String())
	}

	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "object_type", "id": "kn-mine/order"},
		"operations":  []string{"authorize"},
	}); w.Code != http.StatusForbidden {
		t.Fatalf("BKN child authorize = %d %s; want 403", w.Code, w.Body.String())
	}
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"authorize"},
	}); w.Code != http.StatusNoContent {
		t.Fatalf("platform-managed root authorize = %d %s; want 204", w.Code, w.Body.String())
	}
}

func TestObjectGrantsDelegatedDenyKeepsOperatorView(t *testing.T) {
	r, e, db := ownerGrantFixtureWithDB(t)
	for _, roleID := range []string{"owner-role", "parent-role"} {
		if err := db.Create(&model.Role{ID: roleID, Name: roleID, Source: model.RoleSourceCustom}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := e.AssignRole("u-owner", "owner-role"); err != nil {
		t.Fatal(err)
	}
	if err := e.AssignRole("owner-role", "parent-role"); err != nil {
		t.Fatal(err)
	}
	for _, subject := range []struct{ id, kind string }{
		{"u-owner", "user"}, {"owner-role", "role"}, {"parent-role", "role"},
	} {
		t.Run(subject.id, func(t *testing.T) {
			w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
				"accessor_id": subject.id, "accessor_type": subject.kind,
				"resource":   map[string]any{"type": "knowledge_network", "id": "kn-mine"},
				"operations": []string{"view_detail"}, "effect": authz.EffectDeny,
			}, "u-owner")
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "delegated_self_view_deny") {
				t.Fatalf("self view deny = %d %s; want a lockout-specific 403", w.Code, w.Body.String())
			}
			if ok, err := e.Check("u-owner", "knowledge_network", "kn-mine", "view_detail"); err != nil || !ok {
				t.Fatalf("operator lost view: allowed=%v err=%v", ok, err)
			}
		})
	}
}

func TestObjectGrantsOwnerCannotRemoveAdminDeny(t *testing.T) {
	r, e, _ := ownerGrantFixtureWithDB(t)
	const readerRole = "kn-reader"
	if err := e.GrantRolePermission(readerRole, "knowledge_network", "*", "view_detail"); err != nil {
		t.Fatal(err)
	}
	if err := e.AssignRole("u-mate", readerRole); err != nil {
		t.Fatal(err)
	}
	if err := e.DenyObjectPermission("u-mate", "knowledge_network", "kn-mine", "view_detail"); err != nil {
		t.Fatal(err)
	}

	denyGrantID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "u-mate", Object: "knowledge_network:kn-mine",
		Operation: "view_detail", Effect: authz.EffectDeny,
	})
	// A delegated owner cannot revoke an administrator/legacy source by naming
	// its stable identity.
	w := tokReq(t, r, http.MethodDelete, "/api/safe/v1/me/object-grants", map[string]any{
		"grant_id": denyGrantID,
	}, "u-owner")
	if w.Code != http.StatusForbidden {
		t.Fatalf("legacy owner revoke: want 403, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, err := e.Check("u-mate", "knowledge_network", "kn-mine", "view_detail"); err != nil || ok {
		t.Fatalf("owner revoke removed admin deny: allowed=%v err=%v", ok, err)
	}

	w = tokReq(t, r, http.MethodDelete, "/api/safe/v1/me/object-grants", map[string]any{
		"grant_id": denyGrantID,
	}, "u-owner")
	if w.Code != http.StatusForbidden {
		t.Fatalf("owner remove deny: want 403, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestObjectGrantsDisabledOwnerCannotWrite(t *testing.T) {
	r, e, db := ownerGrantFixtureWithDB(t)
	if err := db.Model(&model.User{}).Where("id = ?", "u-owner").Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}

	w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"view_detail", "query_data"},
	}, "u-owner")
	if w.Code != http.StatusForbidden {
		t.Fatalf("disabled owner share: want 403, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "view_detail"); ok {
		t.Error("disabled owner wrote a grant")
	}
}

// The two limits on a delegate, and the boundary of what it owns.
func TestObjectGrantsOwnerLimits(t *testing.T) {
	r, e, db := ownerGrantFixtureWithDB(t)
	// A second network the owner did NOT create.
	if err := e.GrantObjectPermission("u-stranger", "knowledge_network", "kn-theirs", "view_detail"); err != nil {
		t.Fatal(err)
	}

	seedCatalogOps(t, db, "catalog", "view_detail", "authorize")
	for _, op := range []string{"view_detail", "authorize"} {
		if err := e.GrantObjectPermission("u-owner", "catalog", "catalog-mine", op); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name string
		body map[string]any
	}{
		{
			// The chain stops at one: a delegate cannot mint another delegate.
			"cannot pass authorize on",
			map[string]any{
				"accessor_id": "u-mate",
				"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
				"operations":  []string{"view_detail", "authorize"},
			},
		},
		{
			// create is registered for the type but the owner does not hold
			// it, so it cannot be handed out.
			"cannot grant an op it does not hold",
			map[string]any{
				"accessor_id": "u-mate",
				"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
				"operations":  []string{"view_detail", "create"},
			},
		},
		{
			// Ownership is per object, not per type.
			"cannot reach another owner's object",
			map[string]any{
				"accessor_id": "u-mate",
				"resource":    map[string]any{"type": "knowledge_network", "id": "kn-theirs"},
				"operations":  []string{"view_detail"},
			},
		},
		{
			"cannot deny an operation it does not hold",
			map[string]any{
				"accessor_id": "u-mate",
				"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
				"operations":  []string{"create"},
				"effect":      authz.EffectDeny,
			},
		},
		{
			"cannot deny outside the knowledge network domain",
			map[string]any{
				"accessor_id": "u-mate",
				"resource":    map[string]any{"type": "catalog", "id": "catalog-mine"},
				"operations":  []string{"view_detail"},
				"effect":      authz.EffectDeny,
			},
		},
		{
			"cannot change protected bundle source",
			map[string]any{
				"accessor_id": "u-mate",
				"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
				"bundle":      authz.ActFullBusinessAccess,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", tc.body, "u-owner"); w.Code != http.StatusForbidden {
				t.Fatalf("want 403, got %d (%s)", w.Code, w.Body.String())
			}
		})
	}
	if ok, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "view_detail"); ok {
		t.Error("a rejected request must not write a partial grant")
	}

	// Disabled accounts are not valid grant targets and no policy is written.
	if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-disabled",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"view_detail"},
	}, "u-owner"); w.Code != http.StatusBadRequest {
		t.Fatalf("disabled grantee: want 400, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, _ := e.Check("u-disabled", "knowledge_network", "kn-mine", "view_detail"); ok {
		t.Error("a disabled grantee received a policy")
	}

	// Someone with no stake in the object gets nothing.
	if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"view_detail"},
	}, "u-stranger"); w.Code != http.StatusForbidden {
		t.Fatalf("non-owner: want 403, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestObjectGrantsAuthorizeRevocationRemovesSharingAuthority(t *testing.T) {
	r, e := ownerGrantFixture(t)
	if _, err := e.RemoveAccessorResourcePolicies("u-owner", "knowledge_network", "kn-mine"); err != nil {
		t.Fatal(err)
	}

	w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"view_detail"},
	}, "u-owner")
	if w.Code != http.StatusForbidden {
		t.Fatalf("sharing after authorize revocation: want 403, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestObjectGrantsDelegatedGrantSurvivesGrantorRevocation(t *testing.T) {
	r, e, _ := ownerGrantFixtureWithDB(t)
	if err := e.GrantProfessionalObjectPermission("u-stranger", "knowledge_network", "kn-mine",
		"view_detail", authz.EffectAllow, authz.AuthoritySourceAdminAuthz); err != nil {
		t.Fatal(err)
	}
	if err := e.GrantProfessionalObjectPermission("u-stranger", "knowledge_network", "kn-mine",
		"authorize", authz.EffectAllow, authz.AuthoritySourceAdminAuthz); err != nil {
		t.Fatal(err)
	}
	if err := e.GrantProfessionalObjectPermission("u-stranger", "knowledge_network", "kn-mine",
		"modify", authz.EffectAllow, authz.AuthoritySourceAdminAuthz); err != nil {
		t.Fatal(err)
	}

	// B (u-stranger) creates a durable object grant for C (u-mate).
	w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"view_detail", "modify"},
	}, "u-stranger")
	if w.Code != http.StatusNoContent {
		t.Fatalf("delegated grant: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	// A second delegate's same-operation source is independent. B cannot remove
	// it merely because both sources grant C access to the same object.
	w = tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"view_detail"},
	}, "u-owner")
	if w.Code != http.StatusNoContent {
		t.Fatalf("second delegated grant: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	ownerGrantID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "u-mate", Object: "knowledge_network:kn-mine", Operation: "view_detail",
		PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceOwnerDelegate,
		CreatedBy: "u-owner",
	})
	w = tokReq(t, r, http.MethodDelete, "/api/safe/v1/me/object-grants", map[string]any{
		"grant_id": ownerGrantID,
	}, "u-stranger")
	if w.Code != http.StatusForbidden {
		t.Fatalf("B deleting another delegate source: want 403, got %d (%s)", w.Code, w.Body.String())
	}

	records, err := e.PolicyRecords(authz.PolicyFilter{
		AccessorID: "u-mate", Object: "knowledge_network:kn-mine",
		PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceOwnerDelegate,
		CreatedBy: "u-stranger",
	})
	if err != nil || len(records) != 2 {
		t.Fatalf("delegated records = %+v, %v; want two records created by B", records, err)
	}

	// Revoking B's own object grants prevents future delegation only. C's
	// previously issued, independently persisted grants stay effective.
	grantorRecords, err := e.PolicyRecords(authz.PolicyFilter{
		AccessorID: "u-stranger", Object: "knowledge_network:kn-mine",
		PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceAdminAuthz,
	})
	if err != nil || len(grantorRecords) != 3 {
		t.Fatalf("B grant records = %+v, %v; want three records", grantorRecords, err)
	}
	for _, record := range grantorRecords {
		if _, err := e.RevokePolicy(record.GrantID); err != nil {
			t.Fatal(err)
		}
	}
	if ok, _ := e.Check("u-stranger", "knowledge_network", "kn-mine", "authorize"); ok {
		t.Fatal("B retained authorize after revocation")
	}
	if ok, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "view_detail"); !ok {
		t.Fatal("C lost its durable delegated view permission")
	}
	if ok, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "modify"); !ok {
		t.Fatal("C lost its durable delegated modify permission")
	}

	entries := listObjectGrants(t, r, "?accessor_id=u-mate")
	grantorSourceCount := 0
	if len(entries) == 1 {
		for _, grant := range entries[0].Grants {
			if grant.CreatedBy == "u-stranger" {
				grantorSourceCount++
			}
		}
	}
	if len(entries) != 1 || len(entries[0].Grants) != 3 || grantorSourceCount != 2 {
		t.Fatalf("grant listing lost B provenance: %+v", entries)
	}
}

// A role holding type-wide authorize may delegate any instance of that type.
// This existing non-creator path remains restricted by the same two limits.
func TestObjectGrantsTypeWideAuthorize(t *testing.T) {
	r, e := ownerGrantFixture(t)
	if err := e.GrantRolePermission("role-builder", "knowledge_network", "*", "authorize"); err != nil {
		t.Fatal(err)
	}
	if err := e.GrantRolePermission("role-builder", "knowledge_network", "*", "view_detail"); err != nil {
		t.Fatal(err)
	}
	if err := e.AssignRole("u-stranger", "role-builder"); err != nil {
		t.Fatal(err)
	}

	if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"view_detail"},
	}, "u-stranger"); w.Code != http.StatusNoContent {
		t.Fatalf("type-wide authorize holder: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	// modify is not in the role grant, so it cannot be passed on.
	if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"modify"},
	}, "u-stranger"); w.Code != http.StatusForbidden {
		t.Fatalf("op it does not hold: want 403, got %d (%s)", w.Code, w.Body.String())
	}
}

// The self-service read follows the write authority: an owner sees who already
// holds their own network, and nothing else. It is per object by construction —
// there is no way to widen it into a platform view.
func TestObjectGrantsOwnerPolicyRead(t *testing.T) {
	r, _ := ownerGrantFixture(t)
	const base = "/api/safe/v1/me/object-grants?resource_type=knowledge_network"

	if w := tokReq(t, r, http.MethodGet, base+"&resource_id=kn-mine", nil, "u-owner"); w.Code != http.StatusOK {
		t.Fatalf("owner reading its own object: want 200, got %d (%s)", w.Code, w.Body.String())
	}
	if w := tokReq(t, r, http.MethodGet, base+"&resource_id=kn-theirs", nil, "u-owner"); w.Code != http.StatusForbidden {
		t.Fatalf("owner reading another object: want 403, got %d", w.Code)
	}
	// No id at all is rejected as a malformed request rather than answered as a
	// type-wide read — the endpoint has no type-wide mode to fall into.
	if w := tokReq(t, r, http.MethodGet, base, nil, "u-owner"); w.Code != http.StatusBadRequest {
		t.Fatalf("owner reading the whole type: want 400, got %d (%s)", w.Code, w.Body.String())
	}
	// The platform-wide listing stays where it was, administrator-only.
	if w := tokReq(t, r, http.MethodGet, "/api/safe/v1/admin/object-grants", nil, "u-owner"); w.Code != http.StatusForbidden {
		t.Fatalf("owner listing every grant: want 403, got %d", w.Code)
	}
	if w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/policies?resource_type=knowledge_network", nil); w.Code != http.StatusOK {
		t.Fatalf("administrator reading the whole type: want 200, got %d", w.Code)
	}
}

func TestObjectGrantsOwnerAppAccount(t *testing.T) {
	r, e, db := ownerGrantFixtureWithDB(t)
	app := model.User{ID: "storage", Account: "storage", Name: "BKN Project Document Storage", Enabled: true, AccountType: model.AccountTypeApp}
	if err := db.Create(&app).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.GrantObjectPermission(app.ID, "knowledge_network", "kn-mine", "view_detail"); err != nil {
		t.Fatal(err)
	}
	const query = "?resource_type=knowledge_network&resource_id=kn-mine"
	for _, search := range []string{"", "&search=storage"} {
		w := tokReq(t, r, http.MethodGet, "/api/safe/v1/me/grantable-users"+query+search, nil, "u-owner")
		var picker struct {
			Users []struct{ ID string } `json:"users"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &picker) != nil {
			t.Fatalf("picker: %d %s", w.Code, w.Body.String())
		}
		for _, user := range picker.Users {
			if user.ID == app.ID {
				t.Fatalf("app account appeared in picker with search %q", search)
			}
		}
	}
	w := tokReq(t, r, http.MethodGet, "/api/safe/v1/me/object-grants"+query, nil, "u-owner")
	var grants struct {
		Entries []struct {
			ID          string `json:"accessor_id"`
			AccountType string `json:"accessor_account_type"`
		} `json:"entries"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &grants) != nil {
		t.Fatalf("grants: %d %s", w.Code, w.Body.String())
	}
	for _, entry := range grants.Entries {
		if entry.ID == app.ID && entry.AccountType == "app" {
			return
		}
	}
	t.Fatalf("missing existing app grant or account type: %+v", grants.Entries)
}

// The owner-facing lookups: names on the grant rows, and a candidate picker.
// Both exist because the platform user directory is administrator-only, and both
// are gated on the same authority as writing grants on the object.
func TestObjectGrantsOwnerDirectoryLookups(t *testing.T) {
	r, _ := ownerGrantFixture(t)
	const base = "/api/safe/v1/me"

	w := tokReq(t, r, http.MethodGet, base+"/object-grants?resource_type=knowledge_network&resource_id=kn-mine", nil, "u-owner")
	if w.Code != http.StatusOK {
		t.Fatalf("read grants: want 200, got %d (%s)", w.Code, w.Body.String())
	}
	var grants struct {
		Entries []struct {
			AccessorID      string `json:"accessor_id"`
			AccessorAccount string `json:"accessor_account"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &grants); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(grants.Entries) != 1 || grants.Entries[0].AccessorID != "u-owner" {
		t.Fatalf("want the owner's own row, got %+v", grants.Entries)
	}
	if grants.Entries[0].AccessorAccount != "builder" {
		t.Errorf("accessor_account = %q, want \"builder\" — an id alone names nobody", grants.Entries[0].AccessorAccount)
	}

	// The picker is scoped to an object the caller may authorize...
	w = tokReq(t, r, http.MethodGet, base+"/grantable-users?resource_type=knowledge_network&resource_id=kn-mine&search=team", nil, "u-owner")
	if w.Code != http.StatusOK {
		t.Fatalf("picker: want 200, got %d (%s)", w.Code, w.Body.String())
	}
	var picker struct {
		Users []struct {
			ID      string `json:"id"`
			Account string `json:"account"`
		} `json:"users"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &picker); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(picker.Users) != 1 || picker.Users[0].Account != "teammate" {
		t.Fatalf("search=team should match only teammate, got %+v", picker.Users)
	}

	// ...and is not a back door into the directory for anyone else.
	if w := tokReq(t, r, http.MethodGet, base+"/grantable-users?resource_type=knowledge_network&resource_id=kn-mine&search=team", nil, "u-stranger"); w.Code != http.StatusForbidden {
		t.Fatalf("non-owner picker: want 403, got %d", w.Code)
	}
	if w := tokReq(t, r, http.MethodGet, base+"/grantable-users?resource_type=knowledge_network&search=team", nil, "u-owner"); w.Code != http.StatusBadRequest {
		t.Fatalf("picker without an object: want 400, got %d", w.Code)
	}
	// Opening the picker returns a bounded first page; typing narrows it through
	// the same exact-resource-scoped endpoint.
	if w := tokReq(t, r, http.MethodGet, base+"/grantable-users?resource_type=knowledge_network&resource_id=kn-mine", nil, "u-owner"); w.Code != http.StatusOK {
		t.Fatalf("picker first page: want 200, got %d", w.Code)
	}
}

func TestObjectGrantsOwnerRolePickerAndWrite(t *testing.T) {
	r, e, db := ownerGrantFixtureWithDB(t)
	roles := []model.Role{
		{ID: "role-analysts", Name: "Analysts", Description: "Reads business data", Source: model.RoleSourceCustom},
		{ID: "role-builders", Name: "Builders", Description: "Builds networks", Source: model.RoleSourceBusiness},
	}
	if err := db.Create(&roles).Error; err != nil {
		t.Fatal(err)
	}

	const base = "/api/safe/v1/me"
	w := tokReq(t, r, http.MethodGet, base+"/grantable-roles?resource_type=knowledge_network&resource_id=kn-mine", nil, "u-owner")
	if w.Code != http.StatusOK {
		t.Fatalf("role picker first page: want 200, got %d (%s)", w.Code, w.Body.String())
	}
	var picker struct {
		Roles []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Description string `json:"description"`
			Members     any    `json:"members"`
		} `json:"roles"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &picker); err != nil {
		t.Fatal(err)
	}
	if len(picker.Roles) != 1 || picker.Roles[0].Name != "Analysts" || picker.Roles[0].Members != nil {
		t.Fatalf("role picker returned unexpected or privileged data: %+v", picker.Roles)
	}

	w = tokReq(t, r, http.MethodGet, base+"/grantable-roles?resource_type=knowledge_network&resource_id=kn-mine&search=build", nil, "u-owner")
	if w.Code != http.StatusOK {
		t.Fatalf("searched role picker: want 200, got %d", w.Code)
	}
	picker.Roles = nil
	if err := json.Unmarshal(w.Body.Bytes(), &picker); err != nil {
		t.Fatal(err)
	}
	if len(picker.Roles) != 0 {
		t.Fatalf("search=build exposed immutable business roles: %+v", picker.Roles)
	}
	if w := tokReq(t, r, http.MethodGet, base+"/grantable-roles?resource_type=knowledge_network&resource_id=kn-mine", nil, "u-stranger"); w.Code != http.StatusForbidden {
		t.Fatalf("non-owner role picker: want 403, got %d", w.Code)
	}
	if err := e.GrantObjectPermission("u-mate", "admin-role", "*", "view"); err != nil {
		t.Fatal(err)
	}
	if w := tokReq(t, r, http.MethodGet, base+"/grantable-roles?resource_type=knowledge_network&resource_id=kn-other", nil, "u-mate"); w.Code != http.StatusOK {
		t.Fatalf("platform role viewer picker: want 200, got %d (%s)", w.Code, w.Body.String())
	}

	w = tokReq(t, r, http.MethodPost, base+"/object-grants", map[string]any{
		"accessor_id":   "role-analysts",
		"accessor_type": "role",
		"resource":      map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":    []string{"view_detail"},
	}, "u-owner")
	if w.Code != http.StatusNoContent {
		t.Fatalf("owner role grant: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if err := e.AssignRole("u-mate", "role-analysts"); err != nil {
		t.Fatal(err)
	}
	if allowed, err := e.Check("u-mate", "knowledge_network", "kn-mine", "view_detail"); err != nil || !allowed {
		t.Fatalf("role member effective permission = (%t, %v), want allowed", allowed, err)
	}
	if allowed, _ := e.Check("u-mate", "knowledge_network", "kn-other", "view_detail"); allowed {
		t.Fatal("resource-scoped role grant leaked to another network")
	}
	roleGrants, err := e.RolePermissions("role-analysts")
	if err != nil || len(roleGrants) != 1 {
		t.Fatalf("role permission view = %+v, %v, want owner grant", roleGrants, err)
	}
	if err := (&adminWriteServices{e: e, db: db}).RevokeRolePermissions(
		t.Context(), "role-analysts", "knowledge_network", "kn-mine", []string{"view_detail"},
	); err != nil {
		t.Fatalf("platform role revoke of owner grant: %v", err)
	}
	if allowed, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "view_detail"); allowed {
		t.Fatal("platform role revoke returned successfully but owner grant remained effective")
	}
	// Recreate the same owner grant so the source-scoped self-service revoke is
	// covered independently below.
	w = tokReq(t, r, http.MethodPost, base+"/object-grants", map[string]any{
		"accessor_id":   "role-analysts",
		"accessor_type": "role",
		"resource":      map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":    []string{"view_detail"},
	}, "u-owner")
	if w.Code != http.StatusNoContent {
		t.Fatalf("owner role re-grant: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	grantID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "role-analysts", Object: "knowledge_network:kn-mine", Operation: "view_detail",
		PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceOwnerDelegate,
	})
	if w := tokReq(t, r, http.MethodDelete, base+"/object-grants", map[string]any{
		"grant_id": grantID,
	}, "u-owner"); w.Code != http.StatusNoContent {
		t.Fatalf("owner role revoke: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if allowed, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "view_detail"); allowed {
		t.Fatal("revoked role grant remained effective")
	}

	if w := tokReq(t, r, http.MethodPost, base+"/object-grants", map[string]any{
		"accessor_id":   "role-missing",
		"accessor_type": "role",
		"resource":      map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":    []string{"view_detail"},
	}, "u-owner"); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown role grant: want 400, got %d", w.Code)
	}
	if w := tokReq(t, r, http.MethodPost, base+"/object-grants", map[string]any{
		"accessor_id":   "role-builders",
		"accessor_type": "role",
		"resource":      map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":    []string{"view_detail"},
	}, "u-owner"); w.Code != http.StatusBadRequest {
		t.Fatalf("immutable business role grant: want 400, got %d", w.Code)
	}
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id":   "role-analysts",
		"accessor_type": "role",
		"resource":      map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"bundle":        authz.ActFullBusinessAccess,
	}); w.Code != http.StatusBadRequest {
		t.Fatalf("role community bundle grant: want 400, got %d", w.Code)
	}
}

func TestObjectGrantsOwnerPolicyReadIdentifiesRoleSubjects(t *testing.T) {
	r, e, db := ownerGrantFixtureWithDB(t)
	if err := db.Create(&model.Role{ID: "role-readers", Name: "Readers", Source: model.RoleSourceCustom}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.GrantRolePermission("role-readers", "knowledge_network", "kn-mine", "view_detail"); err != nil {
		t.Fatal(err)
	}
	if err := e.GrantObjectPermission(authz.PublicAccessorID, "knowledge_network", "kn-mine", "view_detail"); err != nil {
		t.Fatal(err)
	}

	w := tokReq(t, r, http.MethodGet,
		"/api/safe/v1/me/object-grants?resource_type=knowledge_network&resource_id=kn-mine", nil, "u-owner")
	if w.Code != http.StatusOK {
		t.Fatalf("read grants with role: want 200, got %d (%s)", w.Code, w.Body.String())
	}
	var grants struct {
		Entries []struct {
			AccessorID   string `json:"accessor_id"`
			AccessorName string `json:"accessor_name"`
			AccessorType string `json:"accessor_type"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &grants); err != nil {
		t.Fatal(err)
	}
	foundRole, foundPublic := false, false
	for _, entry := range grants.Entries {
		if entry.AccessorID == "role-readers" {
			if entry.AccessorType != "role" || entry.AccessorName != "Readers" {
				t.Fatalf("role identity = %+v, want type=role name=Readers", entry)
			}
			foundRole = true
		}
		if entry.AccessorID == authz.PublicAccessorID {
			if entry.AccessorType != "public" {
				t.Fatalf("public identity = %+v, want type=public", entry)
			}
			foundPublic = true
		}
	}
	if !foundRole || !foundPublic {
		t.Fatalf("subject rows missing: role=%t public=%t entries=%+v", foundRole, foundPublic, grants.Entries)
	}
}

// Stable source slicing lets a delegate manage an ordinary owner-written row
// for a user who also holds authorize, without touching that protected sibling.
func TestObjectGrantsDelegateCannotMutateProtectedSources(t *testing.T) {
	r, e := ownerGrantFixture(t)
	// u-stranger holds type-wide authorize on the whole type, with no direct
	// stake in this particular network.
	mustGrantRole(t, e, "role-builder", "knowledge_network", "authorize")
	mustGrantRole(t, e, "role-builder", "knowledge_network", "view_detail")
	if err := e.AssignRole("u-stranger", "role-builder"); err != nil {
		t.Fatal(err)
	}

	// The creator holds authorize on kn-mine and must survive.
	authorizeGrantID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "u-owner", Object: "knowledge_network:kn-mine", Operation: "authorize",
	})
	w := tokReq(t, r, http.MethodDelete, "/api/safe/v1/me/object-grants", map[string]any{
		"grant_id": authorizeGrantID,
	}, "u-stranger")
	if w.Code != http.StatusForbidden {
		t.Fatalf("stripping the creator: want 403, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, _ := e.Check("u-owner", "knowledge_network", "kn-mine", "authorize"); !ok {
		t.Fatal("the creator lost authorize on its own object")
	}

	// A plain grantee stays revocable — undoing a share is the point.
	if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"view_detail"},
	}, "u-stranger"); w.Code != http.StatusNoContent {
		t.Fatalf("seed owner-managed grant: %d %s", w.Code, w.Body.String())
	}
	plaintGrantID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: "u-mate", Object: "knowledge_network:kn-mine", Operation: "view_detail",
		PolicySource: authz.PolicySourceProfessionalRule, AuthoritySource: authz.AuthoritySourceOwnerDelegate,
	})
	w = tokReq(t, r, http.MethodDelete, "/api/safe/v1/me/object-grants", map[string]any{
		"grant_id": plaintGrantID,
	}, "u-stranger")
	if w.Code != http.StatusNoContent {
		t.Fatalf("revoking a plain grantee: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, _ := e.Check("u-mate", "knowledge_network", "kn-mine", "view_detail"); ok {
		t.Fatal("delegate revoke left its owner-managed grant effective")
	}

	// POST replaces only the owner_delegate Professional slice. Granting an
	// ordinary operation to the creator is safe because its protected authorize
	// row belongs to a different source slice.
	if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
		"accessor_id": "u-owner",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-mine"},
		"operations":  []string{"view_detail"},
	}, "u-stranger"); w.Code != http.StatusNoContent {
		t.Fatalf("source-scoped grant to the creator: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, _ := e.Check("u-owner", "knowledge_network", "kn-mine", "authorize"); !ok {
		t.Fatal("the creator lost its protected authorize sibling through the grant path")
	}

	// An administrator is still able to do both.
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/object-grants", map[string]any{
		"grant_id": authorizeGrantID,
	}); w.Code != http.StatusNoContent {
		t.Fatalf("administrator revoking an authorize holder: want 204, got %d", w.Code)
	}
}

func mustGrantRole(t *testing.T, e *authz.Enforcer, roleID, resourceType, op string) {
	t.Helper()
	if err := e.GrantRolePermission(roleID, resourceType, "*", op); err != nil {
		t.Fatal(err)
	}
}

// A delegate must not be able to write a wildcard grant, or to un-publish a
// built-in by deleting the public-access row. Both are shapes that look like an
// ordinary per-object write but reach far past one object.
func TestObjectGrantsDelegateCannotWriteWildcardOrTouchPublic(t *testing.T) {
	r, e := ownerGrantFixture(t)

	// keyMatch treats "*" anywhere as a wildcard, so an id like "kn-*" would be
	// stored verbatim and then match every network with that prefix — a grant no
	// console screen could show or revoke.
	for _, id := range []string{"kn-*", "*-mine", "*"} {
		if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/me/object-grants", map[string]any{
			"accessor_id": "u-mate",
			"resource":    map[string]any{"type": "knowledge_network", "id": id},
			"operations":  []string{"view_detail"},
		}, "u-owner"); w.Code != http.StatusBadRequest {
			t.Errorf("granting on id %q: want 400, got %d (%s)", id, w.Code, w.Body.String())
		}
		if w := tokReq(t, r, http.MethodDelete, "/api/safe/v1/me/object-grants", map[string]any{
			"accessor_id": "u-mate",
			"resource":    map[string]any{"type": "knowledge_network", "id": id},
		}, "u-owner"); w.Code != http.StatusBadRequest {
			t.Errorf("revoking on id %q: want 400, got %d (%s)", id, w.Code, w.Body.String())
		}
	}
	// An administrator gets the same answer: these endpoints write one instance.
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", map[string]any{
		"accessor_id": "u-mate",
		"resource":    map[string]any{"type": "knowledge_network", "id": "kn-*"},
		"operations":  []string{"view_detail"},
	}); w.Code != http.StatusBadRequest {
		t.Errorf("administrator granting on a wildcard id: want 400, got %d", w.Code)
	}

	// The public-access row publishes a built-in to everyone. It carries no
	// `authorize`, so the holder check alone would let a delegate delete it.
	if err := e.GrantObjectPermission(authz.PublicAccessorID, "knowledge_network", "kn-mine", "view_detail"); err != nil {
		t.Fatal(err)
	}
	publicGrantID := oneGrantID(t, e, authz.PolicyFilter{
		AccessorID: authz.PublicAccessorID, Object: "knowledge_network:kn-mine", Operation: "view_detail",
	})
	if w := tokReq(t, r, http.MethodDelete, "/api/safe/v1/me/object-grants", map[string]any{
		"grant_id": publicGrantID,
	}, "u-owner"); w.Code != http.StatusForbidden {
		t.Fatalf("delegate deleting the public row: want 403, got %d (%s)", w.Code, w.Body.String())
	}
	if ok, _ := e.Check(authz.PublicAccessorID, "knowledge_network", "kn-mine", "view_detail"); !ok {
		t.Error("the public-access row was removed by a delegate")
	}
	// An administrator may still remove it.
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/object-grants", map[string]any{
		"grant_id": publicGrantID,
	}); w.Code != http.StatusNoContent {
		t.Errorf("administrator removing the public row: want 204, got %d", w.Code)
	}
}

// A grantor need not hold a direct grant on the object. The owner-facing read
// must resolve that actor without giving the reader user-directory access.
func TestObjectGrantsResolveCreatorsIndependentlyOfGrantees(t *testing.T) {
	for _, subject := range []string{"u-mate", "role-readers"} {
		t.Run(subject, func(t *testing.T) {
			r, e, db := ownerGrantFixtureWithDB(t)
			if err := db.Create(&model.Role{ID: "role-readers", Name: "Readers", Source: model.RoleSourceCustom}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.User{}).Where("id = ?", "u-stranger").Update("name", "Grantor Name").Error; err != nil {
				t.Fatal(err)
			}
			for _, creator := range []string{"u-stranger", "deleted-user", "system:publisher"} {
				if err := e.SetProfessionalObjectPermissionsBy(subject, "knowledge_network", "kn-mine",
					[]string{"view_detail"}, authz.EffectAllow, authz.AuthoritySourceAdminAuthz, creator); err != nil {
					t.Fatal(err)
				}
			}
			const path = "/api/safe/v1/me/object-grants?resource_type=knowledge_network&resource_id=kn-mine"
			w := tokReq(t, r, http.MethodGet, path, nil, "u-owner")
			if w.Code != http.StatusOK {
				t.Fatalf("read: %d %s", w.Code, w.Body.String())
			}
			var response struct {
				Entries []struct {
					AccessorID string           `json:"accessor_id"`
					Grants     []map[string]any `json:"grants"`
				} `json:"entries"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			found := 0
			for _, entry := range response.Entries {
				if entry.AccessorID == "u-stranger" {
					t.Fatal("grantor unexpectedly present as a grantee")
				}
				if entry.AccessorID != subject {
					continue
				}
				for _, source := range entry.Grants {
					found++
					if source["created_by"] == "u-stranger" {
						if source["created_by_name"] != "Grantor Name" || source["created_by_account"] != "stranger" {
							t.Fatalf("grantor display missing: %+v", source)
						}
					} else if source["created_by_name"] != nil || source["created_by_account"] != nil {
						t.Fatalf("missing/system actor must have no directory identity: %+v", source)
					}
				}
			}
			if found != 3 {
				t.Fatalf("got %d sources, want 3", found)
			}
			// Being named as the grantor does not authorize reading the object.
			if denied := tokReq(t, r, http.MethodGet, path, nil, "u-stranger"); denied.Code != http.StatusForbidden {
				t.Fatalf("unauthorized read: %d %s", denied.Code, denied.Body.String())
			}
		})
	}
}

func TestDepartmentGrantObjectTypeLifecycle(t *testing.T) {
	r, e, db := ownerGrantFixtureWithDB(t)
	const ref = "kn-mine/order"
	const path = "/api/safe/v1/me/object-grants"
	for _, row := range []any{
		&model.ResourceType{ID: "object_type", Name: "object_type", ParentTypeID: "knowledge_network"},
		&model.ResourceParent{ResourceTypeID: "object_type", ResourceID: ref, ParentTypeID: "knowledge_network", ParentID: "kn-mine"},
		&model.Department{ID: "warehouse", Name: "Warehouse"},
		&model.Department{ID: "packing", ParentID: "warehouse", Name: "Packing", Type: "dept"},
		&model.Department{ID: "org", Type: "org", Name: "Organization"},
		&model.UserDepartment{UserID: "u-mate", DepartmentID: "warehouse"},
		&model.UserDepartment{UserID: "u-stranger", DepartmentID: "packing"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	seedCatalogOps(t, db, "object_type", "view_detail", "query_data", "modify", "authorize")
	for _, operation := range []string{"view_detail", "query_data", "modify"} {
		if err := e.GrantObjectPermission("u-owner", "object_type", ref, operation); err != nil {
			t.Fatal(err)
		}
	}
	write := func(id string, descendants bool, effect string, operations []string, want int) {
		t.Helper()
		w := tokReq(t, r, http.MethodPost, path, map[string]any{
			"accessor_id": id, "accessor_type": "department", "include_descendants": descendants,
			"resource": map[string]any{"type": "object_type", "id": ref}, "operations": operations, "effect": effect,
		}, "u-owner")
		if w.Code != want {
			t.Fatalf("grant %s/%t: %d %s", id, descendants, w.Code, w.Body.String())
		}
	}
	check := func(user, op string, want bool) {
		t.Helper()
		if allowed, err := e.Check(user, "object_type", ref, op); err != nil || allowed != want {
			t.Fatalf("%s %s: allowed=%v err=%v, want %v", user, op, allowed, err, want)
		}
	}
	picker := "/api/safe/v1/me/grantable-departments?resource_type=object_type&resource_id=" + ref
	for _, tc := range []struct {
		user   string
		status int
	}{{"u-owner", http.StatusOK}, {"u-stranger", http.StatusForbidden}} {
		w := tokReq(t, r, http.MethodGet, picker, nil, tc.user)
		if w.Code != tc.status || (w.Code == http.StatusOK && (!strings.Contains(w.Body.String(), `"type":"dept"`) || strings.Contains(w.Body.String(), "member_count"))) {
			t.Fatalf("picker for %s: %d %s", tc.user, w.Code, w.Body.String())
		}
	}
	write("org", false, "allow", []string{"query_data"}, http.StatusBadRequest)
	write("packing", false, "allow", []string{"modify"}, http.StatusNoContent)
	check("u-stranger", "modify", true)
	packingID := oneGrantID(t, e, authz.PolicyFilter{AccessorID: authz.DepartmentAccessorID("packing", false), Object: "object_type:" + ref, Operation: "modify"})
	if w := tokReq(t, r, http.MethodDelete, path, map[string]any{"grant_id": packingID}, "u-owner"); w.Code != http.StatusNoContent {
		t.Fatalf("revoke packing: %d", w.Code)
	}
	if err := db.Create(&model.UserDepartment{UserID: "u-owner", DepartmentID: "packing"}).Error; err != nil {
		t.Fatal(err)
	}
	write("warehouse", true, "deny", []string{"view_detail"}, http.StatusForbidden)
	write("warehouse", false, "allow", []string{"modify"}, http.StatusNoContent)
	write("warehouse", true, "allow", []string{"query_data", "view_detail"}, http.StatusNoContent)
	check("u-mate", "modify", true)
	check("u-stranger", "modify", false)
	check("u-mate", "query_data", true)
	check("u-stranger", "query_data", true)
	trace, err := e.ExplainOperation(t.Context(), "u-stranger", "object_type", ref, "query_data")
	if err != nil || len(trace.Steps) == 0 || len(trace.Steps[0].MatchedGrants) != 1 {
		t.Fatalf("department trace: %+v %v", trace, err)
	}
	source := trace.Steps[0].MatchedGrants[0]
	if source.SubjectKind != "department" || source.SubjectID != "warehouse" || !source.IncludeDescendants {
		t.Fatalf("department provenance: %+v", source)
	}
	if ids, err := e.AccessibleResources("u-stranger", "object_type", "query_data"); err != nil || len(ids) != 1 || ids[0] != ref {
		t.Fatalf("accessible objects: %v %v", ids, err)
	}
	w := tokReq(t, r, http.MethodGet, path+"?resource_type=object_type&resource_id="+ref, nil, "u-owner")
	var body struct {
		Entries []ogEntry `json:"entries"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK {
		t.Fatalf("read: %s", w.Body.String())
	}
	var revokeID string
	scopes := map[bool]bool{}
	for _, entry := range body.Entries {
		if entry.AccessorID == "u-mate" || entry.AccessorID == "u-stranger" {
			t.Fatal("department rules copied to members")
		}
		if entry.AccessorType != "department" {
			continue
		}
		if entry.AccessorID != "warehouse" || entry.AccessorName != "Warehouse" {
			t.Fatalf("department identity: %+v", entry)
		}
		scopes[entry.IncludeDescendants] = true
		for _, source := range entry.Grants {
			if source.CreatedBy != "u-owner" || source.CreatedAt == "" || source.GrantID == "" || source.PolicySource != "professional_rule" {
				t.Fatalf("source: %+v", source)
			}
			if entry.IncludeDescendants && source.Operation == "query_data" {
				revokeID = source.GrantID
			}
		}
	}
	if len(scopes) != 2 || revokeID == "" {
		t.Fatalf("missing scopes or grant: %s", w.Body.String())
	}
	write("warehouse", false, "deny", []string{"query_data"}, http.StatusNoContent)
	check("u-mate", "query_data", false)
	check("u-stranger", "query_data", true)
	if err := db.Where("user_id = ?", "u-stranger").Delete(&model.UserDepartment{}).Error; err != nil {
		t.Fatal(err)
	}
	check("u-stranger", "query_data", false)
	if err := db.Create(&model.UserDepartment{UserID: "u-stranger", DepartmentID: "packing"}).Error; err != nil {
		t.Fatal(err)
	}
	check("u-stranger", "query_data", true)
	w = tokReq(t, r, http.MethodDelete, path, map[string]any{"grant_id": revokeID}, "u-owner")
	if w.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", w.Code, w.Body.String())
	}
	check("u-stranger", "query_data", false)
	check("u-stranger", "view_detail", true)
	check("u-mate", "modify", true)
}
