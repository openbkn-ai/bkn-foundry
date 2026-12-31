// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package permissionmatrix exposes configuration counts only. It never
// recomputes effective row predicates or field visibility in Core.
package permissionmatrix

import (
	"context"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/datapolicy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/permdata"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/rowfilter"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"sync"
)

type Request struct {
	SubjectType    string
	SubjectID      string
	RoleIDs        []string
	ObjectTypeRefs []string
	IncludeDetails bool
}

// AutomaticGrant describes configuration only. Row predicates are never evaluated here.
type AutomaticGrant struct {
	SubjectType        string            `json:"subject_type"`
	SubjectID          string            `json:"subject_id"`
	IncludeDescendants bool              `json:"include_descendants,omitempty"`
	BaseOperations     []string          `json:"base_operations,omitempty"`
	BaseEffect         string            `json:"base_effect,omitempty"`
	RowScope           string            `json:"row_scope,omitempty"`
	HasRows            bool              `json:"has_rows"`
	AllData            bool              `json:"all_data,omitempty"`
	FieldCount         int               `json:"field_count"`
	MaskedCount        int               `json:"masked_count"`
	HiddenCount        int               `json:"hidden_count"`
	Groups             [][]Condition     `json:"groups,omitempty"`
	Columns            map[string]string `json:"columns,omitempty"`
}
type Condition struct {
	Scope        string                   `json:"scope"`
	Property     string                   `json:"property"`
	Identity     string                   `json:"identity"`
	SystemKey    string                   `json:"system_key,omitempty"`
	RelationPath *datapolicy.RelationPath `json:"relation_path,omitempty"`
}
type Summary struct {
	Automatic *[]AutomaticGrant `json:"automatic,omitempty"`

	RowPolicies   int `json:"row_policies"`
	RowConditions int `json:"row_conditions"`
	FieldRules    int `json:"field_rules"`
	MaskedRules   int `json:"masked_rules"`
	HiddenRules   int `json:"hidden_rules"`
}
type Provider interface {
	Summarize(context.Context, Request) (map[string]Summary, error)
}

var mu sync.RWMutex
var provider Provider

func Register(value Provider) {
	entitlement.MustBeAssembling("permissionmatrix")
	mu.Lock()
	defer mu.Unlock()
	if value == nil || provider != nil {
		panic("permissionmatrix: invalid provider registration")
	}
	provider = value
}
func Available() bool {
	mu.RLock()
	defer mu.RUnlock()
	return provider != nil && permdata.Available() && rowfilter.Available()
}
func Summarize(ctx context.Context, request Request) (map[string]Summary, error) {
	if !Available() {
		return nil, nil
	}
	mu.RLock()
	current := provider
	mu.RUnlock()
	return current.Summarize(ctx, request)
}
