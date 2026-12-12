// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

func TestResourceLocalStateJSON(t *testing.T) {
	zero := int64(0)
	resource := &Resource{
		LocalIndexStatus:  ResourceLocalIndexStatusAvailable,
		LocalIndexName:    "vega-build-resource-task",
		SyncMark:          `{"mode":"batch","cursor":[]}`,
		RowCount:          &zero,
		EstimatedRowCount: &zero,
	}

	data, err := json.Marshal(resource)
	if err != nil {
		t.Fatalf("marshal Resource: %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("unmarshal Resource JSON: %v", err)
	}
	if got := payload["local_status"]; got != ResourceLocalIndexStatusAvailable {
		t.Fatalf("local_status = %v, want %q", got, ResourceLocalIndexStatusAvailable)
	}
	if got := payload["index_name"]; got != resource.LocalIndexName {
		t.Fatalf("index_name = %v, want %q", got, resource.LocalIndexName)
	}
	if _, exists := payload["sync_mark"]; exists {
		t.Fatalf("internal sync_mark must not be exposed: %s", data)
	}
	if got, exists := payload["row_count"]; !exists || got != float64(0) {
		t.Fatalf("row_count = %v, exists = %v, want an explicit zero", got, exists)
	}
	if got, exists := payload["estimated_row_count"]; !exists || got != float64(0) {
		t.Fatalf("estimated_row_count = %v, exists = %v, want an explicit zero", got, exists)
	}
}

func TestResourceSummaryJSONOmitsScale(t *testing.T) {
	typ := reflect.TypeOf(ResourceSummary{})
	for i := 0; i < typ.NumField(); i++ {
		jsonName := typ.Field(i).Tag.Get("json")
		if jsonName == "column_count,omitempty" || jsonName == "row_count,omitempty" || jsonName == "estimated_row_count,omitempty" {
			t.Fatalf("ResourceSummary must not define scale field %q", jsonName)
		}
	}
}

func TestLocalIndexFieldContract(t *testing.T) {
	if LocalIndexKeywordSubfieldName != "keyword" {
		t.Fatalf("LocalIndexKeywordSubfieldName = %q, want %q", LocalIndexKeywordSubfieldName, "keyword")
	}
	if DefaultTextKeywordIgnoreAbove != 256 {
		t.Fatalf("DefaultTextKeywordIgnoreAbove = %d, want %d", DefaultTextKeywordIgnoreAbove, 256)
	}
	if MaxKeywordIgnoreAbove != 8191 {
		t.Fatalf("MaxKeywordIgnoreAbove = %d, want %d", MaxKeywordIgnoreAbove, 8191)
	}
}

func TestIsPhysicalResourceCategory(t *testing.T) {
	for _, tc := range []struct {
		category string
		want     bool
	}{
		{ResourceCategoryTable, true},
		{ResourceCategoryFile, true},
		{ResourceCategoryFileset, true},
		{ResourceCategoryAPI, true},
		{ResourceCategoryMetric, true},
		{ResourceCategoryTopic, true},
		{ResourceCategoryIndex, true},
		{ResourceCategoryDataset, false},
		{ResourceCategoryLogicalView, false},
		{"", false},
		{"unknown", false},
		{CatalogTypePhysical, false},
	} {
		t.Run(tc.category, func(t *testing.T) {
			if got := IsPhysicalResourceCategory(tc.category); got != tc.want {
				t.Errorf("IsPhysicalResourceCategory(%q) = %v, want %v", tc.category, got, tc.want)
			}
		})
	}
}

func TestPropertyFilterableJSON(t *testing.T) {
	for _, literal := range []string{`{"type":"string"}`, `{"type":"string","filterable":false}`, `{"type":"json","filterable":true}`} {
		for _, codec := range []struct {
			name      string
			marshal   func(any) ([]byte, error)
			unmarshal func([]byte, any) error
		}{
			{"json", json.Marshal, json.Unmarshal},
			{
				"jsonv2",
				func(v any) ([]byte, error) { return jsoncodec.Marshal(v) },
				func(data []byte, v any) error { return jsoncodec.Unmarshal(data, v) },
			},
		} {
			t.Run(codec.name+literal, func(t *testing.T) {
				var property Property
				if err := codec.unmarshal([]byte(literal), &property); err != nil {
					t.Fatal(err)
				}
				encoded, err := codec.marshal(property)
				if err != nil {
					t.Fatal(err)
				}
				var again Property
				if err := codec.unmarshal(encoded, &again); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(property.Filterable, again.Filterable) {
					t.Fatalf("filterable changed on round trip: %s", encoded)
				}
				if property.Filterable == nil && strings.Contains(string(encoded), "filterable") {
					t.Fatalf("serialization filled a historical omission: %s", encoded)
				}
				if property.Filterable != nil && !*property.Filterable && !strings.Contains(string(encoded), `"filterable":false`) {
					t.Fatalf("explicit false lost: %s", encoded)
				}
			})
		}
	}
}
