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

// After the instance is recalled and brought back: the local layer will reveal the nodes/messages after the instance is recalled.
// If it is not done (Schema-only, that is, the default path of the existing caller), even the field will not appear in the response.
// only_schema is handled by true by default: the caller of the existing kn_search will not suddenly recall additional instances.
func TestKnSearchReqToLocal_OnlySchemaDefaultsToTrue(t *testing.T) {
	convey.Convey("TestKnSearchReqToLocal_OnlySchemaDefaultsToTrue", t, func() {
		local := KnSearchReqToLocal(&interfaces.KnSearchReq{Query: "q", KnID: "kn-001"})
		convey.So(local.OnlySchema, convey.ShouldBeTrue)

		wantInstances := false
		local = KnSearchReqToLocal(&interfaces.KnSearchReq{Query: "q", KnID: "kn-001", OnlySchema: &wantInstances})
		convey.So(local.OnlySchema, convey.ShouldBeFalse)
	})
}
