// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/datapolicy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/identity"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/permdata"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/rowfilter"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authz"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/directory"
	internalrowfilter "github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/rowfilter"
	"github.com/openbkn-ai/bkn-foundry/comm-go/propertyaccess"
)

type dataPermissionsRequest struct {
	AccessorID             string                       `json:"accessor_id" binding:"required"`
	Items                  []dataPermissionsRequestItem `json:"items" binding:"required"`
	ExpectedDecisionDigest string                       `json:"expected_decision_digest,omitempty"`
}

type dataPermissionsRequestItem struct {
	propertyLevelsRequestItem
	ModelVersion string `json:"model_version"`
}

type dataPermissionsEntry struct {
	rowFilterResponseEntry
	Properties []permdata.PropertyDecision  `json:"properties"`
	BaseLevel  propertyaccess.Level         `json:"base_level"`
	Control    *datapolicy.ControlledObject `json:"control,omitempty"`
}

type dataPermissionsResponse struct {
	Entries        []dataPermissionsEntry `json:"entries"`
	DecisionDigest string                 `json:"decision_digest"`
}

// registerDataPermissions evaluates all requested object types together.
// The executor supplies the complete decision batch for one query, and may
// refresh the exact same batch with its previous digest when resuming a cursor.
func registerDataPermissions(group *gin.RouterGroup, enforcer *authz.Enforcer) {
	group.POST("/data-permissions", func(c *gin.Context) {
		var body dataPermissionsRequest
		if !bind(c, &body) {
			return
		}
		if !validDataPermissionsRequest(body) {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		var response dataPermissionsResponse
		err := enforcer.ReadDecisionSnapshot(c.Request.Context(), func(snapshot *authz.Enforcer, tx *gorm.DB) error {
			var err error
			response, err = resolveDataPermissions(c, snapshot, tx, body)
			return err
		})
		switch {
		case errors.Is(err, internalrowfilter.ErrCallerInvalid):
			replyPublicError(c, http.StatusForbidden)
		case errors.Is(err, datapolicy.ErrModelVersionMismatch), errors.Is(err, authz.ErrDecisionChanged):
			replyPublicError(c, http.StatusConflict)
		case err != nil:
			unavailableError(c, err)
		case body.ExpectedDecisionDigest != "" && body.ExpectedDecisionDigest != response.DecisionDigest:
			replyPublicError(c, http.StatusConflict)
		default:
			c.JSON(http.StatusOK, response)
		}
	})
}

func validDataPermissionsRequest(body dataPermissionsRequest) bool {
	// Reuse the existing object/property batch bounds and scalar vocabulary.
	legacy := propertyLevelsRequest{AccessorID: body.AccessorID}
	for _, item := range body.Items {
		if len(item.ModelVersion) > 128 {
			return false
		}
		legacy.Items = append(legacy.Items, item.propertyLevelsRequestItem)
	}
	// Combined decisions accept one complete query batch, including the full
	// supported object model (1000 properties). The legacy endpoint keeps its
	// smaller per-call bound.
	return validPropertyBatch(legacy, 1000, 10000, true)
}

func prepareDataPermissionRequest(ctx context.Context, enforcer *authz.Enforcer, db *gorm.DB, body dataPermissionsRequest) (datapolicy.Request, error) {
	enabled, err := enabledAccount(ctx, db, body.AccessorID)
	if err != nil {
		return datapolicy.Request{}, err
	}
	if !enabled {
		return datapolicy.Request{}, internalrowfilter.ErrCallerInvalid
	}
	active, err := identity.AccountAccessAtEdition(db.WithContext(ctx), body.AccessorID, enforcer.DecisionEdition())
	if err != nil {
		return datapolicy.Request{}, err
	}
	if !active {
		return datapolicy.Request{}, internalrowfilter.ErrCallerInvalid
	}
	caller, err := internalrowfilter.NewTrustedCallerResolver(directory.New(db), enforcer).Resolve(ctx, body.AccessorID)
	if err != nil {
		return datapolicy.Request{}, err
	}
	request := datapolicy.Request{
		Caller:        caller,
		Edition:       enforcer.DecisionEdition(),
		Properties:    permdata.Request{AccessorID: caller.UserID},
		ModelVersions: make(map[string]string, len(body.Items)),
		RelationPaths: datapolicy.RelationPathsFromContext(ctx),
	}
	refs := make([]authz.ResourceRef, 0, len(body.Items))
	for _, item := range body.Items {
		refs = append(refs, authz.ResourceRef{Type: "object_type", ID: item.ObjectTypeRef})
		request.ModelVersions[item.ObjectTypeRef] = item.ModelVersion
	}
	allowed, err := enforcer.FilterResourceOpsScoped(ctx, caller.UserID, refs, nil,
		[]string{"view_detail", "query_data"}, authz.VisibilityMatchAll, authz.ScopeEffective)
	if err != nil {
		return datapolicy.Request{}, err
	}
	base := make(map[string]propertyaccess.Level, len(allowed))
	for _, result := range allowed {
		base[result.ID] = basePropertyLevel(result.Operations)
	}
	for _, item := range body.Items {
		level := base[item.ObjectTypeRef]
		if !level.Valid() {
			level = propertyaccess.None
		}
		request.Properties.Items = append(request.Properties.Items, permdata.RequestItem{
			ObjectTypeRef: item.ObjectTypeRef, Properties: item.Properties, BaseLevel: level,
		})
	}
	return request, nil
}

func resolveDataPermissions(c *gin.Context, enforcer *authz.Enforcer, db *gorm.DB, body dataPermissionsRequest) (dataPermissionsResponse, error) {
	ctx := c.Request.Context()
	request, err := prepareDataPermissionRequest(ctx, enforcer, db, body)
	if err != nil {
		return dataPermissionsResponse{}, err
	}
	caller := request.Caller
	resolved, err := datapolicy.Resolve(ctx, db, request)
	if err != nil {
		return dataPermissionsResponse{}, err
	}
	response := dataPermissionsResponse{Entries: make([]dataPermissionsEntry, 0, len(body.Items))}
	for index, row := range resolved.Rows.Entries {
		item := request.Properties.Items[index]
		entry := dataPermissionsEntry{
			rowFilterResponseEntry: rowFilterResponseEntry{
				ObjectTypeRef: row.ObjectTypeRef, Predicate: rowFilterPredicateFor(row.Plan.Predicate),
				EffectiveRowFilterDigest: row.EffectiveRowFilterDigest,
			},
			Properties: resolved.Columns.Entries[index].Properties,
			BaseLevel:  item.BaseLevel,
		}
		if control, ok := resolved.Controls[item.ObjectTypeRef]; ok {
			entry.Control = &control
		}
		response.Entries = append(response.Entries, entry)
	}
	raw, err := json.Marshal(struct {
		Caller  rowfilter.Caller
		Edition string
		Models  map[string]string
		Entries []dataPermissionsEntry
	}{caller, string(request.Edition), request.ModelVersions, response.Entries})
	if err != nil {
		return dataPermissionsResponse{}, err
	}
	hash := sha256.Sum256(raw)
	response.DecisionDigest = "sha256:" + hex.EncodeToString(hash[:])
	return response, nil
}
