// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"fmt"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/cypher/parsing"
)

// Date arithmetic: a date moved by a duration, and the whole days between two
// dates.
//
//	n.due + duration({days: 30})
//	n.due - duration({weeks: 1, hours: 12})
//	duration.inDays(n.placed_at, n.delivered_at).days
//
// Both are values like any computed one: RETURN, ORDER BY, the sides of a
// comparison and the argument of an aggregate take them. Both execution paths
// give the same answer. The SQL path writes DATE_ADD, DATE_SUB and
// TIMESTAMPDIFF; the bind-join executor computes the same thing over the rows
// it read, so neither sets Plan.SQLOnly.
//
// A duration is not a value of its own. It is written only to the right of
// + or - on a date, and is never returned, compared or stored; what comes out
// of the difference of two dates is an integer number of days, read with
// .days. Months and years are refused: they differ in length, and Cypher,
// MySQL and the other databases behind Vega do not agree on what adding one
// to the 31st gives.

// maxDurationAmount bounds each amount of a duration. It keeps the sum of
// the amounts far inside 64 bits and the result a date every database reads
// as one or as null, rather than a value that overflows differently on each.
const maxDurationAmount = 100_000_000

// durationUnits are the units a duration may be written in, with how many
// seconds each is and whether it is shorter than a day.
var durationUnits = map[string]struct {
	seconds int64
	subDay  bool
}{
	"weeks":   {7 * 86400, false},
	"days":    {86400, false},
	"hours":   {3600, true},
	"minutes": {60, true},
	"seconds": {1, true},
}

// calendarUnits are the units refused for varying in length.
var calendarUnits = map[string]bool{
	"years": true, "year": true, "quarters": true, "quarter": true,
	"months": true, "month": true, "decades": true, "centuries": true,
}

// DurationAmount is one unit of a duration and how many of it. Amount is an
// integer literal or a parameter.
type DurationAmount struct {
	Unit   string
	Amount Expression
	Pos    Position
}

// Duration is duration({days: 30}) as it is written. It only ever appears as
// the right side of a DateShift; the analyzer refuses it anywhere else.
type Duration struct {
	Amounts []DurationAmount
	Pos     Position
}

func (d Duration) expressionPosition() Position { return d.Pos }

// DateShift is a date plus or minus a duration. Its value is a date of the
// kind the date operand has.
type DateShift struct {
	Date     Expression
	Subtract bool
	Duration Duration
	Pos      Position
}

func (d DateShift) expressionPosition() Position { return d.Pos }

// DateDiffDays is duration.inDays(From, To).days: the whole days from one date
// to the other, positive when To is later, with a part of a day dropped.
type DateDiffDays struct {
	From Expression
	To   Expression
	Pos  Position
}

func (d DateDiffDays) expressionPosition() Position { return d.Pos }

// PlanDateShift is a DateShift once planned. Arguments lists the date, then the
// amounts as they were written, so a walker over a computed value sees every
// column and every constant it reads. Days and Seconds are the duration
// reduced to the two units databases agree on; Seconds is zero unless TimeOfDay.
type PlanDateShift struct {
	Arguments []PlanExpression
	Subtract  bool
	Days      int64
	Seconds   int64
	// TimeOfDay is set when the duration names hours, minutes or seconds, which
	// turns a date into a datetime.
	TimeOfDay bool
	// Operand and Result are "date" or "datetime".
	Operand string
	Result  string
}

func (PlanDateShift) planExpression() {}

// PlanDateDiff is a DateDiffDays once planned. FromKind and ToKind are "date"
// or "datetime".
type PlanDateDiff struct {
	Arguments []PlanExpression
	FromKind  string
	ToKind    string
}

func (PlanDateDiff) planExpression() {}

const (
	dateKindDate     = "date"
	dateKindDatetime = "datetime"
)

func arithmeticCalendarKind(kind string) calendarKind {
	if kind == dateKindDate {
		return calendarDate
	}
	return calendarDateTime
}

// durationAtom reports which date function an atom is: "duration" for
// duration({...}), "indays" for duration.inDays(a, b), and "" for anything
// else.
func durationAtom(atom parsing.IOC_AtomContext) string {
	invocation := atom.OC_FunctionInvocation()
	if invocation == nil {
		return ""
	}
	switch strings.ToLower(identifier(invocation.OC_FunctionName().GetText())) {
	case "duration":
		return "duration"
	case "duration.indays":
		return "indays"
	}
	return ""
}

// analyzeDateAtom reads duration({...}) and duration.inDays(a, b).days. It
// reports false for any other atom, which the caller reads as it always did.
func analyzeDateAtom(ctx parsing.IOC_PropertyOrLabelsExpressionContext, atom parsing.IOC_AtomContext,
	readers caseReaders) (Expression, bool, error) {

	kind := durationAtom(atom)
	if kind == "" {
		return nil, false, nil
	}
	invocation := atom.OC_FunctionInvocation()
	lookups := ctx.AllOC_PropertyLookup()
	if kind == "duration" {
		if len(lookups) > 0 {
			return nil, true, errBareDuration(ctx)
		}
		value, err := analyzeDuration(invocation)
		return value, true, err
	}
	if len(lookups) == 0 {
		return nil, true, errBareDuration(ctx)
	}
	if len(lookups) > 1 || identifier(lookups[0].OC_PropertyKeyName().GetText()) != "days" {
		return nil, true, unsupportedf(ctx, "this part of a duration",
			"durations are only for date arithmetic; read the whole days with duration.inDays(a, b).days")
	}
	value, err := analyzeDateDiff(invocation, readers)
	return value, true, err
}

// errBareDuration refuses a duration used as a value.
func errBareDuration(at parsing.IOC_PropertyOrLabelsExpressionContext) error {
	return unsupportedf(at, "returning or comparing a duration",
		"durations are only for date arithmetic; use .days, as in duration.inDays(a, b).days")
}

func errBareDurationAt(pos Position) error {
	return unsupportedAt(pos, "returning or comparing a duration",
		"durations are only for date arithmetic; use .days, as in duration.inDays(a, b).days")
}

func analyzeDuration(invocation parsing.IOC_FunctionInvocationContext) (Expression, error) {
	arguments := invocation.AllOC_Expression()
	var members parsing.IOC_MapLiteralContext
	if len(arguments) == 1 && invocation.DISTINCT() == nil {
		if term, ok := singleExpressionAtom(arguments[0]); ok && len(term.propertyLookups) == 0 &&
			term.atom.OC_Literal() != nil {
			members = term.atom.OC_Literal().OC_MapLiteral()
		}
	}
	if members == nil {
		return nil, unsupportedf(invocation, "this duration()",
			"write the amounts as a map, as in duration({days: 30}) or duration({weeks: 1, hours: 12})")
	}
	value := Duration{Pos: positionOf(invocation)}
	seen := map[string]bool{}
	for i, key := range members.AllOC_PropertyKeyName() {
		unit := identifier(key.GetText())
		if calendarUnits[strings.ToLower(unit)] {
			return nil, unsupportedf(key, unit+" in a duration",
				"months and years differ in length, so a duration is only weeks, days, hours, minutes and seconds; "+
					"convert to days, as in duration({days: 30})")
		}
		if _, known := durationUnits[unit]; !known {
			return nil, unsupportedf(key, "the duration unit "+unit,
				"a duration takes weeks, days, hours, minutes and seconds, as in duration({days: 30})")
		}
		if seen[unit] {
			return nil, unsupportedf(key, "naming "+unit+" twice in a duration", "add the amounts together")
		}
		seen[unit] = true
		amount, err := analyzeDurationAmount(unit, members.OC_Expression(i))
		if err != nil {
			return nil, err
		}
		value.Amounts = append(value.Amounts, DurationAmount{Unit: unit, Amount: amount, Pos: positionOf(key)})
	}
	if len(value.Amounts) == 0 {
		return nil, unsupportedf(invocation, "an empty duration", "write the amounts, as in duration({days: 30})")
	}
	return value, nil
}

// analyzeDurationAmount reads what one unit of a duration is given: an integer
// written in the query, or a parameter.
func analyzeDurationAmount(unit string, ctx parsing.IOC_ExpressionContext) (Expression, error) {
	value, err := analyzeOperand(ctx)
	if err != nil {
		return nil, err
	}
	switch {
	case value.parameter != nil:
		return *value.parameter, nil
	case value.literal != nil && value.literal.Kind == LiteralInteger:
		if value.literal.Integer > maxDurationAmount || value.literal.Integer < -maxDurationAmount {
			return nil, unsupportedf(ctx, "a duration of "+unit+" this large",
				"an amount may be at most %d either way", int64(maxDurationAmount))
		}
		return *value.literal, nil
	case value.literal != nil && value.literal.Kind == LiteralFloat:
		return nil, unsupportedf(ctx, "a fractional amount in a duration",
			"an amount must be an integer, write {days: 1, hours: 12} for a day and a half")
	default:
		return nil, unsupportedf(ctx, "this amount in a duration",
			"an amount must be an integer written in the query or a parameter, as in duration({%s: 30})", unit)
	}
}

func analyzeDateDiff(invocation parsing.IOC_FunctionInvocationContext, readers caseReaders) (Expression, error) {
	arguments := invocation.AllOC_Expression()
	if len(arguments) != 2 || invocation.DISTINCT() != nil {
		return nil, unsupportedf(invocation, "this duration.inDays()",
			"write the two dates, as in duration.inDays(n.placed_at, n.delivered_at).days")
	}
	value := DateDiffDays{Pos: positionOf(invocation)}
	var err error
	if value.From, err = readers.value(arguments[0]); err != nil {
		return nil, err
	}
	if value.To, err = readers.value(arguments[1]); err != nil {
		return nil, err
	}
	return value, nil
}

// dateOperation reads left + duration and left - duration as a DateShift. It
// reports false when neither side is a duration. Whether the left side is a
// date is for the planner to say, once it knows what the properties hold.
func dateOperation(operator string, pos Position, left, right Expression) (Expression, bool, error) {
	leftDuration, leftIs := left.(Duration)
	rightDuration, rightIs := right.(Duration)
	switch {
	case !leftIs && !rightIs:
		return nil, false, nil
	case leftIs && rightIs:
		return nil, true, unsupportedAt(pos, "arithmetic between durations",
			"durations are only for date arithmetic; add them to a date, as in n.date + duration({days: 30})")
	case leftIs:
		return nil, true, unsupportedAt(leftDuration.Pos, "a duration before the date",
			"write the date first, as in n.date + duration({days: 30})")
	case operator != "+" && operator != "-":
		return nil, true, unsupportedAt(rightDuration.Pos, "a duration under "+operator,
			"a duration is only added to or subtracted from a date, as in n.date + duration({days: 30})")
	}
	if literal, ok := left.(Literal); ok && literal.Temporal == "" {
		return nil, true, unsupportedAt(literal.Pos, "a duration added to "+literal.describe(),
			"the date must be a date property, date('2026-08-13'), date($name) or date(), as in n.date + duration({days: 30})")
	}
	return DateShift{Date: left, Subtract: operator == "-", Duration: rightDuration, Pos: pos}, true, nil
}

// refuseBareDuration turns away a duration that nothing consumed.
func refuseBareDuration(value Expression) error {
	if duration, ok := value.(Duration); ok {
		return errBareDurationAt(duration.Pos)
	}
	return nil
}

// platformLocation is the time zone the current date is read in: the one the
// platform runs in, set by the TZ environment variable as it is for every
// other date the platform computes, and UTC when it is not set or is not a
// zone the process knows.
func platformLocation() *time.Location {
	location, err := queryLocation()
	if err != nil {
		return time.UTC
	}
	return location
}

// currentDateLayouts are how the current moment is written for date() and
// datetime(): whole seconds, with no zone, which is how every other date
// constant of a query is written.
const (
	currentDateLayout     = "2006-01-02"
	currentDatetimeLayout = "2006-01-02T15:04:05"
)

// currentDate resolves date() and datetime() with no argument to the start of
// the query, in the platform's time zone. The instant is read once per query,
// so every use of it in the query is the same one.
func (p *planner) currentDate(literal Literal) Literal {
	if !literal.Now {
		return literal
	}
	layout := currentDatetimeLayout
	if literal.Temporal == "date" {
		layout = currentDateLayout
	}
	literal.String = p.now.In(platformLocation()).Format(layout)
	literal.Now = false
	return literal
}

// dateLiteralKind says whether a date constant is a date or a datetime: by what
// it is written as, so that a datetime constant with no time is still one.
func dateLiteralKind(literal Literal) string {
	if literal.Temporal == "date" && plainDateOnly(literal.String) {
		return dateKindDate
	}
	return dateKindDatetime
}

func plainDateOnly(text string) bool {
	_, err := time.Parse("2006-01-02", strings.TrimSpace(text))
	return err == nil
}

// planDateOperand plans what stands where a date is wanted: a date or datetime
// property, date('...') and its kin, a date parameter, date() with no
// argument, or another date arithmetic. It says whether the value is a date or
// a datetime. prefix leads a refusal, so a caller can say which function took
// the value.
func (p *planner) planDateOperand(value Expression, prefix string) (PlanExpression, string, error) {
	switch node := value.(type) {
	case PropertyRef:
		table, column, err := p.resolveProperty(node)
		if err != nil {
			return nil, "", err
		}
		declared, known := p.dataPropertyType(table, node.Property)
		switch lowered := strings.ToLower(declared); {
		case !known:
			return nil, "", planErrorf(node.Pos,
				"%s%s has no declared type; give the property a date or datetime type to do date arithmetic on it", prefix, node)
		case lowered == "date":
			return PlanValueColumn{Table: table, Column: column, Property: node.Property}, dateKindDate, nil
		case isIn(calendarTypes, lowered):
			return PlanValueColumn{Table: table, Column: column, Property: node.Property}, dateKindDatetime, nil
		default:
			return nil, "", planErrorf(node.Pos, "%s%s is %s, which is not a date; date arithmetic takes a date, datetime or timestamp property",
				prefix, node, declared)
		}
	case Literal:
		if node.Temporal == "" {
			return nil, "", planErrorf(node.Pos, "%s%s is not a date; write it as date('2026-08-13')", prefix, node.describe())
		}
		literal, err := p.resolveTemporalLiteral(node)
		if err != nil {
			return nil, "", err
		}
		return p.planDateConstant(literal, "$.query", prefix)
	case ParameterRef:
		if node.Temporal == "" {
			return nil, "", planErrorf(node.Pos, "%sparameter %q is not marked as a date; write date($%s)", prefix, node.Name, node.Name)
		}
		literal, err := p.resolveValue(Operand{Parameter: &node}, node.Pos)
		if err != nil {
			return nil, "", err
		}
		return p.planDateConstant(literal, parameterInputPointer(node.Name), prefix)
	case DateShift:
		return p.planDateShift(node)
	default:
		return nil, "", planErrorf(value.expressionPosition(),
			"%sa date is a date or datetime property, date('2026-08-13'), date($name), date() or a date plus a duration", prefix)
	}
}

// planDateConstant plans a date written in the query or passed in. A constant
// with a fraction of a second is refused: SQL rounds it where the executor
// would keep it.
func (p *planner) planDateConstant(literal Literal, pointer, prefix string) (PlanExpression, string, error) {
	parsed, ok := comparisonTime(literal.String, notCalendar, time.UTC)
	if !ok {
		return nil, "", planErrorf(literal.Pos, "%s%q is not a date; write it as 2026-08-13 or 2026-08-13T09:30:00", prefix, literal.String)
	}
	if parsed.Nanosecond() != 0 {
		return nil, "", planErrorf(literal.Pos, "%s%q has a fraction of a second; write the time to the second", prefix, literal.String)
	}
	return PlanValueLiteral{Value: literal, InputPointer: pointer}, dateLiteralKind(literal), nil
}

// planDateShift plans a date plus or minus a duration.
func (p *planner) planDateShift(node DateShift) (PlanExpression, string, error) {
	date, operand, err := p.planDateOperand(node.Date, "")
	if err != nil {
		return nil, "", err
	}
	planned := PlanDateShift{Arguments: []PlanExpression{date}, Subtract: node.Subtract, Operand: operand}
	var seconds int64
	for _, amount := range node.Duration.Amounts {
		value, pointer, err := p.durationAmount(amount)
		if err != nil {
			return nil, "", err
		}
		unit := durationUnits[amount.Unit]
		if unit.subDay {
			planned.TimeOfDay = true
		}
		seconds += value * unit.seconds
		planned.Arguments = append(planned.Arguments,
			PlanValueLiteral{Value: Literal{Kind: LiteralInteger, Integer: value, Pos: amount.Pos}, InputPointer: pointer})
	}
	planned.Days = seconds / 86400
	planned.Seconds = seconds % 86400
	planned.Result = operand
	if planned.TimeOfDay {
		planned.Result = dateKindDatetime
	}
	return planned, planned.Result, nil
}

// durationAmount reads the integer an amount stands for.
func (p *planner) durationAmount(amount DurationAmount) (int64, string, error) {
	switch node := amount.Amount.(type) {
	case Literal:
		return node.Integer, "$.query", nil
	case ParameterRef:
		literal, err := p.resolveValue(Operand{Parameter: &node}, node.Pos)
		if err != nil {
			return 0, "", err
		}
		if literal.Kind != LiteralInteger {
			return 0, "", planErrorf(node.Pos,
				"parameter %q is a duration amount, which must be an integer, write {days: 1, hours: 12} for a day and a half; got %s",
				node.Name, literal.describe())
		}
		if literal.Integer > maxDurationAmount || literal.Integer < -maxDurationAmount {
			return 0, "", planErrorf(node.Pos, "parameter %q is a duration of %s this large; an amount may be at most %d either way",
				node.Name, amount.Unit, int64(maxDurationAmount))
		}
		return literal.Integer, parameterInputPointer(node.Name), nil
	default:
		return 0, "", planErrorf(amount.Pos, "a duration amount must be an integer")
	}
}

// planDateDiff plans duration.inDays(from, to).days, an integer.
func (p *planner) planDateDiff(node DateDiffDays) (PlanExpression, numberKind, error) {
	const prefix = "duration.inDays(): both arguments must be dates; "
	from, fromKind, err := p.planDateOperand(node.From, prefix)
	if err != nil {
		return nil, kindUnknown, err
	}
	to, toKind, err := p.planDateOperand(node.To, prefix)
	if err != nil {
		return nil, kindUnknown, err
	}
	return PlanDateDiff{Arguments: []PlanExpression{from, to}, FromKind: fromKind, ToKind: toKind}, kindInteger, nil
}

// planDateComparison plans a comparison with a date arithmetic on a side. The
// sides have to be dates: a date property, a date constant or another
// arithmetic. MySQL would compare a date with a number or an arbitrary string
// by converting it, which Cypher never does.
func (p *planner) planDateComparison(node ExpressionComparison) (PlanPredicate, error) {
	sides := [2]Expression{node.Left, node.Right}
	var planned [2]PlanExpression
	for i, side := range sides {
		switch value := side.(type) {
		case Literal:
			if value.Temporal == "" {
				return nil, planErrorf(value.Pos, "comparing a date with %s; write the date as date('2026-08-13')", value.describe())
			}
		case ParameterRef:
			if value.Temporal == "" {
				return nil, planErrorf(value.Pos, "parameter %q is compared with a date; write date($%s)", value.Name, value.Name)
			}
		}
		date, _, err := p.planDateOperand(side, "comparing a date: ")
		if err != nil {
			return nil, err
		}
		planned[i] = date
	}
	return PlanExpressionComparison{Left: planned[0], Operator: node.Operator, Right: planned[1]}, nil
}

// isDateArithmetic reports whether a value is a DateShift, which makes the
// comparison it stands in one between dates.
func isDateArithmetic(value Expression) bool {
	_, ok := value.(DateShift)
	return ok
}

// dateShiftSQL writes date arithmetic in the MySQL dialect for Vega to translate.
// A constant is cast so that MySQL date arithmetic receives a temporal value.
func (g *generator) dateShiftSQL(node PlanDateShift) string {
	if g.dialect != DialectMySQL {
		g.fail(fmt.Errorf("date arithmetic is only generated in the MySQL dialect"))
		return ""
	}
	date := g.dateOperandSQL(node.Arguments[0], node.Operand)
	function := "DATE_ADD"
	if node.Subtract {
		function = "DATE_SUB"
	}
	if node.TimeOfDay {
		return fmt.Sprintf("%s(%s, INTERVAL %d SECOND)", function, date, node.Days*86400+node.Seconds)
	}
	return fmt.Sprintf("%s(%s, INTERVAL %d DAY)", function, date, node.Days)
}

func (g *generator) dateDiffSQL(node PlanDateDiff) string {
	if g.dialect != DialectMySQL {
		g.fail(fmt.Errorf("date arithmetic is only generated in the MySQL dialect"))
		return ""
	}
	return fmt.Sprintf("TIMESTAMPDIFF(DAY, %s, %s)",
		g.dateOperandSQL(node.Arguments[0], node.FromKind), g.dateOperandSQL(node.Arguments[1], node.ToKind))
}

func (g *generator) dateOperandSQL(value PlanExpression, kind string) string {
	constant, ok := value.(PlanValueLiteral)
	if !ok {
		return g.expression(value)
	}
	parsed, ok := comparisonTime(constant.Value.String, notCalendar, time.UTC)
	if !ok {
		g.fail(fmt.Errorf("cannot generate %q as a date", constant.Value.String))
		return ""
	}
	if kind == dateKindDate {
		return "CAST('" + parsed.Format(time.DateOnly) + "' AS DATE)"
	}
	return "CAST('" + parsed.Format(time.DateTime) + "' AS DATETIME)"
}

// formatDate writes a date the way the executor returns one: a date as
// 2026-08-13 and a datetime as 2026-08-13T09:30:00, with a fraction of a
// second only when it has one.
func formatDate(t time.Time, kind string) string {
	if kind == dateKindDate {
		return t.Format("2006-01-02")
	}
	return t.Format("2006-01-02T15:04:05.999999999")
}

// shiftDate moves a wall-clock time by days and seconds. The result is nil
// when it falls outside the years 1 to 9999, as MySQL gives NULL beyond its
// range.
func shiftDate(t time.Time, days, seconds int64) (time.Time, bool) {
	// Whole days are added to the calendar date and the rest as a duration,
	// which cannot overflow: the rest is less than a day for any amount a
	// query may write.
	moved := t.AddDate(0, 0, int(days)).Add(time.Duration(seconds) * time.Second)
	if moved.Year() < 1 || moved.Year() > 9999 {
		return time.Time{}, false
	}
	return moved, true
}

// wholeDaysBetween is the number of whole days from a to b, dropping a part of
// a day, which truncates toward zero as TIMESTAMPDIFF does.
func wholeDaysBetween(a, b time.Time) int64 {
	seconds := b.Unix() - a.Unix()
	nanos := int64(b.Nanosecond()) - int64(a.Nanosecond())
	switch {
	case seconds > 0 && nanos < 0:
		seconds--
	case seconds < 0 && nanos > 0:
		seconds++
	}
	return seconds / 86400
}

// evaluateDateShift computes a PlanDateShift over a row. A null date, or one
// that is not a date, gives null.
func evaluateDateShift(node PlanDateShift, s scope) (any, error) {
	value, err := evaluateExpression(node.Arguments[0], s)
	if err != nil || value == nil {
		return nil, err
	}
	location, err := s.dates.serverLocation()
	if err != nil {
		return nil, err
	}
	t, ok := comparisonTime(value, arithmeticCalendarKind(node.Operand), location)
	if !ok {
		return nil, nil
	}
	days, seconds := node.Days, node.Seconds
	if node.Subtract {
		days, seconds = -days, -seconds
	}
	moved, ok := shiftDate(t, days, seconds)
	if !ok {
		return nil, nil
	}
	return formatDate(moved, node.Result), nil
}

// evaluateDateDiff computes a PlanDateDiff over a row.
func evaluateDateDiff(node PlanDateDiff, s scope) (any, error) {
	location, err := s.dates.serverLocation()
	if err != nil {
		return nil, err
	}
	kinds := [2]calendarKind{arithmeticCalendarKind(node.FromKind), arithmeticCalendarKind(node.ToKind)}
	var times [2]time.Time
	for i, argument := range node.Arguments {
		value, err := evaluateExpression(argument, s)
		if err != nil || value == nil {
			return nil, err
		}
		t, ok := comparisonTime(value, kinds[i], location)
		if !ok {
			return nil, nil
		}
		times[i] = t
	}
	return number{integer: true, i: wholeDaysBetween(times[0], times[1])}.value(), nil
}
