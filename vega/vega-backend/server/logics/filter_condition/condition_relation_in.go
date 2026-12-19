// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package filter_condition

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/openbkn-ai/bkn-foundry/comm-go/relationfilter"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

const OperationRelationIn = relationfilter.Operation

// RelationResources supplies only resources whose query grants and catalog have
// been checked by the resource data service for this execution.
type relationResourcesKey struct{}
type relationResources struct {
	target string
	byID   map[string]*interfaces.Resource
}

func WithRelationResources(ctx context.Context, target string, resources map[string]*interfaces.Resource) context.Context {
	return context.WithValue(ctx, relationResourcesKey{}, relationResources{target: target, byID: resources})
}

func ParseRelationFilter(value any) (interfaces.RelationFilter, error) {
	var scope interfaces.RelationFilter
	raw, err := json.Marshal(value)
	if err != nil {
		return scope, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&scope); err != nil {
		return scope, err
	}
	return relationfilter.Normalize(scope)
}

type RelationInCond struct {
	Field *interfaces.Property
	Query *sb.SelectBuilder
}

func (*RelationInCond) GetOperation() string       { return OperationRelationIn }
func (*RelationInCond) SupportSubCond() bool       { return false }
func (*RelationInCond) NeedName() bool             { return true }
func (*RelationInCond) NeedValue() bool            { return true }
func (*RelationInCond) NeedConstValue() bool       { return true }
func (*RelationInCond) IsSingleValue() bool        { return true }
func (*RelationInCond) IsFixedLenArrayValue() bool { return false }
func (*RelationInCond) RequiredValueLen() int      { return -1 }

func (*RelationInCond) New(ctx context.Context, cfg *interfaces.FilterCondCfg, fields map[string]*interfaces.Property) (interfaces.FilterCondition, error) {
	if cfg.ValueFrom != interfaces.ValueFrom_Const {
		return nil, errors.New("relation membership requires constant value_from")
	}
	scope, err := ParseRelationFilter(cfg.Value)
	if err != nil {
		return nil, err
	}
	resolved, ok := ctx.Value(relationResourcesKey{}).(relationResources)
	if !ok || scope.TargetResourceID != resolved.target {
		return nil, errors.New("relation membership resources have not been authorized")
	}
	target := fields[cfg.Field]
	if target == nil || !target.EffectiveFilterable() {
		return nil, errors.New("invalid relation membership target field")
	}
	query := sb.Select()
	var previous *sb.Column
	kind := scope.InputType
	for index, stage := range scope.Stages {
		resource := resolved.byID[stage.ResourceID]
		if resource == nil || resource.SourceIdentifier == "" {
			return nil, errors.New("relation membership source unavailable")
		}
		filter, output := relationField(resource, stage.FilterField), relationField(resource, stage.OutputField)
		if filter == nil || output == nil || filter.Type != kind {
			return nil, errors.New("invalid relation membership field type")
		}
		alias := fmt.Sprintf("permission_stage_%d", index)
		table := &sb.Table{ResourceID: resource.ID, SourceIdentifier: resource.SourceIdentifier, Alias: alias}
		column := &sb.Column{Qualifier: alias, Name: sourceName(filter)}
		if index == 0 {
			values := make([]sb.SqlNode, 0, len(scope.Values))
			for _, raw := range scope.Values {
				var value any = raw
				if kind == interfaces.DataType_Integer {
					number, err := strconv.ParseInt(raw, 10, 64)
					if err != nil {
						return nil, err
					}
					value = number
				}
				values = append(values, &sb.Param{Value: value})
			}
			query.From(table).Where(&sb.In{Expr: column, Values: values})
		} else {
			query.Join(table, &sb.Eq{Left: previous, Right: column})
		}
		previous = &sb.Column{Qualifier: alias, Name: sourceName(output)}
		kind = output.Type
	}
	if target.Type != kind {
		return nil, errors.New("relation membership target and result have different types")
	}
	query.Columns(previous)
	return &RelationInCond{Field: target, Query: query}, nil
}

func relationField(resource *interfaces.Resource, name string) *interfaces.Property {
	for _, field := range resource.SchemaDefinition {
		if field.Name == name && field.EffectiveFilterable() &&
			(field.Type == interfaces.DataType_String || field.Type == interfaces.DataType_Integer) {
			return field
		}
	}
	return nil
}

func sourceName(field *interfaces.Property) string {
	if field.OriginalName != "" {
		return field.OriginalName
	}
	return field.Name
}

// SQL builds a positive semijoin. SQL IN retains each target row once, including
// when the relationship query produces duplicate keys.
func (c *RelationInCond) SQL() (sb.SqlNode, error) {
	if c.Field == nil || c.Query == nil {
		return nil, errors.New("unresolved relation membership")
	}
	return &sb.In{Expr: &sb.Column{Name: sourceName(c.Field)}, Values: []sb.SqlNode{c.Query}}, nil
}
