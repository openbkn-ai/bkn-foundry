// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"reflect"
	"sort"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
)

func mountedRoutes(register func(*gin.Engine)) []string {
	engine := gin.New()
	register(engine)
	var routes []string
	for _, route := range engine.Routes() {
		routes = append(routes, route.Method+" "+route.Path)
	}
	sort.Strings(routes)
	return routes
}

// Below Professional the paid image mounts exactly the routes of the community
// binary; RegisterPublic adds the action routes.
func TestRegisterCommunityMountsTheCommunityRoutes(t *testing.T) {
	restore := setGinMode()
	defer restore()
	ctrl := gomock.NewController(t)
	community := NewRestHandler(&common.AppSetting{})
	paid := NewRestHandlerWithActionModeling(&common.AppSetting{}, omock.NewMockActionTypeService(ctrl),
		omock.NewMockActionSchedulerService(ctrl), omock.NewMockActionLogsService(ctrl))

	if community.HasProfessionalRoutes() || !paid.HasProfessionalRoutes() {
		t.Fatalf("HasProfessionalRoutes: community %v, paid %v", community.HasProfessionalRoutes(), paid.HasProfessionalRoutes())
	}
	want := mountedRoutes(community.RegisterPublic)
	if got := mountedRoutes(paid.RegisterCommunity); !reflect.DeepEqual(got, want) {
		t.Fatalf("RegisterCommunity of the paid image differs from the community binary:\n got  %v\n want %v", got, want)
	}
	all := mountedRoutes(paid.RegisterPublic)
	for _, route := range []string{
		"POST /api/ontology-query/v1/knowledge-networks/:kn_id/action-types/:at_id/execute",
		"GET /api/ontology-query/in/v1/knowledge-networks/:kn_id/action-logs",
		"POST /api/ontology-query/v1/knowledge-networks/:kn_id/action-trial",
	} {
		i := sort.SearchStrings(all, route)
		if i == len(all) || all[i] != route {
			t.Errorf("RegisterPublic of the paid image does not mount %s", route)
		}
	}
}
