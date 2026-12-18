// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const wholeDateTimeLayout = "2006-01-02T15:04:05"
const plainDateTimeLayout = wholeDateTimeLayout + ".999999999"
const queryDateFormats = "YYYY-MM-DD, YYYY-MM-DDTHH:mm:ss[.fraction][Z or ±HH:mm], or integer Unix milliseconds, with at most 9 fractional digits"

var temporalTextPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}([T ][0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])?)?$`)

type temporalFormatError struct {
	detail string
}

func (e *temporalFormatError) Error() string { return e.detail }

func dateFormatErrorf(pos Position, format string, args ...any) error {
	return &PlanError{Pos: pos, Err: &temporalFormatError{detail: fmt.Sprintf(format, args...)}}
}

// queryLocation follows the same TZ setting as Vega's ServerTimeZone.
func queryLocation() (*time.Location, error) {
	zone := strings.TrimSpace(os.Getenv("TZ"))
	if zone == "" {
		return time.UTC, nil
	}
	return time.LoadLocation(zone)
}

// queryDateText validates a standard calendar input without reformatting the
// fraction. The one accepted separator variant is normalized before SQL.
func queryDateText(text string) (string, string, bool) {
	text = strings.TrimSpace(text)
	if !temporalTextPattern.MatchString(text) || strings.HasPrefix(text, "0000-") {
		return "", "", false
	}
	if len(text) == len(time.DateOnly) {
		return text, time.DateOnly, true
	}
	text = strings.Replace(text, " ", "T", 1)
	if strings.ContainsAny(text[len(time.DateTime):], "Z+-") {
		return text, time.RFC3339Nano, true
	}
	return text, plainDateTimeLayout, true
}

func normalizeQueryDate(value Literal) (string, bool) {
	location, err := queryLocation()
	if err != nil {
		// The executor reports an invalid deployment time zone separately.
		location = time.UTC
	}
	switch value.Kind {
	case LiteralInteger:
		return formatQueryInstant(time.UnixMilli(value.Integer), location, wholeDateTimeLayout+".000")
	case LiteralString:
		text, layout, ok := queryDateText(value.String)
		if !ok {
			return "", false
		}
		if layout == time.DateOnly {
			_, err := time.Parse(layout, text)
			return text, err == nil
		}
		if layout == time.RFC3339Nano {
			instant, err := time.Parse(layout, text)
			if err != nil {
				return "", false
			}
			// Changing the offset only changes whole seconds. Keep the fractional
			// digits as written, including trailing zeros.
			suffix := text[len(wholeDateTimeLayout):]
			fraction := suffix[:strings.IndexAny(suffix, "Z+-")]
			wall, valid := formatQueryInstant(instant, location, wholeDateTimeLayout)
			return wall + fraction, valid
		}
		local, err := time.ParseInLocation(layout, text, location)
		if err != nil {
			return "", false
		}
		return local.Format(wholeDateTimeLayout) + text[len(wholeDateTimeLayout):], true
	default:
		return "", false
	}
}

func formatQueryInstant(value time.Time, location *time.Location, layout string) (string, bool) {
	if year := value.UTC().Year(); year < 1 || year > 9999 {
		return "", false
	}
	local := value.In(location)
	if year := local.Year(); year < 1 || year > 9999 {
		return "", false
	}
	return local.Format(layout), true
}

// calendarKind identifies calendar and time-of-day values in the model.
type calendarKind uint8

const (
	notCalendar calendarKind = iota
	calendarDate
	calendarDateTime
	timeOfDay
)

func (kind calendarKind) hasDate() bool {
	return kind == calendarDate || kind == calendarDateTime
}

func comparisonTime(value any, column calendarKind, location *time.Location) (time.Time, bool) {
	var clock time.Time
	switch item := value.(type) {
	case string:
		text, layout, ok := queryDateText(item)
		if !ok {
			if column.hasDate() {
				if millis, err := strconv.ParseInt(item, 10, 64); err == nil {
					return calendarClock(time.UnixMilli(millis).In(location)), true
				}
			}
			return time.Time{}, false
		}
		parsed, err := time.Parse(layout, text)
		if err != nil {
			return time.Time{}, false
		}
		if layout != time.RFC3339Nano {
			return parsed, true
		}
		clock = parsed
	case time.Time:
		clock = item
	default:
		if column.hasDate() {
			if number, ok := coerceNumber(value); ok && number.integer {
				return calendarClock(time.UnixMilli(number.i).In(location)), true
			}
		}
		return time.Time{}, false
	}
	// Date columns retain their calendar reading. In a datetime or timestamp
	// result a zone offset describes the instant, which we compare in deployment time.
	if column != calendarDate {
		clock = clock.In(location)
	}
	return calendarClock(clock), true
}

// Keeping the clock fields in UTC lets Go order calendar readings across DST.
func calendarClock(value time.Time) time.Time {
	return time.Date(value.Year(), value.Month(), value.Day(), value.Hour(), value.Minute(), value.Second(), value.Nanosecond(), time.UTC)
}
