// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
package agent_operator

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// Without an Execution Factory entry (Community) the calls fail as an unavailable dependency.
func TestUnconfiguredExecutionFactory(t *testing.T) {
	aoa := &agentOperatorAccess{appSetting: &common.AppSetting{}, httpClient: newHTTPClient("")}
	ctx := context.Background()

	err := aoa.GetToolByID(ctx, "box", "tool")
	require.Error(t, err)
	var depErr *interfaces.DependencyError
	require.True(t, errors.As(err, &depErr))
	assert.Equal(t, interfaces.DependencyUnavailable, depErr.Kind)

	_, err = aoa.FindSkillsByName(ctx, "x")
	assert.Error(t, err)
}
