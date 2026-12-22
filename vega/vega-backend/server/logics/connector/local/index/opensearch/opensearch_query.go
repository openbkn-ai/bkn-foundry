// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package opensearch provides OpenSearch/ElasticSearch connector implementation.
package opensearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
	"github.com/shopspring/decimal"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
)

const singleHavingGroup = "__vega_single_group"

var errSearchTimedOut = errors.New("index search timed out")

func searchShardsComplete(shards opensearchapi.ShardStatistics) bool {
	return shards.Failed == 0 && shards.Total > 0 && shards.Successful == shards.Total
}

func validateSearchResponse(response *opensearchapi.SearchResp, rejectEarlyTermination bool) error {
	if response.TimedOut {
		return errSearchTimedOut
	}
	if !searchShardsComplete(response.Shards) {
		return errors.New("incomplete index search result")
	}
	if rejectEarlyTermination && response.TerminatedEarly != nil && *response.TerminatedEarly {
		return errors.New("index search terminated before completion")
	}
	return nil
}

func (c *OpenSearchConnector) searchDocuments(ctx context.Context, indexName string, query map[string]any, snapshot bool) (*opensearchapi.SearchResp, error) {
	queryJSON, err := jsoncodec.Marshal(query)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize query: %w", err)
	}
	req := opensearchapi.SearchReq{
		BodyReader: bytes.NewReader(queryJSON),
		Params:     &opensearchapi.SearchParams{AllowPartialSearchResults: new(false)},
	}
	if !snapshot {
		req.Indices = []string{indexName}
	}
	apiResponse, err := c.client.Search(ctx, &req)
	if _, partial := errors.AsType[*opensearchapi.PartialSearchError](err); err != nil && !partial {
		if resp := apiResponse.Inspect().Response; snapshot && resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil, interfaces.ErrQueryPageSessionExpired
		}
		return nil, fmt.Errorf("failed to execute search: %w", err)
	}
	rejectEarlyTermination := snapshot || query["track_total_hits"] == true || query["aggs"] != nil || query["aggregations"] != nil
	if err := validateSearchResponse(apiResponse, rejectEarlyTermination); err != nil {
		return nil, err
	}
	return apiResponse, nil
}

func openSearchInt64(value any) (int64, bool) {
	switch value := value.(type) {
	case int64:
		return value, true
	case int:
		return int64(value), true
	case float64:
		return int64(value), true
	case json.Number:
		parsed, err := value.Int64()
		return parsed, err == nil
	default:
		return 0, false
	}
}

// 仅当 total 对象的 relation 为 eq 时，该值可用作精确总数。
func typedSearchTotal(total *opensearchapi.SearchHitsMetadataTotal) (int64, bool) {
	if total == nil {
		return 0, false
	}
	if total.Type() == opensearchapi.SearchHitsMetadataTotalInt64Type {
		n, _ := total.Int64()
		return n, false
	}
	count, err := total.TotalHits()
	if err != nil || count.Value < 0 || count.Relation != "eq" {
		return count.Value, false
	}
	return count.Value, true
}

func exactHitTotal(hits opensearchapi.SearchHitsMetadata) *int64 {
	if count, exact := typedSearchTotal(hits.Total); exact {
		return &count
	}
	return nil
}

// Decode only the last hit's sort values. The SDK models numeric sort values
// as float64, which cannot round-trip all integer search_after tokens.
func lastHitSort(hits []opensearchapi.SearchHit) ([]any, error) {
	if len(hits) == 0 || len(hits[len(hits)-1].Sort) == 0 {
		return nil, nil
	}
	values := hits[len(hits)-1].Sort
	after := make([]any, len(values))
	for i, value := range values {
		if err := jsoncodec.Unmarshal(value.RawJSON(), &after[i]); err != nil {
			return nil, fmt.Errorf("decode search sort value: %w", err)
		}
	}
	return after, nil
}

func populateHitMetadata(source map[string]any, hit opensearchapi.SearchHit) {
	source[interfaces.FieldID] = nil
	if hit.ID != nil {
		source[interfaces.FieldID] = *hit.ID
	}
	if hit.Score != nil {
		source[interfaces.FieldScore] = *hit.Score
	}
}

func searchAggregations(response *opensearchapi.SearchResp) (map[string]any, error) {
	values := make(map[string]any, len(response.Aggregations))
	for name, agg := range response.Aggregations {
		var value any
		if err := jsoncodec.Unmarshal(agg.RawJSON(), &value); err != nil {
			return nil, fmt.Errorf("decode aggregation %q: %w", name, err)
		}
		values[name] = value
	}
	return values, nil
}

func (c *OpenSearchConnector) ExecuteQueryWithDsl(ctx context.Context, res *interfaces.Resource, dsl string) (*interfaces.ResourceDataQueryResult, error) {
	if res == nil || strings.TrimSpace(res.SourceIdentifier) == "" {
		return nil, interfaces.NewConditionBuildError("DSL queries require a Resource source index")
	}
	// Ensure the connector is enabled
	if !c.enabled {
		return nil, fmt.Errorf("OpenSearch connector is not enabled")
	}
	// Ensure we have a connection
	if err := c.Connect(ctx); err != nil {
		return nil, fmt.Errorf("failed to connect to OpenSearch: %w", err)
	}
	// Validate DSL
	if dsl == "" {
		return nil, fmt.Errorf("DSL query is empty")
	}
	// Parse the DSL to ensure it's valid JSON
	var dslMap map[string]any
	if err := jsoncodec.Unmarshal([]byte(dsl), &dslMap); err != nil {
		return nil, fmt.Errorf("invalid DSL JSON: %w", err)
	}

	response, err := c.searchDocuments(ctx, res.SourceIdentifier, dslMap, false)
	if err != nil {
		return nil, err
	}
	if response.Hits.Hits == nil {
		return nil, errors.New("index search response has no document list")
	}
	total := exactHitTotal(response.Hits)
	if total == nil && dslMap["track_total_hits"] == true {
		return nil, errors.New("index search has no exact total")
	}
	fieldTypes := rawQueryFieldTypes(res)
	dateFormats := indexCalendarFormats(res, nil)
	documents := make([]map[string]any, 0, len(response.Hits.Hits))
	for _, hit := range response.Hits.Hits {
		source := make(map[string]any)
		if len(hit.Source) > 0 && hit.Source[0] == '{' {
			if err := jsoncodec.Unmarshal(hit.Source, &source); err != nil {
				return nil, err
			}
		}
		if err := formatIndexCalendarSource(source, dateFormats); err != nil {
			return nil, err
		}
		populateHitMetadata(source, hit)
		if err := stringifyJSONQueryFields(source, fieldTypes); err != nil {
			return nil, err
		}
		documents = append(documents, source)
	}

	return &interfaces.ResourceDataQueryResult{
		Entries:    documents,
		TotalCount: total,
	}, nil
}

// ExecuteRawQuery executes a raw OpenSearch DSL query on the specified index.
func (c *OpenSearchConnector) ExecuteRawQuery(ctx context.Context, res *interfaces.Resource, query map[string]any) (*interfaces.ResourceDataQueryResult, error) {
	if res == nil || strings.TrimSpace(res.SourceIdentifier) == "" {
		return nil, interfaces.NewConditionBuildError("DSL queries require a Resource source index")
	}
	return c.executeRawQuery(ctx, res.SourceIdentifier, query, rawQueryFieldTypes(res), indexCalendarFormats(res, nil), false)
}

func (c *OpenSearchConnector) executeRawQuery(ctx context.Context, indexName string, query map[string]any,
	fieldTypes, dateFormats map[string]string, snapshot bool) (*interfaces.ResourceDataQueryResult, error) {
	aggregationPlan, err := compileRawAggregationPlan(query)
	if err != nil {
		return nil, err
	}
	if err := c.Connect(ctx); err != nil {
		return nil, fmt.Errorf("connect failed: %w", err)
	}

	searchResp, err := c.searchDocuments(ctx, indexName, query, snapshot)
	if err != nil {
		return nil, err
	}
	totalCount, exact := typedSearchTotal(searchResp.Hits.Total)
	if query["track_total_hits"] == true && !exact {
		return nil, errors.New("index search has no exact total")
	}
	if aggregationPlan != nil {
		aggregations, err := searchAggregations(searchResp)
		if err != nil {
			return nil, err
		}
		entries, err := aggregationPlan.flatten(aggregations)
		if err != nil {
			return nil, err
		}
		return &interfaces.ResourceDataQueryResult{
			Columns:    []interfaces.ColumnInfo{},
			Entries:    entries,
			TotalCount: &totalCount,
		}, nil
	}

	if searchResp.Hits.Hits == nil {
		return nil, errors.New("index search response has no document list")
	}
	if len(searchResp.Hits.Hits) == 0 {
		return &interfaces.ResourceDataQueryResult{
			Columns:    []interfaces.ColumnInfo{},
			Entries:    []map[string]any{},
			TotalCount: &totalCount,
		}, nil
	}

	var columns []interfaces.ColumnInfo
	entries := make([]map[string]any, 0, len(searchResp.Hits.Hits))
	for i, hit := range searchResp.Hits.Hits {
		var source map[string]any
		if len(hit.Source) > 0 {
			if err := jsoncodec.Unmarshal(hit.Source, &source); err != nil {
				return nil, err
			}
		}
		if i == 0 {
			columns = rawHitColumns(source, fieldTypes)
		}
		if err := formatIndexCalendarSource(source, dateFormats); err != nil {
			return nil, err
		}
		if err := stringifyJSONQueryFields(source, fieldTypes); err != nil {
			return nil, err
		}
		entries = append(entries, source)
	}

	after, err := lastHitSort(searchResp.Hits.Hits)
	if err != nil {
		return nil, err
	}
	return &interfaces.ResourceDataQueryResult{
		Columns:     columns,
		Entries:     entries,
		TotalCount:  &totalCount,
		SearchAfter: after,
	}, nil
}

func rawHitColumns(source map[string]any, fieldTypes map[string]string) []interfaces.ColumnInfo {
	columns := make([]interfaces.ColumnInfo, 0, len(source))
	for fieldName := range source {
		fieldType := interfaces.DataType_String
		if mappedType, ok := fieldTypes[fieldName]; ok {
			fieldType = mappedType
		}
		columns = append(columns, interfaces.ColumnInfo{
			Name: fieldName,
			Type: fieldType,
		})
	}
	return columns
}

// rawQueryFieldTypes 按源字段名取类型，显式 schema 优先于探查记录的对象类型。
func rawQueryFieldTypes(res *interfaces.Resource) map[string]string {
	objects := index.ObjectFieldNames(res)
	fieldTypes := make(map[string]string, len(res.SchemaDefinition)+len(objects))
	for _, name := range objects {
		if name != "" {
			fieldTypes[name] = interfaces.DataType_Json
		}
	}
	for _, prop := range res.SchemaDefinition {
		if prop == nil {
			continue
		}
		name := prop.OriginalName
		if name == "" {
			name = prop.Name
		}
		fieldTypes[name] = prop.Type
	}
	return fieldTypes
}

// ExecuteQuery executes a query on the OpenSearch index.
// ExecuteQuery executes OpenSearch queries and returns results
// Parameter
//
//	-ctx: Context information
//	-resource: Resource information, including index names, etc
//	-params: Query parameters, including output fields, sorting, pagination, etc
//
// Return value:
//   - *interfaces.ResourceDataQueryResult: Query result, including row data and total number
//     -error: Error message
func (c *OpenSearchConnector) ExecuteQuery(ctx context.Context, indexName string, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (result *interfaces.ResourceDataQueryResult, err error) {

	// Ensure we have a connection
	if err := c.Connect(ctx); err != nil {
		return nil, fmt.Errorf("failed to connect to OpenSearch: %w", err)
	}

	if indexName == "" {
		return nil, fmt.Errorf("index name is empty in resource")
	}
	if err := c.validateStoredFilterCondition(res, params); err != nil {
		return nil, err
	}
	// Aggregation query: Executed when any of the parameters Aggregation, GroupBy, or Having exists
	if params.Aggregation != nil || len(params.GroupBy) > 0 || params.Having != nil {
		defer func() {
			if err == nil && result != nil {
				if err = formatIndexAggregateCalendarRows(res, params, result.Entries); err != nil {
					result = nil
				}
			}
		}()
		if params.Aggregation != nil && params.Aggregation.Aggr == "count_distinct" &&
			params.Aggregation.AllowApproximate != nil && !*params.Aggregation.AllowApproximate {
			return c.executeExactDistinct(ctx, indexName, res, params)
		}
		// Build OpenSearch aggregated queries
		query := map[string]any{
			"size": 0, // Aggregation queries do not need to return documents
		}
		if params.NeedTotal {
			query["track_total_hits"] = true
		}

		// Handle the filtration conditions
		if params.ActualFilterCond != nil {
			filterQuery, err := c.ConvertFilterCondition(params.ActualFilterCond, res.SchemaDefinition)
			if err != nil {
				return nil, fmt.Errorf("failed to build filter query: %w", err)
			}
			if filterQuery != nil {
				query["query"] = filterQuery
			}
		} else {
			query["query"] = map[string]any{
				"match_all": map[string]any{},
			}
		}

		// Build an aggregated query
		aggs := map[string]any{}

		// Determine the aggregation function and alias
		aggAlias := params.AggregateOutputAlias()
		var metricBody map[string]any
		if params.Aggregation != nil {
			name := params.Aggregation.Property
			aggField, err := c.exactMatchPublicName(name, res.SchemaDefinition)
			if err != nil {
				return nil, fmt.Errorf("resolve aggregation field %q: %w", name, err)
			}
			aggFunc := params.Aggregation.Aggr

			switch aggFunc {
			case "count":
				metricBody = map[string]any{
					"value_count": map[string]any{
						"field": aggField,
					},
				}
			case "count_distinct":
				metricBody = map[string]any{
					"cardinality": map[string]any{
						"field":               aggField,
						"precision_threshold": 40000,
					},
				}
			case "sum":
				metricBody = map[string]any{
					"sum": map[string]any{
						"field": aggField,
					},
				}
			case "avg":
				metricBody = map[string]any{
					"avg": map[string]any{
						"field": aggField,
					},
				}
			case "max":
				metricBody = map[string]any{
					"max": map[string]any{
						"field": aggField,
					},
				}
			case "min":
				metricBody = map[string]any{
					"min": map[string]any{
						"field": aggField,
					},
				}
			}
		}

		if len(params.GroupBy) > 0 {
			return c.executeGroupedQuery(ctx, indexName, res, params, query, metricBody)
		}
		if err := validateAggregateSortFields(params.Sort, nil, aggAlias); err != nil {
			return nil, err
		}

		var havingSelector map[string]any
		if params.Having != nil {
			if aggAlias == "" {
				aggAlias = "__value"
			}
			fields := make(map[string]*interfaces.Property, len(res.SchemaDefinition))
			for _, prop := range res.SchemaDefinition {
				fields[prop.Name] = prop
			}
			havingField := indexHavingField(params, fields)
			selector, err := c.buildHavingBucketSelector(params.Having, aggAlias, havingField)
			if err != nil {
				return nil, fmt.Errorf("failed to build HAVING condition: %w", err)
			}
			if params.Aggregation != nil && params.Aggregation.Aggr == "sum" &&
				params.Having.Field != "count(*)" && havingField != nil && havingField.Type == interfaces.DataType_Decimal {
				// 空集合的原生 SUM 为 0；pipeline 的空桶不能将它转换为 NaN。
				selector["bucket_selector"].(map[string]any)["gap_policy"] = "insert_zeros"
			}
			havingSelector = selector
		}

		if havingSelector != nil {
			children := map[string]any{"having_filter": havingSelector}
			if metricBody != nil {
				children[aggAlias] = metricBody
			}
			aggs[singleHavingGroup] = map[string]any{
				"filters": map[string]any{
					"filters": map[string]any{
						"all": map[string]any{
							"match_all": map[string]any{},
						},
					},
				},
				"aggs": children,
			}
		} else if metricBody != nil {
			aggs[aggAlias] = metricBody
		}

		// Add the aggregation to the query
		query["aggs"] = aggs

		logger.Debugf("Executing OpenSearch aggregate query")
		response, err := c.searchDocuments(ctx, indexName, query, false)
		if errors.Is(err, errSearchTimedOut) {
			return nil, interfaces.NewQueryExecutionBudgetError("aggregation_time", nil)
		}
		if err != nil {
			return nil, err
		}
		totalCount := exactHitTotal(response.Hits)
		aggregations, err := searchAggregations(response)
		if err != nil {
			return nil, err
		}
		if response.Aggregations == nil {
			if params.Aggregation != nil && params.Aggregation.Aggr == "count_distinct" {
				return nil, fmt.Errorf("distinct count response is missing aggregations")
			}
			return &interfaces.ResourceDataQueryResult{
				Entries:    []map[string]any{},
				TotalCount: totalCount,
			}, nil
		}

		var rows []map[string]any
		if params.Having != nil {
			if group, ok := aggregations[singleHavingGroup].(map[string]any); ok {
				if buckets, ok := group["buckets"].(map[string]any); ok {
					if bucket, retained := buckets["all"].(map[string]any); retained {
						row := make(map[string]any)
						if params.Aggregation != nil {
							c.mergeMetricIntoRowFromBucket(bucket, row, aggAlias)
						} else {
							row["__value"] = bucket["doc_count"]
						}
						rows = append(rows, row)
					}
				}
			}
		} else {
			// There is no grouping, only aggregation
			if params.Aggregation != nil {
				row := make(map[string]any)
				if aggResult, ok := aggregations[aggAlias].(map[string]any); ok {
					if value, ok := aggResult["value"]; ok {
						row[aggAlias] = value
					}
				}
				rows = append(rows, row)
			}
		}

		return &interfaces.ResourceDataQueryResult{
			Entries:       rows,
			TotalCount:    totalCount,
			IsApproximate: params.Aggregation != nil && params.Aggregation.Aggr == "count_distinct",
		}, nil
	}

	query, err := c.buildDocumentQuery(res, params)
	if err != nil {
		return nil, err
	}
	return c.executeDocumentQuery(ctx, indexName, res, query, params.OutputFields, false)
}

func (c *OpenSearchConnector) buildDocumentQuery(res *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (map[string]any, error) {
	// Build the OpenSearch query
	query := map[string]any{
		"query": map[string]any{
			"match_all": map[string]any{},
		},
		"from": 0,
		"size": 100,
	}

	if params != nil {
		addDocumentProjection(query, res.SchemaDefinition, params.OutputFields)
	}

	// Handle sorting
	if params != nil && len(params.Sort) > 0 {
		sort := make([]map[string]any, 0, len(params.Sort))
		for _, s := range params.Sort {
			resolvedField := s.Field
			// 文档元字段仅用于排序，不作为普通 schema 字段放行过滤或聚合。
			if !interfaces.IsReservedPublicFieldName(s.Field) || findPropertyByName(s.Field, res.SchemaDefinition) != nil {
				var err error
				resolvedField, err = c.exactMatchPublicName(s.Field, res.SchemaDefinition)
				if err != nil {
					return nil, fmt.Errorf("resolve sort field %q: %w", s.Field, err)
				}
				if resolvedField == interfaces.FieldScore {
					return nil, interfaces.NewConditionBuildError("OpenSearch cannot sort field %q by its business _score value", s.Field)
				}
			}
			sort = append(sort, map[string]any{
				resolvedField: map[string]any{
					"order": s.Direction,
				},
			})
		}
		query["sort"] = sort
	}

	// Handle pagination
	if params != nil {
		if params.NeedTotal {
			query["track_total_hits"] = true
		}
		if params.Paging.Offset > 0 && params.SearchAfter == nil {
			query["from"] = params.Paging.Offset
		}

		if params.Paging.Limit > 0 {
			query["size"] = params.Paging.Limit
		}

		// Handle search_after
		if len(params.SearchAfter) > 0 {
			query["search_after"] = params.SearchAfter
		}
	}

	// Handle filter conditions
	if params != nil && params.ActualFilterCond != nil {
		// Build filter condition query
		filterQuery, err := c.ConvertFilterCondition(params.ActualFilterCond, res.SchemaDefinition)
		if err != nil {
			return nil, fmt.Errorf("failed to build filter query: %w", err)
		}
		if filterQuery != nil {
			query["query"] = filterQuery
		}
	}

	return query, nil
}

func (c *OpenSearchConnector) executeDocumentQuery(ctx context.Context, indexName string, res *interfaces.Resource,
	query map[string]any, outputFields []string, snapshot bool) (*interfaces.ResourceDataQueryResult, error) {
	response, err := c.searchDocuments(ctx, indexName, query, snapshot)
	if err != nil {
		return nil, err
	}
	needTotal := query["track_total_hits"] == true
	total := exactHitTotal(response.Hits)
	if snapshot && needTotal && total == nil {
		return nil, errors.New("index search has no exact total")
	}

	hitsArray := response.Hits.Hits
	if hitsArray == nil {
		return nil, errors.New("index search response has no document list")
	}
	if needTotal && total != nil && int64(len(hitsArray)) > *total {
		return nil, errors.New("index search returned more documents than its exact total")
	}

	fieldTypes := make(map[string]string, len(res.SchemaDefinition))
	for _, property := range res.SchemaDefinition {
		fieldTypes[property.Name] = property.Type
	}

	projections := documentPropertyProjections(res.SchemaDefinition, outputFields)
	retainedPaths := make([]string, 0, len(projections))
	var scoreChildren []string
	for _, projection := range projections {
		if strings.HasPrefix(projection.propertyName, interfaces.FieldScore+".") {
			scoreChildren = append(scoreChildren, projection.propertyName)
		}
		if !projection.mapped && projection.sourceName == projection.propertyName {
			retainedPaths = append(retainedPaths, projection.sourceName)
		}
	}
	projections = slices.DeleteFunc(projections, func(projection documentPropertyProjection) bool {
		return !projection.mapped && projection.sourceName == projection.propertyName
	})
	for i := range projections {
		projection := &projections[i]
		if !projection.mapped {
			path := projection.sourceName
			projection.retainSource = slices.ContainsFunc(retainedPaths, func(retained string) bool {
				return path == retained || strings.HasPrefix(path, retained+".") || strings.HasPrefix(retained, path+".")
			})
		}
	}
	sourceExcluded := query["_source"] == false
	requestedNames := make(map[string]struct{}, len(outputFields))
	requestedParents := make(map[string]struct{})
	for _, name := range outputFields {
		if name == interfaces.FieldScore {
			continue
		}
		requestedNames[name] = struct{}{}
		for split := strings.LastIndexByte(name, '.'); split > 0; split = strings.LastIndexByte(name[:split], '.') {
			requestedParents[name[:split]] = struct{}{}
		}
	}

	dateFormats := indexCalendarFormats(res, outputFields)
	// Extract documents from hits
	documents := make([]map[string]any, 0, len(hitsArray))
	for _, hit := range hitsArray {
		var source map[string]any
		if sourceExcluded && len(hit.Source) == 0 {
			source = make(map[string]any)
		} else if jsoncodec.Unmarshal(hit.Source, &source) != nil || source == nil {
			return nil, errors.New("index search hit has no _source object")
		}
		if err := formatIndexCalendarSource(source, dateFormats); err != nil {
			return nil, err
		}
		source, err = applyPublicPropertyNames(source, hit.Fields, projections, retainedPaths, dateFormats)
		if err != nil {
			return nil, err
		}
		if len(outputFields) > 0 {
			// OpenSearch source filtering treats field names containing wildcards as patterns.
			projected, _ := selectDocumentOutput(source, "", requestedNames, requestedParents)
			source = projected.(map[string]any)
		}
		businessID, hasBusinessID := source[interfaces.FieldID]
		prepareDocumentScoreProjection(source, scoreChildren, hit.Score != nil)
		populateHitMetadata(source, hit)
		if _, declared := fieldTypes[interfaces.FieldID]; declared && hasBusinessID {
			source[interfaces.FieldID] = businessID
		}
		if res.Category != interfaces.ResourceCategoryAPI {
			if err := stringifyJSONQueryFields(source, fieldTypes); err != nil {
				return nil, err
			}
		}
		documents = append(documents, source)
	}
	searchAfter, err := lastHitSort(hitsArray)
	if err != nil {
		return nil, err
	}

	return &interfaces.ResourceDataQueryResult{
		Entries:     documents,
		TotalCount:  total,
		IsSorted:    query["sort"] != nil,
		SearchAfter: searchAfter,
	}, nil
}

// prepareDocumentScoreProjection 保留已发布的评分同名前缀子字段，系统评分占用父键时使用子字段的完整公开名。
func prepareDocumentScoreProjection(source map[string]any, scoreChildren []string, hasScore bool) {
	sourceScore, exists := source[interfaces.FieldScore]
	if !exists {
		return
	}
	for _, name := range scoreChildren {
		if _, projected := source[name]; projected {
			continue
		}
		child := strings.TrimPrefix(name, interfaces.FieldScore+".")
		value, _, found := takeSourceField(sourceScore, child)
		if !found {
			continue
		}
		if !hasScore {
			return
		}
		source[name] = value
	}
	delete(source, interfaces.FieldScore)
}

// The public field alias helpers are licensed under the OpenBKN License.
// See LICENSE-OPENBKN.txt in the project root.
func findPropertyByName(name string, schemaDefinition []*interfaces.Property) *interfaces.Property {
	for _, prop := range schemaDefinition {
		if prop != nil && prop.Name == name {
			return prop
		}
	}
	return nil
}

func (c *OpenSearchConnector) exactMatchPublicName(name string, schemaDefinition []*interfaces.Property) (string, error) {
	prop := findPropertyByName(name, schemaDefinition)
	if prop == nil {
		return "", interfaces.NewConditionBuildError("field %q not found in schema", name)
	}
	return c.exactMatchName(prop.OriginalName, schemaDefinition)
}

type documentPropertyProjection struct {
	propertyName string
	sourceName   string
	mapped       bool
	retainSource bool
}

// resolveOpenSearchSourcePropertyName 为原生 alias 选择源文档键或索引 mapping 字段。
func resolveOpenSearchSourcePropertyName(prop *interfaces.Property, sourceNames map[string]bool) (string, bool) {
	if prop.OriginalType != "alias" {
		return prop.OriginalName, false
	}
	target, _ := prop.Attributes["path"].(string)
	if sourceNames[target] {
		return target, false
	}
	return prop.OriginalName, true
}

func documentPropertyProjections(schemaDefinition []*interfaces.Property, output []string) []documentPropertyProjection {
	sourceNames := make(map[string]bool, len(schemaDefinition))
	for _, prop := range schemaDefinition {
		if prop.OriginalType != "alias" {
			sourceNames[prop.OriginalName] = true
		}
	}
	projections := make([]documentPropertyProjection, 0, len(schemaDefinition))
	for _, prop := range schemaDefinition {
		if len(output) > 0 && !slices.Contains(output, prop.Name) {
			continue
		}
		sourceName, mapped := resolveOpenSearchSourcePropertyName(prop, sourceNames)
		projections = append(projections, documentPropertyProjection{propertyName: prop.Name, sourceName: sourceName, mapped: mapped})
	}
	return projections
}

func addDocumentProjection(query map[string]any, schemaDefinition []*interfaces.Property, output []string) {
	projections := documentPropertyProjections(schemaDefinition, output)
	byName := make(map[string]documentPropertyProjection, len(projections))
	var mappedFields []string
	for _, projection := range projections {
		byName[projection.propertyName] = projection
		if projection.mapped {
			mappedFields = append(mappedFields, projection.sourceName)
		}
	}
	if len(mappedFields) > 0 {
		query["fields"] = mappedFields
	}
	if len(output) == 0 {
		return
	}
	var sourceFields []string
	for _, name := range output {
		if projection, exists := byName[name]; exists {
			if !projection.mapped {
				sourceFields = append(sourceFields, projection.sourceName)
			}
		} else if name == interfaces.FieldScore {
			query["track_scores"] = true
		} else {
			sourceFields = append(sourceFields, name)
		}
	}
	if len(sourceFields) > 0 {
		query["_source"] = sourceFields
	} else if len(mappedFields) > 0 {
		query["_source"] = false
	}
}

func applyPublicPropertyNames(source map[string]any, mappedFields map[string]json.RawMessage,
	projections []documentPropertyProjection, retainedNames []string, dateFormats map[string]string,
) (map[string]any, error) {
	publicValues := make(map[string]any)
	var removedPaths []string
	for _, projection := range projections {
		name, path := projection.propertyName, projection.sourceName
		if projection.mapped {
			if raw, exists := mappedFields[path]; exists {
				var values []any
				if err := jsoncodec.Unmarshal(raw, &values); err != nil {
					return nil, fmt.Errorf("decode mapped field %q: %w", path, err)
				}
				switch len(values) {
				case 0:
				case 1:
					if format, isDate := dateFormats[path]; isDate {
						if text, err := formatIndexCalendarField(values[0], format); err != nil {
							return nil, fmt.Errorf("format mapped date-time field %q: %w", path, err)
						} else if text != "" {
							values[0] = text
						}
					}
					publicValues[name] = values[0]
				default:
					publicValues[name] = values
				}
			}
			continue
		}
		value, _, found := takeSourceField(source, path)
		if !found {
			continue
		}
		publicValues[name] = value
		if !projection.retainSource {
			removedPaths = append(removedPaths, path)
		}
	}
	if len(publicValues) == 0 {
		return source, nil
	}
	// A public alias can replace the object that contains a requested original name.
	// Keep the original value under its complete name in that case.
	for _, name := range retainedNames {
		for split := strings.LastIndexByte(name, '.'); split > 0; split = strings.LastIndexByte(name[:split], '.') {
			if _, replaced := publicValues[name[:split]]; !replaced {
				continue
			}
			if value, _, found := takeSourceField(source, name); found {
				publicValues[name] = value
			}
			break
		}
	}

	projected := maps.Clone(source)
	for _, path := range removedPaths {
		_, remaining, _ := takeSourceField(projected, path)
		projected = remaining.(map[string]any)
	}
	maps.Copy(projected, publicValues)
	return projected, nil
}

// selectDocumentOutput matches public names literally while preserving nested containers and array positions.
func selectDocumentOutput(node any, prefix string, names, parents map[string]struct{}) (any, bool) {
	switch node := node.(type) {
	case map[string]any:
		projected := make(map[string]any)
		for key, value := range node {
			name := prefix + key
			if _, selected := names[name]; selected {
				projected[key] = value
				continue
			}
			if _, parent := parents[name]; parent {
				if child, selected := selectDocumentOutput(value, name+".", names, parents); selected {
					projected[key] = child
				}
			}
		}
		return projected, len(projected) > 0
	case []any:
		projected := make([]any, len(node))
		selected := false
		for i, item := range node {
			child, found := selectDocumentOutput(item, prefix, names, parents)
			projected[i] = child
			selected = selected || found
		}
		return projected, selected
	default:
		return nil, false
	}
}

// takeSourceField reads the selected value and returns a copy of the
// affected containers with the selected field removed. Literal keys take precedence.
func takeSourceField(node any, path string) (value any, remainder any, found bool) {
	switch current := node.(type) {
	case map[string]any:
		if value, exists := current[path]; exists {
			remaining := maps.Clone(current)
			delete(remaining, path)
			return value, remaining, true
		}
		for split := strings.LastIndex(path, "."); split > 0; split = strings.LastIndex(path[:split], ".") {
			key := path[:split]
			child, exists := current[key]
			if !exists {
				continue
			}
			value, remainingChild, found := takeSourceField(child, path[split+1:])
			if !found {
				return nil, node, false
			}
			remaining := maps.Clone(current)
			if object, ok := remainingChild.(map[string]any); ok && len(object) == 0 {
				delete(remaining, key)
			} else {
				remaining[key] = remainingChild
			}
			return value, remaining, true
		}
	case []any:
		var values, remaining []any
		for i, child := range current {
			value, remainingChild, found := takeSourceField(child, path)
			if !found {
				continue
			}
			if values == nil {
				values = make([]any, len(current))
				remaining = slices.Clone(current)
			}
			values[i] = value
			remaining[i] = remainingChild
		}
		if values != nil {
			return values, remaining, true
		}
	}
	return nil, node, false
}

// Compile the saved condition independently before building the merged query.
// This preserves error provenance when both saved and caller conditions exist.
func (c *OpenSearchConnector) validateStoredFilterCondition(res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) error {
	if params == nil || params.FixedActualFilterCond == nil {
		return nil
	}
	if _, err := c.ConvertFilterCondition(params.FixedActualFilterCond, res.SchemaDefinition); err != nil {
		return interfaces.NewStoredConditionBuildError(err)
	}
	return nil
}

func (c *OpenSearchConnector) mergeMetricIntoRowFromBucket(bucket map[string]any, row map[string]any, aggAlias string) {
	if aggAlias == "" {
		return
	}
	if value, ok := bucket[aggAlias]; ok {
		if valueMap, ok := value.(map[string]any); ok {
			if val, ok := valueMap["value"]; ok {
				row[aggAlias] = val
			}
		} else {
			row[aggAlias] = value
		}
	}
}

func indexHavingField(params *interfaces.ResourceDataQueryParams, fields map[string]*interfaces.Property) *interfaces.Property {
	agg := params.Aggregation
	if agg == nil {
		return nil
	}
	field := fields[agg.Property]
	if field == nil {
		return nil
	}
	switch agg.Aggr {
	case "min", "max":
		if interfaces.DataType_IsDate(field.Type) || field.Type == interfaces.DataType_Decimal {
			return field
		}
	case "sum":
		if field.Type == interfaces.DataType_Decimal {
			return field
		}
	}
	return nil
}

// buildHavingBucketSelector 使用数值参数比较聚合结果，不把输入值或别名拼入脚本。
func (c *OpenSearchConnector) buildHavingBucketSelector(having *interfaces.HavingClause, aggAlias string, metricField *interfaces.Property) (map[string]any, error) {
	source := ""
	scriptParams := map[string]any{}
	metricPath := aggAlias
	if having.Field == "count(*)" {
		metricPath = "_count"
		metricField = nil
	}
	decimalMetric := metricField != nil && metricField.Type == interfaces.DataType_Decimal
	prefix := ""
	if decimalMetric {
		scale, ok := common.NumberAsInt64(metricField.Attributes["scale"])
		if !ok || scale < 0 || scale > 308 {
			return nil, interfaces.NewConditionBuildError("Decimal HAVING requires a valid field scale")
		}
		scriptParams["scale"] = scale
		prefix = "if (params.metric == null || Double.isNaN(params.metric)) return false; " +
			"BigDecimal metric = BigDecimal.valueOf(params.metric).setScale(params.scale, RoundingMode.HALF_UP); "
	}
	switch having.Operation {
	case "==", "!=", ">", ">=", "<", "<=":
		value, err := indexHavingValue(metricField, having.Value)
		if err != nil {
			return nil, err
		}
		source = "params.metric " + having.Operation + " params.value"
		if decimalMetric {
			source = "return metric.compareTo(new BigDecimal(params.value)) " + having.Operation + " 0;"
		}
		scriptParams["value"] = value
	case "in", "not_in", "range", "out_range":
		var values []any
		switch array := having.Value.(type) {
		case []any:
			values = array
		case []string:
			values = make([]any, len(array))
			for i, value := range array {
				values[i] = value
			}
		}
		if len(values) == 0 {
			return nil, interfaces.NewConditionBuildError("HAVING operation %s requires a non-empty array", having.Operation)
		}
		if (having.Operation == "range" || having.Operation == "out_range") && len(values) != 2 {
			return nil, interfaces.NewConditionBuildError("HAVING range requires exactly two values")
		}
		numeric := make([]any, len(values))
		for i, value := range values {
			parsed, err := indexHavingValue(metricField, value)
			if err != nil {
				return nil, err
			}
			numeric[i] = parsed
		}
		switch having.Operation {
		case "in", "not_in":
			scriptParams["values"] = numeric
			source = "for (def value : params.values) { if (params.metric == value) return true; } return false;"
			if having.Operation == "not_in" {
				source = "for (def value : params.values) { if (params.metric == value) return false; } return true;"
			}
			if decimalMetric {
				source = "for (def value : params.values) { if (metric.compareTo(new BigDecimal(value)) == 0) return true; } return false;"
				if having.Operation == "not_in" {
					source = "for (def value : params.values) { if (metric.compareTo(new BigDecimal(value)) == 0) return false; } return true;"
				}
			}
		case "range", "out_range":
			scriptParams["lower"], scriptParams["upper"] = numeric[0], numeric[1]
			source = "params.metric >= params.lower && params.metric <= params.upper"
			if having.Operation == "out_range" {
				source = "params.metric < params.lower || params.metric > params.upper"
			}
			if decimalMetric {
				source = "return metric.compareTo(new BigDecimal(params.lower)) >= 0 && metric.compareTo(new BigDecimal(params.upper)) <= 0;"
				if having.Operation == "out_range" {
					source = "return metric.compareTo(new BigDecimal(params.lower)) < 0 || metric.compareTo(new BigDecimal(params.upper)) > 0;"
				}
			}
		}
	default:
		return nil, interfaces.NewConditionBuildError("unsupported HAVING operation: %s", having.Operation)
	}
	return map[string]any{
		"bucket_selector": map[string]any{
			"buckets_path": map[string]any{"metric": metricPath},
			"script":       map[string]any{"source": prefix + source, "params": scriptParams},
		},
	}, nil
}

// indexHavingValue 保留 Decimal 阈值的十进制文本；日期聚合使用 epoch milliseconds，包括 date_nanos。
// 保留输入的亚毫秒部分；最终比较精度受 OpenSearch double 聚合值限制。
func indexHavingValue(prop *interfaces.Property, value any) (any, error) {
	if prop != nil && prop.Type == interfaces.DataType_Decimal {
		text := fmt.Sprint(value)
		if len(text) > 1024 {
			return nil, interfaces.NewConditionBuildError("Decimal HAVING value is too large")
		}
		number, err := decimal.NewFromString(text)
		if err != nil || number.Exponent() < -1024 || number.Exponent() > 1024 {
			return nil, interfaces.NewConditionBuildError("Decimal HAVING value must be a finite decimal")
		}
		return number.String(), nil
	}
	if prop != nil {
		parsed, err := filter_condition.ParseTemporalValue(prop.Type, value)
		if err != nil {
			return nil, err
		}
		if instant, ok := parsed.(time.Time); ok {
			return indexHavingMillis(indexTemporalClock(prop.Type, instant)), nil
		}
		switch prop.Type {
		case interfaces.DataType_Date:
			instant, err := time.Parse(time.DateOnly, parsed.(string))
			if err != nil {
				return nil, err
			}
			return indexHavingMillis(instant), nil
		case interfaces.DataType_Timestamp:
			value = parsed
		default:
			return nil, interfaces.NewConditionBuildError("OpenSearch time fields do not support temporal aggregation")
		}
	}
	if instant, ok := indexCalendarInstant(value); ok {
		// 旧 TIMESTAMP 指标不携带类型，规范化后的阈值使用绝对时刻。
		return indexHavingMillis(instant), nil
	}
	number, ok := common.NumberAsFloat64(value)
	if text, isString := value.(string); isString {
		var err error
		number, err = strconv.ParseFloat(text, 64)
		ok = err == nil
	}
	if !ok || math.IsNaN(number) || math.IsInf(number, 0) {
		return nil, interfaces.NewConditionBuildError("HAVING value must be a finite number")
	}
	return number, nil
}

func indexHavingMillis(instant time.Time) float64 {
	return float64(instant.UnixMilli()) + float64(instant.Nanosecond()%int(time.Millisecond))/float64(time.Millisecond)
}

// stringifyJSONQueryFields 只序列化协议已解码的 JSON 字段；文本和空值保持原样。
func stringifyJSONQueryFields(source map[string]any, fieldTypes map[string]string) error {
	names := make([]string, 0, len(fieldTypes))
	for name, fieldType := range fieldTypes {
		if fieldType == interfaces.DataType_Json {
			names = append(names, name)
		}
	}
	// 父 JSON 字段先序列化，避免对子字段转换后再次编码而改变原值。
	sort.Slice(names, func(i, j int) bool {
		iDepth, jDepth := strings.Count(names[i], "."), strings.Count(names[j], ".")
		if iDepth != jDepth {
			return iDepth < jDepth
		}
		return names[i] < names[j]
	})
	for _, name := range names {
		if err := rewriteQueryField(source, name, func(value any) (any, error) {
			return common.JSONQueryValueText(value)
		}); err != nil {
			return fmt.Errorf("failed to serialize JSON field %q", name)
		}
	}
	return nil
}

func rewriteQueryField(node any, path string, convert func(any) (any, error)) error {
	switch node := node.(type) {
	case []any:
		for _, item := range node {
			if err := rewriteQueryField(item, path, convert); err != nil {
				return err
			}
		}
	case map[string]any:
		// 优先匹配完整键，再按最长前缀查找嵌套字段。
		if value, exists := node[path]; exists {
			converted, err := convert(value)
			if err != nil {
				return err
			}
			node[path] = converted
			return nil
		}
		for split := strings.LastIndex(path, "."); split > 0; split = strings.LastIndex(path[:split], ".") {
			if child, exists := node[path[:split]]; exists {
				return rewriteQueryField(child, path[split+1:], convert)
			}
		}
	}
	return nil
}

func formatIndexAggregateCalendarRows(res *interfaces.Resource, params *interfaces.ResourceDataQueryParams, rows []map[string]any) error {
	if res.Category == interfaces.ResourceCategoryDataset {
		return nil
	}
	dates := make(map[string]bool)
	for _, property := range res.SchemaDefinition {
		if property != nil && isIndexCalendarField(property.Type) {
			dates[property.Name] = true
		}
	}
	outputs := make(map[string]bool, len(params.GroupBy)+1)
	for _, group := range params.GroupBy {
		if group != nil && group.CalendarInterval == "" && dates[group.Property] {
			outputs[group.OutputName()] = true
		}
	}
	if metric := params.Aggregation; metric != nil && (metric.Aggr == "min" || metric.Aggr == "max") && dates[metric.Property] {
		outputs[params.AggregateOutputAlias()] = true
	}
	for _, row := range rows {
		for name := range outputs {
			value := row[name]
			if value == nil {
				continue
			}
			instant, ok := parseIndexResultEpoch(fmt.Sprint(value))
			if !ok {
				return fmt.Errorf("date-time result field %q is not an epoch value", name)
			}
			text, err := common.FormatCalendarResult(instant, false)
			if err != nil {
				return fmt.Errorf("format date-time result field %q: %w", name, err)
			}
			row[name] = text
		}
	}
	return nil
}

// indexCalendarFormats 从已加载的资源确定可格式化的物理日期字段。
func indexCalendarFormats(res *interfaces.Resource, output []string) map[string]string {
	if res.Category == interfaces.ResourceCategoryDataset {
		return nil
	}
	var formats map[string]string
	var mapping map[string]interfaces.IndexFieldMeta
	for _, property := range res.SchemaDefinition {
		if property == nil || !isIndexCalendarField(property.Type) {
			continue
		}
		if len(output) > 0 && !slices.ContainsFunc(output, func(name string) bool {
			return property.Name == name || strings.HasPrefix(property.Name, name+".")
		}) {
			continue
		}
		if formats == nil {
			formats = make(map[string]string)
			if res.Category == interfaces.ResourceCategoryIndex {
				var err error
				mapping, err = index.FieldMetadata(res)
				if err != nil {
					return nil
				}
				addIndexSubFields(mapping)
			}
		}
		name := property.OriginalName
		if name == "" {
			name = property.Name
		}
		targetName := name
		target := property
		if property.OriginalType == "alias" {
			if path, _ := property.Attributes["path"].(string); path != "" {
				targetName = path
			}
			if resolved := exactMatchProperty(name, res.SchemaDefinition); resolved != nil {
				target = resolved
			}
		}
		nativeType, attributes := target.OriginalType, target.Attributes
		if field, exists := mapping[targetName]; exists {
			nativeType, attributes = field.Type, field.Attributes
		}
		// 别名目标缺失时，无法用默认格式解释结果中的数字。
		if nativeType == "alias" || res.Category == interfaces.ResourceCategoryIndex && nativeType != "" &&
			nativeType != "date" && nativeType != "date_nanos" {
			continue
		}
		format, _ := attributes["format"].(string)
		formats[name] = format
		formats[targetName] = format
	}
	return formats
}

func isIndexCalendarField(fieldType string) bool {
	return fieldType == interfaces.DataType_Datetime || fieldType == interfaces.DataType_Timestamp
}

func formatIndexCalendarSource(source map[string]any, formats map[string]string) error {
	for name, format := range formats {
		object, key := indexCalendarSourceField(source, name)
		formatted, err := formatIndexCalendarField(object[key], format)
		if err != nil {
			return fmt.Errorf("format date-time result field %q: %w", name, err)
		}
		if formatted != "" {
			object[key] = formatted
		}
	}
	return nil
}

// indexCalendarSourceField 定位明确的源字段，避开数组和歧义路径。
func indexCalendarSourceField(source map[string]any, path string) (map[string]any, string) {
	_, direct := source[path]
	var parent map[string]any
	var remainder string
	for split := strings.LastIndexByte(path, '.'); split > 0; split = strings.LastIndexByte(path[:split], '.') {
		child, exists := source[path[:split]]
		if !exists {
			continue
		}
		if direct || parent != nil {
			return nil, ""
		}
		parent, _ = child.(map[string]any)
		if parent == nil {
			return nil, ""
		}
		remainder = path[split+1:]
	}
	if parent != nil {
		return indexCalendarSourceField(parent, remainder)
	}
	return source, path
}

var (
	indexOptionalDate = regexp.MustCompile(`^[0-9]{4}(?:-[0-9]{2}(?:-[0-9]{2})?)?(?:T[0-9]{2}:[0-9]{2}(?::[0-9]{2}(?:\.[0-9]{1,9})?)?(?:Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])?)?$`)
	indexCustomDate   = regexp.MustCompile(`^(?:yyyy|uuuu)(?:-MM-dd|/MM/dd|MMdd)(?:(?: |'T')HH:mm:ss(?:\.S{1,9})?(?:XXX|XX|Z)?)?$`)
	indexDateLayout   = strings.NewReplacer("yyyy", "2006", "uuuu", "2006", "MM", "01", "dd", "02", "'T'", "T",
		"HH", "15", "mm", "04", "ss", "05", "S", "0", "XXX", "Z07:00", "XX", "Z0700", "Z", "-0700")
)

func formatIndexCalendarField(value any, formats string) (string, error) {
	var text string
	switch item := value.(type) {
	case string:
		text = item
	case json.Number:
		text = item.String()
	default:
		return "", nil
	}
	if formats == "" {
		formats = "strict_date_optional_time||epoch_millis"
	}
	for format := range strings.SplitSeq(formats, "||") {
		instant, valid, supported := parseIndexSourceDate(text, format)
		if !supported {
			// 不跨过未知格式猜测后续格式，避免把数字日期当成 epoch。
			return "", nil
		}
		if !valid {
			continue
		}
		formatted, err := common.FormatCalendarResult(instant, false)
		if _, ok := errors.AsType[*interfaces.ServerTimeZoneError](err); ok {
			return "", err
		}
		return formatted, nil
	}
	return "", nil
}

func parseIndexSourceDate(text, format string) (time.Time, bool, bool) {
	var layout string
	switch strings.TrimPrefix(format, "strict_") {
	case "epoch_millis", "epoch_second":
		value, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return time.Time{}, false, true
		}
		if format == "epoch_second" {
			return time.Unix(value, 0), true, true
		}
		return time.UnixMilli(value), true, true
	case "date_optional_time", "date_optional_time_nanos":
		if !indexOptionalDate.MatchString(text) {
			return time.Time{}, false, true
		}
		return parseIndexOptionalDate(text)
	case "date", "year_month_day":
		layout = time.DateOnly
	case "basic_date":
		layout = "20060102"
	case "date_time":
		layout = "2006-01-02T15:04:05.000Z07:00"
	case "date_time_no_millis":
		layout = time.RFC3339
	default:
		if !indexCustomDate.MatchString(format) {
			return time.Time{}, false, false
		}
		layout = indexDateLayout.Replace(format)
	}
	instant, err := time.Parse(layout, text)
	if err != nil {
		return time.Time{}, false, true
	}
	rendered := instant.Format(layout)
	if rendered == text {
		return instant, true, true
	}
	// Go 会把零偏移写成 Z 或正零，其他部分仍按映射格式校验。
	_, offset := instant.Zone()
	return instant, offset == 0 && trimIndexZeroOffset(rendered) == trimIndexZeroOffset(text), true
}

func trimIndexZeroOffset(text string) string {
	for _, suffix := range []string{"Z", "+00:00", "-00:00", "+0000", "-0000"} {
		if clock, ok := strings.CutSuffix(text, suffix); ok {
			return clock
		}
	}
	return text
}

func parseIndexOptionalDate(text string) (time.Time, bool, bool) {
	var layout string
	switch len(text) {
	case 4:
		layout = "2006"
	case 7:
		layout = "2006-01"
	case len(time.DateOnly):
		layout = time.DateOnly
	default:
		const minuteLayout = "2006-01-02T15:04"
		layout = minuteLayout
		clockEnd := len(text)
		if zone := strings.IndexAny(text[len(time.DateOnly):], "Z+-"); zone >= 0 {
			clockEnd = len(time.DateOnly) + zone
		}
		if clockEnd > len(minuteLayout) {
			layout += ":05"
		}
		if clockEnd < len(text) {
			layout += "Z07:00"
		}
	}
	// 索引使用 UTC 解释没有偏移的日期值。
	instant, err := time.Parse(layout, text)
	return instant, err == nil, true
}

func parseIndexResultEpoch(text string) (time.Time, bool) {
	if millis, err := strconv.ParseInt(text, 10, 64); err == nil {
		return time.UnixMilli(millis), true
	}
	// OpenSearch 的日期聚合结果可能包含小数毫秒或科学计数法。
	millis, err := decimal.NewFromString(text)
	if err != nil || millis.Exponent() < -64 || millis.Exponent() > 18 {
		return time.Time{}, false
	}
	whole := millis.BigInt()
	if !whole.IsInt64() {
		return time.Time{}, false
	}
	fraction := millis.Sub(decimal.NewFromBigInt(whole, 0)).Shift(6).IntPart()
	return time.UnixMilli(whole.Int64()).Add(time.Duration(fraction)), true
}
