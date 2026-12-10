// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

func TestSearchObjectTypePropertiesByIn(t *testing.T) {
	defer setGinMode()()
	url := "/api/bkn-backend/in/v1/knowledge-networks/kn1/object-types/properties/search"
	post := func(t *testing.T, body string, expect func(ots *bmock.MockObjectTypeService, kns *bmock.MockKNService)) int {
		ctrl := gomock.NewController(t)
		ots := bmock.NewMockObjectTypeService(ctrl)
		kns := bmock.NewMockKNService(ctrl)
		if expect != nil {
			expect(ots, kns)
		}
		engine := gin.New()
		MockNewObjectTypeRestHandler(&common.AppSetting{}, bmock.NewMockAuthService(ctrl), ots, nil, nil, kns).RegisterPublic(engine)
		req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader([]byte(body)))
		req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w.Result().StatusCode
	}

	t.Run("searches with the default limit", func(t *testing.T) {
		status := post(t, `{"query":" 客户等级 ","object_type_ids":["ot1"]}`, func(ots *bmock.MockObjectTypeService, kns *bmock.MockKNService) {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return("kn1", true, nil)
			ots.EXPECT().SearchObjectTypeProperties(gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, query *interfaces.PropertySearchQuery) (*interfaces.PropertySearchResult, error) {
					if query.KNID != "kn1" || query.Branch != interfaces.MAIN_BRANCH || query.Query != "客户等级" ||
						query.LimitPerObject != interfaces.PropertySearchDefaultLimitPerObject {
						t.Errorf("query = %#v", query)
					}
					return &interfaces.PropertySearchResult{}, nil
				})
		})
		if status != http.StatusOK {
			t.Fatalf("status = %d", status)
		}
	})

	for name, body := range map[string]string{
		"no query":           `{"query":" ","object_type_ids":["ot1"]}`,
		"no object types":    `{"query":"q"}`,
		"limit out of range": `{"query":"q","object_type_ids":["ot1"],"limit_per_object":51}`,
		"bad json":           `{`,
	} {
		t.Run(name, func(t *testing.T) {
			if status := post(t, body, nil); status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", status)
			}
		})
	}

	t.Run("unknown network", func(t *testing.T) {
		status := post(t, `{"query":"q","object_type_ids":["ot1"]}`, func(_ *bmock.MockObjectTypeService, kns *bmock.MockKNService) {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), "kn1", gomock.Any()).Return("", false, nil)
		})
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", status)
		}
	})
}
