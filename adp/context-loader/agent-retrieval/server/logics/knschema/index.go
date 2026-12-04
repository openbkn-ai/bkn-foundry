// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package knschema reads a network's concept model (object types, relation
// types and the network detail) for the discovery tools, on main or on a named
// branch.
package knschema

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
)

const defaultBranch = "main"

func discoveryBranch(branch string) string {
	if branch = strings.TrimSpace(branch); branch != "" {
		return branch
	}
	return defaultBranch
}

func branchReader(bkn interfaces.BknBackendAccess, branch string) (interfaces.BranchBknBackendAccess, error) {
	branched, ok := bkn.(interfaces.BranchBknBackendAccess)
	if !ok {
		return nil, fmt.Errorf("branch-aware schema discovery is unavailable for %q", branch)
	}
	return branched, nil
}

func NetworkDetailForBranch(ctx context.Context, bkn interfaces.BknBackendAccess, knID, branch string) (*interfaces.KnowledgeNetworkDetail, error) {
	if branch = discoveryBranch(branch); branch == defaultBranch {
		return bkn.GetKnowledgeNetworkDetail(ctx, knID)
	}
	reader, err := branchReader(bkn, branch)
	if err != nil {
		return nil, err
	}
	return reader.GetKnowledgeNetworkDetailBranch(ctx, knID, branch)
}

func ObjectTypesForBranch(ctx context.Context, bkn interfaces.BknBackendAccess, knID, branch string, offset, limit int) (*interfaces.ObjectTypePage, error) {
	if branch = discoveryBranch(branch); branch == defaultBranch {
		return bkn.ListObjectTypes(ctx, knID, offset, limit)
	}
	reader, err := branchReader(bkn, branch)
	if err != nil {
		return nil, err
	}
	return reader.ListObjectTypesBranch(ctx, knID, branch, offset, limit)
}

func ObjectTypeDetailForBranch(ctx context.Context, bkn interfaces.BknBackendAccess, knID, branch string, ids []string, includeDetail bool) ([]*interfaces.ObjectType, error) {
	if branch = discoveryBranch(branch); branch == defaultBranch {
		return bkn.GetObjectTypeDetail(ctx, knID, ids, includeDetail)
	}
	reader, err := branchReader(bkn, branch)
	if err != nil {
		return nil, err
	}
	return reader.GetObjectTypeDetailBranch(ctx, knID, branch, ids, includeDetail)
}

// objectTypeDefinitionBatch bounds the ids of one by-id read; they travel in the URL path.
const objectTypeDefinitionBatch = 50

// WithObjectTypeDefinitions replaces the object types of a network detail with their full
// definitions, read by id in batches and kept in the listing's order.
//
// bkn-backend lists a network's object types as summaries, without data properties, logic
// properties or primary keys, so get_kn_detail answered with none and its outline counted
// zero properties (#3412). The by-id read is the one get_object_types answers from, so both
// tools now show the same definition; property authorization still runs on the result.
//
// An object type deleted after the listing keeps its summary. bkn-backend answers a by-id
// read 404 as a whole when any id in it is gone, so such a batch is read again one id at a
// time and only the missing ids keep their summaries.
func WithObjectTypeDefinitions(ctx context.Context, bkn interfaces.BknBackendAccess, knID, branch string,
	listed []*interfaces.ObjectType) ([]*interfaces.ObjectType, error) {
	ids := make([]string, 0, len(listed))
	for _, objectType := range listed {
		if objectType != nil && objectType.ID != "" {
			ids = append(ids, objectType.ID)
		}
	}
	definitions := make(map[string]*interfaces.ObjectType, len(ids))
	for start := 0; start < len(ids); start += objectTypeDefinitionBatch {
		batch := ids[start:min(start+objectTypeDefinitionBatch, len(ids))]
		read, err := ObjectTypeDetailForBranch(ctx, bkn, knID, branch, batch, true)
		if objectTypeNotFound(err) && len(batch) > 1 {
			read, err = objectTypeDefinitionsOneByOne(ctx, bkn, knID, branch, batch)
		}
		if objectTypeNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, objectType := range read {
			if objectType != nil {
				definitions[objectType.ID] = objectType
			}
		}
	}
	result := make([]*interfaces.ObjectType, 0, len(listed))
	for _, objectType := range listed {
		if objectType == nil {
			continue
		}
		if definition, ok := definitions[objectType.ID]; ok {
			objectType = definition
		}
		result = append(result, objectType)
	}
	return result, nil
}

// objectTypeDefinitionsOneByOne reads each id on its own, skipping the ones that are gone.
func objectTypeDefinitionsOneByOne(ctx context.Context, bkn interfaces.BknBackendAccess, knID, branch string,
	ids []string) ([]*interfaces.ObjectType, error) {
	definitions := make([]*interfaces.ObjectType, 0, len(ids))
	for _, id := range ids {
		read, err := ObjectTypeDetailForBranch(ctx, bkn, knID, branch, []string{id}, true)
		if objectTypeNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		definitions = append(definitions, read...)
	}
	return definitions, nil
}

// objectTypeNotFoundCode is the error bkn-backend answers a by-id read with when an id is gone.
const objectTypeNotFoundCode = "BknBackend.ObjectType.ObjectTypeNotFound"

// objectTypeNotFound reports a by-id read bkn-backend refused because an id is gone. A 404 for
// any other reason, such as a network deleted meanwhile, is a failure and must stay one.
func objectTypeNotFound(err error) bool {
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusNotFound {
		return false
	}
	cause, ok := httpErr.ErrorDetails.(httperrors.BaseError)
	return ok && cause.ErrorCode == objectTypeNotFoundCode
}

// RelationTypesForBranch reads one page of a network's relation types, keeping those that
// start or end at objectTypeIDs when it is given. Unlike the object type index there is no
// main-only reader to fall back on: listing relation types is new on every branch.
func RelationTypesForBranch(ctx context.Context, bkn interfaces.BknBackendAccess, knID, branch string,
	objectTypeIDs []string, offset, limit int) (*interfaces.RelationTypePage, error) {
	reader, ok := bkn.(interfaces.RelationTypeReader)
	if !ok {
		return nil, fmt.Errorf("relation type listing is unavailable")
	}
	return reader.ListRelationTypesBranch(ctx, knID, discoveryBranch(branch), objectTypeIDs, offset, limit)
}

// RelationTypeDetailForBranch reads relation types by id. main keeps the reader it always
// used; another branch needs one that names it.
func RelationTypeDetailForBranch(ctx context.Context, bkn interfaces.BknBackendAccess, knID, branch string,
	ids []string, includeDetail bool) ([]*interfaces.RelationType, error) {
	if branch = discoveryBranch(branch); branch == defaultBranch {
		return bkn.GetRelationTypeDetail(ctx, knID, ids, includeDetail)
	}
	reader, ok := bkn.(interfaces.RelationTypeReader)
	if !ok {
		return nil, fmt.Errorf("branch-aware relation type reads are unavailable for %q", branch)
	}
	return reader.GetRelationTypeDetailBranch(ctx, knID, branch, ids, includeDetail)
}
