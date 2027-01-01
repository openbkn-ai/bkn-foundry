// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mariadb

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

// SQLFunctionReturnType leaves function type inference to MariaDB or MySQL.
func (*MariaDBConnector) SQLFunctionReturnType(*sb.Function) sb.CastType {
	return ""
}

func columnSql(c sb.Column) (string, []any, error) {
	name, err := quoteIdentifier(c.Name)
	if err != nil {
		return "", nil, err
	}
	if c.Qualifier != "" {
		qualifier, err := quoteIdentifier(c.Qualifier)
		if err != nil {
			return "", nil, err
		}
		name = qualifier + "." + name
	}
	return name, nil, nil
}

func starSql(s sb.Star) (string, []any, error) {
	if s.Qualifier == "" {
		return "*", nil, nil
	}
	qualifier, err := quoteIdentifier(s.Qualifier)
	if err != nil {
		return "", nil, err
	}
	return qualifier + ".*", nil, nil
}

func aliasSql(a sb.Alias) (string, []any, error) {
	name := "``"
	if a.Name != "" {
		var err error
		name, err = quoteIdentifier(a.Name)
		if err != nil {
			return "", nil, err
		}
	}
	b := sqlBuffer{}
	b.writePart(a.Expr)
	b.writeString(" AS " + name)
	return b.result()
}

func notSql(n sb.Not) (string, []any, error) {
	b := sqlBuffer{}
	b.writeString("(NOT ")
	b.writePart(n.Expr)
	b.writeByte(')')
	return b.result()
}

func isNullSql(n sb.IsNull) (string, []any, error) {
	b := sqlBuffer{}
	b.writeByte('(')
	b.writePart(n.Expr)
	if n.Negated {
		b.writeString(" IS NOT NULL)")
	} else {
		b.writeString(" IS NULL)")
	}
	return b.result()
}

func inSql(in sb.In) (string, []any, error) {
	if len(in.Values) == 0 {
		return "", nil, fmt.Errorf("IN list must not be empty")
	}
	b := sqlBuffer{}
	b.writeByte('(')
	b.writePart(in.Expr)
	if in.Negated {
		b.writeString(" NOT IN (")
	} else {
		b.writeString(" IN (")
	}
	b.writeParts(in.Values, ", ")
	b.writeString("))")
	return b.result()
}

func betweenSql(between sb.Between) (string, []any, error) {
	b := sqlBuffer{}
	b.writeByte('(')
	b.writePart(between.Expr)
	if between.Negated {
		b.writeString(" NOT BETWEEN ")
	} else {
		b.writeString(" BETWEEN ")
	}
	b.writePart(between.Lower)
	b.writeString(" AND ")
	b.writePart(between.Upper)
	b.writeByte(')')
	return b.result()
}

func likeSql(like sb.Like) (string, []any, error) {
	if like.Escape != nil && (!utf8.ValidString(*like.Escape) || utf8.RuneCountInString(*like.Escape) != 1) {
		return "", nil, fmt.Errorf("LIKE escape must be a single valid character")
	}
	b := sqlBuffer{}
	b.writeByte('(')
	b.writePart(like.Expr)
	if like.Negated {
		b.writeString(" NOT LIKE ")
	} else {
		b.writeString(" LIKE ")
	}
	b.writePart(like.Pattern)
	if like.Escape != nil {
		b.writeString(" ESCAPE ")
		b.writePart(&sb.Literal{Value: *like.Escape})
	}
	b.writeByte(')')
	return b.result()
}

func containsSql(contains sb.Contains) (string, []any, error) {
	b := sqlBuffer{}
	b.writeByte('(')
	b.writePart(contains.Expr)
	// 固定用 ! 转义，先处理 ! 再处理通配符；不依赖反斜线字符串解析模式。
	// 在 SQL 中转义 Value，因此常量和列引用等动态表达式使用同一语义。
	b.writeString(" LIKE CONCAT('%', REPLACE(REPLACE(REPLACE(")
	b.writePart(contains.Value)
	b.writeString(", '!', '!!'), '%', '!%'), '_', '!_'), '%') ESCAPE '!')")
	return b.result()
}

func arithmeticSql(e sb.Arithmetic) (string, []any, error) {
	switch e.Op {
	case sb.Add, sb.Subtract, sb.Multiply, sb.Divide, sb.Modulo:
		return binarySql(e.Left, string(e.Op), e.Right)
	default:
		return "", nil, fmt.Errorf("invalid arithmetic operator")
	}
}

func unarySql(e sb.Unary) (string, []any, error) {
	if e.Op != sb.Positive && e.Op != sb.Negative {
		return "", nil, fmt.Errorf("invalid unary operator")
	}
	b := sqlBuffer{}
	b.writeString("(" + string(e.Op))
	b.writePart(e.Expr)
	b.writeByte(')')
	return b.result()
}

func functionSql(f sb.Function) (string, []any, error) {
	// 这里只检查名称形状，不在 SQL 构造器中重复维护函数签名及业务白名单。
	for i, c := range f.Name {
		valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (i > 0 && c >= '0' && c <= '9')
		if !valid {
			return "", nil, fmt.Errorf("invalid function name")
		}
	}
	if f.Name == "" || (f.Distinct && len(f.Args) == 0) {
		return "", nil, fmt.Errorf("function name or DISTINCT arguments are empty")
	}
	name := strings.ToUpper(f.Name)
	if name == "DATE" && !f.Distinct && len(f.Args) == 1 {
		if literal, ok := f.Args[0].(*sb.TemporalLiteral); ok && literal != nil {
			// 让 DATE 直接读取日历日期，避免先转换为 DATETIME(6) 时舍入到次日。
			b := sqlBuffer{}
			b.writeString("DATE(")
			b.writePart(literal.TextNode())
			b.writeByte(')')
			return b.result()
		}
	}
	// 时间精度属于语法参数，MySQL 不接受 NOW(?)；只输出已验证的 0..6 整数。
	if (name == "NOW" || name == "CURRENT_TIMESTAMP") && len(f.Args) != 0 {
		if len(f.Args) != 1 || f.Distinct {
			return "", nil, fmt.Errorf("invalid temporal function precision")
		}
		param, ok := sb.ScalarValue(f.Args[0])
		if !ok {
			return "", nil, fmt.Errorf("temporal function precision must be an integer literal")
		}
		number, ok := param.(json.Number)
		if !ok {
			return "", nil, fmt.Errorf("temporal function precision must be an integer literal")
		}
		precision, err := strconv.ParseUint(string(number), 10, 8)
		if err != nil || precision > 6 {
			return "", nil, fmt.Errorf("temporal function precision is out of range")
		}
		return name + "(" + strconv.FormatUint(precision, 10) + ")", nil, nil
	}
	b := sqlBuffer{}
	b.writeString(name + "(")
	if f.Distinct {
		b.writeString("DISTINCT ")
	}
	b.writeParts(f.Args, ", ")
	b.writeByte(')')
	return b.result()
}

func caseSql(c sb.Case) (string, []any, error) {
	if len(c.WhenParts) == 0 {
		return "", nil, fmt.Errorf("CASE requires a WHEN branch")
	}
	b := sqlBuffer{}
	b.writeString("CASE")
	if c.Operand != nil {
		b.writeByte(' ')
		b.writePart(c.Operand)
	}
	for _, when := range c.WhenParts {
		b.writeString(" WHEN ")
		b.writePart(when.Condition)
		b.writeString(" THEN ")
		b.writePart(when.Result)
	}
	if c.Else != nil {
		b.writeString(" ELSE ")
		b.writePart(c.Else)
	}
	b.writeString(" END")
	return b.result()
}

func temporalLiteralSQL(literal *sb.TemporalLiteral) (string, []any, error) {
	switch {
	case literal.DateOnly:
		return castSql(sb.Cast{Expr: literal.TextNode(), Type: sb.CastDate})
	case literal.TimeOnly:
		return castSql(sb.Cast{Expr: literal.TextNode(), Type: sb.CastTime, Parameters: []uint64{6}})
	default:
		var value sb.SqlNode = &sb.Param{Value: literal.Time}
		if literal.OffsetText != "" {
			// 驱动按 Loc 将绑定的绝对时刻转成会话钟面时间。
			parsed, recognized, err := common.ParseCalendarValue(literal.OffsetText)
			if err != nil || !recognized || !parsed.Absolute {
				return "", nil, interfaces.NewTemporalFormatError(9)
			}
			value = &sb.Param{Value: parsed.Time}
		} else if literal.Inline {
			value = literal.TextNode()
		}
		// DATETIME(6) 使用数据库的最大精度，由数据库转换完整的查询值。
		return castSql(sb.Cast{Expr: value, Type: sb.CastDateTime, Parameters: []uint64{6}})
	}
}

func castSql(c sb.Cast) (string, []any, error) {
	var target string
	switch c.Type {
	case sb.CastInteger:
		target = "SIGNED"
	case sb.CastUnsignedInteger:
		target = "UNSIGNED"
	case sb.CastDecimal:
		target = "DECIMAL"
	case sb.CastString:
		target = "CHAR"
	case sb.CastBinary:
		target = "BINARY"
	case sb.CastDate:
		target = "DATE"
	case sb.CastDateTime:
		target = "DATETIME"
	case sb.CastTime:
		target = "TIME"
	case sb.CastFloat:
		target = "FLOAT"
	case sb.CastDouble:
		target = "DOUBLE"
	case sb.CastJSON:
		target = "JSON"
	default:
		return "", nil, fmt.Errorf("logical cast type has no MySQL mapping")
	}
	parameters := c.Parameters
	maxParameters := 0
	switch target {
	case "SIGNED", "UNSIGNED", "DATE", "JSON", "DOUBLE":
	case "CHAR", "BINARY":
		maxParameters = 1
	case "FLOAT":
		maxParameters = 1
		if len(parameters) > 0 && parameters[0] > 53 {
			return "", nil, fmt.Errorf("FLOAT precision is out of range")
		}
	case "TIME", "DATETIME":
		maxParameters = 1
		if len(parameters) > 0 && parameters[0] > 6 {
			return "", nil, fmt.Errorf("temporal precision is out of range")
		}
	case "DECIMAL":
		maxParameters = 2
		if len(parameters) > 0 && (parameters[0] == 0 || parameters[0] > 65) {
			return "", nil, fmt.Errorf("DECIMAL precision is out of range")
		}
		if len(parameters) > 1 && (parameters[1] > 30 || parameters[1] > parameters[0]) {
			return "", nil, fmt.Errorf("DECIMAL scale is out of range")
		}
	default:
		return "", nil, fmt.Errorf("CAST target type is not supported")
	}
	if len(parameters) > maxParameters {
		return "", nil, fmt.Errorf("invalid CAST type parameter count")
	}
	if len(parameters) > 0 {
		parts := make([]string, len(parameters))
		for i, parameter := range parameters {
			parts[i] = strconv.FormatUint(parameter, 10)
		}
		target += "(" + strings.Join(parts, ",") + ")"
	}
	b := sqlBuffer{}
	b.writeString("CAST(")
	if c.UnfoldedExpr != nil {
		c.Expr = c.UnfoldedExpr
		if _, bound := c.Expr.(*sb.Param); bound {
			// 保留参数的字符串类型，让 MySQL 按会话规则将其转换为目标时间类型。
			c.Expr = &sb.Cast{Type: sb.CastString, Expr: c.Expr}
		}
	}
	b.writePart(c.Expr)
	b.writeString(" AS " + target + ")")
	return b.result()
}

func binarySql(left sb.SqlNode, operator string, right sb.SqlNode) (string, []any, error) {
	b := sqlBuffer{}
	b.writeByte('(')
	b.writePart(left)
	b.writeString(" " + operator + " ")
	b.writePart(right)
	b.writeByte(')')
	return b.result()
}

func conditionsSql(conditions []sb.SqlNode, separator, empty string) (string, []any, error) {
	if len(conditions) == 0 {
		return empty, nil, nil
	}
	b := sqlBuffer{}
	b.writeByte('(')
	b.writeParts(conditions, separator)
	b.writeByte(')')
	return b.result()
}

// numericLiteralSQL 为精确小数及超出整数范围的字面量生成显式 DECIMAL 类型。
func numericLiteralSQL(number json.Number) (string, []any, error) {
	text := string(number)
	if text == "" || (text[0] != '-' && (text[0] < '0' || text[0] > '9')) || !json.Valid([]byte(text)) {
		return "", nil, fmt.Errorf("invalid numeric literal")
	}
	if strings.ContainsAny(text, "eE") {
		return "?", []any{number}, nil
	}
	_, signedErr := strconv.ParseInt(text, 10, 64)
	_, unsignedErr := strconv.ParseUint(text, 10, 64)
	if !strings.Contains(text, ".") && (signedErr == nil || unsignedErr == nil) {
		return "?", []any{number}, nil
	}
	digits := strings.TrimPrefix(text, "-")
	precision, scale := len(digits), 0
	if dot := strings.IndexByte(digits, '.'); dot >= 0 {
		precision--
		scale = len(digits) - dot - 1
	}
	if precision < 1 || precision > 65 || scale > 30 {
		return "", nil, fmt.Errorf("numeric literal exceeds the supported DECIMAL range")
	}
	return "CAST(? AS DECIMAL(" + strconv.Itoa(precision) + "," + strconv.Itoa(scale) + "))", []any{number}, nil
}

// literalSQL 按值类型输出常量；字符串不作为 SQL 片段，特殊字节不依赖反斜杠转义模式。
func literalSQL(value any) (string, []any, error) {
	switch v := value.(type) {
	case nil:
		return "NULL", nil, nil
	case bool:
		if v {
			return "TRUE", nil, nil
		}
		return "FALSE", nil, nil
	case string:
		if !utf8.ValidString(v) {
			return "", nil, fmt.Errorf("string literal is not valid UTF-8")
		}
		if strings.ContainsAny(v, "\\\x00") {
			// 普通字符串片段提供连接的 collation；ASCII CHAR 保持字面量的 coercibility。
			// 不使用字符集引导符或 CAST，避免覆盖连接/字段的排序规则及优先级。
			var parts []string
			for start := 0; start < len(v); {
				end := strings.IndexAny(v[start:], "\\\x00")
				if end < 0 {
					parts = append(parts, "'"+strings.ReplaceAll(v[start:], "'", "''")+"'")
					break
				}
				end += start
				parts = append(parts, "'"+strings.ReplaceAll(v[start:end], "'", "''")+"'")
				var bytes []string
				for end < len(v) && (v[end] == '\\' || v[end] == 0) {
					bytes = append(bytes, strconv.Itoa(int(v[end])))
					end++
				}
				parts = append(parts, "CHAR("+strings.Join(bytes, ",")+" USING ascii)")
				start = end
			}
			return "CONCAT(" + strings.Join(parts, ", ") + ")", nil, nil
		}
		return "'" + strings.ReplaceAll(v, "'", "''") + "'", nil, nil
	default:
		number, err := sb.LiteralNumber(value)
		if err != nil {
			return "", nil, err
		}
		text, _, err := numericLiteralSQL(number)
		if err != nil {
			return "", nil, err
		}
		return strings.Replace(text, "?", string(number), 1), nil, nil
	}
}
