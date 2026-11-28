// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

// LogicPropertyParamsGeneratorReq describes a Cypher logical-property request.
type LogicPropertyParamsGeneratorReq struct {
	LogicProperty     *LogicPropertyDef `json:"logic_property"`
	Query             string            `json:"query"`
	UniqueIdentities  []map[string]any  `json:"unique_identities"`
	AdditionalContext string            `json:"additional_context,omitempty"`
	// ObjectInstances removed, object instance information is passed via AdditionalContext
}
