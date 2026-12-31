// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"net/http"
	"slices"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// GetObjectTypeDeletionImpact answers what to know before an object type is deleted.
func (r *restHandler) GetObjectTypeDeletionImpact(c *gin.Context) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()
	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: visitor.ID, Type: string(visitor.Type)})
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))
	knID, otID := c.Param("kn_id"), c.Param("ot_ids")
	// A deletion in a versioned network changes its draft, so the draft is what counts, also when the
	// request does not name it. Reading that takes more than reading the network, and only the
	// resolution of a read checks it.
	unnamed := c.Query("kn_version") != interfaces.DRAFT_BRANCH
	resolved, ok := r.resolveRead(&ctx, c, knID, unnamed)
	if !ok {
		return
	}
	if unnamed && resolved.Branch == interfaces.DRAFT_BRANCH && r.kvs != nil {
		if _, err := r.kvs.ResolveBranch(ctx, knID, interfaces.KNBranchRequest{Branch: interfaces.DRAFT_BRANCH}); err != nil {
			replyKNVersionError(c, err)
			return
		}
	}
	impact, err := r.objectTypeDeletionImpact(ctx, knID, resolved.Branch, otID)
	if err != nil {
		replyKNVersionError(c, err)
		return
	}
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, impact)
}

func (r *restHandler) objectTypeDeletionImpact(ctx context.Context, knID, branch, otID string) (*interfaces.ObjectTypeDeletionImpact, error) {
	// The Dataset comes first: it checks that the object type exists and that the caller may see it.
	dataset, err := r.ots.GetBoundDataset(ctx, knID, branch, otID)
	if err != nil {
		return nil, err
	}
	impact := &interfaces.ObjectTypeDeletionImpact{
		RelationTypes: []*interfaces.ObjectTypeUser{}, ActionTypes: []*interfaces.ObjectTypeUser{}, Dataset: dataset,
	}
	relationTypes, err := r.boundRelationTypes(ctx, knID, branch, []string{otID})
	if err != nil {
		return nil, err
	}
	for _, relationType := range relationTypes {
		impact.RelationTypes = append(impact.RelationTypes, &interfaces.ObjectTypeUser{
			ID: relationType.RTID, Name: relationType.RTName, BlocksDeletion: true,
		})
	}
	if r.ats == nil || !r.dynamicModelAvailable() {
		return impact, nil
	}
	actionTypes, _, err := r.ats.ListActionTypes(ctx, interfaces.ActionTypesQueryParams{
		KNID: knID, Branch: branch, PaginationQueryParameters: interfaces.PaginationQueryParameters{Limit: -1},
	})
	if err != nil {
		return nil, err
	}
	for _, actionType := range actionTypes {
		bound := actionType.ObjectTypeID == otID
		if bound || slices.ContainsFunc(actionType.ImpactContracts, func(contract interfaces.ImpactContractItem) bool {
			return contract.ObjectTypeID == otID
		}) {
			impact.ActionTypes = append(impact.ActionTypes, &interfaces.ObjectTypeUser{
				ID: actionType.ATID, Name: actionType.ATName, BlocksDeletion: bound,
			})
		}
	}
	return impact, nil
}

// boundRelationTypes are the relation types to delete before the object types.
func (r *restHandler) boundRelationTypes(ctx context.Context, knID, branch string, otIDs []string) ([]*interfaces.RelationType, error) {
	relationTypes, _, err := r.rts.ListRelationTypes(ctx, interfaces.RelationTypesQueryParams{
		KNID:                      knID,
		Branch:                    branch,
		BoundObjectTypeIDs:        otIDs,
		PaginationQueryParameters: interfaces.PaginationQueryParameters{Limit: -1},
	})
	if err != nil {
		return nil, err
	}
	// A relation type a kind keeps for an object type being deleted goes with it.
	return r.withoutKindRelations(ctx, knID, branch, otIDs, relationTypes)
}

// GetDataResourceUsages lists the object types and relation types that use a data resource.
func (r *restHandler) GetDataResourceUsages(c *gin.Context) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()
	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: visitor.ID, Type: string(visitor.Type)})
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))
	usages, err := r.ots.GetDataResourceUsages(ctx, c.Param("resource_id"))
	if err != nil {
		replyKNVersionError(c, err)
		return
	}
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, usages)
}

// datasetToDelete is the Dataset a request with delete_dataset=true deletes together with the object
// type; nil without that parameter.
func (r *restHandler) datasetToDelete(ctx context.Context, c *gin.Context, knID, branch string, otIDs []string) (*interfaces.BoundDataset, error) {
	value := c.DefaultQuery("delete_dataset", "false")
	invalid := func(key string, args map[string]any) error {
		text, err := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail."+key, args)
		if err != nil {
			logger.Errorf("localized message rendering failed: %v", err)
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(text)
	}
	wanted, err := strconv.ParseBool(value)
	switch {
	case err != nil:
		return nil, invalid("DeleteDatasetInvalid", map[string]any{"value": value})
	case !wanted:
		return nil, nil
	case len(otIDs) != 1:
		return nil, invalid("DeleteDatasetOneOnly", nil)
	}
	return r.ots.DatasetToDelete(ctx, knID, branch, otIDs[0])
}
