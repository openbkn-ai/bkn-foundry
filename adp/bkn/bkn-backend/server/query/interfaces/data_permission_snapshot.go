// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"context"
	"fmt"
	"sort"
)

type dataPermissionSnapshotKey struct{}
type legacyDataPermissionsKey struct{}

// WithLegacyDataPermissions keeps an oversized request on the guarded legacy
// endpoints instead of mixing multiple independent combined decisions.
func WithLegacyDataPermissions(ctx context.Context) context.Context {
	return context.WithValue(ctx, legacyDataPermissionsKey{}, true)
}
func LegacyDataPermissionsOnly(ctx context.Context) bool {
	value, _ := ctx.Value(legacyDataPermissionsKey{}).(bool)
	return value
}

// DataPermissionSnapshot is request-local. A caller cannot reuse it for a
// different identity, model, or set of query objects.
type DataPermissionSnapshot struct {
	Caller   AccountInfo
	Items    []DataPermissionsRequestItem
	Models   map[string]ObjectType
	Response DataPermissionsResponse
}

func WithDataPermissionSnapshot(ctx context.Context, snapshot *DataPermissionSnapshot) context.Context {
	if snapshot == nil {
		return ctx
	}
	return context.WithValue(ctx, dataPermissionSnapshotKey{}, snapshot)
}

func DataPermissionSnapshotFromContext(ctx context.Context) *DataPermissionSnapshot {
	snapshot, _ := ctx.Value(dataPermissionSnapshotKey{}).(*DataPermissionSnapshot)
	return snapshot
}

// ResolveDataPermissionSnapshot obtains one complete batch, including row-only
// object types. Oversized requests keep the legacy path, which Safe refuses
// whenever any of the requested objects is controlled.
func ResolveDataPermissionSnapshot(ctx context.Context, resolver DataPermissionsService, objects []ObjectType) (*DataPermissionSnapshot, error) {
	if existing := DataPermissionSnapshotFromContext(ctx); existing != nil {
		for _, object := range objects {
			if _, err := existing.ObjectDecision(ctx, object); err != nil {
				return nil, err
			}
		}
		return existing, nil
	}
	if LegacyDataPermissionsOnly(ctx) || resolver == nil || len(objects) == 0 || len(objects) > MaxDataPermissionObjects {
		return nil, nil
	}
	caller, ok := RowFilterCallerFromContext(ctx)
	if !ok || (caller.Type != "user" && caller.Type != "realname") {
		// The historical property-only metadata contract supports application
		// accounts. Controlled objects still fail closed on that interface.
		return nil, nil
	}
	byRef := map[string]DataPermissionsRequestItem{}
	models := map[string]ObjectType{}
	total := 0
	for _, object := range objects {
		if len(object.DataProperties) > MaxDataPermissionPropertiesPerObject {
			return nil, nil
		}
		ref := object.KNID + "/" + object.OTID
		if _, found := byRef[ref]; found {
			continue
		}
		version, err := DataPolicyModelVersion(ctx, object)
		if err != nil {
			return nil, err
		}
		properties := make([]string, 0, len(object.DataProperties))
		for _, property := range object.DataProperties {
			properties = append(properties, property.Name)
		}
		sort.Strings(properties)
		total += len(properties)
		if total > MaxDataPermissionProperties {
			return nil, nil
		}
		models[ref] = object
		byRef[ref] = DataPermissionsRequestItem{
			PropertyLevelsRequestItem: PropertyLevelsRequestItem{ObjectTypeRef: ref, Properties: properties},
			ModelVersion:              version,
		}
	}
	refs := make([]string, 0, len(byRef))
	for ref := range byRef {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	items := make([]DataPermissionsRequestItem, 0, len(refs))
	for _, ref := range refs {
		items = append(items, byRef[ref])
	}
	response, err := resolver.ResolveDataPermissions(ctx, items, "")
	if err != nil {
		return nil, err
	}
	if len(response.Entries) != len(items) || response.DecisionDigest == "" {
		return nil, fmt.Errorf("incomplete data permission snapshot")
	}
	return &DataPermissionSnapshot{Caller: caller, Items: items, Models: models, Response: response}, nil
}

func (s *DataPermissionSnapshot) ObjectDecision(ctx context.Context, object ObjectType) (DataPermissionsEntry, error) {
	caller, ok := RowFilterCallerFromContext(ctx)
	if !ok || caller != s.Caller {
		return DataPermissionsEntry{}, fmt.Errorf("data permission snapshot caller mismatch")
	}
	ref := object.KNID + "/" + object.OTID
	version, err := DataPolicyModelVersion(ctx, object)
	if err != nil {
		return DataPermissionsEntry{}, err
	}
	for i, item := range s.Items {
		if item.ObjectTypeRef != ref {
			continue
		}
		if item.ModelVersion != version {
			return DataPermissionsEntry{}, fmt.Errorf("data permission snapshot model mismatch")
		}
		entry := s.Response.Entries[i]
		if entry.ObjectTypeRef != ref || len(entry.Properties) != len(object.DataProperties) {
			return DataPermissionsEntry{}, fmt.Errorf("data permission snapshot object mismatch")
		}
		byName := map[string]PropertyAccessDecision{}
		for _, property := range entry.Properties {
			byName[property.Name] = property
		}
		entry.Properties = make([]PropertyAccessDecision, 0, len(object.DataProperties))
		for _, property := range object.DataProperties {
			decision, found := byName[property.Name]
			if !found {
				return DataPermissionsEntry{}, fmt.Errorf("data permission snapshot property mismatch")
			}
			entry.Properties = append(entry.Properties, decision)
		}
		return entry, nil
	}
	return DataPermissionsEntry{}, fmt.Errorf("object is missing from data permission snapshot")
}
