// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	. "github.com/smartystreets/goconvey/convey"

	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

func TestValidateActionTypeNormalizesAndChecksConstants(t *testing.T) {
	action := &interfaces.ActionType{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
		ATID: "notify", ATName: "Notify", ActionType: interfaces.ACTION_TYPE_ADD,
		OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
		Parameters:      []interfaces.Parameter{{Name: "code", Type: "string", ValueFrom: "const", Value: json.Number("123")}},
	}}
	if err := ValidateActionType(context.Background(), action, true); err != nil {
		t.Fatal(err)
	}
	if action.Parameters[0].Value != "123" {
		t.Fatalf("string constant was not normalized: %v", action.Parameters[0].Value)
	}
	action.Parameters[0] = interfaces.Parameter{Name: "enabled", Type: "boolean", ValueFrom: "const", Value: json.Number("1")}
	if err := ValidateActionType(context.Background(), action, true); err == nil {
		t.Fatal("invalid boolean constant was accepted")
	}
}

// The impacts of a property assignment come from its definition, whatever the caller sent: they
// decide which data the network may write.
func TestValidateActionTypeFillsInAssignmentImpacts(t *testing.T) {
	action := &interfaces.ActionType{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
		ATID: "confirm", ATName: "Confirm", ActionType: interfaces.ACTION_TYPE_MODIFY, ObjectTypeID: "purchase_order",
		OperationConfig: &interfaces.ActionOperationConfig{Type: interfaces.ActionOperationObject},
		ActionSource:    interfaces.ActionSource{Type: interfaces.ACTION_SOURCE_TYPE_ASSIGNMENT},
		Parameters:      []interfaces.Parameter{{Name: "status", Type: "string", ValueFrom: "const", Value: "open"}},
		Affect:          &interfaces.ActionAffect{ObjectTypeID: "supplier"},
		ImpactContracts: []interfaces.ImpactContractItem{{ObjectTypeID: "invoice", ExpectedOperation: interfaces.ACTION_TYPE_DELETE}},
	}}
	if err := ValidateActionType(context.Background(), action, true); err != nil {
		t.Fatal(err)
	}
	if action.Affect != nil || len(action.ImpactContracts) != 1 {
		t.Fatalf("affect %+v, impacts %+v", action.Affect, action.ImpactContracts)
	}
	impact := action.ImpactContracts[0]
	if impact.ObjectTypeID != "purchase_order" || impact.ExpectedOperation != interfaces.ACTION_TYPE_MODIFY ||
		len(impact.AffectedFields) != 1 || impact.AffectedFields[0] != "status" {
		t.Fatalf("impact %+v", impact)
	}
}

func Test_ValidateActionType(t *testing.T) {
	Convey("Test ValidateActionType\n", t, func() {
		ctx := context.Background()

		Convey("Success with valid action type\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "ot1", OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})

		Convey("Rejects strictMode false: empty ObjectTypeID and invalid condition not validated\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at-relaxed",
					ATName:       "action_relaxed",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "",
					Condition: &interfaces.ActionCondCfg{
						Field: "field1",
						// Operation omitted — invalid under strict validation
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			err := ValidateActionType(ctx, at, false)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with invalid ID\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "_invalid_id",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "ot1", OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with empty name\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "ot1", OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ActionType_NullParameter_Name)
		})

		Convey("Failed with invalid action source type\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "ot1",
					ActionSource: interfaces.ActionSource{
						Type: "invalid_type",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with tool type having mcp data\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ActionSource: interfaces.ActionSource{
						Type:  interfaces.ACTION_SOURCE_TYPE_TOOL,
						McpID: "mcp1",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with tool type having tool_name\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ActionSource: interfaces.ActionSource{
						Type:     interfaces.ACTION_SOURCE_TYPE_TOOL,
						ToolName: "tool1",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Success with tool type without mcp data\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ActionSource: interfaces.ActionSource{
						Type: interfaces.ACTION_SOURCE_TYPE_TOOL,
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})

		Convey("Success with mcp type without tool data\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ActionSource: interfaces.ActionSource{
						Type: interfaces.ACTION_SOURCE_TYPE_MCP,
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})

		Convey("Failed with empty parameter name\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					Parameters: []interfaces.Parameter{
						{
							Name: "",
						},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with mcp type having box_id\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionSource: interfaces.ActionSource{
						Type:  interfaces.ACTION_SOURCE_TYPE_MCP,
						BoxID: "box1",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with mcp type having tool_id\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ActionSource: interfaces.ActionSource{
						Type:   interfaces.ACTION_SOURCE_TYPE_MCP,
						ToolID: "tool1",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Success with strictMode false: non-empty ActionSource.Type and empty or mixed binding fields allowed\n", func() {
			atTool := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at-draft-tool",
					ATName:       "action_draft",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ActionSource: interfaces.ActionSource{
						Type:     interfaces.ACTION_SOURCE_TYPE_TOOL,
						BoxID:    "",
						ToolID:   "",
						McpID:    "",
						ToolName: "",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			So(ValidateActionType(ctx, atTool, false), ShouldBeNil)

			atToolMixed := *atTool
			atToolMixed.ActionSource.McpID = "mcp1"
			atToolMixed.ActionSource.ToolName = "tn"
			So(ValidateActionType(ctx, &atToolMixed, false), ShouldBeNil)

			atMcp := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at-draft-mcp",
					ATName:       "action_draft_mcp",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ActionSource: interfaces.ActionSource{
						Type:     interfaces.ACTION_SOURCE_TYPE_MCP,
						McpID:    "",
						ToolName: "",
						BoxID:    "",
						ToolID:   "",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			So(ValidateActionType(ctx, atMcp, false), ShouldBeNil)

			atMcpMixed := *atMcp
			atMcpMixed.ActionSource.BoxID = "box1"
			atMcpMixed.ActionSource.ToolID = "tid1"
			So(ValidateActionType(ctx, &atMcpMixed, false), ShouldBeNil)
		})

		Convey("Success with valid condition\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Field:        "field1",
						Operation:    cond.OperationEq,
						Value:        "value1",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})

		// Convey("Failed with condition missing ObjectTypeID\n", func() {
		// 	at := &interfaces.ActionType{
		// 		ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
		// 			ATID:   "at1",
		// 			ATName: "action1",
		// 			Condition: &interfaces.ActionCondCfg{
		// 				Field:     "field1",
		// 				Operation: cond.OperationEq,
		// 				Value: "value1",
		// 			},
		// 		},
		// 	}
		// 	err := ValidateActionType(ctx, at, true)
		// 	So(err, ShouldNotBeNil)
		// })

		Convey("Failed with condition missing Operation\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Field:        "field1",
						Value:        "value1",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with invalid operation\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Field:        "field1",
						Operation:    "invalid_op",
						Value:        "value1",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with and operation missing field\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Operation:    cond.OperationAnd,
						SubConds: []*interfaces.ActionCondCfg{
							{
								ObjectTypeID: "ot1",
								Field:        "field1",
								Operation:    cond.OperationEq,
								Value:        "value1",
							},
						},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil) // and/or operation doesn't require field
		})

		Convey("Failed with empty and condition in strict mode\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Operation:    cond.OperationAnd,
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ActionType_InvalidParameter)
			So(httpErr.ErrorDetails, ShouldContainSubstring, "condition.sub_conditions")
		})

		Convey("Failed with empty or condition in strict mode\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Operation:    cond.OperationOr,
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ActionType_InvalidParameter)
			So(httpErr.ErrorDetails, ShouldContainSubstring, "condition.sub_conditions")
		})

		Convey("Success with empty and condition when strictMode false\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Operation:    cond.OperationAnd,
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, false)
			So(err, ShouldBeNil)
		})

		Convey("Failed with nested empty or condition path\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Operation:    cond.OperationAnd,
						SubConds: []*interfaces.ActionCondCfg{
							{
								ObjectTypeID: "ot1",
								Field:        "field1",
								Operation:    cond.OperationEq,
								Value:        "value1",
							},
							{
								ObjectTypeID: "ot1",
								Operation:    cond.OperationOr,
							},
						},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ActionType_InvalidParameter)
			So(httpErr.ErrorDetails, ShouldContainSubstring, "condition.sub_conditions[1].sub_conditions")
		})

		Convey("Failed with eq operation having array value\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Field:        "field1",
						Operation:    "eq",
						Value:        []any{"value1", "value2"},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with in operation missing array value\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Field:        "field1",
						Operation:    cond.OperationIn,
						Value:        "value1",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with in operation having empty array\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Field:        "field1",
						Operation:    cond.OperationIn,
						Value:        []any{},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with range operation missing array value\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Field:        "field1",
						Operation:    cond.OperationRange,
						Value:        "value1",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with range operation having wrong array length\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Field:        "field1",
						Operation:    cond.OperationRange,
						Value:        []any{"value1"},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Success with valid nested condition\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY,
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Operation:    cond.OperationAnd,
						SubConds: []*interfaces.ActionCondCfg{
							{
								ObjectTypeID: "ot1",
								Field:        "field1",
								Operation:    cond.OperationEq,
								Value:        "value1",
							},
							{
								ObjectTypeID: "ot1",
								Field:        "field2",
								Operation:    cond.OperationIn,
								Value:        []any{"value2", "value3"},
							},
						},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})

		Convey("Success with empty ObjectTypeID\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "", OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})

		Convey("Success with tool condition declaring its own object type\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "",
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Field:        "field1",
						Operation:    cond.OperationEq,
						Value:        "value1",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})

		Convey("Accepts tool condition with its own object type when strictMode false\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "",
					Condition: &interfaces.ActionCondCfg{
						ObjectTypeID: "ot1",
						Field:        "field1",
						Operation:    cond.OperationEq,
						Value:        "value1",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			err := ValidateActionType(ctx, at, false)
			So(err, ShouldBeNil)
		})

		Convey("Failed with tool condition missing its own object type\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "",
					Condition: &interfaces.ActionCondCfg{
						Field:     "field1",
						Operation: cond.OperationEq,
						Value:     "value1",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ActionType_InvalidParameter)
		})

		Convey("Failed with empty ObjectTypeID but parameter using property (strict)\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "",
					Parameters: []interfaces.Parameter{
						{
							Name:      "param1",
							ValueFrom: interfaces.VALUE_FROM_PROPERTY,
							Value:     "prop1",
						},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ActionType_InvalidParameter)
		})

		Convey("Rejects empty ObjectTypeID and parameter using property when strictMode false\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "",
					Parameters: []interfaces.Parameter{
						{
							Name:      "param1",
							ValueFrom: interfaces.VALUE_FROM_PROPERTY,
							Value:     "prop1",
						},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			err := ValidateActionType(ctx, at, false)
			So(err, ShouldNotBeNil)
		})

		Convey("Success with empty ObjectTypeID and parameter using const\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "",
					Parameters: []interfaces.Parameter{
						{
							Name:      "param1",
							ValueFrom: interfaces.VALUE_FROM_CONST,
							Value:     "const_value",
						},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})

		Convey("Success with empty ObjectTypeID and parameter using input\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "",
					Parameters: []interfaces.Parameter{
						{
							Name:      "param1",
							ValueFrom: interfaces.VALUE_FROM_INPUT,
						},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})

		Convey("Success with ObjectTypeID and parameter using property\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "ot1",
					Parameters: []interfaces.Parameter{
						{
							Name:      "param1",
							ValueFrom: interfaces.VALUE_FROM_PROPERTY,
							Value:     "prop1",
						},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})

		Convey("Success with ObjectTypeID and parameter using const\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "ot1",
					Parameters: []interfaces.Parameter{
						{
							Name:      "param1",
							ValueFrom: interfaces.VALUE_FROM_CONST,
							Value:     "const_value",
						},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})

		Convey("Success with ObjectTypeID and parameter using input\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "ot1",
					Parameters: []interfaces.Parameter{
						{
							Name:      "param1",
							ValueFrom: interfaces.VALUE_FROM_INPUT,
						},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})

		Convey("Success backfills action_intent from action_type when empty\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "ot1", OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			So(ValidateActionType(ctx, at, true), ShouldBeNil)
			So(at.ActionIntent, ShouldEqual, interfaces.ACTION_TYPE_ADD)
		})

		Convey("Success backfills action_type from action_intent when action_type empty\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionIntent: interfaces.ACTION_TYPE_DELETE,
					ObjectTypeID: "ot1", OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			So(ValidateActionType(ctx, at, true), ShouldBeNil)
			So(at.ActionType, ShouldEqual, interfaces.ACTION_TYPE_DELETE)
			So(at.ActionIntent, ShouldEqual, interfaces.ACTION_TYPE_DELETE)
		})

		Convey("Failed when action_type and action_intent both set but differ\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ActionIntent: interfaces.ACTION_TYPE_MODIFY,
					ObjectTypeID: "ot1", OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			So(ValidateActionType(ctx, at, true), ShouldNotBeNil)
		})

		Convey("Failed impact_contracts missing object_type_id\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:       "at1",
					ATName:     "action1",
					ActionType: interfaces.ACTION_TYPE_ADD,
					ImpactContracts: []interfaces.ImpactContractItem{
						{ExpectedOperation: interfaces.ExpectedOperationModify},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			So(ValidateActionType(ctx, at, true), ShouldNotBeNil)
		})

		Convey("Failed impact_contracts missing expected_operation when object_type_id present\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:       "at1",
					ATName:     "action1",
					ActionType: interfaces.ACTION_TYPE_ADD,
					ImpactContracts: []interfaces.ImpactContractItem{
						{ObjectTypeID: "otx"},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			So(ValidateActionType(ctx, at, true), ShouldNotBeNil)
		})

		Convey("Failed impact_contracts affected_fields empty string entry\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:       "at1",
					ATName:     "action1",
					ActionType: interfaces.ACTION_TYPE_ADD,
					ImpactContracts: []interfaces.ImpactContractItem{
						{ObjectTypeID: "otx", ExpectedOperation: interfaces.ExpectedOperationModify, AffectedFields: []string{"a", "  "}},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			So(ValidateActionType(ctx, at, true), ShouldNotBeNil)
		})

		Convey("Success impact_contracts with valid entries\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:       "at1",
					ATName:     "action1",
					ActionType: interfaces.ACTION_TYPE_ADD,
					ImpactContracts: []interfaces.ImpactContractItem{
						{ObjectTypeID: "ot1", ExpectedOperation: interfaces.ExpectedOperationModify, AffectedFields: []string{"f1"}},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			So(ValidateActionType(ctx, at, true), ShouldBeNil)
		})

		Convey("Failed impact_contracts expected_operation not in enum\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:       "at1",
					ATName:     "action1",
					ActionType: interfaces.ACTION_TYPE_ADD,
					ImpactContracts: []interfaces.ImpactContractItem{
						{ObjectTypeID: "ot1", ExpectedOperation: "update"},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			So(ValidateActionType(ctx, at, true), ShouldNotBeNil)
		})

		Convey("Success affect-only folds into impact_contracts and keeps affect\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:       "at1",
					ATName:     "action1",
					ActionType: interfaces.ACTION_TYPE_ADD,
					Affect: &interfaces.ActionAffect{
						ObjectTypeID:   "ot_a",
						Comment:        "note",
						AffectedFields: []string{"s"},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			So(ValidateActionType(ctx, at, true), ShouldBeNil)
			So(at.Affect, ShouldNotBeNil)
			So(at.Affect.ObjectTypeID, ShouldEqual, "ot_a")
			So(len(at.ImpactContracts), ShouldEqual, 1)
			So(at.ImpactContracts[0].ObjectTypeID, ShouldEqual, "ot_a")
			So(at.ImpactContracts[0].Description, ShouldEqual, "note")
			So(at.ImpactContracts[0].ExpectedOperation, ShouldEqual, interfaces.ExpectedOperationAdd)
			So(at.ImpactContracts[0].AffectedFields, ShouldResemble, []string{"s"})
			So(ValidateActionType(ctx, at, true), ShouldBeNil)
		})

		Convey("Failed folded affect yields empty impact object_type_id\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:       "at1",
					ATName:     "action1",
					ActionType: interfaces.ACTION_TYPE_ADD,
					Affect:     &interfaces.ActionAffect{}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			So(ValidateActionType(ctx, at, true), ShouldNotBeNil)
		})

		Convey("Failed when affect and impact_contracts both provided\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:       "at1",
					ATName:     "action1",
					ActionType: interfaces.ACTION_TYPE_ADD,
					ImpactContracts: []interfaces.ImpactContractItem{
						{ObjectTypeID: "ot1", ExpectedOperation: interfaces.ExpectedOperationModify},
					},
					Affect: &interfaces.ActionAffect{
						ObjectTypeID: "ot_other",
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			So(ValidateActionType(ctx, at, true), ShouldNotBeNil)
		})

		Convey("Failed when affect and mismatched impact_contracts row coexist\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:       "at1",
					ATName:     "action1",
					ActionType: interfaces.ACTION_TYPE_ADD,
					Affect: &interfaces.ActionAffect{
						ObjectTypeID:   "ot_a",
						AffectedFields: []string{"s"},
					},
					ImpactContracts: []interfaces.ImpactContractItem{
						{ObjectTypeID: "ot_a", ExpectedOperation: interfaces.ExpectedOperationModify, AffectedFields: []string{"s"}},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				},
			}
			So(ValidateActionType(ctx, at, true), ShouldNotBeNil)
		})

		Convey("Success with ObjectTypeID and multiple parameters with different ValueFrom\n", func() {
			at := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ActionType:   interfaces.ACTION_TYPE_ADD,
					ObjectTypeID: "ot1",
					Parameters: []interfaces.Parameter{
						{
							Name:      "param1",
							ValueFrom: interfaces.VALUE_FROM_PROPERTY,
							Value:     "prop1",
						},
						{
							Name:      "param2",
							ValueFrom: interfaces.VALUE_FROM_CONST,
							Value:     "const_value",
						},
						{
							Name:      "param3",
							ValueFrom: interfaces.VALUE_FROM_INPUT,
						},
					}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			err := ValidateActionType(ctx, at, true)
			So(err, ShouldBeNil)
		})
	})
}

func TestActionTypeValidationDetailsRespectLanguage(t *testing.T) {
	testCases := []struct {
		name     string
		language i18n.Language
		want     string
	}{
		{"English", i18n.AmericanEnglish, "The action type must be one of [add, modify, delete]; got unsupported."},
		{"SimplifiedChinese", i18n.SimplifiedChinese, "行动类型必须为 [add, modify, delete] 之一，当前为 unsupported。"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			err := ValidateActionType(
				i18n.WithLanguage(context.Background(), testCase.language),
				&interfaces.ActionType{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID: "at1", ATName: "action1", ObjectTypeID: "ot1", ActionType: "unsupported", OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				}},
				true,
			)
			if err == nil {
				t.Fatal("ValidateActionType() error = nil, want invalid action type error")
			}
			httpErr, ok := err.(*httperrors.HTTPError)
			if !ok {
				t.Fatalf("error type = %T, want *httperrors.HTTPError", err)
			}
			if got, ok := httpErr.ErrorDetails.(string); !ok || got != testCase.want {
				t.Fatalf("error_details = %#v, want %q", httpErr.ErrorDetails, testCase.want)
			}
		})
	}
}

func TestValidateActionTypeRejectsEmptySearchConstants(t *testing.T) {
	for _, operation := range []string{cond.OperationLike, cond.OperationNotLike, cond.OperationPrefix, cond.OperationNotPrefix, cond.OperationRegex} {
		for _, valueFrom := range []string{"", "const"} {
			for _, logicalOperation := range []string{"", cond.OperationAnd, cond.OperationOr} {
				t.Run(operation+"/"+valueFrom+"/"+logicalOperation, func(t *testing.T) {
					condition := &interfaces.ActionCondCfg{Field: "name", Operation: operation, ValueFrom: valueFrom, Value: ""}
					if logicalOperation != "" {
						condition = &interfaces.ActionCondCfg{Operation: logicalOperation, SubConds: []*interfaces.ActionCondCfg{
							{Field: "name", Operation: cond.OperationEq, Value: "valid"},
							condition,
						}}
					}
					action := &interfaces.ActionType{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
						ATID: "at1", ATName: "action1", ActionType: interfaces.ACTION_TYPE_MODIFY,
						ObjectTypeID: "ot1", OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
						Condition: condition,
					}}
					err := ValidateActionType(context.Background(), action, true)
					httpErr, ok := err.(*httperrors.HTTPError)
					if !ok {
						t.Fatalf("error = %v, want *httperrors.HTTPError", err)
					}
					if httpErr.HTTPCode != http.StatusBadRequest || httpErr.ErrorCode != berrors.BknBackend_ActionType_InvalidParameter {
						t.Fatalf("error = %#v, want HTTP 400 with ActionType.InvalidParameter", httpErr)
					}
					if action.Condition != condition {
						t.Fatal("validation replaced the rejected condition")
					}
				})
			}
		}
	}
}

func TestActionSearchConditionValidValues(t *testing.T) {
	for _, operation := range []string{cond.OperationLike, cond.OperationNotLike, cond.OperationPrefix, cond.OperationNotPrefix, cond.OperationRegex} {
		for _, valueFrom := range []string{"", "const", "property", "input"} {
			values := []string{" ", "apple", "%apple%", `a\%_`}
			if valueFrom == "property" || valueFrom == "input" {
				values = []string{"name", `parameter\`}
			}
			for _, value := range values {
				cfg := &interfaces.ActionCondCfg{Field: "name", Operation: operation, ValueFrom: valueFrom, Value: value}
				if err := validateActionCondition(context.Background(), cfg, "object"); err != nil {
					t.Errorf("%s from %q with %q: %v", operation, valueFrom, value, err)
				}
				if cfg.Value != value {
					t.Errorf("%s from %q changed value %q to %q", operation, valueFrom, value, cfg.Value)
				}
			}
			if valueFrom == "property" || valueFrom == "input" {
				for _, value := range []string{"", " "} {
					cfg := &interfaces.ActionCondCfg{Field: "name", Operation: operation, ValueFrom: valueFrom, Value: value}
					if err := validateActionCondition(context.Background(), cfg, "object"); err == nil {
						t.Errorf("%s accepted empty %s reference %q", operation, valueFrom, value)
					}
				}
			}
		}
	}
}

func TestActionNonSearchConditionsAllowEmptyStrings(t *testing.T) {
	for _, operation := range []string{cond.OperationEq, cond.OperationNotEq, cond.OperationIn, cond.OperationNotIn, cond.OperationContain, cond.OperationNotContain} {
		for _, valueFrom := range []string{"", "const"} {
			var value any = ""
			if operation != cond.OperationEq && operation != cond.OperationNotEq {
				value = []any{""}
			}
			cfg := &interfaces.ActionCondCfg{Field: "name", Operation: operation, ValueFrom: valueFrom, Value: value}
			if err := validateActionCondition(context.Background(), cfg, "object"); err != nil {
				t.Errorf("%s from %q rejected an empty string value: %v", operation, valueFrom, err)
			}
		}
	}
}

func TestActionLikePatternValidation(t *testing.T) {
	for _, operation := range []string{cond.OperationLike, cond.OperationNotLike} {
		for _, pattern := range []string{"apple", "%apple%", `a\%_`} {
			cfg := &interfaces.ActionCondCfg{Field: "name", Operation: operation, ValueFrom: "const", Value: pattern}
			if err := validateActionCondition(context.Background(), cfg, "object"); err != nil {
				t.Errorf("%s %q: %v", operation, pattern, err)
			}
		}
		cfg := &interfaces.ActionCondCfg{Field: "name", Operation: operation, ValueFrom: "const", Value: `apple\`}
		if err := validateActionCondition(context.Background(), cfg, "object"); err == nil {
			t.Errorf("%s accepted an incomplete LIKE escape", operation)
		}
		// Dynamic references name a parameter, not a pattern available at save time.
		cfg.ValueFrom, cfg.Value = "input", `parameter\`
		if err := validateActionCondition(context.Background(), cfg, "object"); err != nil {
			t.Errorf("%s rejected a dynamic parameter name: %v", operation, err)
		}
	}
}

// A tool action with a condition acts on the condition's object type: its parameters can take the
// properties of the object, and the condition may name only the object type.
func TestValidateActionTypeToolActsOnConditionObjectType(t *testing.T) {
	ctx := context.Background()
	tool := func(condition *interfaces.ActionCondCfg) *interfaces.ActionType {
		return &interfaces.ActionType{
			ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
				ATID: "create_ticket", ATName: "create_ticket", ActionType: interfaces.ACTION_TYPE_MODIFY,
				Condition: condition, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
				ActionSource: interfaces.ActionSource{Type: interfaces.ACTION_SOURCE_TYPE_TOOL, BoxID: "box", ToolID: "tool"},
				Parameters: []interfaces.Parameter{
					{Name: "machine", Type: "string", ValueFrom: interfaces.VALUE_FROM_PROPERTY, Value: "machine_id"},
					{Name: "note", Type: "string", ValueFrom: interfaces.VALUE_FROM_INPUT},
				},
			},
		}
	}
	if err := ValidateActionType(ctx, tool(&interfaces.ActionCondCfg{ObjectTypeID: "machines"}), true); err != nil {
		t.Fatalf("a tool action whose condition only names its object type takes the object's properties: %v", err)
	}
	clause := &interfaces.ActionCondCfg{ObjectTypeID: "machines", Field: "line", Operation: cond.OperationEq, Value: "L1"}
	if err := ValidateActionType(ctx, tool(clause), true); err != nil {
		t.Fatalf("a tool action with a condition clause takes the object's properties: %v", err)
	}
	if err := ValidateActionType(ctx, tool(nil), true); err == nil {
		t.Fatal("a tool action without a condition has no object to take a property from")
	}
}
