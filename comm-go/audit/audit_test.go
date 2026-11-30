// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package audit

import (
	"encoding/json"
	"errors"
	"testing"
	"uuid"

	"github.com/IBM/sarama"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
)

type recordingProducer struct {
	sarama.SyncProducer
	message *sarama.ProducerMessage
}

func (p *recordingProducer) SendMessage(msg *sarama.ProducerMessage) (int32, int64, error) {
	p.message = msg
	return 0, 0, nil
}

func TestTransformLogGeneratesUUIDV7(t *testing.T) {
	auditLog := &AuditLog{Detail: map[string]string{}}
	transformLog(auditLog)

	id, err := uuid.Parse(auditLog.ID)
	if err != nil {
		t.Fatalf("audit log ID is not a UUID: %v", err)
	}
	if id[6]>>4 != 7 || id.String() != auditLog.ID {
		t.Fatalf("audit log ID = %q, want a canonical UUID v7", auditLog.ID)
	}
}

func TestNewWarnLogWithErrorPreservesAuditDetails(t *testing.T) {
	const code = "Test.Dependency"
	for _, tc := range []struct {
		name    string
		details any
		want    string
	}{
		{"structured", map[string]any{"field": "title"}, `{"error_code":"Test.Dependency","description":"request failed","error_details":{"field":"title"}}`},
		{"internal error", errors.New("synthetic internal-only marker"), code},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &httperrors.BaseError{ErrorCode: code, Description: "request failed", ErrorDetails: tc.details}
			NewWarnLogWithError("operation", "review", AuditOperator{}, AuditObject{}, err)

			select {
			case event := <-auditLogChan:
				if got := event.Detail["detail"]; got != tc.want {
					t.Fatalf("audit detail = %q, want %q", got, tc.want)
				}
			default:
				t.Fatal("warning audit event was not queued")
			}
		})
	}
}

func TestSendLogJSON(t *testing.T) {
	producer := &recordingProducer{}
	previous := auditProducer
	auditProducer = producer
	t.Cleanup(func() { auditProducer = previous })
	sendLog(&AuditLog{Type: "operation", ID: "test-id", Status: "success", Detail: map[string]string{"detail": "<测试>&"}})
	if producer.message == nil || producer.message.Topic != AUDIT_TOPIC {
		t.Fatalf("unexpected message: %+v", producer.message)
	}
	encoded, err := producer.message.Value.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["type"] != "operation" || decoded["out_biz_id"] != "test-id" || decoded["detail"].(map[string]any)["detail"] != "<测试>&" {
		t.Fatalf("unexpected audit data: %s", encoded)
	}
	if _, ok := decoded["Status"]; ok {
		t.Fatalf("status should not be serialized: %s", encoded)
	}
}
