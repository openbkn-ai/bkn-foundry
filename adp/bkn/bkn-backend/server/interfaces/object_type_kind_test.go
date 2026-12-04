// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

// A request body is read with encoding/json, a stored configuration with jsoncodec; both read the
// list of handlings, the escalation, and the single handling_action written before handlings were a
// list, each reading numbers its own way.
func TestObjectTypeEventReadsHandlingsAndTheSingleHandlingAction(t *testing.T) {
	decoders := map[string]func([]byte, any) error{
		"request": json.Unmarshal,
		"stored":  func(data []byte, v any) error { return jsoncodec.Unmarshal(data, v) },
	}
	numbers := map[string]any{"request": float64(3), "stored": json.Number("3")}
	for name, decode := range decoders {
		t.Run(name, func(t *testing.T) {
			var listed ObjectTypeEvent
			err := decode([]byte(`{"source":"rule","subject":"pod","handlings":[`+
				`{"action_type_id":"restart_pod","mode":"auto","parameters":{"times":{"value_from":"const","value":3}}},`+
				`{"action_type_id":"notify_owner","mode":"suggest"}],`+
				`"escalation":{"after_hours":4,"severity":"critical","action":{"action_type_id":"page_owner"}}}`), &listed)
			if err != nil {
				t.Fatal(err)
			}
			want := ObjectTypeEvent{Source: "rule", Subject: "pod",
				Handlings: []ObjectTypeEventHandling{
					{ActionTypeID: "restart_pod", Mode: "auto", Parameters: map[string]ObjectTypeEventHandlingParameter{
						"times": {ValueFrom: "const", Value: numbers[name]}}},
					{ActionTypeID: "notify_owner", Mode: "suggest"},
				},
				Escalation: &ObjectTypeEventEscalation{AfterHours: 4, Severity: "critical",
					Action: &ObjectTypeEventEscalationAction{ActionTypeID: "page_owner"}},
			}
			if !reflect.DeepEqual(listed, want) {
				t.Fatalf("read %+v, want %+v", listed, want)
			}

			var single ObjectTypeEvent
			if err := decode([]byte(`{"source":"rule","subject":"pod","handling_action":{"action_type_id":"restart_pod","mode":"auto"}}`), &single); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(single.Handlings, []ObjectTypeEventHandling{{ActionTypeID: "restart_pod", Mode: "auto"}}) {
				t.Fatalf("a single handling_action reads as handlings %+v", single.Handlings)
			}

			var both ObjectTypeEvent
			err = decode([]byte(`{"source":"rule","subject":"pod","handling_action":{"action_type_id":"a","mode":"auto"},`+
				`"handlings":[{"action_type_id":"b","mode":"auto"}]}`), &both)
			if !errors.Is(err, ErrEventHandlingWrittenTwice) {
				t.Fatalf("both ways written: %v", err)
			}
		})
	}
}

// The configuration is written with handlings only.
func TestObjectTypeEventWritesHandlingsOnly(t *testing.T) {
	var event ObjectTypeEvent
	if err := json.Unmarshal([]byte(`{"source":"rule","subject":"pod","handling_action":{"action_type_id":"restart_pod","mode":"auto"}}`), &event); err != nil {
		t.Fatal(err)
	}
	for name, encode := range map[string]func(any) ([]byte, error){
		"encoding/json": json.Marshal,
		"jsoncodec":     func(v any) ([]byte, error) { return jsoncodec.Marshal(v) },
	} {
		data, err := encode(event)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(data); got != `{"source":"rule","subject":"pod","handlings":[{"action_type_id":"restart_pod","mode":"auto"}]}` {
			t.Fatalf("%s writes %s", name, got)
		}
	}
}

func TestActionTypeReferences(t *testing.T) {
	event := &ObjectTypeEvent{
		Handlings:  []ObjectTypeEventHandling{{ActionTypeID: "a"}, {ActionTypeID: "b"}},
		Escalation: &ObjectTypeEventEscalation{AfterHours: 1, Action: &ObjectTypeEventEscalationAction{ActionTypeID: "c"}},
	}
	want := []EventActionReference{{"a", EventActionViaHandlings}, {"b", EventActionViaHandlings}, {"c", EventActionViaEscalation}}
	if got := event.ActionTypeReferences(); !reflect.DeepEqual(got, want) {
		t.Fatalf("references %+v", got)
	}
	if got := (&ObjectTypeEvent{Escalation: &ObjectTypeEventEscalation{AfterHours: 1, Severity: "critical"}}).ActionTypeReferences(); len(got) != 0 {
		t.Fatalf("an escalation without an action refers to %+v", got)
	}
	if (*ObjectTypeEvent)(nil).ActionTypeReferences() != nil {
		t.Fatal("no configuration refers to action types")
	}
}
