// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"sort"
	"sync"

	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
)

var (
	DIRECTION_MAP = map[string]bool{
		DIRECTION_FORWARD:       true,
		DIRECTION_BACKWARD:      true,
		DIRECTION_BIDIRECTIONAL: true,
	}
)

// Request body for retrieving an object subgraph by source, direction, and path length.
type SubGraphQueryBaseOnSource struct {
	ConceptGroups     []string       `json:"concept_groups,omitempty"`
	SourceObjecTypeId string         `json:"source_object_type_id"`
	Condition         map[string]any `json:"condition,omitempty"`
	Direction         string         `json:"direction"`
	PathLength        int            `json:"path_length"`
	// IncludeIncompletePath: when true, include relation paths that already have at least one traversed edge
	// but the conceptual type path is not fully completed (e.g. exploration stops with no next hop).
	// When false, those incomplete paths are omitted. Paths with zero edges are never returned.
	IncludeIncompletePath bool `json:"include_incomplete_path,omitempty"`
	PageQuery

	ActualCondition *cond.CondCfg `json:"-"`
	KNID            string        `json:"-"`
	Branch          string        `json:"-"`
	// AuthorizedTypePaths is populated by query authorization from the published model.
	// A non-nil empty slice deliberately prevents path discovery from being repeated
	// after every candidate path has been filtered out.
	AuthorizedTypePaths []RelationTypePath `json:"-"`
	CommonQueryParameters
	*PathQuotaManager
	BatchQueryState
	// SkippedRelations, when set, makes the exploration walk past a relation type whose
	// backing resource no longer exists and record it here. Nil means the relation type
	// was named by the caller, so a missing resource is an error.
	SkippedRelations *SkippedRelations `json:"-"`
}

// Path-based subgraph query request body.
type SubGraphQueryBaseOnTypePath struct {
	Paths  QueryRelationTypePaths
	KNID   string
	Branch string
	CommonQueryParameters
}

// Request body for building a relationship subgraph from object instances.
type SubGraphQueryBaseOnObjects struct {
	Entries []InputObjectInstance `json:"entries"`
	KNID    string                `json:"-"`
	Branch  string                `json:"-"`
	// AuthorizedRelationTypeIDs limits relation discovery to candidates retained
	// by query authorization. Nil means no authorization constraint; an empty map means
	// that no relation candidate may be queried.
	AuthorizedRelationTypeIDs map[string]struct{} `json:"-"`
	CommonQueryParameters
}

// Input object instance.
type InputObjectInstance struct {
	ObjectTypeID     string         `json:"object_type_id"`
	InstanceIdentity map[string]any `json:"_instance_identity"`
}

type QueryRelationTypePaths struct {
	TypePaths []QueryRelationTypePath `json:"relation_type_paths"`
}

type QueryRelationTypePath struct {
	ObjectTypes []ObjectTypeWithKeyField `json:"object_types"` // The key is the object-type ID.
	Edges       []TypeEdge               `json:"relation_types"`
	Limit       int                      `json:"limit"` // Number of results returned for the current path.
	// ObjectTypes   []ObjectTypeWithKeyField `json:"-"`     // The key is the object-type ID.
}

// type ObjectTypeInRequestPath struct {
// 	OTID      string   `json:"id"`
// 	Condition *CondCfg `json:"condition,omitempty"` // Filter for the starting object type.
// 	PageQuery          // Sorting and limit for the path's starting object type.
// }

// Path quota management policy.
type PathQuotaManager struct {
	TotalLimit         int64    `json:"-"` // Total path limit, currently configured globally as 10,000.
	GlobalCount        int64    `json:"-"` // Number of object paths added globally.
	UsedQuota          sync.Map `json:"-"` // Consumed quota.
	RequestPathTypeNum int      `json:"-"` // Number of conceptual paths in the current request.
}

// Intermediate state for batched queries.
type BatchQueryState struct {
	Visited   map[string]bool `json:"-"`
	BatchSize int             `json:"-"`
}

// Object subgraph response body.
type ObjectSubGraph struct {
	Objects           map[string]ObjectInfoInSubgraph `json:"objects"`
	IsolatedObjects   map[string]ObjectInfoInSubgraph `json:"isolated_objects,omitempty"`
	RelationPaths     []RelationPath                  `json:"relation_paths"`
	TotalCount        *int64                          `json:"total_count,omitempty"`
	IsSorted          *bool                           `json:"is_sorted,omitempty"`
	Warnings          []string                        `json:"warnings,omitempty"`
	CuurentPathNumber *int                            `json:"current_path_number,omitzero"`
	OverallMs         int64                           `json:"overall_ms"`
	// SkippedRelationTypes lists the relation types an exploration did not walk because
	// their backing resource no longer exists.
	SkippedRelationTypes []SkippedRelationType `json:"skipped_relation_types,omitempty"`
}

// SkippedRelationType is a relation type an exploration walked past, with the reason.
type SkippedRelationType struct {
	RelationTypeID string         `json:"relation_type_id"`
	Reason         DanglingReason `json:"reason"`
}

// DanglingReason says why a reference is dangling. Kind is "resource_not_found" when the
// Vega resource it points at no longer exists.
type DanglingReason struct {
	Kind       string `json:"kind"`
	ResourceID string `json:"resource_id"`
}

// DanglingKindResourceNotFound is the DanglingReason kind for a missing Vega resource.
const DanglingKindResourceNotFound = "resource_not_found"

// SkippedRelations collects the relation types skipped by one exploration. The path
// expansions run concurrently, so Add is safe for concurrent use.
type SkippedRelations struct {
	mu      sync.Mutex
	entries map[string]SkippedRelationType
}

// Add records a relation type whose backing resource is missing; repeats are ignored.
func (s *SkippedRelations) Add(relationTypeID, resourceID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := relationTypeID + "/" + resourceID
	if _, exists := s.entries[key]; exists {
		return
	}
	if s.entries == nil {
		s.entries = make(map[string]SkippedRelationType)
	}
	s.entries[key] = SkippedRelationType{
		RelationTypeID: relationTypeID,
		Reason:         DanglingReason{Kind: DanglingKindResourceNotFound, ResourceID: resourceID},
	}
}

// List returns the recorded relation types ordered by relation type id, or nil if none.
func (s *SkippedRelations) List() []SkippedRelationType {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) == 0 {
		return nil
	}
	list := make([]SkippedRelationType, 0, len(s.entries))
	for _, entry := range s.entries {
		list = append(list, entry)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].RelationTypeID != list[j].RelationTypeID {
			return list[i].RelationTypeID < list[j].RelationTypeID
		}
		return list[i].Reason.ResourceID < list[j].Reason.ResourceID
	})
	return list
}

// Path-based query response body.
type PathsEntries struct {
	Entries []ObjectSubGraph `json:"entries"`
}

type ObjectSystemInfo struct {
	InstanceID       any            `json:"_instance_id,omitzero"`
	InstanceIdentity map[string]any `json:"_instance_identity,omitempty"`
	Display          any            `json:"_display,omitzero"`
}

// Object information in an object subgraph.
type ObjectInfoInSubgraph struct {
	ObjectSystemInfo
	ObjectTypeId   string         `json:"object_type_id"`
	ObjectTypeName string         `json:"object_type_name"`
	Properties     map[string]any `json:"properties"`
}

// Path composed of relationship instances.
type RelationPath struct {
	Relations []Relation `json:"relations"`
	Length    int        `json:"length"`
}

// Relationship instance.
type Relation struct {
	RelationTypeId   string `json:"relation_type_id"`
	RelationTypeName string `json:"relation_type_name"`
	SourceObjectId   string `json:"source_object_id"`
	TargetObjectId   string `json:"target_object_id"`
}

// Conceptual path returned by the ontology engine.
type RelationTypePath struct {
	ObjectTypes []ObjectTypeWithKeyField `json:"object_types"`
	TypeEdges   []TypeEdge               `json:"relation_types"`
	Length      int                      `json:"length"`

	ID int `json:"-"` // Conceptual-path ID used by subsequent object-path quota enforcement.
}

// TypeEdge is one hop of a path. SourceObjectTypeId and TargetObjectTypeId are the
// object types the hop walks from and to, not the relation type's own source and
// target: walking a relation against its definition swaps them.
type TypeEdge struct {
	RelationTypeId     string       `json:"relation_type_id"`
	RelationType       RelationType `json:"relation_type"`
	SourceObjectTypeId string       `json:"source_object_type_id"`
	TargetObjectTypeId string       `json:"target_object_type_id"`
	Direction          string       `json:"direction"`
}

// TraversalDirection reports how the edge walks relationType: forward from the
// relation's source to its target, backward the other way. ok is false when the
// edge's endpoints are not the two ends of relationType, when they contradict an
// explicit Direction, or when Direction is neither empty, forward nor backward.
//
// Endpoints alone cannot tell the two apart on a relation whose source and target
// are the same object type, so an unset Direction resolves to forward there, which
// is what path queries have always done; Direction backward is the only way to walk
// such a relation in reverse.
func (e TypeEdge) TraversalDirection(relationType RelationType) (direction string, ok bool) {
	forward := e.SourceObjectTypeId == relationType.SourceObjectTypeID &&
		e.TargetObjectTypeId == relationType.TargetObjectTypeID
	backward := e.SourceObjectTypeId == relationType.TargetObjectTypeID &&
		e.TargetObjectTypeId == relationType.SourceObjectTypeID
	switch e.Direction {
	case "":
	case DIRECTION_FORWARD:
		return DIRECTION_FORWARD, forward
	case DIRECTION_BACKWARD:
		return DIRECTION_BACKWARD, backward
	default:
		return "", false
	}
	if forward {
		return DIRECTION_FORWARD, true
	}
	if backward {
		return DIRECTION_BACKWARD, true
	}
	return "", false
}

type LevelObject struct {
	ObjectID   string
	ObjectUK   map[string]any // Object primary key.
	ObjectData map[string]any
	ObjectType *ObjectType
	PathFrom   string // Origin object used to construct the path.
}

type LevelObjectWithPath struct {
	LevelObject
	Paths []RelationPath // All paths from the starting object to the current object.
}
