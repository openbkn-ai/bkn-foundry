// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"encoding/json"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

// SearchSchemaReq search_schema standard request
type SearchSchemaReq struct {
	XAccountID   string `json:"-" header:"x-account-id"`
	XAccountType string `json:"-" header:"x-account-type"`
	XKnID        string `header:"x-kn-id"`

	Query        string             `json:"query" validate:"required"`
	KnID         string             `json:"kn_id,omitempty"`
	SearchScope  *SearchSchemaScope `json:"search_scope,omitempty"`
	MaxConcepts  *int               `json:"max_concepts,omitempty" default:"10"`
	SchemaBrief  *bool              `json:"schema_brief,omitempty" default:"false"`
	EnableRerank *bool              `json:"enable_rerank,omitempty" default:"true"`
	// RerankModel overrides the relation fine-ranking small model for this request.
	// Ops/power-user escape hatch: empty means "use whatever the model factory has
	// marked as the default reranker" (#842). Not surfaced in the MCP tool schema —
	// agents should not pick reranker model names.
	RerankModel *string `json:"rerank_model,omitempty"`
	// IncludeColumns, when true, adds each data property's physical column name
	// (mapped_field) to the response.
	// Off by default to keep the response compact.
	IncludeColumns *bool `json:"include_columns,omitempty" default:"false"`
	// IndexOpsOnly keeps only index-derived operators in response condition_operations. It is set by the MCP layer,
	// Not entering the request contract: the comparison operator can be deduced according to the attribute type, and issuing it one by one is pure noise to the Agent; while REST.
	// The caller (and consumers like Studio who are directly connected to BKN) still get the full amount.
	IndexOpsOnly bool `json:"-"`
	// EnumQuery looks up the enum items of the returned properties by display name or code, for an
	// enum search_schema does not expand: one over the expansion limit, or any enum in brief mode.
	EnumQuery *string `json:"enum_query,omitempty"`
	// FieldScope decides how much of a wide object type's data properties the response carries:
	// FieldScopeAll every one, FieldScopeRelevant only those the query is about in full, with the
	// rest by name. Empty means all on REST; the MCP layer defaults it to relevant.
	FieldScope string `json:"field_scope,omitempty"`
}

const (
	FieldScopeAll      = "all"
	FieldScopeRelevant = "relevant"
)

// SearchSchemaScope search_schema scope controls
type SearchSchemaScope struct {
	ConceptGroups        []string `json:"concept_groups,omitempty"`
	IncludeObjectTypes   *bool    `json:"include_object_types,omitempty" default:"true"`
	IncludeRelationTypes *bool    `json:"include_relation_types,omitempty" default:"true"`
	// ExtraFlags are the other include_* switches the request carried, by
	// name. The core reads none of them; the concept kinds an extension
	// registers claim theirs (see extension/conceptkind).
	ExtraFlags map[string]bool `json:"-"`
}

// UnmarshalJSON reads the core's switches and keeps every other boolean
// include_* switch for the extension's concept kinds.
func (s *SearchSchemaScope) UnmarshalJSON(data []byte) error {
	type plain SearchSchemaScope
	if err := jsoncodec.Unmarshal(data, (*plain)(s)); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := jsoncodec.Unmarshal(data, &raw); err != nil {
		return nil
	}
	s.ExtraFlags = nil
	for name, value := range raw {
		if !strings.HasPrefix(name, "include_") || name == "include_object_types" || name == "include_relation_types" {
			continue
		}
		var flag bool
		if err := jsoncodec.Unmarshal(value, &flag); err != nil {
			continue
		}
		if s.ExtraFlags == nil {
			s.ExtraFlags = map[string]bool{}
		}
		s.ExtraFlags[name] = flag
	}
	return nil
}

// SearchSchemaResp search_schema standard response
type SearchSchemaResp struct {
	ObjectTypes   []any `json:"object_types"`
	RelationTypes []any `json:"relation_types"`
	// Message is what retrieval says about this result: object_types ids that
	// matched nothing, or object types returned without properties because
	// their schema could not be read in time. Omitted when there is nothing to say.
	Message string `json:"message,omitempty"`
	// Extra holds the concept lists an extension contributes, written after the
	// fields above under their own keys. Empty without an extension.
	Extra ExtraConcepts `json:"-"`
}
