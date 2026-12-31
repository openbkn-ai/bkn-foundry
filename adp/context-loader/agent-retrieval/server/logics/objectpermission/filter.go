// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package objectpermission applies ontology-query's effective property plan to
// Context Loader schema models.
package objectpermission

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// schemaFanOut bounds how many object-type schema reads run at once.
//
// The property plan is per object type and ontology-query publishes no batch
// route, so a network's worth of them is a fan-out either way; the only question
// was whether it ran serially. It did, at roughly 28ms a read, which a
// 1000-object network paid one read at a time -- 28 seconds, past every caller's
// timeout (#1877). Eight at a time keeps the wall clock proportional to the
// network without turning one get_kn_detail into a thousand simultaneous
// requests against the service that has to answer them.
const schemaFanOut = 8

// FilterObjectTypes clones and filters object types using the authorization-safe
// schema result from ontology-query. A missing or unknown decision is denied.
//
// The reads run concurrently but the answer does not depend on how they
// interleave: each object type is written back to its own slot, so the result
// keeps the caller's order, and the failure reported is the first one in that
// same order rather than the first to arrive.
func FilterObjectTypes(ctx context.Context, access interfaces.ObjectSchemaAccess, knID string,
	objectTypes []*interfaces.ObjectType) ([]*interfaces.ObjectType, error) {
	filtered, _, err := filterObjectTypes(ctx, access, knID, objectTypes, 0, "main", false)
	return filtered, err
}

// FilterObjectTypesBranch applies the permission plan from the same branch as
// the discovered object and metric definitions.
func FilterObjectTypesBranch(ctx context.Context, access interfaces.ObjectSchemaAccess, knID, branch string,
	objectTypes []*interfaces.ObjectType) ([]*interfaces.ObjectType, error) {
	filtered, _, err := filterObjectTypes(ctx, access, knID, objectTypes, 0, branch, false)
	return filtered, err
}

// FilterListedObjectTypesBranch is FilterObjectTypesBranch for a network's whole
// listing, read while someone may be editing it. An object type deleted after it
// was listed reads back 404 ObjectTypeNotFound; it keeps its summary with no
// properties -- the way an unbound one is kept -- instead of failing the read of
// every object type still there (#3496). The answer is the listing as it was
// read, not a fresh one.
//
// An object type whose bound Vega resource is gone reads back 404 DataSourceNotFound
// and is kept the same way, marked status "dangling" with the missing resource id
// (#3436). Only that 404 degrades: a refusal (401/403) or any other 4xx still fails
// the call, so a caller never reads a hidden resource as a missing one.
//
// When every schema read comes back that way, nothing tells a deleted network
// apart from deleted object types, so the call fails with the first one as before.
func FilterListedObjectTypesBranch(ctx context.Context, access interfaces.ObjectSchemaAccess, knID, branch string,
	objectTypes []*interfaces.ObjectType) ([]*interfaces.ObjectType, error) {
	filtered, _, err := filterObjectTypes(ctx, access, knID, objectTypes, 0, branch, true)
	return filtered, err
}

// FilterObjectTypesDegrading is FilterObjectTypes with a time limit on each
// schema read. A read that times out or meets a dependency fault (5xx or no
// HTTP answer at all) keeps its object type with no properties -- the way an
// unbound one is kept -- instead of failing every other object type with it,
// and its id is returned in degraded, in caller order. An explicit answer (4xx)
// still fails the call, as does the caller's own context ending.
//
// One schema read that never answered used to hold search_schema until the
// caller's own deadline cancelled it, discarding the reads that had finished
// (#1906). Properties stay fail-closed: a degraded object type exposes none.
func FilterObjectTypesDegrading(ctx context.Context, access interfaces.ObjectSchemaAccess, knID string,
	objectTypes []*interfaces.ObjectType, readTimeout time.Duration,
) (filtered []*interfaces.ObjectType, degraded []string, err error) {
	return filterObjectTypes(ctx, access, knID, objectTypes, readTimeout, "main", false)
}

// filterObjectTypes degrades transient read failures only when readTimeout is
// positive; zero keeps every failure fatal. keepGone keeps an object type whose
// schema read found it gone, with no properties.
func filterObjectTypes(ctx context.Context, access interfaces.ObjectSchemaAccess, knID string,
	objectTypes []*interfaces.ObjectType, readTimeout time.Duration, branch string, keepGone bool,
) ([]*interfaces.ObjectType, []string, error) {
	if access == nil {
		return objectTypes, nil, nil
	}

	// Cancelled as soon as one read fails: the answer is already lost, so the
	// reads still in flight are load on a dependency for a result nobody reads.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	filtered := make([]*interfaces.ObjectType, len(objectTypes))
	degraded := make([]bool, len(objectTypes))
	var mu sync.Mutex
	failure := struct {
		index int
		err   error
	}{index: -1}
	// The reads made and, of those, the ones that found their object type gone; the
	// first of those in caller order is the error when every read did.
	gone := struct {
		reads, count, index int
		err                 error
	}{index: -1}
	record := func(i int, err error) {
		mu.Lock()
		defer mu.Unlock()
		// Once one read has failed the rest are cancelled, and that cancellation is
		// our own doing -- recording it would bury the failure that caused it.
		if failure.err != nil && errors.Is(err, context.Canceled) {
			return
		}
		if failure.err == nil || i < failure.index {
			failure.index, failure.err = i, err
		}
	}

	var wg sync.WaitGroup
	tokens := make(chan struct{}, schemaFanOut)
queue:
	for i, objectType := range objectTypes {
		if ctx.Err() != nil {
			break queue
		}
		if objectType == nil {
			continue
		}
		// ontology-query builds no property plan for a binding of another kind. Keep the
		// object type discoverable, but expose no properties.
		noData := objectType.DataSource == nil || strings.TrimSpace(objectType.DataSource.ID) == ""
		if !noData && strings.TrimSpace(objectType.DataSource.Type) != "" && objectType.DataSource.Type != "resource" {
			filtered[i] = filterObjectType(objectType, nil)
			continue
		}
		select {
		case tokens <- struct{}{}:
		case <-ctx.Done():
			// A read has already failed, or the caller left. Either way this answer
			// is lost, so stop queueing reads someone would still have to serve.
			break queue
		}
		// A free slot and cancellation may both be ready in the select above.
		// Release the acquired slot instead of scheduling another schema read.
		if ctx.Err() != nil {
			<-tokens
			break queue
		}
		gone.reads++
		wg.Add(1)
		go func(i int, objectType *interfaces.ObjectType) {
			defer wg.Done()
			defer func() { <-tokens }()
			readCtx, cancelRead := ctx, context.CancelFunc(func() {})
			if readTimeout > 0 {
				readCtx, cancelRead = context.WithTimeout(ctx, readTimeout)
			}
			var schema *interfaces.ObjectTypeSchemaResp
			var err error
			if selected := strings.TrimSpace(branch); selected != "" && selected != "main" {
				branched, ok := access.(interfaces.BranchObjectSchemaAccess)
				if !ok {
					err = fmt.Errorf("branch-aware object schema permissions are unavailable for %q", selected)
				} else {
					schema, err = branched.GetObjectTypeSchemaBranch(readCtx, knID, selected, objectType.ID)
				}
			} else {
				schema, err = access.GetObjectTypeSchema(readCtx, knID, objectType.ID)
			}
			cancelRead()
			if noData {
				defer func() {
					if filtered[i] != nil {
						filtered[i].Status = interfaces.ObjectTypeStatusNoData
					}
				}()
			}
			var goneErr *interfaces.ObjectTypeSchemaGoneError
			switch {
			case err != nil && keepGone && errors.As(err, &goneErr) && goneErr.DataSourceGone:
				// The object type is there; the resource it is bound to is not. It is kept
				// as a marked summary, and does not count towards "the network is gone":
				// every resource of a network being missing is a dangling network, not a
				// deleted one.
				filtered[i] = markDangling(filterObjectType(objectType, nil))
				return
			case err != nil && keepGone && errors.As(err, &goneErr):
				filtered[i] = filterObjectType(objectType, nil)
				mu.Lock()
				gone.count++
				if gone.err == nil || i < gone.index {
					gone.index, gone.err = i, err
				}
				mu.Unlock()
				return
			case noData && refused(err):
				// An ontology-query from before object types without data had a schema refuses
				// every one of them, and the object type is still worth listing.
				filtered[i] = filterObjectType(objectType, nil)
				return
			case err != nil && readTimeout > 0 && ctx.Err() == nil && transientReadFailure(err):
				filtered[i] = filterObjectType(objectType, nil)
				degraded[i] = true
				return
			case err != nil:
				record(i, err)
			case schema == nil:
				record(i, fmt.Errorf("ontology-query returned an empty schema for object type %q", objectType.ID))
			default:
				filtered[i] = filterObjectType(objectType, schema.EffectivePermissions)
				return
			}
			cancel()
		}(i, objectType)
	}
	wg.Wait()

	if failure.err != nil {
		return nil, nil, failure.err
	}
	// No read failed, so an object type still missing means the caller's context
	// ended mid-fan-out. Saying so beats handing back a network whose model is
	// silently short a few concepts.
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if gone.count > 0 && gone.count == gone.reads {
		return nil, nil, gone.err
	}

	result := make([]*interfaces.ObjectType, 0, len(objectTypes))
	var degradedIDs []string
	for i, objectType := range filtered {
		if objectType != nil {
			result = append(result, objectType)
			if degraded[i] {
				degradedIDs = append(degradedIDs, objectType.ID)
			}
		}
	}
	return result, degradedIDs, nil
}

// markDangling marks an object type kept as a summary because its bound resource
// is gone. The id is the object type's own data source, which is what the read named.
func markDangling(objectType *interfaces.ObjectType) *interfaces.ObjectType {
	objectType.Status = interfaces.ObjectTypeStatusDangling
	objectType.DanglingReason = &interfaces.DanglingReason{
		Kind: interfaces.DanglingKindResourceNotFound, ResourceID: objectType.DataSource.ID,
	}
	return objectType
}

// DanglingObjectTypeIDs lists, in order, the object types marked dangling.
func DanglingObjectTypeIDs(objectTypes []*interfaces.ObjectType) []string {
	var ids []string
	for _, objectType := range objectTypes {
		if objectType != nil && objectType.Status == interfaces.ObjectTypeStatusDangling {
			ids = append(ids, objectType.ID)
		}
	}
	return ids
}

// transientReadFailure reports a schema read that gave no answer: it timed out,
// never reached ontology-query, or ontology-query answered 5xx. A 4xx is
// ontology-query's verdict on the request and is never treated as transient.
//
// Only a 5xx ontology-query actually sent counts: the HTTP client attaches the
// response body to those. A 500 raised here because an answer could not be
// decoded carries none, and a response contract that stopped matching is a
// fault to surface, not one to hide behind "retry later" on every call.
func transientReadFailure(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) {
		return true
	}
	var dependency *infraErr.DependencyError
	return httpErr.HTTPCode >= 500 && errors.As(err, &dependency) && dependency.Body != nil
}

// refused reports a read ontology-query answered with a 4xx.
func refused(err error) bool {
	status, ok := infraErr.HTTPStatus(err)
	return ok && status >= 400 && status < 500
}

func filterObjectType(source *interfaces.ObjectType,
	permissions map[string]interfaces.PropertyAccessLevel) *interfaces.ObjectType {
	filtered := *source
	filtered.EffectivePermissions = clonePermissions(permissions)
	filtered.DataProperties = make([]*interfaces.DataProperty, 0, len(source.DataProperties))
	for _, property := range source.DataProperties {
		if property == nil || !schemaVisible(permissions[property.Name]) {
			continue
		}
		copy := *property
		if permissions[property.Name] != interfaces.PropertyAccessFull {
			copy.ConditionOperations = nil
		}
		filtered.DataProperties = append(filtered.DataProperties, &copy)
	}
	filtered.PrimaryKeys = make([]string, 0, len(source.PrimaryKeys))
	for _, name := range source.PrimaryKeys {
		if schemaVisible(permissions[name]) {
			filtered.PrimaryKeys = append(filtered.PrimaryKeys, name)
		}
	}
	filtered.LogicProperties = make([]*interfaces.LogicPropertyDef, 0, len(source.LogicProperties))
	for _, property := range source.LogicProperties {
		if property != nil && logicPropertyVisible(property.Parameters, permissions) {
			copy := *property
			filtered.LogicProperties = append(filtered.LogicProperties, &copy)
		}
	}
	return &filtered
}

func schemaVisible(level interfaces.PropertyAccessLevel) bool {
	switch level {
	case interfaces.PropertyAccessSchema, interfaces.PropertyAccessMasked, interfaces.PropertyAccessFull:
		return true
	default:
		return false
	}
}

func logicPropertyVisible(parameters []interfaces.PropertyParameter,
	permissions map[string]interfaces.PropertyAccessLevel) bool {
	for _, parameter := range parameters {
		if parameter.ValueFrom != "property" {
			continue
		}
		name, ok := parameter.Value.(string)
		if !ok || name == "" || permissions[name] != interfaces.PropertyAccessFull {
			return false
		}
	}
	return true
}

func clonePermissions(source map[string]interfaces.PropertyAccessLevel) map[string]interfaces.PropertyAccessLevel {
	if len(source) == 0 {
		return nil
	}
	result := make(map[string]interfaces.PropertyAccessLevel, len(source))
	for name, level := range source {
		if schemaVisible(level) {
			result[name] = level
		}
	}
	return result
}

// OmitUnrestrictedPermissions drops an object type's effective_permissions when
// every property in it is full.
//
// The map names every property of every object type a second time, so on a
// network the caller may read in full it repeats "full" for each one and says
// nothing: a fifth of a summary on the supply sample, and 64% of one 1000-object
// network -- 103,464 entries, every one of them full (#1891). A map holding any
// schema, masked or absent entry is the one that tells the caller something, and
// it is kept whole.
//
// Absence therefore means "nothing here is restricted for you", or that there are
// no properties beside it to restrict.
//
// REST and MCP both call this helper, for the same reason they both call
// TrimObjectTypesToIndexBackedOps: one service answering one question about one
// network should not answer it two ways.
func OmitUnrestrictedPermissions(objectTypes []*interfaces.ObjectType) {
	for _, objectType := range objectTypes {
		if objectType == nil || len(objectType.EffectivePermissions) == 0 {
			continue
		}
		restricted := false
		for _, level := range objectType.EffectivePermissions {
			if level != interfaces.PropertyAccessFull {
				restricted = true
				break
			}
		}
		if !restricted {
			objectType.EffectivePermissions = nil
		}
	}
}

// WithUnrestrictedPermissionsOmitted returns detail as OmitUnrestrictedPermissions
// will leave it, without changing detail: the object types are shallow copies, so
// the answer can be measured before the evidence snapshot still sees every entry.
func WithUnrestrictedPermissionsOmitted(detail *interfaces.KnowledgeNetworkDetail) *interfaces.KnowledgeNetworkDetail {
	if detail == nil || detail.ObjectTypes == nil {
		return detail
	}
	view := *detail
	view.ObjectTypes = make([]*interfaces.ObjectType, len(detail.ObjectTypes))
	for i, objectType := range detail.ObjectTypes {
		if objectType != nil {
			copied := *objectType
			objectType = &copied
		}
		view.ObjectTypes[i] = objectType
	}
	OmitUnrestrictedPermissions(view.ObjectTypes)
	return &view
}

// TrimObjectTypesToIndexBackedOps keeps only operators whose availability
// cannot be inferred from the property type, and filterable only where it is
// false. REST and MCP both call this helper so their advertised schema stays
// byte-for-byte equivalent.
func TrimObjectTypesToIndexBackedOps(objectTypes []*interfaces.ObjectType) {
	for _, objectType := range objectTypes {
		if objectType == nil {
			continue
		}
		for _, property := range objectType.DataProperties {
			if property == nil {
				continue
			}
			var filtered []interfaces.KnOperationType
			for _, operation := range property.ConditionOperations {
				switch operation {
				case interfaces.KnOperationTypeMatch, interfaces.KnOperationTypeMultiMatch, interfaces.KnOperationTypeKnn:
					filtered = append(filtered, operation)
				}
			}
			property.ConditionOperations = filtered
			// The comparison operators left out above are derived from the property type,
			// which holds unless the data source refuses them all: that is the switch kept.
			property.Filterable = interfaces.OnlyUnfilterable(property.Filterable)
		}
	}
}
