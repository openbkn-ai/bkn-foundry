// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package raw_query

import (
	"context"
	"errors"
	"net/http"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_error"
)

const unsupportedViewSQLSource = "unsupported_view_sql_source"

var (
	errSQLSourcesAcrossCatalogs = errors.New("SQL sources span multiple catalogs")
	errSQLSourceForbidden       = errors.New("SQL source is forbidden")
	errSQLSourceChanged         = errors.New("SQL source metadata changed")
)

type invalidBoundSQLSourceError string

func (err invalidBoundSQLSourceError) Error() string { return string(err) }

type rawQueryResourceError struct {
	err         error
	resourceIDs []string
}

func (e *rawQueryResourceError) Error() string { return e.err.Error() }
func (e *rawQueryResourceError) Unwrap() error { return e.err }

func withRawQueryErrorResources(err error, resourceIDs []string) error {
	if err == nil || len(resourceIDs) == 0 {
		return err
	}
	return &rawQueryResourceError{err: err, resourceIDs: append([]string(nil), resourceIDs...)}
}

// RawQueryErrorResourceIDs returns the targets resolved before the query failed.
func RawQueryErrorResourceIDs(err error) []string {
	var target *rawQueryResourceError
	if errors.As(err, &target) {
		return target.resourceIDs
	}
	return nil
}

func connectorInitializationError(ctx context.Context, err error) error {
	if errors.Is(err, factory.ErrConnectorEntitlementDenied) {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, verrors.VegaBackend_Connector_EntitlementDenied).WithErrorDetails(err.Error())
	}
	if errors.Is(err, factory.ErrConnectorDisabled) {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Connector_Disabled).WithErrorDetails(err.Error())
	}
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
		WithErrorDetails("connector initialization failed")
}

func sqlTableConnectorPreparationError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, factory.ErrConnectorUnavailable):
		return httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, verrors.VegaBackend_Resource_InternalError).
			WithErrorDetails("source connector is unavailable")
	case errors.Is(err, factory.ErrConnectorNotTable):
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
			WithErrorDetails("source connector is not a table connector")
	}
	var failure *interfaces.TableConnectorCreationError
	if errors.As(err, &failure) {
		return connectorInitializationError(ctx, failure.Err)
	}
	return err
}

func boundSQLPreparationHTTPError(ctx context.Context, err error, viewSQL bool) error {
	var invalid invalidBoundSQLSourceError
	var queryability *interfaces.ResourceQueryabilityError
	switch {
	case errors.As(err, &invalid):
		return sqlBuilderQueryInvalid(ctx, invalid.Error())
	case errors.Is(err, errSQLSourceForbidden):
		return sqlBuilderQueryForbidden(ctx)
	case errors.Is(err, errSQLSourceChanged):
		return sqlBuilderCursorChanged(ctx)
	case errors.Is(err, errSQLSourcesAcrossCatalogs):
		failure := httperrors.NewHTTPError(ctx, http.StatusNotImplemented, verrors.VegaBackend_Query_MultiCatalogNotSupported).
			WithErrorDetails("SQL query source is unavailable")
		if viewSQL {
			// A rejected view SQL query cannot be retried through Resource Data with the same semantics.
			return failure.WithMetadata(map[string]any{"reason": unsupportedViewSQLSource})
		}
		return failure
	case errors.As(err, &queryability):
		code := verrors.VegaBackend_Resource_NotQueryable
		if queryability.MetadataUnavailable {
			code = verrors.VegaBackend_Resource_MetadataUnavailable
		}
		return httperrors.NewHTTPError(ctx, http.StatusConflict, code).WithErrorDetails("SQL query source is unavailable")
	default:
		return sqlBuilderExecutionError(ctx, err)
	}
}

func sqlBuilderExecutionError(ctx context.Context, err error) error {
	if errors.Is(err, interfaces.ErrQueryPageSessionExpired) {
		return query_control.CursorNotFoundError(ctx)
	}
	var forbidden *interfaces.SourceReadForbiddenError
	if errors.As(err, &forbidden) {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, verrors.VegaBackend_Resource_SourceReadForbidden)
	}
	if httpErr := query_error.TemporalFormatHTTPError(ctx, err, verrors.VegaBackend_Query_InvalidParameter); httpErr != nil {
		return httpErr
	}
	if detail, ok := interfaces.RequestSideQueryError(err); ok {
		return sqlBuilderQueryInvalid(ctx, detail)
	}
	failure := httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
		WithErrorDetails("query execution failed")
	var missing *interfaces.SourceRelationNotFoundError
	if errors.As(err, &missing) {
		// The public error hides the relation, and internal callers can recheck the source definition.
		return errors.Join(failure, missing)
	}
	return failure
}

// sqlSourceReadError 保留扩展和元数据失败的公开错误契约，不暴露隐藏来源详情。
func sqlSourceReadError(ctx context.Context, err error) error {
	var failure *httperrors.HTTPError
	if errors.As(err, &failure) {
		if failure.ErrorCode == verrors.VegaBackend_Catalog_InvalidParameter_SensitiveFieldNotEncrypted {
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
				WithErrorDetails("SQL query source is unavailable")
		}
		return httperrors.NewHTTPError(ctx, failure.HTTPCode, failure.ErrorCode).
			WithErrorDetails("SQL query source is unavailable")
	}
	return sqlBuilderExecutionError(ctx, err)
}

// rawDSLViewExecutionError hides details from the physical index and rewritten DSL.
func rawDSLViewExecutionError(ctx context.Context, err error) error {
	if errors.Is(err, interfaces.ErrQueryPageSessionExpired) {
		return query_control.CursorNotFoundError(ctx)
	}
	var forbidden *interfaces.SourceReadForbiddenError
	if errors.As(err, &forbidden) {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, verrors.VegaBackend_Resource_SourceReadForbidden)
	}
	var invalid *interfaces.RawAggregationValidationError
	if errors.As(err, &invalid) {
		return sqlBuilderQueryInvalid(ctx, "invalid DSL view aggregation")
	}
	var sourceInvalid *interfaces.SourceQueryInvalidParameterError
	if errors.As(err, &sourceInvalid) {
		return sqlBuilderQueryInvalid(ctx, "invalid source query parameter")
	}
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
		WithErrorDetails("query execution failed")
}

func rawDSLViewFixedFilterError(ctx context.Context, err error) error {
	var forbidden *interfaces.SourceReadForbiddenError
	if errors.As(err, &forbidden) {
		return rawDSLViewExecutionError(ctx, err)
	}
	var temporal *interfaces.TemporalRangeError
	if _, invalid := interfaces.RequestSideQueryError(err); invalid || errors.As(err, &temporal) {
		return sqlBuilderQueryInvalid(ctx, "stored view filter_condition is incompatible with the source")
	}
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
		WithErrorDetails("DSL view fixed filter could not be prepared")
}

func sqlBuilderCursorChanged(ctx context.Context) error {
	return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_ExecuteFailed).WithErrorDetails("cursor source metadata changed; start a new query")
}
func sqlBuilderQueryInvalid(ctx context.Context, detail string) *httperrors.HTTPError {
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).WithErrorDetails(detail)
}

func sqlBuilderQueryForbidden(ctx context.Context) error {
	return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
}

// nameUnknownColumn fills the public name of an unknown column reported by the source driver.
// The physical name is only echoed through a public field name; unmapped names are omitted.
func nameUnknownColumn(err error, publicColumns map[string]string) {
	var invalid *interfaces.SourceQueryInvalidParameterError
	if errors.As(err, &invalid) && invalid.Column == "" && invalid.DriverColumn != "" {
		invalid.Column = publicColumns[invalid.DriverColumn]
	}
}

func cursorCatalogChanged(ctx context.Context) error {
	return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_ExecuteFailed).
		WithErrorDetails("cursor catalog changed")
}
