// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"context"
	"errors"
	"fmt"
)

type DependencyErrorKind string

const (
	DependencyInvalidBinding  DependencyErrorKind = "invalid_binding"
	DependencyForbidden       DependencyErrorKind = "forbidden"
	DependencyNotFound        DependencyErrorKind = "not_found"
	DependencyTimeout         DependencyErrorKind = "timeout"
	DependencyUnavailable     DependencyErrorKind = "unavailable"
	DependencyDownstreamError DependencyErrorKind = "downstream_error"
	DependencyInvalidResponse DependencyErrorKind = "invalid_response"
	// DependencyUnsupportedSource is a raw query vega-backend cannot run as
	// SQL: a resource that is not in a SQL data source, such as a dataset or
	// an index, or resources in more than one data source.
	DependencyUnsupportedSource DependencyErrorKind = "unsupported_source"
	// DependencyUnsupportedViewSQLSource is a view-source rejection that must be returned to the caller.
	DependencyUnsupportedViewSQLSource DependencyErrorKind = "unsupported_view_sql_source"
	// DependencyViewSourceFieldMismatch reports that a saved view's backing schema changed.
	DependencyViewSourceFieldMismatch DependencyErrorKind = "source_field_mismatch"
	// DependencyUnknownColumn is a raw query the data source refused for
	// reading a column its table does not have.
	DependencyUnknownColumn DependencyErrorKind = "unknown_column"
	// DependencyInvalidTemporalFormat covers the format and precision of a date value.
	DependencyInvalidTemporalFormat DependencyErrorKind = "invalid_temporal_format"
	// DependencySQLSourceAliasConflict reports a projection Vega rejected during binding.
	DependencySQLSourceAliasConflict DependencyErrorKind = "source_alias_conflict"
)

// DependencyError carries only a safe machine-readable category. Raw response
// bodies and transport causes belong in controlled logs and traces.
type DependencyError struct {
	Dependency string
	Operation  string
	Kind       DependencyErrorKind
	HTTPStatus int
}

func (e *DependencyError) Error() string {
	if e == nil {
		return "dependency request failed"
	}
	return fmt.Sprintf("%s dependency %s failed: %s", e.Dependency, e.Operation, e.Kind)
}

func NewDependencyError(dependency, operation string, kind DependencyErrorKind, status int) error {
	return &DependencyError{Dependency: dependency, Operation: operation, Kind: kind, HTTPStatus: status}
}

// DependencyTransportKind distinguishes timeouts without retaining the raw
// network error in the error returned across the adapter boundary.
func DependencyTransportKind(err error) DependencyErrorKind {
	if errors.Is(err, context.DeadlineExceeded) {
		return DependencyTimeout
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return DependencyTimeout
	}
	return DependencyUnavailable
}
