// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
package agent_operator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
)

// Without an Execution Factory entry (Community) the calls return an error instead of panicking.
func TestUnconfiguredExecutionFactory(t *testing.T) {
	aoa := &agentOperatorAccess{appSetting: &common.AppSetting{}, httpClient: newHTTPClient(&common.AppSetting{})}
	_, err := aoa.GetBoxMetadataType(context.Background(), "box", "tool")
	assert.Error(t, err)
}
