// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package opensearch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
)

var _ index.IndexSessionSnapshot = (*openSearchPointInTime)(nil)

type openSearchPointInTime struct {
	conn           *OpenSearchConnector
	pitID          opensearchapi.PITID
	indexName      string
	keepAlive      string
	query          map[string]any
	res            *interfaces.Resource
	outputFields   []string
	rawFieldTypes  map[string]string
	dateProperties map[string]*interfaces.Property
}

func (c *OpenSearchConnector) OpenIndexRead(ctx context.Context, indexName string, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, keepAlive time.Duration) (interfaces.QueryPageSession, error) {
	if params.Aggregation != nil || len(params.GroupBy) > 0 || params.Having != nil {
		return nil, interfaces.NewConditionBuildError("cursor paging does not support index aggregation queries")
	}
	fields, err := filterFieldMetadata(resource, params)
	if err != nil {
		return nil, err
	}
	if err := c.validateStoredFilterCondition(resource, params, fields); err != nil {
		return nil, err
	}
	query, err := c.buildDocumentQuery(resource, params, fields)
	if err != nil {
		return nil, err
	}
	snapshot := &openSearchPointInTime{
		conn:      c,
		indexName: indexName,
		res:       resource,
		query:     query,
	}
	if params != nil {
		snapshot.outputFields = slices.Clone(params.OutputFields)
	}
	snapshot.dateProperties = IndexCalendarProperties(resource, snapshot.outputFields)
	return snapshot.open(ctx, keepAlive)
}

func (c *OpenSearchConnector) OpenRawIndexRead(ctx context.Context, resource *interfaces.Resource,
	query map[string]any, keepAlive time.Duration) (interfaces.QueryPageSession, error) {
	for _, option := range []string{"pit", "terminate_after"} {
		if _, supplied := query[option]; supplied {
			return nil, interfaces.NewConditionBuildError("%s is managed by cursor paging", option)
		}
	}
	if plan, err := compileRawAggregationPlan(query, nil); err != nil {
		return nil, err
	} else if plan != nil {
		return nil, interfaces.NewConditionBuildError("cursor paging does not support index aggregation queries")
	}
	if resource == nil {
		return nil, interfaces.NewConditionBuildError("DSL queries require a Resource source index")
	}
	snapshot := &openSearchPointInTime{
		conn:           c,
		indexName:      resource.SourceIdentifier,
		query:          query,
		rawFieldTypes:  rawQueryFieldTypes(resource),
		dateProperties: IndexCalendarProperties(resource, nil),
	}
	return snapshot.open(ctx, keepAlive)
}

func (s *openSearchPointInTime) open(ctx context.Context, keepAlive time.Duration) (interfaces.QueryPageSession, error) {
	if strings.TrimSpace(s.indexName) == "" || s.indexName == "_all" || strings.ContainsAny(s.indexName, "*,?/") {
		return nil, interfaces.NewConditionBuildError("cursor paging requires a specific index or alias")
	}
	if s.query["sort"] == nil || keepAlive <= 0 {
		return nil, interfaces.NewConditionBuildError("index cursor requires a sort and positive keep-alive")
	}
	if err := s.conn.Connect(ctx); err != nil {
		return nil, err
	}
	if err := s.prepareDocumentSort(ctx); err != nil {
		return nil, err
	}
	lease := strconv.FormatInt(keepAlive.Milliseconds(), 10) + "ms"
	opened, err := s.conn.client.PIT.Create(ctx, &opensearchapi.CreatePITReq{
		Indices: []string{s.indexName},
		Params:  &opensearchapi.CreatePITParams{KeepAlive: keepAlive, AllowPartialPITCreation: new(false)},
	})
	if resp := opened.Inspect().Response; resp != nil && resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("open index snapshot: HTTP %d", resp.StatusCode)
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
			return nil, interfaces.NewSourceReadForbiddenError(err)
		}
		return nil, err
	}
	if err != nil && !opened.PITID.IsSet() {
		return nil, fmt.Errorf("open index snapshot: %w", err)
	}
	if !opened.PITID.IsSet() {
		return nil, errors.New("index snapshot response has no PIT ID")
	}
	s.pitID = opened.PITID
	s.keepAlive = lease
	s.query = maps.Clone(s.query)
	delete(s.query, "search_after")
	if opened.Shards.Failed != 0 || err != nil {
		return nil, errors.Join(errors.New("incomplete index snapshot"), s.Close())
	}
	offset, _ := openSearchInt64(s.query["from"])
	checkPageSize := s.rawFieldTypes == nil
	return index.NewIndexReadSession(s, offset, s.query["track_total_hits"] == true, checkPageSize), nil
}

func (s *openSearchPointInTime) prepareDocumentSort(ctx context.Context) error {
	if s.res == nil {
		return nil
	}
	sorts, _ := s.query["sort"].([]map[string]any)
	switch s.res.Category {
	case interfaces.ResourceCategoryTable, interfaces.ResourceCategoryDataset:
		if len(sorts) != 1 {
			return nil
		}
		for field := range sorts[0] {
			property := findPropertyByName(field, s.res.SchemaDefinition)
			if property == nil || !interfaces.DataType_HasDatePart(property.Type) {
				continue
			}
			if err := s.requireDocumentIDSort(ctx); err != nil {
				return err
			}
			// A unique tiebreaker preserves equal timestamps and avoids the single-sort
			// approximation that reparses numeric search_after values as date strings.
			s.query["sort"] = append(sorts, map[string]any{
				interfaces.FieldID: map[string]any{"order": interfaces.ASC_DIRECTION},
			})
			break
		}
	case interfaces.ResourceCategoryAPI, interfaces.ResourceCategoryLogicalView:
		if slices.ContainsFunc(sorts, func(sort map[string]any) bool {
			_, sorted := sort[interfaces.FieldID]
			return sorted
		}) {
			return s.requireDocumentIDSort(ctx)
		}
	}
	return nil
}

func (s *openSearchPointInTime) requireDocumentIDSort(ctx context.Context) error {
	caps, err := s.conn.client.FieldCaps(ctx, &opensearchapi.FieldCapsReq{
		Indices: []string{s.indexName},
		Params:  &opensearchapi.FieldCapsParams{Fields: []string{interfaces.FieldID}},
	})
	if err != nil {
		if resp := caps.Inspect().Response; resp != nil {
			switch resp.StatusCode {
			case http.StatusForbidden:
				// Field capabilities requires a separate permission from PIT search.
				return nil
			case http.StatusUnauthorized:
				return interfaces.NewSourceReadForbiddenError(err)
			}
		}
		return fmt.Errorf("read index document ID capabilities: %w", err)
	}
	// OpenSearch reports _id as aggregatable when its fielddata can serve both sorting and aggregation.
	if !caps.Fields[interfaces.FieldID][interfaces.FieldID].Aggregatable {
		return interfaces.NewConditionBuildError("document ID sorting is unavailable; use a different unique sort key")
	}
	return nil
}

func (s *openSearchPointInTime) SearchPage(ctx context.Context, limit int, after []any, trackTotal bool) (*interfaces.QueryPage, []any, error) {
	query := maps.Clone(s.query)
	query["pit"] = map[string]string{"id": s.pitID.String(), "keep_alive": s.keepAlive}
	query["size"] = limit
	query["track_total_hits"] = trackTotal
	if limit == 0 || len(after) > 0 {
		delete(query, "from")
	}
	if len(after) > 0 {
		query["search_after"] = after
	}
	if s.rawFieldTypes != nil {
		result, err := s.conn.executeRawQuery(ctx, s.indexName, query, s.rawFieldTypes, s.dateProperties, true, nil)
		if err != nil {
			return nil, nil, err
		}
		page := &interfaces.QueryPage{Entries: result.Entries, Columns: result.Columns, TotalCount: result.TotalCount}
		return page, result.SearchAfter, nil
	}
	result, err := s.conn.executeDocumentQuery(ctx, s.indexName, s.res, query, s.outputFields, s.dateProperties, true)
	if err != nil {
		return nil, nil, err
	}
	page := &interfaces.QueryPage{
		Entries:    result.Entries,
		TotalCount: result.TotalCount,
	}
	return page, result.SearchAfter, nil
}

func (s *openSearchPointInTime) Close() error {
	req := opensearchapi.DeletePITReq{Body: &opensearchapi.DeletePITBody{PITID: []opensearchapi.PITID{s.pitID}}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := s.conn.client.PIT.Delete(ctx, &req)
	if err != nil {
		if resp := result.Inspect().Response; resp != nil {
			if resp.StatusCode == http.StatusNotFound {
				return nil
			}
			if _, partial := errors.AsType[*opensearchapi.PartialPITDeleteError](err); !partial {
				return fmt.Errorf("close index snapshot: HTTP %d", resp.StatusCode)
			}
		}
		return fmt.Errorf("close index snapshot: %w", err)
	}
	if len(result.PITs) != 1 || !result.PITs[0].Successful {
		return errors.New("index snapshot could not be closed")
	}
	return nil
}
