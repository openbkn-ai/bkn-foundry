// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package index

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

func TestTemporalResultProperties(t *testing.T) {
	schema := []*interfaces.Property{
		{Name: "day", OriginalName: "business_day", Type: interfaces.DataType_Date},
		{Name: "started", Type: interfaces.DataType_Datetime},
		{Name: "closed", Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"format": ""}},
		{Name: "explicit", Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"format": DateNanosFormat}},
		{Name: "clock", Type: interfaces.DataType_Time},
	}
	properties := TemporalResultProperties(schema, nil)
	require.Len(t, properties, 4)
	for _, tc := range []struct {
		name, format string
		original     *interfaces.Property
	}{
		{"business_day", DateOnlyFormat, schema[0]},
		{"started", defaultDateFormat, schema[1]},
		{"closed", defaultDateFormat, schema[2]},
		{"explicit", defaultDateFormat, schema[3]},
	} {
		property := properties[tc.name]
		require.NotNil(t, property, tc.name)
		assert.Equal(t, tc.original.Type, property.Type)
		assert.Equal(t, tc.format, property.Attributes["format"])
	}
	assert.Nil(t, schema[0].Attributes)
	assert.Equal(t, "", schema[2].Attributes["format"])
	assert.Equal(t, DateNanosFormat, schema[3].Attributes["format"])
	assert.Equal(t, map[string]*interfaces.Property{"business_day": properties["business_day"]}, TemporalResultProperties(schema, []string{"day"}))
}
