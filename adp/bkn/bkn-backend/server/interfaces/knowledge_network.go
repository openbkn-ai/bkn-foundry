// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/data_type"
)

const (
	// Whether metric data queries include model information.
	DEFAULT_INCLUDE_TYPE_INFO = "false"

	// Path directions.
	DIRECTION_FORWARD       = "forward"
	DIRECTION_BACKWARD      = "backward"
	DIRECTION_BIDIRECTIONAL = "bidirectional"

	// KN read access modes distinguish a complete network detail from the
	// navigation shell exposed through a visible child resource.
	KN_READ_ACCESS_FULL            KNReadAccessMode = "full"
	KN_READ_ACCESS_NAVIGATION_ONLY KNReadAccessMode = "navigation_only"
)

// KNReadAccessMode is the read visibility of one knowledge network for the
// current caller. It is internal authorization state and is never serialized.
type KNReadAccessMode string

var (
	KN_SORT = map[string]string{
		"name":        "f_name",
		"update_time": "f_update_time",
	}
	AUTHORIZATION_RESOURCE_SORT = map[string]string{
		"name": "f_name",
	}

	// Fields are kn_id, module_type, id, name, property_name, property_display_name, and comment.
	CONCPET_QUERY_FIELD_STR = []string{
		"kn_id",
		"module_type",
		"id",
		"name",
		"comment",
		"detail",
		"data_properties.name",
		"data_properties.display_name",
		"data_properties.comment",
		"logic_properties.name",
		"logic_properties.display_name",
		"logic_properties.comment",
	}
	CONCPET_QUERY_FIELD = map[string]*cond.ViewField{
		"kn_id": {
			Name: "kn_id",
			Type: data_type.DATATYPE_KEYWORD,
		},
		"module_type": {
			Name: "module_type",
			Type: data_type.DATATYPE_KEYWORD,
		},
		"id": {
			Name: "id",
			Type: data_type.DATATYPE_KEYWORD,
		},
		"name": {
			Name: "name",
			Type: data_type.DATATYPE_TEXT,
		},
		"comment": {
			Name: "comment",
			Type: data_type.DATATYPE_TEXT,
		},
		"detail": {
			Name: "detail",
			Type: data_type.DATATYPE_TEXT,
		},
		"data_properties.name": {
			Name: "data_properties.name",
			Type: data_type.DATATYPE_TEXT,
		},
		"data_properties.display_name": {
			Name: "data_properties.display_name",
			Type: data_type.DATATYPE_TEXT,
		},
		"data_properties.comment": {
			Name: "data_properties.comment",
			Type: data_type.DATATYPE_TEXT,
		},
		"logic_properties.name": {
			Name: "data_properties.name",
			Type: data_type.DATATYPE_TEXT,
		},
		"logic_properties.display_name": {
			Name: "data_properties.display_name",
			Type: data_type.DATATYPE_TEXT,
		},
		"logic_properties.comment": {
			Name: "data_properties.comment",
			Type: data_type.DATATYPE_TEXT,
		},
	}

	DIRECTION_MAP = map[string]bool{
		DIRECTION_FORWARD:       true,
		DIRECTION_BACKWARD:      true,
		DIRECTION_BIDIRECTIONAL: true,
	}
)

// knowledge_network
type KN struct {
	KNID       string `json:"id" mapstructure:"id"`
	KNName     string `json:"name" mapstructure:"name"`
	CommonInfo `mapstructure:",squash"`

	// ImportSkipped is a transient service result, never accepted from or sent to clients.
	ImportSkipped bool `json:"-" mapstructure:"-"`

	SkillContent string `json:"skill_content,omitempty" mapstructure:"skill_content"`
	// KeepSkillContent tells UpdateKN to leave the stored skill content alone, set when an
	// update request leaves skill_content out.
	KeepSkillContent bool `json:"-" mapstructure:"-"`
	// ReplaceContent makes an overwrite import delete the definitions the package leaves out.
	ReplaceContent bool `json:"-" mapstructure:"-"`
	// KeepDataBindings makes an overwrite import leave the stored data binding of an object type
	// alone when the package gives the object type no data source.
	KeepDataBindings bool `json:"-" mapstructure:"-"`
	// NewDatasets makes an import create a Dataset for each object type that has no data.
	NewDatasets *KNNewDatasets `json:"-" mapstructure:"-"`

	// MCPIgnoreLocalIndex makes the Context Loader (MCP) answer exact instance queries of this
	// network from the source databases instead of the local index. It is a setting of the
	// network, shared by all its branches. A detail or list read always carries it; a create or
	// update that leaves it out stores false or keeps the stored value.
	MCPIgnoreLocalIndex *bool `json:"mcp_ignore_local_index,omitempty" mapstructure:"-"`

	Branch string `json:"branch,omitempty" mapstructure:"branch"`
	// Versioning is true in a create request for a network versioned from the start, and the
	// version state in a read of a versioned network.
	Versioning *KNVersioningField `json:"versioning,omitzero" mapstructure:"-"`

	ConceptGroups []*ConceptGroup `json:"concept_groups,omitempty" mapstructure:"concept_groups"`
	ObjectTypes   []*ObjectType   `json:"object_types,omitempty" mapstructure:"object_types"`
	RelationTypes []*RelationType `json:"relation_types,omitempty" mapstructure:"relation_types"`
	ActionTypes   []*ActionType   `json:"action_types,omitempty" mapstructure:"action_types"`
	RiskTypes     []*RiskType     `json:"risk_types,omitempty" mapstructure:"risk_types"`
	// ValueTypes are the BKN spec 3.0 value types of the network; an import writes them before the
	// object types that name them.
	ValueTypes []*ValueType `json:"value_types,omitempty" mapstructure:"value_types"`
	// ObjectMetrics is an internal BKN archive projection, not a bulk-create API field.
	ObjectMetrics []*ObjectMetricRecordV1 `json:"-" mapstructure:"-"`

	Creator    AccountInfo `json:"creator" mapstructure:"creator"`
	CreateTime int64       `json:"create_time" mapstructure:"create_time"`
	Updater    AccountInfo `json:"updater" mapstructure:"updater"`
	UpdateTime int64       `json:"update_time" mapstructure:"update_time"`

	ModuleType string `json:"module_type" mapstructure:"module_type"`

	IfNameModify bool `json:"-"`

	// Statistics.
	Statistics *Statistics `json:"statistics,omitzero"`
	// Operation permissions.
	Operations []string `json:"operations,omitempty"`
	// NavigationOnly marks a shell exposed through a visible child resource.
	// It is internal state used to calculate permission-filtered statistics.
	NavigationOnly bool `json:"-" mapstructure:"-"`
	// NavigationStatistics caches the child visibility result calculated while
	// loading a navigation-only detail so include_statistics does not repeat the
	// database and Safe queries in the same request.
	NavigationStatistics *Statistics `json:"-" mapstructure:"-"`

	// Vector.
	Vector []float32 `json:"_vector,omitempty"`
	Score  *float64  `json:"_score,omitempty"` // OpenSearch score used by concept search
}

// KNNewDatasets asks an import to create Datasets, and lists those it has created.
type KNNewDatasets struct {
	// CatalogID is the catalog to create them in. When it is empty the import chooses one.
	CatalogID string
	Created   []*NewDataset
}

// NewDataset is a Dataset an import has created for an object type.
type NewDataset struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	CatalogID      string `json:"catalog_id"`
	CatalogName    string `json:"catalog_name"`
	ObjectTypeID   string `json:"object_type_id"`
	ObjectTypeName string `json:"object_type_name"`
}

// OverviewGraphQuery selects a bounded, mergeable ontology graph projection.
type OverviewGraphQuery struct {
	Branch            string
	NodeLimit         int
	EdgeLimit         int
	Cursor            string
	FocusObjectTypeID string
	ExpandDepth       int
	ConceptGroupID    string
}

type OverviewGraphConceptGroup struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type OverviewGraphNode struct {
	ID            string                      `json:"id"`
	Name          string                      `json:"name"`
	Icon          string                      `json:"icon,omitempty"`
	Color         string                      `json:"color,omitempty"`
	IndexStatus   *ObjectTypeIndexStatus      `json:"index_status,omitzero"`
	Degree        int                         `json:"degree,omitzero"`
	ConceptGroups []OverviewGraphConceptGroup `json:"concept_groups,omitempty"`
	// Lifecycle is left out while the object type is active.
	Lifecycle *Lifecycle `json:"lifecycle,omitzero"`
}

type OverviewGraphEdge struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	SourceID    string `json:"source_id"`
	TargetID    string `json:"target_id"`
	MappingMode string `json:"mapping_mode"`
	// Lifecycle is left out while the relation type is active.
	Lifecycle *Lifecycle `json:"lifecycle,omitzero"`
}

type OverviewGraph struct {
	Nodes             []OverviewGraphNode `json:"nodes"`
	Edges             []OverviewGraphEdge `json:"edges"`
	ObjectTypeTotal   int                 `json:"object_type_total"`
	RelationTypeTotal int                 `json:"relation_type_total"`
	ReturnedNodes     int                 `json:"returned_nodes"`
	ReturnedEdges     int                 `json:"returned_edges"`
	Truncated         bool                `json:"truncated"`
	Snapshot          string              `json:"snapshot"`
	NextCursor        string              `json:"next_cursor,omitempty"`
}

// SlimForSummary trims the exported KN detail for detail_level=summary.
//
// It trims object types and relation types, and nothing else, and is defined by what
// it removes: a data property loses MappedField and ConditionOperations, a logic
// property loses DataSource, Parameters and AnalysisDims, and a relation type loses
// MappingRules. Everything else on those concepts, and the action types, metrics and
// risk types entirely, is returned as the full level returns it.
//
// Stating it as a removal rather than a list of survivors is deliberate: the list
// went stale twice while this was written, once over index_features and once over a
// logic property's display_name and comment.
//
// It also clears the object / relation / action instances nested in each concept
// group, which would merely duplicate the top-level arrays every consumer reads. On
// the export path that is defensive: the concept group list arrives carrying
// object_type_ids and statistics only.
//
// Callers fetch the dropped per-item detail on demand via the
// object-types/:ot_ids and relation-types/:rt_ids endpoints.
func (kn *KN) SlimForSummary() {
	if kn == nil {
		return
	}
	for _, ot := range kn.ObjectTypes {
		slimObjectTypeForSummary(ot)
	}
	for _, rt := range kn.RelationTypes {
		if rt != nil {
			rt.MappingRules = nil
		}
	}
	for _, cg := range kn.ConceptGroups {
		if cg == nil {
			continue
		}
		cg.ObjectTypes = nil
		cg.RelationTypes = nil
		cg.ActionTypes = nil
	}
}

func slimObjectTypeForSummary(ot *ObjectType) {
	if ot == nil {
		return
	}
	for _, dp := range ot.DataProperties {
		if dp == nil {
			continue
		}
		dp.MappedField = nil
		dp.ConditionOperations = nil
	}
	for _, lp := range ot.LogicProperties {
		if lp == nil {
			continue
		}
		lp.DataSource = nil
		lp.Parameters = nil
		lp.AnalysisDims = nil
	}
}

const KN_BATCH_NAMES_MAX_IDS = 100

// KNBatchNamesReq requests knowledge network names in bulk by ID.
type KNBatchNamesReq struct {
	IDs []string `json:"ids"` // Knowledge network IDs to resolve; an empty list returns empty entries
}

// KNNameEntry maps one knowledge network ID to a name.
type KNNameEntry struct {
	ID   string `json:"id"`   // Knowledge network ID (string slug)
	Name string `json:"name"` // Knowledge network name
}

// KNBatchNamesResp returns knowledge network names in bulk by ID.
// Missing IDs are skipped without an error.
type KNBatchNamesResp struct {
	Entries []*KNNameEntry `json:"entries"`
}

type Statistics struct {
	CgTotal       int `json:"concept_groups_total"`
	OtTotal       int `json:"object_types_total"`
	RtTotal       int `json:"relation_types_total"`
	AtTotal       int `json:"action_types_total"`
	RiskTypeTotal int `json:"risk_types_total"`
	MetricsTotal  int `json:"metrics_total"`
	// Skills and functions are capability bindings, counted as rows of t_kn_capability_binding.
	// The count carries no dangling judgement: that needs the execution factory and does not
	// belong on a counting path.
	SkillsTotal int `json:"skills_total"`
	// FunctionsTotal counts bindings to function-kind tool boxes, APIsTotal those to openapi
	// ones. Both are function bindings in the table; the split is the box's kind, which is what
	// the workspace shows as two separate lists.
	//
	// This narrows what functions_total meant before: it used to be every tool binding. A reader
	// wanting that number adds the two.
	FunctionsTotal int `json:"functions_total"`
	APIsTotal      int `json:"apis_total"`
	// MCPToolsTotal counts bound MCP Server tools. They are their own type rather than functions:
	// an MCP tool is addressed by (mcp_id, tool_name) and runs through the MCP proxy, so Studio's
	// split of functions_total into 函数/API by metadata_type does not apply to them.
	MCPToolsTotal int `json:"mcp_tools_total"`
	// EventClassesTotal counts the object types whose kinds include event; they are counted in
	// object_types_total too. Absent from the statistics of a navigation-only network, whose
	// visible rows do not say which object types are event classes.
	EventClassesTotal *int `json:"event_classes_total,omitempty"`
}

// Business knowledge network pagination query.
type KNsQueryParams struct {
	PaginationQueryParameters
	NamePattern string
	Tag         string
	Branch      string
	// CandidateIDs restricts an internal detail query to permission-filtered IDs.
	CandidateIDs []string `json:"-" form:"-"`
	// OnlyIDs avoids loading list detail before permission filtering.
	OnlyIDs bool `json:"-" form:"-"`
}

// AuthorizationResource is the minimal knowledge-network identity exposed to
// internal authorization configuration callers.
type AuthorizationResource struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// AuthorizationResourcesQuery is the query contract for the internal
// authorization-resource catalog. It intentionally has no caller identity:
// the endpoint is not a business-resource read API.
type AuthorizationResourcesQuery struct {
	PaginationQueryParameters
	Name   string
	Branch string
}

// Concept search.
type ConceptsQuery struct {
	ConceptGroups []string       `json:"concept_groups,omitempty"`
	Condition     map[string]any `json:"condition,omitempty"`
	// ExcludeDeprecated leaves deprecated object types, relation types and action types out, as
	// concept recall does; a query by ID still returns them. A backend before it ignores the field
	// and returns them, so a newer caller degrades to no filtering instead of failing.
	ExcludeDeprecated bool `json:"exclude_deprecated,omitzero"`
	// Pagination information.
	NeedTotal bool          `json:"need_total"`
	Limit     int           `json:"limit"`
	Sort      []*SortParams `json:"sort"`
	Cursor    string        `json:"cursor,omitempty"`

	KNID            string        `json:"-"`
	Branch          string        `json:"-"`
	ModuleType      string        `json:"-"`
	ActualCondition *cond.CondCfg `json:"-"`
}

type SortParams struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
}

// Request body for retrieving an object subgraph by source, direction, and path length.
type RelationTypePathsBaseOnSource struct {
	ConceptGroups     []string `json:"concept_groups,omitempty"`
	SourceObjecTypeId string   `json:"source_object_type_id"`
	Direction         string   `json:"direction"`
	PathLength        int      `json:"path_length"`

	KNID   string `json:"-"`
	Branch string `json:"-"`
}

type RelationTypePath struct {
	ObjectTypes []ObjectTypeWithKeyField `json:"object_types"`
	TypeEdges   []TypeEdge               `json:"relation_types"`
	Length      int                      `json:"length"`
}

type TypeEdge struct {
	RelationTypeId      string                   `json:"relation_type_id"`
	RelationType        RelationTypeWithKeyField `json:"relation_type"`
	SourceObjectTypeId  string                   `json:"source_object_type_id"`
	Target_ObjectTypeId string                   `json:"target_object_type_id"`
	Direction           string                   `json:"direction"`
}

type CommonQueryParameters struct {
	IncludeStatistics bool
}

// BatchIDIndex holds concept IDs declared in the current request body (KN / concept group tree, etc.)
// for preflight dependency resolution within the same scope as a creation transaction.
type BatchIDIndex struct {
	KNID   string
	Branch string

	ObjectTypes     map[string]*ObjectType
	RelationTypes   map[string]*RelationType
	RelationTypeIDs map[string]struct{}
	ActionTypeIDs   map[string]struct{}
	ConceptGroupIDs map[string]struct{}
}
