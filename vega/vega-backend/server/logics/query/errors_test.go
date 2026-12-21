// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package query

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table/mariadb"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table/postgresql"
)

func TestConnectorInitializationError(t *testing.T) {
	t.Run("entitlement denied", func(t *testing.T) {
		err := connectorInitializationError(context.Background(), factory.ErrConnectorEntitlementDenied)
		var httpErr *httperrors.HTTPError
		require.True(t, errors.As(err, &httpErr))
		require.Equal(t, http.StatusForbidden, httpErr.HTTPCode)
		require.Equal(t, verrors.VegaBackend_Connector_EntitlementDenied, httpErr.ErrorCode)
	})

	t.Run("connector disabled", func(t *testing.T) {
		err := connectorInitializationError(context.Background(), factory.ErrConnectorDisabled)
		var httpErr *httperrors.HTTPError
		require.True(t, errors.As(err, &httpErr))
		require.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		require.Equal(t, verrors.VegaBackend_Connector_Disabled, httpErr.ErrorCode)
	})
}

func TestCursorSessionCreateError(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		err     error
		details string
	}{
		{"account", errCursorAccountLimitReached, "per-account cursor session limit reached"},
		{"global", errCursorSessionLimitReached, "global cursor session limit reached"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			err := cursorSessionCreateError(context.Background(), testCase.err)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusTooManyRequests, httpErr.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_Query_CursorSessionLimitExceeded, httpErr.ErrorCode)
			assert.Equal(t, testCase.details, httpErr.ErrorDetails)
		})
	}
}

func TestSQLSourceReadError(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError} {
		failure := httperrors.NewHTTPError(compileTestContext(), status, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("private source metadata")
		converted := sqlSourceReadError(compileTestContext(), failure)
		var result *httperrors.HTTPError
		require.ErrorAs(t, converted, &result)
		assert.Equal(t, status, result.HTTPCode)
		assert.Equal(t, failure.ErrorCode, result.ErrorCode)
		assert.NotContains(t, result.ErrorDetails, "private")
	}
	failure := errors.New("private raw metadata failure")
	converted := sqlSourceReadError(compileTestContext(), failure)
	assertHTTPError(t, converted, http.StatusInternalServerError)
	assert.NotContains(t, converted.Error(), "private")
}

func TestSQLBuilderExecutionErrorPreservesMissingRelation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cause    error
		classify func(error) error
	}{
		{"PostgreSQL", &pq.Error{Code: "42P01", Message: "private relation"}, (&postgresql.PostgresqlConnector{}).ClassifyQueryError},
		{"MariaDB", &mysql.MySQLError{Number: 1146, Message: "private relation"}, (&mariadb.MariaDBConnector{}).ClassifyQueryError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := sqlBuilderExecutionError(t.Context(), tc.classify(tc.cause))
			var missing *interfaces.SourceRelationNotFoundError
			require.ErrorAs(t, err, &missing)
			assert.ErrorIs(t, missing, tc.cause)
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, http.StatusInternalServerError, failure.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_Query_ExecuteFailed, failure.ErrorCode)
			assert.NotContains(t, err.Error(), "private relation")
		})
	}
}

func TestPrepareBoundSQLReturnsOrdinaryErrors(t *testing.T) {
	_, first := sqlExtensionTestResources()
	second := *first
	second.ID, second.CatalogID = "second-source", "other-catalog"
	query := sb.Select().From(&sb.Table{ResourceID: first.ID}).CrossJoin(&sb.Table{ResourceID: second.ID})
	disabled := *first
	disabled.Enabled = false

	for _, tc := range []struct {
		name    string
		sources []*interfaces.Resource
	}{
		{"invalid source", []*interfaces.Resource{nil}},
		{"disabled source", []*interfaces.Resource{&disabled}},
		{"cross catalog", []*interfaces.Resource{first, &second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := prepareBoundSQL(compileTestContext(), query, nil, nil, tc.sources, nil, nil)
			assert.Nil(t, prepared)
			require.Error(t, err)
			var failure *httperrors.HTTPError
			assert.False(t, errors.As(err, &failure))
		})
	}
}
