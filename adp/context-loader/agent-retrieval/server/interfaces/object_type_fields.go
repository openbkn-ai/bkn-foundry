// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"slices"
	"strings"
)

// MissingField is a property a get_object_types call named in fields that an object type does
// not have or the caller may not see; the two are not told apart, so a hidden property is not
// revealed by the answer.
type MissingField struct {
	ObjectTypeID string `json:"object_type_id"`
	Name         string `json:"name"`
}

// NormalizeFieldNames trims the requested property names and drops empty and repeated ones.
func NormalizeFieldNames(fields []string) []string {
	names := make([]string, 0, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if field != "" && !slices.Contains(names, field) {
			names = append(names, field)
		}
	}
	return names
}

// SelectObjectTypeFields keeps, on each object type, only the data and logic properties whose
// names are in fields, matched exactly, and reports by object type the names it does not have.
// Primary keys stay on the object type as they are. It runs after the caller's property
// visibility is applied, so a property the caller may not see is reported missing.
func SelectObjectTypeFields(objectTypes []*ObjectType, fields []string) []MissingField {
	missing := []MissingField{}
	for _, objectType := range objectTypes {
		if objectType == nil {
			continue
		}
		found := map[string]bool{}
		dataProperties := make([]*DataProperty, 0, len(fields))
		for _, property := range objectType.DataProperties {
			if property != nil && slices.Contains(fields, property.Name) {
				dataProperties = append(dataProperties, property)
				found[property.Name] = true
			}
		}
		logicProperties := make([]*LogicPropertyDef, 0)
		for _, property := range objectType.LogicProperties {
			if property != nil && slices.Contains(fields, property.Name) {
				logicProperties = append(logicProperties, property)
				found[property.Name] = true
			}
		}
		objectType.DataProperties = dataProperties
		objectType.LogicProperties = logicProperties
		for name := range objectType.EffectivePermissions {
			if !found[name] {
				delete(objectType.EffectivePermissions, name)
			}
		}
		for _, field := range fields {
			if !found[field] {
				missing = append(missing, MissingField{ObjectTypeID: objectType.ID, Name: field})
			}
		}
	}
	return missing
}
