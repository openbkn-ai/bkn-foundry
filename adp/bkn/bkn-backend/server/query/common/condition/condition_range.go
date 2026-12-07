// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package condition

import (
	"context"
	"fmt"

	dtype "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/data_type"
)

type RangeCond struct {
	mCfg             *CondCfg
	mValue           []any
	mFilterFieldName string
}

func NewRangeCond(ctx context.Context, cfg *CondCfg, fieldsMap map[string]*DataProperty) (Condition, error) {

	val, ok := cfg.Value.([]any)
	if !ok {
		return nil, fmt.Errorf("condition [range] right value should be an array of length 2")
	}

	if len(val) != 2 {
		return nil, fmt.Errorf("condition [range] right value should be an array of length 2")
	}

	if !IsSameType(val) {
		return nil, fmt.Errorf("condition [range] right value should be of the same type")
	}

	return &RangeCond{
		mCfg:             cfg,
		mValue:           val,
		mFilterFieldName: getFilterFieldName(cfg.Name, fieldsMap, false),
	}, nil
}

// range is a left-closed, right-open interval.
func (cond *RangeCond) Convert(ctx context.Context, vectorizer func(ctx context.Context, property *DataProperty, word string) ([]VectorResp, error)) (string, error) {
	gte := cond.mValue[0]
	lt := cond.mValue[1]

	if _, ok := gte.(string); ok {
		gte = fmt.Sprintf("%q", gte)
		lt = fmt.Sprintf("%q", lt)
	}

	var dslStr string
	if cond.mCfg.NameField.Type == dtype.DATATYPE_DATETIME {
		var format string
		switch gte.(type) {
		case string:
			format = "strict_date_optional_time"
		case float64:
			format = "epoch_millis"
			gte = int64(gte.(float64))
			lt = int64(lt.(float64))
		}

		dslStr = fmt.Sprintf(`
		{
			"range": {
				"%s": {
					"gte": %v,
					"lt": %v,
					"format": "%s"
				}
			}
		}`, cond.mFilterFieldName, gte, lt, format)

	} else {
		dslStr = fmt.Sprintf(`
			{
				"range": {
					"%s": {
						"gte": %v,
						"lt": %v
					}
				}
			}`, cond.mFilterFieldName, gte, lt)

	}

	return dslStr, nil
}

func (cond *RangeCond) Convert2SQL(ctx context.Context) (string, error) {
	// range represents the left-closed, right-open interval [gte, lt).
	gte := cond.mValue[0]
	lt := cond.mValue[1]

	// Handle string values; wrap them in single quotes.
	gteStr, ok := gte.(string)
	if ok {
		gteStr = Special.Replace(fmt.Sprintf("%q", gteStr))
	} else {
		gteStr = fmt.Sprintf("%v", gte)
	}

	ltStr, ok := lt.(string)
	if ok {
		ltStr = Special.Replace(fmt.Sprintf("%q", ltStr))
	} else {
		ltStr = fmt.Sprintf("%v", lt)
	}

	// Build the SQL condition: field >= lower_bound AND field < upper_bound.
	sqlStr := fmt.Sprintf("\"%s\" >= %s AND \"%s\" < %s", cond.mFilterFieldName, gteStr, cond.mFilterFieldName, ltStr)
	return sqlStr, nil
}

func rewriteRangeCond(ctx context.Context, cfg *CondCfg) (*CondCfg, error) {

	// Replace property fields in filter conditions with mapped view fields.
	if cfg.NameField.Name == "" {
		return nil, validationError(ctx, "OperatorFieldNotFound", map[string]any{"operation": "range", "field": cfg.Name})
	}
	return &CondCfg{
		Name:      cfg.NameField.MappedField.Name,
		Operation: cfg.Operation,
		ValueFrom: cfg.ValueFrom,
		Value:     cfg.Value,
	}, nil
}
