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

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

// versionService stands in for the version service the paid image supplies;
// mounting routes never calls it.
type versionService struct{ interfaces.KNVersionService }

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
// binary; RegisterPublic adds the action-type, capability and version routes.
func TestRegisterCommunityMountsTheCommunityRoutes(t *testing.T) {
	restore := setGinMode()
	defer restore()
	ctrl := gomock.NewController(t)
	community := &restHandler{appSetting: &common.AppSetting{}}
	paid := &restHandler{appSetting: &common.AppSetting{},
		ats: bmock.NewMockActionTypeService(ctrl), cbs: bmock.NewMockCapabilityBindingService(ctrl), kvs: versionService{}}

	if community.HasProfessionalRoutes() || !paid.HasProfessionalRoutes() {
		t.Fatalf("HasProfessionalRoutes: community %v, paid %v", community.HasProfessionalRoutes(), paid.HasProfessionalRoutes())
	}
	want := mountedRoutes(community.RegisterPublic)
	if got := mountedRoutes(paid.RegisterCommunity); !reflect.DeepEqual(got, want) {
		t.Fatalf("RegisterCommunity of the paid image differs from the community binary:\n got  %v\n want %v", got, want)
	}
	all := mountedRoutes(paid.RegisterPublic)
	for _, route := range []string{
		"GET /api/bkn-backend/v1/knowledge-networks/:kn_id/action-types",
		"GET /api/bkn-backend/v1/knowledge-networks/:kn_id/capabilities",
		"GET /api/bkn-backend/v1/knowledge-networks/:kn_id/versions",
		"GET /api/bkn-backend/v1/knowledge-networks/:kn_id/versioning/operations/:key",
		"GET /api/bkn-backend/in/v1/knowledge-networks/:kn_id/versioning",
	} {
		i := sort.SearchStrings(all, route)
		if i == len(all) || all[i] != route {
			t.Errorf("RegisterPublic of the paid image does not mount %s", route)
		}
	}
}
