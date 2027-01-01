// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package sqlbuilder

import (
	"bytes"
	"time"
)

const (
	Add      ArithmeticOperator = "+"
	Subtract ArithmeticOperator = "-"
	Multiply ArithmeticOperator = "*"
	Divide   ArithmeticOperator = "/"
	Modulo   ArithmeticOperator = "%"
)

const (
	Positive UnaryOperator = "+"
	Negative UnaryOperator = "-"
)

const (
	CastInteger         CastType = "integer"
	CastUnsignedInteger CastType = "unsigned_integer"
	CastDecimal         CastType = "decimal"
	// CastUnboundedDecimal 保留输入精度和 scale，不使用方言默认的 DECIMAL(10,0)。
	CastUnboundedDecimal CastType = "unbounded_decimal"
	CastString           CastType = "string"
	CastBinary           CastType = "binary"
	CastBoolean          CastType = "boolean"
	CastDate             CastType = "date"
	CastDateTime         CastType = "datetime"
	CastTimestamp        CastType = "timestamp"
	CastTimestampTZ      CastType = "timestamptz" // 供内部投影使用。
	CastTime             CastType = "time"
	CastFloat            CastType = "float"
	CastDouble           CastType = "double"
	CastJSON             CastType = "json"
)

const (
	IntervalMicrosecond IntervalUnit = "microsecond"
	IntervalSecond      IntervalUnit = "second"
	IntervalMinute      IntervalUnit = "minute"
	IntervalHour        IntervalUnit = "hour"
	IntervalDay         IntervalUnit = "day"
	IntervalWeek        IntervalUnit = "week"
	IntervalMonth       IntervalUnit = "month"
	IntervalQuarter     IntervalUnit = "quarter"
	IntervalYear        IntervalUnit = "year"
)

// IntervalUnit 是 SQL 日历间隔单位，由目标生成器检查并输出为关键字。
type IntervalUnit string

type CastType string

// Column 是字段引用；Qualifier 是来源别名，Name 是单个列名。
// SQL 用户输入按 SchemaDefinition.Name 精确绑定，物理执行列由公共 binding 映射。
// View 保留公开列，由 EE 展开投影及固定过滤并维持字段隔离。
type Column struct {
	Qualifier string
	Name      string
}

// Literal 是 SQL 字面量或生成器固定常量；由目标方言按类型安全序列化。
// 通常内联；源端长度或编码安全限制可要求回退绑定，并保留重复分组表达式的绑定复用。
// Value 不接受 SQL 片段；数值使用 json.Number 保留原始精度。
type Literal struct {
	Value any
}

// TemporalLiteral 保留部署时区的日历值、原始小数秒位数和常量或参数的来源。
type TemporalLiteral struct {
	Time           time.Time
	DateOnly       bool
	TimeOnly       bool
	FractionDigits int
	// Inline 表示此值来自 SQL 字面量，生成源端 SQL 时保留为常量。
	Inline bool
	// OffsetText 保留比较字面量的带偏移文本，供支持带时区类型的方言使用。
	OffsetText string
	// TargetNativeType 来自已绑定的条件字段，由目标方言解释。
	TargetNativeType string
	// TargetNativeTypes 保留混合日期表达式提供的原生类型，由目标方言解释。
	TargetNativeTypes []string
	// ComparisonNativeTypeCandidates 保存比较目标表达式的候选类型，供方言确定共同类型。
	ComparisonNativeTypeCandidates []string
}

// WallClockText 为需要文本绑定的方言返回无偏移日期时间，保留输入的小数秒位数。
func (t *TemporalLiteral) WallClockText() string {
	if t.DateOnly {
		return t.Time.Format(time.DateOnly)
	}
	layout := "2006-01-02T15:04:05"
	if t.TimeOnly {
		layout = time.TimeOnly
	}
	text := t.Time.Format(layout)
	if digits := min(t.FractionDigits, 9); digits > 0 {
		text += t.Time.Format(".000000000")[:digits+1]
	}
	return text
}

// TextNode 以日历文本构造 SQL 值，保留原来的常量或参数形式。
func (t *TemporalLiteral) TextNode() SqlNode {
	text := t.WallClockText()
	if t.Inline {
		return &Literal{Value: text}
	}
	return &Param{Value: text}
}

// Param 是单个绑定值，nil 表示 SQL NULL。Value 不作为 SQL 文本解析，
// 也不将其中的 SqlNode 当作子表达式展开。数值保留输入精度，不统一转为 float64。
type Param struct {
	Value any
}

// DeepCopy 复制参数节点，但将驱动值视为整体，保留精确小数等类型的私有表示。
func (p *Param) DeepCopy() any {
	if p == nil {
		return (*Param)(nil)
	}
	if data, ok := p.Value.([]byte); ok {
		return &Param{Value: bytes.Clone(data)}
	}
	return &Param{Value: p.Value}
}

// Star 表示 * 或 alias.*，只能用于允许通配符的位置。
type Star struct {
	Qualifier string
}

type Alias struct {
	// Explicit marks an alias supplied in the SQL text.
	Explicit bool
	Expr     SqlNode
	Name     string
}

type Eq struct {
	Left, Right SqlNode
}

type NotEq struct {
	Left, Right SqlNode
}

type Gt struct {
	Left, Right SqlNode
}

type GtOrEq struct {
	Left, Right SqlNode
}

type Lt struct {
	Left, Right SqlNode
}

type LtOrEq struct {
	Left, Right SqlNode
}

type And []SqlNode

type Or []SqlNode

type Not struct {
	Expr SqlNode
}

// IsNull 显式表达 IS NULL / IS NOT NULL。
// Eq/NotEq 遵循普通 SQL 比较，不根据参数是否为 nil 改写成 IS NULL。
type IsNull struct {
	Expr    SqlNode
	Negated bool
}

// In 要求 Values 非空；空列表返回错误，不擅自折叠为真假常量。
type In struct {
	Expr    SqlNode
	Values  []SqlNode
	Negated bool
}

type Between struct {
	Expr         SqlNode
	Lower, Upper SqlNode
	Negated      bool
}

// Like 的 Pattern 使用 SQL 通配符；Escape=nil 表示未显式指定转义字符。
type Like struct {
	Expr    SqlNode
	Pattern SqlNode
	Escape  *string
	Negated bool
}

// Regex 表示正则匹配，Pattern 始终是结构化表达式或绑定值。
type Regex struct {
	Expr    SqlNode
	Pattern SqlNode
}

// Interval 表示 DATE_SUB 等函数的日历间隔语法，不携带原始 SQL 片段。
type Interval struct {
	Value SqlNode
	Unit  IntervalUnit
}

// Contains 表达字面包含，模式中的 % 和 _ 不具有 SQL 通配符含义。
// 与 Like 分开建模，供结构化过滤条件使用。
type Contains struct {
	Expr  SqlNode
	Value SqlNode
}

type ArithmeticOperator string

// Arithmetic 仅表示双目算术；比较和逻辑组合使用各自的具体节点。
type Arithmetic struct {
	Left, Right SqlNode
	Op          ArithmeticOperator
}

type UnaryOperator string

type Unary struct {
	Expr SqlNode
	Op   UnaryOperator
}

// Function 保存函数名称及结构化参数，不接受包含括号或参数的函数 SQL 文本。
// SQL 入口检查函数名单与调用形式；源表字段类型和聚合使用位置由目标数据库检查。
type Function struct {
	Name     string
	Args     []SqlNode
	Distinct bool
}

// BinaryLength 返回二进制值的字节数。NativeType 供方言选择表达式，不作为 SQL 文本输出。
type BinaryLength struct {
	Expr       SqlNode
	NativeType string
}

// Case 同时表达简单 CASE 与搜索 CASE；Operand=nil 表示搜索 CASE。
// Else=nil 表示省略 ELSE，显式 ELSE NULL 使用 &Param{Value:nil}。
type Case struct {
	Operand   SqlNode
	WhenParts []When
	Else      SqlNode
}

type When struct {
	Condition SqlNode
	Result    SqlNode
}

// Cast 保存逻辑目标类型及长度、精度/小数位等参数，不携带目标数据库类型文本。
// 具体映射、参数范围和能力检查由目标生成器负责。
type Cast struct {
	Expr       SqlNode
	Type       CastType
	Parameters []uint64
	// UnfoldedExpr 保留时间常量转换前的输入，仅用于支持原生 MySQL 转换的生成器。
	UnfoldedExpr SqlNode
}

func (*Column) sqlNode() {}

func (*Param) sqlNode() {}

func (*Literal) sqlNode() {}

func (*TemporalLiteral) sqlNode() {}

func (*Star) sqlNode() {}

func (*Alias) sqlNode() {}

func (*Eq) sqlNode() {}

func (*NotEq) sqlNode() {}

func (*Gt) sqlNode() {}

func (*GtOrEq) sqlNode() {}

func (*Lt) sqlNode() {}

func (*LtOrEq) sqlNode() {}

func (*And) sqlNode() {}

func (*Or) sqlNode() {}

func (*Not) sqlNode() {}

func (*IsNull) sqlNode() {}

func (*In) sqlNode() {}

func (*Between) sqlNode() {}

func (*Like) sqlNode() {}

func (*Contains) sqlNode() {}

func (*Arithmetic) sqlNode() {}

func (*Unary) sqlNode() {}

func (*Function) sqlNode() {}

func (*BinaryLength) sqlNode() {}

func (*Case) sqlNode() {}

func (*Cast) sqlNode() {}

func (*Regex) sqlNode() {}

func (*Interval) sqlNode() {}
