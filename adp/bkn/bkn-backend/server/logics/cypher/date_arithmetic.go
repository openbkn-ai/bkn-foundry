// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"fmt"
	"strconv"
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
// RETURN, ORDER BY, the sides of a comparison and min, max and count take
// both. Both execution paths give the same answer, so neither sets
// Plan.SQLOnly: the bind-join executor computes over the rows it read, and
// the SQL path does without the date functions vega-backend's compiler does
// not take, which are all those that move a date or subtract one from
// another:
//
//   - A shifted date is read as the date it starts from, and moved once the
//     rows are back. Moving every date by the same amount changes neither
//     their order nor which are equal, so sorting, grouping, min and max are
//     the same before and after.
//   - A shift compared with a constant moves the constant the other way.
//   - Days between two dates are counted from their year, month and day.
//
// A duration is not a value of its own. It is written only to the right of
// + or - on a date, and is never returned, compared or stored; what comes out
// of the difference of two dates is an integer number of days, read with
// .days. Months and years are refused: they differ in length, and Cypher,
// MySQL and the other databases behind Vega do not agree on what adding one
// to the 31st gives.

// maxDurationAmount bounds each amount of a duration, and maxShiftSeconds
// what a date is moved by in all, which is as long as the calendar. They keep
// every count of microseconds between two dates inside 64 bits.
const (
	maxDurationAmount = 100_000_000
	maxShiftSeconds   = 10_000 * 366 * secondsPerDay
	secondsPerDay     = 86_400
	microsPerSecond   = 1_000_000
)

// durationUnits are the units a duration may be written in, with how many
// seconds each is and whether it is shorter than a day.
var durationUnits = map[string]struct {
	seconds int64
	subDay  bool
}{
	"weeks":   {7 * secondsPerDay, false},
	"days":    {secondsPerDay, false},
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
// column and every constant it reads. Seconds is what the date is moved by,
// negative for an earlier one. Result is "date" or "datetime": a duration that
// names hours, minutes or seconds turns a date into a datetime.
type PlanDateShift struct {
	Arguments []PlanExpression
	Seconds   int64
	Result    string
}

func (PlanDateShift) planExpression() {}

// PlanDateDiff is a DateDiffDays once planned: the days from the first
// argument to the second.
type PlanDateDiff struct {
	Arguments []PlanExpression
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

// unshifted takes a date apart into what the database holds, a column, a
// constant or the least or greatest of a column, and how many seconds it is
// moved by. Any other value is itself, moved by none.
func unshifted(value PlanExpression) (PlanExpression, int64) {
	switch node := value.(type) {
	case PlanDateShift:
		base, seconds := unshifted(node.Arguments[0])
		return base, seconds + node.Seconds
	case PlanAggregate:
		if node.Argument != nil && (node.Function == "MIN" || node.Function == "MAX") {
			base, seconds := unshifted(node.Argument)
			node.Argument = base
			return node, seconds
		}
	}
	return value, 0
}

// shiftsDate reports whether a value is a date some shift moves.
func shiftsDate(value PlanExpression) bool {
	_, seconds := unshifted(value)
	return seconds != 0
}

// dateKindOf is whether a date read by date arithmetic is a date or a datetime.
func dateKindOf(value PlanExpression) string {
	switch node := value.(type) {
	case PlanDateShift:
		return node.Result
	case PlanValueColumn:
		return node.DateKind
	case PlanValueLiteral:
		return dateLiteralKind(node.Value)
	case PlanAggregate:
		return dateKindOf(node.Argument)
	default:
		return ""
	}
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
	lookups []parsing.IOC_PropertyLookupContext, readers caseReaders) (Expression, bool, error) {

	kind := durationAtom(atom)
	if kind == "" {
		return nil, false, nil
	}
	invocation := atom.OC_FunctionInvocation()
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

// dateParts are the parts of a date a query may read, as in n.placed_at.year,
// with the function each is in SQL. A read one is a ScalarFunction of the name.
var dateParts = map[string]string{"year": "YEAR", "month": "MONTH", "day": "DAY"}

// datePart is the part of a date a property lookup would name, or "".
func datePart(lookup parsing.IOC_PropertyLookupContext) string {
	name := identifier(lookup.OC_PropertyKeyName().GetText())
	if dateParts[name] == "" {
		return ""
	}
	return name
}

// datePartRead is the part of a date the last lookup of a term reads, or "".
// A single lookup on a name is a property of a node, which may be called year.
func datePartRead(atom parsing.IOC_AtomContext, lookups []parsing.IOC_PropertyLookupContext) string {
	if len(lookups) == 0 || (len(lookups) == 1 && atom.OC_Variable() != nil) {
		return ""
	}
	return datePart(lookups[len(lookups)-1])
}

func isDatePart(value Expression) bool {
	function, ok := value.(ScalarFunction)
	return ok && dateParts[function.Name] != "" && !containsAggregate(function)
}

// analyzeDatePartPredicate reads IN or IS NULL over a part of a date.
func analyzeDatePartPredicate(ctx parsing.IOC_StringListNullPredicateExpressionContext, part Expression) (Predicate, error) {
	if len(ctx.AllOC_NullPredicateExpression()) == 1 {
		return nil, unsupportedf(ctx, "IS NULL over a part of a date", "test the date itself, as in n.placed_at IS NULL")
	}
	list := ctx.OC_ListPredicateExpression(0)
	values, parameter, err := analyzeListOperands(list.OC_AddOrSubtractExpression())
	switch {
	case err != nil:
		return nil, err
	case parameter != nil:
		return nil, listParameterError(list)
	}
	return equalsAny(part, values, positionOf(ctx)), nil
}

// planDatePart plans the year, month or day of a date, an integer. That of a
// constant is worked out here, since databases do not agree on reading a part
// of a date written as text.
func (p *planner) planDatePart(node ScalarFunction) (PlanExpression, numberKind, error) {
	date, err := p.planDateOperand(node.Arguments[0], "."+node.Name+" is a part of a date; ")
	if err != nil {
		return nil, kindUnknown, err
	}
	if _, shifted := date.(PlanDateShift); shifted || shiftsDate(date) {
		return nil, kindUnknown, errShiftInsideValue(node.Pos)
	}
	if constant, ok := date.(PlanValueLiteral); ok {
		at, _ := comparisonTime(constant.Value.String, notCalendar, time.UTC)
		constant.Value = Literal{Kind: LiteralInteger, Integer: partOfDate(node.Name, at), Pos: node.Pos}
		return constant, kindInteger, nil
	}
	return PlanScalarFunction{Name: node.Name, Arguments: []PlanExpression{date}}, kindInteger, nil
}

func partOfDate(part string, at time.Time) int64 {
	switch part {
	case "year":
		return int64(at.Year())
	case "month":
		return int64(at.Month())
	default:
		return int64(at.Day())
	}
}

// errShiftInsideValue refuses a shifted date inside another value. SQL reads
// the date a shift starts from and the shift is applied to the result, which it
// cannot be to a part of a value.
func errShiftInsideValue(pos Position) error {
	return planErrorf(pos, "a date plus or minus a duration cannot stand inside CASE, coalesce or another function; "+
		"return it as a column of its own, or compare it in a condition")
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
// property, the least or greatest of one, date('...') and its kin, a date
// parameter, date() with no argument, or another date arithmetic. prefix leads
// a refusal, so a caller can say which function took the value.
func (p *planner) planDateOperand(value Expression, prefix string) (PlanExpression, error) {
	switch node := value.(type) {
	case PropertyRef:
		table, column, err := p.resolveProperty(node)
		if err != nil {
			return nil, err
		}
		planned := PlanValueColumn{Table: table, Column: column, Property: node.Property, DateKind: dateKindDatetime}
		declared, known := p.dataPropertyType(table, node.Property)
		switch lowered := strings.ToLower(declared); {
		case !known:
			return nil, planErrorf(node.Pos,
				"%s%s has no declared type; give the property a date or datetime type to do date arithmetic on it", prefix, node)
		case lowered == "date":
			planned.DateKind = dateKindDate
		case !isIn(calendarTypes, lowered):
			return nil, planErrorf(node.Pos, "%s%s is %s, which is not a date; date arithmetic takes a date, datetime or timestamp property",
				prefix, node, declared)
		}
		return planned, nil
	case Aggregate:
		if node.Function != "MIN" && node.Function != "MAX" {
			return nil, planErrorf(node.Pos, "%s%s is not a date; only min and max of a date are", prefix, node)
		}
		over := node.Argument
		if node.Property != nil {
			over = *node.Property
		}
		argument, err := p.planDateOperand(over, prefix)
		if err != nil {
			return nil, err
		}
		return PlanAggregate{Function: node.Function, Argument: argument}, nil
	case Literal:
		if node.Temporal == "" {
			return nil, planErrorf(node.Pos, "%s%s is not a date; write it as date('2026-08-13')", prefix, node.describe())
		}
		literal, err := p.resolveTemporalLiteral(node)
		if err != nil {
			return nil, err
		}
		return p.planDateConstant(literal, "$.query", prefix)
	case ParameterRef:
		if node.Temporal == "" {
			return nil, planErrorf(node.Pos, "%sparameter %q is not marked as a date; write date($%s)", prefix, node.Name, node.Name)
		}
		literal, err := p.resolveValue(Operand{Parameter: &node}, node.Pos)
		if err != nil {
			return nil, err
		}
		return p.planDateConstant(literal, parameterInputPointer(node.Name), prefix)
	case DateShift:
		return p.planDateShift(node)
	default:
		return nil, planErrorf(value.expressionPosition(),
			"%sa date is a date or datetime property, date('2026-08-13'), date($name), date() or a date plus a duration", prefix)
	}
}

// planDateConstant plans a date written in the query or passed in. A constant
// with a fraction of a second is refused: SQL rounds it where the executor
// would keep it.
func (p *planner) planDateConstant(literal Literal, pointer, prefix string) (PlanExpression, error) {
	parsed, ok := comparisonTime(literal.String, notCalendar, time.UTC)
	if !ok {
		return nil, planErrorf(literal.Pos, "%s%q is not a date; write it as 2026-08-13 or 2026-08-13T09:30:00", prefix, literal.String)
	}
	if parsed.Nanosecond() != 0 {
		return nil, planErrorf(literal.Pos, "%s%q has a fraction of a second; write the time to the second", prefix, literal.String)
	}
	return PlanValueLiteral{Value: literal, InputPointer: pointer}, nil
}

// planDateShift plans a date plus or minus a duration.
func (p *planner) planDateShift(node DateShift) (PlanExpression, error) {
	date, err := p.planDateOperand(node.Date, "")
	if err != nil {
		return nil, err
	}
	planned := PlanDateShift{Arguments: []PlanExpression{date}, Result: dateKindOf(date)}
	for _, amount := range node.Duration.Amounts {
		value, pointer, err := p.durationAmount(amount)
		if err != nil {
			return nil, err
		}
		unit := durationUnits[amount.Unit]
		if unit.subDay {
			planned.Result = dateKindDatetime
		}
		planned.Seconds += value * unit.seconds
		planned.Arguments = append(planned.Arguments,
			PlanValueLiteral{Value: Literal{Kind: LiteralInteger, Integer: value, Pos: amount.Pos}, InputPointer: pointer})
	}
	if node.Subtract {
		planned.Seconds = -planned.Seconds
	}
	if _, seconds := unshifted(planned); seconds > maxShiftSeconds || seconds < -maxShiftSeconds {
		return nil, planErrorf(node.Pos, "this moves a date by more than 10000 years, which no date can be moved by")
	}
	return planned, nil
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
	from, err := p.planDateOperand(node.From, prefix)
	if err != nil {
		return nil, kindUnknown, err
	}
	to, err := p.planDateOperand(node.To, prefix)
	if err != nil {
		return nil, kindUnknown, err
	}
	return PlanDateDiff{Arguments: []PlanExpression{from, to}}, kindInteger, nil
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
		date, err := p.planDateOperand(side, "comparing a date: ")
		if err != nil {
			return nil, err
		}
		planned[i] = date
	}
	return PlanExpressionComparison{Left: planned[0], Operator: node.Operator, Right: planned[1]}, nil
}

// splitDateShift takes a date apart as unshifted does, before planning: the
// value it starts from, and what moves another value the same way.
func splitDateShift(value Expression) (Expression, func(Expression) Expression) {
	switch node := value.(type) {
	case DateShift:
		base, shift := splitDateShift(node.Date)
		return base, func(date Expression) Expression {
			node.Date = shift(date)
			return node
		}
	case Aggregate:
		if isDateArithmetic(node) {
			base, shift := splitDateShift(node.Argument)
			node.Argument = nil
			if property, ok := base.(PropertyRef); ok {
				node.Property = &property
			} else {
				node.Argument = base
			}
			return node, shift
		}
	}
	return value, func(same Expression) Expression { return same }
}

// isDateArithmetic reports whether a value is a DateShift, or the least or
// greatest of one, which makes the comparison it stands in one between dates.
func isDateArithmetic(value Expression) bool {
	if aggregate, ok := value.(Aggregate); ok && (aggregate.Function == "MIN" || aggregate.Function == "MAX") {
		value = aggregate.Argument
	}
	_, ok := value.(DateShift)
	return ok
}

// mirrored is each comparison with its sides exchanged.
var mirrored = map[string]string{"=": "=", "<>": "<>", "<": ">", "<=": ">=", ">": "<", ">=": "<="}

// comparisonSQL writes a comparison of two values. Where a side is a shifted
// date, the shift goes to the other side: into a constant, or, between two
// dates the database holds, into what the time between them is compared with.
func (g *generator) comparisonSQL(node PlanExpressionComparison) string {
	left, leftSeconds := unshifted(node.Left)
	right, rightSeconds := unshifted(node.Right)
	operator, seconds := node.Operator, rightSeconds-leftSeconds
	if seconds == 0 {
		return g.expression(left) + " " + operator + " " + g.expression(right)
	}
	if _, constant := left.(PlanValueLiteral); constant {
		left, right, operator, seconds = right, left, mirrored[operator], -seconds
	}
	if constant, ok := right.(PlanValueLiteral); ok {
		return g.movedConstantSQL(left, operator, constant, seconds)
	}
	if days, whole := wholeDays(left, right, seconds); whole {
		return fmt.Sprintf("%s - %s %s %d", g.dayNumberSQL(left), g.dayNumberSQL(right), operator, days)
	}
	return fmt.Sprintf("%s %s %d", g.elapsedSQL(right, left, 0), operator, seconds*microsPerSecond)
}

// insideDay is what comparing the start of a day with a time inside a day
// comes to when it is written with that day: after the time means after the
// day, and before it means up to the day.
var insideDay = map[string]string{">": ">", ">=": ">", "<": "<=", "<=": "<="}

// movedConstantSQL compares a date the database holds with a constant moved
// by a shift, keeping the date on its own so an index over it still serves.
func (g *generator) movedConstantSQL(date PlanExpression, operator string, constant PlanValueLiteral, seconds int64) string {
	written := g.expression(date)
	moved := shiftDate(g.constantDate(constant), seconds)
	layout, asked := time.DateOnly, operator
	if dateKindOf(date) == dateKindDatetime {
		layout = wholeDateTimeLayout
	} else if moved.Hour() != 0 || moved.Minute() != 0 || moved.Second() != 0 {
		operator = insideDay[operator]
	}
	if writableDate(moved) && operator != "" {
		return written + " " + operator + " '" + moved.Format(layout) + "'"
	}
	// The answer is the same for every date: one is never equal to a time
	// inside a day, and they are all on one side of a year past the calendar.
	// Comparing the date with itself still gives null for a null one.
	order := 1
	if moved.Year() > 9999 {
		order = -1
	}
	if result, _ := orderTruth(order, asked); result == truthTrue {
		return written + " = " + written
	}
	return written + " <> " + written
}

// constantDate is the wall-clock time a date constant stands for.
func (g *generator) constantDate(constant PlanValueLiteral) time.Time {
	at, ok := comparisonTime(constant.Value.String, notCalendar, time.UTC)
	if !ok {
		g.fail(fmt.Errorf("cannot generate %q as a date", constant.Value.String))
	}
	return at
}

// wholeDays reports whether the time between two dates moved by seconds can be
// counted in days, and how many days the shift is.
func wholeDays(from, to PlanExpression, seconds int64) (int64, bool) {
	return seconds / secondsPerDay, seconds%secondsPerDay == 0 &&
		dateKindOf(from) == dateKindDate && dateKindOf(to) == dateKindDate
}

// dateDiffSQL writes the whole days between two dates. With times of day they
// are the microseconds between them less what is left over a whole number of
// days: dividing first would round, and round up in some databases.
func (g *generator) dateDiffSQL(node PlanDateDiff) string {
	from, fromSeconds := unshifted(node.Arguments[0])
	to, toSeconds := unshifted(node.Arguments[1])
	seconds := toSeconds - fromSeconds
	if days, whole := wholeDays(from, to, seconds); whole {
		return fmt.Sprintf("CAST(%s - %s%s AS SIGNED)", g.dayNumberSQL(to), g.dayNumberSQL(from), signedTerm(days))
	}
	elapsed := g.elapsedSQL(from, to, seconds)
	const day = secondsPerDay * microsPerSecond
	return fmt.Sprintf("CAST((%s - (%s) %% %d) / %d AS SIGNED)", elapsed, elapsed, day, day)
}

// elapsedSQL writes the microseconds from one date to another moved by seconds.
func (g *generator) elapsedSQL(from, to PlanExpression, seconds int64) string {
	written := fmt.Sprintf("(%s - %s) * %d", g.dayNumberSQL(to), g.dayNumberSQL(from), secondsPerDay*microsPerSecond)
	if dateKindOf(to) == dateKindDatetime {
		written += " + " + g.timeOfDaySQL(to)
	}
	if dateKindOf(from) == dateKindDatetime {
		written += " - " + g.timeOfDaySQL(from)
	}
	return written + signedTerm(seconds*microsPerSecond)
}

func signedTerm(value int64) string {
	switch {
	case value > 0:
		return fmt.Sprintf(" + %d", value)
	case value < 0:
		return fmt.Sprintf(" - %d", -value)
	default:
		return ""
	}
}

// epochDayNumber is the day number of 1970-01-01.
const epochDayNumber = 719_469

// dayNumberSQL writes how many days a date is after the first of March of the
// year 0. The months are counted from March, which puts a leap day at the end
// of its year; 365 days a year and the leap years so far then give the days
// before the year, and (153 * month + 2) / 5 those before the month.
func (g *generator) dayNumberSQL(date PlanExpression) string {
	if constant, ok := date.(PlanValueLiteral); ok {
		return strconv.FormatInt(g.constantDate(constant).Truncate(24*time.Hour).Unix()/secondsPerDay+epochDayNumber, 10)
	}
	if g.dialect != DialectMySQL {
		g.fail(fmt.Errorf("date arithmetic is only generated in the MySQL dialect"))
		return ""
	}
	written := g.expression(date)
	months := fmt.Sprintf("(YEAR(%[1]s) * 12 + MONTH(%[1]s) - 3)", written)
	return fmt.Sprintf("(365 * FLOOR(%[1]s / 12) + FLOOR(%[1]s / 48) - FLOOR(%[1]s / 1200) + FLOOR(%[1]s / 4800)"+
		" + FLOOR((153 * ((MONTH(%[2]s) + 9) %% 12) + 2) / 5) + DAY(%[2]s))", months, written)
}

// timeOfDaySQL writes how many microseconds into its day a datetime is.
func (g *generator) timeOfDaySQL(date PlanExpression) string {
	if constant, ok := date.(PlanValueLiteral); ok {
		at := g.constantDate(constant)
		return strconv.FormatInt(at.Sub(at.Truncate(24*time.Hour)).Microseconds(), 10)
	}
	written := g.expression(date)
	return fmt.Sprintf("((HOUR(%[1]s) * 3600 + MINUTE(%[1]s) * 60 + SECOND(%[1]s)) * %[2]d + CAST(DATE_FORMAT(%[1]s, '%%f') AS SIGNED))",
		written, microsPerSecond)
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

// shiftDate moves a wall-clock time by seconds. Whole days are added to the
// calendar date, since a time.Duration holds no more than 292 years.
func shiftDate(t time.Time, seconds int64) time.Time {
	return t.AddDate(0, 0, int(seconds/secondsPerDay)).Add(time.Duration(seconds%secondsPerDay) * time.Second)
}

// writableDate reports whether a date is in the years databases write, 1 to
// 9999. A shift past them gives null.
func writableDate(t time.Time) bool { return t.Year() >= 1 && t.Year() <= 9999 }

// returnedDateLayouts are the forms data sources return a date in.
var returnedDateLayouts = []string{time.DateOnly, time.RFC3339Nano, plainDateTimeLayout,
	"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05.999999999Z07:00"}

// moveReturnedDate moves a date the data source returned and writes it in the
// form it came in. What is not a date gives null, as the executor does.
func moveReturnedDate(value any, seconds int64, kind string) any {
	text, _ := value.(string)
	for _, layout := range returnedDateLayouts {
		at, err := time.Parse(layout, text)
		if err != nil {
			continue
		}
		if at = shiftDate(at, seconds); !writableDate(at) {
			return nil
		}
		if layout == time.DateOnly && kind == dateKindDatetime {
			layout = wholeDateTimeLayout
		}
		return at.Format(layout)
	}
	return nil
}

// wholeDaysBetween is the number of whole days from a to b, dropping a part of
// a day, which truncates toward zero.
func wholeDaysBetween(a, b time.Time) int64 {
	seconds := b.Unix() - a.Unix()
	nanos := int64(b.Nanosecond()) - int64(a.Nanosecond())
	switch {
	case seconds > 0 && nanos < 0:
		seconds--
	case seconds < 0 && nanos > 0:
		seconds++
	}
	return seconds / secondsPerDay
}

// evaluateDate computes a date over a row, a shift past the years databases
// write included: compared or counted from, it is still after the others. It
// reports false for null and for what is not a date.
func evaluateDate(value PlanExpression, s scope) (time.Time, bool, error) {
	base, seconds := unshifted(value)
	read, err := evaluateExpression(base, s)
	if err != nil || read == nil {
		return time.Time{}, false, err
	}
	location, err := s.dates.serverLocation()
	if err != nil {
		return time.Time{}, false, err
	}
	at, ok := comparisonTime(read, arithmeticCalendarKind(dateKindOf(base)), location)
	return shiftDate(at, seconds), ok, nil
}

// evaluateDateShift computes a PlanDateShift over a row.
func evaluateDateShift(node PlanDateShift, s scope) (any, error) {
	at, ok, err := evaluateDate(node, s)
	if err != nil || !ok || !writableDate(at) {
		return nil, err
	}
	return formatDate(at, node.Result), nil
}

// evaluateDateDiff computes a PlanDateDiff over a row.
func evaluateDateDiff(node PlanDateDiff, s scope) (any, error) {
	from, fromOK, err := evaluateDate(node.Arguments[0], s)
	if err != nil {
		return nil, err
	}
	to, toOK, err := evaluateDate(node.Arguments[1], s)
	if err != nil || !fromOK || !toOK {
		return nil, err
	}
	return number{integer: true, i: wholeDaysBetween(from, to)}.value(), nil
}

// evaluateDatePart computes the year, month or day of a date over a row.
func evaluateDatePart(node PlanScalarFunction, s scope) (any, error) {
	at, ok, err := evaluateDate(node.Arguments[0], s)
	if err != nil || !ok {
		return nil, err
	}
	return number{integer: true, i: partOfDate(node.Name, at)}.value(), nil
}

// evaluateDateComparison compares two dates, one of them shifted, over a row.
func evaluateDateComparison(node PlanExpressionComparison, s scope) (truth, error) {
	left, leftOK, err := evaluateDate(node.Left, s)
	if err != nil {
		return truthUnknown, err
	}
	right, rightOK, err := evaluateDate(node.Right, s)
	if err != nil || !leftOK || !rightOK {
		return truthUnknown, err
	}
	return orderTruth(left.Compare(right), node.Operator)
}
