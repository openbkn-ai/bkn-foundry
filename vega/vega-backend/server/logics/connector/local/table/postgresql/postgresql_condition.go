// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package postgresql

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
)

// Special 仅转义 LIKE 模式字符；参数绑定负责 SQL 字面量。
var Special = strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_")

// ConvertFilterCondition 将已验证的过滤条件转换为公共结构化节点。
func (c *PostgresqlConnector) ConvertFilterCondition(condition interfaces.FilterCondition,
	properties []*interfaces.Property, columns map[string]interfaces.TableColumnMeta) (sb.SqlNode, error) {
	switch condition.GetOperation() {
	case filter_condition.OperationAnd:
		return c.convertFilterConditionAnd(condition, properties, columns)
	case filter_condition.OperationOr:
		return c.convertFilterConditionOr(condition, properties, columns)
	default:
		return c.convertFilterConditionWithOpr(condition)
	}
}

// convertFilterConditionAnd combines converted child conditions with AND.
func (c *PostgresqlConnector) convertFilterConditionAnd(condition interfaces.FilterCondition,
	properties []*interfaces.Property, columns map[string]interfaces.TableColumnMeta) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.AndCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.AndCond")
	}
	convertedConds := sb.And{}
	for _, subCond := range cond.SubConds {
		convertedCond, err := c.ConvertFilterCondition(subCond, properties, columns)
		if err != nil {
			return nil, err
		}
		convertedConds = append(convertedConds, convertedCond)
	}
	return &convertedConds, nil
}

// convertFilterConditionOr combines converted child conditions with OR.
func (c *PostgresqlConnector) convertFilterConditionOr(condition interfaces.FilterCondition,
	properties []*interfaces.Property, columns map[string]interfaces.TableColumnMeta) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.OrCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.OrCond")
	}
	convertedConds := sb.Or{}
	for _, subCond := range cond.SubConds {
		convertedCond, err := c.ConvertFilterCondition(subCond, properties, columns)
		if err != nil {
			return nil, err
		}
		convertedConds = append(convertedConds, convertedCond)
	}
	return &convertedConds, nil
}

// convertFilterConditionWithOpr dispatches a non-composite filter operation to its SQL converter.
func (c *PostgresqlConnector) convertFilterConditionWithOpr(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	switch condition.GetOperation() {
	case filter_condition.OperationEqual, filter_condition.OperationEqual2:
		return c.convertFilterConditionEqual(condition)
	case filter_condition.OperationNotEqual, filter_condition.OperationNotEqual2:
		return c.convertFilterConditionNotEqual(condition)
	case filter_condition.OperationGt, filter_condition.OperationGt2:
		return c.convertFilterConditionGt(condition)
	case filter_condition.OperationGte, filter_condition.OperationGte2:
		return c.convertFilterConditionGte(condition)
	case filter_condition.OperationLt, filter_condition.OperationLt2:
		return c.convertFilterConditionLt(condition)
	case filter_condition.OperationLte, filter_condition.OperationLte2:
		return c.convertFilterConditionLte(condition)
	case filter_condition.OperationRelationIn:
		relation, ok := condition.(*filter_condition.RelationInCond)
		if !ok {
			return nil, fmt.Errorf("invalid relation membership condition")
		}
		return relation.SQL()
	case filter_condition.OperationIn:
		return c.convertFilterConditionIn(condition)
	case filter_condition.OperationNotIn:
		return c.convertFilterConditionNotIn(condition)
	case filter_condition.OperationLike:
		return c.convertFilterConditionLike(condition)
	case filter_condition.OperationNotLike:
		return c.convertFilterConditionNotLike(condition)
	case filter_condition.OperationRegex:
		return c.convertFilterConditionRegex(condition)
	case filter_condition.OperationContain:
		return c.convertFilterConditionContain(condition)
	case filter_condition.OperationNotContain:
		return c.convertFilterConditionNotContain(condition)
	case filter_condition.OperationRange:
		return c.convertFilterConditionRange(condition)
	case filter_condition.OperationOutRange:
		return c.convertFilterConditionOutRange(condition)
	case filter_condition.OperationBetween:
		return c.convertFilterConditionBetween(condition)
	case filter_condition.OperationNull:
		return c.convertFilterConditionNull(condition)
	case filter_condition.OperationNotNull:
		return c.convertFilterConditionNotNull(condition)
	case filter_condition.OperationEmpty:
		return c.convertFilterConditionEmpty(condition)
	case filter_condition.OperationNotEmpty:
		return c.convertFilterConditionNotEmpty(condition)
	case filter_condition.OperationPrefix:
		return c.convertFilterConditionPrefix(condition)
	case filter_condition.OperationNotPrefix:
		return c.convertFilterConditionNotPrefix(condition)
	case filter_condition.OperationExist:
		return c.convertFilterConditionExist(condition)
	case filter_condition.OperationNotExist:
		return c.convertFilterConditionNotExist(condition)
	case filter_condition.OperationTrue:
		return c.convertFilterConditionTrue(condition)
	case filter_condition.OperationFalse:
		return c.convertFilterConditionFalse(condition)
	case filter_condition.OperationBefore:
		return c.convertFilterConditionBefore(condition)
	case filter_condition.OperationCurrent:
		return c.convertFilterConditionCurrent(condition)
	default:
		cause := fmt.Errorf("the sql query channel does not support this operation")
		switch condition.GetOperation() {
		case filter_condition.OperationMatch, filter_condition.OperationMatchPhrase, filter_condition.OperationMultiMatch:
			cause = fmt.Errorf("the sql query channel does not support this operation; full-text operations need a local index on the resource: build one, or use like/not_like/contain/prefix/regex on this channel")
		case filter_condition.OperationKnnVector:
			cause = fmt.Errorf("the sql query channel does not support this operation; vector search needs a local index with a vector feature on the field: build one first")
		}
		return nil, interfaces.NewUnsupportedOperationError(condition.GetOperation(), cause)
	}
}

// convertFilterConditionEqual builds an equality predicate for a constant or another field.
func (c *PostgresqlConnector) convertFilterConditionEqual(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.EqualCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.EqualCond")
	}

	return sqlComparison(cond.Lfield, cond.Rfield, cond.Value, "=")
}

// convertFilterConditionNotEqual builds an inequality predicate for a constant or another field.
func (c *PostgresqlConnector) convertFilterConditionNotEqual(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotEqualCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotEqualCond")
	}

	return sqlComparison(cond.Lfield, cond.Rfield, cond.Value, "<>")
}

// convertFilterConditionGt builds a greater-than predicate for a constant or another field.
func (c *PostgresqlConnector) convertFilterConditionGt(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.GtCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.GtCond")
	}

	return sqlComparison(cond.Lfield, cond.Rfield, cond.Value, ">")
}

// convertFilterConditionGte builds a greater-than-or-equal predicate for a constant or another field.
func (c *PostgresqlConnector) convertFilterConditionGte(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.GteCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.GteCond")
	}

	return sqlComparison(cond.Lfield, cond.Rfield, cond.Value, ">=")
}

// convertFilterConditionLt builds a less-than predicate for a constant or another field.
func (c *PostgresqlConnector) convertFilterConditionLt(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.LtCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.LtCond")
	}

	return sqlComparison(cond.Lfield, cond.Rfield, cond.Value, "<")
}

// convertFilterConditionLte builds a less-than-or-equal predicate for a constant or another field.
func (c *PostgresqlConnector) convertFilterConditionLte(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.LteCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.LteCond")
	}

	return sqlComparison(cond.Lfield, cond.Rfield, cond.Value, "<=")
}

// convertFilterConditionIn builds a predicate matching one of the supplied values.
func (c *PostgresqlConnector) convertFilterConditionIn(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.InCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.InCond")
	}

	if equal := cond.EqualIfSingleton(); equal != nil {
		return c.convertFilterConditionEqual(equal)
	}
	return sqlSetCondition(sqlResourceColumn(cond.Lfield), cond.Lfield, cond.Value, false)
}

// convertFilterConditionNotIn builds a predicate excluding the supplied values.
func (c *PostgresqlConnector) convertFilterConditionNotIn(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotInCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotInCond")
	}

	return sqlSetCondition(sqlResourceColumn(cond.Lfield), cond.Lfield, cond.Value, true)
}

// convertFilterConditionLike 将完整 SQL LIKE 模式作为绑定参数，显式指定转义字符。
func (c *PostgresqlConnector) convertFilterConditionLike(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.LikeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.LikeCond")
	}
	if err := filter_condition.ValidateLikePattern(filter_condition.OperationLike, cond.Value); err != nil {
		return nil, err
	}
	escape := "\\"
	return &sb.Like{
		Expr:    sqlResourceColumn(cond.Lfield),
		Pattern: &sb.Param{Value: cond.Value},
		Escape:  &escape,
	}, nil
}

// convertFilterConditionNotLike 沿用 SQL NOT LIKE 的模式及 NULL 三值语义。
func (c *PostgresqlConnector) convertFilterConditionNotLike(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotLikeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotLikeCond")
	}
	if err := filter_condition.ValidateLikePattern(filter_condition.OperationNotLike, cond.Value); err != nil {
		return nil, err
	}
	escape := "\\"
	return &sb.Like{
		Expr:    sqlResourceColumn(cond.Lfield),
		Pattern: &sb.Param{Value: cond.Value},
		Escape:  &escape,
		Negated: true,
	}, nil
}

// convertFilterConditionRegex builds a regular-expression predicate.
func (c *PostgresqlConnector) convertFilterConditionRegex(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.RegexCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.RegexCond")
	}

	return &sb.Regex{Expr: sqlResourceColumn(cond.Lfield), Pattern: &sb.Param{Value: cond.Value}}, nil
}

// convertFilterConditionContain requires every supplied item to occur in a comma-separated field.
func (c *PostgresqlConnector) convertFilterConditionContain(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.ContainCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.ContainCond")
	}

	return sqlCSVCondition(cond.Lfield, cond.Value, false), nil
}

// convertFilterConditionNotContain matches when a supplied item is absent from a comma-separated field.
func (c *PostgresqlConnector) convertFilterConditionNotContain(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotContainCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotContainCond")
	}

	return sqlCSVCondition(cond.Lfield, cond.Value, true), nil
}

// convertFilterConditionRange builds inclusive lower and upper bounds joined with AND.
func (c *PostgresqlConnector) convertFilterConditionRange(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.RangeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.RangeCond")
	}

	return sqlRangeCondition(sqlResourceColumn(cond.Lfield), cond.Lfield, cond.Value, false)
}

// convertFilterConditionOutRange builds exclusive outer bounds joined with OR.
func (c *PostgresqlConnector) convertFilterConditionOutRange(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.OutRangeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.OutRangeCond")
	}

	return sqlRangeCondition(sqlResourceColumn(cond.Lfield), cond.Lfield, cond.Value, true)
}

// convertFilterConditionBetween builds an inclusive predicate between two values.
func (c *PostgresqlConnector) convertFilterConditionBetween(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.BetweenCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.BetweenCond")
	}

	return sqlRangeCondition(sqlResourceColumn(cond.Lfield), cond.Lfield, cond.Value, false)
}

// convertFilterConditionNull builds an IS NULL predicate.
func (c *PostgresqlConnector) convertFilterConditionNull(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NullCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NullCond")
	}

	return &sb.IsNull{Expr: sqlResourceColumn(cond.Lfield), Negated: false}, nil
}

// convertFilterConditionNotNull builds an IS NOT NULL predicate.
func (c *PostgresqlConnector) convertFilterConditionNotNull(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotNullCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotNullCond")
	}

	return &sb.IsNull{Expr: sqlResourceColumn(cond.Lfield), Negated: true}, nil
}

// convertFilterConditionEmpty matches an empty string.
func (c *PostgresqlConnector) convertFilterConditionEmpty(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.EmptyCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.EmptyCond")
	}

	return &sb.Eq{Left: sqlResourceColumn(cond.Lfield), Right: &sb.Literal{Value: ""}}, nil
}

// convertFilterConditionNotEmpty excludes empty strings.
func (c *PostgresqlConnector) convertFilterConditionNotEmpty(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotEmptyCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotEmptyCond")
	}

	return &sb.NotEq{Left: sqlResourceColumn(cond.Lfield), Right: &sb.Literal{Value: ""}}, nil
}

// convertFilterConditionPrefix builds a prefix LIKE predicate with escaped input.
func (c *PostgresqlConnector) convertFilterConditionPrefix(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.PrefixCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.PrefixCond")
	}

	return sqlPrefixCondition(cond.Lfield, cond.Value, false), nil
}

// convertFilterConditionNotPrefix builds a negated prefix LIKE predicate with escaped input.
func (c *PostgresqlConnector) convertFilterConditionNotPrefix(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotPrefixCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotPrefixCond")
	}

	return sqlPrefixCondition(cond.Lfield, cond.Value, true), nil
}

// convertFilterConditionExist matches non-NULL field values.
func (c *PostgresqlConnector) convertFilterConditionExist(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.ExistCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.ExistCond")
	}

	return &sb.IsNull{Expr: sqlResourceColumn(cond.Lfield), Negated: true}, nil
}

// convertFilterConditionNotExist matches NULL field values.
func (c *PostgresqlConnector) convertFilterConditionNotExist(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotExistCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotExistCond")
	}

	return &sb.IsNull{Expr: sqlResourceColumn(cond.Lfield), Negated: false}, nil
}

// convertFilterConditionTrue matches a true Boolean or nonzero TINYINT(1) value.
func (c *PostgresqlConnector) convertFilterConditionTrue(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.TrueCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.TrueCond")
	}

	return sqlBooleanCondition(cond.Lfield, true)
}

// convertFilterConditionFalse matches a false Boolean or zero TINYINT(1) value.
func (c *PostgresqlConnector) convertFilterConditionFalse(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.FalseCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.FalseCond")
	}

	return sqlBooleanCondition(cond.Lfield, false)
}

// convertFilterConditionBefore matches values before the specified interval relative to now.
func (c *PostgresqlConnector) convertFilterConditionBefore(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.BeforeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.BeforeCond")
	}
	if len(cond.Value) != 2 {
		return nil, interfaces.NewConditionBuildError("before condition requires exactly 2 values")
	}
	n, ok := common.NumberAsInt64(cond.Value[0])
	if !ok || n <= 0 {
		return nil, interfaces.NewConditionBuildError("before interval must be a positive integer")
	}
	unit, ok := cond.Value[1].(string)
	if !ok {
		return nil, interfaces.NewConditionBuildError("before unit must be a string")
	}
	pgUnit, err := intervalUnit(unit)
	if err != nil {
		return nil, err
	}
	cutoff := &sb.Arithmetic{Left: &sb.Function{Name: "TRANSACTION_TIMESTAMP"}, Op: sb.Subtract, Right: &sb.Interval{Value: &sb.Param{Value: n}, Unit: sb.IntervalUnit(pgUnit)}}
	return &sb.Lt{Left: sqlResourceColumn(cond.Lfield), Right: cutoff}, nil
}

// convertFilterConditionCurrent matches values in the current calendar interval.
func (c *PostgresqlConnector) convertFilterConditionCurrent(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.CurrentCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.CurrentCond")
	}
	unit := ""
	switch cond.Value {
	case filter_condition.CurrentYear:
		unit = "year"
	case filter_condition.CurrentMonth:
		unit = "month"
	case filter_condition.CurrentWeek:
		unit = "week"
	case filter_condition.CurrentDay:
		unit = "day"
	case filter_condition.CurrentHour:
		unit = "hour"
	case filter_condition.CurrentMinute:
		unit = "minute"
	default:
		return nil, interfaces.NewConditionBuildError("current condition has unsupported format")
	}
	left := &sb.Function{Name: "DATE_TRUNC", Args: []sb.SqlNode{&sb.Literal{Value: unit}, sqlResourceColumn(cond.Lfield)}}
	right := &sb.Function{Name: "DATE_TRUNC", Args: []sb.SqlNode{&sb.Literal{Value: unit}, &sb.Function{Name: "TRANSACTION_TIMESTAMP"}}}
	return &sb.Eq{Left: left, Right: right}, nil
}

// sqlResourceColumn 将资源字段原名作为完整的单列标识符，不从点号猜测来源限定。
func sqlResourceColumn(field *interfaces.Property) sb.SqlNode {
	name := field.OriginalName
	if name == "" {
		name = field.Name
	}
	column := &sb.Column{Name: name}
	// 在源端转换 money，保留十进制精度并移除 locale 相关的货币格式。
	if strings.EqualFold(field.OriginalType, "money") {
		return &sb.Cast{Expr: column, Type: sb.CastUnboundedDecimal}
	}
	return column
}

// sqlColumnName 表示完整列名或结果别名；限定引用由 Column.Qualifier 单独表达。
func sqlColumnName(name string) sb.SqlNode {
	return &sb.Column{Name: name}
}

func sqlComparison(field, rightField *interfaces.Property, value any, op string) (sb.SqlNode, error) {
	left := sqlResourceColumn(field)
	if rightField != nil {
		return sqlComparisonNode(left, sqlResourceColumn(rightField), op)
	}
	if value == nil && (op == "=" || op == "<>") {
		return &sb.IsNull{Expr: left, Negated: op == "<>"}, nil
	}
	right, err := sqlConditionValue(field, value)
	if err != nil {
		return nil, err
	}
	return sqlComparisonNode(left, right, op)
}

func sqlComparisonNode(left, right sb.SqlNode, op string) (sb.SqlNode, error) {
	switch op {
	case "=", "==":
		return &sb.Eq{Left: left, Right: right}, nil
	case "<>", "!=":
		return &sb.NotEq{Left: left, Right: right}, nil
	case ">":
		return &sb.Gt{Left: left, Right: right}, nil
	case ">=":
		return &sb.GtOrEq{Left: left, Right: right}, nil
	case "<":
		return &sb.Lt{Left: left, Right: right}, nil
	case "<=":
		return &sb.LtOrEq{Left: left, Right: right}, nil
	default:
		return nil, interfaces.NewConditionBuildError("unsupported comparison operation")
	}
}

func sqlConditionValue(field *interfaces.Property, value any) (sb.SqlNode, error) {
	if field == nil || !interfaces.DataType_IsDate(field.Type) {
		// 结构化条件由左侧源字段推导参数类型，保留 JSON 数字原文，避免科学计数法被提升为浮点数。
		if number, ok := value.(json.Number); ok {
			value = number.String()
		}
		return &sb.Param{Value: value}, nil
	}
	if interfaces.DataType_HasDatePart(field.Type) {
		if operand, recognized, err := filter_condition.CalendarSQLValue(value); recognized || err != nil {
			if literal, ok := operand.(*sb.TemporalLiteral); ok && !literal.DateOnly && isZonedTimeType(field.OriginalType) {
				// 让 PostgreSQL 从源列推导出带时区参数类型，保留绑定值的偏移。
				return &sb.Param{Value: literal.Time}, nil
			}
			return operand, err
		}
	}
	parsed, err := filter_condition.ParseTemporalValue(field.Type, value)
	if err != nil {
		return nil, err
	}
	if field.Type != interfaces.DataType_Timestamp {
		if datetime, ok := parsed.(time.Time); ok {
			return &sb.TemporalLiteral{Time: datetime}, nil
		}
		return &sb.Param{Value: parsed}, nil
	}
	if operand, recognized, err := filter_condition.CalendarSQLValue(parsed); recognized || err != nil {
		return operand, err
	}
	param := &sb.Param{Value: parsed}
	return &sb.Function{Name: "FROM_UNIXTIME", Args: []sb.SqlNode{&sb.Arithmetic{Left: param, Op: sb.Divide, Right: &sb.Literal{Value: 1000}}}}, nil
}

func sqlSetCondition(expr sb.SqlNode, field *interfaces.Property, values []any, negated bool) (sb.SqlNode, error) {
	if len(values) == 0 {
		if negated {
			return &sb.And{}, nil
		}
		return &sb.Or{}, nil
	}
	nodes := make([]sb.SqlNode, 0, len(values))
	for _, value := range values {
		node, err := sqlConditionValue(field, value)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	return &sb.In{Expr: expr, Values: nodes, Negated: negated}, nil
}

func sqlRangeCondition(expr sb.SqlNode, field *interfaces.Property, values []any, outside bool) (sb.SqlNode, error) {
	if len(values) != 2 {
		return nil, interfaces.NewConditionBuildError("range requires two values")
	}
	lower, err := sqlConditionValue(field, values[0])
	if err != nil {
		return nil, fmt.Errorf("failed to convert range lower bound: %w", err)
	}
	upper, err := sqlConditionValue(field, values[1])
	if err != nil {
		return nil, fmt.Errorf("failed to convert range upper bound: %w", err)
	}
	if outside {
		return &sb.Or{&sb.Lt{Left: expr, Right: lower}, &sb.Gt{Left: expr, Right: upper}}, nil
	}
	return &sb.And{&sb.GtOrEq{Left: expr, Right: lower}, &sb.LtOrEq{Left: expr, Right: upper}}, nil
}

func sqlPrefixCondition(field *interfaces.Property, value string, negated bool) sb.SqlNode {
	return &sb.Like{Expr: sqlResourceColumn(field), Pattern: &sb.Param{Value: Special.Replace(value) + "%"}, Negated: negated}
}

func sqlCSVCondition(field *interfaces.Property, values []any, negated bool) sb.SqlNode {
	nodes := make([]sb.SqlNode, 0, len(values))
	for _, value := range values {
		found := &sb.Function{Name: "FIND_IN_SET", Args: []sb.SqlNode{&sb.Param{Value: fmt.Sprint(value)}, sqlResourceColumn(field)}}
		var node sb.SqlNode = &sb.Gt{Left: found, Right: &sb.Literal{Value: 0}}
		if negated {
			node = &sb.Eq{Left: found, Right: &sb.Literal{Value: 0}}
		}
		nodes = append(nodes, node)
	}
	if negated {
		result := sb.Or(nodes)
		return &result
	}
	result := sb.And(nodes)
	return &result
}

func sqlBooleanCondition(field *interfaces.Property, value bool) (sb.SqlNode, error) {
	if field.Type != interfaces.DataType_Boolean {
		return nil, interfaces.NewConditionBuildError("postgresql boolean condition requires BOOLEAN")
	}
	return &sb.Eq{Left: sqlResourceColumn(field), Right: &sb.Literal{Value: value}}, nil
}

// intervalUnit maps calendar units to PostgreSQL interval unit names.
func intervalUnit(unit string) (string, error) {
	u := strings.ToUpper(strings.TrimSpace(unit))
	switch u {
	case "YEAR", "YEARS":
		return "year", nil
	case "MONTH", "MONTHS":
		return "month", nil
	case "WEEK", "WEEKS":
		return "week", nil
	case "DAY", "DAYS":
		return "day", nil
	case "HOUR", "HOURS":
		return "hour", nil
	case "MINUTE", "MINUTES":
		return "minute", nil
	case "SECOND", "SECONDS":
		return "second", nil
	default:
		return "", fmt.Errorf("unsupported interval unit for postgresql: %s", unit)
	}
}
