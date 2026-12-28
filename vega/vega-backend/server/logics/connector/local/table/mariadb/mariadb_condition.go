// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package mariadb

import (
	"fmt"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
)

// ConvertFilterCondition 将已验证的条件转换为类型化节点；MariaDB/MySQL 共用此入口。
func (c *MariaDBConnector) ConvertFilterCondition(condition interfaces.FilterCondition,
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
func (c *MariaDBConnector) convertFilterConditionAnd(condition interfaces.FilterCondition,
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
func (c *MariaDBConnector) convertFilterConditionOr(condition interfaces.FilterCondition,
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
func (c *MariaDBConnector) convertFilterConditionWithOpr(condition interfaces.FilterCondition) (sb.SqlNode, error) {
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
func (c *MariaDBConnector) convertFilterConditionEqual(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.EqualCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.EqualCond")
	}

	return sqlComparison(cond.Lfield, cond.Rfield, cond.Value, "=")
}

// convertFilterConditionNotEqual builds an inequality predicate for a constant or another field.
func (c *MariaDBConnector) convertFilterConditionNotEqual(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotEqualCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotEqualCond")
	}

	return sqlComparison(cond.Lfield, cond.Rfield, cond.Value, "<>")
}

// convertFilterConditionGt builds a greater-than predicate for a constant or another field.
func (c *MariaDBConnector) convertFilterConditionGt(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.GtCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.GtCond")
	}

	return sqlComparison(cond.Lfield, cond.Rfield, cond.Value, ">")
}

// convertFilterConditionGte builds a greater-than-or-equal predicate for a constant or another field.
func (c *MariaDBConnector) convertFilterConditionGte(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.GteCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.GteCond")
	}

	return sqlComparison(cond.Lfield, cond.Rfield, cond.Value, ">=")
}

// convertFilterConditionLt builds a less-than predicate for a constant or another field.
func (c *MariaDBConnector) convertFilterConditionLt(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.LtCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.LtCond")
	}

	return sqlComparison(cond.Lfield, cond.Rfield, cond.Value, "<")
}

// convertFilterConditionLte builds a less-than-or-equal predicate for a constant or another field.
func (c *MariaDBConnector) convertFilterConditionLte(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.LteCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.LteCond")
	}

	return sqlComparison(cond.Lfield, cond.Rfield, cond.Value, "<=")
}

// convertFilterConditionIn builds a predicate matching one of the supplied values.
func (c *MariaDBConnector) convertFilterConditionIn(condition interfaces.FilterCondition) (sb.SqlNode, error) {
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
func (c *MariaDBConnector) convertFilterConditionNotIn(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotInCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotInCond")
	}

	return sqlSetCondition(sqlResourceColumn(cond.Lfield), cond.Lfield, cond.Value, true)
}

// convertFilterConditionLike 将完整 SQL LIKE 模式作为绑定参数，显式指定转义字符。
func (c *MariaDBConnector) convertFilterConditionLike(condition interfaces.FilterCondition) (sb.SqlNode, error) {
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
func (c *MariaDBConnector) convertFilterConditionNotLike(condition interfaces.FilterCondition) (sb.SqlNode, error) {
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
func (c *MariaDBConnector) convertFilterConditionRegex(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.RegexCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.RegexCond")
	}

	return &sb.Regex{Expr: sqlResourceColumn(cond.Lfield), Pattern: &sb.Param{Value: cond.Value}}, nil
}

// convertFilterConditionContain requires every supplied item to occur in a comma-separated field.
func (c *MariaDBConnector) convertFilterConditionContain(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.ContainCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.ContainCond")
	}

	return sqlCSVCondition(cond.Lfield, cond.Value, false), nil
}

// convertFilterConditionNotContain matches when a supplied item is absent from a comma-separated field.
func (c *MariaDBConnector) convertFilterConditionNotContain(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotContainCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotContainCond")
	}

	return sqlCSVCondition(cond.Lfield, cond.Value, true), nil
}

// convertFilterConditionRange builds inclusive lower and upper bounds joined with AND.
func (c *MariaDBConnector) convertFilterConditionRange(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.RangeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.RangeCond")
	}

	return sqlRangeCondition(sqlResourceColumn(cond.Lfield), cond.Lfield, cond.Value, false)
}

// convertFilterConditionOutRange builds exclusive outer bounds joined with OR.
func (c *MariaDBConnector) convertFilterConditionOutRange(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.OutRangeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.OutRangeCond")
	}

	return sqlRangeCondition(sqlResourceColumn(cond.Lfield), cond.Lfield, cond.Value, true)
}

// convertFilterConditionBetween builds an inclusive predicate between two values.
func (c *MariaDBConnector) convertFilterConditionBetween(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.BetweenCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.BetweenCond")
	}

	return sqlRangeCondition(sqlResourceColumn(cond.Lfield), cond.Lfield, cond.Value, false)
}

// convertFilterConditionNull builds an IS NULL predicate.
func (c *MariaDBConnector) convertFilterConditionNull(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NullCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NullCond")
	}

	return &sb.IsNull{Expr: sqlResourceColumn(cond.Lfield), Negated: false}, nil
}

// convertFilterConditionNotNull builds an IS NOT NULL predicate.
func (c *MariaDBConnector) convertFilterConditionNotNull(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotNullCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotNullCond")
	}

	return &sb.IsNull{Expr: sqlResourceColumn(cond.Lfield), Negated: true}, nil
}

// convertFilterConditionEmpty matches an empty string.
func (c *MariaDBConnector) convertFilterConditionEmpty(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.EmptyCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.EmptyCond")
	}

	return &sb.Eq{Left: sqlResourceColumn(cond.Lfield), Right: &sb.Literal{Value: ""}}, nil
}

// convertFilterConditionNotEmpty excludes empty strings.
func (c *MariaDBConnector) convertFilterConditionNotEmpty(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotEmptyCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotEmptyCond")
	}

	return &sb.NotEq{Left: sqlResourceColumn(cond.Lfield), Right: &sb.Literal{Value: ""}}, nil
}

// convertFilterConditionPrefix builds a prefix LIKE predicate with escaped input.
func (c *MariaDBConnector) convertFilterConditionPrefix(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.PrefixCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.PrefixCond")
	}

	return sqlPrefixCondition(cond.Lfield, cond.Value, false), nil
}

// convertFilterConditionNotPrefix builds a negated prefix LIKE predicate with escaped input.
func (c *MariaDBConnector) convertFilterConditionNotPrefix(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotPrefixCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotPrefixCond")
	}

	return sqlPrefixCondition(cond.Lfield, cond.Value, true), nil
}

// convertFilterConditionExist matches non-NULL field values.
func (c *MariaDBConnector) convertFilterConditionExist(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.ExistCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.ExistCond")
	}

	return &sb.IsNull{Expr: sqlResourceColumn(cond.Lfield), Negated: true}, nil
}

// convertFilterConditionNotExist matches NULL field values.
func (c *MariaDBConnector) convertFilterConditionNotExist(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.NotExistCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.NotExistCond")
	}

	return &sb.IsNull{Expr: sqlResourceColumn(cond.Lfield), Negated: false}, nil
}

// convertFilterConditionTrue matches a true Boolean or nonzero TINYINT(1) value.
func (c *MariaDBConnector) convertFilterConditionTrue(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.TrueCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.TrueCond")
	}

	return sqlBooleanCondition(cond.Lfield, true)
}

// convertFilterConditionFalse matches a false Boolean or zero TINYINT(1) value.
func (c *MariaDBConnector) convertFilterConditionFalse(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.FalseCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.FalseCond")
	}

	return sqlBooleanCondition(cond.Lfield, false)
}

// convertFilterConditionBefore matches values before the specified interval relative to now.
func (c *MariaDBConnector) convertFilterConditionBefore(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.BeforeCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.BeforeCond")
	}

	interval, ok := common.NumberAsInt64(cond.Value[0])
	if !ok || interval <= 0 {
		return nil, interfaces.NewConditionBuildError("before interval must be a positive integer")
	}
	unit, ok := cond.Value[1].(string)
	if !ok || !calendarUnit(unit) {
		return nil, interfaces.NewConditionBuildError("invalid before unit")
	}
	return &sb.Lt{Left: sqlResourceColumn(cond.Lfield), Right: &sb.Function{Name: "DATE_SUB", Args: []sb.SqlNode{&sb.Function{Name: "NOW"}, &sb.Interval{Value: &sb.Param{Value: interval}, Unit: sb.IntervalUnit(unit)}}}}, nil
}

// convertFilterConditionCurrent matches values in the current calendar interval.
func (c *MariaDBConnector) convertFilterConditionCurrent(condition interfaces.FilterCondition) (sb.SqlNode, error) {
	cond, ok := condition.(*filter_condition.CurrentCond)
	if !ok {
		return nil, fmt.Errorf("condition is not *filter_condition.CurrentCond")
	}

	format := ""
	switch cond.Value {
	case filter_condition.CurrentYear:
		format = "%Y"
	case filter_condition.CurrentMonth:
		format = "%Y-%m"
	case filter_condition.CurrentWeek:
		format = "%x-%v"
	case filter_condition.CurrentDay:
		format = "%Y-%m-%d"
	case filter_condition.CurrentHour:
		format = "%Y-%m-%d %H"
	case filter_condition.CurrentMinute:
		format = "%Y-%m-%d %H:%i"
	default:
		return nil, interfaces.NewConditionBuildError("unsupported current interval")
	}
	return &sb.Eq{Left: sqlDateFormat(sqlResourceColumn(cond.Lfield), format), Right: sqlDateFormat(&sb.Function{Name: "NOW"}, format)}, nil
}

// sqlResourceColumn 将资源字段原名作为完整的单列标识符，不从点号猜测来源限定。
func sqlResourceColumn(field *interfaces.Property) sb.SqlNode {
	return &sb.Column{Name: mariadbOriginalName(field)}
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
		return &sb.Param{Value: value}, nil
	}
	if interfaces.DataType_HasDatePart(field.Type) {
		if operand, recognized, err := filter_condition.CalendarSQLValue(value); recognized || err != nil {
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
	return &sb.Function{Name: "FROM_UNIXTIME", Args: []sb.SqlNode{&sb.Arithmetic{Left: &sb.Param{Value: parsed}, Op: sb.Divide, Right: &sb.Literal{Value: 1000}}}}, nil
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
	pattern := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(value) + "%"
	escape := "!"
	return &sb.Like{Expr: sqlResourceColumn(field), Pattern: &sb.Param{Value: pattern}, Escape: &escape, Negated: negated}
}

func sqlCSVCondition(field *interfaces.Property, values []any, negated bool) sb.SqlNode {
	nodes := make([]sb.SqlNode, 0, len(values))
	for _, value := range values {
		found := &sb.Function{Name: "FIND_IN_SET", Args: []sb.SqlNode{&sb.Param{Value: value}, sqlResourceColumn(field)}}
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
	if field.Type == interfaces.DataType_Boolean {
		return &sb.Eq{Left: sqlResourceColumn(field), Right: &sb.Literal{Value: value}}, nil
	}
	if !isNumericBoolean(field) {
		return nil, interfaces.NewConditionBuildError("boolean condition requires BOOLEAN or TINYINT(1)")
	}
	if value {
		return &sb.NotEq{Left: sqlResourceColumn(field), Right: &sb.Literal{Value: 0}}, nil
	}
	return &sb.Eq{Left: sqlResourceColumn(field), Right: &sb.Literal{Value: 0}}, nil
}

func sqlDateFormat(expr sb.SqlNode, format string) sb.SqlNode {
	return &sb.Function{Name: "DATE_FORMAT", Args: []sb.SqlNode{expr, &sb.Literal{Value: format}}}
}

// isNumericBoolean recognizes integer-mapped TINYINT(1) fields for Boolean predicates.
func isNumericBoolean(field *interfaces.Property) bool {
	return field.Type == interfaces.DataType_Integer && strings.EqualFold(strings.TrimSpace(field.OriginalType), "tinyint(1)")
}

// calendarUnit allows MariaDB base interval units to enter SQL syntax.
// Composite units require string quantities and are outside the positive-integer contract.
func calendarUnit(unit string) bool {
	switch strings.ToLower(unit) {
	case "microsecond", "second", "minute", "hour", "day", "week", "month", "quarter", "year":
		return true
	default:
		return false
	}
}
