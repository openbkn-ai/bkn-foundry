// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package opensearch

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	opensearchclient "github.com/opensearch-project/opensearch-go/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func TestOpenSearchIndexReadSessionDocumentIDSort(t *testing.T) {
	for _, test := range []struct {
		name               string
		fieldType          string
		category           string
		sortable           bool
		capsStatus         int
		denyPIT            bool
		explicitDocumentID bool
		sortValues         []any
	}{
		{name: "document ID is sortable", sortable: true, capsStatus: http.StatusOK},
		{name: "document ID fielddata is disabled", capsStatus: http.StatusOK},
		{name: "field caps permission is denied", capsStatus: http.StatusForbidden},
		{name: "PIT permission is still required after field caps is denied", capsStatus: http.StatusForbidden, denyPIT: true},
		{name: "Table date cursor", category: interfaces.ResourceCategoryTable, fieldType: interfaces.DataType_Date, sortable: true, capsStatus: http.StatusOK},
		{name: "Table datetime cursor", category: interfaces.ResourceCategoryTable, fieldType: interfaces.DataType_Datetime, sortable: true, capsStatus: http.StatusOK},
		{name: "Table timestamp cursor", category: interfaces.ResourceCategoryTable, fieldType: interfaces.DataType_Timestamp, sortable: true, capsStatus: http.StatusOK},
		{name: "Table timestamp cursor without document ID fielddata", category: interfaces.ResourceCategoryTable, fieldType: interfaces.DataType_Timestamp, capsStatus: http.StatusOK},
		{name: "Table keyword cursor", category: interfaces.ResourceCategoryTable, fieldType: interfaces.DataType_String},
		{name: "Table long cursor", category: interfaces.ResourceCategoryTable, fieldType: interfaces.DataType_Integer},
		{name: "Dataset date cursor", category: interfaces.ResourceCategoryDataset, fieldType: interfaces.DataType_Date, sortable: true, capsStatus: http.StatusOK},
		{name: "Dataset datetime cursor", category: interfaces.ResourceCategoryDataset, fieldType: interfaces.DataType_Datetime, sortable: true, capsStatus: http.StatusOK},
		{
			name:       "Dataset timestamp cursor with adjacent nanoseconds and equal values",
			category:   interfaces.ResourceCategoryDataset,
			fieldType:  interfaces.DataType_Timestamp,
			sortable:   true,
			capsStatus: http.StatusOK,
			sortValues: []any{
				json.Number("1798200000123457002"),
				json.Number("1798200000123457001"),
				json.Number("1798200000123456001"),
				json.Number("1798200000123456001"),
			},
		},
		{name: "Dataset timestamp cursor without document ID fielddata", category: interfaces.ResourceCategoryDataset, fieldType: interfaces.DataType_Timestamp, capsStatus: http.StatusOK},
		{name: "Dataset timestamp cursor with explicit document ID sort", category: interfaces.ResourceCategoryDataset, fieldType: interfaces.DataType_Timestamp, explicitDocumentID: true},
		{name: "Dataset keyword cursor", category: interfaces.ResourceCategoryDataset, fieldType: interfaces.DataType_String},
		{name: "Dataset long cursor", category: interfaces.ResourceCategoryDataset, fieldType: interfaces.DataType_Integer},
		{name: "LogicalView timestamp cursor", category: interfaces.ResourceCategoryLogicalView, fieldType: interfaces.DataType_Timestamp, sortable: true, capsStatus: http.StatusOK, explicitDocumentID: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			const millis = "1798012800123"
			category := test.category
			fieldType := test.fieldType
			if category == "" {
				category = interfaces.ResourceCategoryAPI
				fieldType = interfaces.DataType_Timestamp
			}
			sortValues := test.sortValues
			if sortValues == nil {
				switch fieldType {
				case interfaces.DataType_String:
					sortValues = []any{"beta", "alpha"}
				case interfaces.DataType_Integer:
					sortValues = []any{json.Number("2"), json.Number("1")}
				default:
					sortValues = []any{json.Number(millis), json.Number(millis)}
				}
			}
			ids := make([]string, len(sortValues))
			withDocumentID := test.capsStatus != 0 || test.explicitDocumentID
			wantSort := []any{map[string]any{"recorded": map[string]any{"order": interfaces.DESC_DIRECTION}}}
			if withDocumentID {
				wantSort = append(wantSort, map[string]any{"_id": map[string]any{"order": interfaces.ASC_DIRECTION}})
			}
			pageSortValues := make([][]any, len(sortValues))
			for i, value := range sortValues {
				ids[i] = strconv.Itoa(i + 1)
				pageSortValues[i] = []any{value}
				if withDocumentID {
					pageSortValues[i] = append(pageSortValues[i], ids[i])
				}
			}
			var caps, pits, searches atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/events/_field_caps":
					caps.Add(1)
					assert.NotZero(t, test.capsStatus)
					assert.Equal(t, "_id", r.URL.Query().Get("fields"))
					if test.capsStatus == http.StatusForbidden {
						w.WriteHeader(test.capsStatus)
						_, _ = io.WriteString(w, `{"error":{"type":"security_exception","reason":"field caps permission denied"},"status":403}`)
						return
					}
					_, _ = fmt.Fprintf(w, `{"fields":{"_id":{"_id":{"aggregatable":%t}}}}`, test.sortable)
				case "/events/_search/point_in_time":
					pits.Add(1)
					if test.denyPIT {
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, `{"error":{"type":"security_exception","reason":"PIT permission denied"},"status":403}`)
						return
					}
					_, _ = io.WriteString(w, `{"pit_id":"snapshot","_shards":{"failed":0}}`)
				case "/_search":
					var query map[string]any
					if !assert.NoError(t, jsoncodec.UnmarshalDecode(jsontext.NewDecoder(r.Body), &query)) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					page := int(searches.Add(1)) - 1
					if !assert.Less(t, page, len(ids)) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					assert.Equal(t, wantSort, query["sort"])
					if page == 0 {
						assert.Equal(t, true, query["track_total_hits"])
						assert.NotContains(t, query, "search_after")
					} else {
						assert.Equal(t, false, query["track_total_hits"])
						assert.Equal(t, pageSortValues[page-1], query["search_after"])
					}
					sortJSON, err := json.Marshal(pageSortValues[page])
					if !assert.NoError(t, err) {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					_, _ = fmt.Fprintf(w, `{%s,"hits":{"total":{"value":%d,"relation":"eq"},"hits":[{"_id":%q,"_source":{},"sort":%s}]}}`, completeSearchMetadata, len(ids), ids[page], sortJSON)
				case "/_search/point_in_time":
					assert.Equal(t, http.MethodDelete, r.Method)
					_, _ = io.WriteString(w, `{"pits":[{"pit_id":"snapshot","successful":true}]}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			t.Cleanup(server.Close)
			client, err := newTestOpenSearchClient(t, opensearchclient.Config{Addresses: []string{server.URL}})
			require.NoError(t, err)
			connector := &OpenSearchConnector{client: client}
			resource := &interfaces.Resource{Category: category, SchemaDefinition: []*interfaces.Property{
				{Name: "recorded", OriginalName: "recorded", Type: fieldType},
			}}
			sort := []*interfaces.SortField{{Field: "recorded", Direction: interfaces.DESC_DIRECTION}}
			if category == interfaces.ResourceCategoryAPI || test.explicitDocumentID {
				sort = append(sort, &interfaces.SortField{Field: interfaces.FieldID, Direction: interfaces.ASC_DIRECTION})
			}
			params := &interfaces.ResourceDataQueryParams{Sort: sort, NeedTotal: fieldType == interfaces.DataType_Datetime}
			session, err := connector.OpenIndexRead(t.Context(), "events", resource, params, time.Minute)
			if category == interfaces.ResourceCategoryTable || (category == interfaces.ResourceCategoryDataset && !test.explicitDocumentID) {
				assert.Equal(t, []*interfaces.SortField{{Field: "recorded", Direction: interfaces.DESC_DIRECTION}}, params.Sort)
			}
			if test.capsStatus == http.StatusOK && !test.sortable {
				if session != nil {
					t.Cleanup(func() { assert.NoError(t, session.Close()) })
				}
				var conditionError *interfaces.ConditionBuildError
				require.ErrorAs(t, err, &conditionError)
				assert.ErrorContains(t, err, "document ID sorting is unavailable")
				assert.Nil(t, session)
				assert.Zero(t, pits.Load())
				assert.EqualValues(t, 1, caps.Load())
				return
			}
			if test.denyPIT {
				var forbidden *interfaces.SourceReadForbiddenError
				require.ErrorAs(t, err, &forbidden)
				assert.Nil(t, session)
				assert.Zero(t, searches.Load())
				assert.EqualValues(t, 1, caps.Load())
				assert.EqualValues(t, 1, pits.Load())
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, session.Close()) })
			for i, id := range ids {
				page, err := session.ReadPage(t.Context(), 1)
				require.NoError(t, err)
				require.Len(t, page.Entries, 1)
				assert.Equal(t, id, page.Entries[0][interfaces.FieldID])
				assert.Equal(t, i < len(ids)-1, page.HasMore)
				if params.NeedTotal {
					assert.Equal(t, new(int64(len(ids))), page.TotalCount)
				} else {
					assert.Nil(t, page.TotalCount)
				}
			}
			wantCaps := 0
			if test.capsStatus != 0 {
				wantCaps = 1
			}
			assert.EqualValues(t, wantCaps, caps.Load())
			assert.EqualValues(t, 1, pits.Load())
		})
	}
}

func TestOpenSearchIndexReadSession(t *testing.T) {
	for _, phase := range []string{
		"pages", "fixed date pages", "mapped alias pages", "literal source name pages", "raw pages", "raw count before first page", "raw source disabled", "expired", "partial search", "partial snapshot",
		"missing total", "inexact raw total", "missing source", "invalid source", "missing final sort",
		"raw missing hits", "raw null hits", "raw empty hits", "short before exact total", "terminated continuation",
	} {
		t.Run(phase, func(t *testing.T) {
			countFirst := phase == "raw count before first page"
			filter := map[string]any{"term": map[string]any{"status": "active"}}
			pageSize := 1
			switch phase {
			case "missing source", "invalid source", "missing final sort", "short before exact total":
				pageSize = 2
			}
			var searches, deletes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/events/_search/point_in_time":
					assert.Equal(t, "60000ms", r.URL.Query().Get("keep_alive"))
					assert.Equal(t, "false", r.URL.Query().Get("allow_partial_pit_creation"))
					if phase == "partial snapshot" {
						_, _ = io.WriteString(w, `{"pit_id":"snapshot","_shards":{"failed":1}}`)
					} else {
						_, _ = io.WriteString(w, `{"pit_id":"snapshot","_shards":{"failed":0}}`)
					}
				case r.URL.Path == "/_search":
					searchNumber := searches.Add(1)
					assert.Equal(t, "false", r.URL.Query().Get("allow_partial_search_results"))
					var body map[string]any
					if !assert.NoError(t, jsoncodec.UnmarshalDecode(jsontext.NewDecoder(r.Body), &body)) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					assert.Equal(t, map[string]any{"id": "snapshot", "keep_alive": "60000ms"}, body["pit"])
					assert.Equal(t, []any{map[string]any{"id": map[string]any{"order": "asc"}}}, body["sort"])
					if phase == "fixed date pages" {
						date := body["query"].(map[string]any)["range"].(map[string]any)["created"].(map[string]any)
						assert.Equal(t, "2026-10-18T20:00:00.123456789Z", date["gte"])
						assert.Equal(t, "2026-10-18T20:00:00.123456789Z", date["lte"])
					}
					if countFirst {
						assert.Equal(t, filter, body["query"])
						if searchNumber == 1 {
							assert.Equal(t, json.Number("0"), body["size"])
							assert.Equal(t, true, body["track_total_hits"])
							assert.NotContains(t, body, "from")
							assert.NotContains(t, body, "search_after")
							_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":6,"relation":"eq"},"hits":[]}}`)
							return
						}
						searchNumber--
					}
					assert.Equal(t, json.Number(strconv.Itoa(pageSize)), body["size"])
					switch {
					case phase == "mapped alias pages":
						assert.Equal(t, []any{"title_keyword_alias"}, body["fields"])
						assert.Equal(t, false, body["_source"])
						if searchNumber == 1 {
							assert.NotContains(t, body, "search_after")
							_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":6,"relation":"eq"},"hits":[{"_id":"5","fields":{"title_keyword_alias":["first"]},"sort":[5]}]}}`)
						} else {
							assert.Equal(t, []any{json.Number("5")}, body["search_after"])
							_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"hits":[{"_id":"6","fields":{"title_keyword_alias":["second"]},"sort":[6]}]}}`)
						}
					case phase == "literal source name pages":
						assert.Equal(t, []any{"price*"}, body["_source"])
						if searchNumber == 1 {
							assert.NotContains(t, body, "search_after")
							_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":6,"relation":"eq"},"hits":[{"_id":"5","_source":{"price*":"first","price_usd":"10"},"sort":[5]}]}}`)
						} else {
							assert.Equal(t, []any{json.Number("5")}, body["search_after"])
							_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"hits":[{"_id":"6","_source":{"price*":"second","price_usd":"20"},"sort":[6]}]}}`)
						}
					case phase == "expired":
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `{"error":"expired"}`)
					case phase == "partial search":
						_, _ = io.WriteString(w, `{"timed_out":true,"hits":{"hits":[]}}`)
					case phase == "missing total":
						_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"hits":[]}}`)
					case phase == "inexact raw total":
						_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":1,"relation":"gte"},"hits":[]}}`)
					case phase == "missing source":
						_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":7,"relation":"eq"},"hits":[{"_id":"5","_source":{},"sort":[5]},{"_id":"6","sort":[6]}]}}`)
					case phase == "invalid source":
						_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":7,"relation":"eq"},"hits":[{"_id":"5","_source":{},"sort":[5]},{"_id":"6","_source":[],"sort":[6]}]}}`)
					case phase == "missing final sort":
						_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":7,"relation":"eq"},"hits":[{"_id":"5","_source":{},"sort":[5]},{"_id":"6","_source":{}}]}}`)
					case phase == "short before exact total":
						_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":7,"relation":"eq"},"hits":[{"_id":"5","_source":{},"sort":[5]}]}}`)
					case phase == "raw missing hits":
						_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":7,"relation":"eq"}}}`)
					case phase == "raw null hits":
						_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":7,"relation":"eq"},"hits":null}}`)
					case phase == "raw empty hits":
						_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`)
					case phase == "raw source disabled":
						assert.Equal(t, false, body["_source"])
						_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":5,"relation":"eq"},"hits":[{"_id":"5","sort":[5]}]}}`)
					case searchNumber == 1:
						assert.Equal(t, !countFirst, body["track_total_hits"])
						assert.Equal(t, json.Number("4"), body["from"])
						assert.NotContains(t, body, "search_after")
						if countFirst {
							_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"hits":[{"_index":"events","_id":"5","_source":{},"sort":[9007199254740993]}]}}`)
							return
						}
						if phase == "fixed date pages" {
							_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":6,"relation":"eq"},"hits":[{"_id":"5","_source":{"created":"2026-10-18T20:00:00.123456789Z"},"sort":[9007199254740993]}]}}`)
							return
						}
						_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":6,"relation":"eq"},"hits":[{"_index":"events","_id":"5","_source":{},"sort":[9007199254740993]}]}}`)
					default:
						assert.Equal(t, false, body["track_total_hits"])
						assert.NotContains(t, body, "from")
						assert.Equal(t, []any{json.Number("9007199254740993")}, body["search_after"])
						if phase == "terminated continuation" {
							_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"terminated_early":true,"hits":{"hits":[{"_id":"6","_source":{},"sort":[9007199254740994]}]}}`)
							return
						}
						if phase == "fixed date pages" {
							_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"hits":[{"_id":"6","_source":{"created":"2026-10-18T20:00:00.123456789Z"},"sort":[9007199254740994]}]}}`)
							return
						}
						_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"hits":[{"_index":"events","_id":"6","_source":{"id":6},"sort":[9007199254740994]}]}}`)
					}
				case r.Method == http.MethodDelete && r.URL.Path == "/_search/point_in_time":
					deletes.Add(1)
					var body struct {
						IDs []string `json:"pit_id"`
					}
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					assert.Equal(t, []string{"snapshot"}, body.IDs)
					_, _ = io.WriteString(w, `{"pits":[{"pit_id":"snapshot","successful":true}]}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			t.Cleanup(server.Close)
			client, err := newTestOpenSearchClient(t, opensearchclient.Config{Addresses: []string{server.URL}})
			require.NoError(t, err)
			connector := &OpenSearchConnector{client: client}
			resource := &interfaces.Resource{SourceIdentifier: "events", SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer}}}
			var session interfaces.QueryPageSession
			switch phase {
			case "raw pages", "raw count before first page", "raw source disabled", "inexact raw total", "raw missing hits", "raw null hits", "raw empty hits":
				dsl := map[string]any{
					"sort": []any{map[string]any{"id": map[string]any{"order": "asc"}}},
					"from": 4, "track_total_hits": true,
				}
				if phase == "raw source disabled" {
					dsl["_source"] = false
				}
				if countFirst {
					dsl["query"] = filter
				}
				session, err = connector.OpenRawIndexRead(t.Context(), resource, dsl, time.Minute)
			default:
				params := &interfaces.ResourceDataQueryParams{
					Sort: []*interfaces.SortField{{Field: "id", Direction: "asc"}}, NeedTotal: true,
					Paging: interfaces.PagingRequest{Offset: 4},
				}
				switch phase {
				case "fixed date pages":
					created := &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime}
					resource.SchemaDefinition = append(resource.SchemaDefinition, created)
					cfg := &interfaces.FilterCondCfg{Field: "created", Operation: filter_condition.OperationRange, Value: []any{"2026-10-18T20:00:00.123456789Z", "2026-10-18T20:00:00.123456789Z"}}
					actual, condErr := filter_condition.NewFilterCondition(t.Context(), cfg, map[string]*interfaces.Property{"created": created})
					require.NoError(t, condErr)
					params.ActualFilterCond = actual
				case "mapped alias pages":
					resource.Category = interfaces.ResourceCategoryIndex
					resource.SchemaDefinition = append(resource.SchemaDefinition,
						&interfaces.Property{Name: "title", OriginalName: "title", Type: interfaces.DataType_Text},
						&interfaces.Property{Name: "title_exact", OriginalName: "title_keyword_alias", OriginalType: "alias", Type: interfaces.DataType_String, Attributes: map[string]any{"path": "title.keyword"}},
					)
					params.OutputFields = []string{"title_exact"}
				case "literal source name pages":
					resource.Category = interfaces.ResourceCategoryIndex
					resource.SchemaDefinition = append(resource.SchemaDefinition,
						&interfaces.Property{Name: "price_label", OriginalName: "price*", Type: interfaces.DataType_String},
						&interfaces.Property{Name: "price_usd", OriginalName: "price_usd", Type: interfaces.DataType_String},
					)
					params.OutputFields = []string{"price_label"}
				}
				session, err = connector.OpenIndexRead(t.Context(), "events", resource, params, time.Minute)
			}
			if phase == "partial snapshot" {
				require.ErrorContains(t, err, "incomplete index snapshot")
				assert.EqualValues(t, 1, deletes.Load())
				assert.Zero(t, searches.Load())
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, session.Close()) })
			if countFirst {
				assert.Zero(t, searches.Load())
				total, err := session.ReadTotal(t.Context())
				require.NoError(t, err)
				require.NotNil(t, total)
				assert.EqualValues(t, 6, *total)
				assert.EqualValues(t, 1, searches.Load())
			}
			first, err := session.ReadPage(t.Context(), pageSize)
			switch phase {
			case "expired":
				require.ErrorIs(t, err, interfaces.ErrQueryPageSessionExpired)
			case "partial search":
				require.ErrorContains(t, err, "index search timed out")
			case "missing total", "inexact raw total":
				require.ErrorContains(t, err, "index search has no exact total")
			case "missing source", "invalid source":
				require.ErrorContains(t, err, "index search hit has no _source object")
				assert.Nil(t, first)
			case "missing final sort":
				require.ErrorContains(t, err, "index cursor page is missing its sort values")
				assert.Nil(t, first)
			case "short before exact total":
				require.ErrorContains(t, err, "index cursor page size does not match its exact total")
				assert.Nil(t, first)
			case "raw missing hits", "raw null hits":
				require.ErrorContains(t, err, "index search response has no document list")
				assert.Nil(t, first)
			case "raw empty hits":
				require.NoError(t, err)
				assert.False(t, first.HasMore)
				assert.Empty(t, first.Entries)
				require.NotNil(t, first.TotalCount)
				assert.Zero(t, *first.TotalCount)
			case "raw source disabled":
				require.NoError(t, err)
				assert.False(t, first.HasMore)
				require.Len(t, first.Entries, 1)
			default:
				require.NoError(t, err)
				assert.True(t, first.HasMore)
				require.NotNil(t, first.TotalCount)
				assert.EqualValues(t, 6, *first.TotalCount)
				switch phase {
				case "pages":
					assert.Equal(t, []map[string]any{{"_id": "5"}}, first.Entries)
				case "mapped alias pages":
					assert.Equal(t, []map[string]any{{"_id": "5", "title_exact": "first"}}, first.Entries)
				case "literal source name pages":
					assert.Equal(t, []map[string]any{{"_id": "5", "price_label": "first"}}, first.Entries)
				}
				second, err := session.ReadPage(t.Context(), 1)
				if phase == "terminated continuation" {
					require.ErrorContains(t, err, "terminated before completion")
					assert.Nil(t, second)
					break
				}
				require.NoError(t, err)
				assert.False(t, second.HasMore)
				if phase == "fixed date pages" {
					for _, page := range []*interfaces.QueryPage{first, second} {
						require.Len(t, page.Entries, 1)
						value, ok := page.Entries[0]["created"].(time.Time)
						require.True(t, ok)
						assert.Equal(t, 123456789, value.Nanosecond())
					}
				}
				if phase == "raw pages" || countFirst {
					assert.Equal(t, []interfaces.ColumnInfo{{Name: "id", Type: interfaces.DataType_Integer}}, second.Columns)
					assert.Equal(t, json.Number("6"), second.Entries[0]["id"])
				} else if phase == "mapped alias pages" {
					assert.Equal(t, []map[string]any{{"_id": "6", "title_exact": "second"}}, second.Entries)
				} else if phase == "literal source name pages" {
					assert.Equal(t, []map[string]any{{"_id": "6", "price_label": "second"}}, second.Entries)
				} else {
					assert.Equal(t, "6", second.Entries[0]["_id"])
				}
				assert.Equal(t, first.TotalCount, second.TotalCount)
				if countFirst {
					assert.EqualValues(t, 3, searches.Load())
				}
			}
			require.NoError(t, session.Close())
			require.NoError(t, session.Close())
			assert.EqualValues(t, 1, deletes.Load())
		})
	}
}

func TestOpenSearchConnectorOpenRawIndexReadUsesResourceSchema(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	var searches atomic.Int32
	var closed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/events-alias/_search/point_in_time":
			_, _ = io.WriteString(w, `{"pit_id":"snapshot","_shards":{"failed":0}}`)
		case r.URL.Path == "/_search":
			var query map[string]any
			decoder := json.NewDecoder(r.Body)
			decoder.UseNumber()
			require.NoError(t, decoder.Decode(&query))
			assert.NotContains(t, query, "fields")
			if searches.Add(1) == 1 {
				assert.NotContains(t, query, "search_after")
				_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"total":{"value":2,"relation":"eq"},"hits":[{"_index":"events-000001","_source":{"payload":{"n":1},"archived":{"n":10},"public_payload":{"n":100},"created":"2026-08-13T09:30:00Z","day":1704067200000,"default_day":2026},"sort":[110101199001152345]}]}}`)
			} else {
				assert.Equal(t, []any{json.Number("110101199001152345")}, query["search_after"])
				_, _ = io.WriteString(w, `{`+completeSearchMetadata+`,"hits":{"hits":[{"_index":"events-000002","_source":{"payload":{"n":2},"archived":{"n":20},"public_payload":{"n":200},"created":"2026-08-13T09:31:00Z","day":"2026-08-13","default_day":"2026-08-14"},"sort":[110101199001152346]}]}}`)
			}
		case r.Method == http.MethodDelete && r.URL.Path == "/_search/point_in_time":
			closed.Store(true)
			_, _ = io.WriteString(w, `{"pits":[{"pit_id":"snapshot","successful":true}]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := newTestOpenSearchClient(t, opensearchclient.Config{Addresses: []string{server.URL}})
	require.NoError(t, err)
	connector := &OpenSearchConnector{client: client}
	property := &interfaces.Property{Name: "public_payload", OriginalName: "payload", Type: interfaces.DataType_Json}
	created := &interfaces.Property{Name: "created", Type: interfaces.DataType_Datetime, Attributes: map[string]any{"format": "strict_date_optional_time"}}
	day := &interfaces.Property{Name: "day", Type: interfaces.DataType_Date, Attributes: map[string]any{"format": "epoch_millis"}}
	defaultDay := &interfaces.Property{Name: "default_day", Type: interfaces.DataType_Date}
	resource := &interfaces.Resource{
		Category:         interfaces.ResourceCategoryDataset,
		SourceIdentifier: "events-alias",
		SchemaDefinition: []*interfaces.Property{property, created, day, defaultDay},
		SourceMetadata:   map[string]any{"object_fields": []any{"archived"}},
	}
	session, err := connector.OpenRawIndexRead(t.Context(), resource,
		map[string]any{"sort": []any{"id"}, "track_total_hits": true}, time.Minute)
	require.NoError(t, err)
	// 每页都使用打开会话时得到的类型和时间格式。
	property.Type = interfaces.DataType_String
	created.Type = interfaces.DataType_String
	day.Type = interfaces.DataType_String
	day.Attributes["format"] = "yyyy/MM/dd"
	delete(resource.SourceMetadata, "object_fields")
	first, err := session.ReadPage(t.Context(), 1)
	require.NoError(t, err)
	assert.True(t, first.HasMore)
	assert.ElementsMatch(t, []interfaces.ColumnInfo{
		{Name: "payload", Type: interfaces.DataType_Json},
		{Name: "archived", Type: interfaces.DataType_Json},
		{Name: "public_payload", Type: interfaces.DataType_String},
		{Name: "created", Type: interfaces.DataType_Datetime},
		{Name: "day", Type: interfaces.DataType_Date},
		{Name: "default_day", Type: interfaces.DataType_Date},
	}, first.Columns)
	encoded, err := json.Marshal(first.Entries)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"payload":"{\"n\":1}","archived":"{\"n\":10}","public_payload":{"n":100},
		"created":"2026-08-13T17:30:00+08:00","day":"2024-01-01","default_day":"2026-01-01"}]`, string(encoded))

	second, err := session.ReadPage(t.Context(), 1)
	require.NoError(t, err)
	assert.False(t, second.HasMore)
	assert.ElementsMatch(t, first.Columns, second.Columns)
	encoded, err = json.Marshal(second.Entries)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"payload":"{\"n\":2}","archived":"{\"n\":20}","public_payload":{"n":200},
		"created":"2026-08-13T17:31:00+08:00","day":"2026-08-13","default_day":"2026-08-14"}]`, string(encoded))
	require.NoError(t, session.Close())
	assert.True(t, closed.Load())
}
