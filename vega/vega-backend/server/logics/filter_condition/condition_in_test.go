// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package filter_condition

import (
	"testing"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInCondEqualIfSingleton(t *testing.T) {
	cfg := &interfaces.FilterCondCfg{Field: "age", Operation: OperationIn, Value: []any{int64(1)}}
	condition, err := NewFilterCondition(t.Context(), cfg, testFieldsMap())
	require.NoError(t, err)
	in, ok := condition.(*InCond)
	require.True(t, ok)

	equal := in.EqualIfSingleton()
	require.NotNil(t, equal)
	assert.Equal(t, OperationEqual, equal.GetOperation())
	assert.Equal(t, equal.GetOperation(), equal.Cfg.Operation)
	assert.Equal(t, int64(1), equal.Value)
	assert.Equal(t, OperationIn, cfg.Operation)
	assert.Equal(t, []any{int64(1)}, cfg.Value)
}
