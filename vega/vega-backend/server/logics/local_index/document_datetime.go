// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package local_index

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
)

// NormalizeDocumentDatetimeField 格式化文档中指定的日期字段，并复制嵌套路径上的容器。
func NormalizeDocumentDatetimeField(document map[string]any, path, format string) {
	_, _ = rewriteDocumentTemporalObject(document, path, false, func(value any) (any, error) {
		return index.FormatManagedDatetimeMillis(value, format), nil
	})
}

// EncodeDocumentTemporalField 将构建文档中已解码的时间字段转换为索引用的整数毫秒。
func EncodeDocumentTemporalField(document map[string]any, path, fieldType string) error {
	_, err := rewriteDocumentTemporalObject(document, path, false, func(value any) (any, error) {
		return encodeDocumentTemporalValue(value, fieldType)
	})
	return err
}

func encodeDocumentTemporalValue(value any, fieldType string) (any, error) {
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
			encoded[i], err = encodeDocumentTemporalValue(item, fieldType)
			if err != nil {
				return nil, err
			}
		}
		return encoded, nil
	case common.MillisTime:
		return index.ManagedTemporalDocumentValue(fieldType, typed.Time)
	case time.Time:
		return index.ManagedTemporalDocumentValue(fieldType, typed)
	case string:
		if fieldType == interfaces.DataType_Date {
			if day, err := time.Parse(time.DateOnly, typed); err == nil {
				return index.ManagedTemporalDocumentValue(fieldType, day)
			}
		}
	}
	return nil, fmt.Errorf("invalid decoded %s value", fieldType)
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
