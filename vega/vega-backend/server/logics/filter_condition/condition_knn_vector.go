// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package filter_condition

import (
	"context"
	"fmt"
	"reflect"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

type KnnVectorCond struct {
	Cfg             *interfaces.FilterCondCfg
	FilterFieldName string
	SubConds        []interfaces.FilterCondition
}

func (c *KnnVectorCond) GetOperation() string { return OperationKnnVector }

func (c *KnnVectorCond) SupportSubCond() bool       { return true }
func (c *KnnVectorCond) NeedName() bool             { return true }
func (c *KnnVectorCond) NeedValue() bool            { return true }
func (c *KnnVectorCond) NeedConstValue() bool       { return true }
func (c *KnnVectorCond) IsSingleValue() bool        { return false }
func (c *KnnVectorCond) IsFixedLenArrayValue() bool { return false }
func (c *KnnVectorCond) RequiredValueLen() int      { return -1 }

// The knn_vector condition determines whether a field matches a certain vector
func (c *KnnVectorCond) New(ctx context.Context, cfg *interfaces.FilterCondCfg,
	fieldsMap map[string]*interfaces.Property) (interfaces.FilterCondition, error) {

	if cfg.Field == "" {
		return nil, fmt.Errorf("condition [knn_vector] left field is empty")
	}
	_, ok := fieldsMap[cfg.Field]
	if !ok {
		return nil, fmt.Errorf("condition [knn_vector] left field '%s' not found", cfg.Field)
	}
	field := FilterFieldForOperation(cfg.Field, OperationKnnVector, fieldsMap)
	if field.Type != interfaces.DataType_Vector {
		return nil, fmt.Errorf("condition [knn_vector] left field '%s' type must be vector", cfg.Field)
	}
	if cfg.ValueFrom != interfaces.ValueFrom_Const {
		return nil, fmt.Errorf("condition [knn_vector] does not support value_from type '%s'", cfg.ValueFrom)
	}

	if err := ValidateKnnValue(field, cfg.Value); err != nil {
		return nil, err
	}

	subConds := []interfaces.FilterCondition{}
	for _, subCond := range cfg.SubConds {
		cond, err := NewFilterCondition(ctx, subCond, fieldsMap)
		if err != nil {
			return nil, err
		}

		if cond != nil {
			subConds = append(subConds, cond)
		}
	}

	return &KnnVectorCond{
		Cfg:             cfg,
		FilterFieldName: field.Name,
		SubConds:        subConds,
	}, nil
}

// ValidateKnnValue 校验查询文本或非空有限数值向量；向量长度按可用的索引维度元数据检查。
func ValidateKnnValue(field *interfaces.Property, value any) error {
	if _, text := value.(string); text {
		return nil
	}
	vector := reflect.ValueOf(value)
	if !vector.IsValid() || vector.Kind() != reflect.Slice || vector.Len() == 0 || vector.Type().Elem().Kind() == reflect.Uint8 {
		return interfaces.NewConditionBuildError("condition [knn_vector] value must be query text or a non-empty numeric vector")
	}
	for i := 0; i < vector.Len(); i++ {
		if _, numeric := common.NumberAsFloat64(vector.Index(i).Interface()); !numeric {
			return interfaces.NewConditionBuildError("condition [knn_vector] vector element at index %d must be a finite number", i)
		}
	}
	if field == nil {
		return nil
	}
	actual := vector.Len()
	if expected, known := common.NumberAsInt64(field.Attributes["dimension"]); known && expected > 0 {
		if int64(actual) != expected {
			return interfaces.NewConditionBuildError("condition [knn_vector] field '%s': query vector has dimension %d; index requires dimension %d", field.Name, actual, expected)
		}
		if field.Type == interfaces.DataType_Vector && field.OriginalType == "knn_vector" {
			// 源端维度已知时，历史 Feature 中的维度副本不再参与判断。
			return nil
		}
	}
	for _, feature := range field.Features {
		if feature.FeatureType != interfaces.PropertyFeatureType_Vector {
			continue
		}
		expected, known := common.NumberAsInt64(feature.Config["dimension"])
		if known && expected > 0 && int64(actual) != expected {
			return interfaces.NewConditionBuildError("condition [knn_vector] field '%s': query vector has dimension %d; index requires dimension %d", field.Name, actual, expected)
		}
	}
	return nil
}
