// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	. "github.com/smartystreets/goconvey/convey"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/maskrule"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

func Test_ValidateObjectType(t *testing.T) {
	Convey("Test ValidateObjectType\n", t, func() {
		ctx := context.Background()

		Convey("Success with valid object type\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldBeNil)
		})

		Convey("Failed with invalid ID\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "_invalid_id",
					OTName: "object1",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with empty name\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_NullParameter_Name)
		})

		Convey("Failed with empty primary keys\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{},
					DisplayKey:  "prop1",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_NullParameter_PrimaryKeys)
		})

		Convey("Failed with invalid primary key type\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "float",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Primary keys accept date, datetime, and timestamp but not time\n", func() {
			newObjectType := func(keyType string) *interfaces.ObjectType {
				return &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "object1",
						DataProperties: []*interfaces.DataProperty{
							{Name: "trade_date", Type: keyType, DisplayName: "trade_date"},
						},
						PrimaryKeys: []string{"trade_date"},
						DisplayKey:  "trade_date",
					},
				}
			}
			for _, keyType := range []string{"date", "datetime", "timestamp"} {
				So(ValidateObjectType(ctx, newObjectType(keyType), true), ShouldBeNil)
			}

			err := ValidateObjectType(ctx, newObjectType("time"), true)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_InvalidParameter)
		})

		Convey("Failed with empty display key\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_NullParameter_DisplayKey)
		})

		Convey("Failed with invalid data source type\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					DataSource: &interfaces.ResourceInfo{
						Type: "invalid_type",
					},
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Success with data source type resource\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res-1",
					},
				},
			}
			err := ValidateObjectType(ctx, ot, false)
			So(err, ShouldBeNil)
		})

		Convey("Failed with primary key not in data properties\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{"prop2"},
					DisplayKey:  "prop1",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with display key not in data properties\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop2",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with invalid display key type\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
						{
							Name:        "prop2",
							Type:        "binary",
							DisplayName: "prop2",
						},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop2",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with invalid incremental key type\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
						{
							Name:        "prop2",
							Type:        "float",
							DisplayName: "prop2",
						},
					},
					PrimaryKeys:    []string{"prop1"},
					DisplayKey:     "prop1",
					IncrementalKey: "prop2",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with incremental key not in data properties\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys:    []string{"prop1"},
					DisplayKey:     "prop1",
					IncrementalKey: "prop2",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Success with valid incremental key\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
						{
							Name:        "prop2",
							Type:        "integer",
							DisplayName: "prop2",
						},
					},
					PrimaryKeys:    []string{"prop1"},
					DisplayKey:     "prop1",
					IncrementalKey: "prop2",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldBeNil)
		})

		Convey("Failed with invalid logic property type\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name:        "logic1",
							Type:        "invalid_type",
							DisplayName: "logic1",
						},
					},
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with unsupported logic property data source\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name:        "logic1",
							Type:        "cypher",
							DisplayName: "logic1",
							DataSource: &interfaces.ResourceInfo{
								Type: "operator",
								ID:   "res1",
							},
						},
					},
				},
			}
			err := ValidateObjectType(i18n.WithLanguage(ctx, i18n.AmericanEnglish), ot, true)
			So(err, ShouldNotBeNil)
			So(err.(*httperrors.HTTPError).ErrorDetails, ShouldEqual,
				"Logic property logic1 on object type object1 has unsupported data-source type operator; only cypher is supported.")
		})

		Convey("Failed with logic property empty parameter name\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name:        "logic1",
							Type:        "cypher",
							DisplayName: "logic1",
							DataSource: &interfaces.ResourceInfo{
								Type:      "cypher",
								Statement: "MATCH (n:object1) RETURN count(n)",
							},
							Parameters: []interfaces.Parameter{
								{
									Name: "",
								},
							},
						},
					},
				},
			}
			err := ValidateObjectType(i18n.WithLanguage(ctx, i18n.AmericanEnglish), ot, true)
			So(err, ShouldNotBeNil)
			So(err.(*httperrors.HTTPError).ErrorDetails, ShouldEqual,
				"A parameter on logic property logic1 for object type object1 requires name.")
		})

		Convey("Success with a backticked parameter name declared by its raw name\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{Name: "order-no", Type: "string", DisplayName: "order-no"},
					},
					PrimaryKeys: []string{"order-no"},
					DisplayKey:  "order-no",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name:        "logic1",
							Type:        "cypher",
							DisplayName: "logic1",
							DataSource: &interfaces.ResourceInfo{
								Type:      "cypher",
								Statement: "MATCH (n:object1 {`order-no`: $`order-no`}) RETURN count(n)",
							},
							Parameters: []interfaces.Parameter{
								{Name: "order-no", Type: "string", ValueFrom: "property", Value: "order-no"},
							},
						},
					},
				},
			}
			err := ValidateObjectType(i18n.WithLanguage(ctx, i18n.AmericanEnglish), ot, true)
			So(err, ShouldBeNil)
		})

		Convey("Failed with empty logic property type\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "prop1",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name:        "logic1",
							Type:        "",
							DisplayName: "logic1",
						},
					},
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Success with a valid cypher logic property\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{Name: "prop1", Type: "string", DisplayName: "prop1"},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic1", Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER, DisplayName: "logic1",
							DataSource: &interfaces.ResourceInfo{
								Type:      interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
								Statement: "MATCH (n:object1 {prop1: $id}) RETURN count(n)",
							},
							Parameters: []interfaces.Parameter{{Name: "id", Type: "string", ValueFrom: "property", Value: "prop1"}},
						},
					},
				},
			}
			err := ValidateObjectType(i18n.WithLanguage(ctx, i18n.AmericanEnglish), ot, true)
			So(err, ShouldBeNil)
		})

		Convey("Failed with the retired tool logic property\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{Name: "prop1", Type: "string", DisplayName: "prop1"},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic1", Type: "tool", DisplayName: "logic1",
							DataSource: &interfaces.ResourceInfo{Type: "tool", BoxID: "box1", ToolID: "tool1"},
						},
					},
				},
			}
			err := ValidateObjectType(i18n.WithLanguage(ctx, i18n.AmericanEnglish), ot, true)
			So(err, ShouldNotBeNil)
			So(err.(*httperrors.HTTPError).ErrorDetails, ShouldContainSubstring, "retired tool source")
		})

		Convey("Failed with a tool data source on a cypher logic property\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{Name: "prop1", Type: "string", DisplayName: "prop1"},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic1", Type: "cypher", DisplayName: "logic1",
							DataSource: &interfaces.ResourceInfo{Type: "cypher", Statement: "MATCH (n:object1) RETURN count(n)", ToolID: "tool1"},
						},
					},
				},
			}
			err := ValidateObjectType(i18n.WithLanguage(ctx, i18n.AmericanEnglish), ot, true)
			So(err, ShouldNotBeNil)
			So(err.(*httperrors.HTTPError).ErrorDetails, ShouldContainSubstring, "box_id, tool_id and result_path are not used")
		})

		Convey("Failed with a cypher logic property without a statement\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{Name: "prop1", Type: "string", DisplayName: "prop1"},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic1", Type: "cypher", DisplayName: "logic1",
							DataSource: &interfaces.ResourceInfo{Type: "cypher", Statement: "  "},
						},
					},
				},
			}
			err := ValidateObjectType(i18n.WithLanguage(ctx, i18n.AmericanEnglish), ot, true)
			So(err, ShouldNotBeNil)
			So(err.(*httperrors.HTTPError).ErrorDetails, ShouldContainSubstring, "requires data_source.statement")
		})

		Convey("Failed with a write statement\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{Name: "prop1", Type: "string", DisplayName: "prop1"},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic1", Type: "cypher", DisplayName: "logic1",
							DataSource: &interfaces.ResourceInfo{Type: "cypher", Statement: "MATCH (n:object1) DELETE n RETURN 1"},
						},
					},
				},
			}
			err := ValidateObjectType(i18n.WithLanguage(ctx, i18n.AmericanEnglish), ot, true)
			So(err, ShouldNotBeNil)
			So(err.(*httperrors.HTTPError).ErrorDetails, ShouldContainSubstring, "not a valid read-only Cypher statement")
		})

		Convey("Failed with a statement that does not parse\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{Name: "prop1", Type: "string", DisplayName: "prop1"},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic1", Type: "cypher", DisplayName: "logic1",
							DataSource: &interfaces.ResourceInfo{Type: "cypher", Statement: "MATCH (n RETURN"},
						},
					},
				},
			}
			err := ValidateObjectType(i18n.WithLanguage(ctx, i18n.AmericanEnglish), ot, true)
			So(err, ShouldNotBeNil)
			So(err.(*httperrors.HTTPError).ErrorDetails, ShouldContainSubstring, "not a valid read-only Cypher statement")
		})

		Convey("Failed when the statement uses an undeclared parameter\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{Name: "prop1", Type: "string", DisplayName: "prop1"},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic1", Type: "cypher", DisplayName: "logic1",
							DataSource: &interfaces.ResourceInfo{Type: "cypher", Statement: "MATCH (n:object1 {prop1: $id}) RETURN count(n)"},
						},
					},
				},
			}
			err := ValidateObjectType(i18n.WithLanguage(ctx, i18n.AmericanEnglish), ot, true)
			So(err, ShouldNotBeNil)
			So(err.(*httperrors.HTTPError).ErrorDetails, ShouldContainSubstring, "$id, which is not a declared parameter")
		})

		Convey("Failed when a declared parameter is not used\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{Name: "prop1", Type: "string", DisplayName: "prop1"},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic1", Type: "cypher", DisplayName: "logic1",
							DataSource: &interfaces.ResourceInfo{Type: "cypher", Statement: "MATCH (n:object1) RETURN count(n)"},
							Parameters: []interfaces.Parameter{{Name: "id", Type: "string", ValueFrom: "const", Value: "a"}},
						},
					},
				},
			}
			err := ValidateObjectType(i18n.WithLanguage(ctx, i18n.AmericanEnglish), ot, true)
			So(err, ShouldNotBeNil)
			So(err.(*httperrors.HTTPError).ErrorDetails, ShouldContainSubstring, "is not used in the statement")
		})

		Convey("Failed with invalid data property\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "",
							Type:        "string",
							DisplayName: "prop1",
						},
					},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
				},
			}
			err := ValidateObjectType(ctx, ot, true)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestValidateObjectTypeLocalizesInvalidParameterDetails(t *testing.T) {
	testCases := []struct {
		name     string
		language i18n.Language
		want     string
	}{
		{"English", i18n.AmericanEnglish, "Object type customer uses unsupported data-source type table; only resource is supported."},
		{"SimplifiedChinese", i18n.SimplifiedChinese, "对象类 customer 的数据来源类型 table 不支持，仅支持 resource。"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:       "customer",
					OTName:     "customer",
					DataSource: &interfaces.ResourceInfo{Type: "table"},
				},
			}
			err := ValidateObjectType(i18n.WithLanguage(context.Background(), testCase.language), objectType, false)
			if err == nil {
				t.Fatal("ValidateObjectType() error = nil, want invalid parameter error")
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

func TestObjectTypeRejectsDuplicatePrimaryKeys(t *testing.T) {
	ctx := i18n.WithLanguage(t.Context(), i18n.AmericanEnglish)
	for _, strictMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strictMode), func(t *testing.T) {
			objectType := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
				OTID: "device", OTName: "Device",
			}}
			for index := 0; index < 17; index++ {
				name := fmt.Sprintf("key_%d", index)
				objectType.DataProperties = append(objectType.DataProperties, &interfaces.DataProperty{
					Name: name, Type: "string", DisplayName: name,
				})
				objectType.PrimaryKeys = append(objectType.PrimaryKeys, name)
			}
			objectType.DisplayKey = objectType.PrimaryKeys[0]
			if err := ValidateObjectType(ctx, objectType, strictMode); err != nil {
				t.Fatalf("17 distinct primary keys should remain valid: %v", err)
			}

			objectType.PrimaryKeys = []string{"key_0", "key_1", "key_0"}
			err := ValidateObjectType(ctx, objectType, strictMode)
			httpErr, ok := err.(*httperrors.HTTPError)
			if !ok || httpErr.HTTPCode != http.StatusBadRequest ||
				httpErr.BaseError.ErrorCode != berrors.BknBackend_ObjectType_InvalidParameter {
				t.Fatalf("expected invalid parameter HTTP 400, got %v", err)
			}
			if detail, _ := httpErr.ErrorDetails.(string); !strings.Contains(detail, "key_0") {
				t.Fatalf("error details do not identify the duplicate key: %q", detail)
			}
		})
	}
}

func Test_PropertyDisplayNameBoundaries(t *testing.T) {
	ctx := i18n.WithLanguage(context.Background(), i18n.AmericanEnglish)
	testCases := []struct {
		name        string
		displayName string
		wantError   bool
	}{
		{name: "ASCII 40", displayName: strings.Repeat("a", 40)},
		{name: "ASCII 41", displayName: strings.Repeat("a", 41)},
		{name: "Chinese 127", displayName: strings.Repeat("名", 127)},
		{name: "mixed 128", displayName: strings.Repeat("a名", 63) + "😀b"},
		{name: "emoji 128", displayName: strings.Repeat("😀", 128)},
		{name: "emoji 129", displayName: strings.Repeat("😀", 129), wantError: true},
		{name: "empty", displayName: "", wantError: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			dataErr := ValidateDataProperty(ctx, &interfaces.DataProperty{
				Name:        "data_property",
				Type:        "string",
				DisplayName: testCase.displayName,
			}, true)

			logicErr := validateObjectTypeLogicProperties(ctx, &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTName: "object type",
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name:        "logic_property",
							Type:        interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
							DisplayName: testCase.displayName,
							DataSource: &interfaces.ResourceInfo{
								Type:      interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
								Statement: "MATCH (n:object1) RETURN count(n)",
							},
						},
					},
				},
			}, true)

			if testCase.wantError {
				if dataErr == nil || logicErr == nil {
					t.Fatalf("display name validation errors = (%v, %v), want both non-nil", dataErr, logicErr)
				}
				if testCase.displayName != "" {
					for _, err := range []error{dataErr, logicErr} {
						httpErr, ok := err.(*httperrors.HTTPError)
						if !ok {
							t.Fatalf("error type = %T, want *httperrors.HTTPError", err)
						}
						details, ok := httpErr.ErrorDetails.(string)
						if !ok || !strings.Contains(details, "128") {
							t.Fatalf("error details = %#v, want 128-character limit", httpErr.ErrorDetails)
						}
					}
				}
				return
			}

			if dataErr != nil || logicErr != nil {
				t.Fatalf("display name validation errors = (%v, %v), want nil", dataErr, logicErr)
			}
		})
	}
}

func Test_ValidatePropertyName(t *testing.T) {
	Convey("Test ValidatePropertyName\n", t, func() {
		ctx := context.Background()

		Convey("Success with valid property name\n", func() {
			err := ValidatePropertyName(ctx, "validProp")
			So(err, ShouldBeNil)
		})

		Convey("Failed with empty property name\n", func() {
			err := ValidatePropertyName(ctx, "")
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_NullParameter_PropertyName)
		})

		Convey("Failed with property name starting with underscore\n", func() {
			err := ValidatePropertyName(ctx, "_invalidProp")
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_ValidateDataProperties(t *testing.T) {
	Convey("Test ValidateDataProperties\n", t, func() {
		ctx := context.Background()

		Convey("Success with valid data properties\n", func() {
			propertyNames := []string{"prop1", "prop2"}
			dataProperties := []*interfaces.DataProperty{
				{
					Name:        "prop1",
					Type:        "string",
					DisplayName: "prop1",
				},
				{
					Name:        "prop2",
					Type:        "integer",
					DisplayName: "prop2",
				},
			}
			err := ValidateDataProperties(ctx, propertyNames, dataProperties, true)
			So(err, ShouldBeNil)
		})

		Convey("Failed with length mismatch\n", func() {
			propertyNames := []string{"prop1"}
			dataProperties := []*interfaces.DataProperty{
				{
					Name:        "prop1",
					Type:        "string",
					DisplayName: "prop1",
				},
				{
					Name:        "prop2",
					Type:        "integer",
					DisplayName: "prop2",
				},
			}
			err := ValidateDataProperties(ctx, propertyNames, dataProperties, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with property not in URL\n", func() {
			propertyNames := []string{"prop1"}
			dataProperties := []*interfaces.DataProperty{
				{
					Name:        "prop2",
					Type:        "string",
					DisplayName: "prop2",
				},
			}
			err := ValidateDataProperties(ctx, propertyNames, dataProperties, true)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_ValidateDataProperty(t *testing.T) {
	Convey("Test ValidateDataProperty\n", t, func() {
		ctx := context.Background()

		Convey("Success with valid data property\n", func() {
			prop := &interfaces.DataProperty{
				Name:        "prop1",
				Type:        "string",
				DisplayName: "prop1",
			}
			err := ValidateDataProperty(ctx, prop, true)
			So(err, ShouldBeNil)
		})

		Convey("Failed with invalid property type\n", func() {
			prop := &interfaces.DataProperty{
				Name:        "prop1",
				Type:        "invalid_type",
				DisplayName: "prop1",
			}
			err := ValidateDataProperty(ctx, prop, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Success with valid mask rule\n", func() {
			prop := &interfaces.DataProperty{
				Name:        "email",
				Type:        "string",
				DisplayName: "Email",
				MaskRule:    &maskrule.Rule{Kind: maskrule.KindFixed, Replacement: "保密"},
			}
			So(ValidateDataProperty(ctx, prop, true), ShouldBeNil)
		})

		Convey("Failed with mask rule type mismatch\n", func() {
			prop := &interfaces.DataProperty{
				Name:        "payload",
				Type:        "json",
				DisplayName: "Payload",
				MaskRule:    &maskrule.Rule{Kind: maskrule.KindFixed, Replacement: "*"},
			}
			So(ValidateDataProperty(ctx, prop, true), ShouldNotBeNil)
		})

		Convey("Failed with mask rule and missing property type\n", func() {
			prop := &interfaces.DataProperty{
				Name:        "secret",
				DisplayName: "Secret",
				MaskRule:    &maskrule.Rule{Kind: maskrule.KindFixed, Replacement: "*"},
			}
			err := ValidateDataProperty(i18n.WithLanguage(ctx, i18n.AmericanEnglish), prop, true)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.ErrorDetails, ShouldEqual,
				"Data property secret has invalid mask_rule: property type is required when mask_rule is set.")
		})

		Convey("Failed with empty mapped field name\n", func() {
			prop := &interfaces.DataProperty{
				Name:        "prop1",
				Type:        "string",
				DisplayName: "prop1",
				MappedField: &interfaces.Field{
					Name: "",
				},
			}
			err := ValidateDataProperty(ctx, prop, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed with retired property index_config\n", func() {
			var prop interfaces.DataProperty
			err := json.Unmarshal([]byte(`{"name":"prop1","type":"string","display_name":"prop1","index_config":{}}`), &prop)
			So(err, ShouldBeNil)
			So(ValidateDataProperty(ctx, &prop, true), ShouldNotBeNil)
		})
	})
}
