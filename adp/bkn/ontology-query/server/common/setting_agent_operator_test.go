// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSetAgentOperatorSetting(t *testing.T) {
	old := appSetting
	defer func() { appSetting = old }()

	appSetting = &AppSetting{DepServices: map[string]map[string]any{}}
	assert.NotPanics(t, SetAgentOperatorSetting, "Community has no Execution Factory entry")
	assert.Empty(t, appSetting.ToolBoxUrl)
	assert.Empty(t, appSetting.MCPUrl)

	appSetting = &AppSetting{DepServices: map[string]map[string]any{
		"agent-operator-integration": {"protocol": "http", "host": "ef", "port": 9000},
	}}
	SetAgentOperatorSetting()
	assert.Equal(t, "http://ef:9000/api/agent-operator-integration/internal-v1/tool-box", appSetting.ToolBoxUrl)
	assert.Equal(t, "http://ef:9000/api/agent-operator-integration/internal-v1/mcp", appSetting.MCPUrl)
}
