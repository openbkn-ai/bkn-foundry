// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package opensearch provides OpenSearch/ElasticSearch connector implementation.
package opensearch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

// GetMetadata returns the cluster information recorded for the catalog.
func (c *OpenSearchConnector) GetMetadata(ctx context.Context) (map[string]any, error) {
	if c.client == nil {
		return nil, fmt.Errorf("connector not connected")
	}

	info, err := c.client.Info(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("get metadata failed: %w", err)
	}

	metadata := map[string]any{
		"name":                                info.Name,
		"cluster_name":                        info.ClusterName,
		"cluster_uuid":                        info.ClusterUUID,
		"tagline":                             info.Tagline,
		"version_number":                      info.Version.Number,
		"version_distribution":                info.Version.Distribution,
		"build_type":                          info.Version.BuildType,
		"build_hash":                          info.Version.BuildHash,
		"build_date":                          info.Version.BuildDate,
		"build_snapshot":                      info.Version.BuildSnapshot,
		"lucene_version":                      info.Version.LuceneVersion,
		"minimum_wire_compatibility_version":  info.Version.MinimumWireCompatibilityVersion,
		"minimum_index_compatibility_version": info.Version.MinimumIndexCompatibilityVersion,
	}
	if info.Version.BuildFlavor != nil {
		metadata["build_flavor"] = *info.Version.BuildFlavor
	}
	return metadata, nil
}

// ListIndexes lists all indices.
func (c *OpenSearchConnector) ListIndexes(ctx context.Context) ([]*interfaces.IndexMeta, error) {
	return c.listIndexes(ctx, c.Config.IndexPatterns)
}

func (c *OpenSearchConnector) listIndexes(ctx context.Context, indexNames []string) ([]*interfaces.IndexMeta, error) {
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}

	req := opensearchapi.CatIndicesReq{
		Indices: indexNames,
		Params: &opensearchapi.CatIndicesParams{
			DebugParams: opensearchapi.DebugParams{
				Format: "json",
				H: []string{
					"index",
					"docs.count",
					"store.size",
					"creation.date",
				},
			},
		},
	}

	response, err := c.client.Cat.Indices(ctx, &req)
	if err != nil {
		return nil, fmt.Errorf("failed to list indices: %w", err)
	}

	var indices []*interfaces.IndexMeta
	for _, idx := range response.Records {
		name := stringValue(idx.Index)
		if strings.HasPrefix(name, ".") {
			continue // Skip system indices
		}

		creationTime, err := strconv.ParseInt(stringValue(idx.CreationDate), 10, 64)
		if err != nil {
			creationTime = 0
		}
		indices = append(indices, &interfaces.IndexMeta{
			Name:         name,
			CreationTime: creationTime,
			Description:  "",
			MappingMeta:  map[string]any{},
			Properties: map[string]any{
				"docs.count": stringValue(idx.DocsCount),
				"store.size": stringValue(idx.StoreSize),
			},
		})
	}
	return indices, nil
}

// GetIndexMeta retrieves an index's mappings and settings.
func (c *OpenSearchConnector) GetIndexMeta(ctx context.Context, index *interfaces.IndexMeta) error {
	if index == nil || index.Name == "" {
		return fmt.Errorf("invalid index metadata")
	}
	if err := c.Connect(ctx); err != nil {
		return err
	}
	if index.Properties == nil {
		index.Properties = make(map[string]any)
	}

	index.Description = ""
	index.MappingMeta = make(map[string]any)

	if err := c.fetchMappings(ctx, index); err != nil {
		return fmt.Errorf("failed to fetch mappings: %w", err)
	}

	if err := c.fetchSettings(ctx, index); err != nil {
		return fmt.Errorf("failed to fetch settings: %w", err)
	}

	return nil
}

func (c *OpenSearchConnector) validateIndexScope(sourceIdentifier string) error {
	for _, pattern := range c.Config.IndexPatterns {
		matched, err := path.Match(pattern, sourceIdentifier)
		if err != nil {
			return fmt.Errorf("match index pattern %q: %w", pattern, err)
		}
		if matched {
			return nil
		}
	}
	if len(c.Config.IndexPatterns) > 0 {
		return fmt.Errorf("index %q is outside the connector scope", sourceIdentifier)
	}
	return nil
}

// fetchMappings retrieves and parses index mappings.
func (c *OpenSearchConnector) fetchMappings(ctx context.Context, index *interfaces.IndexMeta) error {
	req := opensearchapi.IndicesGetMappingReq{
		Indices: []string{index.Name},
	}
	resp, err := c.client.Index.GetMapping(ctx, &req)
	if err != nil {
		return fmt.Errorf("get mappings for index %q: %w", index.Name, err)
	}

	mapping := resp.Entries[index.Name].Mappings
	meta := make(map[string]any, len(mapping.Meta))
	for key, raw := range mapping.Meta {
		var value any
		if err := jsoncodec.Unmarshal(raw, &value); err != nil {
			return fmt.Errorf("decode mapping metadata %q: %w", key, err)
		}
		meta[key] = value
	}

	properties := make(map[string]Property, len(mapping.Properties))
	var objectFields []string
	for name, field := range mapping.Properties {
		// Vega retains dynamic mapping attributes alongside the field type.
		var prop Property
		if err := prop.UnmarshalJSON(field.RawJSON()); err != nil {
			return fmt.Errorf("decode mapping property %q: %w", name, err)
		}
		properties[name] = prop
		if prop.Type == "object" || (prop.Type == "" && prop.Properties != nil) {
			objectFields = append(objectFields, name)
		}
	}
	sort.Strings(objectFields)
	fieldMap := make(map[string]interfaces.IndexFieldMeta)
	parseProperties("", properties, fieldMap)
	resolveIndexAliasTypes(fieldMap)
	index.MappingMeta = meta
	index.Mapping = fieldMap
	index.ObjectFields = objectFields
	return nil
}

// resolveIndexAliasTypes 解析别名的有效类型，保留原生 alias 类型和 path 元数据。
// 无效目标和别名链不作猜测，由 MapType 将未解析的 alias 归为 other。
func resolveIndexAliasTypes(fields map[string]interfaces.IndexFieldMeta) {
	targets := make(map[string]interfaces.IndexFieldMeta, len(fields))
	for name, field := range fields {
		if field.Type == "alias" || field.Type == "object" || field.Type == "nested" {
			continue
		}
		targets[name] = field
		for _, sub := range field.SubFields {
			targets[name+"."+sub.Name] = interfaces.IndexFieldMeta{
				Name:       name + "." + sub.Name,
				Type:       sub.Type,
				Attributes: sub.Attributes,
			}
		}
	}
	for name, field := range fields {
		if field.Type != "alias" {
			continue
		}
		path, _ := field.Attributes["path"].(string)
		target := targets[path]
		field.ResolvedType = target.Type
		filterable := isFilterable(&target)
		field.Filterable = &filterable
		fields[name] = field
	}
}

// Property defines the complete set of field properties.
type Property struct {
	Type       string              `json:"type"`
	Properties map[string]Property `json:"properties"` // Nested object properties.
	Fields     map[string]Property `json:"fields"`     // multi-fields subfields
	// Use map[string]any to store all other dynamic attributes
	Attributes map[string]any `json:"-"`
}

// UnmarshalJSON custom deserialization method
func (p *Property) UnmarshalJSON(data []byte) error {
	var raw map[string]any
	if err := jsoncodec.Unmarshal(data, &raw); err != nil {
		return err
	}

	if p.Attributes == nil {
		p.Attributes = make(map[string]any)
	}

	if typeVal, ok := raw["type"]; ok {
		p.Type = fmt.Sprintf("%v", typeVal)
	}

	// Preserve mapping parameters other than nested and multi-field definitions.
	for key, value := range raw {
		switch key {
		case "properties", "fields":
			continue
		default:
			p.Attributes[key] = value
		}
	}
	if propsVal, ok := raw["properties"].(map[string]any); ok {
		p.Properties = make(map[string]Property)
		for propName, propValue := range propsVal {
			propJSON, _ := jsoncodec.Marshal(propValue)
			var prop Property
			if err := jsoncodec.Unmarshal(propJSON, &prop); err == nil {
				p.Properties[propName] = prop
			}
		}
	}
	if fieldsVal, ok := raw["fields"].(map[string]any); ok {
		p.Fields = make(map[string]Property)
		for fieldName, fieldValue := range fieldsVal {
			fieldJSON, _ := jsoncodec.Marshal(fieldValue)
			var field Property
			if err := jsoncodec.Unmarshal(fieldJSON, &field); err == nil {
				p.Fields[fieldName] = field
			}
		}
	}

	return nil
}

// parseProperties flattens nested objects and retains multi-fields on their parent fields.
func parseProperties(parentPath string, props map[string]Property, out map[string]interfaces.IndexFieldMeta) {
	for name, prop := range props {
		currentPath := name
		if parentPath != "" {
			currentPath = parentPath + "." + name
		}
		if prop.Type != "object" && prop.Type != "" {
			field := interfaces.IndexFieldMeta{
				Name:        currentPath,
				Description: descriptionFromFieldMeta(prop.Attributes),
				Type:        prop.Type,
				Attributes:  prop.Attributes,
				SubFields:   collectSubFields(prop),
			}
			filterable := isFilterable(&field)
			field.Filterable = &filterable
			out[currentPath] = field
		}
		if len(prop.Properties) > 0 {
			parseProperties(currentPath, prop.Properties, out)
		}
	}
}

func descriptionFromFieldMeta(attributes map[string]any) string {
	meta, ok := attributes["meta"].(map[string]any)
	if !ok {
		return ""
	}
	description, _ := meta["description"].(string)
	return description
}

// collectSubFields returns multi-fields in name order for stable serialization.
func collectSubFields(p Property) []interfaces.IndexSubFieldMeta {
	if len(p.Fields) == 0 {
		return nil
	}
	subNames := make([]string, 0, len(p.Fields))
	for fieldName := range p.Fields {
		subNames = append(subNames, fieldName)
	}
	sort.Strings(subNames)
	children := make([]interfaces.IndexSubFieldMeta, 0, len(subNames))
	for _, fieldName := range subNames {
		fieldProp := p.Fields[fieldName]
		attrs := make(map[string]any, len(fieldProp.Attributes))
		for k, v := range fieldProp.Attributes {
			if k == "type" {
				continue
			}
			attrs[k] = v
		}
		children = append(children, interfaces.IndexSubFieldMeta{
			Name:       fieldName,
			Type:       fieldProp.Type,
			Attributes: attrs,
		})
	}
	if len(children) == 0 {
		return nil
	}
	return children
}

// fetchSettings retrieves index settings.
func (c *OpenSearchConnector) fetchSettings(ctx context.Context, index *interfaces.IndexMeta) error {
	req := opensearchapi.IndicesGetSettingsReq{
		Indices: []string{index.Name},
		Params: &opensearchapi.IndicesGetSettingsParams{
			FlatSettings: new(true),
		},
	}
	response, err := c.client.Indices.GetSettings(ctx, &req)
	if err != nil {
		return fmt.Errorf("opensearch API error: %w", err)
	}

	// SDK 的 Settings.Index 只识别嵌套响应，从原始响应读取平铺键和插件设置。
	var entries map[string]struct {
		Settings map[string]any `json:"settings"`
	}
	if err := jsoncodec.Unmarshal(response.Inspect().Response.RawBody(), &entries); err != nil {
		return fmt.Errorf("decode index settings: %w", err)
	}
	maps.Copy(index.Properties, entries[index.Name].Settings)
	return nil
}

// CountRows 获取索引当前可检索文档的精确数量。
func (c *OpenSearchConnector) CountRows(ctx context.Context, index *interfaces.IndexMeta) (int64, error) {
	if index == nil || index.Name == "" {
		return 0, fmt.Errorf("invalid index metadata")
	}
	if c.Config != nil {
		if err := c.validateIndexScope(index.Name); err != nil {
			return 0, err
		}
	}
	if err := c.Connect(ctx); err != nil {
		return 0, err
	}
	request := opensearchapi.CountReq{
		Indices:    []string{index.Name},
		BodyReader: http.NoBody,
	}
	result, err := c.client.Count(ctx, &request)
	if _, partial := errors.AsType[*opensearchapi.PartialSearchError](err); err != nil && !partial {
		if response := result.Inspect().Response; response != nil {
			return 0, fmt.Errorf("count index failed: status %d", response.StatusCode)
		}
		return 0, fmt.Errorf("count index: %w", err)
	}
	if result.Count < 0 {
		return 0, fmt.Errorf("invalid index count")
	}
	if !searchShardsComplete(result.Shards) {
		return 0, fmt.Errorf("index count incomplete: missing or unsuccessful shards")
	}
	return result.Count, nil
}
