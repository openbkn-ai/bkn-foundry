// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package drivenadapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
)

// ErrCallerTokenMissing indicates that a public caller token is absent from context.
var (
	ErrCallerTokenMissing    = fmt.Errorf("caller token is required for execution-factory authorization")
	ErrCallerIdentityMissing = fmt.Errorf("trusted caller identity is required for execution-factory authorization")
)

func (o *operatorIntegrationClient) callerAuthorizationHeader(
	ctx context.Context, operationName string,
) (map[string]string, error) {
	header := o.skillHeader(ctx, operationName)
	token, ok := common.GetRawTokenFromCtx(ctx)
	if !ok {
		return nil, infraErr.DefaultHTTPError(ctx, http.StatusUnauthorized, ErrCallerTokenMissing.Error())
	}
	header["Authorization"] = "Bearer " + token
	// An execution credential is accepted by the Execution Factory only for the network it was
	// issued for, which the request names.
	if auth, ok := common.GetAccountAuthContextFromCtx(ctx); ok && auth != nil && auth.TokenInfo != nil && auth.TokenInfo.DelegatedKnID != "" {
		header[executionKnHeader] = auth.TokenInfo.DelegatedKnID
	}
	return header, nil
}

// executionKnHeader names, to the Execution Factory, the knowledge network a call made with an
// execution credential acts on.
const executionKnHeader = "X-Kn-ID"

// capabilityAuthorizationHeader authenticates a caller-scoped Execution
// Factory request. Public traffic forwards the original bearer token; internal
// traffic carries the trusted account headers already produced by skillHeader.
func (o *operatorIntegrationClient) capabilityAuthorizationHeader(
	ctx context.Context, operationName string,
) (map[string]string, error) {
	if _, ok := common.GetRawTokenFromCtx(ctx); ok {
		return o.callerAuthorizationHeader(ctx, operationName)
	}
	if common.IsPublicAPIFromCtx(ctx) {
		return o.callerAuthorizationHeader(ctx, operationName)
	}
	authContext, ok := common.GetAccountAuthContextFromCtx(ctx)
	if !ok || strings.TrimSpace(authContext.AccountID) == "" || strings.TrimSpace(string(authContext.AccountType)) == "" {
		return nil, infraErr.DefaultHTTPError(ctx, http.StatusUnauthorized, ErrCallerIdentityMissing.Error())
	}
	return o.skillHeader(ctx, operationName), nil
}

func capabilityURI(ctx context.Context, publicURI, internalURI string) string {
	if _, ok := common.GetRawTokenFromCtx(ctx); ok || common.IsPublicAPIFromCtx(ctx) {
		return publicURI
	}
	return internalURI
}

// executionFactoryError reads the code and localized description from an
// Execution Factory error body. Both are empty when the body is not its envelope,
// for example a gateway page.
func executionFactoryError(err error) (code, description string) {
	var he *infraErr.DependencyError
	if !errors.As(err, &he) || len(he.Body) == 0 {
		return "", ""
	}
	var envelope struct {
		Code        string `json:"error_code"`
		LegacyCode  string `json:"code"`
		Description string `json:"description"`
	}
	if json.Unmarshal(he.Body, &envelope) != nil {
		return "", ""
	}
	if envelope.Code == "" {
		envelope.Code = envelope.LegacyCode
	}
	return envelope.Code, envelope.Description
}

// skillHeader builds outbound account and trace headers.
func (o *operatorIntegrationClient) skillHeader(ctx context.Context, operationName string) map[string]string {
	return common.GetHeaderForChildOperation(ctx, operationName, 1)
}
