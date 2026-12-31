// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package knsearch

import (
	"testing"

	"github.com/smartystreets/goconvey/convey"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

func TestConvertObjectTypesToLocal_BriefKeepsDataSource(t *testing.T) {
	convey.Convey("brief keeps data_source and allowlisted platform tags but drops primary_keys/other tags/comment", t, func() {
		s := &localSearchImpl{}
		obj := &interfaces.ObjectType{
			ID:          "ot_order",
			Name:        "order",
			Tags:        []string{"t1", "bkn_source_text", "bkn_other"},
			Comment:     "订单",
			DataSource:  &interfaces.ResourceInfo{Type: "data_view", ID: "RID1", Name: "v"},
			PrimaryKeys: []string{"id"},
			DataProperties: []*interfaces.DataProperty{{
				Name:    "amount",
				Type:    "double",
				Comment: "金额",
			}},
		}

		brief := s.convertObjectTypesToLocal([]*interfaces.ObjectType{obj}, true, false)
		convey.So(len(brief), convey.ShouldEqual, 1)
		convey.So(brief[0].DataSource, convey.ShouldNotBeNil)
		convey.So(brief[0].DataSource.ID, convey.ShouldEqual, "RID1")
		convey.So(brief[0].PrimaryKeys, convey.ShouldBeEmpty)
		convey.So(brief[0].Tags, convey.ShouldResemble, []string{"bkn_source_text"})
		convey.So(brief[0].ConceptType, convey.ShouldEqual, "")
		convey.So(brief[0].DataProperties[0].Name, convey.ShouldEqual, "amount")
		convey.So(brief[0].DataProperties[0].Comment, convey.ShouldEqual, "") // brief Cut attribute remarks.

		full := s.convertObjectTypesToLocal([]*interfaces.ObjectType{obj}, false, false)
		convey.So(full[0].DataSource, convey.ShouldNotBeNil)
		convey.So(full[0].DataSource.ID, convey.ShouldEqual, "RID1")
		convey.So(full[0].PrimaryKeys, convey.ShouldResemble, []string{"id"})
		convey.So(full[0].Tags, convey.ShouldResemble, []string{"t1", "bkn_source_text", "bkn_other"})
		convey.So(full[0].ConceptType, convey.ShouldEqual, "object_type")
		convey.So(full[0].DataProperties[0].Comment, convey.ShouldEqual, "金额")
	})
}

// Without data the definitions are all there is to answer from, so brief keeps them.
func TestConvertObjectTypesToLocal_BriefKeepsTheDefinitionsWithoutData(t *testing.T) {
	got := (&localSearchImpl{}).convertObjectTypesToLocal([]*interfaces.ObjectType{{
		ID: "ot_backlog", Name: "backlog", Status: interfaces.ObjectTypeStatusNoData, PrimaryKeys: []string{"id"},
		DataProperties: []*interfaces.DataProperty{{Name: "qty", DisplayName: "欠交数量", Type: "decimal", Comment: "订单数量减已交数量"}},
	}}, true, false)[0]
	p := got.DataProperties[0]
	if got.Status != interfaces.ObjectTypeStatusNoData || len(got.PrimaryKeys) != 1 || p.DisplayName != "欠交数量" || p.Comment != "订单数量减已交数量" {
		t.Fatalf("object type = %+v, property = %+v", got, p)
	}
}
