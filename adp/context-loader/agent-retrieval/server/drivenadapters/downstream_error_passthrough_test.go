// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package drivenadapters

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/mock/gomock"

	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/mocks"
)

const queryFailedEnvelope = `{"error_code":"BknBackend.Cypher.QueryFailed","description":"query failed",` +
	`"error_details":"property projectname is bound to a field that no longer exists","metadata":{"property":"projectname"}}`

func runCypherWith(t *testing.T, status int, body string, transportErr error) error {
	t.Helper()
	ctrl := gomock.NewController(t)
	logger := mocks.NewMockLogger(ctrl)
	httpClient := mocks.NewMockHTTPClient(ctrl)
	logger.EXPECT().WithContext(gomock.Any()).Return(logger).AnyTimes()
	logger.EXPECT().Errorf(gomock.Any(), gomock.Any()).AnyTimes()
	httpClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(status, []byte(body), transportErr)
	client := &bknBackendAccess{logger: logger, baseURL: "http://bkn", httpClient: httpClient}
	_, err := client.RunCypherQuery(context.Background(), &interfaces.CypherQueryReq{KnID: "kn-1", Query: "MATCH (n:a) RETURN n.x"})
	return err
}

func requireDownstream(t *testing.T, err error, status int, code string) *infraErr.DownstreamError {
	t.Helper()
	downstream, ok := infraErr.AsDownstreamError(err)
	if !ok {
		t.Fatalf("error = %T %v, want the downstream envelope", err, err)
	}
	if downstream.HTTPCode != status || downstream.Envelope.ErrorCode != code {
		t.Fatalf("error = %d %s, want %d %s", downstream.HTTPCode, downstream.Envelope.ErrorCode, status, code)
	}
	if strings.Contains(downstream.Error(), "CommonExternalServerError") {
		t.Fatalf("error text still wraps the dependency error: %s", downstream.Error())
	}
	return downstream
}

func TestRunCypherQueryPassesDownstreamEnvelopeThrough(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusInternalServerError, http.StatusGatewayTimeout} {
		downstream := requireDownstream(t, runCypherWith(t, status, queryFailedEnvelope, nil), status, "BknBackend.Cypher.QueryFailed")
		if downstream.Envelope.Description != "query failed" ||
			downstream.Envelope.ErrorDetails != "property projectname is bound to a field that no longer exists" ||
			downstream.Envelope.Metadata["property"] != "projectname" {
			t.Fatalf("envelope = %+v, want description, details and metadata as sent", downstream.Envelope)
		}
		if status < 500 && asHTTPError(t, downstream).HTTPCode != status {
			t.Fatalf("legacy status lost")
		}
	}
}

func TestRunCypherQueryReportsADependencyFaultForAnythingElse(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		err    error
		want   string
	}{
		"5xx html body":      {status: http.StatusBadGateway, body: "<html>bad gateway</html>", want: "agentRetrieval.BadGateway.CommonExternalServerError"},
		"5xx without code":   {status: http.StatusInternalServerError, body: `{"message":"boom"}`, want: "agentRetrieval.InternalServerError.CommonExternalServerError"},
		"4xx non-envelope":   {status: http.StatusBadRequest, body: "nope", want: "Public.BadRequest"},
		"connection failure": {err: errors.New("dial tcp: connection refused"), want: "agentRetrieval.InternalServerError.CommonExternalServerError"},
		"empty 5xx body":     {status: http.StatusServiceUnavailable, want: "agentRetrieval.ServiceUnavailable.CommonExternalServerError"},
	} {
		t.Run(name, func(t *testing.T) {
			err := runCypherWith(t, tc.status, tc.body, tc.err)
			if _, ok := infraErr.AsDownstreamError(err); ok {
				t.Fatalf("a non-envelope failure was passed through: %v", err)
			}
			if he := asHTTPError(t, err); he.ErrorCode != tc.want || he.HTTPCode == 0 {
				t.Fatalf("error = %d %s, want %s", he.HTTPCode, he.ErrorCode, tc.want)
			}
		})
	}
}

// query_object_instance (ontology-query) answers with the same shape as run_cypher.
func TestQueryObjectInstancesPassesDownstreamEnvelopeThrough(t *testing.T) {
	const envelope = `{"error_code":"OntologyQuery.InternalError.QueryFailed","description":"query failed","error_details":"column gone"}`
	for _, status := range []int{http.StatusBadRequest, http.StatusInternalServerError} {
		client, _ := ontologyQueryServer(t, status, envelope)
		_, err := client.QueryObjectInstances(context.Background(), &interfaces.QueryObjectInstancesReq{KnID: "kn-1", OtID: "ot-1", Limit: 1})
		downstream := requireDownstream(t, err, status, "OntologyQuery.InternalError.QueryFailed")
		if downstream.Envelope.ErrorDetails != "column gone" || downstream.Envelope.Description != "query failed" {
			t.Fatalf("envelope = %+v", downstream.Envelope)
		}
	}
}

func TestQueryObjectInstancesKeepsTheDependencyErrorForANonEnvelope(t *testing.T) {
	client, _ := ontologyQueryServer(t, http.StatusInternalServerError, `upstream exploded`)
	_, err := client.QueryObjectInstances(context.Background(), &interfaces.QueryObjectInstancesReq{KnID: "kn-1", OtID: "ot-1", Limit: 1})
	if _, ok := infraErr.AsDownstreamError(err); ok {
		t.Fatalf("a non-envelope failure was passed through: %v", err)
	}
	if he := asHTTPError(t, err); !strings.HasSuffix(he.ErrorCode, ".CommonExternalServerError") {
		t.Fatalf("error code = %s, want the dependency error", he.ErrorCode)
	}
}
