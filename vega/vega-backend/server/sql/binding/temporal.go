// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package binding

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

type calendarKind uint8

const (
	calendarDate calendarKind = iota + 1
	calendarTime
	calendarNull
)

const mysqlTemporalFractionDigits = 6

var (
	calendarTypePrecision = regexp.MustCompile(`\s*\(\s*[0-9]+\s*\)`)
	calendarTextPrefix    = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(?:$|[ Tt])`)
	clockTextPattern      = regexp.MustCompile(`^([+-]?(?:\d+ )?\d{1,3}):\d{2}:\d{2}(?:\.(\d+))?$`)
)

type calendarInfo struct {
	kind                 calendarKind
	nativeType           string
	nativeTypes          []string
	nativeTypeCandidates []string
	// outputNativeType 仅在结果列可确定继承源端原生类型时设置。
	outputNativeType string
	// outputCastType 是 CAST 或内置函数确定的逻辑时间类型，由方言解释。
	outputCastType sb.CastType
}

func (info calendarInfo) temporal() bool {
	return info.kind == calendarDate || info.kind == calendarTime
}

func (info calendarInfo) outputTypeCandidates() []string {
	if info.outputNativeType != "" {
		return []string{info.outputNativeType}
	}
	if info.outputCastType != "" {
		return []string{string(info.outputCastType)}
	}
	return info.nativeTypeCandidates
}

func unionCalendar(left, right calendarInfo) calendarInfo {
	switch {
	case left.kind == calendarNull:
		return right
	case right.kind == calendarNull:
		return left
	case left.kind != right.kind:
		return calendarInfo{}
	}
	left.mergeOutputTypes(right)
	return left
}

// mergeOutputTypes 合并已知的类型线索。任何一侧的结果类型未知时，由驱动报告合并后的类型。
func (left *calendarInfo) mergeOutputTypes(right calendarInfo) {
	if left.outputNativeType != "" && strings.EqualFold(left.outputNativeType, right.outputNativeType) {
		return
	}
	if left.outputCastType != "" && left.outputCastType == right.outputCastType {
		return
	}
	leftTypes, rightTypes := left.outputTypeCandidates(), right.outputTypeCandidates()
	left.outputNativeType = ""
	left.outputCastType = ""
	left.nativeTypeCandidates = nil
	if len(leftTypes) > 0 && len(rightTypes) > 0 {
		types := slices.Concat(leftTypes, rightTypes)
		slices.Sort(types)
		left.nativeTypeCandidates = slices.Compact(types)
	}
}

func calendarBaseType(nativeType string) string {
	return strings.ToLower(calendarTypePrecision.ReplaceAllString(nativeType, ""))
}

// nativeTypeKey 比较日期类型提示时忽略精度和候选类型的顺序。
func (info calendarInfo) nativeTypeKey() string {
	if len(info.nativeTypes) == 0 {
		return calendarBaseType(info.nativeType)
	}
	types := make([]string, len(info.nativeTypes))
	for i, nativeType := range info.nativeTypes {
		types[i] = calendarBaseType(nativeType)
	}
	slices.Sort(types)
	return strings.Join(slices.Compact(types), "\x00")
}

func (binder *columnBinder) calendarOf(node sb.SqlNode) calendarInfo {
	switch value := node.(type) {
	case *sb.Column:
		return binder.origins[value].temporal
	case *sb.TemporalLiteral:
		if value.TimeOnly {
			return calendarInfo{kind: calendarTime}
		}
		return calendarInfo{kind: calendarDate}
	case *sb.Cast:
		return calendarForType(value.Type)
	case *sb.Function:
		if binder.conn != nil {
			if dataType := binder.conn.SQLFunctionReturnType(value); dataType != "" {
				return calendarForType(dataType)
			}
		}
		switch value.Name {
		case "MIN", "MAX":
			if len(value.Args) == 1 {
				return binder.calendarOf(value.Args[0])
			}
		case "DATE_ADD", "DATE_SUB":
			if len(value.Args) == 2 && binder.calendarOf(value.Args[0]).kind == calendarDate {
				return calendarInfo{kind: calendarDate}
			}
		case "DATE":
			if len(value.Args) == 1 && !value.Distinct {
				return calendarInfo{kind: calendarDate, outputCastType: sb.CastDate}
			}
		case "NOW", "CURRENT_TIMESTAMP":
			if len(value.Args) <= 1 && !value.Distinct {
				return calendarInfo{kind: calendarDate, outputCastType: sb.CastDateTime}
			}
		case "CURDATE":
			if len(value.Args) == 0 && !value.Distinct {
				return calendarInfo{kind: calendarDate, outputCastType: sb.CastDate}
			}
		case "COALESCE":
			return binder.mergeCalendarResults(value.Args)
		case "IFNULL":
			if len(value.Args) == 2 && !value.Distinct {
				return binder.mergeCalendarResults(value.Args)
			}
		case "NULLIF":
			if len(value.Args) == 2 && !value.Distinct {
				return binder.calendarOf(value.Args[0])
			}
		}
	case *sb.Case:
		results := make([]sb.SqlNode, 0, len(value.WhenParts)+1)
		for _, branch := range value.WhenParts {
			results = append(results, branch.Result)
		}
		if value.Else != nil {
			results = append(results, value.Else)
		}
		return binder.mergeCalendarResults(results)
	default:
		if value, scalar := sb.ScalarValue(node); scalar && value == nil {
			return calendarInfo{kind: calendarNull}
		}
	}
	return calendarInfo{}
}

func calendarForType(dataType sb.CastType) calendarInfo {
	switch dataType {
	case sb.CastDate, sb.CastDateTime, sb.CastTimestamp:
		return calendarInfo{kind: calendarDate, outputCastType: dataType}
	case sb.CastTime:
		return calendarInfo{kind: calendarTime, outputCastType: dataType}
	default:
		return calendarInfo{}
	}
}

func (binder *columnBinder) mergeCalendarResults(expressions []sb.SqlNode) calendarInfo {
	result := calendarInfo{kind: calendarNull}
	for _, expression := range expressions {
		value := binder.calendarOf(expression)
		if value.kind == calendarNull {
			continue
		}
		if result.kind == calendarNull {
			result = value
			result.nativeTypes = nil
		} else if result.kind != value.kind {
			return calendarInfo{}
		} else {
			if calendarBaseType(result.nativeType) != calendarBaseType(value.nativeType) {
				// 仅忽略精度参数，类型和时区限定词仍须一致。
				result.nativeType = ""
			}
			result.mergeOutputTypes(value)
		}
		types := value.nativeTypes
		if value.nativeType != "" {
			types = []string{value.nativeType}
		}
		for _, nativeType := range types {
			if !slices.Contains(result.nativeTypes, nativeType) {
				result.nativeTypes = append(result.nativeTypes, nativeType)
			}
		}
	}
	if result.nativeType != "" {
		result.nativeTypes = nil
	}
	return result
}

// BindFilterNativeTypeCandidates 为已转换的过滤条件按列名补充时间比较的候选类型。
func BindFilterNativeTypeCandidates(predicate sb.SqlNode, candidates map[string][]string) {
	if len(candidates) == 0 || predicate == nil {
		return
	}
	switch node := predicate.(type) {
	case *sb.And, *sb.Or, *sb.Not:
		children, _ := expressionFields(node)
		for _, child := range children {
			BindFilterNativeTypeCandidates(*child, candidates)
		}
	case *sb.Eq, *sb.NotEq, *sb.Gt, *sb.GtOrEq, *sb.Lt, *sb.LtOrEq:
		operands, _ := expressionFields(node)
		bindFilterTemporalOperand(*operands[0], operands[1], candidates)
		bindFilterTemporalOperand(*operands[1], operands[0], candidates)
	case *sb.In:
		for i := range node.Values {
			bindFilterTemporalOperand(node.Expr, &node.Values[i], candidates)
		}
	case *sb.Between:
		bindFilterTemporalOperand(node.Expr, &node.Lower, candidates)
		bindFilterTemporalOperand(node.Expr, &node.Upper, candidates)
	}
}

func bindFilterTemporalOperand(target sb.SqlNode, operand *sb.SqlNode, candidates map[string][]string) {
	column, ok := target.(*sb.Column)
	if !ok || column == nil || len(candidates[column.Name]) == 0 {
		return
	}
	literal, ok := (*operand).(*sb.TemporalLiteral)
	if !ok || literal == nil || literal.TimeOnly {
		return
	}
	bound := *literal
	bound.ComparisonNativeTypeCandidates = slices.Clone(candidates[column.Name])
	*operand = &bound
}

// bindTemporalOperands 只在已确定时间语义的表达式中转换 SQL 字符串。
func (binder *columnBinder) bindTemporalOperands(node *sb.SqlNode) error {
	switch comparison := (*node).(type) {
	case *sb.Eq:
		return binder.bindTemporalComparison(&comparison.Left, &comparison.Right)
	case *sb.NotEq:
		return binder.bindTemporalComparison(&comparison.Left, &comparison.Right)
	case *sb.Gt:
		return binder.bindTemporalComparison(&comparison.Left, &comparison.Right)
	case *sb.GtOrEq:
		return binder.bindTemporalComparison(&comparison.Left, &comparison.Right)
	case *sb.Lt:
		return binder.bindTemporalComparison(&comparison.Left, &comparison.Right)
	case *sb.LtOrEq:
		return binder.bindTemporalComparison(&comparison.Left, &comparison.Right)
	case *sb.In:
		return binder.bindTemporalIn(comparison)
	case *sb.Between:
		return binder.bindTemporalBetween(comparison)
	case *sb.Cast:
		if target := binder.calendarOf(comparison); target.temporal() {
			return bindTemporalCastInput(comparison, target)
		}
	case *sb.Function:
		if comparison.Name == "DATE" && len(comparison.Args) == 1 && !comparison.Distinct {
			cast := &sb.Cast{Expr: comparison.Args[0], Type: sb.CastDate}
			if err := bindTemporalCastInput(cast, calendarInfo{kind: calendarDate}); err != nil {
				return err
			}
			if cast.UnfoldedExpr != nil {
				*node = cast
			}
		}
	}
	return nil
}

func bindTemporalCastInput(cast *sb.Cast, target calendarInfo) error {
	var literal sb.TemporalLiteral
	var recognized bool
	if text, ok := temporalStringLiteral(cast.Expr); ok {
		var err error
		literal, recognized, err = parseTemporalString(text, target, true)
		if err != nil {
			return err
		}
	} else if target.kind == calendarDate {
		literal, recognized = calendarCastValue(cast.Expr)
		if !recognized {
			parsed, found, err := parseCalendarParameter(cast.Expr)
			if err != nil {
				return err
			}
			literal, recognized = newTemporalLiteral(parsed, target), found
		}
	} else if param, ok := cast.Expr.(*sb.Param); ok {
		_, _, err := parseTemporalComparisonValue(param, target)
		return err
	}
	if !recognized {
		return nil
	}
	if _, nested := cast.Expr.(*sb.Cast); nested {
		cast.UnfoldedExpr = cast.Expr
	} else {
		cast.UnfoldedExpr = literal.TextNode()
	}
	switch cast.Type {
	case sb.CastDate:
		roundTemporalValue(&literal, mysqlTemporalFractionDigits)
		literal.DateOnly = true
		literal.FractionDigits = 0
	case sb.CastDateTime, sb.CastTimestamp:
		if literal.DateOnly {
			location, err := common.ServerLocation()
			if err != nil {
				return interfaces.NewServerTimeZoneError()
			}
			year, month, day := literal.Time.Date()
			literal.Time = time.Date(year, month, day, 0, 0, 0, 0, location)
			literal.DateOnly = false
		}
		roundTemporalCast(&literal, cast.Parameters)
	case sb.CastTime:
		roundTemporalCast(&literal, cast.Parameters)
		if len(cast.Parameters) == 0 {
			cast.Parameters = []uint64{0}
		}
	}
	cast.Expr = &literal
	return nil
}

// calendarCastValue 提取已计算的日历值，让外层 CAST 接着转换这个值。
// 保留未折算的表达式和不在 MySQL 日期转换范围内的类型参数，由方言校验。
func calendarCastValue(node sb.SqlNode) (sb.TemporalLiteral, bool) {
	cast, ok := node.(*sb.Cast)
	if !ok {
		return sb.TemporalLiteral{}, false
	}
	switch cast.Type {
	case sb.CastDate:
		if len(cast.Parameters) != 0 {
			return sb.TemporalLiteral{}, false
		}
	case sb.CastDateTime:
		if len(cast.Parameters) > 1 || len(cast.Parameters) == 1 && cast.Parameters[0] > mysqlTemporalFractionDigits {
			return sb.TemporalLiteral{}, false
		}
	default:
		return sb.TemporalLiteral{}, false
	}
	literal, ok := cast.Expr.(*sb.TemporalLiteral)
	if !ok || literal == nil {
		return sb.TemporalLiteral{}, false
	}
	return *literal, true
}

// roundTemporalCast 按 MySQL 规则先将字符串转换到微秒，再舍入到目标精度。
func roundTemporalCast(literal *sb.TemporalLiteral, parameters []uint64) {
	precision := uint64(0)
	if len(parameters) == 1 {
		precision = parameters[0]
	}
	if len(parameters) > 1 || precision > 9 {
		return
	}
	if precision < mysqlTemporalFractionDigits {
		roundTemporalValue(literal, mysqlTemporalFractionDigits)
	}
	roundTemporalValue(literal, int(precision))
}

func roundTemporalValue(literal *sb.TemporalLiteral, precision int) {
	if literal.FractionDigits <= precision {
		return
	}
	unit := time.Second
	for range precision {
		unit /= 10
	}
	rounded := literal.Time.Round(unit)
	if literal.TimeOnly && rounded.Day() != literal.Time.Day() {
		// 交给目标 CAST 处理进位到 24:00:00，避免按日内时钟回绕。
		return
	}
	literal.Time = rounded
	literal.FractionDigits = precision
}

func (binder *columnBinder) bindTemporalComparison(left, right *sb.SqlNode) error {
	if err := binder.bindTemporalLiteralGroup(nil, left, right); err != nil {
		return err
	}
	if err := bindTemporalOperand(right, binder.calendarOf(*left)); err != nil {
		return err
	}
	return bindTemporalOperand(left, binder.calendarOf(*right))
}

func (binder *columnBinder) bindTemporalIn(comparison *sb.In) error {
	operands := make([]*sb.SqlNode, 0, 1+len(comparison.Values))
	operands = append(operands, &comparison.Expr)
	for i := range comparison.Values {
		operands = append(operands, &comparison.Values[i])
	}
	if err := binder.bindTemporalLiteralGroup(comparison.Expr, operands...); err != nil {
		return err
	}
	if target := binder.calendarOf(comparison.Expr); target.temporal() {
		for i := range comparison.Values {
			if err := bindTemporalOperand(&comparison.Values[i], target); err != nil {
				return err
			}
		}
		return nil
	}
	switch comparison.Expr.(type) {
	case *sb.Param, *sb.TemporalLiteral:
	default:
		return nil
	}

	var target calendarInfo
	for _, item := range comparison.Values {
		info := binder.calendarOf(item)
		if info.kind == calendarNull {
			continue
		}
		if !info.temporal() || target.temporal() && (target.kind != info.kind || target.nativeTypeKey() != info.nativeTypeKey()) {
			return nil
		}
		if !target.temporal() {
			target = info
		}
	}
	return bindTemporalOperand(&comparison.Expr, target)
}

func (binder *columnBinder) bindTemporalBetween(comparison *sb.Between) error {
	if err := binder.bindTemporalLiteralGroup(comparison.Expr, &comparison.Expr, &comparison.Lower, &comparison.Upper); err != nil {
		return err
	}
	target := binder.calendarOf(comparison.Expr)
	if !target.temporal() {
		switch comparison.Expr.(type) {
		case *sb.Param, *sb.TemporalLiteral:
		default:
			return nil
		}
		lower := binder.calendarOf(comparison.Lower)
		upper := binder.calendarOf(comparison.Upper)
		_, lowerScalar := sb.ScalarValue(comparison.Lower)
		_, upperScalar := sb.ScalarValue(comparison.Upper)
		switch {
		case lower.temporal() && lower.kind == upper.kind && lower.nativeTypeKey() == upper.nativeTypeKey():
			target = lower
		case lower.temporal() && upperScalar:
			target = lower
		case upper.temporal() && lowerScalar:
			target = upper
		}
		if err := bindTemporalOperand(&comparison.Expr, target); err != nil {
			return err
		}
	}
	if err := bindTemporalOperand(&comparison.Lower, target); err != nil {
		return err
	}
	return bindTemporalOperand(&comparison.Upper, target)
}

// bindTemporalLiteralGroup 在时间比较中解析可识别的字符串和参数，并保留它们各自的来源。
func (binder *columnBinder) bindTemporalLiteralGroup(preferred sb.SqlNode, operands ...*sb.SqlNode) error {
	target := binder.calendarOf(preferred)
	hasPreferred := target.temporal()
	hasStringLiteral := false
	canBind := true
	var valuesToBind []*sb.SqlNode
	for _, operand := range operands {
		if _, ok := temporalStringLiteral(*operand); ok {
			hasStringLiteral = true
			valuesToBind = append(valuesToBind, operand)
			continue
		}
		if param, ok := (*operand).(*sb.Param); ok && param != nil && param.Value != nil {
			valuesToBind = append(valuesToBind, operand)
			continue
		}
		info := binder.calendarOf(*operand)
		if info.kind == calendarNull {
			continue
		}
		if !info.temporal() {
			canBind = false
			continue
		}
		if !target.temporal() {
			target = info
			continue
		}
		if target.kind != info.kind || !hasPreferred && target.nativeTypeKey() != info.nativeTypeKey() {
			canBind = false
		}
	}
	if !target.temporal() || !hasStringLiteral || !hasPreferred && !canBind {
		return nil
	}
	bound := make([]sb.TemporalLiteral, len(valuesToBind))
	// 已确认时间类型时，即使整组按源库语义执行，也要验证每个可识别的值。
	for i, operand := range valuesToBind {
		literal, recognized, err := parseTemporalComparisonValue(*operand, target)
		if err != nil {
			return err
		}
		canBind = canBind && recognized
		bound[i] = literal
	}
	if !canBind {
		return nil
	}
	for i, operand := range valuesToBind {
		*operand = &bound[i]
	}
	return nil
}

func parseTemporalComparisonValue(node sb.SqlNode, target calendarInfo) (sb.TemporalLiteral, bool, error) {
	if text, ok := temporalStringLiteral(node); ok {
		return parseTemporalString(text, target, false)
	}
	if target.kind == calendarDate {
		value, recognized, err := parseCalendarParameter(node)
		return newTemporalLiteral(value, target), recognized, err
	}
	value, _ := sb.ScalarValue(node)
	var text string
	switch value := value.(type) {
	case string:
		text = value
	case time.Time:
		text = value.Format(common.TimeLayout)
	default:
		return sb.TemporalLiteral{}, false, nil
	}
	literal, recognized, err := parseTemporalString(text, target, false)
	literal.Inline = false
	return literal, recognized, err
}

func temporalStringLiteral(node sb.SqlNode) (string, bool) {
	literal, ok := node.(*sb.Literal)
	if !ok || literal == nil {
		return "", false
	}
	text, ok := literal.Value.(string)
	return text, ok
}

func parseTemporalString(text string, target calendarInfo, explicitCast bool) (sb.TemporalLiteral, bool, error) {
	text = strings.TrimSpace(text)
	if target.kind == calendarTime {
		parts := clockTextPattern.FindStringSubmatch(text)
		if parts == nil {
			return sb.TemporalLiteral{}, false, nil
		}
		fraction := len(parts[2])
		if fraction > 9 {
			return sb.TemporalLiteral{}, true, interfaces.NewTemporalFormatError(9)
		}
		// 非标准日内读数保留原值，由源库解释。
		hourPart := parts[1]
		if len(hourPart) != 2 || hourPart < "00" || hourPart >= "24" {
			return sb.TemporalLiteral{}, false, nil
		}
		clock, err := time.Parse(time.TimeOnly, text)
		if err != nil {
			return sb.TemporalLiteral{}, true, interfaces.NewTemporalFormatError(9)
		}
		return sb.TemporalLiteral{
			Time:           clock,
			TimeOnly:       true,
			FractionDigits: fraction,
			Inline:         true,
		}, true, nil
	}
	if !calendarTextPrefix.MatchString(text) {
		return sb.TemporalLiteral{}, false, nil
	}
	value, recognized, err := common.ParseCalendarValue(text)
	if err != nil {
		if recognized {
			return sb.TemporalLiteral{}, true, interfaces.NewTemporalFormatError(9)
		}
		return sb.TemporalLiteral{}, false, err
	}
	if !recognized {
		return sb.TemporalLiteral{}, false, nil
	}
	var offsetText string
	if value.Absolute && !explicitCast {
		offsetText = text
		// MySQL 的隐式日期比较保留字符串中的日历读数。
		zoneStart := strings.IndexAny(text[len(time.DateTime):], "+-Z")
		value, recognized, err = common.ParseCalendarValue(text[:len(time.DateTime)+zoneStart])
		if err != nil {
			return sb.TemporalLiteral{}, recognized, err
		}
	}
	literal := newTemporalLiteral(value, target)
	literal.Inline = true
	literal.OffsetText = offsetText
	return literal, recognized, nil
}

func parseCalendarParameter(node sb.SqlNode) (common.CalendarValue, bool, error) {
	param, ok := node.(*sb.Param)
	if !ok || param == nil || param.Value == nil {
		return common.CalendarValue{}, false, nil
	}
	parsed, recognized, err := common.ParseCalendarValue(param.Value)
	if err != nil && recognized {
		return common.CalendarValue{}, true, interfaces.NewTemporalFormatError(9)
	}
	return parsed, recognized, err
}

func bindTemporalOperand(node *sb.SqlNode, target calendarInfo) error {
	if target.kind == calendarTime {
		param, ok := (*node).(*sb.Param)
		if !ok || param == nil {
			return nil
		}
		literal, recognized, err := parseTemporalComparisonValue(param, target)
		if err != nil || !recognized {
			return err
		}
		if _, clock := param.Value.(time.Time); clock {
			*node = &literal
		}
		return nil
	}
	if target.kind != calendarDate {
		return nil
	}
	switch operand := (*node).(type) {
	case *sb.TemporalLiteral:
		*node = temporalLiteralForTarget(operand, target)
		return nil
	case *sb.Cast:
		switch operand.Type {
		case sb.CastDate, sb.CastDateTime, sb.CastTimestamp:
			if literal, ok := operand.Expr.(*sb.TemporalLiteral); ok {
				if bound := temporalLiteralForTarget(literal, target); bound != literal {
					cast := *operand
					cast.Expr = bound
					*node = &cast
				}
			}
		}
		return nil
	}
	parsed, recognized, err := parseCalendarParameter(*node)
	if err != nil || !recognized {
		return err
	}
	literal := newTemporalLiteral(parsed, target)
	*node = &literal
	return nil
}

func temporalLiteralForTarget(literal *sb.TemporalLiteral, target calendarInfo) *sb.TemporalLiteral {
	if literal == nil || target.nativeType == "" && len(target.nativeTypes) == 0 && len(target.nativeTypeCandidates) == 0 {
		return literal
	}
	bound := *literal
	bound.TargetNativeType = target.nativeType
	bound.TargetNativeTypes = slices.Clone(target.nativeTypes)
	bound.ComparisonNativeTypeCandidates = slices.Clone(target.nativeTypeCandidates)
	return &bound
}

func newTemporalLiteral(parsed common.CalendarValue, target calendarInfo) sb.TemporalLiteral {
	return sb.TemporalLiteral{
		Time:                           parsed.Time,
		DateOnly:                       parsed.DateOnly,
		FractionDigits:                 parsed.FractionDigits(),
		TargetNativeType:               target.nativeType,
		TargetNativeTypes:              slices.Clone(target.nativeTypes),
		ComparisonNativeTypeCandidates: slices.Clone(target.nativeTypeCandidates),
	}
}
