// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package ontology_manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	rmock "github.com/openbkn-ai/bkn-foundry/comm-go/rest/mock"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

func TestListRelationTypesPreservesForbiddenError(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := rmock.NewMockHTTPClient(ctrl)
	access := newTestOntologyManagerAccess(&common.AppSetting{BKNBackendUrl: "http://test-om"}, client)
	body, err := json.Marshal(httperrors.BaseError{ErrorCode: "Public.Forbidden", Description: "forbidden"})
	if err != nil {
		t.Fatal(err)
	}

	client.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(http.StatusForbidden, body, nil)

	_, err = access.ListRelationTypes(context.Background(), "kn-1", "main", interfaces.RelationTypesQuery{})
	assertOntologyManagerHTTPStatus(t, err, http.StatusForbidden)
}

func TestMetricExecutionModelReadsPreserveCallerAndVersion(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := rmock.NewMockHTTPClient(ctrl)
	access := newTestOntologyManagerAccess(&common.AppSetting{BKNBackendUrl: "http://test-om"}, client)
	ctx, _ := pinnedContext(t, "3", "")
	caller := interfaces.AccountInfo{ID: "user-1", Type: "user"}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, caller)
	metricCtx := access.WithMetricExecutionModelAccess(ctx, "kn")
	headers := func(forMetric bool) gomock.Matcher {
		return gomock.Cond(func(values map[string]string) bool {
			return values[interfaces.HTTP_HEADER_ACCOUNT_ID] == caller.ID &&
				values[interfaces.HTTP_HEADER_ACCOUNT_TYPE] == caller.Type &&
				(values["X-Bkn-Model-Purpose"] == "metric-execution") == forMetric
		})
	}
	client.EXPECT().GetNoUnmarshal(gomock.Any(), "http://test-om/kn/object-types/orders?branch=main&kn_version=3",
		nil, headers(true)).Return(http.StatusOK, []byte(`{"entries":[{"id":"orders"}]}`), nil)
	client.EXPECT().GetNoUnmarshal(gomock.Any(), "http://test-om/kn/relation-types/supplier?branch=main&kn_version=3",
		nil, headers(true)).Return(http.StatusOK, []byte(`{"entries":[{"id":"supplier","type":"direct","mapping_rules":[]}]}`), nil)
	client.EXPECT().GetNoUnmarshal(gomock.Any(), "http://test-om/other/object-types/orders?branch=main&kn_version=3",
		nil, headers(false)).Return(http.StatusOK, []byte(`{"entries":[{"id":"orders"}]}`), nil)

	if _, exists, err := access.GetObjectType(metricCtx, "kn", "main", "orders"); err != nil || !exists {
		t.Fatalf("owner model exists=%t, error=%v", exists, err)
	}
	if _, exists, err := access.GetRelationType(metricCtx, "kn", "main", "supplier"); err != nil || !exists {
		t.Fatalf("relation model exists=%t, error=%v", exists, err)
	}
	if _, exists, err := access.GetObjectType(metricCtx, "other", "main", "orders"); err != nil || !exists {
		t.Fatalf("other network model exists=%t, error=%v", exists, err)
	}
}

func TestGetObjectMetricExecutionContextPreservesExactLiteral(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := rmock.NewMockHTTPClient(ctrl)
	access := newTestOntologyManagerAccess(&common.AppSetting{BKNBackendUrl: "http://test-om"}, client)
	client.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
		http.StatusOK, []byte(`{"root":{"definition":{"id":"metric","version":1,"specification":{"measure":{"expression":{"node_type":"literal","value_type":"decimal","value":0.1234567890123456789012345}}}}}}`), nil,
	)
	result, err := access.GetObjectMetricExecutionContext(context.Background(), "kn", "main", "metric", 1)
	if err != nil {
		t.Fatal(err)
	}
	value := result.Root.Definition.Specification.Measure.Expression.Value
	if got, ok := value.(json.Number); !ok || got.String() != "0.1234567890123456789012345" {
		t.Fatalf("literal = %#v, want exact json.Number", value)
	}
}

func TestGetRiskTypesByIDsPreservesForbiddenError(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := rmock.NewMockHTTPClient(ctrl)
	access := newTestOntologyManagerAccess(&common.AppSetting{BKNBackendUrl: "http://test-om"}, client)
	body, err := json.Marshal(httperrors.BaseError{ErrorCode: "Public.Forbidden", Description: "forbidden"})
	if err != nil {
		t.Fatal(err)
	}

	client.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(http.StatusForbidden, body, nil)

	_, err = access.GetRiskTypesByIDs(context.Background(), "kn-1", "main", []string{"risk-1"})
	assertOntologyManagerHTTPStatus(t, err, http.StatusForbidden)
}

func TestDownstreamErrorsDistinguishDenialsAndOperationFailures(t *testing.T) {
	cases := []struct {
		name string
		code string
		post bool
		call func(context.Context, *ontologyManagerAccess) error
	}{
		{"object type", oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed, false, func(ctx context.Context, a *ontologyManagerAccess) error {
			_, _, err := a.GetObjectType(ctx, "kn", "main", "ot")
			return err
		}},
		{"metric context", oerrors.OntologyQuery_Metric_InternalError_QueryFailed, false, func(ctx context.Context, a *ontologyManagerAccess) error {
			_, err := a.GetObjectMetricExecutionContext(ctx, "kn", "main", "metric", 1)
			return err
		}},
		{"relation paths", oerrors.OntologyQuery_KnowledgeNetwork_InternalError_GetRelationTypeFailed, true, func(ctx context.Context, a *ontologyManagerAccess) error {
			_, err := a.GetRelationTypePathsBaseOnSource(ctx, "kn", "main", interfaces.PathsQueryBaseOnSource{})
			return err
		}},
		{"relation type", oerrors.OntologyQuery_KnowledgeNetwork_InternalError_GetRelationTypeFailed, false, func(ctx context.Context, a *ontologyManagerAccess) error {
			_, _, err := a.GetRelationType(ctx, "kn", "main", "rt")
			return err
		}},
		{"relation list", oerrors.OntologyQuery_KnowledgeNetwork_InternalError_GetRelationTypeFailed, false, func(ctx context.Context, a *ontologyManagerAccess) error {
			_, err := a.ListRelationTypes(ctx, "kn", "main", interfaces.RelationTypesQuery{})
			return err
		}},
		{"action type", oerrors.OntologyQuery_ActionType_InternalError_GetActionTypesByIDFailed, false, func(ctx context.Context, a *ontologyManagerAccess) error {
			_, _, _, err := a.GetActionType(ctx, "kn", "main", "at")
			return err
		}},
		{"risk types", oerrors.OntologyQuery_RiskType_InternalError_GetRiskTypesByIDsFailed, false, func(ctx context.Context, a *ontologyManagerAccess) error {
			_, err := a.GetRiskTypesByIDs(ctx, "kn", "main", []string{"risk"})
			return err
		}},
	}
	for _, tc := range cases {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusBadGateway} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, status), func(t *testing.T) {
				ctrl := gomock.NewController(t)
				client := rmock.NewMockHTTPClient(ctrl)
				access := newTestOntologyManagerAccess(&common.AppSetting{BKNBackendUrl: "http://test-om"}, client)
				source := httperrors.BaseError{ErrorCode: "BknBackend.Denied", Description: "downstream reason", ErrorDetails: "source detail", Metadata: map[string]any{"resource": "example"}}
				body, err := json.Marshal(source)
				if err != nil {
					t.Fatal(err)
				}
				if tc.post {
					client.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(status, body, nil)
				} else {
					client.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(status, body, nil)
				}
				err = tc.call(i18n.WithLanguage(t.Context(), i18n.AmericanEnglish), access)
				var got *httperrors.HTTPError
				if !errors.As(err, &got) {
					t.Fatalf("error=%T %v", err, err)
				}
				expectedCode := tc.code
				switch status {
				case http.StatusUnauthorized:
					expectedCode = httperrors.PublicError_Unauthorized
				case http.StatusForbidden:
					expectedCode = httperrors.PublicError_Forbidden
				}
				if got.HTTPCode != status || got.ErrorCode != expectedCode || got.Lang != i18n.AmericanEnglish {
					t.Fatalf("outer error=%#v", got)
				}
				if err := got.Render(); err != nil || got.Description == "" {
					t.Fatalf("render=%v, %#v", err, got)
				}
				detail, ok := got.ErrorDetails.(httperrors.BaseError)
				if !ok || detail.ErrorCode != source.ErrorCode || detail.Description != source.Description || detail.ErrorDetails != source.ErrorDetails || detail.Metadata["resource"] != "example" || len(got.Metadata) != 0 {
					t.Fatalf("details=%#v", got.ErrorDetails)
				}
			})
		}
	}
}

// bkn-backend answers 400 when it refuses a statement or a value bound into it, which is the
// caller's error; other failures of a Cypher run stay internal.
func TestRunCypherNamesABadRequestAsTheCallersError(t *testing.T) {
	for status, code := range map[int]string{
		http.StatusBadRequest:          oerrors.OntologyQuery_ObjectType_InvalidParameter,
		http.StatusInternalServerError: oerrors.OntologyQuery_ObjectType_InternalError_EvaluateLogicPropertyFailed,
	} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := rmock.NewMockHTTPClient(ctrl)
			access := newTestOntologyManagerAccess(&common.AppSetting{BKNBackendUrl: "http://test-om"}, client)
			source := httperrors.BaseError{ErrorCode: "BknBackend.Cypher.InvalidQuery", ErrorDetails: "date() cannot parse the value"}
			body, err := json.Marshal(source)
			if err != nil {
				t.Fatal(err)
			}
			client.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(status, body, nil)

			_, err = access.RunCypher(context.Background(), "kn-1", "main", &interfaces.CypherQueryRequest{Query: "RETURN date($since)"})
			var got *httperrors.HTTPError
			if !errors.As(err, &got) || got.HTTPCode != status || got.ErrorCode != code {
				t.Fatalf("error = %#v, want %d %s", err, status, code)
			}
			if detail, ok := got.ErrorDetails.(httperrors.BaseError); !ok || detail.ErrorDetails != source.ErrorDetails {
				t.Fatalf("details = %#v, want bkn-backend's", got.ErrorDetails)
			}
		})
	}
}
