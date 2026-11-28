// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package common

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBindJSON(t *testing.T) {
	type request struct {
		Name  string `json:"name" binding:"required"`
		Value any    `json:"value"`
	}
	var req request
	if err := BindJSON(strings.NewReader(`{"name":"example","value":9007199254740993,"extra":true}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.Name != "example" || req.Value != json.Number("9007199254740993") {
		t.Fatalf("bound request = %#v", req)
	}
	if err := BindJSON(strings.NewReader(`{"extra":true}`), new(request)); err == nil {
		t.Fatal("BindJSON accepted a request without the required name")
	}
}
