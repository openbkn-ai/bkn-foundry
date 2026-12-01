// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package rest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
)

// REST replies a downstream envelope with its own status and fields, exactly the
// text an MCP tool error carries.
func TestReplyErrorPassesADownstreamEnvelopeThrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := `{"error_code":"BknBackend.Cypher.QueryFailed","description":"query failed","error_details":"why","metadata":{"k":"v"}}`
	downstream := infraErr.NewDownstreamError(http.StatusInternalServerError, []byte(body), nil)
	engine := gin.New()
	engine.GET("/x", func(c *gin.Context) { ReplyError(c, fmt.Errorf("run: %w", downstream)) })
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", http.NoBody))
	if w.Code != http.StatusInternalServerError || w.Body.String() != body || w.Body.String() != downstream.Error() {
		t.Fatalf("reply = %d %s, want 500 %s", w.Code, w.Body.String(), body)
	}
}
