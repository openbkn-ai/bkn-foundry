// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package sync_checkpoint owns the batch checkpoint wire format.
package sync_checkpoint

import (
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/local_index"
)

const ModeBatch = "batch"

// EffectiveCursorFields appends primary key fields absent from the configured
// incremental cursor. A declared primary key is trusted to make the cursor unique.
func EffectiveCursorFields(incrementalFields, primaryKeyFields []string) []string {
	fields := append([]string(nil), incrementalFields...)
	seen := make(map[string]struct{}, len(incrementalFields)+len(primaryKeyFields))
	for _, field := range incrementalFields {
		seen[field] = struct{}{}
	}
	for _, field := range primaryKeyFields {
		if _, exists := seen[field]; !exists {
			fields = append(fields, field)
			seen[field] = struct{}{}
		}
	}
	return fields
}

// SyncCheckpoint is shared by Task execution progress and the Resource's
// committed incremental baseline.
type SyncCheckpoint struct {
	Mode   string                `json:"mode"`
	Cursor []interfaces.KeyValue `json:"cursor"`
}

// EncodeBatch serializes a batch cursor as a checkpoint. A nil cursor is
// normalized to an empty array so an established empty baseline is never
// confused with the empty string used for no checkpoint.
func EncodeBatch(cursor []interfaces.KeyValue) (string, error) {
	if cursor == nil {
		cursor = make([]interfaces.KeyValue, 0)
	}
	data, err := json.Marshal(SyncCheckpoint{
		Mode:   ModeBatch,
		Cursor: cursor,
	})
	if err != nil {
		return "", fmt.Errorf("encode batch checkpoint: %w", err)
	}
	return string(data), nil
}

// DecodeBatch parses a batch checkpoint. The exact empty string represents
// an absent checkpoint and returns nil; whitespace and legacy cursor arrays are
// invalid rather than being guessed or silently upgraded.
func DecodeBatch(mark string) (*SyncCheckpoint, error) {
	if mark == "" {
		return nil, nil //nolint:nilnil // Nil result represents an expected absence condition.
	}

	var checkpoint SyncCheckpoint
	if err := decodeStrictJSON(strings.NewReader(mark), &checkpoint); err != nil {
		return nil, fmt.Errorf("decode batch checkpoint: %w", err)
	}
	if checkpoint.Mode != ModeBatch {
		return nil, fmt.Errorf("decode batch checkpoint: unsupported mode %q", checkpoint.Mode)
	}
	if checkpoint.Cursor == nil {
		return nil, fmt.Errorf("decode batch checkpoint: cursor must be an array")
	}
	return &checkpoint, nil
}

// ValidateCursor checks a non-empty cursor against the ordered Resource build keys
// and restores the Go types used by source reads. An empty cursor is a valid
// established baseline and starts from the first source row without a cursor filter.
func ValidateCursor(checkpoint *SyncCheckpoint, incrementalFields []string, schema []*interfaces.Property) error {
	if checkpoint == nil {
		return fmt.Errorf("validate batch checkpoint: checkpoint is required")
	}
	if len(checkpoint.Cursor) == 0 {
		return nil
	}
	if len(checkpoint.Cursor) != len(incrementalFields) {
		return fmt.Errorf("validate batch checkpoint: expected %d cursor values, got %d", len(incrementalFields), len(checkpoint.Cursor))
	}

	schemaTypes := make(map[string]string, len(schema))
	for _, property := range schema {
		if property == nil || property.Name == "" {
			return fmt.Errorf("validate batch checkpoint: resource schema contains an invalid property")
		}
		if _, exists := schemaTypes[property.Name]; exists {
			return fmt.Errorf("validate batch checkpoint: resource schema contains duplicate property %q", property.Name)
		}
		schemaTypes[property.Name] = property.Type
	}

	for i, field := range incrementalFields {
		cursorValue := &checkpoint.Cursor[i]
		if cursorValue.Key != field {
			return fmt.Errorf("validate batch checkpoint: expected key %q at position %d, got %q", field, i, cursorValue.Key)
		}
		dataType, exists := schemaTypes[field]
		if !exists {
			return fmt.Errorf("validate batch checkpoint: build key %q is absent from the resource schema", field)
		}
		value, err := restoreCursorValue(field, dataType, cursorValue.Value)
		if err != nil {
			return fmt.Errorf("validate batch checkpoint key %q: %w", field, err)
		}
		cursorValue.Value = value
	}
	return nil
}

func restoreCursorValue(field, dataType string, value any) (any, error) {
	value, err := local_index.NormalizeKeyValue(field, dataType, value)
	if err != nil || !interfaces.DataType_IsDate(dataType) {
		return value, err
	}
	text := value.(string)
	if instant, parseErr := time.Parse(time.RFC3339Nano, text); parseErr == nil {
		switch dataType {
		case interfaces.DataType_Date:
			return instant.Format(time.DateOnly), nil
		case interfaces.DataType_Time:
			return instant, nil
		default:
			// 扫描已按部署时区解释源值。checkpoint 只需恢复原时刻和时间精度。
			return common.TimeInServerLocation(instant)
		}
	}
	return text, nil
}

func decodeStrictJSON(reader io.Reader, target any) error {
	decoder := jsontext.NewDecoder(reader)
	if err := jsoncodec.UnmarshalDecode(decoder, target); err != nil {
		return err
	}
	var extra any
	if err := jsoncodec.UnmarshalDecode(decoder, &extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("multiple JSON values are not allowed")
		}
		return err
	}
	return nil
}
