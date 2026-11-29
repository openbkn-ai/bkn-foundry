// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

// CypherQueryRequest is the body of bkn-backend's internal Cypher query.
type CypherQueryRequest struct {
	Query      string         `json:"query"`
	Parameters map[string]any `json:"parameters"`
}

// CypherColumn is one result column of a Cypher query.
type CypherColumn struct {
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
}

// CypherValueType says what a column holds when the query returns graph values.
type CypherValueType struct {
	Kind         string `json:"kind"`
	ObjectTypeID string `json:"object_type_id,omitempty"`
}

// CypherPermissionImpact names an object type whose access rules narrowed a query.
type CypherPermissionImpact struct {
	ObjectTypeID     string `json:"object_type_id"`
	RowFilterApplied bool   `json:"row_filter_applied,omitzero"`
}

// CypherQueryResult is the answer of bkn-backend's internal Cypher query. Numbers stay
// json.Number, so a 19-digit key is not rounded.
type CypherQueryResult struct {
	Columns           []CypherColumn              `json:"columns"`
	Entries           []map[string]any            `json:"entries"`
	ValueTypes        map[string]*CypherValueType `json:"value_types,omitempty"`
	PermissionImpacts []CypherPermissionImpact    `json:"permission_impacts,omitempty"`
	Limited           bool                        `json:"limited,omitzero"`
}
