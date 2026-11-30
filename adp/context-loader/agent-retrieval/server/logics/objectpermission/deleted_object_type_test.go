// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package objectpermission

import (
	"context"
	"errors"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// schemaGone is a schema read of an object type ontology-query no longer finds.
func schemaGone() error {
	return &interfaces.ObjectTypeSchemaGoneError{Err: &httperrors.HTTPError{HTTPCode: 404}}
}

// An object type deleted after the network was listed used to fail its whole detail with a 404
// (#3496). It now keeps its summary with no properties, and the rest are filtered as usual.
func TestFilterListedObjectTypesKeepsADeletedObjectTypeWithoutProperties(t *testing.T) {
	access := selectiveSchemaAccess{fail: map[string]error{"ot-007": schemaGone()}}
	result, err := FilterListedObjectTypesBranch(context.Background(), access, "kn", "main", boundObjectTypes(60))
	if err != nil {
		t.Fatalf("one deleted object type failed the listing: %v", err)
	}
	if len(result) != 60 {
		t.Fatalf("got %d object types, want all 60", len(result))
	}
	for _, objectType := range result {
		want := 1
		if objectType.ID == "ot-007" {
			want = 0
		}
		if len(objectType.DataProperties) != want {
			t.Fatalf("%s exposes %d properties, want %d", objectType.ID, len(objectType.DataProperties), want)
		}
	}
	if result[7].EffectivePermissions != nil {
		t.Fatalf("deleted object type carries permissions %v", result[7].EffectivePermissions)
	}
}

// Every schema read finding its object type gone is what a deleted network looks like, so the
// listing fails as it did before.
func TestFilterListedObjectTypesFailsWhenEveryReadFindsItsObjectTypeGone(t *testing.T) {
	fail := map[string]error{}
	for _, objectType := range boundObjectTypes(3) {
		fail[objectType.ID] = schemaGone()
	}
	_, err := FilterListedObjectTypesBranch(context.Background(), selectiveSchemaAccess{fail: fail}, "kn", "main", boundObjectTypes(3))
	var gone *interfaces.ObjectTypeSchemaGoneError
	if !errors.As(err, &gone) {
		t.Fatalf("got %v, want the object type 404", err)
	}
}

// Only a read that found the object type gone is kept. Any other answer still fails the listing,
// and no property of the object type it was about is exposed.
func TestFilterListedObjectTypesStillFailsOnAnyOtherError(t *testing.T) {
	cases := []struct {
		name string
		fail map[string]error
	}{
		{"403", map[string]error{"ot-001": &httperrors.HTTPError{HTTPCode: 403}}},
		{"another 404", map[string]error{"ot-001": &httperrors.HTTPError{HTTPCode: 404}}},
		{"5xx", map[string]error{"ot-001": &infraErr.DependencyError{Err: &httperrors.HTTPError{HTTPCode: 503}, Body: []byte(`{}`)}}},
		{"no answer", map[string]error{"ot-001": errors.New("dial tcp: connection refused")}},
		{"a 403 beside a deleted one", map[string]error{"ot-001": schemaGone(), "ot-002": &httperrors.HTTPError{HTTPCode: 403}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			result, err := FilterListedObjectTypesBranch(context.Background(), selectiveSchemaAccess{fail: c.fail}, "kn", "main", boundObjectTypes(4))
			if err == nil || result != nil {
				t.Fatalf("got %d object types and err %v, want the failure", len(result), err)
			}
		})
	}
}

// Keeping a deleted object type is opt-in: a read of named object types still fails on it.
func TestFilterObjectTypesStillFailsOnADeletedObjectType(t *testing.T) {
	access := selectiveSchemaAccess{fail: map[string]error{"ot-001": schemaGone()}}
	if _, err := FilterObjectTypesBranch(context.Background(), access, "kn", "main", boundObjectTypes(4)); err == nil {
		t.Fatal("FilterObjectTypesBranch kept a deleted object type")
	}
	if _, err := FilterObjectTypes(context.Background(), access, "kn", boundObjectTypes(4)); err == nil {
		t.Fatal("FilterObjectTypes kept a deleted object type")
	}
}
