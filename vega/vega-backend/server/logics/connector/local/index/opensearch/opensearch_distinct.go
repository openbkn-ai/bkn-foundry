// Copyright openbkn.ai. All rights reserved.
// Licensed under the OpenBKN License. See LICENSE in the repository root for details.

package opensearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
	osclient "github.com/opensearch-project/opensearch-go/v5"
	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
)

const (
	exactDistinctPageSize    = 1000
	aggregationResponseBytes = 8 << 20
	exactDistinctGroupBytes  = 16 << 20
	exactDistinctTimeout     = 30 * time.Second
)

// 每个进程最多同时持有四个分组或精确去重扫描；等待也计入整次查询的时间预算。
var aggregationSlots = make(chan struct{}, 4)

type exactDistinctGroup struct {
	row       map[string]any
	count     int64
	documents int64
}

// executeExactDistinct 在同一个 PIT 上枚举唯一组合。只保存每组计数，不累积全部唯一值。
func (c *OpenSearchConnector) executeExactDistinct(ctx context.Context, indexName string, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, fields map[string]interfaces.IndexFieldMeta) (*interfaces.ResourceDataQueryResult, error) {
	timeout := exactDistinctTimeout
	if params.Timeout > 0 && params.Timeout < timeout {
		timeout = params.Timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	select {
	case aggregationSlots <- struct{}{}:
		defer func() { <-aggregationSlots }()
	case <-ctx.Done():
		return nil, interfaces.NewQueryExecutionBudgetError("exact_distinct_time", ctx.Err())
	}

	alias := params.AggregateOutputAlias()
	field, err := c.exactMatchPublicName(params.Aggregation.Property, resource.SchemaDefinition)
	if err != nil {
		return nil, err
	}
	sources := make([]any, 0, len(params.GroupBy)+1)
	groupFields := make(map[string]bool, len(params.GroupBy))
	for i, group := range params.GroupBy {
		name := group.OutputName()
		if groupFields[name] {
			return nil, interfaces.NewConditionBuildError("duplicate group_by field %q", name)
		}
		if name == alias {
			return nil, interfaces.NewConditionBuildError("aggregate alias must not shadow a group_by field")
		}
		source, err := c.compositeGroupSource(i, group, resource)
		if err != nil {
			return nil, err
		}
		groupFields[name] = true
		sources = append(sources, source)
	}

	// missing_bucket 保留只有空值的组；空值桶自身不增加 DISTINCT 计数。
	sources = append(sources, map[string]any{
		"value": map[string]any{
			"terms": map[string]any{
				"field":          field,
				"missing_bucket": true,
			},
		},
	})
	var havingParams map[string]any
	if params.Having != nil {
		selector, err := c.buildHavingBucketSelector(params.Having, alias, nil)
		if err != nil {
			return nil, err
		}
		havingParams = selector["bucket_selector"].(map[string]any)["script"].(map[string]any)["params"].(map[string]any)
	}
	filter := any(map[string]any{"match_all": map[string]any{}})
	if params.ActualFilterCond != nil {
		filter, err = c.ConvertFilterCondition(params.ActualFilterCond, resource.SchemaDefinition, fields)
		if err != nil {
			return nil, err
		}
	}
	if err := validateExactDistinctQuery(resource, params); err != nil {
		return nil, err
	}
	if err := validateAggregateSortFields(params.Sort, groupFields, alias); err != nil {
		return nil, err
	}
	pit, err := c.openAggregationPIT(ctx, indexName, "exact_distinct")
	if err != nil {
		return nil, err
	}
	defer func() { c.closeAggregationPIT(ctx, pit, "exact_distinct") }()
	groups := make(map[string]*exactDistinctGroup)
	groupBytes := 0
	if len(params.GroupBy) == 0 {
		groups["[]"] = &exactDistinctGroup{row: map[string]any{}}
	}
	// HAVING count(*) 的分组文档数必须独立于待去重字段的多值数量。
	phases := []bool{false}
	if params.Having != nil && params.Having.Field == "count(*)" && len(params.GroupBy) > 0 {
		phases = []bool{true, false}
	}
	var total *int64
	requireTotal := params.Having != nil && params.Having.Field == "count(*)" && len(params.GroupBy) == 0
	for _, documentsOnly := range phases {
		pageSources := sources
		if documentsOnly {
			pageSources = sources[:len(sources)-1]
		}
		var after map[string]any
		for {
			if err := ctx.Err(); err != nil {
				return nil, interfaces.NewQueryExecutionBudgetError("exact_distinct_time", err)
			}
			composite := map[string]any{"size": exactDistinctPageSize, "sources": pageSources}
			if after != nil {
				composite["after"] = after
			}
			needTotal := after == nil && (params.NeedTotal || requireTotal)
			body := map[string]any{
				"size":             0,
				"query":            filter,
				"timeout":          "30s",
				"track_total_hits": needTotal,
				"pit": map[string]any{
					"id":         pit.String(),
					"keep_alive": "1m",
				},
				"aggs": map[string]any{
					"__distinct": map[string]any{
						"composite": composite,
					},
				},
			}
			response, err := c.aggregationSearch(ctx, body, "exact_distinct")
			if response != nil && response.PITID != nil && response.PITID.IsSet() {
				pit = *response.PITID
			}
			if err != nil {
				return nil, err
			}
			if needTotal {
				if counted := exactHitTotal(response.Hits); counted != nil {
					total = counted
				} else if requireTotal {
					return nil, fmt.Errorf("exact distinct search is missing an exact document count for HAVING")
				}
			}
			aggs, err := searchAggregations(response)
			if err != nil {
				return nil, err
			}
			agg, _ := aggs["__distinct"].(map[string]any)
			buckets, ok := agg["buckets"].([]any)
			if !ok {
				return nil, fmt.Errorf("exact distinct search is missing composite buckets")
			}
			if len(buckets) == 0 {
				break
			}
			for _, bucket := range buckets {
				item, _ := bucket.(map[string]any)
				key, ok := item["key"].(map[string]any)
				if !ok {
					return nil, fmt.Errorf("exact distinct search returned an invalid bucket key")
				}
				value, exists := key["value"]
				if !documentsOnly && !exists {
					return nil, fmt.Errorf("exact distinct bucket is missing its value")
				}
				groupKey := make([]any, len(params.GroupBy))
				for i := range params.GroupBy {
					groupKey[i], exists = key[strconv.Itoa(i)]
					if !exists {
						return nil, fmt.Errorf("exact distinct bucket is missing its group key")
					}
				}
				encoded, err := jsoncodec.Marshal(groupKey)
				if err != nil {
					return nil, err
				}
				group := groups[string(encoded)]
				if group == nil {
					groupBytes += 2*len(encoded) + 512 + 128*len(groupKey)
					if groupBytes > exactDistinctGroupBytes {
						return nil, interfaces.NewQueryExecutionBudgetError("exact_distinct_group_memory", nil)
					}
					group = &exactDistinctGroup{row: make(map[string]any, len(groupKey)+1)}
					for i, cfg := range params.GroupBy {
						// 解码器的字符串可能引用整页响应；只保留独立的分组键。
						value := groupKey[i]
						switch key := value.(type) {
						case string:
							value = strings.Clone(key)
						case json.Number:
							value = json.Number(strings.Clone(string(key)))
						}
						group.row[cfg.OutputName()] = value
					}
					groups[string(encoded)] = group
				}
				if !documentsOnly && value != nil {
					if group.count == math.MaxInt64 {
						return nil, fmt.Errorf("exact distinct count overflow")
					}
					group.count++
				}
				documents, valid := openSearchInt64(item["doc_count"])
				if !valid || documents < 0 {
					return nil, fmt.Errorf("exact distinct bucket returned an invalid document count")
				}
				if documentsOnly {
					group.documents = documents
				}
			}
			next, ok := agg["after_key"].(map[string]any)
			if !ok || len(next) == 0 {
				return nil, fmt.Errorf("exact distinct search is missing its continuation key")
			}
			if len(next) != len(pageSources) {
				return nil, fmt.Errorf("exact distinct continuation has invalid keys")
			}
			if after != nil {
				comparison := 0
				for i := 0; i < len(pageSources); i++ {
					name := strconv.Itoa(i)
					if i == len(params.GroupBy) {
						name = "value"
					}
					if _, exists := next[name]; !exists {
						return nil, fmt.Errorf("exact distinct continuation is missing a key")
					}
					comparison = compareAggregationValues(after[name], next[name])
					if comparison != 0 {
						break
					}
				}
				if comparison >= 0 {
					return nil, fmt.Errorf("exact distinct continuation did not advance")
				}
			}
			after = next
		}
	}
	rows := make([]map[string]any, 0, len(groups))
	for _, group := range groups {
		if params.Having != nil {
			value := group.count
			if params.Having.Field == "count(*)" {
				value = group.documents
				if requireTotal {
					value = *total
				}
			}
			if !matchesAggregationHaving(value, params.Having.Operation, havingParams) {
				continue
			}
		}
		group.row[alias] = group.count
		rows = append(rows, group.row)
	}
	sort.Slice(rows, func(i, j int) bool {
		for _, field := range params.Sort {
			name := field.Field
			if name == "__value" {
				name = alias
			}
			comparison := compareAggregationValues(rows[i][name], rows[j][name])
			if comparison != 0 {
				if strings.EqualFold(field.Direction, "desc") {
					return comparison > 0
				}
				return comparison < 0
			}
		}
		for _, group := range params.GroupBy {
			name := group.OutputName()
			if comparison := compareAggregationValues(rows[i][name], rows[j][name]); comparison != 0 {
				return comparison < 0
			}
		}
		return false
	})
	offset := min(max(params.Paging.Offset, 0), len(rows))
	rows = rows[offset:]
	if params.Paging.Limit > 0 && len(rows) > params.Paging.Limit {
		rows = rows[:params.Paging.Limit]
	}
	if err := ctx.Err(); err != nil {
		return nil, interfaces.NewQueryExecutionBudgetError("exact_distinct_time", err)
	}
	return &interfaces.ResourceDataQueryResult{
		Entries:    rows,
		TotalCount: total,
		IsSorted:   len(params.GroupBy) > 0 && len(params.Sort) > 0,
	}, nil
}

func (c *OpenSearchConnector) openAggregationPIT(ctx context.Context, indexName, budget string) (opensearchapi.PITID, error) {
	req := opensearchapi.CreatePITReq{Indices: []string{indexName}, Params: &opensearchapi.CreatePITParams{
		KeepAlive: time.Minute, AllowPartialPITCreation: new(false),
	}}
	body, err := c.aggregationRequest(ctx, http.MethodPost, req, budget)
	if err != nil {
		return opensearchapi.PITID{}, err
	}
	var opened opensearchapi.CreatePITResp
	if err := jsoncodec.Unmarshal(body, &opened); err != nil || !opened.PITID.IsSet() {
		return opensearchapi.PITID{}, errors.New("aggregation PIT response is missing a valid id")
	}
	shards := opened.Shards
	if shards.Failed != 0 || shards.Total < 0 || shards.Total != shards.Successful {
		c.closeAggregationPIT(ctx, opened.PITID, budget)
		return opensearchapi.PITID{}, errors.New("aggregation did not complete on all shards")
	}
	return opened.PITID, nil
}

func (c *OpenSearchConnector) closeAggregationPIT(ctx context.Context, pit opensearchapi.PITID, budget string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	req := opensearchapi.DeletePITReq{Body: &opensearchapi.DeletePITBody{PITID: []opensearchapi.PITID{pit}}}
	if _, err := c.aggregationRequest(ctx, http.MethodDelete, req, budget); err != nil {
		logger.Warnf("Failed to close %s PIT: %v", budget, err)
	}
}

func (c *OpenSearchConnector) aggregationSearch(ctx context.Context, query map[string]any, budget string) (*opensearchapi.SearchResp, error) {
	encoded, err := jsoncodec.Marshal(query)
	if err != nil {
		return nil, err
	}
	req := opensearchapi.SearchReq{BodyReader: bytes.NewReader(encoded), Params: &opensearchapi.SearchParams{AllowPartialSearchResults: new(false)}}
	body, err := c.aggregationRequest(ctx, http.MethodPost, req, budget)
	if err != nil {
		return nil, err
	}
	var result opensearchapi.SearchResp
	if err := jsoncodec.Unmarshal(body, &result); err != nil {
		return nil, errors.New("decode aggregation response failed")
	}
	err = validateSearchResponse(&result, query, false)
	if errors.Is(err, errSearchTimedOut) {
		err = interfaces.NewQueryExecutionBudgetError("aggregation_time", nil)
	}
	// The caller also needs the latest PIT ID when the search is incomplete.
	return &result, err
}

// Stream the SDK request to enforce the per-page limit before buffering and decoding.
func (c *OpenSearchConnector) aggregationRequest(ctx context.Context, method string, req osclient.Request, budget string) ([]byte, error) {
	request, err := req.GetRequest(method)
	if err != nil {
		return nil, err
	}
	response, err := c.client.Client.Stream(request.WithContext(ctx))
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, interfaces.NewQueryExecutionBudgetError(budget+"_time", ctx.Err())
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("aggregation request failed")
	}
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode >= 300 {
		err := fmt.Errorf("aggregation request returned HTTP %d", response.StatusCode)
		if _, creatingPIT := req.(opensearchapi.CreatePITReq); creatingPIT {
			switch response.StatusCode {
			case http.StatusBadRequest, http.StatusNotFound:
				if budget == "exact_distinct" {
					return nil, interfaces.NewConditionBuildError("source cannot guarantee exact distinct counts; set allow_approximate=true to permit approximation")
				}
				return nil, interfaces.NewConditionBuildError("source does not support snapshot group aggregation")
			case http.StatusUnauthorized, http.StatusForbidden:
				return nil, interfaces.NewSourceReadForbiddenError(err)
			}
		}
		return nil, err
	}
	encoded, err := io.ReadAll(io.LimitReader(response.Body, aggregationResponseBytes+1))
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, interfaces.NewQueryExecutionBudgetError(budget+"_time", ctx.Err())
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("read aggregation response failed")
	}
	if len(encoded) > aggregationResponseBytes {
		return nil, interfaces.NewQueryExecutionBudgetError(budget+"_response_memory", nil)
	}
	return encoded, nil
}

func compareAggregationValues(left, right any) int {
	if left == nil {
		if right == nil {
			return 0
		}
		return -1
	}
	if right == nil {
		return 1
	}
	if _, ok := left.(string); !ok {
		a, aOK := new(big.Rat).SetString(fmt.Sprint(left))
		b, bOK := new(big.Rat).SetString(fmt.Sprint(right))
		if aOK && bOK {
			return a.Cmp(b)
		}
	}
	return strings.Compare(fmt.Sprint(left), fmt.Sprint(right))
}

func matchesAggregationHaving(value any, operation string, params map[string]any) bool {
	if value == nil {
		return false
	}
	compare := func(other any) int { return compareAggregationValues(value, other) }
	switch operation {
	case "==":
		return compare(params["value"]) == 0
	case "!=":
		return compare(params["value"]) != 0
	case ">":
		return compare(params["value"]) > 0
	case ">=":
		return compare(params["value"]) >= 0
	case "<":
		return compare(params["value"]) < 0
	case "<=":
		return compare(params["value"]) <= 0
	case "range", "out_range":
		inside := compare(params["lower"]) >= 0 && compare(params["upper"]) <= 0
		return inside == (operation == "range")
	case "in", "not_in":
		for _, candidate := range params["values"].([]any) {
			if compare(candidate) == 0 {
				return operation == "in"
			}
		}
		return operation == "not_in"
	}
	return false
}

// validateExactDistinctQuery 查找聚合和分组字段，检查逻辑类型后按资源类别分派。
func validateExactDistinctQuery(resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) error {
	fields := []string{params.Aggregation.Property}
	for _, group := range params.GroupBy {
		fields = append(fields, group.Property)
	}
	for i, name := range fields {
		publicProperty := findPropertyByName(name, resource.SchemaDefinition)
		if publicProperty == nil {
			return interfaces.NewConditionBuildError("field %q not found in schema", name)
		}
		property := exactMatchProperty(publicProperty.OriginalName, resource.SchemaDefinition)
		scalar := interfaces.DataType_IsNumber(property.Type) || interfaces.DataType_IsString(property.Type) ||
			interfaces.DataType_IsDate(property.Type) || property.Type == interfaces.DataType_Boolean
		if !scalar {
			return interfaces.NewConditionBuildError("cannot guarantee exact count_distinct for field %q with its declared type", name)
		}
		// The distinct value itself must remain exact even when grouping by calendar interval.
		calendarGroup := i > 0 && params.GroupBy[i-1].CalendarInterval != ""
		var err error
		switch resource.Category {
		case interfaces.ResourceCategoryTable, interfaces.ResourceCategoryDataset,
			interfaces.ResourceCategoryAPI, interfaces.ResourceCategoryLogicalView:
			if property.OriginalType == index.DateNanosType && !calendarGroup {
				return exactDateNanosDistinctError(name)
			}
			err = validateManagedExactDistinctField(name, property)
		case interfaces.ResourceCategoryIndex:
			err = validateIndexExactDistinctField(name, property, resource.SchemaDefinition, calendarGroup)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// validateManagedExactDistinctField 按托管 schema 契约拒绝带有 ignore_above 的 keyword 特征。
func validateManagedExactDistinctField(field string, property *interfaces.Property) error {
	for _, feature := range property.Features {
		if feature.FeatureType == interfaces.PropertyFeatureType_Keyword {
			return interfaces.NewConditionBuildError("cannot guarantee exact count_distinct for field %q: ignore_above may omit values from the index; query the source or allow approximation", field)
		}
	}
	return nil
}

// validateIndexExactDistinctField 检查外部 index 的字段配置和父级结构。
func validateIndexExactDistinctField(field string, property *interfaces.Property, schema []*interfaces.Property, calendarGroup bool) error {
	if property.OriginalType == index.DateNanosType && !calendarGroup {
		return exactDateNanosDistinctError(field)
	}
	if property.OriginalType == "alias" {
		return interfaces.NewConditionBuildError("cannot guarantee exact count_distinct for field %q with its declared type", field)
	}
	config := property.Attributes
	if property.Type == interfaces.DataType_Text {
		for _, feature := range property.Features {
			if feature.FeatureType == interfaces.PropertyFeatureType_Keyword {
				config = feature.Config
				break
			}
		}
	}
	if config["ignore_above"] != nil {
		return interfaces.NewConditionBuildError("cannot guarantee exact count_distinct for field %q: ignore_above may omit values from the index; query the source or allow approximation", field)
	}
	normalizer, _ := config["normalizer"].(string)
	if config["ignore_malformed"] == true || config["null_value"] != nil || normalizer != "" && normalizer != "default" {
		return interfaces.NewConditionBuildError("cannot guarantee exact count_distinct for field %q with its declared configuration; query the source or allow approximation", field)
	}
	for _, parent := range schema {
		if parent != nil && (parent.OriginalType == "nested" || parent.Attributes["enabled"] == false) &&
			strings.HasPrefix(property.OriginalName, parent.OriginalName+".") {
			return interfaces.NewConditionBuildError("cannot guarantee exact count_distinct for field %q under its parent configuration", field)
		}
	}
	return nil
}

func exactDateNanosDistinctError(field string) error {
	return interfaces.NewConditionBuildError("cannot guarantee exact count_distinct for field %q: date_nanos aggregation uses millisecond precision; query the source or allow approximation", field)
}
