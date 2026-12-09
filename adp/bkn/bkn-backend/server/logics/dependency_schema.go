// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package logics

import (
	"context"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// ReadDependencyResourceSchema applies publication preflight to the scoped
// binding before reading its resource schema. The boolean marks a controlled
// lookup so callers can report dependency failures separately from user denials.
func ReadDependencyResourceSchema(ctx context.Context, vega interfaces.VegaBackendService, resourceID, operation string) (*interfaces.VegaResource, bool, error) {
	controlled := interfaces.HasVerifiedDependencySources(ctx)
	if controlled {
		grantor, ok := interfaces.VerifiedDependencyAccount(ctx, "resource", resourceID, operation)
		if _, hasProxy := interfaces.ProxyAccountFromContext(ctx); !ok || hasProxy {
			return nil, controlled, interfaces.NewDependencyError("vega", "get_resource_schema", interfaces.DependencyInvalidResponse, 0)
		}
		ctx = interfaces.WithProxyAccount(ctx, grantor)
	}

	resource, err := vega.GetResourceSchema(ctx, resourceID, operation, controlled)
	return resource, controlled, err
}
