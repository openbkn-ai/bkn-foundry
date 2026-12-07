// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package logics

import (
	"slices"

	"encoding/json/jsontext"

	bknsdk "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/bkn-specification/bkn"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// ActionTypesForResponse makes nullable constants explicit in HTTP responses.
// A raw JSON null survives Parameter.Value's omitzero tag. Use response copies
// so the model passed to persistence, revision calculation, and BKN export keeps its nil values.
func ActionTypesForResponse(entries []*interfaces.ActionType) []*interfaces.ActionType {
	response := slices.Clone(entries)
	for i, action := range entries {
		if action == nil {
			continue
		}
		var parameters []interfaces.Parameter
		for j, parameter := range action.Parameters {
			if parameter.ValueFrom != interfaces.VALUE_FROM_CONST || parameter.Value != nil ||
				bknsdk.ValidateActionConstantType(parameter.Type, nil) != nil {
				continue
			}
			if parameters == nil {
				parameters = slices.Clone(action.Parameters)
			}
			parameters[j].Value = jsontext.Value("null")
		}
		if parameters != nil {
			item := *action
			item.Parameters = parameters
			response[i] = &item
		}
	}
	return response
}
