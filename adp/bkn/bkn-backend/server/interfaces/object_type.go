// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/maskrule"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/data_type"
)

const (
	MAX_PROPERTY_NUM = 1000
	// Logical property types. A logical property is one read-only Cypher statement that starts from
	// the current instance and returns one scalar column.
	LOGIC_PROPERTY_TYPE_CYPHER = "cypher"
	// LOGIC_PROPERTY_TYPE_TOOL is retired: a tool-backed logical property is rejected on save and
	// import. Stored ones are kept as they are.
	LOGIC_PROPERTY_TYPE_TOOL = "tool"
)

var (
	OBJECT_TYPE_SORT = map[string]string{
		"name":        "f_name",
		"update_time": "f_update_time",
	}

	// Primary key property types can only be integer, unsigned integer, string, text, date, datetime, or timestamp.
	// Query results format datetime and timestamp values in the deployment time zone, so the
	// key text that names an instance stays the same within a deployment.
	ValidPrimaryKeyTypes = map[string]bool{
		data_type.DATATYPE_INTEGER:          true,
		data_type.DATATYPE_UNSIGNED_INTEGER: true,
		data_type.DATATYPE_STRING:           true,
		data_type.DATATYPE_TEXT:             true,
		data_type.DATATYPE_DATE:             true,
		data_type.DATATYPE_DATETIME:         true,
		data_type.DATATYPE_TIMESTAMP:        true,
	}

	// Display property types support integer, unsigned integer, float, decimal, string, text, date, timestamp, time, datetime, and boolean.
	ValidDisplayKeyTypes = map[string]bool{
		data_type.DATATYPE_INTEGER:          true,
		data_type.DATATYPE_UNSIGNED_INTEGER: true,
		data_type.DATATYPE_FLOAT:            true,
		data_type.DATATYPE_DECIMAL:          true,
		data_type.DATATYPE_STRING:           true,
		data_type.DATATYPE_TEXT:             true,
		data_type.DATATYPE_DATE:             true,
		data_type.DATATYPE_TIMESTAMP:        true,
		data_type.DATATYPE_TIME:             true,
		data_type.DATATYPE_DATETIME:         true,
		data_type.DATATYPE_BOOLEAN:          true,
	}

	// Logical resource types must be valid. Only Cypher-backed logical properties are accepted.
	ValidLogicSourceTypes = map[string]bool{
		LOGIC_PROPERTY_TYPE_CYPHER: true,
	}

	// Valid property types are integer, unsigned integer, float, decimal, string, keyword, text, date, timestamp, time, datetime, boolean, binary, json, vector, point, shape, and ip.
	ValidDataPropertyTypes = map[string]bool{
		data_type.DATATYPE_INTEGER:          true,
		data_type.DATATYPE_UNSIGNED_INTEGER: true,
		data_type.DATATYPE_STRING:           true,
		data_type.DATATYPE_KEYWORD:          true,
		data_type.DATATYPE_FLOAT:            true,
		data_type.DATATYPE_DECIMAL:          true,
		data_type.DATATYPE_TEXT:             true,
		data_type.DATATYPE_DATE:             true,
		data_type.DATATYPE_TIMESTAMP:        true,
		data_type.DATATYPE_TIME:             true,
		data_type.DATATYPE_DATETIME:         true,
		data_type.DATATYPE_BOOLEAN:          true,
		data_type.DATATYPE_BINARY:           true,
		data_type.DATATYPE_JSON:             true,
		data_type.DATATYPE_VECTOR:           true,
		data_type.DATATYPE_POINT:            true,
		data_type.DATATYPE_SHAPE:            true,
		data_type.DATATYPE_IP:               true,
	}
)

type ObjectTypeWithKeyField struct {
	OTID            string           `json:"id" mapstructure:"id"`
	OTName          string           `json:"name" mapstructure:"name"`
	DataSource      *ResourceInfo    `json:"data_source" mapstructure:"data_source"`
	DataProperties  []*DataProperty  `json:"data_properties,omitempty" mapstructure:"data_properties"`
	LogicProperties []*LogicProperty `json:"logic_properties,omitempty" mapstructure:"logic_properties"`
	PrimaryKeys     []string         `json:"primary_keys" mapstructure:"primary_keys"`
	DisplayKey      string           `json:"display_key" mapstructure:"display_key"`
	IncrementalKey  string           `json:"incremental_key" mapstructure:"incremental_key"`
	// ConditionOperations []string         `json:"condition_operations"`
}

// object type
type ObjectType struct {
	ObjectTypeWithKeyField `mapstructure:",squash"`
	CommonInfo             `mapstructure:",squash"`
	// Aliases are the other names of the object type (BKN spec 3.0, §6.8). An interactive update
	// that leaves them out keeps the stored ones.
	Aliases []string `json:"aliases,omitempty" mapstructure:"aliases"`
	// Lifecycle says whether the object type is still in use (BKN spec 3.0, §4.3); nil is active. It
	// is not Status, which holds the index information.
	Lifecycle *Lifecycle `json:"lifecycle,omitzero" mapstructure:"lifecycle"`
	// declared names the declaration fields the JSON carried, null included.
	declared map[string]bool

	// Kinds lists the platform behaviours the object type has, each configured by the field of
	// the same name; empty for a plain object type. Kinds are fixed once the object type exists.
	Kinds []string `json:"kinds,omitempty" mapstructure:"kinds"`
	// Event configures the event kind: the object type is an event class. An update that leaves
	// it out keeps the stored configuration.
	Event *ObjectTypeEvent `json:"event,omitempty" mapstructure:"event"`

	KNID          string          `json:"kn_id" mapstructure:"kn_id"`
	Branch        string          `json:"branch" mapstructure:"branch"`
	Revision      string          `json:"revision,omitempty" mapstructure:"-"`
	ConceptGroups []*ConceptGroup `json:"concept_groups,omitempty" mapstructure:"concept_groups"`

	Status *ObjectTypeStatus `json:"status,omitzero" mapstructure:"status"`
	// IndexStatus is assembled from the resource's current Vega local_status while responding. It
	// deliberately is not persisted: a stored boolean becomes stale as soon as Vega starts or
	// finishes rebuilding an index.
	IndexStatus *ObjectTypeIndexStatus `json:"index_status,omitzero" mapstructure:"-"`

	// Writable says whether instances of the object type can be created, changed and deleted, and
	// ReadOnlyReason why not. Both are worked out from the bound resource while responding and never
	// persisted; Writable is nil when that resource could not be read. They describe the object type,
	// not what the caller may do.
	Writable       *bool  `json:"writable,omitempty" mapstructure:"-"`
	ReadOnlyReason string `json:"read_only_reason,omitempty" mapstructure:"-"`

	// RowCount is Vega's exact measurement, exposed only with query_data permission and no row filter.
	RowCount     *int64 `json:"row_count" mapstructure:"-"`
	RowCountTime *int64 `json:"row_count_time,omitempty" mapstructure:"-"`

	Creator    AccountInfo `json:"creator" mapstructure:"creator"`
	CreateTime int64       `json:"create_time" mapstructure:"create_time"`
	Updater    AccountInfo `json:"updater" mapstructure:"updater"`
	UpdateTime int64       `json:"update_time" mapstructure:"update_time"`

	ModuleType string   `json:"module_type" mapstructure:"module_type"`
	Operations []string `json:"operations,omitempty"`

	// DataSourceMetadataUnavailable reports that the bound resource could not be read while this
	// response was assembled, so the fields derived from it (data_source.name, mapped field display
	// names and types, condition_operations) are missing rather than empty. It is set only by the
	// detail and search responses, never persisted, and omitted whenever the resource was read or
	// no longer exists: a deleted resource is a known answer, not an unknown one.
	DataSourceMetadataUnavailable bool `json:"data_source_metadata_unavailable,omitzero" mapstructure:"-"`

	PropertyMap  map[string]string `json:"-"` // Map from property name to display name
	IfNameModify bool              `json:"-"`

	// Vector.
	Vector []float32 `json:"_vector,omitempty"`
	Score  *float64  `json:"_score,omitempty"` // OpenSearch score used by concept search
}

type ObjectTypeStatus struct {
	IncrementalKey   string `json:"incremental_key" mapstructure:"incremental_key"`
	IncrementalValue string `json:"incremental_value" mapstructure:"incremental_value"`
	Index            string `json:"index" mapstructure:"index"`
	// IndexAvailable is retained only to read the legacy database column. It is not part of the
	// API contract and must not be used to decide the current resource index state.
	IndexAvailable bool  `json:"-" mapstructure:"-"`
	DocCount       int64 `json:"doc_count" mapstructure:"doc_count"`
	StorageSize    int64 `json:"storage_size" mapstructure:"storage_size"`
	UpdateTime     int64 `json:"update_time" mapstructure:"update_time"`
}

const (
	ObjectTypeIndexStateAvailable       = "available"
	ObjectTypeIndexStateUnavailable     = "unavailable"
	ObjectTypeIndexStateUnknown         = "unknown"
	ObjectTypeIndexStateResourceMissing = "resource_missing"
	ObjectTypeIndexStateNotApplicable   = "not_applicable"
)

// Why the instances of an object type cannot be written.
const (
	// ObjectTypeReadOnlyNoData: the object type is bound to no data.
	ObjectTypeReadOnlyNoData = "no_data"
	// ObjectTypeReadOnlyResourceMissing: the bound resource was deleted.
	ObjectTypeReadOnlyResourceMissing = "resource_missing"
	// ObjectTypeReadOnlyPlatformData: the platform writes the data, as for an event class.
	ObjectTypeReadOnlyPlatformData = "platform_data"
	// ObjectTypeReadOnlySourceData: the bound resource is not a Dataset but a table, an index, a
	// view or an API, which is only read.
	ObjectTypeReadOnlySourceData = "read_only_data"
	// ObjectTypeReadOnlyNoPrimaryKey: the Dataset is writable, but without a primary key an
	// instance cannot be told from another.
	ObjectTypeReadOnlyNoPrimaryKey = "no_primary_key"
)

// ObjectTypeIndexStatus describes the current ability to use the object type's bound resource
// index. State is a response-time projection of Vega's local_status, not a build-task status.
type ObjectTypeIndexStatus struct {
	State        string `json:"state"`
	SourceStatus string `json:"source_status,omitempty"`
}

// ObjectTypeIndexFeature describes an index feature configured for one object data property.
// Available is nil when Vega could not be read, so callers do not mistake an unknown answer for
// an unavailable feature.
type ObjectTypeIndexFeature struct {
	Type       string `json:"type"`
	Configured bool   `json:"configured"`
	Available  *bool  `json:"available"`
}

type SimpleObjectType struct {
	OTID   string `json:"id" mapstructure:"id"`
	OTName string `json:"name" mapstructure:"name"`
	Branch string `json:"branch" mapstructure:"branch"`
	Icon   string `json:"icon" mapstructure:"icon"`
	Color  string `json:"color" mapstructure:"color"`
}

type DataProperty struct {
	Name        string `json:"name" mapstructure:"name"`
	DisplayName string `json:"display_name" mapstructure:"display_name"`
	Type        string `json:"type" mapstructure:"type"`
	Comment     string `json:"comment" mapstructure:"comment"`

	MappedField *Field         `json:"mapped_field,omitzero" mapstructure:"mapped_field,omitempty"`
	MaskRule    *maskrule.Rule `json:"mask_rule,omitzero" mapstructure:"mask_rule,omitempty"`

	ConditionOperations []string `json:"condition_operations,omitempty"` // Operations supported by string fields
	// IndexFeatures is populated from the bound Vega resource schema while responding. It is not
	// accepted from or written to the object type definition.
	IndexFeatures []ObjectTypeIndexFeature `json:"index_features,omitempty" mapstructure:"-"`
	// Filterable says whether the bound resource can filter on the mapped field itself, from
	// the resource's own schema while responding. false means the property can be returned but
	// a condition on it is refused; index operators such as match and knn read their own index
	// fields and are listed in condition_operations. A dataset's text field compared through a
	// keyword subfield in its local index is true, as Cypher accepts the condition
	// (logics.VegaPropertyRefusesConditions). It is not accepted from or written to the
	// object type definition, and is absent when the resource metadata was not read.
	Filterable *bool `json:"filterable,omitempty" mapstructure:"-"`
	// MappedFieldMissing says the bound resource's own schema no longer has the mapped
	// field, so the property cannot be read until it is mapped again (#3516). It is set
	// while responding, only when the resource's fields can tell (logics.MappingFields),
	// and is not accepted from or written to the object type definition.
	MappedFieldMissing bool `json:"mapped_field_missing,omitzero" mapstructure:"-"`

	// The BKN spec 3.0 property declarations (SPECIFICATION.md §6.8). They describe what the data
	// should be, for understanding and display; nothing checks the source data against them. A
	// property without them reads and stores exactly as before.
	Aliases     []string             `json:"aliases,omitempty" mapstructure:"aliases,omitempty"`
	Semantic    string               `json:"semantic,omitempty" mapstructure:"semantic,omitempty"`
	Required    bool                 `json:"required,omitzero" mapstructure:"required,omitempty"`
	Constraints *PropertyConstraints `json:"constraints,omitzero" mapstructure:"constraints,omitempty"`

	retiredIndexConfigProvided bool
	// declared names the declaration fields the JSON carried, null included. An interactive update
	// keeps the stored value of a declaration field the request leaves out, so an old client that
	// edits a display name does not clear declarations it does not know.
	declared map[string]bool
}

// Declaration fields of a data property, as they are named in JSON.
const (
	DECLARATION_ALIASES     = "aliases"
	DECLARATION_SEMANTIC    = "semantic"
	DECLARATION_REQUIRED    = "required"
	DECLARATION_CONSTRAINTS = "constraints"
)

// DeclarationFields lists the declaration fields of a data property.
var DeclarationFields = []string{DECLARATION_ALIASES, DECLARATION_SEMANTIC, DECLARATION_REQUIRED, DECLARATION_CONSTRAINTS}

// PropertyConstraints is a property's entry in ### Property Constraints (SPECIFICATION.md §6.8). An
// empty field is not declared.
type PropertyConstraints struct {
	ValueType string       `json:"value_type,omitempty" mapstructure:"value_type,omitempty"`
	Range     *ValueRange  `json:"range,omitzero" mapstructure:"range,omitempty"`
	Length    *LengthRange `json:"length,omitzero" mapstructure:"length,omitempty"`
	Pattern   string       `json:"pattern,omitempty" mapstructure:"pattern,omitempty"`
	Unit      string       `json:"unit,omitempty" mapstructure:"unit,omitempty"`
	Unique    bool         `json:"unique,omitzero" mapstructure:"unique,omitempty"`
	CRS       string       `json:"crs,omitempty" mapstructure:"crs,omitempty"`
	Timezone  string       `json:"timezone,omitempty" mapstructure:"timezone,omitempty"`
}

// ValueRange is a closed interval: numbers for a numeric property, ISO 8601 text for a date or time
// property. Either bound may be absent.
type ValueRange struct {
	Min any `json:"min,omitzero" mapstructure:"min,omitempty"`
	Max any `json:"max,omitzero" mapstructure:"max,omitempty"`
}

// LengthRange is a closed interval on the number of characters.
type LengthRange struct {
	Min *int `json:"min,omitempty" mapstructure:"min,omitempty"`
	Max *int `json:"max,omitempty" mapstructure:"max,omitempty"`
}

// ClearedDeclaration is a stored declaration an overwrite would clear: the file the definition is
// overwritten with does not carry it.
type ClearedDeclaration struct {
	ObjectTypeID   string `json:"object_type_id,omitempty"`
	RelationTypeID string `json:"relation_type_id,omitempty"`
	ActionTypeID   string `json:"action_type_id,omitempty"`
	// Property is empty for a declaration of the definition itself, such as its aliases.
	Property string   `json:"property,omitempty"`
	Fields   []string `json:"fields"`
}

// EncodeIndexedConstraints rewrites the property constraints of a concept document for the concept
// index as JSON strings: data_properties[].constraints of an object type and
// mapping_rules.properties[].constraints of a relation type. The index maps unknown paths
// dynamically, and a range bound is a number on a numeric property but text on a date property:
// stored as they are, the first document would fix the field's type and every later one with the
// other kind would be refused. DecodeIndexedConstraints reverses it. A document without constraints
// is left as it is.
func EncodeIndexedConstraints(doc map[string]any) error {
	for _, props := range indexedPropertyLists(doc) {
		for _, prop := range props {
			p, ok := prop.(map[string]any)
			if !ok {
				continue
			}
			if c, exists := p[DECLARATION_CONSTRAINTS]; exists && c != nil {
				if _, done := c.(string); done {
					continue
				}
				encoded, err := json.Marshal(c)
				if err != nil {
					return err
				}
				p[DECLARATION_CONSTRAINTS] = string(encoded)
			}
		}
	}
	return nil
}

// DecodeIndexedConstraints reads back what EncodeIndexedConstraints wrote.
func DecodeIndexedConstraints(entry map[string]any) error {
	for _, props := range indexedPropertyLists(entry) {
		for _, prop := range props {
			p, ok := prop.(map[string]any)
			if !ok {
				continue
			}
			if encoded, isText := p[DECLARATION_CONSTRAINTS].(string); isText {
				constraints := &PropertyConstraints{}
				if err := json.Unmarshal([]byte(encoded), constraints); err != nil {
					return fmt.Errorf("data property %v constraints in the concept index: %w", p["name"], err)
				}
				p[DECLARATION_CONSTRAINTS] = constraints
			}
		}
	}
	return nil
}

// indexedPropertyLists returns the property lists of a concept document: the data properties of an
// object type and the relation properties of an indirect relation type.
func indexedPropertyLists(doc map[string]any) [][]any {
	var lists [][]any
	if props, ok := doc["data_properties"].([]any); ok {
		lists = append(lists, props)
	}
	if rules, ok := doc["mapping_rules"].(map[string]any); ok {
		if props, ok := rules[DECLARATION_PROPERTIES].([]any); ok {
			lists = append(lists, props)
		}
	}
	return lists
}

// IsEmpty reports whether the constraints declare nothing; {} in a request clears them.
func (c *PropertyConstraints) IsEmpty() bool {
	return c == nil || *c == (PropertyConstraints{})
}

// UnmarshalJSON records the removed index_config field without reintroducing it to the public model.
func (p *DataProperty) UnmarshalJSON(data []byte) error {
	type dataPropertyAlias DataProperty
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var value dataPropertyAlias
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*p = DataProperty(value)
	if rawIndexConfig, ok := raw["index_config"]; ok && string(rawIndexConfig) != "null" {
		p.retiredIndexConfigProvided = true
	}
	for _, field := range DeclarationFields {
		if _, ok := raw[field]; ok {
			if p.declared == nil {
				p.declared = map[string]bool{}
			}
			p.declared[field] = true
		}
	}
	return nil
}

// Declares reports whether the JSON this property was read from carried a declaration field, null
// included.
func (p *DataProperty) Declares(field string) bool {
	return p != nil && p.declared[field]
}

// DropImpliedRequired clears required on a primary key, which is required by definition, and
// forgets that the JSON carried it: a later check of the same property must not read the cleared
// value as a written false.
func (p *DataProperty) DropImpliedRequired() {
	if p == nil {
		return
	}
	p.Required = false
	delete(p.declared, DECLARATION_REQUIRED)
}

// HasDeclarations reports whether the property carries any declaration. Required on a primary key
// is implied and does not count.
func (p *DataProperty) HasDeclarations(primaryKeys []string) bool {
	if p == nil {
		return false
	}
	return len(p.Aliases) > 0 || p.Semantic != "" || !p.Constraints.IsEmpty() || (p.Required && !slices.Contains(primaryKeys, p.Name))
}

// KeepUndeclared copies from stored the declaration fields this property's JSON left out, the
// merge an interactive update makes. A field the JSON carried keeps the JSON's value, null and {}
// included, which clear it.
func (p *DataProperty) KeepUndeclared(stored *DataProperty) {
	if p == nil || stored == nil {
		return
	}
	if !p.Declares(DECLARATION_ALIASES) {
		p.Aliases = stored.Aliases
	}
	if !p.Declares(DECLARATION_SEMANTIC) {
		p.Semantic = stored.Semantic
	}
	if !p.Declares(DECLARATION_REQUIRED) {
		p.Required = stored.Required
	}
	if !p.Declares(DECLARATION_CONSTRAINTS) {
		p.Constraints = stored.Constraints
	}
	if p.Constraints.IsEmpty() {
		p.Constraints = nil
	}
	p.Aliases = NormalizeAliases(p.Aliases)
}

// HasRetiredIndexConfig reports whether the request contained the retired property-level index_config field.
func (p *DataProperty) HasRetiredIndexConfig() bool {
	return p != nil && p.retiredIndexConfigProvided
}

type LogicProperty struct {
	Name        string `json:"name" mapstructure:"name"`
	DisplayName string `json:"display_name" mapstructure:"display_name"`
	Type        string `json:"type" mapstructure:"type"`
	Comment     string `json:"comment" mapstructure:"comment"`
	// Index        bool          `json:"index" mapstructure:"index"`
	DataSource   *ResourceInfo `json:"data_source,omitzero" mapstructure:"data_source"`
	Parameters   []Parameter   `json:"parameters,omitempty" mapstructure:"parameters"`
	AnalysisDims []Field       `json:"analysis_dimensions,omitempty"`
}

type Field struct {
	Name        string  `json:"name" mapstructure:"name"`                                     // Technical name
	Type        string  `json:"type,omitempty" mapstructure:"type,omitempty"`                 // Field type
	DisplayName string  `json:"display_name,omitempty" mapstructure:"display_name,omitempty"` // Display name
	Comment     *string `json:"comment,omitzero"`                                             // Field comment from the view
}

type Parameter struct {
	Name        string  `json:"name" mapstructure:"name"`
	Type        string  `json:"type" mapstructure:"type"`                               // Parameter type
	Source      string  `json:"source,omitempty" mapstructure:"source,omitempty"`       // Source type
	Operation   string  `json:"operation,omitempty" mapstructure:"operation,omitempty"` // Operator for a logical-property parameter
	ValueFrom   string  `json:"value_from,omitempty" mapstructure:"value_from,omitempty"`
	Value       any     `json:"value,omitzero" mapstructure:"value,omitempty"`
	IfSystemGen *bool   `json:"if_system_generate,omitempty" mapstructure:"if_system_generate,omitempty"`
	Comment     *string `json:"comment,omitzero" mapstructure:"comment,omitempty"` // Parameter comment supplied by the metric read
	Required    bool    `json:"required,omitzero" mapstructure:"required,omitempty"`
	Default     any     `json:"default,omitzero" mapstructure:"default,omitempty"`
}

type SimpleProperty struct {
	Name        string `json:"name" mapstructure:"name"`
	DisplayName string `json:"display_name" mapstructure:"display_name"`
}

// Object type pagination query.
type ObjectTypesQueryParams struct {
	PaginationQueryParameters
	NamePattern string
	Tag         string
	Branch      string
	KNID        string
	OTIDS       []string // Filter by object type IDs
	// Kind keeps only the object types whose kinds include it, such as event for event classes.
	Kind string
	// ExcludeKind leaves out the object types whose kinds include it.
	ExcludeKind string
}

// Object search list.
type ObjectTypes struct {
	Entries    []*ObjectType `json:"entries"`
	TotalCount *int64        `json:"total_count,omitempty"`
	NextCursor *string       `json:"next_cursor,omitzero"`
	OverallMs  int64         `json:"overall_ms"`
}

type ObjectTypeSampleDataColumn struct {
	DataIndex string `json:"data_index"`
	Title     string `json:"title"`
}

type ObjectTypeSampleDataQueryParams struct {
	Offset      int   `json:"offset,omitzero"`
	Limit       int   `json:"limit,omitzero"`
	NeedTotal   bool  `json:"need_total,omitzero"`
	SearchAfter []any `json:"search_after,omitempty"`
}

type ObjectTypeSampleData struct {
	Columns     []*ObjectTypeSampleDataColumn `json:"columns"`
	Entries     []map[string]any              `json:"entries"`
	Name        string                        `json:"name"`
	TotalCount  *int64                        `json:"total_count,omitempty"`
	SearchAfter []any                         `json:"search_after,omitempty"`
}

func (d *ObjectType) RevisionID() string { return d.OTID }

func (d *ObjectType) SetRevision(revision string) { d.Revision = revision }

func (d *ObjectType) GetRevision() string { return d.Revision }
