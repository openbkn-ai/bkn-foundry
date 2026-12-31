// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package proxygrant_test

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/authzseed"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authz"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/database"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/managedproxy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/proxygrant"
)

type fixture struct {
	db       *gorm.DB
	enforcer *authz.Enforcer
	service  *proxygrant.Service
	proxyID  string
	grantor  string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	enforcer, err := authz.New(db)
	if err != nil {
		t.Fatal(err)
	}
	proxy, _, err := managedproxy.New(db).Create(t.Context(), managedproxy.CreateRequest{
		ManagedResourceType: managedproxy.ResourceKnowledgeNetwork,
		ManagedResourceID:   "kn-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	const grantor = "grantor-1"
	if err := db.Create(&model.User{ID: grantor, Account: grantor, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResourceType{ID: "resource", Name: "Resource"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"authorize", "view_detail", "query_data"} {
		if err := db.Create(&model.Operation{ResourceTypeID: "resource", ID: operation, Name: operation}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := enforcer.PrimeDerivedRules(t.Context()); err != nil {
		t.Fatal(err)
	}
	return fixture{
		db: db, enforcer: enforcer, service: proxygrant.New(db, enforcer),
		proxyID: proxy.ProxyAccountID, grantor: grantor,
	}
}

// restartRegistry models applying static definitions at the next process start.
func (f *fixture) restartRegistry(t *testing.T) {
	t.Helper()
	enforcer, err := authz.New(f.db)
	if err != nil {
		t.Fatal(err)
	}
	if err := enforcer.InitializeRegistry(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.enforcer, f.service = enforcer, proxygrant.New(f.db, enforcer)
}

func (f fixture) authorize(t *testing.T, resourceID string, operations ...string) {
	t.Helper()
	if err := f.enforcer.GrantObjectPermission(f.grantor, "resource", resourceID, "authorize"); err != nil {
		t.Fatal(err)
	}
	for _, operation := range operations {
		if err := f.enforcer.GrantObjectPermission(f.grantor, "resource", resourceID, operation); err != nil {
			t.Fatal(err)
		}
	}
}

func (f fixture) grantOperations(t *testing.T, accessorID, resourceID string, operations ...string) {
	f.grantTypedOperations(t, accessorID, "resource", resourceID, operations...)
}

func (f fixture) grantTypedOperations(t *testing.T, accessorID, resourceType, resourceID string, operations ...string) {
	t.Helper()
	for _, operation := range operations {
		if err := f.enforcer.GrantObjectPermission(accessorID, resourceType, resourceID, operation); err != nil {
			t.Fatal(err)
		}
	}
}

func (f fixture) request(sourceID, bindingID, resourceID string) proxygrant.GrantRequest {
	return proxygrant.GrantRequest{
		ProxyAccountID: f.proxyID,
		GrantorID:      f.grantor,
		Source: proxygrant.SourceSpec{
			ResourceType: "resource", ResourceID: resourceID, Operation: "query_data",
			SourceType: proxygrant.SourceTypeKNProxyBinding, SourceID: sourceID,
			KNID: "kn-1", BindingType: "object_type", BindingID: bindingID,
		},
	}
}

func TestGrantIsIdempotentAndLastSourceRevokesOwnedPolicy(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")

	first, changed, err := f.service.Grant(t.Context(), f.request("source-1", "ot-1", "r-1"))
	if err != nil || !changed {
		t.Fatalf("first Grant() = (%+v, %v, %v)", first, changed, err)
	}
	replay, changed, err := f.service.Grant(t.Context(), f.request("source-1", "ot-1", "r-1"))
	if err != nil || changed || replay.ID != first.ID {
		t.Fatalf("replayed Grant() = (%+v, %v, %v), first=%+v", replay, changed, err, first)
	}
	second, changed, err := f.service.Grant(t.Context(), f.request("source-2", "ot-2", "r-1"))
	if err != nil || !changed {
		t.Fatalf("second Grant() = (%+v, %v, %v)", second, changed, err)
	}
	assertAllowed(t, f, true)

	if _, changed, err := f.service.Revoke(t.Context(), first.ID, proxygrant.RevokeRequest{GrantorID: f.grantor}); err != nil || !changed {
		t.Fatalf("revoke first = (%v, %v)", changed, err)
	}
	assertAllowed(t, f, true)
	if _, changed, err := f.service.Revoke(t.Context(), second.ID, proxygrant.RevokeRequest{GrantorID: f.grantor}); err != nil || !changed {
		t.Fatalf("revoke second = (%v, %v)", changed, err)
	}
	assertAllowed(t, f, false)

	var audits []model.ProxyGrantAuditLog
	if err := f.db.Order("created_at").Find(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if len(audits) != 5 || audits[0].GrantorID != f.grantor || audits[0].ProxyAccountID != f.proxyID ||
		audits[0].ResourceID != "r-1" || audits[0].Operation != "query_data" || audits[0].Decision != "allow" {
		t.Fatalf("audit rows = %+v", audits)
	}
}

// An action that assigns properties writes a Dataset as the network's proxy:
// data_write is grantable by someone who holds it, and brings only view_detail.
func TestGrantAcceptsResourceDataWriteFromAWriter(t *testing.T) {
	f := newFixture(t)
	if err := f.db.Create(&model.Operation{ResourceTypeID: "resource", ID: "data_write", Name: "data_write",
		RequiredOperationIDs: "view_detail"}).Error; err != nil {
		t.Fatal(err)
	}
	f.restartRegistry(t)
	request := f.request("source-write", "confirm", "r-1")
	request.Source.Operation, request.Source.BindingType = "data_write", "action_type"

	f.grantOperations(t, f.grantor, "r-1", "view_detail", "query_data")
	if _, _, err := f.service.Grant(t.Context(), request); !errors.Is(err, proxygrant.ErrForbidden) {
		t.Fatalf("Grant() by someone who cannot write = %v; want forbidden", err)
	}
	f.grantOperations(t, f.grantor, "r-1", "data_write")
	if _, changed, err := f.service.Grant(t.Context(), request); err != nil || !changed {
		t.Fatalf("Grant() = (%v, %v)", changed, err)
	}
	for operation, want := range map[string]bool{"data_write": true, "view_detail": true, "query_data": false} {
		if allowed, err := f.enforcer.Check(f.proxyID, "resource", "r-1", operation); err != nil || allowed != want {
			t.Fatalf("proxy %s = %v, %v; want %v", operation, allowed, err, want)
		}
	}
	request.Source.Operation = "modify"
	if _, _, err := f.service.Grant(t.Context(), request); !errors.Is(err, proxygrant.ErrInvalidRequest) {
		t.Fatalf("Grant() of modify = %v; want an invalid request", err)
	}
}

// A knowledge base bound to a network is read through kb-api as the network's
// proxy (#2576): query_data is grantable, with its view_detail requirement
// derived; no other knowledge_base operation is.
func TestGrantAcceptsKnowledgeBaseQueryDataOnly(t *testing.T) {
	f := newFixture(t)
	if err := f.db.Create(&model.ResourceType{ID: "knowledge_base", Name: "Knowledge base"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, operation := range []model.Operation{
		{ResourceTypeID: "knowledge_base", ID: "authorize", Name: "authorize"},
		{ResourceTypeID: "knowledge_base", ID: "view_detail", Name: "view_detail"},
		{ResourceTypeID: "knowledge_base", ID: "modify", Name: "modify", RequiredOperationIDs: "view_detail"},
		{ResourceTypeID: "knowledge_base", ID: "query_data", Name: "query_data", RequiredOperationIDs: "view_detail"},
	} {
		if err := f.db.Create(&operation).Error; err != nil {
			t.Fatal(err)
		}
	}
	f.restartRegistry(t)
	request := func(operation string) proxygrant.GrantRequest {
		return proxygrant.GrantRequest{
			ProxyAccountID: f.proxyID,
			GrantorID:      f.grantor,
			Source: proxygrant.SourceSpec{
				ResourceType: "knowledge_base", ResourceID: "7", Operation: operation,
				SourceType: proxygrant.SourceTypeKNProxyBinding, SourceID: "source-kb",
				KNID: "kn-1", BindingType: "capability", BindingID: "cap-kb",
			},
		}
	}

	// A network binding delegates the binder's own access: without query_data
	// on the knowledge base there is nothing to hand the proxy.
	f.grantTypedOperations(t, f.grantor, "knowledge_base", "7", "view_detail")
	if _, _, err := f.service.Grant(t.Context(), request("query_data")); !errors.Is(err, proxygrant.ErrForbidden) {
		t.Fatalf("Grant() without the binder's query_data = %v; want forbidden", err)
	}
	f.grantTypedOperations(t, f.grantor, "knowledge_base", "7", "query_data")

	source, changed, err := f.service.Grant(t.Context(), request("query_data"))
	if err != nil || !changed || source.ResourceType != "knowledge_base" || source.Operation != "query_data" {
		t.Fatalf("Grant() = (%+v, %v, %v)", source, changed, err)
	}
	for _, operation := range []string{"query_data", "view_detail"} {
		if allowed, err := f.enforcer.Check(f.proxyID, "knowledge_base", "7", operation); err != nil || !allowed {
			t.Fatalf("proxy %s = %v, %v; want allowed", operation, allowed, err)
		}
	}
	if allowed, err := f.enforcer.Check(f.proxyID, "knowledge_base", "8", "query_data"); err != nil || allowed {
		t.Fatalf("proxy query_data on another knowledge base = %v, %v; want denied", allowed, err)
	}

	f.grantTypedOperations(t, f.grantor, "knowledge_base", "7", "modify", "authorize")
	for _, operation := range []string{"view_detail", "modify", "authorize"} {
		if _, _, err := f.service.Grant(t.Context(), request(operation)); !errors.Is(err, proxygrant.ErrInvalidRequest) {
			t.Fatalf("Grant(%s) = %v; want invalid request", operation, err)
		}
	}
}

func TestGrantRejectsNonGrantableOperation(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	if err := f.db.Model(&model.Operation{}).
		Where("resource_type_id = ? AND id = ?", "resource", "query_data").
		Update("grantable", false).Error; err != nil {
		t.Fatal(err)
	}
	f.restartRegistry(t)

	if _, changed, err := f.service.Grant(t.Context(), f.request("source-1", "ot-1", "r-1")); !errors.Is(err, proxygrant.ErrInvalidRequest) || changed {
		t.Fatalf("Grant() = changed %v, err %v; want non-grantable invalid request", changed, err)
	}
}

func TestGrantAndSyncNormalizeDirectOperationRequirements(t *testing.T) {
	f := newFixture(t)
	if err := f.db.Model(&model.Operation{}).
		Where("resource_type_id = ? AND id = ?", "resource", "query_data").
		Update("implied_operation_ids", "view_detail").Error; err != nil {
		t.Fatal(err)
	}
	f.restartRegistry(t)
	const callback = "test:proxy-grant-static-metadata"
	if err := f.db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "operations" || tx.Statement.Table == "resource_types" {
			t.Errorf("proxy grant queried static metadata: %s", tx.Statement.Table)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.db.Callback().Query().Remove(callback) })
	f.grantOperations(t, f.grantor, "r-1", "query_data", "view_detail")
	request := f.request("source-required", "ot-required", "r-1")

	source, changed, err := f.service.Grant(t.Context(), request)
	if err != nil || !changed || source.Operation != "query_data" {
		t.Fatalf("normalized Grant() = (%+v, %v, %v)", source, changed, err)
	}
	var active []model.ProxyGrantSource
	if err := f.db.Where("proxy_account_id = ? AND source_id = ? AND lifecycle_status = ?",
		f.proxyID, request.Source.SourceID, proxygrant.StatusActive).Order("operation").Find(&active).Error; err != nil {
		t.Fatal(err)
	}
	if len(active) != 2 || active[0].Operation != "query_data" || active[1].Operation != "view_detail" {
		t.Fatalf("normalized active sources = %+v, want query_data and view_detail", active)
	}
	if active[0].RequirementDerived || !active[1].RequirementDerived {
		t.Fatalf("normalized source origins = %+v, want explicit query_data and derived view_detail", active)
	}
	for _, operation := range []string{"query_data", "view_detail"} {
		if allowed, err := f.enforcer.Check(f.proxyID, "resource", "r-1", operation); err != nil || !allowed {
			t.Fatalf("proxy %s = %v, %v; want allowed", operation, allowed, err)
		}
	}

	replay, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, Sources: []proxygrant.SourceSpec{request.Source},
	})
	if err != nil || replay.Added != 0 || replay.Revoked != 0 || replay.Unchanged != 2 || len(replay.Sources) != 2 {
		t.Fatalf("normalized Sync() = (%+v, %v)", replay, err)
	}
	if _, changed, err := f.service.Revoke(t.Context(), active[1].ID,
		proxygrant.RevokeRequest{GrantorID: f.grantor}); !errors.Is(err, proxygrant.ErrSourceRequired) || changed {
		t.Fatalf("direct prerequisite Revoke() = (%v, %v), want required-source conflict", changed, err)
	}
	if allowed, err := f.enforcer.Check(f.proxyID, "resource", "r-1", "query_data"); err != nil || !allowed {
		t.Fatalf("proxy query_data after retained prerequisite revoke = %v, %v; want allowed", allowed, err)
	}

	if _, changed, err := f.service.Revoke(t.Context(), source.ID,
		proxygrant.RevokeRequest{GrantorID: f.grantor}); err != nil || !changed {
		t.Fatalf("normalized Revoke() = (%v, %v), want changed", changed, err)
	}
	active = nil
	if err := f.db.Where("proxy_account_id = ? AND source_id = ? AND lifecycle_status = ?",
		f.proxyID, request.Source.SourceID, proxygrant.StatusActive).Find(&active).Error; err != nil {
		t.Fatal(err)
	}
	if len(active) != 0 {
		t.Fatalf("active sources after target revoke = %+v, want target and synthesized prerequisite revoked", active)
	}
	var markers int64
	if err := f.db.Model(&model.ProxyGrantPolicy{}).
		Where("proxy_account_id = ? AND resource_type = ? AND resource_id = ?",
			f.proxyID, "resource", "r-1").Count(&markers).Error; err != nil {
		t.Fatal(err)
	}
	if markers != 0 {
		t.Fatalf("materialization markers after normalized revoke = %d, want 0", markers)
	}
	records, err := f.enforcer.PolicyRecords(authz.PolicyFilter{
		AccessorID: f.proxyID, Object: "resource:r-1",
	})
	if err != nil || len(records) != 0 {
		t.Fatalf("materialized policies after normalized revoke = %+v, %v; want none", records, err)
	}
	for _, operation := range []string{"query_data", "view_detail"} {
		if allowed, err := f.enforcer.Check(f.proxyID, "resource", "r-1", operation); err != nil || allowed {
			t.Fatalf("proxy %s after normalized revoke = %v, %v; want denied", operation, allowed, err)
		}
	}
	viewRequest := request
	viewRequest.Source.Operation = "view_detail"
	reactivated, changed, err := f.service.Grant(t.Context(), viewRequest)
	if err != nil || !changed || reactivated.RequirementDerived {
		t.Fatalf("explicit prerequisite reactivation = (%+v, %v, %v), want explicit source",
			reactivated, changed, err)
	}
	if _, changed, err := f.service.Revoke(t.Context(), source.ID,
		proxygrant.RevokeRequest{GrantorID: f.grantor}); err != nil || changed {
		t.Fatalf("replayed normalized Revoke() = (%v, %v), want unchanged", changed, err)
	}
	if err := f.db.First(&reactivated, "id = ?", reactivated.ID).Error; err != nil {
		t.Fatal(err)
	}
	if reactivated.LifecycleStatus != proxygrant.StatusActive || reactivated.RequirementDerived {
		t.Fatalf("replayed target revoke changed reactivated explicit prerequisite: %+v", reactivated)
	}
}

func TestGrantAndRevokeTransitiveOperationRequirements(t *testing.T) {
	for _, retainIntermediate := range []bool{false, true} {
		t.Run(fmt.Sprintf("retain explicit intermediate=%v", retainIntermediate), func(t *testing.T) {
			f := newFixture(t)
			for operation, requirement := range map[string]string{"query_data": "view_detail", "view_detail": "authorize"} {
				if err := f.db.Model(&model.Operation{}).Where("resource_type_id = ? AND id = ?", "resource", operation).
					Update("implied_operation_ids", requirement).Error; err != nil {
					t.Fatal(err)
				}
			}
			f.restartRegistry(t)
			f.grantOperations(t, f.grantor, "r-1", "query_data", "authorize", "view_detail")
			request := f.request("source-chain", "ot-chain", "r-1")
			source, changed, err := f.service.Grant(t.Context(), request)
			if err != nil || !changed {
				t.Fatalf("Grant()=%+v, %v, %v", source, changed, err)
			}
			var active []model.ProxyGrantSource
			if err := f.db.Where("proxy_account_id = ? AND source_id = ? AND lifecycle_status = ?", f.proxyID, request.Source.SourceID, proxygrant.StatusActive).Find(&active).Error; err != nil {
				t.Fatal(err)
			}
			if len(active) != 3 {
				t.Fatalf("normalized sources=%+v, want three operations", active)
			}
			for _, required := range active {
				if required.Operation == "query_data" {
					continue
				}
				if _, changed, err := f.service.Revoke(t.Context(), required.ID, proxygrant.RevokeRequest{GrantorID: f.grantor}); !errors.Is(err, proxygrant.ErrSourceRequired) || changed {
					t.Fatalf("revoke required %s=%v, %v", required.Operation, changed, err)
				}
			}
			if retainIntermediate {
				explicit := request
				explicit.Source.Operation = "view_detail"
				if _, _, err := f.service.Grant(t.Context(), explicit); err != nil {
					t.Fatal(err)
				}
			}
			if _, changed, err := f.service.Revoke(t.Context(), source.ID, proxygrant.RevokeRequest{GrantorID: f.grantor}); err != nil || !changed {
				t.Fatalf("revoke target=%v, %v", changed, err)
			}
			var remaining int64
			if err := f.db.Model(&model.ProxyGrantSource{}).Where("proxy_account_id = ? AND source_id = ? AND lifecycle_status = ?", f.proxyID, request.Source.SourceID, proxygrant.StatusActive).Count(&remaining).Error; err != nil {
				t.Fatal(err)
			}
			wantRemaining := int64(0)
			if retainIntermediate {
				wantRemaining = 2
			}
			if remaining != wantRemaining {
				t.Fatalf("remaining sources=%d, want %d", remaining, wantRemaining)
			}
		})
	}
}

func TestRevokePreservesExplicitRequirementAndReplayIsStrictNoOp(t *testing.T) {
	f := newFixture(t)
	if err := f.db.Model(&model.Operation{}).
		Where("resource_type_id = ? AND id = ?", "resource", "query_data").
		Update("implied_operation_ids", "view_detail").Error; err != nil {
		t.Fatal(err)
	}
	f.restartRegistry(t)
	f.grantOperations(t, f.grantor, "r-1", "query_data", "view_detail")

	queryRequest := f.request("source-explicit-required", "ot-explicit-required", "r-1")
	viewRequest := queryRequest
	viewRequest.Source.Operation = "view_detail"
	viewSource, changed, err := f.service.Grant(t.Context(), viewRequest)
	if err != nil || !changed || viewSource.RequirementDerived {
		t.Fatalf("explicit prerequisite Grant() = (%+v, %v, %v)", viewSource, changed, err)
	}
	querySource, changed, err := f.service.Grant(t.Context(), queryRequest)
	if err != nil || !changed || querySource.RequirementDerived {
		t.Fatalf("target Grant() = (%+v, %v, %v)", querySource, changed, err)
	}
	if err := f.db.First(&viewSource, "id = ?", viewSource.ID).Error; err != nil {
		t.Fatal(err)
	}
	if viewSource.RequirementDerived {
		t.Fatalf("explicit prerequisite was demoted by target grant: %+v", viewSource)
	}

	if _, changed, err := f.service.Revoke(t.Context(), querySource.ID,
		proxygrant.RevokeRequest{GrantorID: f.grantor}); err != nil || !changed {
		t.Fatalf("target Revoke() = (%v, %v)", changed, err)
	}
	if err := f.db.First(&viewSource, "id = ?", viewSource.ID).Error; err != nil {
		t.Fatal(err)
	}
	if viewSource.LifecycleStatus != proxygrant.StatusActive || viewSource.RequirementDerived {
		t.Fatalf("explicit prerequisite after target revoke = %+v, want active explicit source", viewSource)
	}
	if allowed, err := f.enforcer.Check(f.proxyID, "resource", "r-1", "view_detail"); err != nil || !allowed {
		t.Fatalf("explicit prerequisite permission after target revoke = %v, %v; want allowed", allowed, err)
	}

	if _, changed, err := f.service.Revoke(t.Context(), querySource.ID,
		proxygrant.RevokeRequest{GrantorID: f.grantor}); err != nil || changed {
		t.Fatalf("replayed target Revoke() = (%v, %v), want strict no-op", changed, err)
	}
	if err := f.db.First(&viewSource, "id = ?", viewSource.ID).Error; err != nil {
		t.Fatal(err)
	}
	if viewSource.LifecycleStatus != proxygrant.StatusActive {
		t.Fatalf("replayed target revoke changed explicit prerequisite: %+v", viewSource)
	}
}

func TestRevokingNormalizedSourcePreservesIndependentRequiredPermissionSource(t *testing.T) {
	f := newFixture(t)
	if err := f.db.Model(&model.Operation{}).
		Where("resource_type_id = ? AND id = ?", "resource", "query_data").
		Update("implied_operation_ids", "view_detail").Error; err != nil {
		t.Fatal(err)
	}
	f.restartRegistry(t)
	f.grantOperations(t, f.grantor, "r-1", "query_data", "view_detail")
	first, _, err := f.service.Grant(t.Context(), f.request("source-required-1", "ot-required-1", "r-1"))
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := f.service.Grant(t.Context(), f.request("source-required-2", "ot-required-2", "r-1"))
	if err != nil {
		t.Fatal(err)
	}

	if _, changed, err := f.service.Revoke(t.Context(), first.ID,
		proxygrant.RevokeRequest{GrantorID: f.grantor}); err != nil || !changed {
		t.Fatalf("revoke first normalized source = (%v, %v)", changed, err)
	}
	for _, operation := range []string{"query_data", "view_detail"} {
		if allowed, err := f.enforcer.Check(f.proxyID, "resource", "r-1", operation); err != nil || !allowed {
			t.Fatalf("proxy %s after first source revoke = %v, %v; want second source to preserve it",
				operation, allowed, err)
		}
	}
	if _, changed, err := f.service.Revoke(t.Context(), second.ID,
		proxygrant.RevokeRequest{GrantorID: f.grantor}); err != nil || !changed {
		t.Fatalf("revoke second normalized source = (%v, %v)", changed, err)
	}
	for _, operation := range []string{"query_data", "view_detail"} {
		if allowed, err := f.enforcer.Check(f.proxyID, "resource", "r-1", operation); err != nil || allowed {
			t.Fatalf("proxy %s after final source revoke = %v, %v; want denied", operation, allowed, err)
		}
	}
}

func TestSourceIdentityCollisionIsRejected(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	original := f.request("source-1", "ot-1", "r-1")
	if _, _, err := f.service.Grant(t.Context(), original); err != nil {
		t.Fatal(err)
	}
	collision := f.request("source-1", "ot-other", "r-1")
	if _, _, err := f.service.Grant(t.Context(), collision); !errors.Is(err, proxygrant.ErrInvalidRequest) {
		t.Fatalf("colliding Grant() error = %v, want invalid request", err)
	}
	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor,
		Sources: []proxygrant.SourceSpec{original.Source, collision.Source},
	}); !errors.Is(err, proxygrant.ErrInvalidRequest) {
		t.Fatalf("colliding Sync() error = %v, want invalid request", err)
	}
	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor,
		Sources: []proxygrant.SourceSpec{collision.Source},
	}); !errors.Is(err, proxygrant.ErrInvalidRequest) {
		t.Fatalf("existing-source collision Sync() error = %v, want invalid request", err)
	}
	var sources []model.ProxyGrantSource
	if err := f.db.Find(&sources).Error; err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || sources[0].BindingID != "ot-1" {
		t.Fatalf("sources after collision = %+v", sources)
	}
}

func TestRevokingLastSourcePreservesButDoesNotTrustUntrackedPolicy(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	if err := f.enforcer.GrantObjectPermission(f.proxyID, "resource", "r-1", "query_data"); err != nil {
		t.Fatal(err)
	}
	source, _, err := f.service.Grant(t.Context(), f.request("source-manual", "ot-manual", "r-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.service.Revoke(t.Context(), source.ID, proxygrant.RevokeRequest{GrantorID: f.grantor}); err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, false)
	var markers int64
	if err := f.db.Model(&model.ProxyGrantPolicy{}).Count(&markers).Error; err != nil || markers != 0 {
		t.Fatalf("markers = %d err=%v, want 0", markers, err)
	}
}

func TestKNBindingDerivesFromOperationWithoutAuthorize(t *testing.T) {
	f := newFixture(t)
	f.grantOperations(t, f.grantor, "r-1", "query_data")

	result, err := f.service.Check(t.Context(), f.request("source-operation", "ot-operation", "r-1"))
	if err != nil || !result.Allowed {
		t.Fatalf("operation-only Check() = (%+v, %v), want allowed", result, err)
	}
	source, changed, err := f.service.Grant(t.Context(), f.request("source-operation", "ot-operation", "r-1"))
	if err != nil || !changed || source.GrantedBy != f.grantor {
		t.Fatalf("operation-only Grant() = (%+v, %v, %v)", source, changed, err)
	}
	assertAllowed(t, f, true)
}

// registerExecutionFactoryProxyOperations stands in for an edition build that
// contributes the Execution Factory types through extension/authzseed.
func registerExecutionFactoryProxyOperations(t *testing.T) {
	t.Helper()
	authzseed.ResetForTest()
	authzseed.Register(authzseed.Extension{ProxyOperations: map[string][]string{
		"tool_box": {"execute"}, "function": {"execute"}, "mcp": {"execute"}, "skill": {"execute"},
	}})
	t.Cleanup(authzseed.ResetForTest)
}

func TestExecutionFactorySourcesAreInvalidWithoutAnExtension(t *testing.T) {
	f := newFixture(t)
	for _, resourceType := range []string{"tool_box", "function", "mcp", "skill"} {
		request := f.request("source-"+resourceType, "binding-"+resourceType, resourceType+"-1")
		request.Source.ResourceType = resourceType
		request.Source.Operation = "execute"
		if _, err := f.service.Check(t.Context(), request); !errors.Is(err, proxygrant.ErrInvalidRequest) {
			t.Fatalf("%s Check() error = %v, want invalid request", resourceType, err)
		}
	}
}

func TestKNBindingDerivesExecuteOperationsWithoutAuthorize(t *testing.T) {
	registerExecutionFactoryProxyOperations(t)
	f := newFixture(t)
	for _, resourceType := range []string{"tool_box", "mcp"} {
		if err := f.db.Create(&model.ResourceType{ID: resourceType, Name: resourceType}).Error; err != nil {
			t.Fatal(err)
		}
		if err := f.db.Create(&model.Operation{ResourceTypeID: resourceType, ID: "execute", Name: "execute"}).Error; err != nil {
			t.Fatal(err)
		}
	}

	f.restartRegistry(t)

	for _, test := range []struct {
		resourceType string
		resourceID   string
	}{
		{resourceType: "tool_box", resourceID: "box-1"},
		{resourceType: "mcp", resourceID: "mcp-1"},
	} {
		t.Run(test.resourceType, func(t *testing.T) {
			f.grantTypedOperations(t, f.grantor, test.resourceType, test.resourceID, "execute")
			request := f.request("source-"+test.resourceType, "binding-"+test.resourceType, test.resourceID)
			request.Source.ResourceType = test.resourceType
			request.Source.Operation = "execute"
			request.Source.BindingType = "action_type"
			decision, err := f.service.Check(t.Context(), request)
			if err != nil || !decision.Allowed {
				t.Fatalf("operation-only Check() = (%+v, %v), want allowed", decision, err)
			}
			if _, changed, err := f.service.Grant(t.Context(), request); err != nil || !changed {
				t.Fatalf("operation-only Grant() = changed %v, err %v", changed, err)
			}
			allowed, err := f.enforcer.Check(f.proxyID, test.resourceType, test.resourceID, "execute")
			if err != nil || !allowed {
				t.Fatalf("proxy execute = %v, err %v", allowed, err)
			}
		})
	}
}

func TestSkillCapabilityBindingAcceptsOnlyExecute(t *testing.T) {
	registerExecutionFactoryProxyOperations(t)
	f := newFixture(t)
	if err := f.db.Create(&model.ResourceType{ID: "skill", Name: "skill"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"view", "execute"} {
		if err := f.db.Create(&model.Operation{ResourceTypeID: "skill", ID: operation, Name: operation}).Error; err != nil {
			t.Fatal(err)
		}
	}
	f.restartRegistry(t)
	f.grantTypedOperations(t, f.grantor, "skill", "skill-1", "view", "execute")
	source := func(operation string) proxygrant.SourceSpec {
		return proxygrant.SourceSpec{
			ResourceType: "skill", ResourceID: "skill-1", Operation: operation,
			SourceType: proxygrant.SourceTypeKNProxyBinding, SourceID: "source-skill",
			KNID: "kn-1", BindingType: "capability_binding", BindingID: "binding-skill",
		}
	}

	// view is refused even though the delegator holds it: the proxy reads a
	// mounted Skill with execute, the grant a built-in Skill's user holds.
	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, Sources: []proxygrant.SourceSpec{source("view")},
	}); !errors.Is(err, proxygrant.ErrInvalidRequest) {
		t.Fatalf("skill view Sync() error = %v, want invalid request", err)
	}

	const editor = "editor-without-skill"
	if err := f.db.Create(&model.User{ID: editor, Account: editor, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	checked, err := f.service.CheckMany(t.Context(), proxygrant.BatchCheckRequest{
		ProxyAccountID: f.proxyID, GrantorID: editor, Sources: []proxygrant.SourceSpec{source("execute")},
	})
	if err != nil || len(checked.DeniedSources) != 1 || checked.DeniedSources[0].ResourceType != "skill" {
		t.Fatalf("CheckMany() by an editor without the skill = (%+v, %v), want the skill source denied", checked, err)
	}

	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, Sources: []proxygrant.SourceSpec{source("execute")},
	}); err != nil {
		t.Fatalf("skill execute Sync() error = %v", err)
	}
	if allowed, err := f.enforcer.Check(f.proxyID, "skill", "skill-1", "execute"); err != nil || !allowed {
		t.Fatalf("proxy skill execute = %v, err %v", allowed, err)
	}
	if allowed, err := f.enforcer.Check(f.proxyID, "skill", "skill-1", "view"); err != nil || allowed {
		t.Fatalf("proxy skill view = %v, err %v; want only the synchronized operation", allowed, err)
	}
}

func TestKNBindingRejectsAuthorizeWithoutOperation(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1")

	result, err := f.service.Check(t.Context(), f.request("source-no-operation", "ot-no-operation", "r-1"))
	if err != nil || result.Allowed {
		t.Fatalf("authorize-only Check() = (%+v, %v), want denied", result, err)
	}
	if _, _, err := f.service.Grant(t.Context(), f.request("source-no-operation", "ot-no-operation", "r-1")); !errors.Is(err, proxygrant.ErrForbidden) {
		t.Fatalf("authorize-only Grant() error = %v, want forbidden", err)
	}
}

func TestKNBindingFollowsCurrentDelegatorPermission(t *testing.T) {
	f := newFixture(t)
	f.grantOperations(t, f.grantor, "r-1", "query_data")
	request := f.request("source-current", "ot-current", "r-1")
	if _, _, err := f.service.Grant(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, true)

	if err := f.enforcer.RevokeObjectPermission(f.grantor, "resource", "r-1", "query_data"); err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, false)
	var source model.ProxyGrantSource
	if err := f.db.First(&source, "source_id = ?", request.Source.SourceID).Error; err != nil {
		t.Fatal(err)
	}
	if source.LifecycleStatus != proxygrant.StatusActive {
		t.Fatalf("source status = %q, want active model binding", source.LifecycleStatus)
	}

	f.grantOperations(t, f.grantor, "r-1", "query_data")
	assertAllowed(t, f, true)
}

func TestKNBindingRemainsAllowedWhileAnotherDelegatorIsValid(t *testing.T) {
	f := newFixture(t)
	f.grantOperations(t, f.grantor, "r-1", "query_data")
	if _, _, err := f.service.Grant(t.Context(), f.request("source-a", "ot-a", "r-1")); err != nil {
		t.Fatal(err)
	}

	const second = "builder-2"
	if err := f.db.Create(&model.User{ID: second, Account: second, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	f.grantOperations(t, second, "r-1", "query_data")
	secondRequest := f.request("source-b", "ot-b", "r-1")
	secondRequest.GrantorID = second
	if _, _, err := f.service.Grant(t.Context(), secondRequest); err != nil {
		t.Fatal(err)
	}

	if err := f.enforcer.RevokeObjectPermission(f.grantor, "resource", "r-1", "query_data"); err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, true)
	if err := f.enforcer.RevokeObjectPermission(second, "resource", "r-1", "query_data"); err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, false)
}

func TestKNBindingTracksRoleAndAccountState(t *testing.T) {
	f := newFixture(t)
	const role = "resource-reader"
	if err := f.enforcer.GrantRolePermission(role, "resource", "r-1", "query_data"); err != nil {
		t.Fatal(err)
	}
	if err := f.enforcer.AssignRole(f.grantor, role); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.service.Grant(t.Context(), f.request("source-role", "ot-role", "r-1")); err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, true)

	if err := f.enforcer.RemoveRole(f.grantor, role); err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, false)
	if err := f.enforcer.AssignRole(f.grantor, role); err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, true)

	if err := f.db.Model(&model.User{}).Where("id = ?", f.grantor).Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, false)
}

func TestKNBindingTracksInheritedOperation(t *testing.T) {
	f := newFixture(t)
	if err := f.db.Create(&model.ResourceType{ID: "catalog", Name: "Catalog"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Create(&model.Operation{ResourceTypeID: "catalog", ID: "query_data", Name: "query_data"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&model.ResourceType{}).Where("id = ?", "resource").Update("parent_type_id", "catalog").Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&model.Operation{}).
		Where("resource_type_id = ? AND id = ?", "resource", "query_data").
		Update("parent_operation_id", "query_data").Error; err != nil {
		t.Fatal(err)
	}
	f.restartRegistry(t)
	if err := f.db.Create(&model.ResourceParent{
		ResourceTypeID: "resource", ResourceID: "r-1", ParentTypeID: "catalog", ParentID: "catalog-1",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.enforcer.GrantObjectPermission(f.grantor, "catalog", "catalog-1", "query_data"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.service.Grant(t.Context(), f.request("source-inherited", "ot-inherited", "r-1")); err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, true)

	if err := f.db.Where("resource_type_id = ? AND resource_id = ?", "resource", "r-1").
		Delete(&model.ResourceParent{}).Error; err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, false)
}

func TestKNBindingTracksOperationRegistration(t *testing.T) {
	f := newFixture(t)
	f.grantOperations(t, f.grantor, "r-1", "query_data")
	if _, _, err := f.service.Grant(t.Context(), f.request("source-operation-catalog", "ot-operation-catalog", "r-1")); err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, true)

	if err := f.db.Where("resource_type_id = ? AND id = ?", "resource", "query_data").
		Delete(&model.Operation{}).Error; err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, true) // persisted edits do not alter the running snapshot
	f.restartRegistry(t)
	assertAllowed(t, f, false)
}

func TestSyncTransfersInvalidHistoricalDelegator(t *testing.T) {
	f := newFixture(t)
	f.grantOperations(t, f.grantor, "r-1", "query_data")
	request := f.request("source-transfer", "ot-transfer", "r-1")
	if _, _, err := f.service.Grant(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if err := f.enforcer.RevokeObjectPermission(f.grantor, "resource", "r-1", "query_data"); err != nil {
		t.Fatal(err)
	}

	const replacement = "builder-2"
	if err := f.db.Create(&model.User{ID: replacement, Account: replacement, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	f.grantOperations(t, replacement, "r-1", "query_data")
	preflight := request
	preflight.GrantorID = replacement
	decision, err := f.service.Check(t.Context(), preflight)
	if err != nil || !decision.Allowed {
		t.Fatalf("replacement Check() = (%+v, %v), want allowed", decision, err)
	}
	result, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: replacement, Sources: []proxygrant.SourceSpec{request.Source},
	})
	if err != nil || result.Transferred != 1 || result.Unchanged != 0 {
		t.Fatalf("replacement Sync() = (%+v, %v)", result, err)
	}
	var source model.ProxyGrantSource
	if err := f.db.First(&source, "source_id = ?", request.Source.SourceID).Error; err != nil {
		t.Fatal(err)
	}
	if source.GrantedBy != replacement {
		t.Fatalf("source delegator = %q, want %q", source.GrantedBy, replacement)
	}
	assertAllowed(t, f, true)
}

func TestCheckManyPreservesValidDelegatorAndReturnsAllDeniedSources(t *testing.T) {
	f := newFixture(t)
	f.grantOperations(t, f.grantor, "r-retained", "query_data")
	retained := f.request("source-retained", "ot-retained", "r-retained")
	if _, _, err := f.service.Grant(t.Context(), retained); err != nil {
		t.Fatal(err)
	}

	const editor = "builder-batch"
	if err := f.db.Create(&model.User{ID: editor, Account: editor, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	f.grantOperations(t, editor, "r-new", "query_data")
	newSource := f.request("source-new", "ot-new", "r-new").Source
	deniedA := f.request("source-denied-a", "ot-denied-a", "r-denied-a").Source
	deniedB := f.request("source-denied-b", "ot-denied-b", "r-denied-b").Source

	result, err := f.service.CheckMany(t.Context(), proxygrant.BatchCheckRequest{
		ProxyAccountID: f.proxyID,
		GrantorID:      editor,
		Sources:        []proxygrant.SourceSpec{retained.Source, newSource, deniedA, deniedB},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.DeniedSources) != 2 || result.DeniedSources[0].SourceID != deniedA.SourceID ||
		result.DeniedSources[1].SourceID != deniedB.SourceID {
		t.Fatalf("denied sources = %#v, want both unavailable sources", result.DeniedSources)
	}
	resolvedBySource := make(map[string]string, len(result.ResolvedSources))
	for _, source := range result.ResolvedSources {
		resolvedBySource[source.SourceID] = source.GrantedBy
	}
	if resolvedBySource[retained.Source.SourceID] != f.grantor {
		t.Fatalf("retained source delegator = %q, want historical delegator %q",
			resolvedBySource[retained.Source.SourceID], f.grantor)
	}
	if resolvedBySource[newSource.SourceID] != editor {
		t.Fatalf("new source delegator = %q, want current editor %q",
			resolvedBySource[newSource.SourceID], editor)
	}
}

func TestCheckManyBatchesLargePreflightAudits(t *testing.T) {
	f := newFixture(t)

	var auditInsertBatches atomic.Int32
	if err := f.db.Callback().Create().Before("gorm:create").Register("test:count-preflight-audit-batches",
		func(tx *gorm.DB) {
			if tx.Statement.Table == (model.ProxyGrantAuditLog{}).TableName() {
				auditInsertBatches.Add(1)
			}
		}); err != nil {
		t.Fatal(err)
	}

	const sourceCount = 501
	sources := make([]proxygrant.SourceSpec, 0, sourceCount)
	for i := 0; i < sourceCount; i++ {
		source := f.request(
			fmt.Sprintf("source-batched-%d", i),
			fmt.Sprintf("binding-batched-%d", i),
			"resource-not-granted",
		).Source
		sources = append(sources, source)
	}

	result, err := f.service.CheckMany(t.Context(), proxygrant.BatchCheckRequest{
		ProxyAccountID: f.proxyID,
		GrantorID:      f.grantor,
		Sources:        sources,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.DeniedSources) != sourceCount {
		t.Fatalf("denied source count = %d, want %d", len(result.DeniedSources), sourceCount)
	}
	if got := auditInsertBatches.Load(); got != 2 {
		t.Fatalf("preflight audit insert batches = %d, want 2", got)
	}
	var auditCount int64
	if err := f.db.Model(&model.ProxyGrantAuditLog{}).
		Where("action = ?", "check").Count(&auditCount).Error; err != nil {
		t.Fatal(err)
	}
	if auditCount != sourceCount {
		t.Fatalf("persisted preflight audits = %d, want %d", auditCount, sourceCount)
	}
}

func TestCheckManyAndSyncReuseDelegatorForSameConcretePermission(t *testing.T) {
	f := newFixture(t)
	f.grantOperations(t, f.grantor, "r-shared", "query_data")
	objectSource := f.request("source-object", "ot-shared", "r-shared")
	if _, _, err := f.service.Grant(t.Context(), objectSource); err != nil {
		t.Fatal(err)
	}

	const editor = "metric-builder-without-resource-access"
	if err := f.db.Create(&model.User{ID: editor, Account: editor, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	metricSource := f.request("source-metric", "metric-shared", "r-shared").Source
	metricSource.BindingType = "metric"

	preflight, err := f.service.CheckMany(t.Context(), proxygrant.BatchCheckRequest{
		ProxyAccountID: f.proxyID,
		GrantorID:      editor,
		Sources:        []proxygrant.SourceSpec{objectSource.Source, metricSource},
	})
	if err != nil || len(preflight.DeniedSources) != 0 {
		t.Fatalf("CheckMany() = (%+v, %v), want both sources allowed", preflight, err)
	}
	resolved := make(map[string]string, len(preflight.ResolvedSources))
	for _, source := range preflight.ResolvedSources {
		resolved[source.SourceID] = source.GrantedBy
	}
	if resolved[metricSource.SourceID] != f.grantor {
		t.Fatalf("metric source delegator = %q, want reused delegator %q", resolved[metricSource.SourceID], f.grantor)
	}

	result, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID,
		GrantorID:      editor,
		Sources:        []proxygrant.SourceSpec{objectSource.Source, metricSource},
	})
	if err != nil || result.Added != 1 || result.Unchanged != 1 {
		t.Fatalf("Sync() = (%+v, %v), want one reused addition and one retained source", result, err)
	}
	var persisted model.ProxyGrantSource
	if err := f.db.First(&persisted, "source_id = ?", metricSource.SourceID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.GrantedBy != f.grantor {
		t.Fatalf("persisted metric delegator = %q, want %q", persisted.GrantedBy, f.grantor)
	}
}

func TestCheckManyAndSyncDoNotReuseDelegatorFromRemovedSource(t *testing.T) {
	f := newFixture(t)
	f.grantOperations(t, f.grantor, "r-shared", "query_data")
	objectSource := f.request("source-object", "ot-shared", "r-shared")
	if _, _, err := f.service.Grant(t.Context(), objectSource); err != nil {
		t.Fatal(err)
	}

	const editor = "metric-builder-without-resource-access"
	if err := f.db.Create(&model.User{ID: editor, Account: editor, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	metricSource := f.request("source-metric", "metric-shared", "r-shared").Source
	metricSource.BindingType = "metric"

	preflight, err := f.service.CheckMany(t.Context(), proxygrant.BatchCheckRequest{
		ProxyAccountID: f.proxyID,
		GrantorID:      editor,
		Sources:        []proxygrant.SourceSpec{metricSource},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(preflight.DeniedSources) != 1 || preflight.DeniedSources[0].SourceID != metricSource.SourceID ||
		len(preflight.ResolvedSources) != 0 {
		t.Fatalf("CheckMany() = %+v, want the replacement source denied", preflight)
	}

	_, err = f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID,
		GrantorID:      editor,
		Sources:        []proxygrant.SourceSpec{metricSource},
	})
	if !errors.Is(err, proxygrant.ErrForbidden) {
		t.Fatalf("Sync() error = %v, want ErrForbidden", err)
	}

	var retained model.ProxyGrantSource
	if err := f.db.First(&retained, "source_id = ?", objectSource.Source.SourceID).Error; err != nil {
		t.Fatal(err)
	}
	if retained.LifecycleStatus != proxygrant.StatusActive {
		t.Fatalf("original source status = %q, want active after rejected sync", retained.LifecycleStatus)
	}
	var replacementCount int64
	if err := f.db.Model(&model.ProxyGrantSource{}).
		Where("source_id = ?", metricSource.SourceID).Count(&replacementCount).Error; err != nil {
		t.Fatal(err)
	}
	if replacementCount != 0 {
		t.Fatalf("replacement source rows = %d, want 0 after rejected sync", replacementCount)
	}
}

func TestManagedProxyFilterBatchesSourceValidityQueries(t *testing.T) {
	f := newFixture(t)
	const sourceCount = 20
	refs := make([]authz.ResourceRef, 0, sourceCount)
	for i := 0; i < sourceCount; i++ {
		resourceID := fmt.Sprintf("r-batch-%02d", i)
		f.grantOperations(t, f.grantor, resourceID, "query_data")
		if _, _, err := f.service.Grant(t.Context(), f.request(
			fmt.Sprintf("source-batch-%02d", i), fmt.Sprintf("ot-batch-%02d", i), resourceID)); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, authz.ResourceRef{Type: "resource", ID: resourceID})
	}

	var queryCount atomic.Int64
	callbackName := "test:count-batched-proxy-filter"
	if err := f.db.Callback().Query().Before("gorm:query").Register(callbackName, func(*gorm.DB) {
		queryCount.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.db.Callback().Query().Remove(callbackName) })

	filtered, err := f.enforcer.FilterResourceOps(f.proxyID, refs,
		[]string{"query_data"}, []string{"query_data"})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != sourceCount {
		t.Fatalf("filtered resources = %d, want %d", len(filtered), sourceCount)
	}
	// Runtime requires adds one batched operation-catalog lookup for the resource
	// type. The bound stays independent of both source and resource counts.
	if got := queryCount.Load(); got > 7 {
		t.Fatalf("filter query count = %d, want a bounded batch independent of source count", got)
	}
}

// TestManagedProxyCheckReadsOnlyTheCheckedSources guards #1906: a proxy for a
// 1000-object network owns ~14k sources, and reading all of them on every
// single-resource check made one schema read cost 20s.
func TestManagedProxyCheckReadsOnlyTheCheckedSources(t *testing.T) {
	f := newFixture(t)
	const sourceCount = 40
	for i := 0; i < sourceCount; i++ {
		resourceID := fmt.Sprintf("r-scope-%02d", i)
		f.grantOperations(t, f.grantor, resourceID, "query_data")
		if _, _, err := f.service.Grant(t.Context(), f.request(
			fmt.Sprintf("source-scope-%02d", i), fmt.Sprintf("ot-scope-%02d", i), resourceID)); err != nil {
			t.Fatal(err)
		}
	}

	var sourceRows atomic.Int64
	callbackName := "test:count-proxy-source-rows"
	if err := f.db.Callback().Query().After("gorm:query").Register(callbackName, func(db *gorm.DB) {
		if db.Statement.Table == "proxy_grant_source" {
			sourceRows.Add(db.Statement.RowsAffected)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.db.Callback().Query().Remove(callbackName) })

	allowed, err := f.enforcer.Check(f.proxyID, "resource", "r-scope-07", "query_data")
	if err != nil || !allowed {
		t.Fatalf("proxy allowed = %v err=%v, want true", allowed, err)
	}
	if got := sourceRows.Load(); got != 1 {
		t.Fatalf("proxy sources read for one check = %d, want 1 of %d", got, sourceCount)
	}

	sourceRows.Store(0)
	refs := []authz.ResourceRef{{Type: "resource", ID: "r-scope-03"}, {Type: "resource", ID: "r-scope-11"}}
	filtered, err := f.enforcer.FilterResourceOps(f.proxyID, refs, []string{"query_data"}, []string{"query_data"})
	if err != nil || len(filtered) != len(refs) {
		t.Fatalf("filtered = %+v err=%v, want %d resources", filtered, err, len(refs))
	}
	if got := sourceRows.Load(); got != int64(len(refs)) {
		t.Fatalf("proxy sources read for a %d-resource filter = %d, want %d", len(refs), got, len(refs))
	}

	// A resource the proxy has no source for stays denied.
	f.grantOperations(t, f.proxyID, "r-unsourced", "query_data")
	if allowed, err := f.enforcer.Check(f.proxyID, "resource", "r-unsourced", "query_data"); err != nil || allowed {
		t.Fatalf("unsourced proxy allowed = %v err=%v, want false", allowed, err)
	}
}

func TestSyncPreservesValidHistoricalDelegator(t *testing.T) {
	f := newFixture(t)
	f.grantOperations(t, f.grantor, "r-1", "query_data")
	request := f.request("source-preserve", "ot-preserve", "r-1")
	if _, _, err := f.service.Grant(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	const editor = "builder-without-data"
	if err := f.db.Create(&model.User{ID: editor, Account: editor, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	preflight := request
	preflight.GrantorID = editor
	decision, err := f.service.Check(t.Context(), preflight)
	if err != nil || !decision.Allowed {
		t.Fatalf("historical Check() = (%+v, %v), want allowed", decision, err)
	}
	result, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: editor, Sources: []proxygrant.SourceSpec{request.Source},
	})
	if err != nil || result.Unchanged != 1 || result.Transferred != 0 {
		t.Fatalf("historical Sync() = (%+v, %v)", result, err)
	}
	var source model.ProxyGrantSource
	if err := f.db.First(&source, "source_id = ?", request.Source.SourceID).Error; err != nil {
		t.Fatal(err)
	}
	if source.GrantedBy != f.grantor {
		t.Fatalf("source delegator = %q, want original %q", source.GrantedBy, f.grantor)
	}
}

func TestGrantTransfersInvalidHistoricalDelegator(t *testing.T) {
	f := newFixture(t)
	f.grantOperations(t, f.grantor, "r-1", "query_data")
	request := f.request("source-grant-transfer", "ot-grant-transfer", "r-1")
	if _, _, err := f.service.Grant(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if err := f.enforcer.RevokeObjectPermission(f.grantor, "resource", "r-1", "query_data"); err != nil {
		t.Fatal(err)
	}

	const replacement = "builder-grant-replacement"
	if err := f.db.Create(&model.User{ID: replacement, Account: replacement, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	f.grantOperations(t, replacement, "r-1", "query_data")
	request.GrantorID = replacement
	source, changed, err := f.service.Grant(t.Context(), request)
	if err != nil || !changed || source.GrantedBy != replacement {
		t.Fatalf("replacement Grant() = (%+v, %v, %v)", source, changed, err)
	}
	assertAllowed(t, f, true)
}

func TestGrantPreservesValidHistoricalDelegator(t *testing.T) {
	f := newFixture(t)
	f.grantOperations(t, f.grantor, "r-1", "query_data")
	request := f.request("source-grant-preserve", "ot-grant-preserve", "r-1")
	if _, _, err := f.service.Grant(t.Context(), request); err != nil {
		t.Fatal(err)
	}

	const editor = "builder-grant-without-data"
	if err := f.db.Create(&model.User{ID: editor, Account: editor, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	request.GrantorID = editor
	source, changed, err := f.service.Grant(t.Context(), request)
	if err != nil || changed || source.GrantedBy != f.grantor {
		t.Fatalf("historical Grant() = (%+v, %v, %v)", source, changed, err)
	}
}

func TestReconcileReportsInvalidSourceAndSyncRestoresMaterialization(t *testing.T) {
	f := newFixture(t)
	f.grantOperations(t, f.grantor, "r-1", "query_data")
	request := f.request("source-reconcile-invalid", "ot-reconcile-invalid", "r-1")
	if _, _, err := f.service.Grant(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if err := f.enforcer.RevokeObjectPermission(f.grantor, "resource", "r-1", "query_data"); err != nil {
		t.Fatal(err)
	}
	result, err := f.service.Reconcile(t.Context(), proxygrant.ReconcileRequest{
		ProxyAccountID: f.proxyID, RequestedBy: "system:reconcile",
	})
	if err != nil || result.InvalidSources != 1 || result.PoliciesRemoved != 1 {
		t.Fatalf("invalid Reconcile() = (%+v, %v)", result, err)
	}
	assertAllowed(t, f, false)

	f.grantOperations(t, f.grantor, "r-1", "query_data")
	syncResult, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, Sources: []proxygrant.SourceSpec{request.Source},
	})
	if err != nil || syncResult.Unchanged != 1 {
		t.Fatalf("restoring Sync() = (%+v, %v)", syncResult, err)
	}
	assertAllowed(t, f, true)
}

func TestRevokingBindingPreservesActiveManualSource(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	binding, _, err := f.service.Grant(t.Context(), f.request("source-binding", "ot-binding", "r-1"))
	if err != nil {
		t.Fatal(err)
	}
	manualRequest := f.request("source-manual", "manual-ticket", "r-1")
	manualRequest.Source.SourceType = proxygrant.SourceTypeManual
	manualRequest.Source.BindingType = "manual"
	manual, _, err := f.service.Grant(t.Context(), manualRequest)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.service.Revoke(t.Context(), binding.ID, proxygrant.RevokeRequest{GrantorID: f.grantor}); err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, true)
	if _, _, err := f.service.Revoke(t.Context(), manual.ID, proxygrant.RevokeRequest{GrantorID: f.grantor}); err != nil {
		t.Fatal(err)
	}
	assertAllowed(t, f, false)
}

func TestFullBindingSyncPreservesManualSource(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	binding := f.request("source-binding", "ot-binding", "r-1")
	if _, _, err := f.service.Grant(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	manualRequest := f.request("source-manual", "manual-ticket", "r-1")
	manualRequest.Source.SourceType = proxygrant.SourceTypeManual
	manualRequest.Source.BindingType = "manual"
	manual, _, err := f.service.Grant(t.Context(), manualRequest)
	if err != nil {
		t.Fatal(err)
	}

	result, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor,
	})
	if err != nil || result.Revoked != 1 || len(result.Sources) != 0 {
		t.Fatalf("empty binding Sync() = (%+v, %v)", result, err)
	}
	assertAllowed(t, f, true)
	var source model.ProxyGrantSource
	if err := f.db.First(&source, "id = ?", manual.ID).Error; err != nil {
		t.Fatal(err)
	}
	if source.LifecycleStatus != proxygrant.StatusActive {
		t.Fatalf("manual source status = %q, want active", source.LifecycleStatus)
	}
}

func TestDisabledProxyAllowsCleanupButRejectsNewSource(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	if _, _, err := f.service.Grant(t.Context(), f.request("source-1", "ot-1", "r-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := managedproxy.New(f.db).Disable(t.Context(), f.proxyID); err != nil {
		t.Fatal(err)
	}

	cleanup, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor,
	})
	if err != nil || cleanup.Revoked != 1 {
		t.Fatalf("disabled proxy cleanup Sync() = (%+v, %v)", cleanup, err)
	}
	assertAllowed(t, f, false)

	_, err = f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor,
		Sources: []proxygrant.SourceSpec{f.request("source-2", "ot-2", "r-1").Source},
	})
	if !errors.Is(err, proxygrant.ErrProxyInactive) {
		t.Fatalf("disabled proxy addition error = %v, want proxy inactive", err)
	}
}

func TestSyncPreflightRejectsWholeSetOnUnauthorizedTarget(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	good := f.request("source-good", "ot-good", "r-1").Source
	bad := f.request("source-bad", "ot-bad", "r-2").Source

	_, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, Sources: []proxygrant.SourceSpec{good, bad},
	})
	if !errors.Is(err, proxygrant.ErrForbidden) {
		t.Fatalf("Sync() error = %v, want forbidden", err)
	}
	var sources, markers int64
	if err := f.db.Model(&model.ProxyGrantSource{}).Count(&sources).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&model.ProxyGrantPolicy{}).Count(&markers).Error; err != nil {
		t.Fatal(err)
	}
	if sources != 0 || markers != 0 {
		t.Fatalf("failed sync left sources=%d markers=%d", sources, markers)
	}
	assertAllowed(t, f, false)
}

func TestAuditFailureRollsBackSourceAndPolicy(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	if err := f.db.Migrator().DropTable(&model.ProxyGrantAuditLog{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.service.Grant(t.Context(), f.request("source-rollback", "ot-rollback", "r-1")); err == nil {
		t.Fatal("Grant() succeeded with missing audit table")
	}
	var sources int64
	if err := f.db.Model(&model.ProxyGrantSource{}).Count(&sources).Error; err != nil {
		t.Fatal(err)
	}
	if sources != 0 {
		t.Fatalf("failed transaction left %d sources", sources)
	}
	assertAllowed(t, f, false)
}

func TestSyncRejectsLateGenerationWithoutRestoringRevokedSources(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-old", "query_data")
	f.authorize(t, "r-new", "query_data")
	oldSource := f.request("source-old", "ot-1", "r-old").Source
	newSource := f.request("source-new", "ot-1", "r-new").Source

	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 2,
		SnapshotVersion: "sha256:new", Sources: []proxygrant.SourceSpec{newSource},
	}); err != nil {
		t.Fatalf("newer Sync() error = %v", err)
	}
	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 2,
		SnapshotVersion: "sha256:different", Sources: []proxygrant.SourceSpec{oldSource},
	}); !errors.Is(err, proxygrant.ErrStaleSync) {
		t.Fatalf("same-generation, different snapshot Sync() error = %v, want ErrStaleSync", err)
	}
	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 1,
		SnapshotVersion: "sha256:old", Sources: []proxygrant.SourceSpec{oldSource},
	}); !errors.Is(err, proxygrant.ErrStaleSync) {
		t.Fatalf("late Sync() error = %v, want ErrStaleSync", err)
	}
	oldAllowed, err := f.enforcer.Check(f.proxyID, "resource", "r-old", "query_data")
	if err != nil || oldAllowed {
		t.Fatalf("old source allowed = %v, err = %v", oldAllowed, err)
	}
	newAllowed, err := f.enforcer.Check(f.proxyID, "resource", "r-new", "query_data")
	if err != nil || !newAllowed {
		t.Fatalf("new source allowed = %v, err = %v", newAllowed, err)
	}
	var mapping model.ManagedProxyAccount
	if err := f.db.First(&mapping, "proxy_account_id = ?", f.proxyID).Error; err != nil {
		t.Fatal(err)
	}
	if mapping.GrantSyncGeneration != 2 || mapping.GrantSnapshotVersion != "sha256:new" {
		t.Fatalf("fence = (%d, %q), want (2, sha256:new)", mapping.GrantSyncGeneration, mapping.GrantSnapshotVersion)
	}
}

func TestFullSyncAndReconcileAreIdempotent(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	one := f.request("source-1", "ot-1", "r-1").Source
	two := f.request("source-2", "ot-2", "r-1").Source

	first, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, Sources: []proxygrant.SourceSpec{one, two},
	})
	if err != nil || first.Added != 2 || len(first.Sources) != 2 {
		t.Fatalf("first Sync() = (%+v, %v)", first, err)
	}
	replay, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, Sources: []proxygrant.SourceSpec{one, two},
	})
	if err != nil || replay.Added != 0 || replay.Revoked != 0 || replay.Unchanged != 2 {
		t.Fatalf("replayed Sync() = (%+v, %v)", replay, err)
	}

	if err := f.enforcer.RevokeObjectPermission(f.proxyID, "resource", "r-1", "query_data"); err != nil {
		t.Fatal(err)
	}
	repaired, err := f.service.Reconcile(t.Context(), proxygrant.ReconcileRequest{ProxyAccountID: f.proxyID, RequestedBy: "system:reconcile"})
	if err != nil || repaired.PoliciesRestored != 1 {
		t.Fatalf("restore Reconcile() = (%+v, %v)", repaired, err)
	}
	assertAllowed(t, f, true)

	empty, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{ProxyAccountID: f.proxyID, GrantorID: f.grantor})
	if err != nil || empty.Revoked != 2 || len(empty.Sources) != 0 {
		t.Fatalf("empty Sync() = (%+v, %v)", empty, err)
	}
	assertAllowed(t, f, false)
	replayEmpty, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{ProxyAccountID: f.proxyID, GrantorID: f.grantor})
	if err != nil || replayEmpty.Added != 0 || replayEmpty.Revoked != 0 {
		t.Fatalf("replayed empty Sync() = (%+v, %v)", replayEmpty, err)
	}
}

func TestCheckDeltaIsReadOnlyAndSyncDeltaAppliesFencedTransition(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-old", "query_data")
	f.authorize(t, "r-new", "query_data")
	oldSource := f.request("source-old", "ot-old", "r-old").Source
	newSource := f.request("source-new", "ot-new", "r-new").Source

	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 1,
		SnapshotVersion: "sha256:base", Sources: []proxygrant.SourceSpec{oldSource},
	}); err != nil {
		t.Fatal(err)
	}
	var auditsBefore int64
	if err := f.db.Model(&model.ProxyGrantAuditLog{}).Count(&auditsBefore).Error; err != nil {
		t.Fatal(err)
	}

	checked, err := f.service.CheckDelta(t.Context(), proxygrant.DeltaCheckRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor,
		Upserts: []proxygrant.SourceSpec{newSource}, Removals: []proxygrant.SourceSpec{oldSource},
	})
	if err != nil || len(checked.DeniedSources) != 0 || len(checked.ResolvedSources) != 1 ||
		checked.ResolvedSources[0].GrantedBy != f.grantor {
		t.Fatalf("CheckDelta() = (%+v, %v)", checked, err)
	}
	var auditsAfter int64
	if err := f.db.Model(&model.ProxyGrantAuditLog{}).Count(&auditsAfter).Error; err != nil {
		t.Fatal(err)
	}
	if auditsAfter != auditsBefore {
		t.Fatalf("CheckDelta() audit count = %d, want unchanged %d", auditsAfter, auditsBefore)
	}

	result, err := f.service.SyncDelta(t.Context(), proxygrant.DeltaSyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 2,
		BaseSnapshotVersion: "sha256:base", TargetSnapshotVersion: "sha256:target",
		Upserts: []proxygrant.SourceSpec{newSource}, Removals: []proxygrant.SourceSpec{oldSource},
	})
	if err != nil || result.Added != 1 || result.Revoked != 1 {
		t.Fatalf("SyncDelta() = (%+v, %v)", result, err)
	}
	oldAllowed, err := f.enforcer.Check(f.proxyID, "resource", "r-old", "query_data")
	if err != nil || oldAllowed {
		t.Fatalf("old source allowed = %v, err = %v", oldAllowed, err)
	}
	newAllowed, err := f.enforcer.Check(f.proxyID, "resource", "r-new", "query_data")
	if err != nil || !newAllowed {
		t.Fatalf("new source allowed = %v, err = %v", newAllowed, err)
	}

	replay, err := f.service.SyncDelta(t.Context(), proxygrant.DeltaSyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 2,
		BaseSnapshotVersion: "sha256:base", TargetSnapshotVersion: "sha256:target",
		Upserts: []proxygrant.SourceSpec{newSource}, Removals: []proxygrant.SourceSpec{oldSource},
	})
	if err != nil || replay.Added != 0 || replay.Revoked != 0 {
		t.Fatalf("replayed SyncDelta() = (%+v, %v)", replay, err)
	}
	_, err = f.service.SyncDelta(t.Context(), proxygrant.DeltaSyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 3,
		BaseSnapshotVersion: "sha256:wrong", TargetSnapshotVersion: "sha256:next",
	})
	if !errors.Is(err, proxygrant.ErrSnapshotConflict) {
		t.Fatalf("conflicting SyncDelta() error = %v, want ErrSnapshotConflict", err)
	}
	if _, err := f.service.SyncDelta(t.Context(), proxygrant.DeltaSyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 3,
		BaseSnapshotVersion: "sha256:base", TargetSnapshotVersion: "sha256:target",
	}); err != nil {
		t.Fatalf("advanced replay SyncDelta() error = %v", err)
	}
	var mapping model.ManagedProxyAccount
	if err := f.db.First(&mapping, "proxy_account_id = ?", f.proxyID).Error; err != nil {
		t.Fatal(err)
	}
	if mapping.GrantSyncGeneration != 3 || mapping.GrantSnapshotVersion != "sha256:target" {
		t.Fatalf("delta fence = (%d, %q)", mapping.GrantSyncGeneration, mapping.GrantSnapshotVersion)
	}
}

func TestCheckDeltaAuditsDenialAndDoesNotReuseRemovedDelegator(t *testing.T) {
	f := newFixture(t)
	const historical = "grantor-historical"
	if err := f.db.Create(&model.User{ID: historical, Account: historical, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	f.grantOperations(t, historical, "r-1", "query_data")
	oldSource := f.request("source-old", "ot-old", "r-1").Source
	newSource := f.request("source-new", "ot-new", "r-1").Source
	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: historical, SyncGeneration: 1,
		SnapshotVersion: "sha256:base", Sources: []proxygrant.SourceSpec{oldSource},
	}); err != nil {
		t.Fatal(err)
	}

	checked, err := f.service.CheckDelta(t.Context(), proxygrant.DeltaCheckRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor,
		Upserts: []proxygrant.SourceSpec{newSource}, Removals: []proxygrant.SourceSpec{oldSource},
	})
	if err != nil || len(checked.DeniedSources) != 1 || checked.DeniedSources[0].SourceID != newSource.SourceID {
		t.Fatalf("CheckDelta() = (%+v, %v), want denied replacement", checked, err)
	}
	var audit model.ProxyGrantAuditLog
	if err := f.db.Where("action = ? AND decision = ? AND source_id = ?",
		"check_delta", "deny", newSource.SourceID).First(&audit).Error; err != nil {
		t.Fatalf("load CheckDelta denial audit: %v", err)
	}
}

func TestPureRemovalDeltaFailureAuditsRemovedSource(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	source := f.request("source-1", "ot-1", "r-1").Source
	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 1,
		SnapshotVersion: "sha256:base", Sources: []proxygrant.SourceSpec{source},
	}); err != nil {
		t.Fatal(err)
	}

	_, err := f.service.SyncDelta(t.Context(), proxygrant.DeltaSyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 2,
		BaseSnapshotVersion: "sha256:wrong", TargetSnapshotVersion: "sha256:target",
		Removals: []proxygrant.SourceSpec{source},
	})
	if !errors.Is(err, proxygrant.ErrSnapshotConflict) {
		t.Fatalf("SyncDelta() error = %v, want ErrSnapshotConflict", err)
	}
	var audit model.ProxyGrantAuditLog
	if err := f.db.Where("action = ? AND decision = ? AND source_id = ?",
		"sync_delta", "deny", source.SourceID).First(&audit).Error; err != nil {
		t.Fatalf("load pure-removal denial audit: %v", err)
	}
}

func TestTouchedOnlyDeltaTransfersInvalidHistoricalDelegatorWithoutChangingSnapshot(t *testing.T) {
	f := newFixture(t)
	const historical = "grantor-historical"
	if err := f.db.Create(&model.User{ID: historical, Account: historical, Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	f.grantOperations(t, historical, "r-1", "query_data")
	f.grantOperations(t, f.grantor, "r-1", "query_data")
	source := f.request("source-1", "ot-1", "r-1").Source
	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: historical, SyncGeneration: 1,
		SnapshotVersion: "sha256:base", Sources: []proxygrant.SourceSpec{source},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.enforcer.RevokeObjectPermission(historical, "resource", "r-1", "query_data"); err != nil {
		t.Fatal(err)
	}

	checked, err := f.service.CheckDelta(t.Context(), proxygrant.DeltaCheckRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, Upserts: []proxygrant.SourceSpec{source},
	})
	if err != nil || len(checked.ResolvedSources) != 1 || checked.ResolvedSources[0].GrantedBy != f.grantor {
		t.Fatalf("CheckDelta() = (%+v, %v)", checked, err)
	}
	result, err := f.service.SyncDelta(t.Context(), proxygrant.DeltaSyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 2,
		BaseSnapshotVersion: "sha256:base", TargetSnapshotVersion: "sha256:base",
		Upserts: []proxygrant.SourceSpec{source},
	})
	if err != nil || result.Transferred != 1 {
		t.Fatalf("SyncDelta() = (%+v, %v)", result, err)
	}
	var row model.ProxyGrantSource
	if err := f.db.First(&row, "proxy_account_id = ? AND source_id = ?", f.proxyID, source.SourceID).Error; err != nil {
		t.Fatal(err)
	}
	if row.GrantedBy != f.grantor {
		t.Fatalf("touched source granted_by = %q, want %q", row.GrantedBy, f.grantor)
	}
	var mapping model.ManagedProxyAccount
	if err := f.db.First(&mapping, "proxy_account_id = ?", f.proxyID).Error; err != nil {
		t.Fatal(err)
	}
	if mapping.GrantSyncGeneration != 2 || mapping.GrantSnapshotVersion != "sha256:base" {
		t.Fatalf("touched fence = (%d, %q)", mapping.GrantSyncGeneration, mapping.GrantSnapshotVersion)
	}
}

func TestDeltaRemovalCannotCrossManagedNetworkOrBindingIdentity(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	source := f.request("source-1", "ot-1", "r-1").Source
	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 1,
		SnapshotVersion: "sha256:base", Sources: []proxygrant.SourceSpec{source},
	}); err != nil {
		t.Fatal(err)
	}

	crossNetwork := source
	crossNetwork.KNID = "kn-other"
	if _, err := f.service.CheckDelta(t.Context(), proxygrant.DeltaCheckRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor,
		Removals: []proxygrant.SourceSpec{crossNetwork},
	}); !errors.Is(err, proxygrant.ErrForbidden) {
		t.Fatalf("cross-network CheckDelta() error = %v, want ErrForbidden", err)
	}

	wrongBinding := source
	wrongBinding.BindingID = "ot-other"
	if _, err := f.service.SyncDelta(t.Context(), proxygrant.DeltaSyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: f.grantor, SyncGeneration: 2,
		BaseSnapshotVersion: "sha256:base", TargetSnapshotVersion: "sha256:target",
		Removals: []proxygrant.SourceSpec{wrongBinding},
	}); !errors.Is(err, proxygrant.ErrInvalidRequest) {
		t.Fatalf("mismatched-binding SyncDelta() error = %v, want ErrInvalidRequest", err)
	}
}

func TestConcurrentGrantReplayCreatesOneSourceAndPolicy(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	sqlDB, err := f.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)

	const callers = 12
	start := make(chan struct{})
	errs := make(chan error, callers)
	ids := make(chan string, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			source, _, err := f.service.Grant(t.Context(), f.request("source-concurrent", "ot-concurrent", "r-1"))
			errs <- err
			if source != nil {
				ids <- source.ID
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	close(ids)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Grant() error = %v", err)
		}
	}
	unique := map[string]bool{}
	for id := range ids {
		unique[id] = true
	}
	if len(unique) != 1 {
		t.Fatalf("source ids = %v, want one", unique)
	}
	var sources, policies int64
	if err := f.db.Model(&model.ProxyGrantSource{}).Count(&sources).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&gormadapterRule{}).Where("ptype = ? AND v0 = ? AND v1 = ? AND v2 = ?",
		"p", f.proxyID, "resource:r-1", "query_data").Count(&policies).Error; err != nil {
		t.Fatal(err)
	}
	if sources != 1 || policies != 1 {
		t.Fatalf("concurrent replay left sources=%d policies=%d", sources, policies)
	}
}

func TestCheckDenialIsAuditedWithoutMutation(t *testing.T) {
	f := newFixture(t)
	result, err := f.service.Check(t.Context(), f.request("source-check", "ot-check", "r-1"))
	if err != nil || result.Allowed || result.Reason == "" {
		t.Fatalf("Check() = (%+v, %v)", result, err)
	}
	var audit model.ProxyGrantAuditLog
	if err := f.db.Last(&audit).Error; err != nil {
		t.Fatal(err)
	}
	if audit.Decision != "deny" || audit.GrantorID != f.grantor || audit.ProxyAccountID != f.proxyID {
		t.Fatalf("audit = %+v", audit)
	}
}

func TestRevokeAndEmptySyncDenialsAreAudited(t *testing.T) {
	f := newFixture(t)
	f.authorize(t, "r-1", "query_data")
	source, _, err := f.service.Grant(t.Context(), f.request("source-audit", "ot-audit", "r-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.service.Revoke(t.Context(), source.ID, proxygrant.RevokeRequest{GrantorID: "missing-grantor"}); !errors.Is(err, proxygrant.ErrForbidden) {
		t.Fatalf("denied Revoke() error = %v, want forbidden", err)
	}
	if _, err := f.service.Sync(t.Context(), proxygrant.SyncRequest{
		ProxyAccountID: f.proxyID, GrantorID: "missing-grantor",
	}); !errors.Is(err, proxygrant.ErrForbidden) {
		t.Fatalf("denied empty Sync() error = %v, want forbidden", err)
	}
	var audits []model.ProxyGrantAuditLog
	if err := f.db.Where("decision = ?", "deny").Order("action").Find(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if len(audits) != 2 || audits[0].Action != "revoke" || audits[1].Action != "sync" ||
		audits[0].SourceID != "source-audit" {
		t.Fatalf("denial audits = %+v", audits)
	}
}

func assertAllowed(t *testing.T, f fixture, want bool) {
	t.Helper()
	allowed, err := f.enforcer.Check(f.proxyID, "resource", "r-1", "query_data")
	if err != nil || allowed != want {
		t.Fatalf("proxy allowed = %v err=%v, want %v", allowed, err, want)
	}
	operations, err := f.enforcer.AllowedOps(f.proxyID, "resource", "r-1", []string{"query_data"})
	listed := len(operations) == 1 && operations[0] == "query_data"
	if err != nil || listed != want {
		t.Fatalf("proxy operations = %v err=%v, want query_data listed=%v", operations, err, want)
	}
	filtered, err := f.enforcer.FilterResourceOps(f.proxyID,
		[]authz.ResourceRef{{Type: "resource", ID: "r-1"}}, []string{"query_data"}, []string{"query_data"})
	visible := len(filtered) == 1 && len(filtered[0].Operations) == 1 && filtered[0].Operations[0] == "query_data"
	if err != nil || visible != want {
		t.Fatalf("proxy filtered resources = %v err=%v, want visible=%v", filtered, err, want)
	}
}

// gormadapterRule mirrors the public adapter table without importing adapter
// internals into test assertions.
type gormadapterRule struct {
	ID    uint `gorm:"primaryKey"`
	Ptype string
	V0    string
	V1    string
	V2    string
}

func (gormadapterRule) TableName() string { return "casbin_rule" }
