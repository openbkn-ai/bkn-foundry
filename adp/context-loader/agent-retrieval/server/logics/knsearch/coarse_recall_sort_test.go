// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package knsearch

import "testing"

// A word can match more concepts than one page holds. The backend then pages
// on, which it refuses to do unless the last sort key is unique.
func TestCoarseRecallSortsByScoreThenID(t *testing.T) {
	sort := (&localSearchImpl{}).buildCoarseRecallQuery("kn1", "order line", 300, nil).Sort
	if len(sort) != 2 || sort[0].Field != "_score" || sort[0].Direction != "desc" {
		t.Fatalf("sort = %+v, want the score first and a tiebreaker after it", sort)
	}
	if sort[1].Field != "id" || sort[1].Direction != "asc" {
		t.Fatalf("last sort key = %+v, want id asc", sort[1])
	}
}
