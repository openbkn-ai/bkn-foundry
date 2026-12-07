// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"net/http"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// ActionCalls does in process what the internal action routes do, for the modeling side's own
// callers: action schedules, the handling of events and the trial of a record-event action type.
// account stands for the account headers of those routes. Like the routes, the calls answer 404
// when the process has no action services or the licence is below Professional, and they return
// *httperrors.HTTPError with the status the routes would answer.
type ActionCalls interface {
	// CheckActionExecution is POST /in/v1/knowledge-networks/{kn}/action-types/{at}/execute/check.
	CheckActionExecution(ctx context.Context, account interfaces.AccountInfo, req *interfaces.ActionExecutionRequest) error
	// ExecuteAction is POST /in/v1/knowledge-networks/{kn}/action-types/{at}/execute.
	ExecuteAction(ctx context.Context, account interfaces.AccountInfo, req *interfaces.ActionExecutionRequest) (*interfaces.ActionExecutionResponse, error)
	// TrialAction is POST /in/v1/knowledge-networks/{kn}/action-trial.
	TrialAction(ctx context.Context, account interfaces.AccountInfo, knID, branch string, action *interfaces.ActionType) (*interfaces.ActionTrialResponse, error)
}

// actionCallContext is the context the internal action routes give their work: the account of
// the headers and the pin of a request without kn_version.
func (r *restHandler) actionCallContext(ctx context.Context, account interfaces.AccountInfo) (context.Context, error) {
	if r.ass == nil || !entitlement.AtLeast(licverify.EditionProfessional) {
		return ctx, httperrors.NewHTTPError(ctx, http.StatusNotFound, httperrors.PublicError_NotFound)
	}
	pin, _ := interfaces.NewKNVersionPin("", "")
	ctx = interfaces.WithKNVersionPin(ctx, pin)
	return context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, account), nil
}

func (r *restHandler) CheckActionExecution(ctx context.Context, account interfaces.AccountInfo, req *interfaces.ActionExecutionRequest) error {
	ctx, err := r.actionCallContext(ctx, account)
	if err != nil {
		return err
	}
	if req.Branch == "" {
		req.Branch = interfaces.MAIN_BRANCH
	}
	return r.ass.CheckActionExecution(ctx, req)
}

func (r *restHandler) ExecuteAction(ctx context.Context, account interfaces.AccountInfo, req *interfaces.ActionExecutionRequest) (*interfaces.ActionExecutionResponse, error) {
	ctx, err := r.actionCallContext(ctx, account)
	if err != nil {
		return nil, err
	}
	// Like the internal route without a token, no caller credential reaches a Function-backed action.
	if req.Branch == "" {
		req.Branch = interfaces.MAIN_BRANCH
	}
	req.Internal = true
	return r.runAction(ctx, req)
}

func (r *restHandler) TrialAction(ctx context.Context, account interfaces.AccountInfo, knID, branch string, action *interfaces.ActionType) (*interfaces.ActionTrialResponse, error) {
	ctx, err := r.actionCallContext(ctx, account)
	if err != nil {
		return nil, err
	}
	if branch == "" {
		branch = interfaces.MAIN_BRANCH
	}
	return r.tryAction(ctx, knID, branch, action)
}
