// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package local_index

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
)

// ErrDateNanosRange identifies a permanent write failure outside the OpenSearch date_nanos range.
var ErrDateNanosRange = errors.New("timestamp is outside the OpenSearch date_nanos range")

// NormalizeDocumentDatetimeField 格式化文档中指定的日期字段，并复制嵌套路径上的容器。
func NormalizeDocumentDatetimeField(document map[string]any, path, format string) {
	_, _ = rewriteDocumentTemporalObject(document, path, false, func(value any) (any, error) {
		return index.FormatDatetimeMillis(value, format), nil
	})
}

// EncodeDocumentTemporalField uses the same string encoding for new and existing indexes.
func EncodeDocumentTemporalField(document map[string]any, field *interfaces.Property) error {
	_, err := rewriteDocumentTemporalObject(document, field.Name, false, func(value any) (any, error) {
		return encodeDocumentTemporalValue(value, field)
	})
	return err
}

func encodeDocumentTemporalValue(value any, field *interfaces.Property) (any, error) {
	switch typed := value.(type) {
	case nil:
		return nil, nil //nolint:nilnil // null 是合法的索引字段值。
	case []any:
		if typed == nil {
			return typed, nil
		}
		encoded := make([]any, len(typed))
		for i, item := range typed {
			var err error
			encoded[i], err = encodeDocumentTemporalValue(item, field)
			if err != nil {
				return nil, err
			}
		}
		return encoded, nil
	case common.MillisTime:
		return index.FormatTemporalDocumentValue(field.Type, typed.Time)
	case time.Time:
		return index.FormatTemporalDocumentValue(field.Type, typed)
	case string:
		if field.Type == interfaces.DataType_Date {
			if day, err := time.Parse(time.DateOnly, typed); err == nil {
				return index.FormatTemporalDocumentValue(field.Type, day)
			}
		}
	}
	return nil, fmt.Errorf("invalid decoded %s value", field.Type)
}

func rewriteDocumentTemporalObject(object map[string]any, path string, copyObject bool, rewrite func(any) (any, error)) (map[string]any, error) {
	var result map[string]any
	for split := len(path); split > 0; split = strings.LastIndexByte(path[:split], '.') {
		key := path[:split]
		child, exists := object[key]
		if !exists {
			continue
		}
		var (
			normalized any
			err        error
			found      = true
		)
		if split == len(path) {
			normalized, err = rewrite(child)
		} else {
			normalized, found, err = rewriteNestedDocumentTemporalValue(child, path[split+1:], rewrite)
		}
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if result == nil {
			result = object
			if copyObject {
				result = maps.Clone(object)
			}
		}
		result[key] = normalized
	}
	return result, nil
}

func rewriteNestedDocumentTemporalValue(value any, path string, rewrite func(any) (any, error)) (any, bool, error) {
	switch node := value.(type) {
	case map[string]any:
		result, err := rewriteDocumentTemporalObject(node, path, true, rewrite)
		return result, result != nil, err
	case []any:
		var result []any
		for i, item := range node {
			normalized, found, err := rewriteNestedDocumentTemporalValue(item, path, rewrite)
			if err != nil {
				return nil, false, err
			}
			if found {
				if result == nil {
					result = slices.Clone(node)
				}
				result[i] = normalized
			}
		}
		return result, result != nil, nil
	default:
		return value, false, nil
	}
}
