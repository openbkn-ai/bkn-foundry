// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package opensearch

import (
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
)

// 日期查询显式指定纳秒格式，与源字段 mapping 的 format 解耦。
const (
	indexDateQueryFormat         = index.DateNanosFormat
	maxIndexTemporalRangeClauses = 1024
	maxIndexTimeTerms            = 65536
)

// ConvertFilterCondition converts a FilterCondition to OpenSearch DSL using the source mapping for native alias keyword limits.
func (c *OpenSearchConnector) ConvertFilterCondition(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (map[string]any, error) {
	mapping := maps.Clone(fields)
	addIndexSubFields(mapping)
	return c.convertFilterCondition(condition, schemaDefinition, mapping)
}

func (c *OpenSearchConnector) convertFilterCondition(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (map[string]any, error) {
	var query map[string]any
	var err error
	switch condition.GetOperation() {
	case filter_condition.OperationAnd:
		query, err = c.convertFilterConditionAnd(condition, schemaDefinition, fields)
	case filter_condition.OperationOr:
		query, err = c.convertFilterConditionOr(condition, schemaDefinition, fields)
	default:
		query, err = c.convertFilterConditionWithOperator(condition, schemaDefinition, fields)
	}
	if err != nil {
		return nil, err
	}
	if countIndexRangeClauses(query) > 0 && countIndexQueryClauses(query) > maxIndexTemporalRangeClauses {
		return nil, interfaces.NewConditionBuildError("OpenSearch range filters require at most %d query clauses", maxIndexTemporalRangeClauses)
	}
	return query, nil
}

func (c *OpenSearchConnector) convertFilterConditionAnd(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (map[string]any, error) {

	condAnd, ok := condition.(*filter_condition.AndCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.AndCond")
	}

	must := make([]map[string]any, 0, len(condAnd.SubConds))
	for _, subCond := range condAnd.SubConds {
		convertedCond, err := c.convertFilterCondition(subCond, schemaDefinition, fields)
		if err != nil {
			return nil, err
		}
		must = append(must, convertedCond)
	}

	return map[string]any{
		"bool": map[string]any{
			"must": must,
		},
	}, nil
}

func (c *OpenSearchConnector) convertFilterConditionOr(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (map[string]any, error) {

	condOr, ok := condition.(*filter_condition.OrCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.OrCond")
	}

	should := make([]map[string]any, 0, len(condOr.SubConds))
	for _, subCond := range condOr.SubConds {
		convertedCond, err := c.convertFilterCondition(subCond, schemaDefinition, fields)
		if err != nil {
			return nil, err
		}
		should = append(should, convertedCond)
	}

	return map[string]any{
		"bool": map[string]any{
			"should":               should,
			"minimum_should_match": 1,
		},
	}, nil
}

func (c *OpenSearchConnector) convertFilterConditionWithOperator(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (map[string]any, error) {

	switch condition.GetOperation() {
	case filter_condition.OperationEqual, filter_condition.OperationEqual2:
		return c.convertFilterConditionEqual(condition, schemaDefinition, fields)
	case filter_condition.OperationNotEqual, filter_condition.OperationNotEqual2:
		return c.convertFilterConditionNotEqual(condition, schemaDefinition, fields)
	case filter_condition.OperationGt, filter_condition.OperationGt2:
		return c.convertFilterConditionGt(condition)
	case filter_condition.OperationGte, filter_condition.OperationGte2:
		return c.convertFilterConditionGte(condition)
	case filter_condition.OperationLt, filter_condition.OperationLt2:
		return c.convertFilterConditionLt(condition)
	case filter_condition.OperationLte, filter_condition.OperationLte2:
		return c.convertFilterConditionLte(condition)
	case filter_condition.OperationIn:
		return c.convertFilterConditionIn(condition, schemaDefinition, fields)
	case filter_condition.OperationNotIn:
		return c.convertFilterConditionNotIn(condition, schemaDefinition, fields)
	case filter_condition.OperationLike:
		return c.convertFilterConditionLike(condition, schemaDefinition)
	case filter_condition.OperationNotLike:
		return c.convertFilterConditionNotLike(condition, schemaDefinition)
	case filter_condition.OperationContain:
		return c.convertFilterConditionContain(condition, schemaDefinition, fields)
	case filter_condition.OperationNotContain:
		return c.convertFilterConditionNotContain(condition, schemaDefinition, fields)
	case filter_condition.OperationRange:
		return c.convertFilterConditionRange(condition)
	case filter_condition.OperationOutRange:
		return c.convertFilterConditionOutRange(condition)
	case filter_condition.OperationNull:
		return c.convertFilterConditionNull(condition)
	case filter_condition.OperationNotNull:
		return c.convertFilterConditionNotNull(condition)
	case filter_condition.OperationEmpty:
		return c.convertFilterConditionEmpty(condition)
	case filter_condition.OperationNotEmpty:
		return c.convertFilterConditionNotEmpty(condition)
	case filter_condition.OperationPrefix:
		return c.convertFilterConditionPrefix(condition, schemaDefinition)
	case filter_condition.OperationNotPrefix:
		return c.convertFilterConditionNotPrefix(condition, schemaDefinition)
	case filter_condition.OperationBetween:
		return c.convertFilterConditionBetween(condition)
	case filter_condition.OperationExist:
		return c.convertFilterConditionExist(condition)
	case filter_condition.OperationNotExist:
		return c.convertFilterConditionNotExist(condition)
	case filter_condition.OperationRegex:
		return c.convertFilterConditionRegex(condition, schemaDefinition)
	case filter_condition.OperationMatch:
		return c.convertFilterConditionMatch(condition)
	case filter_condition.OperationMatchPhrase:
		return c.convertFilterConditionMatchPhrase(condition)
	case filter_condition.OperationTrue:
		return c.convertFilterConditionTrue(condition)
	case filter_condition.OperationFalse:
		return c.convertFilterConditionFalse(condition)
	case filter_condition.OperationBefore:
		return c.convertFilterConditionBefore(condition, schemaDefinition)
	case filter_condition.OperationCurrent:
		return c.convertFilterConditionCurrent(condition)
	case filter_condition.OperationMultiMatch:
		return c.convertFilterConditionMultiMatch(condition)
	case filter_condition.OperationKnnVector:
		return c.convertFilterConditionKnnVector(condition, schemaDefinition, fields)
	default:
		return nil, interfaces.NewUnsupportedOperationError(condition.GetOperation(), fmt.Errorf("the opensearch query channel does not support this operation"))
	}
}

// fulltextFieldName returns the physical field name used by match/match_phrase/multi_match.
// A string field uses its configured full-text multi-field, falling back to the default name.
// A text field is already a full-text field and therefore uses its main physical name.
func fulltextFieldName(prop *interfaces.Property) string {
	if prop == nil {
		return ""
	}
	fieldName := prop.OriginalName
	if prop.Type == interfaces.DataType_String {
		for _, f := range prop.Features {
			if f.FeatureType == interfaces.PropertyFeatureType_Fulltext {
				return featurePhysicalFieldName(fieldName, f.FeatureName, interfaces.LocalIndexFulltextSubfieldName)
			}
		}
	}
	return fieldName
}

func featurePhysicalFieldName(fieldName string, configuredName string, defaultName string) string {
	featureName := strings.TrimSpace(configuredName)
	if featureName == "" {
		featureName = defaultName
	}
	if strings.HasPrefix(featureName, fieldName+".") {
		return featureName
	}
	return fieldName + "." + featureName
}

// convertFilterConditionMultiMatch converts a MultiMatchCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionMultiMatch(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.MultiMatchCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.MultiMatchCond")
	}

	value := cond.Cfg.Value
	if len(cond.Fields) == 0 {
		return nil, interfaces.NewConditionBuildError("condition [multi_match] requires at least one bound field")
	}
	fields := make([]string, 0, len(cond.Fields))
	for _, field := range cond.Fields {
		name := fulltextFieldName(field)
		// 字段已经绑定，不能再被 OpenSearch 当成通配或权重表达式解析；反斜杠不能转义这些语法。
		if name == "" || strings.ContainsAny(name, "*^") {
			return nil, interfaces.NewConditionBuildError("condition [multi_match] field %q cannot be queried as a literal field name", name)
		}
		fields = append(fields, name)
	}

	multiMatchQuery := map[string]any{
		"query":  value,
		"fields": fields,
	}

	if cond.MatchType != "" {
		multiMatchQuery["type"] = cond.MatchType
	}

	return map[string]any{
		"multi_match": multiMatchQuery,
	}, nil
}

func (c *OpenSearchConnector) convertFilterConditionEqual(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.EqualCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.EqualCond")
	}

	originalName := cond.Lfield.OriginalName
	exactField, err := c.exactMatchName(originalName, schemaDefinition)
	if err != nil {
		return nil, err
	}
	switch cond.Cfg.ValueFrom {
	case interfaces.ValueFrom_Const:
		if err := validateKeywordValues(originalName, exactField, cond.Cfg.Field, cond.Value, schemaDefinition, fields); err != nil {
			return nil, err
		}
		return indexEqualityQuery(exactField, cond.Lfield, cond.Value)
	case interfaces.ValueFrom_Field:
		rightOriginalName := cond.Rfield.OriginalName
		rightExactField, err := c.exactMatchName(rightOriginalName, schemaDefinition)
		if err != nil {
			return nil, err
		}
		return fieldComparisonScript(exactField, "==", rightExactField, cond.Lfield.Type, cond.Rfield.Type)
	default:
		return nil, interfaces.NewConditionBuildError("value_from %s is not supported", cond.Cfg.ValueFrom)
	}
}

func (c *OpenSearchConnector) convertFilterConditionNotEqual(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.NotEqualCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotEqualCond")
	}

	originalName := cond.Lfield.OriginalName
	exactField, err := c.exactMatchName(originalName, schemaDefinition)
	if err != nil {
		return nil, err
	}
	switch cond.Cfg.ValueFrom {
	case interfaces.ValueFrom_Const:
		if err := validateKeywordValues(originalName, exactField, cond.Cfg.Field, cond.Value, schemaDefinition, fields); err != nil {
			return nil, err
		}
		query, err := indexEqualityQuery(exactField, cond.Lfield, cond.Value)
		if err != nil {
			return nil, err
		}
		// 仅比较有精确索引值的记录；NULL、缺失及超过 keyword ignore_above 的值不参与比较。
		return map[string]any{
			"bool": map[string]any{
				"filter": map[string]any{
					"exists": map[string]any{
						"field": exactField,
					},
				},
				"must_not": query,
			},
		}, nil
	case interfaces.ValueFrom_Field:
		rightOriginalName := cond.Rfield.OriginalName
		rightExactField, err := c.exactMatchName(rightOriginalName, schemaDefinition)
		if err != nil {
			return nil, err
		}
		return fieldComparisonScript(exactField, "!=", rightExactField, cond.Lfield.Type, cond.Rfield.Type)
	default:
		return nil, interfaces.NewConditionBuildError("value_from %s is not supported", cond.Cfg.ValueFrom)
	}
}

func indexEqualityQuery(field string, property *interfaces.Property, value any) (map[string]any, error) {
	if property.Type == interfaces.DataType_Time {
		query, _, err := indexTemporalSetQuery(field, property, []any{value})
		return query, err
	}
	encoded, temporal, err := indexConditionValue(property, value)
	if err != nil {
		return nil, err
	}
	if temporal {
		bounds := map[string]any{"gte": encoded, "lte": encoded, "format": indexDateQueryFormat}
		return map[string]any{"range": map[string]any{field: bounds}}, nil
	}
	return map[string]any{"term": map[string]any{field: encoded}}, nil
}

// convertFilterConditionGt converts a GtCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionGt(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.GtCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.GtCond")
	}

	switch cond.Cfg.ValueFrom {
	case interfaces.ValueFrom_Const:
		return indexTemporalRangeQuery(cond.Lfield.OriginalName, cond.Lfield, map[string]any{
			"gt": cond.Value,
		})
	case interfaces.ValueFrom_Field:
		return fieldComparisonScript(
			cond.Lfield.OriginalName, ">", cond.Rfield.OriginalName, cond.Lfield.Type, cond.Rfield.Type)
	default:
		return nil, interfaces.NewConditionBuildError("value_from %s is not supported", cond.Cfg.ValueFrom)
	}
}

// convertFilterConditionGte converts a GteCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionGte(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.GteCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.GteCond")
	}

	switch cond.Cfg.ValueFrom {
	case interfaces.ValueFrom_Const:
		return indexTemporalRangeQuery(cond.Lfield.OriginalName, cond.Lfield, map[string]any{
			"gte": cond.Value,
		})
	case interfaces.ValueFrom_Field:
		return fieldComparisonScript(
			cond.Lfield.OriginalName, ">=", cond.Rfield.OriginalName, cond.Lfield.Type, cond.Rfield.Type)
	default:
		return nil, interfaces.NewConditionBuildError("value_from %s is not supported", cond.Cfg.ValueFrom)
	}
}

// convertFilterConditionLt converts a LtCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionLt(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.LtCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.LtCond")
	}

	switch cond.Cfg.ValueFrom {
	case interfaces.ValueFrom_Const:
		return indexTemporalRangeQuery(cond.Lfield.OriginalName, cond.Lfield, map[string]any{
			"lt": cond.Value,
		})
	case interfaces.ValueFrom_Field:
		return fieldComparisonScript(
			cond.Lfield.OriginalName, "<", cond.Rfield.OriginalName, cond.Lfield.Type, cond.Rfield.Type)
	default:
		return nil, interfaces.NewConditionBuildError("value_from %s is not supported", cond.Cfg.ValueFrom)
	}
}

// convertFilterConditionLte converts a LteCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionLte(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.LteCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.LteCond")
	}

	switch cond.Cfg.ValueFrom {
	case interfaces.ValueFrom_Const:
		return indexTemporalRangeQuery(cond.Lfield.OriginalName, cond.Lfield, map[string]any{
			"lte": cond.Value,
		})
	case interfaces.ValueFrom_Field:
		return fieldComparisonScript(
			cond.Lfield.OriginalName, "<=", cond.Rfield.OriginalName, cond.Lfield.Type, cond.Rfield.Type)
	default:
		return nil, interfaces.NewConditionBuildError("value_from %s is not supported", cond.Cfg.ValueFrom)
	}
}

func fieldComparisonScript(leftField string, operator string, rightField string, leftType string, rightType string) (map[string]any, error) {
	leftDate := interfaces.DataType_HasDatePart(leftType)
	rightDate := interfaces.DataType_HasDatePart(rightType)
	if leftDate != rightDate {
		return nil, interfaces.NewConditionBuildError("cannot compare a date field with a non-date field")
	}

	// 缺失映射或空值不参与比较，与 SQL WHERE 中 NULL 比较不命中的语义一致。
	guard := "doc.containsKey(params.left) && doc.containsKey(params.right) && " +
		"doc[params.left].size() > 0 && doc[params.right].size() > 0 && "
	comparison := fmt.Sprintf("doc[params.left].value %s doc[params.right].value", operator)
	if (leftType == interfaces.DataType_UnsignedInteger || rightType == interfaces.DataType_UnsignedInteger) &&
		(leftType == interfaces.DataType_Integer || leftType == interfaces.DataType_UnsignedInteger) &&
		(rightType == interfaces.DataType_Integer || rightType == interfaces.DataType_UnsignedInteger) {
		// unsigned_long 的 doc value 是 BigInteger；通用运算符会窄化为 int/long。
		// 两侧整数均转为 BigInteger，避免高位截断，并正确比较有符号和无符号边界。
		comparison = fmt.Sprintf("new BigInteger(doc[params.left].value.toString()).compareTo(new BigInteger(doc[params.right].value.toString())) %s 0", operator)
	} else if leftDate && rightDate {
		// 日期 doc value 是 ZonedDateTime，按 Instant 比较以保留纳秒并按绝对时刻判等。
		comparison = fmt.Sprintf("doc[params.left].value.toInstant().compareTo(doc[params.right].value.toInstant()) %s 0", operator)
	}
	return map[string]any{
		"script": map[string]any{
			"script": map[string]any{
				"source": guard + comparison,
				"params": map[string]any{
					"left":  leftField,
					"right": rightField,
				},
			},
		},
	}, nil
}

func (c *OpenSearchConnector) convertFilterConditionIn(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.InCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.InCond")
	}

	originalName := cond.Lfield.OriginalName
	exactField, err := c.exactMatchName(originalName, schemaDefinition)
	if err != nil {
		return nil, err
	}
	if err := validateKeywordValues(originalName, exactField, cond.Cfg.Field, cond.Value, schemaDefinition, fields); err != nil {
		return nil, err
	}

	return indexSetQuery(exactField, cond.Lfield, cond.Value)
}

func (c *OpenSearchConnector) convertFilterConditionNotIn(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.NotInCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotInCond")
	}

	originalName := cond.Lfield.OriginalName
	exactField, err := c.exactMatchName(originalName, schemaDefinition)
	if err != nil {
		return nil, err
	}
	if err := validateKeywordValues(originalName, exactField, cond.Cfg.Field, cond.Value, schemaDefinition, fields); err != nil {
		return nil, err
	}

	query, err := indexSetQuery(exactField, cond.Lfield, cond.Value)
	if err != nil {
		return nil, err
	}

	// 与 != 一致，仅比较有精确索引值的记录，保留相同的 keyword 长度限制。
	return map[string]any{
		"bool": map[string]any{
			"filter": map[string]any{
				"exists": map[string]any{
					"field": exactField,
				},
			},
			"must_not": query,
		},
	}, nil
}

func indexSetQuery(field string, property *interfaces.Property, values []any) (map[string]any, error) {
	query, temporal, err := indexTemporalSetQuery(field, property, values)
	if err != nil || temporal {
		return query, err
	}
	encoded, _, err := indexConditionValue(property, values)
	if err != nil {
		return nil, err
	}
	return map[string]any{"terms": map[string]any{field: encoded}}, nil
}

// convertFilterConditionLike 使用完整 SQL LIKE 模式，不自动补充前后通配符。
func (c *OpenSearchConnector) convertFilterConditionLike(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property) (map[string]any, error) {
	cond, ok := condition.(*filter_condition.LikeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.LikeCond")
	}
	pattern, err := filter_condition.SQLLikeToWildcard(filter_condition.OperationLike, cond.Value)
	if err != nil {
		return nil, err
	}
	exactField, err := c.exactMatchName(cond.Lfield.OriginalName, schemaDefinition)
	if err != nil {
		return nil, err
	}
	return map[string]any{"wildcard": map[string]any{exactField: pattern}}, nil
}

// convertFilterConditionNotLike 排除 NULL/缺失的精确字段，保持 SQL NOT LIKE 的三值语义。
func (c *OpenSearchConnector) convertFilterConditionNotLike(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property) (map[string]any, error) {
	cond, ok := condition.(*filter_condition.NotLikeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotLikeCond")
	}
	pattern, err := filter_condition.SQLLikeToWildcard(filter_condition.OperationNotLike, cond.Value)
	if err != nil {
		return nil, err
	}
	exactField, err := c.exactMatchName(cond.Lfield.OriginalName, schemaDefinition)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"bool": map[string]any{
			"filter":   map[string]any{"exists": map[string]any{"field": exactField}},
			"must_not": map[string]any{"wildcard": map[string]any{exactField: pattern}},
		},
	}, nil
}

func (c *OpenSearchConnector) convertFilterConditionContain(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.ContainCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.ContainCond")
	}

	originalName := cond.Lfield.OriginalName
	exactField, err := c.exactMatchName(originalName, schemaDefinition)
	if err != nil {
		return nil, err
	}
	if err := validateKeywordValues(originalName, exactField, cond.Cfg.Field, cond.Value, schemaDefinition, fields); err != nil {
		return nil, err
	}

	// 索引集合语义保持任一精确项命中；TEXT 使用 keyword 子字段。
	values := cond.Value
	should := make([]map[string]any, len(values))
	for i, v := range values {
		should[i] = map[string]any{
			"term": map[string]any{
				exactField: v,
			},
		}
	}

	return map[string]any{
		"bool": map[string]any{
			"should":               should,
			"minimum_should_match": 1,
		},
	}, nil
}

func (c *OpenSearchConnector) convertFilterConditionNotContain(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.NotContainCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotContainCond")
	}

	originalName := cond.Lfield.OriginalName
	exactField, err := c.exactMatchName(originalName, schemaDefinition)
	if err != nil {
		return nil, err
	}
	if err := validateKeywordValues(originalName, exactField, cond.Cfg.Field, cond.Value, schemaDefinition, fields); err != nil {
		return nil, err
	}

	values := cond.Value
	mustNot := make([]map[string]any, len(values))
	for i, v := range values {
		mustNot[i] = map[string]any{
			"term": map[string]any{
				exactField: v,
			},
		}
	}

	return map[string]any{
		"bool": map[string]any{
			"filter": map[string]any{
				"exists": map[string]any{
					"field": exactField,
				},
			},
			"must_not": mustNot,
		},
	}, nil
}

// convertFilterConditionRange converts a RangeCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionRange(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.RangeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.RangeCond")
	}

	values := cond.Value
	if len(values) != 2 {
		return nil, interfaces.NewConditionBuildError("range condition requires exactly 2 values")
	}

	return indexTemporalRangeQuery(cond.Lfield.OriginalName, cond.Lfield, map[string]any{
		"gte": values[0],
		"lte": values[1],
	})
}

// convertFilterConditionOutRange converts an OutRangeCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionOutRange(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.OutRangeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.OutRangeCond")
	}

	values := cond.Value
	if len(values) != 2 {
		return nil, interfaces.NewConditionBuildError("out_range condition requires exactly 2 values")
	}
	before, err := indexTemporalRangeQuery(cond.Lfield.OriginalName, cond.Lfield, map[string]any{"lt": values[0]})
	if err != nil {
		return nil, err
	}
	after, err := indexTemporalRangeQuery(cond.Lfield.OriginalName, cond.Lfield, map[string]any{"gt": values[1]})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"bool": map[string]any{
			"should":               []map[string]any{before, after},
			"minimum_should_match": 1,
		},
	}, nil
}

// convertFilterConditionNull converts a NullCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionNull(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.NullCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NullCond")
	}

	return map[string]any{
		"bool": map[string]any{
			"must_not": map[string]any{
				"exists": map[string]any{
					"field": cond.Lfield.OriginalName,
				},
			},
		},
	}, nil
}

// convertFilterConditionMatch converts a MatchCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionMatch(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.MatchCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.MatchCond")
	}

	value := cond.Cfg.Value

	// If all fields match
	if len(cond.Fields) > 1 {
		should := make([]map[string]any, 0, len(cond.Fields))
		for _, field := range cond.Fields {
			should = append(should, map[string]any{
				"match": map[string]any{
					fulltextFieldName(field): value,
				},
			})
		}
		return map[string]any{
			"bool": map[string]any{
				"should":               should,
				"minimum_should_match": 1,
			},
		}, nil
	} else if len(cond.Fields) == 1 {
		// Single field matching
		field := cond.Fields[0]
		return map[string]any{
			"match": map[string]any{
				fulltextFieldName(field): value,
			},
		}, nil
	}

	return nil, fmt.Errorf("match condition has no fields")
}

// convertFilterConditionMatchPhrase converts a MatchPhraseCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionMatchPhrase(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.MatchPhraseCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.MatchPhraseCond")
	}

	value := cond.Cfg.Value

	// If all fields match
	if len(cond.Fields) > 1 {
		should := make([]map[string]any, 0, len(cond.Fields))
		for _, field := range cond.Fields {
			should = append(should, map[string]any{
				"match_phrase": map[string]any{
					fulltextFieldName(field): value,
				},
			})
		}
		return map[string]any{
			"bool": map[string]any{
				"should":               should,
				"minimum_should_match": 1,
			},
		}, nil
	} else if len(cond.Fields) == 1 {
		// Single field matching
		field := cond.Fields[0]
		return map[string]any{
			"match_phrase": map[string]any{
				fulltextFieldName(field): value,
			},
		}, nil
	}

	return nil, fmt.Errorf("match_phrase condition has no fields")
}

// convertFilterConditionNotNull converts a NotNullCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionNotNull(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.NotNullCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotNullCond")
	}

	return map[string]any{
		"exists": map[string]any{
			"field": cond.Lfield.OriginalName,
		},
	}, nil
}

// convertFilterConditionEmpty converts an EmptyCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionEmpty(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.EmptyCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.EmptyCond")
	}

	return map[string]any{
		"bool": map[string]any{
			"should": []map[string]any{
				{
					"term": map[string]any{
						cond.Lfield.OriginalName: "",
					},
				},
				{
					"bool": map[string]any{
						"must_not": map[string]any{
							"exists": map[string]any{
								"field": cond.Lfield.OriginalName,
							},
						},
					},
				},
			},
			"minimum_should_match": 1,
		},
	}, nil
}

// convertFilterConditionNotEmpty converts a NotEmptyCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionNotEmpty(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.NotEmptyCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotEmptyCond")
	}

	return map[string]any{
		"bool": map[string]any{
			"must": []map[string]any{
				{
					"exists": map[string]any{
						"field": cond.Lfield.OriginalName,
					},
				},
				{
					"bool": map[string]any{
						"must_not": map[string]any{
							"term": map[string]any{
								cond.Lfield.OriginalName: "",
							},
						},
					},
				},
			},
		},
	}, nil
}

// convertFilterConditionPrefix converts a PrefixCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionPrefix(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.PrefixCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.PrefixCond")
	}

	originalName := cond.Lfield.OriginalName
	exactField, err := c.exactMatchName(originalName, schemaDefinition)
	if err != nil {
		return nil, err
	}

	vStr := cond.Value
	return map[string]any{
		"prefix": map[string]any{
			exactField: vStr,
		},
	}, nil
}

// convertFilterConditionNotPrefix converts a NotPrefixCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionNotPrefix(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.NotPrefixCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotPrefixCond")
	}

	originalName := cond.Lfield.OriginalName
	exactField, err := c.exactMatchName(originalName, schemaDefinition)
	if err != nil {
		return nil, err
	}

	vStr := cond.Value
	return map[string]any{
		"bool": map[string]any{
			"filter": map[string]any{
				"exists": map[string]any{
					"field": exactField,
				},
			},
			"must_not": map[string]any{
				"prefix": map[string]any{
					exactField: vStr,
				},
			},
		},
	}, nil
}

// convertFilterConditionBetween converts a BetweenCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionBetween(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.BetweenCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.BetweenCond")
	}

	values := cond.Value
	if len(values) != 2 {
		return nil, interfaces.NewConditionBuildError("between condition requires exactly 2 values")
	}

	return indexTemporalRangeQuery(cond.Lfield.OriginalName, cond.Lfield, map[string]any{
		"gte": values[0],
		"lte": values[1],
	})
}

// convertFilterConditionExist converts an ExistCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionExist(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.ExistCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.ExistCond")
	}

	return map[string]any{
		"exists": map[string]any{
			"field": cond.Lfield.OriginalName,
		},
	}, nil
}

// convertFilterConditionNotExist converts a NotExistCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionNotExist(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.NotExistCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotExistCond")
	}

	return map[string]any{
		"bool": map[string]any{
			"must_not": map[string]any{
				"exists": map[string]any{
					"field": cond.Lfield.OriginalName,
				},
			},
		},
	}, nil
}

// convertFilterConditionRegex converts a RegexCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionRegex(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.RegexCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.RegexCond")
	}

	originalName := cond.Lfield.OriginalName
	exactField, err := c.exactMatchName(originalName, schemaDefinition)
	if err != nil {
		return nil, err
	}

	return map[string]any{
		"regexp": map[string]any{
			exactField: cond.Value,
		},
	}, nil
}

// convertFilterConditionTrue converts a TrueCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionTrue(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.TrueCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.TrueCond")
	}
	if cond.Lfield.Type != interfaces.DataType_Boolean {
		return nil, fmt.Errorf("opensearch true condition requires BOOLEAN: %s", cond.Lfield.Name)
	}

	return map[string]any{
		"term": map[string]any{
			cond.Lfield.OriginalName: true,
		},
	}, nil
}

// convertFilterConditionFalse converts a FalseCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionFalse(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.FalseCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.FalseCond")
	}
	if cond.Lfield.Type != interfaces.DataType_Boolean {
		return nil, fmt.Errorf("opensearch false condition requires BOOLEAN: %s", cond.Lfield.Name)
	}

	return map[string]any{
		"term": map[string]any{
			cond.Lfield.OriginalName: false,
		},
	}, nil
}

// convertFilterConditionBefore converts a BeforeCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionBefore(condition interfaces.FilterCondition,
	schema []*interfaces.Property) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.BeforeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.BeforeCond")
	}
	if field := findPropertyByName(cond.Lfield.Name, schema); field != nil &&
		(field.OriginalType == "date" || field.OriginalType == index.DateNanosType) {
		cloned := *cond
		cloned.Lfield = field
		cond = &cloned
	}
	return indexBeforeQuery(cond, time.Now())
}

// indexBeforeQuery 显式接收查询时刻，使相对时间转换可用固定时钟验证。
func indexBeforeQuery(cond *filter_condition.BeforeCond, now time.Time) (map[string]any, error) {
	if len(cond.Value) != 2 {
		return nil, interfaces.NewConditionBuildError("before condition requires exactly 2 values")
	}

	unit, ok := cond.Value[1].(string)
	if !ok {
		return nil, interfaces.NewConditionBuildError("before unit must be a string")
	}
	fieldName := cond.Lfield.OriginalName
	interval, ok := common.NumberAsInt64(cond.Value[0])
	// 保持既有索引 before 条件的间隔上限。
	if !ok || interval <= 0 || interval > math.MaxInt32 {
		return nil, interfaces.NewConditionBuildError("before interval must be a positive integer no greater than %d", math.MaxInt32)
	}
	normalizedUnit := strings.ToLower(strings.TrimSpace(unit))
	switch normalizedUnit {
	case "year", "month", "week", "day", "hour", "minute", "second":
	default:
		return nil, interfaces.NewConditionBuildError("unsupported before unit: %s", unit)
	}
	if cond.Lfield.Type != interfaces.DataType_Date && cond.Lfield.Type != interfaces.DataType_Datetime {
		return nil, interfaces.NewConditionBuildError("index before requires a date or datetime field")
	}
	location, err := common.ServerLocation()
	if err != nil {
		return nil, interfaces.NewServerTimeZoneError()
	}
	cutoff := indexBeforeCutoff(now, interval, normalizedUnit, location)
	if cond.Lfield.Type == interfaces.DataType_Date {
		switch normalizedUnit {
		case "year", "month", "week", "day":
			year, month, day := now.In(location).Date()
			cutoff = indexBeforeCutoff(time.Date(year, month, day, 0, 0, 0, 0, time.UTC), interval, normalizedUnit, time.UTC)
		default:
			year, month, day := cutoff.In(location).Date()
			cutoff = time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
		}
	}
	if err := validateIndexTimeBoundary(cond, cutoff, interval, normalizedUnit); err != nil {
		return nil, err
	}
	return map[string]any{
		"range": map[string]any{
			fieldName: map[string]any{
				"lt":     cutoff.UTC().Format(common.RFC3339FixedNanosLayout),
				"format": indexDateQueryFormat,
			},
		},
	}, nil
}

func validateIndexTimeBoundary(cond *filter_condition.BeforeCond, cutoff time.Time, interval int64, unit string) error {
	if cond.Lfield.OriginalType == index.DateNanosType {
		if !index.DateNanosInRange(cutoff) {
			return interfaces.NewTemporalRangeError(cond.Lfield.Name, index.DateNanosType, interval, unit)
		}
		return nil
	}
	if cutoff.Before(time.UnixMilli(math.MinInt64)) || cutoff.After(time.UnixMilli(math.MaxInt64)) {
		return interfaces.NewTemporalRangeError(cond.Lfield.Name, "date", interval, unit)
	}
	return nil
}

// indexBeforeCutoff 在服务时区计算截止时刻，供值域校验和查询共用。
// 小时以下按经过时间计算，避免大间隔转换为 time.Duration 时溢出。
// 年/月截断到目标月末；日/周使用标准库的日历运算。
func indexBeforeCutoff(anchor time.Time, interval int64, unit string, location *time.Location) time.Time {
	seconds := int64(0)
	switch unit {
	case "second":
		seconds = interval
	case "minute":
		seconds = interval * 60
	case "hour":
		seconds = interval * 3600
	}
	if seconds != 0 {
		return time.Unix(anchor.Unix()-seconds, int64(anchor.Nanosecond())).In(location)
	}
	local := anchor.In(location)
	switch unit {
	case "year", "month":
		years, months := 0, 0
		if unit == "year" {
			years = -int(interval)
		} else {
			months = -int(interval)
		}
		month := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(years, months, 0)
		day := min(local.Day(), month.AddDate(0, 1, -1).Day())
		return time.Date(month.Year(), month.Month(), day, local.Hour(), local.Minute(), local.Second(), local.Nanosecond(), location)
	case "week":
		return local.AddDate(0, 0, -int(interval)*7)
	case "day":
		return local.AddDate(0, 0, -int(interval))
	}
	return local
}

// convertFilterConditionCurrent converts a CurrentCond to OpenSearch DSL.
func (c *OpenSearchConnector) convertFilterConditionCurrent(condition interfaces.FilterCondition) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.CurrentCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.CurrentCond")
	}
	return indexCurrentQuery(cond, time.Now())
}

func indexCurrentQuery(cond *filter_condition.CurrentCond, now time.Time) (map[string]any, error) {
	location, err := common.ServerLocation()
	if err != nil {
		return nil, interfaces.NewServerTimeZoneError()
	}
	now = now.In(location)
	year, month, day := now.Date()
	if cond.Lfield.Type == interfaces.DataType_Date {
		location = time.UTC
	}
	var startTime, endTime time.Time
	switch cond.Value {
	case filter_condition.CurrentYear:
		startTime = time.Date(year, time.January, 1, 0, 0, 0, 0, location)
		endTime = time.Date(year+1, time.January, 1, 0, 0, 0, 0, location)
	case filter_condition.CurrentMonth:
		startTime = time.Date(year, month, 1, 0, 0, 0, 0, location)
		endTime = time.Date(year, month+1, 1, 0, 0, 0, 0, location)
	case filter_condition.CurrentWeek:
		// Get Monday of the current week
		weekday := now.Weekday()
		if weekday == time.Sunday {
			weekday = 7
		}
		monday := day - int(weekday) + 1
		startTime = time.Date(year, month, monday, 0, 0, 0, 0, location)
		endTime = time.Date(year, month, monday+7, 0, 0, 0, 0, location)
	case filter_condition.CurrentDay:
		startTime = time.Date(year, month, day, 0, 0, 0, 0, location)
		endTime = time.Date(year, month, day+1, 0, 0, 0, 0, location)
	case filter_condition.CurrentHour:
		startTime = time.Date(year, month, day, now.Hour(), 0, 0, 0, location)
		endTime = startTime.Add(time.Hour)
	case filter_condition.CurrentMinute:
		startTime = time.Date(year, month, day, now.Hour(), now.Minute(), 0, 0, location)
		endTime = startTime.Add(time.Minute)
	default:
		return nil, interfaces.NewConditionBuildError("unsupported current period %q", cond.Value)
	}

	bounds := map[string]any{
		"gte":    startTime.Format(time.RFC3339),
		"lt":     endTime.Format(time.RFC3339),
		"format": indexDateQueryFormat,
	}
	return map[string]any{"range": map[string]any{cond.Lfield.OriginalName: bounds}}, nil
}

func (c *OpenSearchConnector) convertFilterConditionKnnVector(condition interfaces.FilterCondition, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (map[string]any, error) {

	cond, ok := condition.(*filter_condition.KnnVectorCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.KnnVectorCond")
	}

	fieldName := cond.FilterFieldName
	if field := findPropertyByName(fieldName, schemaDefinition); field != nil && field.OriginalName != "" {
		fieldName = field.OriginalName
	}
	options := map[string]any{"vector": cond.Cfg.Value}

	// Add limit_key and limit_value. A direct k is also accepted for compatibility
	// with the OpenSearch DSL and takes effect only when the generic limit config is absent.
	if limitKey, ok := cond.Cfg.RemainCfg["limit_key"].(string); ok && limitKey != "" {
		if limitValue, ok := cond.Cfg.RemainCfg["limit_value"]; ok {
			options[limitKey] = limitValue
		}
	} else if k, ok := cond.Cfg.RemainCfg["k"]; ok {
		options["k"] = k
	} else {
		// Use the default value
		options["k"] = 10
	}

	// Add sub-conditions
	if len(cond.SubConds) > 0 {
		filterQueries := make([]map[string]any, 0, len(cond.SubConds))
		for _, subCond := range cond.SubConds {
			subQuery, err := c.convertFilterCondition(subCond, schemaDefinition, fields)
			if err != nil {
				return nil, err
			}
			filterQueries = append(filterQueries, subQuery)
		}

		options["filter"] = map[string]any{
			"bool": map[string]any{
				"must": filterQueries,
			},
		}
	}

	return map[string]any{
		"knn": map[string]any{fieldName: options},
	}, nil
}

// exactMatchProperty 按原始名查找属性，遇到别名时复用目标的 keyword 配置和校验元数据。
// 别名不能指向另一个别名；目标不在 schema 中时保留原字段，由调用方保守校验。
func exactMatchProperty(originalName string, schemaDefinition []*interfaces.Property) *interfaces.Property {
	for _, prop := range schemaDefinition {
		if prop == nil || prop.OriginalName != originalName {
			continue
		}
		if prop.OriginalType == "alias" {
			targetOriginalName, _ := prop.Attributes["path"].(string)
			for _, target := range schemaDefinition {
				if target != nil && target.OriginalType != "alias" && target.OriginalName == targetOriginalName {
					return target
				}
			}
		}
		return prop
	}
	return nil
}

// exactMatchName 根据原始名返回精确匹配使用的索引名称，text 类型使用目标属性的 keyword 子字段。
func (c *OpenSearchConnector) exactMatchName(originalName string, schemaDefinition []*interfaces.Property) (string, error) {
	prop := exactMatchProperty(originalName, schemaDefinition)
	if prop == nil {
		return "", interfaces.NewConditionBuildError("field %q not found in schema", originalName)
	}
	if prop.Type != interfaces.DataType_Text {
		return prop.OriginalName, nil
	}
	for _, feature := range prop.Features {
		if feature.FeatureType == interfaces.PropertyFeatureType_Keyword {
			return featurePhysicalFieldName(prop.OriginalName, feature.FeatureName, interfaces.LocalIndexKeywordSubfieldName), nil
		}
	}
	return "", missingKeywordFieldError(originalName)
}

func missingKeywordFieldError(originalName string) error {
	return interfaces.NewConditionBuildError("text field %s has no keyword feature; re-save the resource configuration and rebuild the local index, or use match", originalName)
}

// validateKeywordValues 使用物理字段配置校验，超限错误保留调用方请求的字段名。
func validateKeywordValues(originalName, exactField, requestName string, value any, schemaDefinition []*interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) error {
	prop := exactMatchProperty(originalName, schemaDefinition)
	if prop == nil || (prop.Type != interfaces.DataType_String && prop.Type != interfaces.DataType_Text) {
		return nil
	}
	// exactMatchProperty returns the target when an alias resolves to another schema field.
	if (prop.OriginalType == "alias" || prop.OriginalName != originalName) && fields[originalName].Type != "alias" {
		return fmt.Errorf("missing stored source index alias mapping")
	}
	limit, ok := keywordValueLimit(originalName, exactField, prop, fields)
	if !ok {
		return nil
	}
	values, ok := value.([]any)
	if !ok {
		values = []any{value}
	}
	for _, candidate := range values {
		text, ok := candidate.(string)
		// OpenSearch compares ignore_above with Java String.length(), whose
		// unit is UTF-16 code units rather than Unicode code points.
		if ok && len(utf16.Encode([]rune(text))) > limit {
			return interfaces.NewKeywordLimitError(requestName, limit)
		}
	}
	return nil
}

func keywordValueLimit(originalName, exactField string, prop *interfaces.Property,
	fields map[string]interfaces.IndexFieldMeta) (int, bool) {
	if alias, found := fields[originalName]; found && alias.Type == "alias" {
		// 子字段别名会保留别名作为 DSL 字段，其他别名可能已解析为目标的 keyword 子字段。
		if exactField == originalName {
			exactField, _ = alias.Attributes["path"].(string)
		}
		target := fields[exactField]
		if target.Type != "keyword" {
			return 0, false
		}
		return keywordIgnoreAbove(target.Attributes["ignore_above"])
	}
	if prop.OriginalType == "keyword" {
		// 精确匹配查询物理 keyword 字段本身，其子字段的长度配置不适用。
		return keywordIgnoreAbove(prop.Attributes["ignore_above"])
	}
	for _, feature := range prop.Features {
		if feature.FeatureType == interfaces.PropertyFeatureType_Keyword {
			return keywordIgnoreAbove(feature.Config["ignore_above"])
		}
	}
	return 0, false
}

func keywordIgnoreAbove(value any) (int, bool) {
	number, ok := common.NumberAsInt64(value)
	limit := int(number)
	if !ok || int64(limit) != number || limit < 0 {
		return 0, false
	}
	return limit, true
}

// indexConditionValue 将时间条件编码为 UTC RFC3339 文本，集合值逐项处理。
func indexConditionValue(property *interfaces.Property, value any) (any, bool, error) {
	instant, temporal, err := indexPredicateInstant(property, value)
	if err != nil {
		return nil, false, err
	}
	if temporal {
		clock := instant.UTC()
		text := clock.Format(common.RFC3339FixedNanosLayout)
		if clock.Year() > 9999 {
			// OpenSearch 要求五位及以上的正年份带加号，整数毫秒可以超出四位年份。
			return "+" + text, true, nil
		}
		return text, true, nil
	}
	switch typed := value.(type) {
	case []any:
		values := make([]any, len(typed))
		for i, item := range typed {
			encoded, _, err := indexConditionValue(property, item)
			if err != nil {
				return nil, false, err
			}
			values[i] = encoded
		}
		return values, false, nil
	default:
		return value, false, nil
	}
}

// indexPredicateInstant represents pure dates at UTC midnight and supports integer timestamp literals.
func indexPredicateInstant(property *interfaces.Property, value any) (time.Time, bool, error) {
	if property.Type == interfaces.DataType_Date {
		if text, ok := value.(string); ok {
			day, err := parseIndexDateLiteral(text)
			return day, err == nil, err
		}
	}
	instant, ok := indexCalendarInstant(value)
	if ok || property.Type != interfaces.DataType_Timestamp {
		return instant, ok, nil
	}
	if text, ok := value.(string); ok {
		millis, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
		return time.UnixMilli(millis), err == nil, nil
	}
	millis, ok := common.NumberAsInt64(value)
	return time.UnixMilli(millis), ok, nil
}

func parseIndexDateLiteral(text string) (time.Time, error) {
	day, err := time.Parse(time.DateOnly, text)
	if err != nil {
		return time.Time{}, interfaces.NewConditionBuildError("invalid date %q", text)
	}
	return day, nil
}

func indexCalendarInstant(value any) (time.Time, bool) {
	switch typed := value.(type) {
	case time.Time:
		return typed, true
	case common.CalendarValue:
		return typed.Time, true
	default:
		return time.Time{}, false
	}
}

func indexTemporalRangeQuery(field string, property *interfaces.Property, bounds map[string]any) (map[string]any, error) {
	encoded := make(map[string]any, len(bounds)+1)
	for op, value := range bounds {
		bound, temporal, err := indexConditionValue(property, value)
		if err != nil {
			return nil, err
		}
		encoded[op] = bound
		if property.Type == interfaces.DataType_Time {
			// 对合法 HH:mm:ss[.fraction]，同一时刻的所有尾零形式位于这两个字典序边界之间。
			if text, ok := value.(string); ok {
				if clock, err := time.Parse(common.TimeLayout, text); err == nil {
					layout := common.TimeLayout
					if op == "gt" || op == "lte" {
						layout = common.TimeFixedNanosLayout
					}
					encoded[op] = clock.Format(layout)
				}
			}
		}
		if temporal {
			encoded["format"] = indexDateQueryFormat
		}
	}
	return map[string]any{"range": map[string]any{field: encoded}}, nil
}

// 日期 terms 在引擎内仍展开为布尔子句，且整数毫秒会扩大 date_nanos 的匹配范围。
// datetime 使用固定纳秒精度的闭区间；time keyword 使用有限的等价尾零集合。
func indexTemporalSetQuery(field string, property *interfaces.Property, values []any) (map[string]any, bool, error) {
	if len(values) == 0 {
		return nil, false, nil
	}
	unique := make([]any, 0, len(values))
	seen := make(map[any]struct{}, len(values))
	for _, value := range values {
		if property.Type == interfaces.DataType_Time {
			parsed, err := filter_condition.ParseTemporalValue(property.Type, value)
			if err != nil {
				return nil, true, err
			}
			value = parsed
		} else {
			instant, temporal, err := indexPredicateInstant(property, value)
			if err != nil {
				return nil, true, err
			}
			if !temporal {
				return nil, false, nil
			}
			value = instant.UTC()
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	if property.Type == interfaces.DataType_Time {
		// keyword terms 不会像日期 terms 一样展开布尔子句；枚举最多 10 种等价尾零形式。
		if len(unique) > maxIndexTimeTerms {
			return nil, true, interfaces.NewConditionBuildError("OpenSearch time sets support at most %d expanded terms", maxIndexTimeTerms)
		}
		terms := make([]any, 0, len(unique))
		for _, value := range unique {
			text := value.(string)
			terms = append(terms, text)
			if !strings.Contains(text, ".") {
				text += "."
			}
			for len(text) < len(common.TimeFixedNanosLayout) {
				text += "0"
				terms = append(terms, text)
			}
			if len(terms) > maxIndexTimeTerms {
				return nil, true, interfaces.NewConditionBuildError("OpenSearch time sets support at most %d expanded terms", maxIndexTimeTerms)
			}
		}
		return map[string]any{"terms": map[string]any{field: terms}}, true, nil
	}
	if len(unique) > maxIndexTemporalRangeClauses {
		return nil, true, interfaces.NewConditionBuildError("OpenSearch temporal sets support at most %d distinct values", maxIndexTemporalRangeClauses)
	}
	queries := make([]map[string]any, len(unique))
	for i, value := range unique {
		query, err := indexTemporalRangeQuery(field, property, map[string]any{"gte": value, "lte": value})
		if err != nil {
			return nil, true, err
		}
		queries[i] = query
	}
	return map[string]any{"bool": map[string]any{"should": queries, "minimum_should_match": 1}}, true, nil
}

// 按整个条件树计算 range 预算，覆盖 datetime/time 集合及混合条件。
func countIndexRangeClauses(value any) int {
	count := 0
	switch typed := value.(type) {
	case map[string]any:
		if ranges, ok := typed["range"].(map[string]any); ok {
			count += len(ranges)
		}
		for _, child := range typed {
			count += countIndexRangeClauses(child)
		}
	case []map[string]any:
		for _, child := range typed {
			count += countIndexRangeClauses(child)
		}
	case []any:
		for _, child := range typed {
			count += countIndexRangeClauses(child)
		}
	}
	return count
}

func countIndexQueryClauses(value any) int {
	switch query := value.(type) {
	case map[string]any:
		if boolean, ok := query["bool"].(map[string]any); ok {
			count := 0
			for _, op := range []string{"must", "filter", "should", "must_not"} {
				count += countIndexQueryClauses(boolean[op])
			}
			return count
		}
		return 1
	case []map[string]any:
		count := 0
		for _, query := range query {
			count += countIndexQueryClauses(query)
		}
		return count
	case []any:
		count := 0
		for _, query := range query {
			count += countIndexQueryClauses(query)
		}
		return count
	}
	return 0
}
