// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package objectpermission

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// resourceGone is a schema read of an object type whose bound resource ontology-query no longer finds.
func resourceGone() error {
	return &interfaces.ObjectTypeSchemaGoneError{Err: &httperrors.HTTPError{HTTPCode: 404}, DataSourceGone: true}
}

// An object type bound to a missing resource keeps its summary with no properties, marked with
// the resource that is gone, while the rest are filtered as usual (#3436).
func TestFilterListedObjectTypesMarksAnObjectTypeWhoseResourceIsGone(t *testing.T) {
	access := selectiveSchemaAccess{fail: map[string]error{"ot-007": resourceGone()}}
	objectTypes := boundObjectTypes(60)
	objectTypes[7].DataSource.ID = "res-missing"
	result, err := FilterListedObjectTypesBranch(context.Background(), access, "kn", "main", objectTypes)
	if err != nil {
		t.Fatalf("one dangling object type failed the listing: %v", err)
	}
	if len(result) != 60 {
		t.Fatalf("got %d object types, want all 60", len(result))
	}
	for _, objectType := range result {
		if objectType.ID != "ot-007" {
			if objectType.Status != "" || objectType.DanglingReason != nil || len(objectType.DataProperties) != 1 {
				t.Fatalf("healthy %s was changed: %+v", objectType.ID, objectType)
			}
			continue
		}
		if objectType.Status != interfaces.ObjectTypeStatusDangling || len(objectType.DataProperties) != 0 ||
			objectType.EffectivePermissions != nil {
			t.Fatalf("dangling object type = %+v", objectType)
		}
		if want := (&interfaces.DanglingReason{Kind: "resource_not_found", ResourceID: "res-missing"}); !reflect.DeepEqual(objectType.DanglingReason, want) {
			t.Fatalf("reason = %+v, want %+v", objectType.DanglingReason, want)
		}
	}
	if ids := DanglingObjectTypeIDs(result); !reflect.DeepEqual(ids, []string{"ot-007"}) {
		t.Fatalf("dangling ids = %v", ids)
	}
	if ids := DanglingObjectTypeIDs(boundObjectTypes(3)); ids != nil {
		t.Fatalf("a healthy network lists dangling ids %v", ids)
	}
}

// Every resource of a network being gone is a network with dangling references, not a deleted
// network, so the listing is still answered, each object type marked.
func TestFilterListedObjectTypesAnswersWhenEveryResourceIsGone(t *testing.T) {
	fail := map[string]error{}
	for _, objectType := range boundObjectTypes(3) {
		fail[objectType.ID] = resourceGone()
	}
	result, err := FilterListedObjectTypesBranch(context.Background(), selectiveSchemaAccess{fail: fail}, "kn", "main", boundObjectTypes(3))
	if err != nil || len(DanglingObjectTypeIDs(result)) != 3 {
		t.Fatalf("got %d dangling, err %v", len(DanglingObjectTypeIDs(result)), err)
	}
}

// Only the missing-resource answer degrades. A refusal or any other 4xx still fails the listing,
// beside a dangling object type as well, so a hidden resource is never read as a missing one.
func TestFilterListedObjectTypesStillFailsOnARefusalBesideADanglingOne(t *testing.T) {
	cases := map[string]error{
		"403": &httperrors.HTTPError{HTTPCode: 403},
		"401": &httperrors.HTTPError{HTTPCode: 401},
		"400": &httperrors.HTTPError{HTTPCode: 400},
		"404": &httperrors.HTTPError{HTTPCode: 404},
	}
	for name, refusal := range cases {
		t.Run(name, func(t *testing.T) {
			access := selectiveSchemaAccess{fail: map[string]error{"ot-001": resourceGone(), "ot-002": refusal}}
			result, err := FilterListedObjectTypesBranch(context.Background(), access, "kn", "main", boundObjectTypes(4))
			if err == nil || result != nil {
				t.Fatalf("got %d object types and err %v, want the failure", len(result), err)
			}
			var gone *interfaces.ObjectTypeSchemaGoneError
			if errors.As(err, &gone) {
				t.Fatalf("the failure is the dangling answer: %v", err)
			}
		})
	}
}

// Keeping a dangling object type is opt-in too: a read of named object types still fails on it.
func TestFilterObjectTypesStillFailsOnAnObjectTypeWhoseResourceIsGone(t *testing.T) {
	access := selectiveSchemaAccess{fail: map[string]error{"ot-001": resourceGone()}}
	if _, err := FilterObjectTypesBranch(context.Background(), access, "kn", "main", boundObjectTypes(4)); err == nil {
		t.Fatal("FilterObjectTypesBranch kept a dangling object type")
	}
}
