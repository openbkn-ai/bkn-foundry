// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package logics

import (
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// NonSQLResourceCategories are the resource categories vega-backend cannot read as
// SQL; a table or a logical view is read through a SQL connector.
var NonSQLResourceCategories = map[string]bool{
	"dataset": true, "index": true, "file": true, "fileset": true, "api": true, "metric": true, "topic": true,
}

// MappingFields is the set of field names a property's mapped field must be one of to
// be read from the resource, or nil when the resource cannot tell. A resource read
// through SQL binds a statement's columns to exactly its schema's field names, case
// included, so a mapped field outside them is a mapping that no longer holds (#3516).
// A dataset or an index may serve a mapped field that is not a top-level field of its
// schema, and a resource without a schema or a category says nothing, so those are nil.
func MappingFields(resource *interfaces.VegaResource) map[string]bool {
	if resource == nil || len(resource.SchemaDefinition) == 0 || resource.Category == "" ||
		NonSQLResourceCategories[resource.Category] {
		return nil
	}
	fields := make(map[string]bool, len(resource.SchemaDefinition))
	for _, field := range resource.SchemaDefinition {
		if field != nil {
			fields[field.Name] = true
		}
	}
	return fields
}

// MissingMappedFields lists the properties whose mapped field is not among fields, in
// their order. A property without a mapped field is not mapped, so it is not listed;
// nil fields list nothing, as the resource cannot tell.
func MissingMappedFields(properties []*interfaces.DataProperty, fields map[string]bool) []*interfaces.DataProperty {
	if fields == nil {
		return nil
	}
	var missing []*interfaces.DataProperty
	for _, property := range properties {
		if property == nil || property.MappedField == nil || property.MappedField.Name == "" {
			continue
		}
		if !fields[property.MappedField.Name] {
			missing = append(missing, property)
		}
	}
	return missing
}
