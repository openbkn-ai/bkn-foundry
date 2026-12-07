// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/licverify"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
)

// Below Professional the internal action routes are not mounted; the in-process calls answer the
// same 404, which the modeling side's callers already read as "no such action".
func TestActionCallsAnswerNotFoundBelowProfessional(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(entitlement.ResetForTest)
	r := &restHandler{ass: omock.NewMockActionSchedulerService(gomock.NewController(t))}
	account := interfaces.AccountInfo{ID: "u", Type: "user"}

	errs := []error{r.CheckActionExecution(context.Background(), account, &interfaces.ActionExecutionRequest{})}
	_, err := r.ExecuteAction(context.Background(), account, &interfaces.ActionExecutionRequest{})
	errs = append(errs, err)
	_, err = r.TrialAction(context.Background(), account, "kn-1", "", &interfaces.ActionType{})
	errs = append(errs, err)
	for i, err := range errs {
		var httpErr *httperrors.HTTPError
		if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusNotFound {
			t.Errorf("call %d: err = %v, want 404", i, err)
		}
	}
}

// An execution in process is an internal one, as the account given, without a caller credential;
// the request names no version.
func TestActionCallsExecuteAsTheAccountOnTheInternalRoute(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionProfessional))
	t.Cleanup(entitlement.ResetForTest)
	service := omock.NewMockActionSchedulerService(gomock.NewController(t))
	service.EXPECT().ExecuteAction(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, req *interfaces.ActionExecutionRequest) (*interfaces.ActionExecutionResponse, error) {
			if account, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo); account.ID != "u-subject" {
				t.Errorf("account = %+v", account)
			}
			if _, ok := interfaces.CallerRuntimeCredentialFromContext(ctx); ok {
				t.Error("a caller credential without a token")
			}
			if pin := interfaces.KNVersionPinFromContext(ctx); pin == nil {
				t.Error("no version pin")
			}
			if !req.Internal || req.Branch != interfaces.MAIN_BRANCH {
				t.Errorf("request = %+v", req)
			}
			return &interfaces.ActionExecutionResponse{ExecutionID: "e-1"}, nil
		})
	r := &restHandler{ass: service}

	result, err := r.ExecuteAction(context.Background(), interfaces.AccountInfo{ID: "u-subject", Type: "user"},
		&interfaces.ActionExecutionRequest{KNID: "kn-1", ActionTypeID: "notify_buyer", TriggerType: interfaces.TriggerTypeEvent})
	if err != nil || result.ExecutionID != "e-1" {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
}
