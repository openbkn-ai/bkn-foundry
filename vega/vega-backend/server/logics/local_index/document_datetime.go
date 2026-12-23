// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package local_index

import (
	"maps"
	"slices"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
)

// NormalizeDocumentDatetimeField 格式化文档中指定的日期字段，并复制嵌套路径上的容器。
func NormalizeDocumentDatetimeField(document map[string]any, path, format string) {
	normalizeDocumentDatetimeObject(document, path, format, false)
}

func normalizeDocumentDatetimeObject(object map[string]any, path, format string, copyObject bool) map[string]any {
	var result map[string]any
	for split := len(path); split > 0; split = strings.LastIndexByte(path[:split], '.') {
		key := path[:split]
		child, exists := object[key]
		if !exists {
			continue
		}
		var normalized any
		if split == len(path) {
			normalized = index.FormatManagedDatetimeMillis(child, format)
		} else {
			var found bool
			normalized, found = normalizeNestedDocumentDatetime(child, path[split+1:], format)
			if !found {
				continue
			}
		}
		if result == nil {
			result = object
			if copyObject {
				result = maps.Clone(object)
			}
		}
		result[key] = normalized
	}
	return result
}

func normalizeNestedDocumentDatetime(value any, path, format string) (any, bool) {
	switch node := value.(type) {
	case map[string]any:
		result := normalizeDocumentDatetimeObject(node, path, format, true)
		return result, result != nil
	case []any:
		var result []any
		for i, item := range node {
			normalized, found := normalizeNestedDocumentDatetime(item, path, format)
			if found {
				if result == nil {
					result = slices.Clone(node)
				}
				result[i] = normalized
			}
		}
		return result, result != nil
	default:
		return value, false
	}
}
