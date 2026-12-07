// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/visitor"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
)

func proxyRequestContext(c *gin.Context) (context.Context, string) {
	actor := visitor.GenerateVisitor(c)
	account := interfaces.AccountInfo{ID: actor.ID, Type: string(actor.Type)}
	return context.WithValue(c.Request.Context(), interfaces.ACCOUNT_INFO_KEY, account), actor.ID
}

func (r *restHandler) proxyOAuthRequestContext(c *gin.Context) (context.Context, string, bool) {
	actor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return nil, "", false
	}
	account := interfaces.AccountInfo{ID: actor.ID, Type: string(actor.Type)}
	return context.WithValue(i18n.GetLanguageCtx(c), interfaces.ACCOUNT_INFO_KEY, account), actor.ID, true
}

func (r *restHandler) GetKNProxy(c *gin.Context) {
	ctx, _ := proxyRequestContext(c)
	mapping, err := r.kns.GetKNProxy(ctx, c.Param("kn_id"))
	if err != nil {
		rest.ReplyError(c, err.(*httperrors.HTTPError))
		return
	}
	rest.ReplyOK(c, http.StatusOK, mapping)
}

func (r *restHandler) GetKNProxyByEx(c *gin.Context) {
	ctx, _, ok := r.proxyOAuthRequestContext(c)
	if !ok {
		return
	}
	mapping, err := r.kns.GetGovernedKNProxy(ctx, c.Param("kn_id"))
	if err != nil {
		rest.ReplyError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusOK, mapping)
}

func (r *restHandler) ListKNProxiesByEx(c *gin.Context) {
	ctx, _, ok := r.proxyOAuthRequestContext(c)
	if !ok {
		return
	}
	mappings, err := r.kns.ListGovernedKNProxies(ctx)
	if err != nil {
		rest.ReplyError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusOK, mappings)
}

func (r *restHandler) ResolveKNProxyBinding(c *gin.Context) {
	ctx, _ := proxyRequestContext(c)
	var binding interfaces.KNProxyBinding
	if err := c.ShouldBindJSON(&binding); err != nil {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			berrors.BknBackend_KnowledgeNetwork_InvalidParameter).WithErrorDetails("invalid proxy binding request"))
		return
	}
	if !r.proxyBranchReadable(ctx, c, c.Param("kn_id")) {
		return
	}
	mapping, err := r.kns.ResolveKNProxyBinding(ctx, c.Param("kn_id"), binding)
	if err != nil {
		rest.ReplyError(c, err.(*httperrors.HTTPError))
		return
	}
	rest.ReplyOK(c, http.StatusOK, mapping)
}

func (r *restHandler) RetryKNProxySync(c *gin.Context) {
	ctx, _ := proxyRequestContext(c)
	r.retryKNProxySync(c, ctx, false)
}

func (r *restHandler) RetryKNProxySyncByEx(c *gin.Context) {
	ctx, _, ok := r.proxyOAuthRequestContext(c)
	if !ok {
		return
	}
	r.retryKNProxySync(c, ctx, true)
}

func (r *restHandler) retryKNProxySync(c *gin.Context, ctx context.Context, sanitize bool) {
	mapping, err := r.kns.RetryKNProxySync(ctx, c.Param("kn_id"))
	if err != nil {
		rest.ReplyError(c, err)
		return
	}
	if sanitize {
		rest.ReplyOK(c, http.StatusOK, interfaces.NewKNProxyGovernanceView(mapping))
		return
	}
	rest.ReplyOK(c, http.StatusOK, mapping)
}

func (r *restHandler) PlanKNProxySync(c *gin.Context) {
	ctx, _ := proxyRequestContext(c)
	r.planKNProxySync(c, ctx)
}

func (r *restHandler) PlanKNProxySyncByEx(c *gin.Context) {
	ctx, _, ok := r.proxyOAuthRequestContext(c)
	if !ok {
		return
	}
	r.planKNProxySync(c, ctx)
}

func (r *restHandler) planKNProxySync(c *gin.Context, ctx context.Context) {
	plan, err := r.kns.PlanKNProxySync(ctx, c.Param("kn_id"))
	if err != nil {
		rest.ReplyError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusOK, plan)
}

func (r *restHandler) FinalizeKNProxyDeletion(c *gin.Context) {
	ctx, _ := proxyRequestContext(c)
	if err := r.kns.FinalizeKNProxyDeletion(ctx, c.Param("kn_id")); err != nil {
		rest.ReplyError(c, err.(*httperrors.HTTPError))
		return
	}
	c.Status(http.StatusNoContent)
}

func (r *restHandler) ReconcileKNProxies(c *gin.Context) {
	ctx, requestedBy := proxyRequestContext(c)
	r.reconcileKNProxies(c, ctx, requestedBy, false)
}

func (r *restHandler) ReconcileKNProxiesByEx(c *gin.Context) {
	ctx, requestedBy, ok := r.proxyOAuthRequestContext(c)
	if !ok {
		return
	}
	r.reconcileKNProxies(c, ctx, requestedBy, true)
}

func (r *restHandler) reconcileKNProxies(c *gin.Context, ctx context.Context, requestedBy string, sanitize bool) {
	report, err := r.kns.ReconcileKNProxies(ctx, requestedBy)
	if err != nil {
		rest.ReplyError(c, err)
		return
	}
	if sanitize {
		rest.ReplyOK(c, http.StatusOK, interfaces.NewKNProxyGovernanceReconcileReport(report))
		return
	}
	rest.ReplyOK(c, http.StatusOK, report)
}

// proxyBranchReadable checks the branch a proxy read is for: main, or a version that has not
// been purged. A query pins the running version when it starts, and that version may become a
// history version before the query asks, so history versions are accepted too. The draft is read
// as the caller only.
func (r *restHandler) proxyBranchReadable(ctx context.Context, c *gin.Context, knID string) bool {
	branch := c.Query("branch")
	if branch == "" || branch == interfaces.MAIN_BRANCH {
		return true
	}
	n, err := strconv.Atoi(strings.TrimPrefix(branch, "v"))
	if !strings.HasPrefix(branch, "v") || err != nil || n <= 0 {
		replyKNVersionError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KNVersion_InvalidVersion).
			WithErrorDetails("a proxy read is for main or a version branch v<N>"))
		return false
	}
	req := interfaces.KNBranchRequest{KNVersion: strconv.Itoa(n)}
	if r.versioningEntitled != nil && !r.versioningEntitled() {
		if _, err := logics.ResolvePublishedBranch(ctx, knID, req); err != nil {
			replyKNVersionError(c, err)
			return false
		}
		return true
	}
	if r.kvs == nil {
		replyKNVersionError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KNVersion_InvalidVersion))
		return false
	}
	if _, err := r.kvs.ResolveBranch(ctx, knID, req); err != nil {
		replyKNVersionError(c, err)
		return false
	}
	return true
}
