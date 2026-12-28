// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package local_index manages local index storage backed by OpenSearch.
package local_index

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	opensearchConnector "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index/opensearch"
)

var (
	managerOnce sync.Once
	managerInst interfaces.LocalIndexManager
)

const (
	capabilityProbeTimeout = 10 * time.Second
	capabilityErrorTTL     = 30 * time.Second
)

type localIndexManager struct {
	lic interfaces.IndexConnector // Local Index Connector

	capabilityMu           sync.RWMutex
	capabilities           interfaces.IndexCapabilities
	capabilitiesReady      bool
	capabilityErr          error
	capabilityErrorExpires time.Time
}

type localIndexReadSession struct {
	interfaces.QueryPageSession
	resource *interfaces.Resource
	params   *interfaces.ResourceDataQueryParams
}

func (s *localIndexReadSession) ReadPage(ctx context.Context, limit int) (*interfaces.QueryPage, error) {
	page, err := s.QueryPageSession.ReadPage(ctx, limit)
	if err != nil {
		return nil, err
	}
	result := &interfaces.ResourceDataQueryResult{Entries: page.Entries}
	if err := normalizeQueryJSONValues(s.resource, s.params, result); err != nil {
		return nil, err
	}
	page.Entries = result.Entries
	return page, nil
}

var analyzerCandidates = []string{"standard", "english", "ik_max_word", "hanlp_standard", "hanlp_index"}

// NewLocalIndexManager creates a LocalIndexManager.
func NewLocalIndexManager(appSetting *common.AppSetting) interfaces.LocalIndexManager {
	managerOnce.Do(func() {
		opensearchSetting, ok := appSetting.DepServices["opensearch"]
		if !ok {
			panic("opensearch service not found in depServices")
		}

		cfg := interfaces.ConnectorConfig{
			"host":           opensearchSetting["host"],
			"port":           opensearchSetting["port"],
			"username":       opensearchSetting["user"],
			"password":       opensearchSetting["password"],
			"index_patterns": opensearchSetting["index_patterns"],
		}

		connector, err := opensearchConnector.NewOpenSearchConnector().New(cfg)
		if err != nil {
			panic(fmt.Sprintf("failed to create OpenSearch connector: %v", err))
		}

		manager := &localIndexManager{
			lic: connector.(interfaces.IndexConnector),
		}

		probeCtx, cancel := context.WithTimeout(context.Background(), capabilityProbeTimeout)
		capabilities, probeErr := manager.probeIndexCapabilities(probeCtx)
		cancel()
		manager.capabilityMu.Lock()
		manager.storeIndexCapabilitiesLocked(capabilities, probeErr)
		manager.capabilityMu.Unlock()
		managerInst = manager
	})
	return managerInst
}

// ValidateFilterCondition 沿用本地索引的字段投影及连接器转换，不执行查询。
func (lim *localIndexManager) ValidateFilterCondition(condition interfaces.FilterCondition, properties []*interfaces.Property) error {
	if condition == nil {
		return nil
	}
	schema, err := lim.SchemaForQuery(properties)
	if err != nil {
		return err
	}
	_, err = lim.lic.ConvertFilterCondition(condition, schema, nil)
	return err
}

// ValidateFilterability 在模型请求前校验主字段，不依赖尚未解析的派生向量维度。
func (lim *localIndexManager) ValidateFilterability(schema []*interfaces.Property) error {
	for _, property := range schema {
		if property.Filterable == nil || !*property.Filterable {
			continue
		}
		main := *property
		if main.Type == interfaces.DataType_String || main.Type == interfaces.DataType_Text {
			main.Features = make([]interfaces.PropertyFeature, 0, len(property.Features))
			for _, feature := range property.Features {
				// 独立派生向量不改变主字段 mapping，完整保存流程仍负责其维度和命名冲突。
				if feature.FeatureType == interfaces.PropertyFeatureType_Vector && feature.RefProperty == "" {
					continue
				}
				main.Features = append(main.Features, feature)
			}
		}
		prepared, err := prepareIndexProperties([]*interfaces.Property{&main})
		var mapping map[string]any
		if err == nil {
			mapping, err = renderFieldMappings(prepared)
		}
		if err != nil {
			var decimal *interfaces.DecimalIndexError
			if errors.As(err, &decimal) {
				return err
			}
			return interfaces.NewConditionBuildError("cannot construct a filterable mapping for field %q", property.Name)
		}
		field, _ := mapping[property.Name].(map[string]any)
		if !lim.lic.IsFilterable(indexFieldMeta(property.Name, field)) {
			return interfaces.NewConditionBuildError("field %q does not support filterable=true", property.Name)
		}
	}
	return nil
}

func (lim *localIndexManager) ListIndexes(ctx context.Context) ([]*interfaces.IndexMeta, error) {
	return lim.lic.ListIndexes(ctx)
}

func (lim *localIndexManager) GetIndexMeta(ctx context.Context, index *interfaces.IndexMeta) error {
	return lim.lic.GetIndexMeta(ctx, index)
}

func (lim *localIndexManager) CreateIndex(ctx context.Context, indexName string, schema []*interfaces.Property, mappingMeta map[string]string, strictMapping bool) error {
	properties, err := renderNewIndexMappings(schema)
	if err != nil {
		return err
	}
	return lim.lic.CreateIndex(ctx, indexName, properties, mappingMeta, strictMapping)
}

func (lim *localIndexManager) UpdateIndex(ctx context.Context, indexName string, schema []*interfaces.Property) error {
	properties, err := renderNewIndexMappings(schema)
	if err != nil {
		return err
	}
	return lim.lic.UpdateIndex(ctx, indexName, properties)
}

func (lim *localIndexManager) DeleteIndex(ctx context.Context, indexName string) error {
	return lim.lic.DeleteIndex(ctx, indexName)
}

func (lim *localIndexManager) CheckIndexExist(ctx context.Context, indexName string) (bool, error) {
	return lim.lic.CheckIndexExist(ctx, indexName)
}

func (lim *localIndexManager) ValidateAnalyzer(ctx context.Context, analyzer string) (bool, error) {
	capabilities, err := lim.GetIndexCapabilities(ctx)
	if err != nil {
		return false, err
	}
	analyzer = strings.TrimSpace(analyzer)
	if analyzer == "" {
		return true, nil
	}
	available := map[string]struct{}{}
	for _, item := range capabilities.FulltextAnalyzers {
		available[item.ID] = struct{}{}
	}
	_, ok := available[analyzer]
	return ok, nil
}

func (lim *localIndexManager) GetIndexCapabilities(ctx context.Context) (*interfaces.IndexCapabilities, error) {
	lim.capabilityMu.RLock()
	if lim.capabilitiesReady {
		capabilities := cloneIndexCapabilities(lim.capabilities)
		lim.capabilityMu.RUnlock()
		return capabilities, nil
	}
	if lim.capabilityErr != nil && time.Now().Before(lim.capabilityErrorExpires) {
		err := lim.capabilityErr
		lim.capabilityMu.RUnlock()
		return nil, interfaces.NewIndexCapabilitiesUnavailableError(err)
	}
	lim.capabilityMu.RUnlock()

	lim.capabilityMu.Lock()
	defer lim.capabilityMu.Unlock()
	if lim.capabilitiesReady {
		return cloneIndexCapabilities(lim.capabilities), nil
	}
	if lim.capabilityErr != nil && time.Now().Before(lim.capabilityErrorExpires) {
		return nil, interfaces.NewIndexCapabilitiesUnavailableError(lim.capabilityErr)
	}

	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), capabilityProbeTimeout)
	capabilities, err := lim.probeIndexCapabilities(probeCtx)
	cancel()
	lim.storeIndexCapabilitiesLocked(capabilities, err)
	if err != nil {
		return nil, interfaces.NewIndexCapabilitiesUnavailableError(err)
	}
	return cloneIndexCapabilities(capabilities), nil
}

func (lim *localIndexManager) storeIndexCapabilitiesLocked(capabilities interfaces.IndexCapabilities, err error) {
	if err != nil {
		lim.capabilities = interfaces.IndexCapabilities{}
		lim.capabilitiesReady = false
		lim.capabilityErr = err
		lim.capabilityErrorExpires = time.Now().Add(capabilityErrorTTL)
		return
	}
	lim.capabilities = capabilities
	lim.capabilitiesReady = true
	lim.capabilityErr = nil
	lim.capabilityErrorExpires = time.Time{}
}

func (lim *localIndexManager) probeIndexCapabilities(ctx context.Context) (interfaces.IndexCapabilities, error) {
	capabilities := interfaces.IndexCapabilities{}
	for _, analyzer := range analyzerCandidates {
		available, err := lim.lic.ValidateAnalyzer(ctx, analyzer)
		if err != nil {
			return interfaces.IndexCapabilities{}, err
		}
		if available {
			capabilities.FulltextAnalyzers = append(capabilities.FulltextAnalyzers, interfaces.AnalyzerCapability{ID: analyzer})
		}
	}
	capabilities.CheckedAt = time.Now().UnixMilli()
	return capabilities, nil
}

func cloneIndexCapabilities(capabilities interfaces.IndexCapabilities) *interfaces.IndexCapabilities {
	result := capabilities
	result.FulltextAnalyzers = append([]interfaces.AnalyzerCapability(nil), capabilities.FulltextAnalyzers...)
	return &result
}

func (lim *localIndexManager) ListDocuments(ctx context.Context, indexName string, res *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	queryResource, request, err := lim.prepareIndexQuery(res, params)
	if err != nil {
		return nil, err
	}
	if err := validateQueryFields(queryResource.SchemaDefinition, params); err != nil {
		return nil, err
	}
	decimalConfig, err := decimalAggregateConfig(queryResource.SchemaDefinition, params)
	if err != nil {
		return nil, err
	}
	if decimalConfig.Precision > 0 && (len(params.GroupBy) > 0 || params.Having != nil && params.Having.Field != "count(*)") {
		for _, property := range queryResource.SchemaDefinition {
			if property.Name != params.Aggregation.Property {
				continue
			}
			// 分组和 HAVING 使用聚合结果的小数位数，整数 Decimal 的结果 scale 为零。
			if scale, _ := common.NumberAsInt64(property.Attributes["scale"]); scale < 0 {
				property.Attributes = maps.Clone(property.Attributes)
				property.Attributes["scale"] = decimalConfig.Scale
			}
			break
		}
	}
	result, err := lim.lic.ExecuteQuery(ctx, indexName, queryResource, request)
	if err != nil {
		return nil, err
	}
	if err := normalizeQueryJSONValues(res, params, result); err != nil {
		return nil, err
	}
	if err := normalizeDecimalAggregate(decimalConfig, params, result); err != nil {
		return nil, err
	}
	return result, nil
}

func (lim *localIndexManager) OpenDocumentRead(ctx context.Context, indexName string, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, keepAlive time.Duration) (interfaces.QueryPageSession, error) {
	request := params
	if resource != nil && params != nil &&
		(resource.Category == interfaces.ResourceCategoryAPI || resource.Category == interfaces.ResourceCategoryLogicalView) &&
		!cursorSortIncludesDocumentID(resource, params.Sort) {
		copy := *params
		copy.Sort = slices.Clone(params.Sort)
		for _, field := range CursorPrimaryKeyFields(resource) {
			if !slices.ContainsFunc(params.Sort, func(sort *interfaces.SortField) bool { return sort.Field == field }) {
				copy.Sort = append(copy.Sort, &interfaces.SortField{Field: field, Direction: interfaces.ASC_DIRECTION})
			}
		}
		request = &copy
	}
	queryResource, request, err := lim.prepareIndexQuery(resource, request)
	if err != nil {
		return nil, err
	}
	if err := validateQueryFields(queryResource.SchemaDefinition, params); err != nil {
		return nil, err
	}
	reader, ok := lim.lic.(interfaces.IndexReadSessionConnector)
	if !ok {
		return nil, fmt.Errorf("local index connector does not support snapshot pagination")
	}
	session, err := reader.OpenIndexRead(ctx, indexName, queryResource, request, keepAlive)
	if err != nil {
		return nil, err
	}
	return &localIndexReadSession{
		QueryPageSession: session,
		resource:         resource,
		params:           params,
	}, nil
}

func (lim *localIndexManager) GetDocument(ctx context.Context, indexName string, docID string) (map[string]any, error) {
	return lim.lic.GetDocument(ctx, indexName, docID)
}

func (lim *localIndexManager) GetDocuments(ctx context.Context, indexName string, docIDs []string) ([]map[string]any, error) {
	return lim.lic.GetDocuments(ctx, indexName, docIDs)
}

func (lim *localIndexManager) CreateDocuments(ctx context.Context, indexName string, documents []map[string]any) ([]string, error) {
	return lim.lic.CreateDocuments(ctx, indexName, documents)
}

func (lim *localIndexManager) UpsertDocuments(ctx context.Context, indexName string, updateRequests []map[string]any) ([]string, error) {
	return lim.lic.UpsertDocuments(ctx, indexName, updateRequests)
}

func (lim *localIndexManager) DeleteDocument(ctx context.Context, indexName string, docID string) error {
	return lim.lic.DeleteDocument(ctx, indexName, docID)
}

func (lim *localIndexManager) DeleteDocuments(ctx context.Context, indexName string, docIDs []string) error {
	return lim.lic.DeleteDocuments(ctx, indexName, docIDs)
}

func (lim *localIndexManager) DeleteDocumentsByQuery(ctx context.Context, indexName string,
	res *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (*interfaces.DeleteByQueryResult, error) {
	queryResource, err := lim.resourceForQuery(res)
	if err != nil {
		return nil, err
	}
	return lim.lic.DeleteDocumentsByQuery(ctx, indexName, params, queryResource.SchemaDefinition)
}

func (lim *localIndexManager) IndexDocuments(ctx context.Context, indexName string,
	documents []interfaces.DocumentWrite) ([]interfaces.DocumentWriteResult, error) {
	return lim.lic.IndexDocuments(ctx, indexName, documents)
}

// SchemaForQuery projects a non-Index resource schema for queries on its managed local index.
// Native Index resources already carry their physical schema and do not need this conversion.
// JSON is stored only in _source; binary and other are unavailable for index queries.
// Managed documents and mappings are keyed by Property.Name; OriginalName only
// belongs to source connectors and must not leak into local-index DSL.
func (lim *localIndexManager) SchemaForQuery(schema []*interfaces.Property) ([]*interfaces.Property, error) {
	prepared, err := prepareIndexProperties(schema)
	if err != nil {
		return nil, err
	}
	return lim.schemaForQuery(prepared)
}

func (lim *localIndexManager) schemaForQuery(schema []*interfaces.Property) ([]*interfaces.Property, error) {
	mappings, err := queryFieldMappings(schema)
	if err != nil {
		return nil, err
	}
	result := make([]*interfaces.Property, 0, len(schema))
	seen := make(map[string]bool, len(schema))
	for _, property := range schema {
		if !isQueryableFieldType(property.Type) {
			continue
		}
		cloned := *property
		// 查询副本统一使用 LIM 映射的过滤能力，不继承源端开关。
		mapping, _ := mappings[property.Name].(map[string]any)
		field := indexFieldMeta(property.Name, mapping)
		if field.Type == "keyword" {
			// 精确匹配校验使用主字段实际生效的 ignore_above。
			limit, hasLimit := field.Attributes["ignore_above"]
			if _, hasSourceLimit := cloned.Attributes["ignore_above"]; hasLimit || hasSourceLimit {
				cloned.Attributes = make(map[string]any, len(property.Attributes)+1)
				maps.Copy(cloned.Attributes, property.Attributes)
				delete(cloned.Attributes, "ignore_above")
				if hasLimit {
					cloned.Attributes["ignore_above"] = limit
				}
			}
		}
		filterable := lim.lic.IsFilterable(field)
		cloned.Filterable = &filterable
		result = append(result, &cloned)
		seen[cloned.Name] = true
	}
	for _, property := range schema {
		if !isQueryableFieldType(property.Type) {
			continue
		}
		mapping, _ := mappings[property.Name].(map[string]any)
		meta := indexFieldMeta(property.Name, mapping)
		for _, sub := range meta.SubFields {
			name := property.Name + "." + sub.Name
			if seen[name] {
				continue
			}
			fieldMeta := &interfaces.IndexFieldMeta{
				Name:       name,
				Type:       sub.Type,
				Attributes: sub.Attributes,
			}
			filterable := lim.lic.IsFilterable(fieldMeta)
			result = append(result, &interfaces.Property{Name: name, OriginalName: name, OriginalType: sub.Type,
				Type: lim.lic.MapType(sub.Type), Attributes: sub.Attributes, Filterable: &filterable})
			seen[name] = true
		}
	}
	for _, property := range lim.generatedFields(schema, mappings) {
		if !seen[property.Name] {
			result = append(result, property)
		}
	}
	return result, nil
}

// resourceForQuery 准备托管索引的查询副本，保留源 schema 的属性和特征配置。
func (lim *localIndexManager) resourceForQuery(resource *interfaces.Resource) (*interfaces.Resource, error) {
	if resource == nil {
		return nil, interfaces.NewConditionBuildError("resource is required for local index queries")
	}
	prepared, err := PrepareIndexSchema(resource)
	if err != nil {
		return nil, err
	}
	schema, err := lim.schemaForQuery(prepared)
	if err != nil {
		return nil, err
	}
	cloned := *resource
	cloned.SchemaDefinition = schema

	return &cloned, nil
}

// prepareIndexQuery 将结构化查询的字段引用绑定到该次投影得到的物理属性。
func (lim *localIndexManager) prepareIndexQuery(resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.Resource, *interfaces.ResourceDataQueryParams, error) {
	var targets map[string]string
	if resource != nil {
		targets = indexKeywordTargets(params, resource.SchemaDefinition)
	}
	queryResource, err := lim.resourceForQuery(resource)
	if err != nil {
		return nil, nil, err
	}
	if len(targets) == 0 {
		return queryResource, params, nil
	}
	projected := make(map[string]*interfaces.Property, len(queryResource.SchemaDefinition))
	for _, property := range queryResource.SchemaDefinition {
		projected[property.Name] = property
	}
	bindings := make(map[string]*interfaces.Property, len(targets))
	for name, target := range targets {
		bindings[name] = projected[target]
	}
	request := *params
	request.IndexKeywordFields = bindings
	return queryResource, &request, nil
}

// indexKeywordTargets 从源 schema 选择请求引用的 keyword 目标，沿用建索引时的子字段命名。
func indexKeywordTargets(params *interfaces.ResourceDataQueryParams, schema []*interfaces.Property) map[string]string {
	if params == nil {
		return nil
	}
	references := make(map[string]struct{})
	// 聚合排序引用结果列，只有文档排序需要绑定源字段。
	if len(params.GroupBy) == 0 && params.Aggregation == nil && params.Having == nil {
		for _, sort := range params.Sort {
			if sort != nil {
				references[sort.Field] = struct{}{}
			}
		}
	}
	for _, group := range params.GroupBy {
		if group != nil {
			references[group.Property] = struct{}{}
		}
	}
	if params.Aggregation != nil {
		references[params.Aggregation.Property] = struct{}{}
	}
	if len(references) == 0 {
		return nil
	}
	targets := make(map[string]string, len(references))
	for _, property := range schema {
		if property == nil || !isQueryableFieldType(property.Type) {
			continue
		}
		if _, referenced := references[property.Name]; !referenced {
			continue
		}
		for _, feature := range property.Features {
			if feature.FeatureType != interfaces.PropertyFeatureType_Keyword {
				continue
			}
			target := property.Name
			if property.Type == interfaces.DataType_Text {
				target = indexSubfieldName(property.Name, feature.FeatureName, interfaces.LocalIndexKeywordSubfieldName)
			}
			targets[property.Name] = target
			break
		}
	}
	return targets
}

// normalizeQueryJSONValues 保持 JSON 文本输出契约。API、Dataset 和聚合结果保持原值。
func normalizeQueryJSONValues(resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams, result *interfaces.ResourceDataQueryResult) error {
	if resource == nil || resource.Category == interfaces.ResourceCategoryDataset || resource.Category == interfaces.ResourceCategoryAPI {
		return nil
	}
	if params != nil && (params.Aggregation != nil || len(params.GroupBy) > 0 || params.Having != nil) {
		return nil
	}
	for _, property := range resource.SchemaDefinition {
		if property.Type != interfaces.DataType_Json {
			continue
		}
		for _, entry := range result.Entries {
			value, exists := entry[property.Name]
			if !exists {
				continue
			}
			text, err := common.JSONQueryValueText(value)
			if err != nil {
				return fmt.Errorf("failed to serialize JSON field %q", property.Name)
			}
			entry[property.Name] = text
		}
	}
	return nil
}

// validateQueryFields 校验不经过条件构造器的排序和聚合字段，沿用字段不存在的错误口径。
func validateQueryFields(schema []*interfaces.Property, params *interfaces.ResourceDataQueryParams) error {
	if params == nil {
		return nil
	}
	alias := params.AggregateOutputAlias()
	fields := make([]string, 0, len(params.Sort)+len(params.GroupBy)+1)
	for _, sort := range params.Sort {
		if sort != nil {
			if params.Aggregation == nil && len(params.GroupBy) == 0 && params.Having == nil && (sort.Field == interfaces.FieldScore || sort.Field == interfaces.FieldID) {
				continue
			}
			// 聚合结果别名不是源字段，不能按源字段类型拒绝排序。
			if alias != "" && (sort.Field == alias || sort.Field == "__value") {
				continue
			}
			// 分组的结果别名由连接器用于排序，实际分组字段在下方校验。
			if slices.ContainsFunc(params.GroupBy, func(group *interfaces.GroupByItem) bool {
				return group != nil && group.ResultAlias != "" && group.ResultAlias == sort.Field
			}) {
				continue
			}
			fields = append(fields, sort.Field)
		}
	}
	if params.Aggregation != nil {
		fields = append(fields, params.Aggregation.Property)
	}
	for _, group := range params.GroupBy {
		if group != nil {
			fields = append(fields, group.Property)
		}
	}
	queryFields := make(map[string]struct{}, len(schema))
	for _, property := range schema {
		queryFields[property.Name] = struct{}{}
	}

	for _, field := range fields {
		if _, ok := queryFields[field]; !ok {
			return interfaces.NewConditionBuildError("field %q not found in schema", field)
		}
	}

	return nil
}

// isQueryableFieldType 统一托管索引条件、排序和聚合可使用的字段类型。
func isQueryableFieldType(fieldType string) bool {
	switch fieldType {
	case interfaces.DataType_Json, interfaces.DataType_Binary, interfaces.DataType_Other:
		return false
	default:
		return true
	}
}
