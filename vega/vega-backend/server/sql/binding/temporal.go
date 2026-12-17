// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package binding

import (
	"regexp"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

var (
	localTemporalPattern       = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}([ T]\d{2}:\d{2}:\d{2}(\.\d{1,9})?)?$`)
	nativeTypePrecisionPattern = regexp.MustCompile(`^([a-z][a-z0-9_ ]*)(\([0-9]+\))?( [a-z][a-z0-9_ ]*)?$`)
)

type temporalType struct {
	known  bool
	native string
}

func mergeTemporalTypes(left, right temporalType) temporalType {
	if !left.known || !right.known {
		return temporalType{}
	}
	if left.native == right.native {
		return left
	}
	leftFamily := nativeTypeWithoutPrecision(left.native)
	if leftFamily != "" && leftFamily == nativeTypeWithoutPrecision(right.native) {
		return temporalType{known: true, native: leftFamily}
	}
	// 两侧都是日期类型时仍绑定日期字面量，具体的类型转换由连接器和数据库决定。
	return temporalType{known: true}
}

func nativeTypeWithoutPrecision(native string) string {
	native = strings.Join(strings.Fields(strings.ToLower(native)), " ")
	if match := nativeTypePrecisionPattern.FindStringSubmatch(native); match != nil {
		// 保留类型修饰词，由连接器解释时区等原生语义。
		return strings.TrimSpace(match[1]) + match[3]
	}
	return ""
}

func (binder *columnBinder) temporalType(node sb.SqlNode) temporalType {
	switch value := node.(type) {
	case *sb.Column:
		return binder.origins[value].temporal
	case *sb.Cast:
		switch value.Type {
		case sb.CastDate, sb.CastDateTime, sb.CastTimestamp:
			return temporalType{known: true}
		}
	case *sb.Function:
		if (value.Name == "MIN" || value.Name == "MAX") && len(value.Args) == 1 {
			return binder.temporalType(value.Args[0])
		}
	}
	return temporalType{}
}

func (binder *columnBinder) bindTemporalExpression(node sb.SqlNode) error {
	switch comparison := node.(type) {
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
		if binder.temporalType(comparison).known {
			return validateTemporalCastInput(comparison.Expr)
		}
	}
	return nil
}

func validateTemporalCastInput(node sb.SqlNode) error {
	value, _ := sb.ScalarValue(node)
	text, ok := value.(string)
	if !ok {
		return nil
	}
	text = strings.TrimSpace(text)
	if common.ISODatetimeFractionDigits(text) > 9 {
		return interfaces.NewTemporalFormatError(9)
	}
	// 校验标准格式的日历值，其余方言格式沿用源库转换。
	if layout := localTemporalLayout(text); layout != "" {
		if parsed, err := time.Parse(layout, text); err != nil || parsed.Year() == 0 {
			return interfaces.NewTemporalFormatError(9)
		}
	}
	return nil
}

func localTemporalLayout(text string) string {
	if !localTemporalPattern.MatchString(text) {
		return ""
	}
	if len(text) == len(time.DateOnly) {
		return time.DateOnly
	}
	if text[len(time.DateOnly)] == ' ' {
		return common.DatetimeLayout
	}
	return common.ISO8601DatetimeLayout
}

func (binder *columnBinder) bindTemporalComparison(left, right *sb.SqlNode) error {
	if err := bindTemporalOperand(right, binder.temporalType(*left)); err != nil {
		return err
	}
	return bindTemporalOperand(left, binder.temporalType(*right))
}

func (binder *columnBinder) bindTemporalIn(comparison *sb.In) error {
	kind := binder.temporalType(comparison.Expr)
	if kind.known {
		for i := range comparison.Values {
			if err := bindTemporalOperand(&comparison.Values[i], kind); err != nil {
				return err
			}
		}
		return nil
	}

	value, _ := sb.ScalarValue(comparison.Expr)
	if _, text := value.(string); !text {
		return nil
	}
	// 只有列表的非空项都是已知日期时，才把左侧的字符串绑定为日期。
	for _, item := range comparison.Values {
		if value, scalar := sb.ScalarValue(item); scalar && value == nil {
			continue
		}
		itemType := binder.temporalType(item)
		if !itemType.known {
			return nil
		}
		if !kind.known {
			kind = itemType
		} else {
			kind = mergeTemporalTypes(kind, itemType)
		}
	}
	return bindTemporalOperand(&comparison.Expr, kind)
}

func (binder *columnBinder) bindTemporalBetween(comparison *sb.Between) error {
	kind := binder.temporalType(comparison.Expr)
	if !kind.known {
		value, _ := sb.ScalarValue(comparison.Expr)
		if _, ok := value.(string); !ok {
			return nil
		}
		lower := binder.temporalType(comparison.Lower)
		upper := binder.temporalType(comparison.Upper)
		switch {
		case lower.known && upper.known:
			kind = mergeTemporalTypes(lower, upper)
		case lower.known && isTemporalScalarBound(comparison.Upper):
			kind = lower
		case upper.known && isTemporalScalarBound(comparison.Lower):
			kind = upper
		}
		if err := bindTemporalOperand(&comparison.Expr, kind); err != nil {
			return err
		}
	}
	if err := bindTemporalOperand(&comparison.Lower, kind); err != nil {
		return err
	}
	return bindTemporalOperand(&comparison.Upper, kind)
}

func isTemporalScalarBound(node sb.SqlNode) bool {
	value, scalar := sb.ScalarValue(node)
	_, text := value.(string)
	return scalar && (text || value == nil)
}

func bindTemporalOperand(node *sb.SqlNode, kind temporalType) error {
	if !kind.known {
		return nil
	}
	scalar, _ := sb.ScalarValue(*node)
	value, ok := scalar.(string)
	if !ok {
		return nil
	}
	text := strings.TrimSpace(value)
	if _, err := time.Parse(time.RFC3339Nano, text); err == nil {
		if common.ISODatetimeFractionDigits(text) > 9 {
			return interfaces.NewTemporalFormatError(9)
		}
		// 保留已有的带时区值及其方言处理，避免把它解释为无时区日期。
		return nil
	}
	if layout := localTemporalLayout(text); layout != "" {
		if parsed, err := time.Parse(layout, text); err == nil && parsed.Year() > 0 {
			*node = &sb.TemporalLiteral{
				Value:      strings.Replace(text, " ", "T", 1),
				SourceType: kind.native,
				Original:   *node,
			}
			return nil
		}
	}
	return interfaces.NewTemporalFormatError(9)
}
