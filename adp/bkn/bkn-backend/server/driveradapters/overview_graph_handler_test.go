// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

type overviewGraphBranchStub struct {
	interfaces.KNService
	branch string
	calls  int
	err    error
}

func (s *overviewGraphBranchStub) ListOverviewGraph(_ context.Context, _ string, query interfaces.OverviewGraphQuery) (*interfaces.OverviewGraph, error) {
	s.branch = query.Branch
	s.calls++
	return &interfaces.OverviewGraph{}, s.err
}

func TestListOverviewGraphKeepsInternalErrorDetailsPrivate(t *testing.T) {
	defer setGinMode()()
	const diagnostic = "synthetic private permission failure"
	ctx := t.Context()
	cause := httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
		berrors.BknBackend_InternalError_FilterResourcesFailed).WithErrorDetails(errors.New(diagnostic))
	for _, tc := range []struct {
		name     string
		err      error
		wantCode string
	}{
		{"wrapped business error", fmt.Errorf("list scope: %w", cause), cause.ErrorCode},
		{"unclassified diagnostic", fmt.Errorf("list scope: %v", cause), berrors.BknBackend_KnowledgeNetwork_InternalError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := &restHandler{kns: &overviewGraphBranchStub{err: tc.err}, kvs: metricNetworkVersions{}}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/overview-graph", nil)
			c.Params = gin.Params{{Key: "kn_id", Value: "kn-a"}}

			handler.ListOverviewGraph(c, hydra.Visitor{})

			var body httperrors.BaseError
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != http.StatusInternalServerError || body.ErrorCode != tc.wantCode ||
				strings.Contains(recorder.Body.String(), diagnostic) {
				t.Fatalf("status=%d body=%s, want code %q and public details only", recorder.Code, recorder.Body, tc.wantCode)
			}
		})
	}
}

// The overview graph reads the network version kn_version selects, as every definition read
// does: on the draft it draws the draft's object and relation types, such as an event class
// that is not published yet, not the running version's.
func TestListOverviewGraphReadsTheSelectedNetworkVersion(t *testing.T) {
	restoreGin := setGinMode()
	defer restoreGin()
	for query, want := range map[string]string{
		"":                         "v2",
		"kn_version=running":       "v2",
		"kn_version=draft":         interfaces.DRAFT_BRANCH,
		"kn_version=1":             "v1",
		"kn_version=not_a_version": "",
	} {
		t.Run(query, func(t *testing.T) {
			service := &overviewGraphBranchStub{}
			handler := &restHandler{kns: service, kvs: metricNetworkVersions{}}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet,
				"/api/bkn-backend/v1/knowledge-networks/kn-a/overview-graph?"+query, nil)
			c.Params = gin.Params{{Key: "kn_id", Value: "kn-a"}}

			handler.ListOverviewGraph(c, hydra.Visitor{})

			if want == "" {
				if recorder.Code != http.StatusBadRequest || service.calls != 0 ||
					!strings.Contains(recorder.Body.String(), berrors.BknBackend_KNVersion_InvalidVersion) {
					t.Fatalf("status=%d calls=%d body=%s", recorder.Code, service.calls, recorder.Body.String())
				}
				return
			}
			if recorder.Code != http.StatusOK || service.branch != want {
				t.Fatalf("status=%d branch=%q want %q body=%s", recorder.Code, service.branch, want, recorder.Body.String())
			}
		})
	}
}
