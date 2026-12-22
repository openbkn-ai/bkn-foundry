// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// channelMCP marks the instance queries agents run through the context loader's MCP
// tools. The network's MCP query settings apply to them.
const channelMCP = "mcp"

// mcpIndexSettingApplies validates channel and reports whether the network's MCP index
// setting decides the query: it does for an MCP query that leaves ignore_local_index unset.
// channel may be empty or mcp; anything else is refused with errorCode.
func mcpIndexSettingApplies(ctx context.Context, c *gin.Context, errorCode string) (bool, error) {
	switch channel := c.Query("channel"); channel {
	case "":
		return false, nil
	case channelMCP:
		_, explicit := c.GetQuery("ignore_local_index")
		return !explicit, nil
	default:
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "OntologyQuery.Validation.Detail.ChannelInvalid", map[string]any{"value": channel})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return false, httperrors.NewHTTPError(ctx, http.StatusBadRequest, errorCode).WithErrorDetails(localizedText)
	}
}

// applyMCPIndexSetting sets whether an MCP query reads the data sources instead of the local
// index, as the network's setting says. A condition that needs full-text or vector search
// keeps the index, and so does a setting that cannot be read.
func (r *restHandler) applyMCPIndexSetting(ctx context.Context, knID string,
	params *interfaces.CommonQueryParameters, conditions ...*cond.CondCfg) {
	for _, condition := range conditions {
		if condition.NeedsLocalIndex() {
			return
		}
	}
	ignore, err := r.oma.MCPIgnoresLocalIndex(ctx, knID)
	if err != nil {
		logger.Warnf("reading the MCP index setting of knowledge network %s failed, the query keeps the local index: %v", knID, err)
		return
	}
	params.IgnoreLocalIndex = ignore
}
