// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"fmt"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// This immutable adapter reuses the established property projection and row
// compiler without performing independent authorization requests.
type combinedObjectDecision struct {
	entry  interfaces.DataPermissionsEntry
	digest string
}

func (d combinedObjectDecision) ResolvePropertyLevels(ctx context.Context, items []interfaces.PropertyLevelsRequestItem) ([]interfaces.PropertyLevelsDecisionEntry, error) {
	if len(items) != 1 || items[0].ObjectTypeRef != d.entry.ObjectTypeRef ||
		len(items[0].Properties) != len(d.entry.Properties) {
		return nil, propertyDecisionUnavailable(ctx, fmt.Errorf("combined property decision shape mismatch"))
	}
	for i, property := range items[0].Properties {
		if d.entry.Properties[i].Name != property {
			return nil, propertyDecisionUnavailable(ctx, fmt.Errorf("combined property decision name mismatch"))
		}
	}
	return []interfaces.PropertyLevelsDecisionEntry{{
		ObjectTypeRef: d.entry.ObjectTypeRef, Properties: d.entry.Properties,
	}}, nil
}

func (ots *objectTypeService) resolveCombinedObjectDecision(ctx context.Context, object interfaces.ObjectType, expected string) (*combinedObjectDecision, error) {
	if snapshot := interfaces.DataPermissionSnapshotFromContext(ctx); snapshot != nil {
		entry, err := snapshot.ObjectDecision(ctx, object)
		if err != nil {
			return nil, propertyDecisionUnavailable(ctx, err)
		}
		if expected != "" {
			if ots.dataPermissions == nil {
				return nil, propertyDecisionUnavailable(ctx, fmt.Errorf("combined decision cannot be refreshed"))
			}
			response, err := ots.dataPermissions.ResolveDataPermissions(ctx, snapshot.Items, expected)
			if err != nil {
				return nil, err
			}
			if response.DecisionDigest != expected {
				return nil, propertyDecisionUnavailable(ctx, fmt.Errorf("combined decision changed"))
			}
		}
		return &combinedObjectDecision{entry: entry, digest: snapshot.Response.DecisionDigest}, nil
	}
	caller, human := interfaces.RowFilterCallerFromContext(ctx)
	if !human || (caller.Type != "user" && caller.Type != "realname") || interfaces.LegacyDataPermissionsOnly(ctx) || ots.dataPermissions == nil || len(object.DataProperties) > interfaces.MaxDataPermissionPropertiesPerObject {
		// Existing large unmanaged-model reads retain their batched property
		// requests. Safe's legacy endpoints reject controlled objects.
		if expected != "" {
			return nil, propertyDecisionUnavailable(ctx, fmt.Errorf("combined decision cannot be refreshed"))
		}
		return nil, nil
	}
	version, err := interfaces.DataPolicyModelVersion(ctx, object)
	if err != nil {
		return nil, propertyDecisionUnavailable(ctx, err)
	}
	names := make([]string, 0, len(object.DataProperties))
	for _, property := range object.DataProperties {
		names = append(names, property.Name)
	}
	ref := object.KNID + "/" + object.OTID
	response, err := ots.dataPermissions.ResolveDataPermissions(ctx, []interfaces.DataPermissionsRequestItem{{
		PropertyLevelsRequestItem: interfaces.PropertyLevelsRequestItem{ObjectTypeRef: ref, Properties: names},
		ModelVersion:              version,
	}}, expected)
	if err != nil {
		return nil, err
	}
	if len(response.Entries) != 1 || response.Entries[0].ObjectTypeRef != ref || response.DecisionDigest == "" ||
		(expected != "" && response.DecisionDigest != expected) {
		return nil, propertyDecisionUnavailable(ctx, fmt.Errorf("combined object decision mismatch"))
	}
	return &combinedObjectDecision{entry: response.Entries[0], digest: response.DecisionDigest}, nil
}
