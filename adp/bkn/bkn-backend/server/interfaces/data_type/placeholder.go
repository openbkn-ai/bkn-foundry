// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package data_type

import "strings"

// PlaceholderValue is a value of the given data type that planning accepts wherever the compiler
// accepts a parameter of that type. A statement is explained before any instance is known, so each
// parameter stands in with a value of its declared type. Dates are compared by wall-clock time and
// read by date() and datetime() only in plain form, without a zone: a datetime and a timestamp take a
// date and a time, and any other type takes a plain date. That also serves a string, or a parameter
// with no type, that only a date() or datetime() call makes a date.
func PlaceholderValue(dataType string) any {
	switch strings.ToLower(dataType) {
	case DATATYPE_INTEGER, DATATYPE_UNSIGNED_INTEGER:
		return int64(1)
	case DATATYPE_FLOAT, DATATYPE_DECIMAL:
		return 1.5
	case DATATYPE_BOOLEAN:
		return true
	case DATATYPE_DATETIME, DATATYPE_TIMESTAMP:
		return "2000-01-01T00:00:00"
	default:
		return "2000-01-01"
	}
}
