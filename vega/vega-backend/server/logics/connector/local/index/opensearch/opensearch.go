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
	"net/http"
	"strings"

	"github.com/opensearch-project/opensearch-go/v5"
	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
)

var (
	_ interfaces.IndexConnector            = (*OpenSearchConnector)(nil)
	_ interfaces.IndexReadSessionConnector = (*OpenSearchConnector)(nil)
)

type opensearchConfig struct {
	Host          string   `mapstructure:"host"`
	Port          int      `mapstructure:"port"`
	Username      string   `mapstructure:"username"`
	Password      string   `mapstructure:"password"`
	IndexPatterns []string `mapstructure:"index_patterns"`
}

// OpenSearchConnector implements IndexConnector for OpenSearch/ElasticSearch.
type OpenSearchConnector struct {
	enabled bool
	Config  *opensearchConfig
	client  *opensearchapi.Client

	bulkRequestMaxBytes int
}

// ValidateAnalyzer verifies that a configured analyzer is available in the connected OpenSearch cluster.
func (c *OpenSearchConnector) ValidateAnalyzer(ctx context.Context, analyzer string) (bool, error) {
	if err := c.Connect(ctx); err != nil {
		return false, err
	}
	analyzer = strings.TrimSpace(analyzer)
	if analyzer == "" {
		return true, nil
	}
	req := opensearchapi.IndicesAnalyzeReq{
		Body: &opensearchapi.IndicesAnalyzeBody{
			Analyzer: &analyzer,
			Text:     new(opensearchapi.NewIndicesAnalyzeTextToFromString("bkn")),
		},
	}
	apiResponse, err := c.client.Indices.Analyze(ctx, req)
	if err == nil {
		return true, nil
	}

	resp := apiResponse.Inspect().Response
	if resp != nil && resp.StatusCode == http.StatusBadRequest && isAnalyzerNotFound(err.Error()) {
		return false, nil
	}
	return false, fmt.Errorf("validate analyzer %q: %w", analyzer, err)
}

func isAnalyzerNotFound(detail string) bool {
	message := strings.ToLower(detail)
	return strings.Contains(message, "failed to find global analyzer") ||
		strings.Contains(message, "analyzer not found") ||
		strings.Contains(message, "unknown analyzer")
}

// NewOpenSearchConnector creates the OpenSearch connector builder
func NewOpenSearchConnector() interfaces.IndexConnector {
	return &OpenSearchConnector{}
}

// ValidateBuildSchema 当前无额外源类型限制，通用构建规则由调用方校验。
func (c *OpenSearchConnector) ValidateBuildSchema(_ *interfaces.Resource) error {
	return nil
}

// GetType returns the data source type.
func (c *OpenSearchConnector) GetType() string {
	return "opensearch"
}

// GetName returns the data source name.
func (c *OpenSearchConnector) GetName() string {
	return "opensearch"
}

// GetMode returns the connector mode.
func (c *OpenSearchConnector) GetMode() string {
	return interfaces.ConnectorModeLocal
}

// GetCategory returns the connector category.
func (c *OpenSearchConnector) GetCategory() string {
	return interfaces.ConnectorCategoryIndex
}

// SupportDiscover reports the connector's existing discovery capability.
func (c *OpenSearchConnector) SupportDiscover() bool {
	return true
}

// GetEnabled returns the enabled status.
func (c *OpenSearchConnector) GetEnabled() bool {
	return c.enabled
}

// SetEnabled sets the enabled status.
func (c *OpenSearchConnector) SetEnabled(enabled bool) {
	c.enabled = enabled
}

// GetSensitiveFields returns the sensitive fields for OpenSearch connector.
func (c *OpenSearchConnector) GetSensitiveFields(_ interfaces.ConnectorConfig) ([]string, error) {
	return []string{"password"}, nil
}

// GetFieldConfig returns the field configuration for OpenSearch connector.
func (c *OpenSearchConnector) GetFieldConfig() map[string]interfaces.ConnectorFieldConfig {
	return map[string]interfaces.ConnectorFieldConfig{
		"host":           {Name: "Host", Type: "string", Description: "OpenSearch server host", Required: true, Encrypted: false},
		"port":           {Name: "Port", Type: "integer", Description: "OpenSearch server port", Required: true, Encrypted: false},
		"username":       {Name: "Username", Type: "string", Description: "Authentication username", Required: false, Encrypted: false},
		"password":       {Name: "Password", Type: "string", Description: "Authentication password", Required: false, Encrypted: true},
		"index_patterns": {Name: "Index patterns", Type: "array", Description: "Optional index matching patterns, such as log-*", Required: false, Encrypted: false},
	}
}

// New creates a new OpenSearch connector.
func (c *OpenSearchConnector) New(cfg interfaces.ConnectorConfig) (interfaces.Connector, error) {
	var osCfg opensearchConfig
	if err := common.DecodeMapToStruct(cfg, &osCfg); err != nil {
		return nil, errors.New("failed to decode opensearch config")
	}

	return &OpenSearchConnector{
		Config: &osCfg,
	}, nil
}

// Connect establishes connection to OpenSearch.
func (c *OpenSearchConnector) Connect(ctx context.Context) error {
	if c.client != nil {
		return nil
	}

	cfg := opensearchapi.Config{
		Client: opensearch.Config{
			Addresses:             []string{fmt.Sprintf("http://%s:%d", c.Config.Host, c.Config.Port)},
			Username:              c.Config.Username,
			Password:              c.Config.Password,
			DiscoverNodesOnStart:  new(false),
			DiscoverNodesInterval: -1,
			NodeStatsInterval:     -1,
			MaxRetries:            3,
		},
	}
	client, err := opensearchapi.NewClient(cfg)
	if err != nil {
		return errors.New("failed to create opensearch client")
	}

	c.client = client
	return nil
}

// Close closes the connection.
func (c *OpenSearchConnector) Close(ctx context.Context) error {
	if c.client == nil {
		return nil
	}
	err := c.client.Close()
	c.client = nil
	return err
}

// Ping checks the connection.
func (c *OpenSearchConnector) Ping(ctx context.Context) error {
	if err := c.Connect(ctx); err != nil {
		return err
	}

	requestCtx, cancel := context.WithTimeout(ctx, common.CatalogHealthCheckTimeout())
	defer cancel()

	apiResponse, err := c.client.Info(requestCtx, nil)
	if err == nil {
		return nil
	}
	if resp := apiResponse.Inspect().Response; resp != nil {
		return fmt.Errorf("opensearch ping failed: HTTP %d", resp.StatusCode)
	}
	if requestCtx.Err() != nil {
		return requestCtx.Err()
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return errors.New("opensearch ping request failed")
}

// TestConnection tests the connection to OpenSearch.
func (c *OpenSearchConnector) TestConnection(ctx context.Context) error {
	if err := c.Connect(ctx); err != nil {
		return err
	}

	return c.Ping(ctx)
}

// ValidateFilterability 依据持久化索引映射校验显式开启，不读取无关 Table 列元数据或访问源端。
func (c *OpenSearchConnector) ValidateFilterability(resource *interfaces.Resource) error {
	enabled := false
	for _, property := range resource.SchemaDefinition {
		if property.Filterable != nil && *property.Filterable {
			enabled = true
			break
		}
	}
	if !enabled {
		return nil
	}
	fields, err := index.FieldMetadata(resource)
	if err != nil {
		return err
	}
	addIndexSubFields(fields)
	for _, property := range resource.SchemaDefinition {
		if property.Filterable == nil || !*property.Filterable {
			continue
		}
		name := property.OriginalName
		if name == "" {
			name = property.Name
		}
		field, exists := fields[name]
		if !exists || field.Type == "" {
			return interfaces.NewConditionBuildError("cannot confirm filterability for field %q without source mapping metadata", property.Name)
		}
		if field.Type == "alias" {
			target, _ := field.Attributes["path"].(string)
			resolved, exists := fields[target]
			if target == "" || !exists || resolved.Type == "" {
				return interfaces.NewConditionBuildError("cannot confirm filterability for field %q without source mapping metadata", property.Name)
			}
			field = resolved
		}
		if !c.IsFilterable(&field) {
			return interfaces.NewConditionBuildError("field %q does not support filterable=true", property.Name)
		}
	}
	return nil
}

// addIndexSubFields 展开已加载 mapping 中的子字段，供别名等路径直接查找。
func addIndexSubFields(fields map[string]interfaces.IndexFieldMeta) {
	for name, field := range fields {
		for _, sub := range field.SubFields {
			path := name + "." + sub.Name
			fields[path] = interfaces.IndexFieldMeta{
				Name:       path,
				Type:       sub.Type,
				Attributes: sub.Attributes,
			}
		}
	}
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
