// Copyright openbkn.ai

package objectpermission

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

type schemaAccessStub struct {
	response *interfaces.ObjectTypeSchemaResp
	err      error
}

type branchSchemaStub struct {
	schemaAccessStub
	branch string
}

func (s *branchSchemaStub) GetObjectTypeSchemaBranch(_ context.Context, _, branch, _ string) (*interfaces.ObjectTypeSchemaResp, error) {
	s.branch = branch
	return s.response, s.err
}

func TestFilterObjectTypesBranchUsesSameBranchForPermissions(t *testing.T) {
	objects := []*interfaces.ObjectType{{ID: "orders", DataSource: &interfaces.ResourceInfo{Type: "resource", ID: "orders"}, DataProperties: []*interfaces.DataProperty{{Name: "amount"}}}}
	reader := &branchSchemaStub{schemaAccessStub: schemaAccessStub{response: &interfaces.ObjectTypeSchemaResp{EffectivePermissions: map[string]interfaces.PropertyAccessLevel{"amount": interfaces.PropertyAccessFull}}}}
	filtered, err := FilterObjectTypesBranch(context.Background(), reader, "kn1", "release", objects)
	if err != nil || reader.branch != "release" || len(filtered) != 1 || len(filtered[0].DataProperties) != 1 {
		t.Fatalf("branch=%q filtered=%+v err=%v", reader.branch, filtered, err)
	}
	if _, err := FilterObjectTypesBranch(context.Background(), reader.schemaAccessStub, "kn1", "release", objects); err == nil {
		t.Fatal("non-main permission read fell back to main")
	}
}

func (s schemaAccessStub) GetObjectTypeSchema(context.Context, string, string) (*interfaces.ObjectTypeSchemaResp, error) {
	return s.response, s.err
}

func TestFilterObjectTypesAppliesEffectivePermissionPlan(t *testing.T) {
	objects := []*interfaces.ObjectType{{
		ID:          "customer",
		DataSource:  &interfaces.ResourceInfo{Type: "resource", ID: "customers"},
		PrimaryKeys: []string{"id", "secret"},
		DataProperties: []*interfaces.DataProperty{
			{Name: "id", ConditionOperations: []interfaces.KnOperationType{interfaces.KnOperationTypeEqual}},
			{Name: "phone", ConditionOperations: []interfaces.KnOperationType{interfaces.KnOperationTypeLike}},
			{Name: "notes", ConditionOperations: []interfaces.KnOperationType{interfaces.KnOperationTypeMatch}},
			{Name: "secret", ConditionOperations: []interfaces.KnOperationType{interfaces.KnOperationTypeEqual}},
		},
		LogicProperties: []*interfaces.LogicPropertyDef{
			{Name: "visible_logic", Parameters: []interfaces.PropertyParameter{{ValueFrom: "property", Value: "id"}}},
			{Name: "hidden_logic", Parameters: []interfaces.PropertyParameter{{ValueFrom: "property", Value: "phone"}}},
		},
	}}
	permissions := map[string]interfaces.PropertyAccessLevel{
		"id": interfaces.PropertyAccessFull, "phone": interfaces.PropertyAccessMasked,
		"notes": interfaces.PropertyAccessSchema, "secret": interfaces.PropertyAccessNone,
	}

	filtered, err := FilterObjectTypes(context.Background(), schemaAccessStub{response: &interfaces.ObjectTypeSchemaResp{
		EffectivePermissions: permissions,
	}}, "kn-1", objects)
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 1 || len(filtered[0].DataProperties) != 3 {
		t.Fatalf("filtered object types = %#v", filtered)
	}
	if got := filtered[0].DataProperties[0].ConditionOperations; len(got) != 1 {
		t.Fatalf("full property operations = %#v", got)
	}
	if got := filtered[0].DataProperties[1].ConditionOperations; len(got) != 0 {
		t.Fatalf("masked property advertised operations = %#v", got)
	}
	if got := filtered[0].DataProperties[2].ConditionOperations; len(got) != 0 {
		t.Fatalf("schema-only property advertised operations = %#v", got)
	}
	if !reflect.DeepEqual(filtered[0].PrimaryKeys, []string{"id"}) {
		t.Fatalf("primary keys = %#v", filtered[0].PrimaryKeys)
	}
	if len(filtered[0].LogicProperties) != 1 || filtered[0].LogicProperties[0].Name != "visible_logic" {
		t.Fatalf("logic properties = %#v", filtered[0].LogicProperties)
	}
	if _, exists := filtered[0].EffectivePermissions["secret"]; exists {
		t.Fatal("none permission must not be exposed")
	}
	if len(objects[0].DataProperties) != 4 || len(objects[0].LogicProperties) != 2 {
		t.Fatal("source object type was mutated")
	}
}

func TestFilterObjectTypesDeniesUnknownPermission(t *testing.T) {
	objects := []*interfaces.ObjectType{{ID: "customer", DataSource: &interfaces.ResourceInfo{Type: "resource", ID: "customers"}, DataProperties: []*interfaces.DataProperty{{Name: "email"}}}}
	filtered, err := FilterObjectTypes(context.Background(), schemaAccessStub{response: &interfaces.ObjectTypeSchemaResp{
		EffectivePermissions: map[string]interfaces.PropertyAccessLevel{"email": "future-level"},
	}}, "kn-1", objects)
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered[0].DataProperties) != 0 || len(filtered[0].EffectivePermissions) != 0 {
		t.Fatalf("unknown permission was exposed: %#v", filtered[0])
	}
}

// An object type without data still defines properties, and the caller's permission on them does
// not depend on data: it used to be listed with none at all.
func TestFilterObjectTypesKeepsThePropertiesOfAnUnboundObject(t *testing.T) {
	for name, source := range map[string]*interfaces.ResourceInfo{"absent": nil, "without an id": {Type: "resource"}} {
		objects := []*interfaces.ObjectType{{ID: "unbound", DataSource: source, PrimaryKeys: []string{"id"},
			DataProperties: []*interfaces.DataProperty{{Name: "id"}, {Name: "secret"}}}}
		filtered, err := FilterObjectTypes(context.Background(), schemaAccessStub{response: &interfaces.ObjectTypeSchemaResp{
			EffectivePermissions: map[string]interfaces.PropertyAccessLevel{
				"id": interfaces.PropertyAccessFull, "secret": interfaces.PropertyAccessNone},
		}}, "kn-1", objects)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(filtered) != 1 || len(filtered[0].DataProperties) != 1 || filtered[0].DataProperties[0].Name != "id" ||
			!reflect.DeepEqual(filtered[0].PrimaryKeys, []string{"id"}) || filtered[0].Status != interfaces.ObjectTypeStatusNoData {
			t.Fatalf("%s: unbound object result = %#v", name, filtered[0])
		}
		if objects[0].Status != "" {
			t.Fatalf("%s: source object type was mutated", name)
		}
	}
}

// A refused read, as from an ontology-query that knows no schema without data, keeps the object
// type listed and exposes nothing; a fault still fails the call.
func TestFilterObjectTypesKeepsAnUnboundObjectWhoseReadIsRefused(t *testing.T) {
	objects := []*interfaces.ObjectType{{ID: "unbound", DataProperties: []*interfaces.DataProperty{{Name: "secret"}}}}
	for _, code := range []int{400, 403} {
		filtered, err := FilterObjectTypes(context.Background(), schemaAccessStub{err: &httperrors.HTTPError{HTTPCode: code}}, "kn-1", objects)
		if err != nil {
			t.Fatalf("%d: %v", code, err)
		}
		if len(filtered) != 1 || len(filtered[0].DataProperties) != 0 || filtered[0].Status != interfaces.ObjectTypeStatusNoData {
			t.Fatalf("%d: unbound object result = %#v", code, filtered)
		}
	}
	if _, err := FilterObjectTypes(context.Background(), schemaAccessStub{err: &httperrors.HTTPError{HTTPCode: 503}}, "kn-1", objects); err == nil {
		t.Fatal("a failed read passed for an answer")
	}
}

func TestFilterObjectTypesSupportsLegacyBindingWithoutType(t *testing.T) {
	objects := []*interfaces.ObjectType{{
		ID:         "legacy",
		DataSource: &interfaces.ResourceInfo{ID: "legacy-view"},
		DataProperties: []*interfaces.DataProperty{
			{Name: "visible"}, {Name: "hidden"},
		},
	}}
	filtered, err := FilterObjectTypes(context.Background(), schemaAccessStub{response: &interfaces.ObjectTypeSchemaResp{
		EffectivePermissions: map[string]interfaces.PropertyAccessLevel{"visible": interfaces.PropertyAccessFull},
	}}, "kn-1", objects)
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 1 || len(filtered[0].DataProperties) != 1 || filtered[0].DataProperties[0].Name != "visible" {
		t.Fatalf("legacy resource binding was not authorized: %#v", filtered)
	}
}

// recordingSchemaAccess answers every object type and reports how many reads
// were ever in flight at once, which is what "no longer serial" means here.
type recordingSchemaAccess struct {
	mu            sync.Mutex
	inFlight      int
	peak          int
	calls         int
	seen          []string
	block         chan struct{}
	release       sync.Once
	failOn        map[string]error
	afterFail     func()
	waitForCancel bool
}

func (r *recordingSchemaAccess) GetObjectTypeSchema(ctx context.Context, _, otID string) (*interfaces.ObjectTypeSchemaResp, error) {
	r.mu.Lock()
	r.calls++
	r.seen = append(r.seen, otID)
	r.inFlight++
	if r.inFlight > r.peak {
		r.peak = r.inFlight
	}
	reached := r.inFlight
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.inFlight--
		r.mu.Unlock()
	}()

	// Hold every reader until the pool is full, so the peak below is the bound
	// the code enforces and not a scheduling accident.
	if r.block != nil {
		if reached >= schemaFanOut {
			r.release.Do(func() { close(r.block) })
		}
		select {
		case <-r.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := r.failOn[otID]; err != nil {
		if r.afterFail != nil {
			r.afterFail()
		}
		return nil, err
	}
	if r.waitForCancel {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &interfaces.ObjectTypeSchemaResp{
		EffectivePermissions: map[string]interfaces.PropertyAccessLevel{"id": interfaces.PropertyAccessFull},
	}, nil
}

func boundObjectTypes(n int) []*interfaces.ObjectType {
	objects := make([]*interfaces.ObjectType, 0, n)
	for i := range n {
		objects = append(objects, &interfaces.ObjectType{
			ID:             fmt.Sprintf("ot-%03d", i),
			DataSource:     &interfaces.ResourceInfo{Type: "resource", ID: "res"},
			DataProperties: []*interfaces.DataProperty{{Name: "id"}},
		})
	}
	return objects
}

// The regression #1877 reported: one read at a time made get_kn_detail's cost
// the network's size times a round trip, which a 1000-object network could not
// pay inside a caller's timeout.
func TestFilterObjectTypesReadsSchemasConcurrently(t *testing.T) {
	access := &recordingSchemaAccess{block: make(chan struct{})}
	objects := boundObjectTypes(64)

	result, err := FilterObjectTypes(context.Background(), access, "kn", objects)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result) != len(objects) {
		t.Fatalf("got %d object types, want %d", len(result), len(objects))
	}
	if access.calls != len(objects) {
		t.Fatalf("got %d schema reads, want %d", access.calls, len(objects))
	}
	if access.peak < 2 {
		t.Fatalf("peak concurrent reads = %d: the schema fan-out is serial again (#1877)", access.peak)
	}
	if access.peak != schemaFanOut {
		t.Fatalf("peak concurrent reads = %d, want the whole pool of %d", access.peak, schemaFanOut)
	}
}

// A binding of another kind has no property plan to read, so it must not cost a
// round trip -- and must still hold its place in the answer.
func TestFilterObjectTypesKeepsCallerOrderAndSkipsOtherBindings(t *testing.T) {
	access := &recordingSchemaAccess{}
	objects := boundObjectTypes(24)
	objects[5] = &interfaces.ObjectType{ID: "other", DataSource: &interfaces.ResourceInfo{Type: "data_view", ID: "v"}, DataProperties: []*interfaces.DataProperty{{Name: "id"}}}
	objects[11] = nil

	result, err := FilterObjectTypes(context.Background(), access, "kn", objects)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if access.calls != 22 {
		t.Fatalf("got %d schema reads, want 22 (24 minus one other binding and one nil)", access.calls)
	}
	want := make([]string, 0, 23)
	for _, objectType := range objects {
		if objectType != nil {
			want = append(want, objectType.ID)
		}
	}
	got := make([]string, 0, len(result))
	for _, objectType := range result {
		got = append(got, objectType.ID)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("order not preserved:\n got %v\nwant %v", got, want)
	}
}

// Concurrency must not make the reported failure depend on which read lost the
// race, so the lowest-index failure wins and our own cancellation stays quiet.
func TestFilterObjectTypesReportsTheFirstFailureInCallerOrder(t *testing.T) {
	boom := errors.New("ontology-query refused ot-002")
	for range 20 {
		access := &recordingSchemaAccess{failOn: map[string]error{
			"ot-002": boom,
			"ot-005": errors.New("ontology-query refused ot-005"),
		}}
		_, err := FilterObjectTypes(context.Background(), access, "kn", boundObjectTypes(64))
		if !errors.Is(err, boom) {
			t.Fatalf("got error %v, want %v", err, boom)
		}
	}
}

// A failure stops the fan-out instead of paying for the rest of the network.
func TestFilterObjectTypesStopsReadingAfterAFailure(t *testing.T) {
	refused := errors.New("refused")
	// Other reads cannot finish before the refusal, so the test measures reads
	// queued after cancellation rather than whether ot-000 was scheduled first.
	access := &recordingSchemaAccess{
		failOn:        map[string]error{"ot-000": refused},
		waitForCancel: true,
	}
	if _, err := FilterObjectTypes(context.Background(), access, "kn", boundObjectTypes(512)); !errors.Is(err, refused) {
		t.Fatalf("error = %v, want the original refusal", err)
	}
	access.mu.Lock()
	defer access.mu.Unlock()
	if access.calls > schemaFanOut {
		t.Fatalf("read %d schemas after a refusal, want at most %d in-flight reads", access.calls, schemaFanOut)
	}
}

func TestFilterObjectTypesDoesNotReadWhenCallerAlreadyCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	access := &recordingSchemaAccess{}
	_, err := FilterObjectTypes(ctx, access, "kn", boundObjectTypes(512))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want caller cancellation", err)
	}
	if access.calls != 0 {
		t.Fatalf("read %d schemas for a canceled caller", access.calls)
	}
}

// A caller that gives up mid-fan-out gets an error, not a network quietly short
// the object types whose reads never ran.
func TestFilterObjectTypesReportsCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	access := &recordingSchemaAccess{afterFail: cancel, failOn: map[string]error{}}
	access.failOn["ot-000"] = context.Canceled

	_, err := FilterObjectTypes(ctx, access, "kn", boundObjectTypes(128))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got error %v, want context.Canceled", err)
	}
}

// selectiveSchemaAccess answers every read with a full permission plan except
// the ids in hang, which never answer until their context ends, and the ids in
// fail, which return that error.
type selectiveSchemaAccess struct {
	hang map[string]bool
	fail map[string]error
}

func (s selectiveSchemaAccess) GetObjectTypeSchema(ctx context.Context, _ string, otID string) (*interfaces.ObjectTypeSchemaResp, error) {
	if s.hang[otID] {
		<-ctx.Done()
		return nil, fmt.Errorf("get schema %s: %w", otID, ctx.Err())
	}
	if err := s.fail[otID]; err != nil {
		return nil, err
	}
	return &interfaces.ObjectTypeSchemaResp{EffectivePermissions: map[string]interfaces.PropertyAccessLevel{
		"id": interfaces.PropertyAccessFull,
	}}, nil
}

// The failure #1906 reported: one schema read that never answered held
// search_schema until the caller's own deadline, and took every finished read
// down with it.
func TestFilterObjectTypesDegradingKeepsAHungReadWithoutProperties(t *testing.T) {
	access := selectiveSchemaAccess{hang: map[string]bool{"ot-003": true}}
	started := time.Now()
	result, degraded, err := FilterObjectTypesDegrading(context.Background(), access, "kn",
		boundObjectTypes(10), 50*time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("took %v: the hung read was not cut off", elapsed)
	}
	if !reflect.DeepEqual(degraded, []string{"ot-003"}) {
		t.Fatalf("degraded = %v, want [ot-003]", degraded)
	}
	if len(result) != 10 {
		t.Fatalf("got %d object types, want all 10", len(result))
	}
	for _, objectType := range result {
		want := 1
		if objectType.ID == "ot-003" {
			want = 0
		}
		if len(objectType.DataProperties) != want {
			t.Fatalf("%s exposes %d properties, want %d", objectType.ID, len(objectType.DataProperties), want)
		}
	}
}

func TestFilterObjectTypesDegradingTreatsOnlyDependencyFaultsAsTransient(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		degraded bool
	}{
		{"5xx", &infraErr.DependencyError{Err: &httperrors.HTTPError{HTTPCode: 503}, Body: []byte(`{}`)}, true},
		{"5xx with an empty body", &infraErr.DependencyError{Err: &httperrors.HTTPError{HTTPCode: 502}, Body: []byte{}}, true},
		{"undecodable answer", &httperrors.HTTPError{HTTPCode: 500}, false},
		{"no HTTP answer", errors.New("dial tcp: connection refused"), true},
		{"403", &httperrors.HTTPError{HTTPCode: 403}, false},
		{"404", &httperrors.HTTPError{HTTPCode: 404}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			access := selectiveSchemaAccess{fail: map[string]error{"ot-001": c.err}}
			_, degraded, err := FilterObjectTypesDegrading(context.Background(), access, "kn",
				boundObjectTypes(4), time.Second)
			if c.degraded && (err != nil || !reflect.DeepEqual(degraded, []string{"ot-001"})) {
				t.Fatalf("degraded = %v err = %v, want ot-001 degraded", degraded, err)
			}
			if !c.degraded && err == nil {
				t.Fatalf("an explicit %s answer was degraded instead of failing the call", c.name)
			}
		})
	}
}

// Degrading is opt-in: the plain filter still fails on a dependency fault.
func TestFilterObjectTypesStillFailsOnDependencyFault(t *testing.T) {
	access := selectiveSchemaAccess{fail: map[string]error{"ot-001": &infraErr.DependencyError{Err: &httperrors.HTTPError{HTTPCode: 503}, Body: []byte(`{}`)}}}
	if _, err := FilterObjectTypes(context.Background(), access, "kn", boundObjectTypes(4)); err == nil {
		t.Fatal("expected the 503 to fail the call")
	}
}

// The caller leaving is not a dependency fault and is never degraded.
func TestFilterObjectTypesDegradingReportsCallerDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	access := selectiveSchemaAccess{hang: map[string]bool{"ot-000": true, "ot-001": true}}
	_, _, err := FilterObjectTypesDegrading(ctx, access, "kn", boundObjectTypes(4), time.Minute)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got error %v, want the caller's deadline", err)
	}
}
