// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package errors defines service error codes.
package errors

import (
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/locale"
)

// Public error codes available to all service modules.
const (
	// 400
	OntologyQuery_InvalidParameter_Condition      = "OntologyQuery.InvalidParameter.Condition"
	OntologyQuery_InvalidParameter_OverrideMethod = "OntologyQuery.InvalidParameter.OverrideMethod"
	OntologyQuery_NullParameter_OverrideMethod    = "OntologyQuery.NullParameter.OverrideMethod"

	// 406
	OntologyQuery_InvalidRequestHeader_ContentType = "OntologyQuery.InvalidRequestHeader.ContentType"

	// Permission
	OntologyQuery_InternalError_CheckPermissionFailed = "OntologyQuery.InternalError.CheckPermissionFailed"
	OntologyQuery_Proxy_BindingInvalid                = "OntologyQuery.Proxy.BindingInvalid"
	OntologyQuery_Proxy_Disabled                      = "OntologyQuery.Proxy.Disabled"
	OntologyQuery_Proxy_MappingNotFound               = "OntologyQuery.Proxy.MappingNotFound"
	OntologyQuery_Proxy_PermissionDenied              = "OntologyQuery.Proxy.PermissionDenied"
	OntologyQuery_Proxy_SyncFailed                    = "OntologyQuery.Proxy.SyncFailed"
	OntologyQuery_Proxy_SyncPending                   = "OntologyQuery.Proxy.SyncPending"
	OntologyQuery_Proxy_Unavailable                   = "OntologyQuery.Proxy.Unavailable"
	// OntologyQuery_InternalError_CreateResourcesFailed = "OntologyQuery.InternalError.CreateResourcesFailed"
	// OntologyQuery_InternalError_DeleteResourcesFailed = "OntologyQuery.InternalError.DeleteResourcesFailed"
	// OntologyQuery_InternalError_FilterResourcesFailed = "OntologyQuery.InternalError.FilterResourcesFailed"
	// OntologyQuery_InternalError_UpdateResourceFailed  = "OntologyQuery.InternalError.UpdateResourceFailed"
	// OntologyQuery_InternalError_MQPublishMsgFailed    = "OntologyQuery.InternalError.MQPublishMsgFailed"

	// 500
	OntologyQuery_InternalError                                = "OntologyQuery.InternalError"
	OntologyQuery_InternalError_MarshalDataFailed              = "OntologyQuery.InternalError.MarshalDataFailed"
	OntologyQuery_InternalError_UnMarshalDataFailed            = "OntologyQuery.InternalError.UnMarshalDataFailed"
	OntologyQuery_InternalError_SearchDataFromOpensearchFailed = "OntologyQuery.InternalError.SearchDataFromOpensearchFailed"
)

var (
	errCodeList = []string{
		// --- Public error codes ---
		// 400
		OntologyQuery_InvalidParameter_Condition,
		OntologyQuery_InvalidParameter_OverrideMethod,
		OntologyQuery_NullParameter_OverrideMethod,

		// permission
		OntologyQuery_InternalError_CheckPermissionFailed,
		OntologyQuery_Proxy_BindingInvalid,
		OntologyQuery_Proxy_Disabled,
		OntologyQuery_Proxy_MappingNotFound,
		OntologyQuery_Proxy_PermissionDenied,
		OntologyQuery_Proxy_SyncFailed,
		OntologyQuery_Proxy_SyncPending,
		OntologyQuery_Proxy_Unavailable,
		// OntologyQuery_InternalError_CreateResourcesFailed,
		// OntologyQuery_InternalError_DeleteResourcesFailed,
		// OntologyQuery_InternalError_FilterResourcesFailed,
		// OntologyQuery_InternalError_UpdateResourceFailed,
		// OntologyQuery_InternalError_MQPublishMsgFailed,

		// 406
		OntologyQuery_InvalidRequestHeader_ContentType,

		// 500
		OntologyQuery_InternalError,
		OntologyQuery_InternalError_MarshalDataFailed,
		OntologyQuery_InternalError_UnMarshalDataFailed,
		OntologyQuery_InternalError_SearchDataFromOpensearchFailed,
	}
)

// init prepares messages before registering service error codes.
func init() {
	locale.Register()

	httperrors.Register(errCodeList)
	httperrors.Register(objectTypeErrCodeList)
	httperrors.Register(knowledgeNetworkErrCodeList)
	httperrors.Register(actionExecutionErrCodeList)
	httperrors.Register(actionTypeErrCodeList)
	httperrors.Register(riskTypeErrCodeList)
	httperrors.Register(knVersionErrCodeList)
	httperrors.Register(metricErrCodeList)
}
