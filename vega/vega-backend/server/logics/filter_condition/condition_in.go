// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package filter_condition

import (
	"context"
	"fmt"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

type InCond struct {
	Cfg    *interfaces.FilterCondCfg
	Lfield *interfaces.Property
	Value  []any
}

func (c *InCond) GetOperation() string { return OperationIn }

func (c *InCond) SupportSubCond() bool       { return false }
func (c *InCond) NeedName() bool             { return true }
func (c *InCond) NeedValue() bool            { return true }
func (c *InCond) NeedConstValue() bool       { return true }
func (c *InCond) IsSingleValue() bool        { return false }
func (c *InCond) IsFixedLenArrayValue() bool { return false }
func (c *InCond) RequiredValueLen() int      { return -1 }

// The in condition determines whether a field is in a certain array
func (c *InCond) New(ctx context.Context, cfg *interfaces.FilterCondCfg,
	fieldsMap map[string]*interfaces.Property) (interfaces.FilterCondition, error) {

	if cfg.Field == "" {
		return nil, fmt.Errorf("condition [in] left field is empty")
	}
	field, ok := fieldsMap[cfg.Field]
	if !ok {
		return nil, fmt.Errorf("condition [in] left field '%s' not found in schema", cfg.Field)
	}

	if cfg.ValueFrom != interfaces.ValueFrom_Const {
		return nil, fmt.Errorf("condition [in] does not support value_from type '%s'", cfg.ValueFrom)
	}
	val, ok := cfg.Value.([]any)
	if !ok {
		return nil, fmt.Errorf("condition [in] right value should be an array")
	}
	if len(val) == 0 {
		return nil, fmt.Errorf("condition [in] right value should be an array of length >= 1")
	}

	return &InCond{
		Cfg:    cfg,
		Lfield: field,
		Value:  val,
	}, nil
}

// EqualIfSingleton 返回单值 IN 的等值条件副本，供支持等价转换的执行路径使用。
func (c *InCond) EqualIfSingleton() *EqualCond {
	if c.Cfg == nil {
		return nil
	}
	operation, value := OptimizeSingleValueIn(c.GetOperation(), c.Cfg.ValueFrom, c.Value)
	if operation == OperationIn {
		return nil
	}

	cfg := *c.Cfg
	cfg.Operation = OperationEqual
	cfg.ValueFrom = interfaces.ValueFrom_Const
	cfg.Value = value
	return &EqualCond{Cfg: &cfg, Lfield: c.Lfield, Value: value}
}
