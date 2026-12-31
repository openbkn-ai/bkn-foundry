// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/licverify"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/datapolicy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/permdata"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/rowfilter"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authz"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
)

type dataPermissionManagementServices struct {
	enforcer  *authz.Enforcer
	db        *gorm.DB
	published RowFilterPublishedObjectTypeResolver
}

func (s dataPermissionManagementServices) ResolvePublishedObjectType(ctx context.Context, operatorID, ref string) (rowfilter.PublishedObjectType, error) {
	if s.published == nil {
		return rowfilter.PublishedObjectType{}, errors.New("published model service unavailable")
	}
	return s.published.ResolvePublishedObjectType(ctx, operatorID, ref)
}
func (s dataPermissionManagementServices) GrantSubjectExists(ctx context.Context, kind, id string) (bool, error) {
	return grantSubjectExists(ctx, s.db, kind, id)
}
func (s dataPermissionManagementServices) Preview(ctx context.Context, subjectID, ref, version string, properties []string, resolver datapolicy.Resolver) (datapolicy.Response, error) {
	body := dataPermissionsRequest{AccessorID: subjectID, Items: []dataPermissionsRequestItem{{
		propertyLevelsRequestItem: propertyLevelsRequestItem{ObjectTypeRef: ref, Properties: properties},
		ModelVersion:              version,
	}}}
	if !validDataPermissionsRequest(body) {
		return datapolicy.Response{}, errors.New("invalid preview model")
	}
	var result datapolicy.Response
	ctx = datapolicy.WithPreviewBase(ctx, resolver)
	err := s.enforcer.ReadDecisionSnapshot(ctx, func(snapshot *authz.Enforcer, tx *gorm.DB) error {
		request, err := prepareDataPermissionRequest(ctx, snapshot, tx, body)
		if err != nil {
			return err
		}
		result, err = datapolicy.ResolvePreview(ctx, tx, request, resolver)
		if err != nil {
			return err
		}
		result.BaseOperations, err = snapshot.AllowedOpsContext(ctx, subjectID, "object_type", ref, datapolicy.BaseOperations())
		return err
	})
	return result, err
}

type dataPermissionOperatorKey struct{}

func dataPermissionManagementGate(c *gin.Context) {
	if !entitlement.AtLeast(licverify.EditionEnterprise) {
		c.Abort()
		c.Data(http.StatusNotFound, gin.MIMEPlain, []byte("404 page not found"))
		return
	}
	c.Next()
}

// A whole configuration can affect several objects and subjects. Until a
// delegated scope can be proved for every affected subject, management
// requires the existing platform-level authorization permissions.
func registerDataPermissionManagement(group *gin.RouterGroup, e *authz.Enforcer, db *gorm.DB, published RowFilterPublishedObjectTypeResolver) {
	handler := datapolicy.ManagementHandler(dataPermissionManagementServices{enforcer: e, db: db, published: published}, func(r *http.Request) string {
		id, _ := r.Context().Value(dataPermissionOperatorKey{}).(string)
		return id
	})
	if handler == nil {
		return
	}
	serve := func(c *gin.Context) {
		ctx := context.WithValue(c.Request.Context(), dataPermissionOperatorKey{}, c.GetString(ctxAccessorID))
		if c.Request.Method == http.MethodPut {
			setAuditOperation(c, "update", "data-permission-draft", "automatic data permission draft")
		}
		if c.Request.Method == http.MethodPost && (c.FullPath() == "/api/safe/v1/admin/data-permission/publish" || c.FullPath() == "/api/safe/v1/admin/data-permission/authorization") {
			setAuditOperation(c, "publish", "data-permission-configuration", "automatic data permission configuration")
		}
		handler.ServeHTTP(c.Writer, c.Request.WithContext(ctx))
	}
	view := RequirePermission(e, "admin-authz", "view")
	grant := RequirePermission(e, "admin-authz", "grant")
	revoke := RequirePermission(e, "admin-authz", "revoke")
	group.GET("/data-permission/draft", view, serve)
	group.GET("/data-permission/published", view, serve)
	group.GET("/data-permission/model", view, serve)
	group.GET("/data-permission/directory", view, serve)
	group.POST("/data-permission/relation-model", grant, revoke, serve)
	group.POST("/data-permission/validate", grant, revoke, serve)
	group.PUT("/data-permission/draft", grant, revoke, serve)
	group.POST("/data-permission/publish", grant, revoke, serve)
	group.POST("/data-permission/authorization", grant, revoke, serve)
	group.POST("/data-permission/preview", view, RequirePermission(e, "admin-user", "view"), serve)
}

func effectiveCombinedProperties(ctx context.Context, e *authz.Enforcer, subjectID, ref, version string, names []string) (permdata.Response, error) {
	body := dataPermissionsRequest{AccessorID: subjectID, Items: []dataPermissionsRequestItem{{
		propertyLevelsRequestItem: propertyLevelsRequestItem{ObjectTypeRef: ref, Properties: names}, ModelVersion: version,
	}}}
	if !validDataPermissionsRequest(body) {
		return permdata.Response{}, errors.New("invalid property projection request")
	}
	var response permdata.Response
	err := e.ReadDecisionSnapshot(ctx, func(snapshot *authz.Enforcer, tx *gorm.DB) error {
		request, err := prepareDataPermissionRequest(ctx, snapshot, tx, body)
		if err != nil {
			return err
		}
		decision, err := datapolicy.Resolve(ctx, tx, request)
		if err != nil {
			return err
		}
		response = decision.Columns
		return nil
	})
	return response, err
}
