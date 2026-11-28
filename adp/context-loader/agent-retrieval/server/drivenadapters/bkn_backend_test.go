// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package drivenadapters

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/smartystreets/goconvey/convey"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/mocks"
)

// TestSearchObjectTypes_Success test SearchObjectTypes success scenario.
func TestSearchObjectTypes_Success(t *testing.T) {
	convey.Convey("TestSearchObjectTypes_Success", t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockLogger := mocks.NewMockLogger(ctrl)
		mockHTTPClient := mocks.NewMockHTTPClient(ctrl)

		mockLogger.EXPECT().WithContext(gomock.Any()).Return(mockLogger).AnyTimes()

		client := &bknBackendAccess{
			logger:     mockLogger,
			baseURL:    "http://localhost:8080/api/bkn-backend",
			httpClient: mockHTTPClient,
		}

		ctx := context.Background()
		req := &interfaces.QueryConceptsReq{
			KnID: "kn-001",
		}

		// Mock a successful HTTP response.
		mockHTTPClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(200, []byte(`{"object_types": []}`), nil)

		resp, err := client.SearchObjectTypes(ctx, req)
		convey.So(err, convey.ShouldBeNil)
		convey.So(resp, convey.ShouldNotBeNil)
	})
}

// TestSearchObjectTypes_HTTPError test SearchObjectTypes HTTP error.
func TestSearchObjectTypes_HTTPError(t *testing.T) {
	convey.Convey("TestSearchObjectTypes_HTTPError", t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockLogger := mocks.NewMockLogger(ctrl)
		mockHTTPClient := mocks.NewMockHTTPClient(ctrl)

		mockLogger.EXPECT().WithContext(gomock.Any()).Return(mockLogger).AnyTimes()
		mockLogger.EXPECT().Errorf(gomock.Any(), gomock.Any()).AnyTimes()

		client := &bknBackendAccess{
			logger:     mockLogger,
			baseURL:    "http://localhost:8080/api/bkn-backend",
			httpClient: mockHTTPClient,
		}

		ctx := context.Background()
		req := &interfaces.QueryConceptsReq{
			KnID: "kn-001",
		}

		// Mock an HTTP error.
		mockHTTPClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(0, nil, errors.New("connection refused"))

		_, err := client.SearchObjectTypes(ctx, req)
		convey.So(err, convey.ShouldNotBeNil)
	})
}

// TestSearchObjectTypes_NotFound test SearchObjectTypes 404 error.
func TestSearchObjectTypes_NotFound(t *testing.T) {
	convey.Convey("TestSearchObjectTypes_NotFound", t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockLogger := mocks.NewMockLogger(ctrl)
		mockHTTPClient := mocks.NewMockHTTPClient(ctrl)

		mockLogger.EXPECT().WithContext(gomock.Any()).Return(mockLogger).AnyTimes()
		mockLogger.EXPECT().Warnf(gomock.Any(), gomock.Any()).AnyTimes()

		client := &bknBackendAccess{
			logger:     mockLogger,
			baseURL:    "http://localhost:8080/api/bkn-backend",
			httpClient: mockHTTPClient,
		}

		ctx := context.Background()
		req := &interfaces.QueryConceptsReq{
			KnID: "kn-001",
		}

		// Mock 404 response.
		mockHTTPClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(404, nil, nil)

		_, err := client.SearchObjectTypes(ctx, req)
		convey.So(err, convey.ShouldNotBeNil)
	})
}

// TestGetObjectTypeDetail_Success test GetObjectTypeDetail success scenario.
func TestGetObjectTypeDetail_Success(t *testing.T) {
	convey.Convey("TestGetObjectTypeDetail_Success", t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockLogger := mocks.NewMockLogger(ctrl)
		mockHTTPClient := mocks.NewMockHTTPClient(ctrl)

		mockLogger.EXPECT().WithContext(gomock.Any()).Return(mockLogger).AnyTimes()

		client := &bknBackendAccess{
			logger:     mockLogger,
			baseURL:    "http://localhost:8080/api/bkn-backend",
			httpClient: mockHTTPClient,
		}

		ctx := context.Background()

		// Mock a successful HTTP response.
		mockHTTPClient.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(200, []byte(`{"entries": [{"id": "ot-001", "name": "测试对象类"}]}`), nil)

		resp, err := client.GetObjectTypeDetail(ctx, "kn-001", []string{"ot-001"}, true)
		convey.So(err, convey.ShouldBeNil)
		convey.So(resp, convey.ShouldNotBeNil)
		convey.So(len(resp), convey.ShouldEqual, 1)
	})
}

// TestGetObjectTypeDetail_HTTPError test GetObjectTypeDetail HTTP error.
func TestGetObjectTypeDetail_HTTPError(t *testing.T) {
	convey.Convey("TestGetObjectTypeDetail_HTTPError", t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockLogger := mocks.NewMockLogger(ctrl)
		mockHTTPClient := mocks.NewMockHTTPClient(ctrl)

		mockLogger.EXPECT().WithContext(gomock.Any()).Return(mockLogger).AnyTimes()
		mockLogger.EXPECT().Errorf(gomock.Any(), gomock.Any()).AnyTimes()

		client := &bknBackendAccess{
			logger:     mockLogger,
			baseURL:    "http://localhost:8080/api/bkn-backend",
			httpClient: mockHTTPClient,
		}

		ctx := context.Background()

		// Mock an HTTP error.
		mockHTTPClient.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(0, nil, errors.New("connection refused"))

		_, err := client.GetObjectTypeDetail(ctx, "kn-001", []string{"ot-001"}, true)
		convey.So(err, convey.ShouldNotBeNil)
	})
}

// bkn-backend answers GET /in/v1/knowledge-networks/{kn_id}/relation-types/{rt_ids}
// with {"entries": [...]}, like the object-type endpoint. Decoding it as a bare array
// failed every get_relation_types call with "Mismatch type []*interfaces.RelationType
// with value object" (#1516).
func TestGetRelationTypeDetail_DecodesEntriesEnvelope(t *testing.T) {
	convey.Convey("TestGetRelationTypeDetail_DecodesEntriesEnvelope", t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockLogger := mocks.NewMockLogger(ctrl)
		mockHTTPClient := mocks.NewMockHTTPClient(ctrl)
		mockLogger.EXPECT().WithContext(gomock.Any()).Return(mockLogger).AnyTimes()
		mockLogger.EXPECT().Errorf(gomock.Any(), gomock.Any()).AnyTimes()

		client := &bknBackendAccess{
			logger:     mockLogger,
			baseURL:    "http://localhost:8080/api/bkn-backend",
			httpClient: mockHTTPClient,
		}

		mockHTTPClient.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(http.StatusOK, []byte(`{"entries": [{"id": "rel_order_user", "name": "订单属于用户",
				"source_object_type_id": "order", "target_object_type_id": "user", "type": "direct",
				"mapping_rules": [{"source_property": {"name": "user_id"}, "target_property": {"name": "user_id"}}]}]}`), nil)

		resp, err := client.GetRelationTypeDetail(context.Background(), "kn-001", []string{"rel_order_user"}, true)
		convey.So(err, convey.ShouldBeNil)
		convey.So(len(resp), convey.ShouldEqual, 1)
		convey.So(resp[0].ID, convey.ShouldEqual, "rel_order_user")
		convey.So(resp[0].SourceObjectTypeID, convey.ShouldEqual, "order")
		convey.So(resp[0].TargetObjectTypeID, convey.ShouldEqual, "user")
		convey.So(resp[0].MappingRules, convey.ShouldNotBeNil)
	})
}

// TestSearchRelationTypes_Success test SearchRelationTypes success scenario.
func TestSearchRelationTypes_Success(t *testing.T) {
	convey.Convey("TestSearchRelationTypes_Success", t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockLogger := mocks.NewMockLogger(ctrl)
		mockHTTPClient := mocks.NewMockHTTPClient(ctrl)

		mockLogger.EXPECT().WithContext(gomock.Any()).Return(mockLogger).AnyTimes()

		client := &bknBackendAccess{
			logger:     mockLogger,
			baseURL:    "http://localhost:8080/api/bkn-backend",
			httpClient: mockHTTPClient,
		}

		ctx := context.Background()
		req := &interfaces.QueryConceptsReq{
			KnID: "kn-001",
		}

		// Mock a successful HTTP response.
		mockHTTPClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(200, []byte(`{"relation_types": []}`), nil)

		resp, err := client.SearchRelationTypes(ctx, req)
		convey.So(err, convey.ShouldBeNil)
		convey.So(resp, convey.ShouldNotBeNil)
	})
}

// TestSearchRelationTypes_HTTPError test SearchRelationTypes HTTP error.
func TestSearchRelationTypes_HTTPError(t *testing.T) {
	convey.Convey("TestSearchRelationTypes_HTTPError", t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockLogger := mocks.NewMockLogger(ctrl)
		mockHTTPClient := mocks.NewMockHTTPClient(ctrl)

		mockLogger.EXPECT().WithContext(gomock.Any()).Return(mockLogger).AnyTimes()
		mockLogger.EXPECT().Errorf(gomock.Any(), gomock.Any()).AnyTimes()

		client := &bknBackendAccess{
			logger:     mockLogger,
			baseURL:    "http://localhost:8080/api/bkn-backend",
			httpClient: mockHTTPClient,
		}

		ctx := context.Background()
		req := &interfaces.QueryConceptsReq{
			KnID: "kn-001",
		}

		// Mock an HTTP error.
		mockHTTPClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(0, nil, errors.New("connection refused"))

		_, err := client.SearchRelationTypes(ctx, req)
		convey.So(err, convey.ShouldNotBeNil)
	})
}

// TestSearchActionTypes_Success test SearchActionTypes success scenario.
// TestGetActionTypeDetail_Success test GetActionTypeDetail success scenario.
// TestGetActionTypeDetail_HTTPError test GetActionTypeDetail HTTP error.
// TestSearchMetricTypes_Success test SearchMetricTypes success scenario.
// TestSearchMetricTypes_HTTPError test SearchMetricTypes HTTP error.
func TestGetRelationTypeDetailPreservesCurrentSharedEnvelope(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockLogger := mocks.NewMockLogger(ctrl)
	mockHTTPClient := mocks.NewMockHTTPClient(ctrl)
	mockLogger.EXPECT().Errorf(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	client := &bknBackendAccess{logger: mockLogger, baseURL: "http://localhost/api/bkn-backend", httpClient: mockHTTPClient}
	body := []byte(`{"error_code":"BknBackend.RelationType.NotFound","description":"Relation type not found. Check its ID.","error_details":"{{ literal }}","metadata":{"field":"relation_type_id"}}`)
	mockHTTPClient.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(404, body, nil)
	_, err := client.GetRelationTypeDetail(t.Context(), "kn-001", []string{"rt-001"}, true)
	var public *httperrors.HTTPError
	if !errors.As(err, &public) {
		t.Fatalf("error type = %T", err)
	}
	source, ok := public.ErrorDetails.(httperrors.BaseError)
	if !ok || source.ErrorCode != "BknBackend.RelationType.NotFound" || source.Description != "Relation type not found. Check its ID." || source.Metadata["field"] != "relation_type_id" || source.ErrorDetails != "{{ literal }}" {
		t.Fatalf("source envelope = %#v", public.ErrorDetails)
	}
}
