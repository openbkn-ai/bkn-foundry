// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package condition

import (
	"reflect"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/maskrule"
)

// Field scope.
const (
	CUSTOM uint8 = iota
	ALL
)

const (
	DESENSITIZE_FIELD_SUFFIX = "_desensitize"

	AllField = "*"

	MetaField_ID = "__id"

	OS_MetaField_ID = "_id"

	ValueFrom_Const = "const"
	ValueFrom_Field = "field"
	ValueFrom_User  = "user"

	KNN_LIMIT_KEY_DEFAULT   = "k"
	KNN_LIMIT_VALUE_DEFAULT = 100
)

const (
	OperationAnd = "and"
	OperationOr  = "or"

	OperationEq          = "=="
	OperationNotEq       = "!="
	OperationGt          = ">"
	OperationGte         = ">="
	OperationLt          = "<"
	OperationLte         = "<="
	OperationIn          = "in"
	OperationNotIn       = "not_in"
	OperationLike        = "like"
	OperationNotLike     = "not_like"
	OperationContain     = "contain"
	OperationNotContain  = "not_contain"
	OperationRange       = "range"
	OperationOutRange    = "out_range"
	OperationExist       = "exist"
	OperationNotExist    = "not_exist"
	OperationEmpty       = "empty"
	OperationNotEmpty    = "not_empty"
	OperationRegex       = "regex"
	OperationMatch       = "match"
	OperationMatchPhrase = "match_phrase"
	OperationMultiMatch  = "multi_match"
	OperationKNN         = "knn"
	OperationKNNVector   = "knn_vector"
	OperationPrefix      = "prefix"
	OperationNotPrefix   = "not_prefix"
	OperationNull        = "null"
	OperationNotNull     = "not_null"
	OperationTrue        = "true"
	OperationFalse       = "false"
	OperationBefore      = "before"
	OperationCurrent     = "current"
	OperationBetween     = "between"
)

var (
	OperationMap = map[string]struct{}{
		"=":                  {}, // Accept = as the equality operator for filter compatibility.
		OperationAnd:         {},
		OperationOr:          {},
		OperationEq:          {},
		OperationNotEq:       {},
		OperationGt:          {},
		OperationGte:         {},
		OperationLt:          {},
		OperationLte:         {},
		OperationIn:          {},
		OperationNotIn:       {},
		OperationLike:        {},
		OperationNotLike:     {},
		OperationContain:     {},
		OperationNotContain:  {},
		OperationRange:       {},
		OperationOutRange:    {},
		OperationExist:       {},
		OperationNotExist:    {},
		OperationEmpty:       {},
		OperationNotEmpty:    {},
		OperationRegex:       {},
		OperationMatch:       {},
		OperationMatchPhrase: {},
		OperationPrefix:      {},
		OperationNotPrefix:   {},
		OperationNull:        {},
		OperationNotNull:     {},
		OperationTrue:        {},
		OperationFalse:       {},
		OperationBefore:      {},
		OperationCurrent:     {},
		OperationBetween:     {},
		OperationKNN:         {},
		OperationMultiMatch:  {},
	}

	NotRequiredValueOperationMap = map[string]struct{}{
		OperationExist:    {},
		OperationNotExist: {},
		OperationEmpty:    {},
		OperationNotEmpty: {},
		OperationNull:     {},
		OperationNotNull:  {},
		OperationTrue:     {},
		OperationFalse:    {},
	}

	// match_type
	MatchTypeMap = map[string]bool{
		"best_fields":   true, // Use the score of the best-matching field.
		"most_fields":   true, // Combine scores from multiple fields.
		"cross_fields":  true, // Treat multiple fields as one combined field.
		"phrase":        true, // Require query terms in the exact same order.
		"phrase_prefix": true, // Match terms in order and prefix-match the final term.
		"bool_prefix":   true, // Boolean prefix matching without requiring adjacent ordered terms.
	}
)

type VectorResp struct {
	Object string    `json:"object"`
	Vector []float32 `json:"embedding"`
	Index  int       `json:"index"`
}

type Filter struct {
	Name      string `json:"name"`
	Operation string `json:"operation"`
	Value     any    `json:"value"`
}

type CondCfg struct {
	ObjectTypeID string     `json:"object_type_id,omitempty" mapstructure:"object_type_id"` // Identifies the action type for an action condition.
	Name         string     `json:"field,omitempty" mapstructure:"field"`
	Operation    string     `json:"operation,omitempty" mapstructure:"operation"`
	SubConds     []*CondCfg `json:"sub_conditions,omitempty" mapstructure:"sub_conditions"`
	ValueFrom    string     `json:"value_from,omitempty" mapstructure:"value_from"`
	Value        any        `json:"value,omitzero" mapstructure:"value"`

	RemainCfg map[string]any `json:"-" mapstructure:",remain"`

	NameField *DataProperty `json:"-" mapstructure:"-"`
}

// indexOnlyOperations are the full-text and vector operations: only the local index can
// evaluate them, so a query using one cannot read the data sources directly.
var indexOnlyOperations = map[string]struct{}{
	OperationMatch:       {},
	OperationMatchPhrase: {},
	OperationMultiMatch:  {},
	OperationKNN:         {},
	OperationKNNVector:   {},
}

// NeedsLocalIndex reports whether the condition, or any condition nested in it, uses an
// operation only the local index can evaluate. A nil condition needs no index.
func (c *CondCfg) NeedsLocalIndex() bool {
	if c == nil {
		return false
	}
	if _, ok := indexOnlyOperations[c.Operation]; ok {
		return true
	}
	for _, sub := range c.SubConds {
		if sub.NeedsLocalIndex() {
			return true
		}
	}
	return false
}

// MarshalJSON customizes JSON serialization by flattening RemainCfg into the top level.
func (c *CondCfg) MarshalJSON() ([]byte, error) {
	// Create a temporary struct to serialize standard fields.
	type Alias CondCfg
	aux := &struct {
		*Alias
	}{
		Alias: (*Alias)(c),
	}

	// Serialize standard fields first.
	data, err := jsoncodec.Marshal(aux)
	if err != nil {
		return nil, err
	}

	// Parse into a standard map.
	var result map[string]any
	if err := jsoncodec.Unmarshal(data, &result); err != nil {
		return nil, err
	}

	// Flatten RemainCfg into the top level.
	if c.RemainCfg != nil {
		for k, v := range c.RemainCfg {
			// Avoid overwriting existing fields.
			if _, exists := result[k]; !exists {
				result[k] = v
			}
		}
	}

	// Remove nil values.
	for k, v := range result {
		if v == nil {
			delete(result, k)
		}
	}
	return jsoncodec.Marshal(result)
}

type DataProperty struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Type        string `json:"type"`
	Comment     string `json:"comment"`

	MappedField Field          `json:"mapped_field"`
	MaskRule    *maskrule.Rule `json:"mask_rule,omitempty" mapstructure:"mask_rule,omitempty"`
	// Required says every instance has a value (SPECIFICATION.md §6.8).
	Required bool `json:"required,omitempty" mapstructure:"required,omitempty"`

	ConditionOperations []string `json:"condition_operations,omitempty"` // Operations supported by a string field.
}

type Field struct {
	Name        string `json:"name"` // Technical name.
	Type        string `json:"type"`
	DisplayName string `json:"display_name"` // Display name.
}

// type ViewField struct {
// 	Name         string `json:"name"`
// 	Type         string `json:"type"`
// 	Comment      string `json:"comment"`
// 	DisplayName  string `json:"display_name"`
// 	OriginalName string `json:"original_name"`

// 	Path []string `json:"-"`
// }

// func (field *ViewField) InitFieldPath() {
// 	if len(field.Path) == 0 {
// 		field.Path = strings.Split(field.Name, ".")
// 	}
// }

func IsSlice(i any) bool {
	kind := reflect.ValueOf(i).Kind()
	return kind == reflect.Slice || kind == reflect.Array
}

func IsSameType(arr []any) bool {
	if len(arr) == 0 {
		return true
	}

	firstType := reflect.TypeOf(arr[0])
	for _, v := range arr {
		if reflect.TypeOf(v) != firstType {
			return false
		}
	}

	return true
}
