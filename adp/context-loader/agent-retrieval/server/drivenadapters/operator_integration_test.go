// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package drivenadapters

import (
	"context"
	"errors"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/smartystreets/goconvey/convey"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/mocks"
)

// TestGetToolDetail_Success test GetToolDetail success scenario.
func TestGetToolDetail_Success(t *testing.T) {
	convey.Convey("TestGetToolDetail_Success", t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockLogger := mocks.NewMockLogger(ctrl)
		mockHTTPClient := mocks.NewMockHTTPClient(ctrl)

		mockLogger.EXPECT().WithContext(gomock.Any()).Return(mockLogger).AnyTimes()
		mockLogger.EXPECT().Debugf(gomock.Any(), gomock.Any()).AnyTimes()

		client := &operatorIntegrationClient{
			logger:     mockLogger,
			baseURL:    "http://localhost:8080/api/agent-operator-integration",
			httpClient: mockHTTPClient,
		}

		ctx := common.SetLanguageToCtx(
			common.SetRawTokenToCtx(context.Background(), "caller-token"), i18n.AmericanEnglish)
		req := &interfaces.GetToolDetailRequest{
			BoxID:  "box-001",
			ToolID: "tool-001",
		}

		// Mock a successful HTTP response.
		mockHTTPClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(200, map[string]interface{}{
				"tool_id":     "tool-001",
				"name":        "测试工具",
				"description": "工具描述",
				"status":      "enabled",
				"metadata": map[string]interface{}{
					"version":  "1.0.0",
					"api_spec": map[string]interface{}{},
					"path":     "/test",
					"method":   "POST",
				},
			}, nil)

		resp, err := client.GetToolDetail(ctx, req)
		convey.So(err, convey.ShouldBeNil)
		convey.So(resp, convey.ShouldNotBeNil)
		convey.So(resp.ToolID, convey.ShouldEqual, "tool-001")
		convey.So(resp.Name, convey.ShouldEqual, "测试工具")
	})
}

// TestGetToolDetail_HTTPError test GetToolDetail HTTP error.
func TestGetToolDetail_HTTPError(t *testing.T) {
	convey.Convey("TestGetToolDetail_HTTPError", t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockLogger := mocks.NewMockLogger(ctrl)
		mockHTTPClient := mocks.NewMockHTTPClient(ctrl)

		mockLogger.EXPECT().WithContext(gomock.Any()).Return(mockLogger).AnyTimes()
		mockLogger.EXPECT().Debugf(gomock.Any(), gomock.Any()).AnyTimes()
		mockLogger.EXPECT().Errorf(gomock.Any(), gomock.Any()).AnyTimes()

		client := &operatorIntegrationClient{
			logger:     mockLogger,
			baseURL:    "http://localhost:8080/api/agent-operator-integration",
			httpClient: mockHTTPClient,
		}

		ctx := common.SetLanguageToCtx(
			common.SetRawTokenToCtx(context.Background(), "caller-token"), i18n.AmericanEnglish)
		req := &interfaces.GetToolDetailRequest{
			BoxID:  "box-001",
			ToolID: "tool-001",
		}

		// Mock an HTTP error.
		mockHTTPClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(0, nil, errors.New("connection refused"))

		_, err := client.GetToolDetail(ctx, req)
		convey.So(err, convey.ShouldNotBeNil)
		httpErr, ok := err.(*httperrors.HTTPError)
		convey.So(ok, convey.ShouldBeTrue)
		convey.So(httpErr.ErrorDetails, convey.ShouldEqual, "Unable to retrieve the tool details.")
	})
}

// TestGetMCPToolDetail_Success test GetMCPToolDetail success scenario.
// TestGetMCPToolDetail_NotFound test GetMCPToolDetail tool not found.
// TestGetMCPToolDetail_HTTPError test GetMCPToolDetail HTTP error.
// TestCallMCPTool_Success test CallMCPTool success scenario.
// TestCallMCPTool_HTTPError test CallMCPTool HTTP error.
