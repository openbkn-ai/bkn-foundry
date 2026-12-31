// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
)

const (
	// Object-type data sources aligned with bkn-backend.
	DATA_SOURCE_TYPE_RESOURCE = "resource"

	// Logical property types: one read-only Cypher statement that starts from the current instance.
	LOGIC_PROPERTY_TYPE_CYPHER = "cypher"

	// Logic-property parameter source types.
	LOGIC_PARAMS_VALUE_FROM_PROP  = "property"
	LOGIC_PARAMS_VALUE_FROM_INPUT = "input"
	LOGIC_PARAMS_VALUE_FROM_CONST = "const"
	LOGIC_PARAMS_VALUE_FROM_PARAM = "param" // RiskFunction parameter value sourced from a RiskType parameter; value is ParamDef.name.

	// System field constants.
	SYSTEM_PROPERTY_INSTANCE_ID       = "_instance_id"
	SYSTEM_PROPERTY_INSTANCE_IDENTITY = "_instance_identity"
	SYSTEM_PROPERTY_DISPLAY           = "_display"
)

// Object search request body.
type ObjectQueryBaseOnObjectType struct {
	// AggregateAllowApproximate is set by the metric executor for property aggregates.
	AggregateAllowApproximate *bool                   `json:"-"`
	Condition                 map[string]any          `json:"condition,omitempty"`
	Properties                []string                `json:"properties,omitempty"`
	PagingMode                *ResourceDataPagingMode `json:"paging_mode,omitempty"`
	PageQuery
	// Cursor is the opaque, authenticated pagination position exposed by object queries.
	Cursor string `json:"cursor,omitempty"`
	// ResourceCursor is the opaque Vega continuation state restored from Cursor.
	// It must never be accepted from or exposed to API callers directly.
	ResourceCursor string `json:"-"`

	KNID            string        `json:"-"`
	Branch          string        `json:"-"`
	ObjectTypeID    string        `json:"-"`
	ActualCondition *cond.CondCfg `json:"-"`
	// EffectiveRowFilterDigest is server derived and binds an opaque cursor to
	// the caller's effective row-filter decision. It is never accepted from or
	// returned to API clients.
	EffectiveRowFilterDigest string `json:"-"`
	RowFilterNoResults       bool   `json:"-"`
	// FollowPages fills Limit from several pages when an HTTP API resource
	// refuses Limit and Offset as one page. Internal reads, whose limit is not a
	// page size the caller chose, set it; a public object query reports the
	// refusal instead.
	FollowPages bool `json:"-"`
	CommonQueryParameters

	// Compatibility fields for validating identities and property sets in property queries.
	ObjectQueryInfo *ObjectQueryInfo `json:"-"`
}

type ObjectQueryInfo struct {
	InstanceIdentity []map[string]any `json:"_instance_identity,omitempty"`
	Properties       []string         `json:"properties,omitempty"`
}

type Objects struct {
	IsApproximate        bool                           `json:"-"` // Actual property-aggregate accuracy for metric executors.
	ObjectType           *ObjectType                    `json:"object_type,omitempty"`
	Datas                []map[string]any               `json:"datas"`
	TotalCount           *int64                         `json:"total_count,omitempty"`
	ResourceCursor       string                         `json:"-"`
	ResourceCursorExpiry *int64                         `json:"-"`
	Paging               *ObjectPagingResponse          `json:"paging"`
	Cursor               string                         `json:"cursor,omitempty"`
	OverallMs            int64                          `json:"overall_ms"`
	QuerySource          string                         `json:"query_source,omitempty"` // Actual Vega query channel: source or local_index.
	IsSorted             bool                           `json:"is_sorted"`
	Warnings             []string                       `json:"warnings,omitempty"`
	EffectivePermissions map[string]PropertyAccessLevel `json:"effective_permissions,omitempty"`
	// RowFilterApplied reports that the caller's effective row filter narrowed
	// this query. It never exposes the predicate itself, so callers can explain
	// a possibly incomplete result without learning the policy.
	RowFilterApplied bool `json:"row_filter_applied,omitzero"`
	// Incomplete reports that a scan could not read every matching object,
	// because the object type cannot be paged past its first page.
	Incomplete bool `json:"-"`
}

// ObjectAggregateQuery describes an internal aggregate over authorized object
// rows. Property names stay in the object-type namespace; the object service
// owns permission checks and physical-field mapping.
type ObjectAggregateQuery struct {
	MeasureProperty string
	Operation       string
	GroupBy         []string
	Having          *ObjectAggregateHaving
}

// ObjectAggregateHaving filters grouped aggregate values by their internal
// __value alias. Scalar result semantics remain the metric caller's concern.
type ObjectAggregateHaving struct {
	Operation string
	Value     any
}

// ObjectPagingResponse is the public object-query pagination envelope.
// NextCursor is an ontology-issued opaque token rather than a Vega cursor.
type ObjectPagingResponse struct {
	NextCursor   *string `json:"next_cursor"`
	ExpiresAtSec *int64  `json:"expires_at_sec"`
}

type ObjectTypeSampleDataColumn struct {
	DataIndex string `json:"data_index"`
	Title     string `json:"title"`
}

type ObjectTypeSampleData struct {
	Columns              []*ObjectTypeSampleDataColumn  `json:"columns"`
	Entries              []map[string]any               `json:"entries"`
	Name                 string                         `json:"name"`
	TotalCount           *int64                         `json:"total_count,omitempty"`
	Paging               *ObjectPagingResponse          `json:"paging"`
	EffectivePermissions map[string]PropertyAccessLevel `json:"effective_permissions,omitempty"`
}

// CypherProperty holds the parameters of a Cypher logical property while an object is read:
// Parameters are the values already known (a property of the instance, or a constant), and
// Inputs are the parameters the caller supplies in dynamic_params.
type CypherProperty struct {
	Parameters map[string]any `json:"parameters"`
	Inputs     []Parameter    `json:"inputs,omitempty"`
}

type Filter struct {
	Name      string `json:"name"`
	Operation string `json:"operation"`
	Value     any    `json:"value"`
}

type CommonQueryParameters struct {
	IncludeTypeInfo         bool
	IncludeLogicParams      bool
	IgnoreLocalIndex        bool
	ExcludeSystemProperties []string
	// RequiredFullProperties are request-local dependency fields. They may be
	// fetched for an internal calculation but are never made returnable solely
	// because they appear in this list.
	RequiredFullProperties []string `json:"-"`
}

type ObjectTypeWithKeyField struct {
	OTID            string              `json:"id" mapstructure:"id"`
	OTName          string              `json:"name" mapstructure:"name"`
	DataSource      *ResourceInfo       `json:"data_source" mapstructure:"data_source"`
	DataProperties  []cond.DataProperty `json:"data_properties,omitempty" mapstructure:"data_properties,omitempty"`
	LogicProperties []*LogicProperty    `json:"logic_properties,omitempty" mapstructure:"logic_properties,omitempty"`
	PrimaryKeys     []string            `json:"primary_keys" mapstructure:"primary_keys"`
	DisplayKey      string              `json:"display_key" mapstructure:"display_key"`

	// Compatibility fields for path-based subgraph query requests.
	Condition       map[string]any `json:"condition,omitempty" mapstructure:"condition,omitempty"`
	ActualCondition *cond.CondCfg  `json:"-"` // Filter for each object type in the path.
	PageQuery                      // Pagination for each object type in the path.
}

type ObjectType struct {
	ObjectTypeWithKeyField `mapstructure:",squash"`
	CommonInfo             `mapstructure:",squash"`

	KNID   string `json:"kn_id" mapstructure:"kn_id"`
	Branch string `json:"branch" mapstructure:"branch"`

	Status *ObjectTypeStatus `json:"status,omitempty" mapstructure:"status"`

	Creator    AccountInfo `json:"creator" mapstructure:"creator"`
	CreateTime int64       `json:"create_time" mapstructure:"create_time"`
	Updater    AccountInfo `json:"updater" mapstructure:"updater"`
	UpdateTime int64       `json:"update_time" mapstructure:"update_time"`

	ModuleType string `json:"module_type"`

	// IncrementalKey names the property that shows the data's changes. It decides
	// whether a result may be cached and is not part of any response.
	IncrementalKey string `json:"-" mapstructure:"-"`

	// Writable says whether instances of the object type can be created, changed and deleted, and
	// ReadOnlyReason why not, as bkn-backend works them out from the bound resource. Writable is nil
	// when that resource could not be read. They decide whether an action may write the object type
	// and are not part of any response.
	Writable       *bool  `json:"-" mapstructure:"-"`
	ReadOnlyReason string `json:"-" mapstructure:"-"`
}

type ObjectTypeStatus struct {
	IncrementalKey   string `json:"incremental_key" mapstructure:"incremental_key"`
	IncrementalValue string `json:"incremental_value" mapstructure:"incremental_value"`
	Index            string `json:"index" mapstructure:"index"`
	IndexAvailable   bool   `json:"index_available" mapstructure:"index_available"`
	DocCount         int64  `json:"doc_count" mapstructure:"doc_count"`
	StorageSize      int64  `json:"storage_size" mapstructure:"storage_size"`
	UpdateTime       int64  `json:"update_time" mapstructure:"update_time"`
}

type LogicProperty struct {
	Name        string        `json:"name" mapstructure:"name"`
	DisplayName string        `json:"display_name" mapstructure:"display_name"`
	Type        string        `json:"type" mapstructure:"type"`
	Comment     string        `json:"comment" mapstructure:"comment"`
	Index       bool          `json:"index" mapstructure:"index"`
	DataSource  *ResourceInfo `json:"data_source" mapstructure:"data_source"`
	Parameters  []Parameter   `json:"parameters" mapstructure:"parameters"`
}

type Parameter struct {
	Name      string  `json:"name" mapstructure:"name"`
	Type      string  `json:"type" mapstructure:"type"`     // Parameter type.
	Source    string  `json:"source" mapstructure:"source"` // Source type.
	Operation string  `json:"operation,omitempty" mapstructure:"operation,omitempty"`
	ValueFrom string  `json:"value_from,omitempty" mapstructure:"value_from,omitempty"`
	Value     any     `json:"value,omitzero" mapstructure:"value,omitempty"`
	Comment   *string `json:"comment,omitzero" mapstructure:"comment"` // Parameter note used when assigning live metric inputs to object-type metric properties.
	Required  bool    `json:"required,omitempty" mapstructure:"required,omitempty"`
	Default   any     `json:"default,omitzero" mapstructure:"default,omitempty"`
}

// Object property-value request body.
type ObjectPropertyValueQuery struct {
	InstanceIdentities []map[string]any          `json:"_instance_identities,omitempty"`
	Properties         []string                  `json:"properties,omitempty"`
	DynamicParams      map[string]map[string]any `json:"dynamic_params"`

	KNID         string `json:"-"`
	Branch       string `json:"-"`
	ObjectTypeID string `json:"-"`
	CommonQueryParameters
}
