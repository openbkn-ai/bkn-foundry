// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"encoding/json"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

// KnOperationType Business knowledge network operator
type KnOperationType string

const (
	KnOperationTypeAnd            KnOperationType = "and"       // AND
	KnOperationTypeOr             KnOperationType = "or"        // OR
	KnOperationTypeEqual          KnOperationType = "=="        // Equal
	KnOperationTypeNotEqual       KnOperationType = "!="        // Not Equal
	KnOperationTypeGreater        KnOperationType = ">"         // Greater than
	KnOperationTypeLess           KnOperationType = "<"         // Less than
	KnOperationTypeGreaterOrEqual KnOperationType = ">="        // Greater than or equal
	KnOperationTypeLessOrEqual    KnOperationType = "<="        // Less than or equal
	KnOperationTypeIn             KnOperationType = "in"        // in
	KnOperationTypeNotIn          KnOperationType = "not_in"    // not_in
	KnOperationTypeLike           KnOperationType = "like"      // like
	KnOperationTypeNotLike        KnOperationType = "not_like"  // not_like
	KnOperationTypeRange          KnOperationType = "range"     // range
	KnOperationTypeOutRange       KnOperationType = "out_range" // out_range
	KnOperationTypeExist          KnOperationType = "exist"     // exist
	KnOperationTypeNotExist       KnOperationType = "not_exist" // not_exist
	KnOperationTypeRegex          KnOperationType = "regex"     // regex
	KnOperationTypeMatch          KnOperationType = "match"     // match
	// KnOperationTypeMatchPhrase keeps the analyzed terms of the value together and in order.
	KnOperationTypeMatchPhrase KnOperationType = "match_phrase"
	KnOperationTypeKnn         KnOperationType = "knn" // knn
	// KnOperationTypeMultiMatch is registered by BKN together with match, which means that the field has a full-text index.
	KnOperationTypeMultiMatch KnOperationType = "multi_match"
)

// LogicPropertyType Logic property type
type LogicPropertyType string

const (
	LogicPropertyTypeCypher LogicPropertyType = "cypher" // One read-only Cypher statement
)

type ResourceInfo struct {
	Type string `json:"type"` // Data source type
	ID   string `json:"id"`   // Data view ID
	Name string `json:"name"` // View name
}

type SimpleObjectType struct {
	OTID   string `json:"id"`
	OTName string `json:"name"`
	Icon   string `json:"icon"`
	Color  string `json:"color"`
}

// DataProperty Data property structure definition
type DataProperty struct {
	// Name is the property name. Can only contain lowercase letters, numbers, underscores (_),
	// hyphens (-), and cannot start with underscore or hyphen
	Name                string            `json:"name"`
	DisplayName         string            `json:"display_name,omitempty"`         // Property display name
	Type                string            `json:"type"`                           // Property data type.
	Comment             string            `json:"comment,omitempty"`              // Comment
	MappedField         any               `json:"mapped_field,omitempty"`         // View field info
	ConditionOperations []KnOperationType `json:"condition_operations,omitempty"` // List of query condition operators supported by this data property
	// Filterable is bkn-backend's reading of the bound resource: false means the property
	// can be returned but the data source refuses a condition on it. Absent when the
	// resource metadata was not read (the export view, or an older bkn-backend).
	Filterable *bool `json:"filterable,omitempty"`

	// BKN spec 3.0 property declarations (SPECIFICATION.md §6.8), stored and returned by
	// bkn-backend. A property without declarations carries none of them.
	Aliases     []string             `json:"aliases,omitempty"`
	Semantic    string               `json:"semantic,omitempty"`
	Required    bool                 `json:"required,omitzero"` // Absent means false; bkn-backend omits false
	Constraints *PropertyConstraints `json:"constraints,omitempty"`
}

// PropertyConstraints is a data property's entry in ### Property Constraints (SPECIFICATION.md
// §6.8), mirroring bkn-backend. An empty field is not declared.
type PropertyConstraints struct {
	ValueType string       `json:"value_type,omitempty"`
	Range     *ValueRange  `json:"range,omitempty"`
	Length    *LengthRange `json:"length,omitempty"`
	Pattern   string       `json:"pattern,omitempty"`
	Unit      string       `json:"unit,omitempty"`
	Unique    bool         `json:"unique,omitzero"`
	CRS       string       `json:"crs,omitempty"`
	Timezone  string       `json:"timezone,omitempty"`
}

// ValueRange is a closed interval; either bound may be absent.
type ValueRange struct {
	Min any `json:"min,omitempty"`
	Max any `json:"max,omitempty"`
}

// LengthRange is a closed interval on the number of characters.
type LengthRange struct {
	Min *int `json:"min,omitempty"`
	Max *int `json:"max,omitempty"`
}

// LogicPropertyDef Logic property definition (extracted from object type definition)
type LogicPropertyDef struct {
	Name        string              `json:"name"`
	DisplayName string              `json:"display_name,omitempty"`
	Type        LogicPropertyType   `json:"type"` // Logic property type: cypher
	Comment     string              `json:"comment,omitempty"`
	DataSource  map[string]any      `json:"data_source,omitempty"`
	Parameters  []PropertyParameter `json:"parameters,omitempty"`
}

// PropertyParameter Property parameter definition
type PropertyParameter struct {
	Name             string `json:"name"`
	Type             string `json:"type"`
	ValueFrom        string `json:"value_from"` // "input", "property", "const"
	Value            any    `json:"value,omitempty"`
	IfSystemGenerate bool   `json:"if_system_generate,omitzero"`
	Comment          string `json:"comment,omitempty"`
	// Default stands in for an input the caller leaves out.
	Default any `json:"default,omitempty"`
}

// ObjectType Object type structure definition
type ObjectType struct {
	ModuleType      string              `json:"module_type,omitempty"` // Module type
	ID              string              `json:"id"`                    // Object ID
	Name            string              `json:"name"`                  // Object name
	Tags            []string            `json:"tags,omitempty"`        // Tags
	Comment         string              `json:"comment,omitempty"`     // Comment
	Score           float64             `json:"_score,omitzero"`       // Score
	DataSource      *ResourceInfo       `json:"data_source"`
	DataProperties  []*DataProperty     `json:"data_properties,omitempty"`  // Data properties
	LogicProperties []*LogicPropertyDef `json:"logic_properties,omitempty"` // Logic properties
	// PrimaryKeys is omitted when the object type has none: a nil slice would
	// encode as null, which the get_object_types output schema rejects.
	PrimaryKeys          []string                       `json:"primary_keys,omitempty"`
	EffectivePermissions map[string]PropertyAccessLevel `json:"effective_permissions,omitempty"`
	// DataSourceMetadataUnavailable is bkn-backend reporting that it could not read the bound
	// resource for this response, so condition_operations are missing rather than empty: what the
	// object type can be searched by is unknown, not "nothing".
	DataSourceMetadataUnavailable bool `json:"data_source_metadata_unavailable,omitzero"`
	// Lifecycle says whether the object type is still in use (BKN spec 3.0 §4.3); nil is active.
	// It reaches every answer that carries the object type, so one looked up by id says what
	// replaces it.
	Lifecycle *Lifecycle `json:"lifecycle,omitempty"`
	// Aliases are other names of the object type (BKN spec 3.0 §6.8). search_schema surfaces them.
	Aliases []string `json:"aliases,omitempty"`

	// DataPropertyCount and LogicPropertyCount stand in for the property lists when a
	// get_kn_detail answer was too large to carry them (see ReduceToOutline).
	DataPropertyCount  int `json:"data_property_count,omitzero"`
	LogicPropertyCount int `json:"logic_property_count,omitzero"`

	// Status says why instances of the object type cannot be read, and is empty when they can:
	// "dangling" when the bound Vega resource no longer exists (#3436), with DanglingReason,
	// the summary and no properties; "no_data" when it was never bound, with its properties.
	// bkn-backend's own "status" object is read as empty here.
	Status         ObjectTypeMark  `json:"status,omitempty"`
	DanglingReason *DanglingReason `json:"dangling_reason,omitempty"`
}

// ObjectTypeStatusDangling is the Status of an object type bound to a missing resource.
const ObjectTypeStatusDangling ObjectTypeMark = "dangling"

// ObjectTypeStatusNoData is the Status of an object type that is bound to no data: a concept
// with a definition and no instances to read.
const ObjectTypeStatusNoData ObjectTypeMark = "no_data"

// DanglingKindResourceNotFound is the DanglingReason.Kind of a Vega resource that is gone.
const DanglingKindResourceNotFound = "resource_not_found"

// ObjectTypeMark is the status string this service puts on an object type. bkn-backend sends
// "status" as an object (index statistics); it decodes to the empty mark rather than failing
// the read, and is not passed on.
type ObjectTypeMark string

// UnmarshalJSON keeps a string and ignores anything else.
func (m *ObjectTypeMark) UnmarshalJSON(data []byte) error {
	var text string
	if jsoncodec.Unmarshal(data, &text) == nil {
		*m = ObjectTypeMark(text)
	}
	return nil
}

// DanglingReason says why a concept cannot be used: the resource it is bound to is gone.
type DanglingReason struct {
	Kind       string `json:"kind"`
	ResourceID string `json:"resource_id"`
}

// RelationType Relation type structure definition
type RelationType struct {
	ModuleType string   `json:"module_type,omitempty"` // Module type
	ID         string   `json:"id"`                    // Relation type ID
	Name       string   `json:"name"`                  // Relation type name
	Tags       []string `json:"tags,omitempty"`        // Tags
	Comment    string   `json:"comment,omitempty"`     // Comment
	Score      float64  `json:"_score,omitzero"`       // Score

	SourceObjectTypeID string `json:"source_object_type_id"`        // Source object type ID
	TargetObjectTypeID string `json:"target_object_type_id"`        // Target object type ID
	SourceObjectType   any    `json:"source_object_type,omitempty"` // Provide name when viewing details
	TargetObjectType   any    `json:"target_object_type,omitempty"` // Provide name when viewing details
	MappingRules       any    `json:"mapping_rules,omitempty"`      // Mapping rules based on type, direct corresponds to []Mapping structure
	Type               string `json:"type"`                         // Relation type

	// Status is "no_mapping" on a relation type that is not mapped to data yet, and empty on
	// the others. This service sets it (see MarkUnmapped).
	Status string `json:"status,omitempty"`

	// BKN spec 3.0 relation declarations (SPECIFICATION.md §7.6), as bkn-backend returns them.
	// Relation properties ride in mapping_rules.properties of an indirect relation.
	ReverseName  string               `json:"reverse_name,omitempty"`
	Aliases      []string             `json:"aliases,omitempty"`
	Cardinality  string               `json:"cardinality,omitempty"`
	Constraints  *RelationConstraints `json:"constraints,omitempty"`
	Importance   string               `json:"importance,omitempty"`
	FallbackFor  string               `json:"fallback_for,omitempty"`
	Verification string               `json:"verification,omitempty"`
	Lifecycle    *Lifecycle           `json:"lifecycle,omitempty"`
}

// RelationTypeStatusNoMapping is the Status of a relation type that is not mapped to data yet: it
// says how two concepts relate, and no query can follow it from instance to instance.
const RelationTypeStatusNoMapping = "no_mapping"

// MarkUnmapped sets the Status of the relation types that are not mapped to data yet. It reads the
// mapping rules, so it runs on what bkn-backend returned, before an answer drops them.
func MarkUnmapped(relationTypes []*RelationType) {
	for _, r := range relationTypes {
		if r != nil && r.unmapped() {
			r.Status = RelationTypeStatusNoMapping
		}
	}
}

// unmapped reports a direct relation without mapping rules, and an indirect one that lacks its
// resource or the rules to either end. bkn-backend leaves mapping_rules out when there are none.
func (r *RelationType) unmapped() bool {
	none := func(rules any) bool {
		list, ok := rules.([]any)
		return rules == nil || (ok && len(list) == 0)
	}
	switch r.Type {
	case "direct":
		return none(r.MappingRules)
	case "indirect":
		rules, ok := r.MappingRules.(map[string]any)
		if !ok {
			return r.MappingRules == nil
		}
		backing, _ := rules["backing_data_source"].(map[string]any)
		id, _ := backing["id"].(string)
		return id == "" || none(rules["source_mapping_rules"]) || none(rules["target_mapping_rules"])
	}
	return false
}

// RelationConstraints is a relation type's ### Relation Constraints (SPECIFICATION.md §7.6).
type RelationConstraints struct {
	Required        []string `json:"required,omitempty"`
	Characteristics []string `json:"characteristics,omitempty"`
}

// Lifecycle is the lifecycle of an object, relation or action type (SPECIFICATION.md §4.3). nil,
// or status active, is a type still in use.
type Lifecycle struct {
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	ReplacedBy string `json:"replaced_by,omitempty"`
}

// Lifecycle status values.
const (
	LifecycleActive     = "active"
	LifecycleDeprecated = "deprecated"
)

// Relation importance values.
const (
	RelationImportancePrimary   = "primary"
	RelationImportanceSecondary = "secondary"
)

// Inactive returns the lifecycle when it says something, and nil for a type still in use.
func (l *Lifecycle) Inactive() *Lifecycle {
	if l == nil || ((l.Status == "" || l.Status == LifecycleActive) && l.Reason == "" && l.ReplacedBy == "") {
		return nil
	}
	return l
}

// IsFallback reports whether the relation is the fallback path of a primary relation.
func (r *RelationType) IsFallback() bool {
	return r != nil && r.FallbackFor != "" && r.Importance == RelationImportanceSecondary
}

// MayHaveFallback reports whether a fallback path may point at the relation. The spec allows one
// only on an active primary direct or indirect relation with many_to_one or one_to_one
// cardinality and no characteristics, so the many relations that do not qualify cost no lookup.
func (r *RelationType) MayHaveFallback() bool {
	if r == nil || r.Lifecycle.Inactive() != nil {
		return false
	}
	if r.Importance != "" && r.Importance != RelationImportancePrimary {
		return false
	}
	if r.Cardinality != "many_to_one" && r.Cardinality != "one_to_one" {
		return false
	}
	if r.Type != "direct" && r.Type != "indirect" {
		return false
	}
	return r.Constraints == nil || len(r.Constraints.Characteristics) == 0
}

// ConceptGroup BKN concept group structure used by exported knowledge-network detail.
//
// Tags and Comment carry the group's semantics. BKN stores them (t_concept_group
// f_tags / f_comment) and returns them on the export path, but this struct used to
// declare neither, so JSON decoding dropped them silently and an agent saw nothing
// but an opaque id and name. Without them there is no basis on which to pick a
// group, so search_scope.concept_groups - the one knob that actually narrows
// BKN-side recall - could never be used and every search fell back to the whole
// network.
type ConceptGroup struct {
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	Tags          []string        `json:"tags,omitempty"`
	Comment       string          `json:"comment,omitempty"`
	ObjectTypeIDs []string        `json:"object_type_ids,omitempty"`
	ObjectTypes   []*ObjectType   `json:"object_types,omitempty"`
	RelationTypes []*RelationType `json:"relation_types,omitempty"`
	// ObjectTypeCount stands for ObjectTypeIDs on a compact navigation shell.
	ObjectTypeCount int `json:"object_type_count,omitzero"`
}

type KnCondValueFrom string

const (
	CondValueFromConst KnCondValueFrom = "const"
)

type KnCondLimitKey string

const (
	CondLimitKeyK           KnCondLimitKey = "k"            // Pagination key
	CondLimitKeyMinScore    KnCondLimitKey = "min_score"    // Min score
	CondLimitKeyMinDistance KnCondLimitKey = "min_distance" // Min distance
)

// KnCondition Retrieval condition
type KnCondition struct {
	Field         string          `json:"field"`          // Field name
	Operation     KnOperationType `json:"operation"`      // Operator
	SubConditions []*KnCondition  `json:"sub_conditions"` // Sub filtering conditions
	Value         any             `json:"value"`          // Field value
	ValueFrom     KnCondValueFrom `json:"value_from"`     // Field value source
	LimitKey      KnCondLimitKey  `json:"limit_key"`
	LimitValue    any             `json:"limit_value"`
}

type KnSortParams struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
}

// QueryConceptsReq Query concepts request
type QueryConceptsReq struct {
	KnID          string          `json:"-"`                        // Knowledge network ID
	ConceptGroups []string        `json:"concept_groups,omitempty"` // Concept group IDs
	Cond          *KnCondition    `json:"condition"`                // Retrieval condition
	Sort          []*KnSortParams `json:"sort"`
	Limit         int             `json:"limit"`      // Return count, default 10. Range 1-10000
	NeedTotal     bool            `json:"need_total"` // Whether total count is needed, default false
	// ExcludeDeprecated asks bkn-backend to leave deprecated concepts out. A bkn-backend before
	// the field ignores it and returns them.
	ExcludeDeprecated bool `json:"exclude_deprecated,omitzero"`
}

// ObjectTypeConcepts Object type concepts list
type ObjectTypeConcepts struct {
	Entries    []*ObjectType `json:"entries"`              // Object type data
	TotalCount int64         `json:"total_count,omitzero"` // Total count
}

// RelationTypeConcepts Relation type concepts list
type RelationTypeConcepts struct {
	Entries    []*RelationType `json:"entries"`              // Relation type data
	TotalCount int64           `json:"total_count,omitzero"` // Total count
}

// KnowledgeNetworkDetail Knowledge network detail with full schema
type KnowledgeNetworkDetail struct {
	ID            string          `json:"id"`             // Knowledge network ID
	Name          string          `json:"name"`           // Knowledge network name
	Comment       string          `json:"comment"`        // Comment/description
	ConceptGroups []*ConceptGroup `json:"concept_groups"` // Concept groups
	ObjectTypes   []*ObjectType   `json:"object_types"`   // Object types
	RelationTypes []*RelationType `json:"relation_types"` // Relation types
	// The two counts appear only on the navigation shell -- see ReduceToNavigationShell.
	// On every other answer the arrays are the count, so repeating it would be noise.
	ObjectTypeCount   int `json:"object_type_count,omitzero"`
	RelationTypeCount int `json:"relation_type_count,omitzero"`
	// ObjectTypeNames appears on a navigation shell for the object types that none of its
	// concept groups leads to, so that a caller can ask for them by name (see KnDetailScope).
	ObjectTypeNames []string `json:"object_type_names,omitempty"`
	// NotFound lists what a scoped request named and the network does not have.
	NotFound []string `json:"not_found,omitempty"`
	// Notice appears whenever the answer carries less than the level asked for: on the
	// navigation shell, and on an outline (see FitWithin). On a compact answer it says the
	// model is complete and how to read it.
	Notice string `json:"notice,omitempty"`
	// DanglingObjectTypeIDs lists the object types answered with Status "dangling", in
	// listing order: their bound resource no longer exists.
	DanglingObjectTypeIDs []string `json:"dangling_object_type_ids,omitempty"`

	// Scoped marks an answer narrowed to a KnDetailScope.
	Scoped bool `json:"-"`

	navigationShell bool
	// labels are the names a query can use across the whole network, kept by NarrowTo.
	labels *conceptLabels
	// compact is the concept model as detail_level=compact answers it, in place of the arrays.
	compact *compactModel
}

// MarshalJSON marks concept lists omitted by the navigation shell as null, and writes the
// compact model in their place when there is one.
func (d KnowledgeNetworkDetail) MarshalJSON() ([]byte, error) {
	type detail KnowledgeNetworkDetail
	if d.compact != nil {
		return jsoncodec.Marshal(struct {
			detail
			SchemaComplete bool                `json:"schema_complete"`
			ConceptGroups  []*ConceptGroup     `json:"concept_groups"`
			ObjectTypes    []compactObjectType `json:"object_types"`
			RelationTypes  []string            `json:"relation_types"`
		}{detail(d), true, d.compact.conceptGroups, d.compact.objectTypes, d.compact.relationTypes})
	}
	if !d.navigationShell {
		return jsoncodec.Marshal(detail(d))
	}
	return jsoncodec.Marshal(struct {
		detail
		ObjectTypes   *[]*ObjectType   `json:"object_types"`
		RelationTypes *[]*RelationType `json:"relation_types"`
	}{detail: detail(d)})
}

// MaxSummaryObjectTypes is the size past which get_kn_detail answers with the
// network's navigation shell instead of its concept arrays.
//
// A summary object type costs about 1.1KB rendered, so the 1000-object network of
// #1877 came to 1.09MB -- past any caller's context, and a thousand authorization
// reads to produce something nobody could read. Two hundred is where the answer
// stops being one: it is already 218KB, and every network that works today is well
// under it.
const MaxSummaryObjectTypes = 200

// MaxSummaryRelationTypes is the same limit for the relation types.
//
// A relation entry is smaller than an object type and costs no downstream call, so
// it is not what made #1877 time out -- but it is a quarter of that network's 4.5MB
// and would carry a network past what a caller can read on its own. The reported
// network holds 2925 relation types over 1000 object types, so three per object type
// is what this model shape produces: 600 is the relation-side equivalent of the 200
// above, and at roughly 430 bytes an entry it lands in the same quarter-megabyte.
const MaxSummaryRelationTypes = 600

// NeedsNavigationShell reports whether this network is too large to answer with its
// concept arrays at any detail level. full is strictly larger than summary, so the
// size that rules out one rules out the other.
func (d *KnowledgeNetworkDetail) NeedsNavigationShell() bool {
	if d == nil {
		return false
	}
	return len(d.ObjectTypes) > MaxSummaryObjectTypes || len(d.RelationTypes) > MaxSummaryRelationTypes
}

// ReduceToNavigationShell keeps what a caller navigates by -- the network's own
// record and its concept groups -- and replaces the three concept arrays with their
// counts.
//
// This is the drill-down the tool description already prescribes at any size: pick
// concept groups here, or object types by name where no group leads to them, then ask
// for the structure of that scope. Callers who paged such a list would be scanning a
// knowledge model in name order, which is why the answer narrows instead of paginating.
//
// It runs before the per-object-type authorization reads and the metric counts, not
// after: those cost one downstream call per object type of a list this answer is not
// going to carry.
func (d *KnowledgeNetworkDetail) ReduceToNavigationShell() {
	if d == nil {
		return
	}
	d.ObjectTypeCount = len(d.ObjectTypes)
	d.RelationTypeCount = len(d.RelationTypes)
	d.ObjectTypeNames = d.shellObjectTypeNames()
	d.ObjectTypes = nil
	d.RelationTypes = nil
	d.compact = nil
	d.navigationShell = true
}

// NavigationShellNoticeKey names the localized notice that fits this shell.
//
// The shell tells a caller to narrow by concept groups, because that is the
// drill-down the tool prescribes. A network that defines none -- the 1000-object
// network of #1877 is one -- would be told to pick from an empty field, so its caller
// picks from the object type names instead. Where the names do not fit either, it is
// pointed at search_schema, which recalls by meaning and needs no scope.
func (d *KnowledgeNetworkDetail) NavigationShellNoticeKey() string {
	switch {
	case d == nil:
		return "KnDetailNavigationShellNoGroups"
	case d.Scoped:
		return "KnDetailScopeTooLarge"
	case len(d.ConceptGroups) > 0:
		return "KnDetailNavigationShell"
	case len(d.ObjectTypeNames) > 0:
		return "KnDetailNavigationShellNames"
	}
	return "KnDetailNavigationShellNoGroups"
}

// Detail levels for get_kn_detail progressive disclosure.
const (
	DetailLevelSummary = "summary" // skeleton + property name/type/comment (default)
	DetailLevelFull    = "full"    // everything, incl. field mappings / operators / mapping rules
)

// Slim trims a get_kn_detail response for progressive disclosure.
//
// It always dedups concept_groups: the exported detail repeats every ObjectType /
// RelationType / ActionType both at the top level (the authoritative arrays every
// consumer reads) and nested inside each ConceptGroup. The nested copies are unused,
// so we drop them and keep only object_type_ids as the group boundary.
//
// It always drops _score, which this response has no notion of: get_kn_detail is not a
// search, and every concept comes back scored 0.
//
// Unless level is DetailLevelFull, it also strips the heavy per-property detail —
// data-property field mappings and query operators, logic-property data sources and
// parameters, relation mapping rules — while keeping property name/type so an agent
// still sees the schema shape. Callers fetch the stripped detail on demand via
// get_object_types / get_relation_types.
//
// Summary drops two more things from the object and relation entries themselves:
//
//   - module_type, which repeats for every entry of an array that already says which
//     kind it holds;
//   - comment, the long prose describing what a concept means. It is the single largest
//     part of a summary — measured on the test deployment, 18.7KB of one 53.8KB network,
//     35% — and get_object_types / get_relation_types / get_action_info return it for the
//     few concepts a caller actually drills into. The tool schema has described comment as
//     full-only since the progressive disclosure work; this is the behaviour catching up.
//
// Compact is written from the same trimmed model, before the display names go (see
// newCompactModel); a network answered with its navigation shell has nothing to write.
//
// Concept group comments stay: choosing 1-3 relevant groups is what the summary is for,
// and their names alone do not carry enough to choose by. Tags stay everywhere, because a
// tag such as requires_confirmation changes how a caller may use the concept.
func (d *KnowledgeNetworkDetail) Slim(level string) {
	if d == nil {
		return
	}
	// Always dedup: nested concept-group instances duplicate the top-level arrays.
	for _, g := range d.ConceptGroups {
		if g == nil {
			continue
		}
		g.ObjectTypes = nil
		g.RelationTypes = nil
	}
	for _, o := range d.ObjectTypes {
		if o != nil {
			o.Score = 0
		}
	}
	for _, r := range d.RelationTypes {
		if r != nil {
			r.Score = 0
		}
	}
	// Property and relation declarations are search_schema's to surface; no level of this answer
	// carries them, except lifecycle and the fallback marking (see OmitRelationDeclarations).
	OmitPropertyDeclarations(d.ObjectTypes)
	OmitRelationDeclarations(d.RelationTypes)
	if level == DetailLevelFull {
		return
	}
	if level == DetailLevelBrief {
		// A few KB is what brief promises, whatever the size of the network.
		d.ObjectTypeNames = nil
	}
	if level == DetailLevelCompact {
		if d.navigationShell {
			d.countGroupMembers()
		} else {
			d.compact = newCompactModel(d)
		}
	}
	for _, o := range d.ObjectTypes {
		if o == nil {
			continue
		}
		o.ModuleType = ""
		o.Comment = ""
		// summary keeps only name+type per property so the array is flat and uniform
		// (TOON then renders it as a compact table); drop display_name/comment and the
		// heavy mapped_field/operators/logic sources. Full detail via get_object_types.
		for _, p := range o.DataProperties {
			if p == nil {
				continue
			}
			p.DisplayName = ""
			p.Comment = ""
			p.MappedField = nil
			p.ConditionOperations = nil
		}
		for _, lp := range o.LogicProperties {
			if lp == nil {
				continue
			}
			lp.DisplayName = ""
			lp.Comment = ""
			lp.DataSource = nil
			lp.Parameters = nil
		}
	}
	for _, r := range d.RelationTypes {
		if r == nil {
			continue
		}
		r.ModuleType = ""
		r.Comment = ""
		r.MappingRules = nil
		r.SourceObjectType = nil
		r.TargetObjectType = nil
	}
}

// ObjectTypesResp is the get_object_types response: the requested object types in
// full detail, plus any requested ids that matched nothing.
type ObjectTypesResp struct {
	KnID        string        `json:"kn_id"`
	ObjectTypes []*ObjectType `json:"object_types"`
	Missing     []string      `json:"missing,omitempty"`
	// MissingFields lists the names a call asked for in fields that an object type does not have
	// or the caller may not see.
	MissingFields []MissingField `json:"missing_fields,omitempty"`

	// The two below appear only when the caller listed instead of naming ids.
	// TotalCount is how many object types the caller may see in this network, so a
	// page can be read as "20 of 1000" rather than "20, and who knows". It is set on
	// every listing, so an empty one says 0 (#3414), and nil when ids were named.
	TotalCount *int64 `json:"total_count,omitempty"`
	// NextOffset is the offset that continues the walk, absent on the last page.
	// The caller should not compute it: what it means is this service's business,
	// and a caller that derives it will be wrong the day the walk changes.
	NextOffset *int `json:"next_offset,omitempty"`
	// Notice says when the request was not honoured as asked -- today, only when a
	// limit past the maximum was answered with the maximum. Quietly returning fewer
	// rows than were asked for is how a caller concludes the network is small.
	Notice string `json:"notice,omitempty"`
}

// Object type index bounds for get_object_types without ids.
//
// A listed entry is an index entry -- id, name, comment, tags, data source -- at
// a few hundred bytes, because what a caller without ids needs is something to
// choose by and then name. Two hundred of those is about the size of a small
// network's whole summary, and fifty walks a 1000-object network in twenty
// calls. Definitions come from naming the ids, which is the same progressive
// disclosure get_kn_detail's summary and this tool's by-id path already are.
const (
	DefaultObjectTypePageSize = 50
	MaxObjectTypePageSize     = 200
)

// ResolveObjectTypePage clamps a caller's paging inputs to the bounds above.
// A negative offset is a typo, not a request to walk backwards; a limit past the
// maximum is answered with the maximum rather than refused, because the caller
// asked for more of a thing they can simply ask for again.
// It reports whether the limit was cut down, because a page shorter than the one
// asked for, with nothing said about it, reads as a network that ran out.
func ResolveObjectTypePage(offset, limit int) (resolvedOffset, resolvedLimit int, clamped bool) {
	if offset < 0 {
		offset = 0
	}
	switch {
	case limit <= 0:
		limit = DefaultObjectTypePageSize
	case limit > MaxObjectTypePageSize:
		limit, clamped = MaxObjectTypePageSize, true
	}
	return offset, limit, clamped
}

// NextObjectTypeOffset is the offset that continues a walk, or nil on the last
// page. It takes what the listing scanned, not what the page carries.
//
// A window that scanned nothing ends the walk even when the total says otherwise:
// the total can move under a walk, and trusting it over what was actually read is
// how a caller ends up looping on an empty page.
func NextObjectTypeOffset(offset, scanned int, total int64) *int {
	if scanned == 0 {
		return nil
	}
	next := offset + scanned
	if int64(next) >= total {
		return nil
	}
	return &next
}

// ObjectTypePage is one page of a knowledge network's object types, with the
// total the caller may see. bkn-backend applies the caller's authorization
// before paging, so the total and the offsets are over what they can read.
type ObjectTypePage struct {
	Entries    []*ObjectType
	TotalCount int64
	// Scanned is how many object types the listing covered for this window, which
	// is what a walk advances by. Entries can be shorter -- reading one of them in
	// full can turn up nothing the caller may see -- and advancing by the entries
	// would then re-read the window it just consumed, or stop while rows remain.
	Scanned int
}

// RelationTypesResp is the get_relation_types response: the requested relation
// types in full detail, plus any requested ids that matched nothing.
type RelationTypesResp struct {
	KnID          string          `json:"kn_id"`
	RelationTypes []*RelationType `json:"relation_types"`
	Missing       []string        `json:"missing,omitempty"`

	// The three below appear only when the caller listed instead of naming ids, and
	// mean what they mean on ObjectTypesResp.
	TotalCount *int64 `json:"total_count,omitempty"`
	NextOffset *int   `json:"next_offset,omitempty"`
	Notice     string `json:"notice,omitempty"`
}

// FilterObjectTypes returns the object types whose ID (or, as a fallback, Name)
// appears in ids, in request order and de-duplicated, plus the ids that matched
// nothing. This is the drill-down that get_kn_detail's summary level omits; it
// keeps the heavy per-property detail (mapped_field, condition_operations, logic
// sources), but drops the property display_name
// (a UI label of little value to an agent).
func (d *KnowledgeNetworkDetail) FilterObjectTypes(ids []string) (matched []*ObjectType, missing []string) {
	if d == nil {
		return nil, ids
	}
	byKey := make(map[string]*ObjectType, len(d.ObjectTypes)*2)
	for _, o := range d.ObjectTypes {
		if o != nil {
			byKey[o.ID] = o
		}
	}
	for _, o := range d.ObjectTypes {
		if o != nil && o.Name != "" {
			if _, exists := byKey[o.Name]; !exists {
				byKey[o.Name] = o
			}
		}
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		o, ok := byKey[id]
		if !ok {
			missing = append(missing, id)
			continue
		}
		if seen[o.ID] {
			continue
		}
		seen[o.ID] = true
		for _, p := range o.DataProperties {
			if p != nil {
				p.DisplayName = ""
			}
		}
		for _, lp := range o.LogicProperties {
			if lp != nil {
				lp.DisplayName = ""
			}
		}
		matched = append(matched, o)
	}
	return matched, missing
}

// FilterRelationTypes mirrors FilterObjectTypes for relation types.
func (d *KnowledgeNetworkDetail) FilterRelationTypes(ids []string) (matched []*RelationType, missing []string) {
	if d == nil {
		return nil, ids
	}
	byKey := make(map[string]*RelationType, len(d.RelationTypes)*2)
	for _, r := range d.RelationTypes {
		if r != nil {
			byKey[r.ID] = r
		}
	}
	for _, r := range d.RelationTypes {
		if r != nil && r.Name != "" {
			if _, exists := byKey[r.Name]; !exists {
				byKey[r.Name] = r
			}
		}
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		r, ok := byKey[id]
		if !ok {
			missing = append(missing, id)
			continue
		}
		if seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		matched = append(matched, r)
	}
	return matched, missing
}

// ListKnReq describes a knowledge-network list request.
// ListKnReq lists the query parameters of the knowledge network.
type ListKnReq struct {
	NamePattern string `json:"name_pattern,omitempty"` // Fuzzy-filter by name.
	Limit       int    `json:"limit,omitzero"`         // Number of single pages, default 20.
	Offset      int    `json:"offset,omitzero"`        // Offset, used to turn pages.
	Sort        string `json:"sort,omitempty"`         // Sortfield, default update_time.
	Direction   string `json:"direction,omitempty"`    // Asc / desc, default desc.
}

// KnBrief Knowledge Network Summary (for list)
type KnBrief struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	ModuleType  string `json:"module_type,omitempty"`
}

// ListKnResp Knowledge Network List Response.
type ListKnResp struct {
	Entries    []*KnBrief `json:"entries"`
	TotalCount int64      `json:"total_count"`
}

// CypherQueryReq asks bkn-backend to compile one read-only Cypher query
// against a knowledge network and run it.
type CypherQueryReq struct {
	KnID   string `json:"-"`
	Branch string `json:"-"`
	Query  string `json:"query"`
	// Parameters supply what the query writes as $name. They are values only:
	// a parameter changes which rows come back, never which resource or
	// column is read.
	Parameters map[string]any `json:"parameters,omitempty"`
	// ObjectProperties names, per returned node variable, the properties its
	// node value should carry besides its identity.
	ObjectProperties map[string][]string `json:"object_properties,omitempty"`
	// Explain asks for the query's plan instead of its rows: the query is
	// compiled and authorized as it would be to run, and nothing is read.
	Explain bool `json:"explain,omitzero"`
	// TimeoutSec asks bkn-backend for a statement timeout shorter than its
	// configured one, in seconds; zero leaves the configured one.
	TimeoutSec int `json:"timeout_sec,omitzero"`
}

// CypherQueryColumn is one output column of a Cypher query.
type CypherQueryColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// CypherQueryResp carries the rows a Cypher query produced. The generated SQL
// is deliberately absent: it names physical tables and columns, which a caller
// is not entitled to just because they may read the data.
type CypherQueryResp struct {
	Columns []CypherQueryColumn `json:"columns"`
	// Notes are written here, not by bkn-backend: each says that a numeric
	// column is null in some rows, so that a reader does not take it for 0.
	Notes   []string         `json:"notes,omitempty"`
	Entries []map[string]any `json:"entries"`
	// ValueTypes and Execution come with a query that returns nodes,
	// relationships, maps or collect(...). They are passed through as
	// bkn-backend wrote them, since bkn-backend owns their shape.
	ValueTypes json.RawMessage `json:"value_types,omitempty"`
	Execution  json.RawMessage `json:"execution,omitempty"`
	// Plan comes back instead of rows when the query asked to be explained,
	// as bkn-backend wrote it.
	Plan json.RawMessage `json:"plan,omitempty"`
	// Limited says the query wrote no LIMIT and stopped at the default
	// number of rows, so more may match.
	Limited            bool                     `json:"limited,omitzero"`
	TraceDescriptor    json.RawMessage          `json:"-"`
	PermissionImpacts  []ObjectPermissionImpact `json:"-"`
	PermissionGuidance []*PermissionGuidance    `json:"permission_guidance,omitempty"`
}

// ObjectPermissionImpact is a structured signal that an object type's
// property or row policy affected a tool result.
type ObjectPermissionImpact struct {
	ObjectTypeID     string   `json:"object_type_id"`
	Properties       []string `json:"properties,omitempty"`
	RowFilterApplied bool     `json:"row_filter_applied,omitzero"`
}

type BknBackendAccess interface {
	// GetKnowledgeNetworkDetail returns the network record plus the concept groups, object types,
	// relation types and action types the caller may see. It is assembled from the default
	// network read and the child lists, never from mode=export, so a caller authorized only on
	// some child resources gets those instead of a refusal.
	GetKnowledgeNetworkDetail(ctx context.Context, knID string) (*KnowledgeNetworkDetail, error)

	// ListKnowledgeNetworks lists knowledge networks (used to discover kn_id)
	ListKnowledgeNetworks(ctx context.Context, req *ListKnReq) (resp *ListKnResp, err error)

	// RunCypherQuery compiles a read-only Cypher query against a knowledge
	// network and returns its rows.
	RunCypherQuery(ctx context.Context, req *CypherQueryReq) (*CypherQueryResp, error)

	// SearchObjectTypes Search object types
	SearchObjectTypes(ctx context.Context, query *QueryConceptsReq) (objectTypes *ObjectTypeConcepts, err error)
	// GetObjectTypeDetail Get object type details
	GetObjectTypeDetail(ctx context.Context, knID string, otIds []string, includeDetail bool) ([]*ObjectType, error)
	// ListObjectTypes reads one page of the network's object types in name order,
	// for a caller that has no ids yet. Name order because a walk has to be
	// repeatable: the export read had no order at all, and a page of an unordered
	// list is not a page of anything.
	ListObjectTypes(ctx context.Context, knID string, offset, limit int) (*ObjectTypePage, error)

	// SearchRelationTypes Search relation types
	SearchRelationTypes(ctx context.Context, query *QueryConceptsReq) (releationTypes *RelationTypeConcepts, err error)
	// GetRelationTypeDetail Get relation type details
	GetRelationTypeDetail(ctx context.Context, knID string, rtIDs []string, includeDetail bool) ([]*RelationType, error)
}

// PropertySearchBknBackendAccess finds the data properties of some object types a question is
// about. search_schema uses it to give a wide object type's relevant properties in full; a client
// without it leaves every property in.
type PropertySearchBknBackendAccess interface {
	SearchObjectTypeProperties(ctx context.Context, knID string, req *PropertySearchReq) (*PropertySearchResp, error)
}

// PropertySearchReq is the body of bkn-backend's object type property search.
type PropertySearchReq struct {
	Query          string   `json:"query"`
	ObjectTypeIDs  []string `json:"object_type_ids"`
	LimitPerObject int      `json:"limit_per_object,omitempty"`
}

// PropertySearchResp lists, per object type, the properties found, best first. An object type
// without any is left out.
type PropertySearchResp struct {
	Entries []*ObjectTypePropertyHits `json:"entries"`
	// Semantic is true when bkn-backend compared meanings with a query vector. False, or absent
	// from an older bkn-backend, means it matched words only.
	Semantic bool `json:"semantic"`
}

type ObjectTypePropertyHits struct {
	ObjectTypeID string         `json:"object_type_id"`
	Properties   []*PropertyHit `json:"properties"`
}

type PropertyHit struct {
	Name  string  `json:"name"`
	Score float64 `json:"score"`
}

// BranchBknBackendAccess is required when discovery names a non-main
// branch. Legacy readers continue to serve the default main branch only.
type BranchBknBackendAccess interface {
	GetKnowledgeNetworkDetailBranch(ctx context.Context, knID, branch string) (*KnowledgeNetworkDetail, error)
	ListObjectTypesBranch(ctx context.Context, knID, branch string, offset, limit int) (*ObjectTypePage, error)
	GetObjectTypeDetailBranch(ctx context.Context, knID, branch string, otIDs []string, includeDetail bool) ([]*ObjectType, error)
}

// KNProxyResolver is implemented by BKN clients used on managed execution
// paths without widening the read-only backend interface.
type KNProxyResolver interface {
	ResolveKNProxyBinding(ctx context.Context, binding KNProxyBinding) (*KNProxyAccount, error)
}

// ValueTypeReader reads a knowledge network's value types. It is implemented by the bkn-backend
// client next to BknBackendAccess rather than inside it, so that test doubles of that interface
// need not grow a method only search_schema uses.
type ValueTypeReader interface {
	// ListValueTypes returns every value type of the network's main branch.
	ListValueTypes(ctx context.Context, knID string) ([]*ValueType, error)
}

// ValueType is a BKN spec 3.0 value type (SPECIFICATION.md §16), as bkn-backend returns it. Only
// the enum and the unit are read: search_schema expands the enum, and gives the unit, on the
// properties that name the value type. range, length and pattern are not read, as they are not
// output for a property that declares them directly.
type ValueType struct {
	ID       string           `json:"id"`
	Name     string           `json:"name"`
	BaseType string           `json:"base_type"`
	Unit     string           `json:"unit,omitempty"`
	Enum     []*ValueTypeEnum `json:"enum,omitempty"`
}

// ValueTypeEnum is one enum item. The value is text whatever the base type.
type ValueTypeEnum struct {
	Value      string `json:"value"`
	Display    string `json:"display"`
	Deprecated bool   `json:"deprecated,omitzero"`
}

// KNProxyBinding identifies one exact server-derived capability grant source.
type KNProxyBinding struct {
	KNID       string `json:"-"`
	ChildType  string `json:"child_type"`
	ChildID    string `json:"child_id"`
	TargetType string `json:"target_type"`
	TargetID   string `json:"target_id"`
	Operation  string `json:"operation"`
}

const (
	// KNProxyChildTypeLogicProperty binds an object type's logic property to the
	// Tool box its tool data source names. Context Loader uses it only to read
	// that tool's definition; running it stays with ontology-query.
	KNProxyChildTypeLogicProperty = "logic_property"
	KNProxyTargetTypeToolBox      = "tool_box"
	KNProxyOperationExecute       = "execute"
)

// KNProxyAccount is the runtime subset of BKN's managed proxy mapping.
type KNProxyAccount struct {
	KNID             string `json:"kn_id"`
	ProxyAccountID   string `json:"proxy_account_id"`
	ProxyAccountType string `json:"proxy_account_type"`
	LifecycleStatus  string `json:"lifecycle_status"`
	Version          int64  `json:"version"`
	SyncStatus       string `json:"sync_status"`
}

// OmitPropertyDeclarations clears the BKN spec 3.0 property declarations and the object type and
// property aliases from the given object types. Only search_schema surfaces them; get_kn_detail
// and get_object_types answer as they did before declarations existed, which keeps their size
// where it was.
func OmitPropertyDeclarations(objectTypes []*ObjectType) {
	for _, o := range objectTypes {
		if o == nil {
			continue
		}
		o.Aliases = nil
		for _, p := range o.DataProperties {
			if p == nil {
				continue
			}
			p.Aliases = nil
			p.Semantic = ""
			p.Required = false
			p.Constraints = nil
		}
	}
}

// OmitRelationDeclarations clears the BKN spec 3.0 relation declarations, and those of the relation
// properties, from the given relation types, keeping the ones a caller needs to use a relation
// listed or looked up by id safely: lifecycle says what replaces a deprecated relation, and
// importance with fallback_for marks a fallback path, which these answers list beside its primary.
// Without them a caller could add up the results of both (SPECIFICATION.md §7.6). search_schema
// surfaces the rest.
func OmitRelationDeclarations(relationTypes []*RelationType) {
	for _, r := range relationTypes {
		if r == nil {
			continue
		}
		r.ReverseName = ""
		r.Aliases = nil
		r.Cardinality = ""
		r.Constraints = nil
		r.Verification = ""
		omitRelationPropertyDeclarations(r.MappingRules)
	}
}

// relationPropertyDeclarations are the keys OmitPropertyDeclarations clears from an object type
// property; a relation property carries the same ones.
var relationPropertyDeclarations = []string{"aliases", "semantic", "required", "constraints"}

// omitRelationPropertyDeclarations clears the declarations of the relation properties an indirect
// relation carries in mapping_rules.properties, the way OmitPropertyDeclarations does for object
// type properties: the name, display name, type, comment and mapped field stay. mapping_rules is
// read from bkn-backend for each answer, so editing it in place touches nothing shared.
func omitRelationPropertyDeclarations(mappingRules any) {
	rules, ok := mappingRules.(map[string]any)
	if !ok {
		return
	}
	properties, ok := rules["properties"].([]any)
	if !ok {
		return
	}
	for _, p := range properties {
		property, ok := p.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range relationPropertyDeclarations {
			delete(property, key)
		}
	}
}
