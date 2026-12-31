// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

// The list and the detail must give the same answer, so every case runs through both.
func TestObjectTypeWritable(t *testing.T) {
	bound := func(id string) *interfaces.ResourceInfo {
		return &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: id}
	}
	key := []string{"id"}
	resource := func(category string, builtin bool) *interfaces.VegaResource {
		return &interfaces.VegaResource{ID: "r1", Category: category, Builtin: builtin}
	}
	dataset := resource(interfaces.ResourceCategoryDataset, false)
	cases := []struct {
		name     string
		source   *interfaces.ResourceInfo
		keys     []string
		kinds    []string
		resource *interfaces.VegaResource
		err      error
		want     string // the JSON of the two fields
	}{
		{name: "dataset with a key", source: bound("r1"), keys: key, resource: dataset, want: `{"writable":true}`},
		{name: "dataset without a key", source: bound("r1"), resource: dataset,
			want: `{"writable":false,"read_only_reason":"no_primary_key"}`},
		{name: "table", source: bound("r1"), keys: key, resource: resource("table", false),
			want: `{"writable":false,"read_only_reason":"read_only_data"}`},
		{name: "table without a key names the data first", source: bound("r1"), resource: resource("table", false),
			want: `{"writable":false,"read_only_reason":"read_only_data"}`},
		{name: "API", source: bound("r1"), keys: key, resource: resource(interfaces.ResourceCategoryAPI, false),
			want: `{"writable":false,"read_only_reason":"read_only_data"}`},
		{name: "built-in dataset", source: bound("r1"), keys: key, resource: resource(interfaces.ResourceCategoryDataset, true),
			want: `{"writable":false,"read_only_reason":"platform_data"}`},
		{name: "event class", source: bound("r1"), keys: key, kinds: []string{interfaces.ObjectTypeKindEvent}, resource: dataset,
			want: `{"writable":false,"read_only_reason":"platform_data"}`},
		{name: "event class whose resource cannot be read", source: bound("r1"), keys: key,
			kinds: []string{interfaces.ObjectTypeKindEvent}, err: errors.New("vega is down"),
			want: `{"writable":false,"read_only_reason":"platform_data"}`},
		{name: "no data source", keys: key, want: `{"writable":false,"read_only_reason":"no_data"}`},
		{name: "empty data source", source: &interfaces.ResourceInfo{}, keys: key,
			want: `{"writable":false,"read_only_reason":"no_data"}`},
		{name: "legacy view", source: &interfaces.ResourceInfo{Type: "data_view", ID: "dv1"}, keys: key,
			want: `{"writable":false,"read_only_reason":"read_only_data"}`},
		{name: "deleted resource", source: bound("r1"), keys: key,
			want: `{"writable":false,"read_only_reason":"resource_missing"}`},
		{name: "resource cannot be read", source: bound("r1"), keys: key, err: errors.New("vega is down"), want: `{}`},
	}
	for _, c := range cases {
		for _, view := range []string{"list", "detail"} {
			t.Run(c.name+"/"+view, func(t *testing.T) {
				vbs := bmock.NewMockVegaBackendService(gomock.NewController(t))
				var found []*interfaces.VegaResource
				if c.resource != nil {
					found = append(found, c.resource)
				}
				vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"r1"}, false).Return(found, c.err).AnyTimes()
				vbs.EXPECT().GetResourceByID(gomock.Any(), "r1").Return(nil, c.err).AnyTimes()
				service := &objectTypeService{vbs: vbs}
				// The leftovers of an earlier answer must not survive.
				stale := true
				objectType := &interfaces.ObjectType{Kinds: c.kinds, Writable: &stale, ReadOnlyReason: "stale",
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", DataSource: c.source, PrimaryKeys: c.keys}}

				if view == "list" {
					service.enrichObjectTypeIndexStatuses(context.Background(), []*interfaces.ObjectType{objectType})
					if objectType.PrimaryKeys != nil {
						t.Fatalf("primary keys = %v, want none in a summary", objectType.PrimaryKeys)
					}
				} else if err := service.enrichObjectTypes(context.Background(), []*interfaces.ObjectType{objectType}); err != nil {
					t.Fatal(err)
				}

				if got := writableJSON(t, objectType); got != c.want {
					t.Fatalf("got %s, want %s", got, c.want)
				}
			})
		}
	}
}

// A caller who may not see the key property still learns that the object type is writable.
func TestObjectTypeWritableIgnoresHiddenPrimaryKey(t *testing.T) {
	writable := true
	filtered := filterObjectTypeForRead(&interfaces.ObjectType{Writable: &writable,
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{PrimaryKeys: []string{"id"}}}, map[string]struct{}{})
	if len(filtered.PrimaryKeys) != 0 {
		t.Fatalf("primary keys = %v, want them hidden", filtered.PrimaryKeys)
	}
	if got := writableJSON(t, filtered); got != `{"writable":true}` {
		t.Fatalf("got %s", got)
	}
}

func writableJSON(t *testing.T, objectType *interfaces.ObjectType) string {
	t.Helper()
	encoded, err := json.Marshal(objectType)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, name := range []string{"writable", "read_only_reason"} {
		if value, ok := fields[name]; ok {
			parts = append(parts, `"`+name+`":`+string(value))
		}
	}
	return "{" + strings.Join(parts, ",") + "}"
}
