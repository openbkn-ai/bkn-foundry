// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package logics

import (
	"context"
	"net/http"
	"strconv"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// ResolveReadBranch maps how a read names what it reads (the legacy branch parameter, or
// kn_version with draft_revision) to the storage branch. It serves bkn-backend's own HTTP
// handlers and the query routes alike. versioningEntitled is false when version management is
// not assembled or not licensed: a versioned network is then read at its running version only.
// Without a version service the named branch, main by default, is read as is.
func ResolveReadBranch(ctx context.Context, kvs interfaces.KNVersionService, versioningEntitled bool,
	knID string, req interfaces.KNBranchRequest) (*interfaces.KNResolvedBranch, error) {
	if !versioningEntitled {
		return ResolvePublishedBranch(ctx, knID, req)
	}
	if kvs == nil {
		branch := req.Branch
		if branch == "" {
			branch = interfaces.MAIN_BRANCH
		}
		return &interfaces.KNResolvedBranch{Branch: branch}, nil
	}
	return kvs.ResolveBranch(ctx, knID, req)
}

// ResolvePublishedBranch tracks a network's running branch when version management is
// unavailable. A versioned network is readable only at its running version, and not writable.
func ResolvePublishedBranch(ctx context.Context, knID string, req interfaces.KNBranchRequest) (*interfaces.KNResolvedBranch, error) {
	if interfaces.IsReservedBranch(req.Branch) || req.DraftRevision != nil {
		return nil, KNVersionEditionError(ctx)
	}
	branch := req.Branch
	if branch == "" {
		branch = interfaces.MAIN_BRANCH
	}
	resolved := &interfaces.KNResolvedBranch{Branch: branch}
	if KNVA != nil {
		state, err := KNVA.GetState(ctx, nil, knID, false)
		if err != nil {
			return nil, err
		}
		if state != nil {
			if req.Write || branch != interfaces.MAIN_BRANCH || req.KNVersion == interfaces.DRAFT_BRANCH {
				return nil, KNVersionEditionError(ctx)
			}
			resolved.Versioned = true
			if state.RunningVersion > 0 {
				resolved.Branch = interfaces.VersionBranch(state.RunningVersion)
				resolved.Version = strconv.Itoa(state.RunningVersion)
				resolved.Running = true
				resolved.RunningVersion = state.RunningVersion
			}
		}
	}
	if !resolved.Versioned {
		switch req.KNVersion {
		case "":
		case "running", interfaces.DRAFT_BRANCH, "1":
			if branch != interfaces.MAIN_BRANCH {
				return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
					berrors.BknBackend_KNVersion_InvalidVersion).WithErrorDetails("use either kn_version or branch, not both")
			}
		default:
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KNVersion_NotVersioned)
		}
		return resolved, nil
	}
	if req.KNVersion != "" && req.KNVersion != "running" && req.KNVersion != resolved.Version {
		return nil, KNVersionEditionError(ctx)
	}
	return resolved, nil
}
