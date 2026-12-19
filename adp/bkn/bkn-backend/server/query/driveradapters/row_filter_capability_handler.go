// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/maskrule"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	rowfilter "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics/row_filter"
)

type rowFilterCapabilityRequest struct {
	ObjectTypeRef string `json:"object_type_ref"`
}

type rowFilterCapabilityProperty struct {
	DisplayName     string `json:"display_name"`
	Type            string `json:"type"`
	ExactFilterable bool   `json:"exact_filterable"`
}

type publishedPermissionProperty struct {
	DisplayName string `json:"display_name"`
	Type        string `json:"type"`
	Maskable    bool   `json:"maskable"`
}

type rowFilterCapabilityResponse struct {
	ObjectTypeRef string                                 `json:"object_type_ref"`
	Published     bool                                   `json:"published"`
	ModelVersion  string                                 `json:"model_version,omitempty"`
	AllProperties map[string]publishedPermissionProperty `json:"all_properties,omitempty"`
	Properties    map[string]rowFilterCapabilityProperty `json:"properties"`
}

// GetRowFilterCapabilities answers the narrow, server-to-server validation
// contract used before a row-filter policy is stored. "ExactFilterable" means
// the same mapped data property and scalar type are accepted by the existing
// row-filter compiler; it deliberately excludes logic and system properties.
func (r *restHandler) GetRowFilterCapabilities(c *gin.Context) {
	operatorID := strings.TrimSpace(c.GetHeader(interfaces.HTTP_HEADER_ACCOUNT_ID))
	operatorType := strings.TrimSpace(c.GetHeader(interfaces.HTTP_HEADER_ACCOUNT_TYPE))
	if operatorID == "" || operatorType != "user" {
		rest.ReplyError(c, httperrors.NewHTTPError(c, http.StatusForbidden, httperrors.PublicError_Forbidden))
		return
	}
	var request rowFilterCapabilityRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		rest.ReplyError(c, httperrors.NewHTTPError(c, http.StatusBadRequest, oerrors.OntologyQuery_ObjectType_InvalidParameter))
		return
	}
	parts := strings.Split(strings.TrimSpace(request.ObjectTypeRef), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		rest.ReplyError(c, httperrors.NewHTTPError(c, http.StatusBadRequest, oerrors.OntologyQuery_ObjectType_InvalidParameter))
		return
	}
	if r.oma == nil {
		rest.ReplyError(c, httperrors.NewHTTPError(c, http.StatusServiceUnavailable, oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed))
		return
	}
	ctx := context.WithValue(c, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: operatorID, Type: operatorType})
	pin, err := interfaces.NewKNVersionPin(interfaces.KNVersionRunning, "")
	if err != nil {
		rest.ReplyError(c, httperrors.NewHTTPError(c, http.StatusServiceUnavailable, oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed))
		return
	}
	ctx = interfaces.WithKNVersionPin(ctx, pin)
	objectType, exists, err := r.oma.GetObjectType(ctx, parts[0], interfaces.MAIN_BRANCH, parts[1])
	if err != nil {
		rest.ReplyError(c, httperrors.NewHTTPError(c, http.StatusServiceUnavailable, oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed))
		return
	}
	if !exists || (objectType.KNID != "" && objectType.KNID != parts[0]) {
		c.JSON(http.StatusOK, rowFilterCapabilityResponse{ObjectTypeRef: request.ObjectTypeRef, Properties: map[string]rowFilterCapabilityProperty{}})
		return
	}
	response := rowFilterCapabilityForObjectType(request.ObjectTypeRef, objectType)
	response.ModelVersion, err = interfaces.DataPolicyModelVersion(ctx, objectType)
	if err != nil {
		rest.ReplyError(c, httperrors.NewHTTPError(c, http.StatusServiceUnavailable, oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed))
		return
	}
	c.JSON(http.StatusOK, response)
}

func rowFilterCapabilityForObjectType(objectTypeRef string, objectType interfaces.ObjectType) rowFilterCapabilityResponse {
	response := rowFilterCapabilityResponse{
		ObjectTypeRef: objectTypeRef,
		// Looking up a model from MAIN is the publication boundary. Index status
		// is deliberately not used here: both OpenSearch and resource-backed
		// object types must prove exact filtering at the property level instead.
		Published:     true,
		Properties:    map[string]rowFilterCapabilityProperty{},
		AllProperties: map[string]publishedPermissionProperty{},
	}
	for _, property := range objectType.DataProperties {
		response.AllProperties[property.Name] = publishedPermissionProperty{DisplayName: property.DisplayName, Type: property.Type, Maskable: maskrule.Validate(property.Type, property.MaskRule) == nil}
		valueType, supported := rowfilter.ExactFilterValueType(property)
		if !supported {
			continue
		}
		response.Properties[property.Name] = rowFilterCapabilityProperty{
			DisplayName:     property.DisplayName,
			Type:            valueType,
			ExactFilterable: true,
		}
	}
	return response
}
