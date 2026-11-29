// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package rest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/restroute"
)

func replyRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.POST("/api/v1/kn/probe", func(c *gin.Context) {
		restroute.SetReplyParams(c, map[string]any{"p": "v"})
		ReplyOK(c, http.StatusOK, map[string]any{"core": 1})
	})
	engine.POST("/api/v1/kn/other", func(c *gin.Context) { ReplyOK(c, http.StatusOK, map[string]any{"core": 1}) })
	return engine
}

func post(engine *gin.Engine, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, http.NoBody))
	return w
}

func TestReplyOKAppliesTheRegisteredRewriteWhileLicensed(t *testing.T) {
	restroute.ResetForTest()
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionProfessional))
	t.Cleanup(func() {
		restroute.ResetForTest()
		entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	})
	restroute.RegisterRewrite(restroute.ReplyRewrite{Capability: "probe", MinEdition: licverify.EditionProfessional,
		Method: http.MethodPost, Path: "/kn/probe",
		Rewrite: func(_ context.Context, params map[string]any, body any) (any, error) {
			out := map[string]any{"extra": true, "param": params["p"]}
			for k, v := range body.(map[string]any) {
				out[k] = v
			}
			return out, nil
		}})
	entitlement.Freeze()

	engine := replyRouter()
	if body := post(engine, "/api/v1/kn/probe").Body.String(); !strings.Contains(body, `"extra":true`) || !strings.Contains(body, `"core":1`) || !strings.Contains(body, `"param":"v"`) {
		t.Fatalf("rewrite not applied: %s", body)
	}
	if body := post(engine, "/api/v1/kn/other").Body.String(); strings.Contains(body, "extra") {
		t.Fatalf("rewrite leaked to another route: %s", body)
	}
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	if body := post(engine, "/api/v1/kn/probe").Body.String(); strings.Contains(body, "extra") {
		t.Fatalf("rewrite ran without a licence: %s", body)
	}
}

func TestReplyOKTurnsARewriteFailureIntoAnError(t *testing.T) {
	restroute.ResetForTest()
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionProfessional))
	t.Cleanup(func() {
		restroute.ResetForTest()
		entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	})
	restroute.RegisterRewrite(restroute.ReplyRewrite{Capability: "probe", MinEdition: licverify.EditionProfessional,
		Method: http.MethodPost, Path: "/kn/probe",
		Rewrite: func(context.Context, map[string]any, any) (any, error) { return nil, errors.New("boom") }})
	entitlement.Freeze()

	w := post(replyRouter(), "/api/v1/kn/probe")
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), `"core"`) {
		t.Fatalf("status=%d body=%s", w.Code, w.Body)
	}
}
