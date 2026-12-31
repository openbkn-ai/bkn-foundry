// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	attr "go.opentelemetry.io/otel/attribute"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/visitor"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// TrialActionByIn tries an action type definition as the account in the headers (internal).
func (r *restHandler) TrialActionByIn(c *gin.Context) {
	logger.Debug("Handler TrialActionByIn Start")
	r.trialAction(c, visitor.GenerateVisitor(c))
}

// TrialActionByEx tries an action type definition as the bearer of the token (external).
func (r *restHandler) TrialActionByEx(c *gin.Context) {
	logger.Debug("Handler TrialActionByEx Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	r.trialAction(c, visitor)
}

// trialAction selects what an action type definition, saved or not, would act on now, without
// recording or executing anything. Trying needs what saving needs: the network's modify
// permission. Besides the definition, the body may hold trial_inputs: values for the inputs of an
// action that is not a record-event action, which its condition or applicability function reads.
func (r *restHandler) trialAction(c *gin.Context, visitor hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: visitor.ID, Type: string(visitor.Type)})
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	knID := c.Param("kn_id")
	branch := c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	span.SetAttributes(attr.Key("kn_id").String(knID), attr.Key("branch").String(branch))
	reply := func(err error) {
		var httpErr *httperrors.HTTPError
		if !errors.As(err, &httpErr) {
			httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError).
				WithErrorDetails(err.Error())
		}
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		reply(httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("Binding Parameter Failed: %s", err.Error())))
		return
	}
	action := interfaces.ActionType{}
	// trial_targets and trial_inputs stand for the objects and inputs a caller would give the
	// action; they are not part of it.
	var trial actionTrial
	if err := common.BindJSON(bytes.NewReader(body), &action); err == nil {
		err = common.BindJSON(bytes.NewReader(body), &trial)
	}
	if err != nil {
		reply(httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("Binding Parameter Failed: %s", err.Error())))
		return
	}
	result, err := r.tryActionWith(ctx, knID, branch, &action, trial)
	if err != nil {
		reply(err)
		return
	}
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, result)
}

// tryAction selects what action would act on now, as the account in ctx, once that account may
// modify the network.
func (r *restHandler) tryAction(ctx context.Context, knID, branch string, action *interfaces.ActionType) (*interfaces.ActionTrialResponse, error) {
	return r.tryActionWith(ctx, knID, branch, action, actionTrial{})
}

// actionTrial is what a trial is given besides the definition.
type actionTrial struct {
	Targets []map[string]any `json:"trial_targets"`
	Inputs  map[string]any   `json:"trial_inputs"`
}

// changesObjects reports whether the trial is of the changes action would make: the platform
// writes for it, and it is told to which objects, or creates one.
func (trial actionTrial) changesObjects(action *interfaces.ActionType) bool {
	return action.ActionSource.Type == interfaces.ActionSourceTypeAssignment &&
		(len(trial.Targets) > 0 || action.ActionType == interfaces.ExpectedOperationAdd)
}

// tryActionWith is tryAction with the objects and inputs a caller would give the action. A
// record-event action is tried by its check, an action the platform writes objects for by the
// changes it would make to them, and any other action by what it applies to.
func (r *restHandler) tryActionWith(ctx context.Context, knID, branch string, action *interfaces.ActionType,
	trial actionTrial) (*interfaces.ActionTrialResponse, error) {
	if r.actionReadPermissions == nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, oerrors.OntologyQuery_InternalError_CheckPermissionFailed).
			WithErrorDetails("action permission service is not configured")
	}
	if err := r.actionReadPermissions.RequirePermissions(ctx, []interfaces.PermissionRequirement{{
		ResourceType: interfaces.PermissionResourceTypeKnowledgeNetwork,
		ResourceID:   knID,
		Operation:    interfaces.PermissionOperationModify,
	}}); err != nil {
		var httpErr *httperrors.HTTPError
		if !errors.As(err, &httpErr) {
			err = httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, oerrors.OntologyQuery_InternalError_CheckPermissionFailed).
				WithErrorDetails(err.Error())
		}
		return nil, err
	}
	// What the platform keeps on a saved action type has no part in a trial.
	action.ExecutionSubject, action.RuleVersion = nil, ""

	if trial.changesObjects(action) {
		writes, ok := r.ass.(interfaces.WriteTrialService)
		if !ok {
			return nil, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
				WithErrorDetails("trials of object changes are not available")
		}
		return writes.TrialWrite(ctx, knID, branch, action, trial.Targets, trial.Inputs)
	}
	if action.OperationConfig != nil && action.OperationConfig.Type != interfaces.ActionOperationEvent {
		applicability, ok := r.ass.(interfaces.ApplicabilityTrialService)
		if !ok {
			return nil, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
				WithErrorDetails("trials of action applicability are not available")
		}
		return applicability.TrialApplicability(ctx, knID, branch, action, trial.Inputs)
	}
	trials, ok := r.ass.(interfaces.ActionTrialService)
	if !ok {
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails("action trials are not available")
	}
	return trials.TrialAction(ctx, knID, branch, action)
}
