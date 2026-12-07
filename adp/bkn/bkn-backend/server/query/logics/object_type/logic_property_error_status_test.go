// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package object_type

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"go.uber.org/mock/gomock"

	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// cypherStatementRefused is bkn-backend refusing a statement because of a value the caller sent,
// such as a zoned datetime string bound into date($since).
func cypherStatementRefused(ctx context.Context) error {
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ObjectType_InvalidParameter).
		WithErrorDetails(httperrors.BaseError{ErrorCode: "BknBackend.Cypher.InvalidQuery", ErrorDetails: "date() cannot parse the value"})
}

func getLogicPropertyValues(t *testing.T, runCypher func(context.Context, *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error),
	identities ...string) error {
	t.Helper()
	service, omAccess, vba := newCypherLogicService(t, fullPropertyAccessStub{})
	omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(cypherLogicObjectType(), true, nil)
	entries := make([]map[string]any, 0, len(identities))
	query := &interfaces.ObjectPropertyValueQuery{
		KNID: "kn1", Branch: "main", ObjectTypeID: "ot1", Properties: []string{"logic_prop1"},
	}
	for _, id := range identities {
		entries = append(entries, map[string]any{"id": id, "region": "north"})
		query.InstanceIdentities = append(query.InstanceIdentities, map[string]any{"id": id})
	}
	vba.EXPECT().QueryResourceData(gomock.Any(), "res1", gomock.Any()).
		Return(&interfaces.DatasetQueryResponse{Entries: entries}, nil)
	omAccess.EXPECT().RunCypher(gomock.Any(), "kn1", "main", gomock.Any()).
		DoAndReturn(func(ctx context.Context, _, _ string, request *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
			return runCypher(ctx, request)
		}).Times(len(identities))
	_, err := service.GetObjectPropertyValue(context.Background(), query)
	return err
}

func httpErrorOf(t *testing.T, err error) *httperrors.HTTPError {
	t.Helper()
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %T %v, want an HTTP error", err, err)
	}
	return httpErr
}

// A statement bkn-backend refuses because of the caller's values is the caller's error: it is
// answered with bkn-backend's status and detail, not as an internal failure.
func TestLogicPropertyRefusedForTheCallersValueIsAnsweredAsBadRequest(t *testing.T) {
	err := getLogicPropertyValues(t, func(ctx context.Context, _ *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
		return nil, cypherStatementRefused(ctx)
	}, "1", "2")

	httpErr := httpErrorOf(t, err)
	if httpErr.HTTPCode != http.StatusBadRequest || httpErr.ErrorCode != oerrors.OntologyQuery_ObjectType_InvalidParameter {
		t.Fatalf("error = %d %s, want 400 %s", httpErr.HTTPCode, httpErr.ErrorCode, oerrors.OntologyQuery_ObjectType_InvalidParameter)
	}
	detail, ok := httpErr.ErrorDetails.(httperrors.BaseError)
	if !ok || detail.ErrorCode != "BknBackend.Cypher.InvalidQuery" || detail.ErrorDetails != "date() cannot parse the value" {
		t.Fatalf("details = %#v, want bkn-backend's detail", httpErr.ErrorDetails)
	}
}

// A caller refused by bkn-backend keeps that refusal.
func TestLogicPropertyForbiddenKeepsItsStatus(t *testing.T) {
	err := getLogicPropertyValues(t, func(ctx context.Context, _ *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
	}, "1")

	if httpErr := httpErrorOf(t, err); httpErr.HTTPCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", httpErr.HTTPCode)
	}
}

// A failure that is not the caller's stays an internal error.
func TestLogicPropertyInternalFailureIsStillInternal(t *testing.T) {
	err := getLogicPropertyValues(t, func(context.Context, *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
		return nil, errors.New("connection reset")
	}, "1")

	httpErr := httpErrorOf(t, err)
	if httpErr.HTTPCode != http.StatusInternalServerError ||
		httpErr.ErrorCode != oerrors.OntologyQuery_ObjectType_InternalError_ProcessLogicPropertiesFailed {
		t.Fatalf("error = %d %s, want 500 ProcessLogicPropertiesFailed", httpErr.HTTPCode, httpErr.ErrorCode)
	}
}

// When one instance fails for the caller's value and another fails inside the service, the read
// is an internal failure: retrying with a corrected value would not be enough.
func TestLogicPropertyMixedFailuresAreInternal(t *testing.T) {
	err := getLogicPropertyValues(t, func(ctx context.Context, request *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
		if request.Parameters["id"] == "1" {
			return nil, cypherStatementRefused(ctx)
		}
		return nil, errors.New("connection reset")
	}, "1", "2")

	if httpErr := httpErrorOf(t, err); httpErr.HTTPCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", httpErr.HTTPCode)
	}
}

// A logic property whose input the caller did not supply is answered 400, as handleCypherProperty
// reports it.
func TestLogicPropertyMissingDynamicParameterIsAnsweredAsBadRequest(t *testing.T) {
	service, omAccess, vba := newCypherLogicService(t, fullPropertyAccessStub{})
	objectType := cypherLogicObjectType()
	logicProperty := objectType.LogicProperties[0]
	logicProperty.Parameters = append(logicProperty.Parameters, interfaces.Parameter{
		Name: "since", ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT, Type: "datetime",
	})
	omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)
	vba.EXPECT().QueryResourceData(gomock.Any(), "res1", gomock.Any()).Return(&interfaces.DatasetQueryResponse{
		Entries: []map[string]any{{"id": "1", "region": "north"}},
	}, nil)

	_, err := service.GetObjectPropertyValue(context.Background(), &interfaces.ObjectPropertyValueQuery{
		KNID: "kn1", Branch: "main", ObjectTypeID: "ot1",
		InstanceIdentities: []map[string]any{{"id": "1"}}, Properties: []string{"logic_prop1"},
	})

	httpErr := httpErrorOf(t, err)
	if httpErr.HTTPCode != http.StatusBadRequest || httpErr.ErrorCode != oerrors.OntologyQuery_ObjectType_InvalidParameter_DynamicParams {
		t.Fatalf("error = %d %s, want 400 %s", httpErr.HTTPCode, httpErr.ErrorCode, oerrors.OntologyQuery_ObjectType_InvalidParameter_DynamicParams)
	}
}
