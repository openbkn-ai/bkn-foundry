// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/relation_permission"
)

// ResolveDataPermissionRelations is deliberately mounted on the trusted
// internal API, never on the public data-query API. Safe supplies the actor
// and published authorization rule, rather than accepting a caller's path.
func (r *restHandler) ResolveDataPermissionRelations(c *gin.Context) {
	if !entitlement.AtLeast(licverify.EditionEnterprise) {
		c.Status(http.StatusNotFound)
		return
	}
	actor := c.GetHeader(interfaces.HTTP_HEADER_ACCOUNT_ID)
	if actor == "" || c.GetHeader(interfaces.HTTP_HEADER_ACCOUNT_TYPE) != "user" {
		c.Status(http.StatusForbidden)
		return
	}
	var req relation_permission.Request
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Status(http.StatusBadRequest)
		return
	}
	proxy, ok := r.kns.(interfaces.KNProxyBindingResolver)
	if !ok {
		c.Status(http.StatusServiceUnavailable)
		return
	}
	ctx := context.WithValue(c.Request.Context(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: actor, Type: "user"})
	service := relation_permission.Service{Objects: r.ots, Relations: logics.RTA, Permissions: permission.NewPermissionService(r.appSetting), Proxies: proxy, Vega: logics.VBA}
	response, err := service.Resolve(ctx, req)
	if err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, relation_permission.ErrInvalidPath) {
			status = http.StatusConflict
		}
		if errors.Is(err, relation_permission.ErrBudget) {
			status = http.StatusUnprocessableEntity
		}
		c.JSON(status, gin.H{"code": "DATA_PERMISSION_RELATION_UNAVAILABLE"})
		return
	}
	c.JSON(http.StatusOK, response)
}
