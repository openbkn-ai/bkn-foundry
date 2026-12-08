// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"database/sql"
)

type pendingValueTypesKey struct{}

// WithPendingValueTypes makes the value types an import is about to write resolvable before they
// are committed: the object types of the same import name them.
func WithPendingValueTypes(ctx context.Context, valueTypes []*ValueType) context.Context {
	if len(valueTypes) == 0 {
		return ctx
	}
	return context.WithValue(ctx, pendingValueTypesKey{}, valueTypes)
}

// PendingValueTypes returns the value types WithPendingValueTypes put into ctx.
func PendingValueTypes(ctx context.Context) []*ValueType {
	valueTypes, _ := ctx.Value(pendingValueTypesKey{}).([]*ValueType)
	return valueTypes
}

// ValueType is a BKN spec 3.0 value type (SPECIFICATION.md §16): a base type with a set of value
// rules, named so that several data properties can share it through constraints.value_type. It
// has no authorization of its own; whoever may view or modify the knowledge network may view or
// modify its value types.
type ValueType struct {
	VTID       string `json:"id" mapstructure:"id"`
	VTName     string `json:"name" mapstructure:"name"`
	CommonInfo `mapstructure:",squash"`
	KNID       string `json:"kn_id" mapstructure:"kn_id"`
	Branch     string `json:"branch" mapstructure:"branch"`
	Revision   string `json:"revision,omitempty" mapstructure:"-"`

	BaseType            string `json:"base_type" mapstructure:"base_type"`
	ValueTypeDefinition `mapstructure:",squash"`

	Creator    AccountInfo `json:"creator" mapstructure:"creator"`
	CreateTime int64       `json:"create_time" mapstructure:"create_time"`
	Updater    AccountInfo `json:"updater" mapstructure:"updater"`
	UpdateTime int64       `json:"update_time" mapstructure:"update_time"`
	ModuleType string      `json:"module_type" mapstructure:"module_type"`

	// ReferenceCount is how many data properties of the network name this value type. Only a
	// list asked with include_reference_count carries it; it is never stored.
	ReferenceCount *int `json:"reference_count,omitempty" mapstructure:"-"`
}

// ValueTypeDefinition holds the value rules of a value type, stored as f_definition. An empty
// field is not declared; an enum goes with none of range, length and pattern.
type ValueTypeDefinition struct {
	Enum    []*ValueTypeEnumItem `json:"enum,omitempty" mapstructure:"enum,omitempty"`
	Range   *ValueRange          `json:"range,omitzero" mapstructure:"range,omitempty"`
	Length  *LengthRange         `json:"length,omitzero" mapstructure:"length,omitempty"`
	Pattern string               `json:"pattern,omitempty" mapstructure:"pattern,omitempty"`
	Unit    string               `json:"unit,omitempty" mapstructure:"unit,omitempty"`
}

// ValueTypeEnumItem is one enum item. Value is written as text whatever the base type; the base
// type says whether it is a number, a date or text.
type ValueTypeEnumItem struct {
	Value       string `json:"value" mapstructure:"value"`
	Display     string `json:"display" mapstructure:"display"`
	Deprecated  bool   `json:"deprecated,omitzero" mapstructure:"deprecated,omitempty"`
	Description string `json:"description,omitempty" mapstructure:"description,omitempty"`
}

// ValueTypeReference is a data property whose constraints name a value type.
type ValueTypeReference struct {
	ObjectTypeID   string `json:"object_type_id"`
	ObjectTypeName string `json:"object_type_name"`
	Property       string `json:"property"`
	PropertyType   string `json:"property_type"`
}

type ValueTypesQueryParams struct {
	PaginationQueryParameters
	NamePattern string
	Tag         string
	Branch      string
	KNID        string
	// IncludeReferenceCount fills ReferenceCount on every value type of the page, from one read
	// of the network's object types.
	IncludeReferenceCount bool
}

var ValueTypeSort = map[string]string{
	"name":        "f_name",
	"update_time": "f_update_time",
}

//go:generate mockgen -source value_type.go -destination mock/mock_value_type.go
type ValueTypeAccess interface {
	GetValueTypeIdentitiesByIDsOrNames(ctx context.Context, knID string, branch string, ids, names []string) ([]*ValueType, error)
	CreateValueTypes(ctx context.Context, tx *sql.Tx, valueTypes []*ValueType) error
	ListValueTypes(ctx context.Context, query ValueTypesQueryParams) ([]*ValueType, error)
	GetValueTypesByIDs(ctx context.Context, tx *sql.Tx, knID string, branch string, ids []string) ([]*ValueType, error)
	UpdateValueType(ctx context.Context, tx *sql.Tx, valueType *ValueType) error
	DeleteValueTypesByIDs(ctx context.Context, tx *sql.Tx, knID string, branch string, ids []string) (int64, error)
	DeleteValueTypesByKnID(ctx context.Context, tx *sql.Tx, knID string, branch string) (int64, error)
}

type ValueTypeService interface {
	CreateValueTypes(ctx context.Context, tx *sql.Tx, valueTypes []*ValueType, mode string) ([]string, error)
	// ValidateValueTypes runs the checks a save runs on each value type, writing nothing.
	ValidateValueTypes(ctx context.Context, valueTypes []*ValueType) error
	ListValueTypes(ctx context.Context, query ValueTypesQueryParams) ([]*ValueType, int, error)
	GetValueTypeByID(ctx context.Context, knID string, branch string, vtID string) (*ValueType, error)
	// GetValueTypeReferences lists the data properties that name the value type, as a refused
	// delete reports them.
	GetValueTypeReferences(ctx context.Context, knID string, branch string, vtID string) ([]ValueTypeReference, error)
	UpdateValueType(ctx context.Context, tx *sql.Tx, valueType *ValueType) error
	DeleteValueType(ctx context.Context, tx *sql.Tx, knID string, branch string, vtID string) error
	GetAllValueTypesByKnID(ctx context.Context, knID string, branch string) ([]*ValueType, error)
	DeleteValueTypesByKnID(ctx context.Context, tx *sql.Tx, knID string, branch string) error
}

func (d *ValueType) RevisionID() string { return d.VTID }

func (d *ValueType) SetRevision(revision string) { d.Revision = revision }

func (d *ValueType) GetRevision() string { return d.Revision }
