// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package vega_backend

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
)

// indexSyncAccess runs Vega key builds for action index sync as the caller.
type indexSyncAccess struct {
	httpClient rest.HTTPClient
	baseURL    string
}

func NewIndexSyncAccess(setting *common.AppSetting) interfaces.ActionIndexSyncBackend {
	return &indexSyncAccess{httpClient: common.NewHTTPClient(), baseURL: setting.VegaBackendUrl}
}

func (v *indexSyncAccess) CreateKeyBuild(ctx context.Context, resourceID string, keys []map[string]any) (string, error) {
	headers, err := callerHeaders(ctx)
	if err != nil {
		return "", err
	}
	code, body, err := v.httpClient.PostNoUnmarshal(ctx, v.baseURL+"/build-tasks", headers, map[string]any{
		"resource_id": resourceID, "mode": "batch", "execute_type": "keys", "keys": keys,
	})
	if err != nil {
		return "", fmt.Errorf("create keys build request failed: %w", err)
	}
	if code != http.StatusCreated {
		return "", interfaces.NewVegaDownstreamError(code, "")
	}
	var response struct {
		ID string `json:"id"`
	}
	if err := jsoncodec.Unmarshal(body, &response); err != nil {
		return "", err
	}
	if response.ID == "" {
		return "", fmt.Errorf("keys build response is missing its task id")
	}
	return response.ID, nil
}

func (v *indexSyncAccess) GetKeyBuild(ctx context.Context, taskID string) (string, error) {
	headers, err := callerHeaders(ctx)
	if err != nil {
		return "", err
	}
	code, body, err := v.httpClient.GetNoUnmarshal(ctx, v.baseURL+"/build-tasks/"+url.PathEscape(taskID), nil, headers)
	if err != nil {
		return "", fmt.Errorf("read keys build request failed: %w", err)
	}
	if code != http.StatusOK {
		return "", interfaces.NewVegaDownstreamError(code, "")
	}
	var response struct {
		Status      string `json:"status"`
		ExecuteType string `json:"execute_type"`
	}
	if err := jsoncodec.Unmarshal(body, &response); err != nil {
		return "", err
	}
	if response.ExecuteType != "keys" {
		return "", fmt.Errorf("build task is not a keys task")
	}
	return response.Status, nil
}

func (v *indexSyncAccess) RetryKeyBuild(ctx context.Context, taskID string) error {
	headers, err := callerHeaders(ctx)
	if err != nil {
		return err
	}
	code, _, err := v.httpClient.PostNoUnmarshal(ctx, v.baseURL+"/build-tasks/"+url.PathEscape(taskID)+"/start", headers, map[string]any{"reset": false})
	if err != nil {
		return fmt.Errorf("retry keys build request failed: %w", err)
	}
	if code != http.StatusAccepted {
		return interfaces.NewVegaDownstreamError(code, "")
	}
	return nil
}
