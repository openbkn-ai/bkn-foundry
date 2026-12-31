// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package opensearch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func TestOpenSearchConnectorConvertFilterConditionCurrent(t *testing.T) {
	connector := &OpenSearchConnector{}
	condition := &filter_condition.CurrentCond{
		Lfield: &interfaces.Property{OriginalName: "created", Type: interfaces.DataType_Datetime},
		Value:  filter_condition.CurrentDay,
	}
	t.Run("uses service timezone for day bounds", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		query, err := connector.convertFilterConditionCurrent(condition)
		require.NoError(t, err)
		bounds := query["range"].(map[string]any)["created"].(map[string]any)
		assert.Contains(t, bounds["gte"], "T00:00:00+08:00")
		assert.Contains(t, bounds["lt"], "T00:00:00+08:00")
		assert.Equal(t, indexDateQueryFormat, bounds["format"])
	})
	t.Run("uses the service calendar date with UTC bounds for pure dates", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		field := &interfaces.Property{Name: "day", OriginalName: "day", Type: interfaces.DataType_Date}
		now := time.Date(2026, time.December, 24, 23, 30, 0, 0, time.UTC)
		query, err := indexCurrentQuery(&filter_condition.CurrentCond{Lfield: field, Value: filter_condition.CurrentDay}, now)
		require.NoError(t, err)
		bounds := query["range"].(map[string]any)["day"].(map[string]any)
		assert.Equal(t, "2026-12-25T00:00:00Z", bounds["gte"])
		assert.Equal(t, "2026-12-26T00:00:00Z", bounds["lt"])
	})
	t.Run("invalid timezone returns configuration error", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Invalid/Zone") {
			return
		}
		_, err := connector.convertFilterConditionCurrent(condition)
		require.ErrorAs(t, err, new(*interfaces.ServerTimeZoneError))
	})
}

func TestOpenSearchConnectorConvertFilterConditionMultiMatch(t *testing.T) {
	for _, matchType := range []string{"", "best_fields", "most_fields", "cross_fields", "phrase", "phrase_prefix", "bool_prefix"} {
		t.Run("type="+matchType, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				fields []*interfaces.Property
			}{
				{name: "no bound fields"},
				{name: "empty physical name", fields: []*interfaces.Property{{Type: interfaces.DataType_Text}}},
				{name: "literal star", fields: []*interfaces.Property{{Name: "*", OriginalName: "*", Type: interfaces.DataType_Text}}},
				{name: "source name pattern", fields: []*interfaces.Property{{Name: "published", OriginalName: "body*", Type: interfaces.DataType_Text}}},
				{name: "backslash does not escape expansion", fields: []*interfaces.Property{{Name: `body\*`, OriginalName: `body\*`, Type: interfaces.DataType_Text}}},
				{name: "source name boost", fields: []*interfaces.Property{{Name: "published", OriginalName: "body^2", Type: interfaces.DataType_Text}}},
				{name: "invalid boost suffix", fields: []*interfaces.Property{{Name: "body^literal", OriginalName: "body^literal", Type: interfaces.DataType_Text}}},
				{name: "fulltext feature pattern", fields: []*interfaces.Property{{Name: "body", OriginalName: "body", Type: interfaces.DataType_String,
					Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Fulltext, FeatureName: "search*"}}}}},
				{name: "fulltext feature boost", fields: []*interfaces.Property{{Name: "body", OriginalName: "body", Type: interfaces.DataType_String,
					Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Fulltext, FeatureName: "search^2"}}}}},
				{name: "unsafe field after safe field", fields: []*interfaces.Property{{Name: "safe", OriginalName: "safe", Type: interfaces.DataType_Text}, {Name: "*", OriginalName: "*", Type: interfaces.DataType_Text}}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					cfg := &interfaces.FilterCondCfg{Operation: filter_condition.OperationMultiMatch, Value: "query"}
					condition := &filter_condition.MultiMatchCond{Cfg: cfg, Fields: tc.fields, MatchType: matchType}
					query, err := (&OpenSearchConnector{}).convertFilterConditionMultiMatch(condition)
					var invalid *interfaces.ConditionBuildError
					require.ErrorAs(t, err, &invalid)
					assert.Nil(t, query)
					assert.Same(t, cfg, condition.Cfg)
					assert.Equal(t, matchType, condition.MatchType)
					assert.Equal(t, tc.fields, condition.Fields)
				})
			}
			fields := []*interfaces.Property{
				{Name: "*", OriginalName: "safe_source", Type: interfaces.DataType_Text},
				{Name: "body", OriginalName: "body_source", Type: interfaces.DataType_String,
					Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Fulltext, FeatureName: "search"}}},
				{Name: "question?mark", OriginalName: "question?mark", Type: interfaces.DataType_Text},
				{Name: "中文", OriginalName: "中文", Type: interfaces.DataType_Text},
			}
			condition := &filter_condition.MultiMatchCond{Cfg: &interfaces.FilterCondCfg{Operation: filter_condition.OperationMultiMatch, Value: "query"},
				Fields: fields, MatchType: matchType}
			query, err := (&OpenSearchConnector{}).convertFilterConditionMultiMatch(condition)
			require.NoError(t, err)
			multi := map[string]any{"query": "query", "fields": []string{"safe_source", "body_source.search", "question?mark", "中文"}}
			if matchType != "" {
				multi["type"] = matchType
			}
			assert.Equal(t, map[string]any{"multi_match": multi}, query)
		})
	}
}

func TestOpenSearchConnectorConvertFilterCondition(t *testing.T) {
	t.Run("negated conditions require indexed values only in their OR branch", func(t *testing.T) {
		condition := mustOSCondition(t, &interfaces.FilterCondCfg{
			Operation: filter_condition.OperationOr,
			SubConds: []*interfaces.FilterCondCfg{
				{Operation: filter_condition.OperationAnd, SubConds: []*interfaces.FilterCondCfg{
					osConstCfg("name", filter_condition.OperationNotPrefix, "alpha"),
					osConstCfg("body", filter_condition.OperationNotContain, []any{"blue", "green"}),
				}},
				osConstCfg("age", filter_condition.OperationEqual2, 7),
			},
		})
		query, err := (&OpenSearchConnector{}).ConvertFilterCondition(condition, opensearchConditionSchema(), nil)
		require.NoError(t, err)
		encoded, err := json.Marshal(query)
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"bool": {
				"should": [
					{"bool": {"must": [
						{"bool": {
							"filter": {"exists": {"field": "name"}},
							"must_not": {"prefix": {"name": "alpha"}}
						}},
						{"bool": {
							"filter": {"exists": {"field": "body.user-defined-keyword-name"}},
							"must_not": [
								{"term": {"body.user-defined-keyword-name": "blue"}},
								{"term": {"body.user-defined-keyword-name": "green"}}
							]
						}}
					]}},
					{"term": {"age": 7}}
				],
				"minimum_should_match": 1
			}
		}`, string(encoded))
	})

	t.Run("date comparisons use UTC calendar days", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		const want = "2026-12-24T00:00:00.000000000Z"
		field := &interfaces.Property{Name: "day", OriginalName: "day", Type: interfaces.DataType_Date}
		fields := map[string]*interfaces.Property{"day": field}
		for _, operation := range []string{"==", "!=", ">", ">=", "<", "<=", "in", "not_in", "range", "out_range", "between"} {
			t.Run(operation, func(t *testing.T) {
				var value any = "2026-12-24"
				switch operation {
				case "in", "not_in", "range", "out_range", "between":
					value = []any{"2026-12-23", value}
				}
				cond, err := filter_condition.NewFilterCondition(t.Context(), osConstCfg("day", operation, value), fields)
				require.NoError(t, err)
				query, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
				require.NoError(t, err)
				encoded, err := json.Marshal(query)
				require.NoError(t, err)
				assert.Contains(t, string(encoded), want)
				assert.Contains(t, string(encoded), indexDateQueryFormat)
			})
		}
	})
	t.Run("fixed date bounds and sets preserve precision", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		instantText := "2026-10-18T20:00:00.123456789Z"
		date := &interfaces.Property{Name: "day", OriginalName: "day", Type: interfaces.DataType_Date}
		datetime := &interfaces.Property{Name: "event", OriginalName: "event", Type: interfaces.DataType_Datetime}
		text := &interfaces.Property{Name: "name", OriginalName: "name", Type: interfaces.DataType_String}
		vector := &interfaces.Property{Name: "embedding", OriginalName: "body_embedding", Type: interfaces.DataType_Vector}
		cfg := &interfaces.FilterCondCfg{Operation: filter_condition.OperationAnd, SubConds: []*interfaces.FilterCondCfg{
			{Field: "day", Operation: filter_condition.OperationEqual, Value: instantText},
			{Field: "event", Operation: filter_condition.OperationRange, Value: []any{instantText, instantText}},
			{Field: "event", Operation: filter_condition.OperationNotIn, Value: []any{instantText, instantText}},
			{Field: "name", Operation: filter_condition.OperationEqual, Value: "now"},
			{
				Field: vector.Name, Operation: filter_condition.OperationKnnVector, Value: []float32{0.1, 0.2},
				SubConds: []*interfaces.FilterCondCfg{{Field: "event", Operation: filter_condition.OperationGt, Value: instantText}},
			},
		}}
		fields := map[string]*interfaces.Property{"day": date, "event": datetime, "name": text, vector.Name: vector}
		filter, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
		require.NoError(t, err)
		query, err := (&OpenSearchConnector{}).ConvertFilterCondition(filter, []*interfaces.Property{date, datetime, text, vector}, nil)
		require.NoError(t, err)
		must := query["bool"].(map[string]any)["must"].([]map[string]any)
		assert.Equal(t, map[string]any{"day": map[string]any{"gte": instantText, "lte": instantText, "format": indexDateQueryFormat}}, must[0]["range"])
		assert.Equal(t, map[string]any{"event": map[string]any{"gte": instantText, "lte": instantText, "format": indexDateQueryFormat}}, must[1]["range"])
		excluded := must[2]["bool"].(map[string]any)["must_not"].(map[string]any)["bool"].(map[string]any)["should"]
		assert.Equal(t, []map[string]any{must[1]}, excluded)
		assert.Equal(t, map[string]any{"name": "now"}, must[3]["term"])
		knnFields := must[4]["knn"].(map[string]any)
		require.Contains(t, knnFields, vector.OriginalName)
		knn := knnFields[vector.OriginalName].(map[string]any)
		filtered := knn["filter"].(map[string]any)["bool"].(map[string]any)["must"].([]map[string]any)
		assert.Equal(t, []map[string]any{{"range": map[string]any{"event": map[string]any{"gt": instantText, "format": indexDateQueryFormat}}}}, filtered)
	})

	t.Run("SQL LIKE 与 NOT LIKE 的完整模式及空值边界", func(t *testing.T) {
		for _, kind := range []string{interfaces.DataType_String, interfaces.DataType_Text} {
			for _, operation := range []string{filter_condition.OperationLike, filter_condition.OperationNotLike} {
				for _, tc := range []struct{ pattern, want string }{
					{"", ""}, {"%", "*"}, {"_", "?"}, {"alice", "alice"}, {"ali%", "ali*"}, {"%ali", "*ali"}, {"%ali%", "*ali*"},
					{"a_b", "a?b"}, {"中文_😀%", "中文?😀*"}, {`50\%`, "50%"}, {`a\_b`, "a_b"}, {`a\\b`, `a\\b`}, {`a\nb`, "anb"},
					{`a*b?c`, `a\*b\?c`}, {`.*`, `.\*`}, {`\*\?`, `\*\?`}, {"O'Reilly[%]", "O'Reilly[*]"},
				} {
					t.Run(kind+"/"+operation+"/"+tc.pattern, func(t *testing.T) {
						field := &interfaces.Property{Name: "name", OriginalName: "physical_name", Type: kind}
						physical := field.OriginalName
						if kind == interfaces.DataType_Text {
							field.Features = []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Keyword, FeatureName: "raw"}}
							physical += ".raw"
						}
						cfg := &interfaces.FilterCondCfg{Field: "name", Operation: operation, Value: tc.pattern}
						condition, err := filter_condition.NewFilterCondition(t.Context(), cfg, map[string]*interfaces.Property{"name": field})
						if tc.pattern == "" {
							var invalid *interfaces.ConditionBuildError
							require.ErrorAs(t, err, &invalid)
							assert.Nil(t, condition)
							return
						}
						require.NoError(t, err)
						got, err := (&OpenSearchConnector{}).ConvertFilterCondition(condition, []*interfaces.Property{field}, nil)
						require.NoError(t, err)
						wildcard := map[string]any{"wildcard": map[string]any{physical: tc.want}}
						if operation == filter_condition.OperationLike {
							assert.Equal(t, wildcard, got)
						} else {
							assert.Equal(t, map[string]any{"bool": map[string]any{"filter": map[string]any{"exists": map[string]any{"field": physical}}, "must_not": wildcard}}, got)
						}
						assert.Equal(t, tc.pattern, cfg.Value)
						if kind == interfaces.DataType_Text {
							field.Features = nil
							got, err = (&OpenSearchConnector{}).ConvertFilterCondition(condition, []*interfaces.Property{field}, nil)
							require.ErrorContains(t, err, "no keyword feature")
							assert.Nil(t, got)
						}
					})
				}
			}
		}
	})
	t.Run("全文通配字段沿用既有 OpenSearch 字段转换", func(t *testing.T) {
		schema := []*interfaces.Property{
			{Name: "allowed", OriginalName: "allowed_source", Type: interfaces.DataType_Text},
			{Name: "blocked", OriginalName: "blocked_source", Type: interfaces.DataType_Text, Filterable: new(false)},
		}
		fields := map[string]*interfaces.Property{"allowed": schema[0], "blocked": schema[1]}
		for _, operation := range []string{filter_condition.OperationMatch, filter_condition.OperationMatchPhrase, filter_condition.OperationMultiMatch} {
			t.Run(operation, func(t *testing.T) {
				cfg := &interfaces.FilterCondCfg{Operation: operation, Value: "hello", RemainCfg: map[string]any{"fields": []any{"*"}}}
				condition, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
				require.NoError(t, err)
				query, err := (&OpenSearchConnector{}).ConvertFilterCondition(condition, schema, nil)
				require.NoError(t, err)
				encoded, err := jsoncodec.Marshal(query)
				require.NoError(t, err)
				assert.Contains(t, string(encoded), `"allowed_source"`)
				assert.Contains(t, string(encoded), `"blocked_source"`)
			})
		}
	})

	t.Run("relative boundaries are checked throughout the tree", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "UTC") {
			return
		}
		now := time.Date(2024, 3, 31, 0, 0, 0, 0, time.UTC)
		clock := gomonkey.ApplyFunc(time.Now, func() time.Time { return now })
		t.Cleanup(clock.Reset)
		field := &interfaces.Property{Name: "nano_time", OriginalName: "nano_time", Type: interfaces.DataType_Datetime, OriginalType: "date_nanos"}
		bad := &filter_condition.BeforeCond{Lfield: field, Value: []any{int64(2147483647), "day"}}
		valid := &filter_condition.BeforeCond{Lfield: field, Value: []any{int64(1), "day"}}
		for name, condition := range map[string]interfaces.FilterCondition{
			"leaf":             bad,
			"and":              &filter_condition.AndCond{SubConds: []interfaces.FilterCondition{valid, bad}},
			"or":               &filter_condition.OrCond{SubConds: []interfaces.FilterCondition{valid, bad}},
			"vector subfilter": &filter_condition.KnnVectorCond{Cfg: &interfaces.FilterCondCfg{Value: []any{0.1}}, SubConds: []interfaces.FilterCondition{bad}},
		} {
			t.Run(name, func(t *testing.T) {
				var rangeErr *interfaces.TemporalRangeError
				query, err := (&OpenSearchConnector{}).ConvertFilterCondition(condition, []*interfaces.Property{field}, nil)
				require.ErrorAs(t, err, &rangeErr)
				assert.Nil(t, query)
				assert.Equal(t, "nano_time", rangeErr.Field)
				assert.Equal(t, "date_nanos", rangeErr.FieldType)
				assert.Equal(t, int64(2147483647), rangeErr.Interval)
				assert.Equal(t, "day", rangeErr.Unit)
			})
		}
		query, err := (&OpenSearchConnector{}).ConvertFilterCondition(valid, []*interfaces.Property{field}, nil)
		require.NoError(t, err)
		assert.Contains(t, query, "range")
	})
	t.Run("time bounds include all legacy zero padding without adjacent instants", func(t *testing.T) {
		t.Run("large time sets retain keyword terms and enforce the expanded limit", func(t *testing.T) {
			field := &interfaces.Property{Name: "clock", OriginalName: "clock", Type: interfaces.DataType_Time}
			for _, size := range []int{5000, 10000} {
				values := make([]any, size)
				for i := range values {
					values[i] = time.UnixMilli(int64(i)).UTC().Format(common.TimeLayout)
				}
				cond, err := filter_condition.NewFilterCondition(context.Background(), osConstCfg("clock", "in", values), map[string]*interfaces.Property{"clock": field})
				require.NoError(t, err)
				query, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
				if size == 5000 {
					require.NoError(t, err)
					terms := query["terms"].(map[string]any)["clock"].([]any)
					assert.Greater(t, len(terms), 5000)
					assert.LessOrEqual(t, len(terms), 65536)
				} else {
					var buildErr *interfaces.ConditionBuildError
					require.ErrorAs(t, err, &buildErr)
					assert.Nil(t, query)
				}
			}
		})
		t.Run("sets include legacy whole second forms and exclude the next nanosecond", func(t *testing.T) {
			field := &interfaces.Property{Name: "clock", OriginalName: "clock", Type: interfaces.DataType_Time}
			for _, op := range []string{"in", "not_in", "!="} {
				var value any = []any{"12:00:00", "12:00:00.000", "12:00:00.000000000"}
				if op == "!=" {
					value = "12:00:00.000"
				}
				cond, err := filter_condition.NewFilterCondition(context.Background(), osConstCfg("clock", op, value), map[string]*interfaces.Property{"clock": field})
				require.NoError(t, err)
				query, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
				require.NoError(t, err)
				if op != "in" {
					assert.Equal(t, map[string]any{"exists": map[string]any{"field": "clock"}}, query["bool"].(map[string]any)["filter"])
					query = query["bool"].(map[string]any)["must_not"].(map[string]any)
				}
				terms := query["terms"].(map[string]any)["clock"].([]any)
				assert.Len(t, terms, 10)
				assert.Contains(t, terms, "12:00:00")
				assert.Contains(t, terms, "12:00:00.000000000")
				assert.NotContains(t, terms, "12:00:00.000000001")
			}
		})
		field := &interfaces.Property{Name: "clock", OriginalName: "clock", Type: interfaces.DataType_Time}
		for _, tc := range []struct{ op, bound, want string }{
			{">", "gt", "12:00:00.100000000"}, {">=", "gte", "12:00:00.1"},
			{"<", "lt", "12:00:00.1"}, {"<=", "lte", "12:00:00.100000000"},
		} {
			cond, err := filter_condition.NewFilterCondition(context.Background(), osConstCfg("clock", tc.op, "12:00:00.100"), map[string]*interfaces.Property{"clock": field})
			require.NoError(t, err)
			query, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"range": map[string]any{"clock": map[string]any{tc.bound: tc.want}}}, query)
			for _, source := range []string{"12:00:00.099999999", "12:00:00.1", "12:00:00.100", "12:00:00.100000000", "12:00:00.100000001"} {
				clock, err := time.Parse(time.TimeOnly, source)
				require.NoError(t, err)
				comparison := strings.Compare(source, tc.want)
				var got, want bool
				switch tc.op {
				case ">":
					got, want = comparison > 0, clock.Nanosecond() > 100000000
				case ">=":
					got, want = comparison >= 0, clock.Nanosecond() >= 100000000
				case "<":
					got, want = comparison < 0, clock.Nanosecond() < 100000000
				case "<=":
					got, want = comparison <= 0, clock.Nanosecond() <= 100000000
				}
				assert.Equal(t, want, got, "%s %s .1", source, tc.op)
			}
		}
		for _, literal := range []string{"12:00:00.1", "12:00:00.100", "12:00:00.100000000"} {
			cond, err := filter_condition.NewFilterCondition(context.Background(), osConstCfg("clock", "==", literal), map[string]*interfaces.Property{"clock": field})
			require.NoError(t, err)
			query, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"terms": map[string]any{"clock": []any{"12:00:00.1", "12:00:00.10", "12:00:00.100", "12:00:00.1000", "12:00:00.10000", "12:00:00.100000", "12:00:00.1000000", "12:00:00.10000000", "12:00:00.100000000"}}}, query)
		}
	})
	t.Run("date range budgets deduplicate and cover composite conditions", func(t *testing.T) {
		field := &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime, Attributes: map[string]any{"format": "epoch_millis"}}
		fields := map[string]*interfaces.Property{"created": field}
		duplicates := make([]any, 5000)
		for i := range duplicates {
			duplicates[i] = "2026-10-19T00:00:00Z"
		}
		cfg := osConstCfg("created", "in", duplicates)
		cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, fields)
		require.NoError(t, err)
		query, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
		require.NoError(t, err)
		assert.Len(t, query["bool"].(map[string]any)["should"], 1)
		values := make([]any, 600)
		for i := range values {
			values[i] = time.UnixMilli(1792339200000 + int64(i)).UTC().Format(time.RFC3339Nano)
		}
		composite := &interfaces.FilterCondCfg{Operation: "and", SubConds: []*interfaces.FilterCondCfg{osConstCfg("created", "in", values), osConstCfg("created", "not_in", values)}}
		cond, err = filter_condition.NewFilterCondition(context.Background(), composite, fields)
		require.NoError(t, err)
		query, err = (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
		var conditionErr *interfaces.ConditionBuildError
		require.ErrorAs(t, err, &conditionErr)
		assert.Nil(t, query)
	})

	t.Run("whole seconds have explicit zero fractions", func(t *testing.T) {
		field := &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime}
		for _, op := range []string{"==", ">", ">=", "<", "<="} {
			cfg := osConstCfg("created", op, "2026-10-19T00:00:00Z")
			cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, map[string]*interfaces.Property{"created": field})
			require.NoError(t, err)
			dsl, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
			require.NoError(t, err)
			encoded, err := json.Marshal(dsl)
			require.NoError(t, err)
			assert.Contains(t, string(encoded), "2026-10-19T00:00:00.000000000Z")
		}
	})
	t.Run("date sets enforce budgets for every mapping and precision", func(t *testing.T) {
		for _, format := range []string{"", "epoch_millis", "yyyy/MM/dd HH:mm:ss"} {
			for _, op := range []string{"in", "not_in"} {
				for _, size := range []int{1023, 1024, 1025, 5000} {
					field := &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime, Attributes: map[string]any{}}
					if format != "" {
						field.Attributes["format"] = format
					}
					values := make([]any, size)
					for i := range values {
						values[i] = time.UnixMilli(1792339200000 + int64(i)).UTC().Format(time.RFC3339Nano)
					}
					cond, err := filter_condition.NewFilterCondition(context.Background(), osConstCfg("created", op, values), map[string]*interfaces.Property{"created": field})
					require.NoError(t, err)
					dsl, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
					clauses := size
					if op == "not_in" {
						clauses++ // 存在性约束也占用一条查询子句。
					}
					if clauses <= maxIndexTemporalRangeClauses {
						require.NoError(t, err)
						assert.Equal(t, size, countIndexRangeClauses(dsl))
						assert.Equal(t, clauses, countIndexQueryClauses(dsl))
					} else {
						var conditionErr *interfaces.ConditionBuildError
						require.ErrorAs(t, err, &conditionErr)
						assert.Nil(t, dsl)
					}
				}
			}
		}
	})
	t.Run("date nanos sets distinguish an exact millisecond from its next nanosecond", func(t *testing.T) {
		field := &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime, OriginalType: "date_nanos", Attributes: map[string]any{"format": "epoch_millis"}}
		for _, op := range []string{"in", "not_in"} {
			for _, literal := range []any{"2026-10-19T00:00:00Z", json.Number("1792368000000"), "1792368000000"} {
				cond, err := filter_condition.NewFilterCondition(context.Background(), osConstCfg("created", op, []any{literal, "2026-10-19T00:00:00.000000001Z"}), map[string]*interfaces.Property{"created": field})
				require.NoError(t, err)
				dsl, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
				require.NoError(t, err)
				if op == "not_in" {
					dsl = dsl["bool"].(map[string]any)["must_not"].(map[string]any)
				}
				queries := dsl["bool"].(map[string]any)["should"].([]map[string]any)
				require.Len(t, queries, 2)
				for i, text := range []string{"2026-10-19T00:00:00.000000000Z", "2026-10-19T00:00:00.000000001Z"} {
					assert.Equal(t, map[string]any{"range": map[string]any{"created": map[string]any{"gte": text, "lte": text, "format": "strict_date_optional_time_nanos"}}}, queries[i])
				}
			}
			// A set containing only an exact millisecond must also avoid the integer terms path.
			cond, err := filter_condition.NewFilterCondition(context.Background(), osConstCfg("created", op, []any{"2026-10-19T00:00:00Z"}), map[string]*interfaces.Property{"created": field})
			require.NoError(t, err)
			dsl, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, countIndexRangeClauses(dsl))
		}
	})

	t.Run("timestamp predicates use the same format for epoch and ISO inputs", func(t *testing.T) {
		field := &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Timestamp}
		fields := map[string]*interfaces.Property{"created": field}
		epoch := json.Number("1704067200123")
		const (
			epochText = "1704067200123"
			first     = "2024-01-01T00:00:00.123000000Z"
			second    = "2024-01-01T00:00:00.123000001Z"
			secondISO = "2024-01-01T08:00:00.123000001+08:00"
		)
		ranges := func(bounds map[string]any) map[string]any {
			bounds["format"] = "strict_date_optional_time_nanos"
			return map[string]any{"range": map[string]any{"created": bounds}}
		}
		anyOf := func(queries ...map[string]any) map[string]any {
			return map[string]any{"bool": map[string]any{"should": queries, "minimum_should_match": 1}}
		}
		firstMatch := ranges(map[string]any{"gte": first, "lte": first})
		secondMatch := ranges(map[string]any{"gte": second, "lte": second})
		mixed := []any{epoch, secondISO}
		set := []any{epoch, epochText, secondISO}
		for _, tc := range []struct {
			op    string
			value any
			want  map[string]any
		}{
			{"==", epochText, firstMatch},
			{">", epoch, ranges(map[string]any{"gt": first})},
			{">=", json.Number("-1"), ranges(map[string]any{"gte": "1969-12-31T23:59:59.999000000Z"})},
			{"<=", json.Number("9223372036854775807"), ranges(map[string]any{"lte": "+292278994-08-17T07:12:55.807000000Z"})},
			{"<=", "9223372036854775807", ranges(map[string]any{"lte": "+292278994-08-17T07:12:55.807000000Z"})},
			{"range", mixed, ranges(map[string]any{"gte": first, "lte": second})},
			{"between", []any{secondISO, epochText}, ranges(map[string]any{"gte": second, "lte": first})},
			{"out_range", mixed, anyOf(ranges(map[string]any{"lt": first}), ranges(map[string]any{"gt": second}))},
			{"in", set, anyOf(firstMatch, secondMatch)},
			{"not_in", set, map[string]any{"bool": map[string]any{
				"filter":   map[string]any{"exists": map[string]any{"field": "created"}},
				"must_not": anyOf(firstMatch, secondMatch),
			}}},
		} {
			t.Run(tc.op, func(t *testing.T) {
				cfg := osConstCfg("created", tc.op, tc.value)
				cond, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
				require.NoError(t, err)
				query, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
				require.NoError(t, err)
				assert.Equal(t, tc.want, query)
				assert.Equal(t, tc.value, cfg.Value)
			})
		}
	})

	t.Run("datetime equality and sets retain boolean semantics", func(t *testing.T) {
		field := &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime, Attributes: map[string]any{"format": "epoch_millis"}}
		first, second := "2026-10-19T00:00:00.123456789Z", "2026-10-20T00:00:00.123456789Z"
		firstQuery := map[string]any{"range": map[string]any{"created": map[string]any{"gte": first, "lte": first, "format": "strict_date_optional_time_nanos"}}}
		secondQuery := map[string]any{"range": map[string]any{"created": map[string]any{"gte": second, "lte": second, "format": "strict_date_optional_time_nanos"}}}
		union := map[string]any{"bool": map[string]any{"should": []map[string]any{firstQuery, secondQuery}, "minimum_should_match": 1}}
		for _, tc := range []struct {
			op    string
			value any
			want  map[string]any
		}{
			{"==", first, firstQuery},
			{"!=", first, map[string]any{"bool": map[string]any{"filter": map[string]any{"exists": map[string]any{"field": "created"}}, "must_not": firstQuery}}},
			{"in", []any{first, second}, union},
			{"not_in", []any{first, second}, map[string]any{"bool": map[string]any{"filter": map[string]any{"exists": map[string]any{"field": "created"}}, "must_not": union}}},
		} {
			cfg := &interfaces.FilterCondCfg{Field: "created", Operation: tc.op, Value: tc.value}
			cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, map[string]*interfaces.Property{"created": field})
			require.NoError(t, err)
			got, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.value, cfg.Value)
		}
	})

	t.Run("date constants are compared at UTC midnight regardless of mapping format", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		const bound = "2026-12-24T00:00:00.000000000Z"
		for _, format := range []string{"", "epoch_millis", "strict_date"} {
			field := &interfaces.Property{Name: "day", OriginalName: "day", Type: interfaces.DataType_Date, Attributes: map[string]any{"format": format}}
			cond, err := filter_condition.NewFilterCondition(t.Context(), osConstCfg("day", "==", "2026-12-24"), map[string]*interfaces.Property{"day": field})
			require.NoError(t, err)
			dsl, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"range": map[string]any{"day": map[string]any{
				"gte": bound, "lte": bound, "format": indexDateQueryFormat,
			}}}, dsl, "mapping format %q", format)
		}
	})

	t.Run("date queries declare their format independently of mapping", func(t *testing.T) {
		for _, format := range []string{"epoch_millis", "yyyy/MM/dd HH:mm:ss", "strict_date_optional_time_nanos"} {
			field := &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime, OriginalType: "date_nanos", Attributes: map[string]any{"format": format}}
			for _, op := range []string{"==", "!=", ">", ">=", "<", "<=", "in", "not_in", "range", "out_range", "between"} {
				t.Run(format+"/"+op, func(t *testing.T) {
					literal := "2026-10-19T00:00:00.123456789Z"
					var value any = literal
					switch op {
					case "in", "not_in", "range", "out_range", "between":
						value = []any{literal, literal}
					}
					cfg := &interfaces.FilterCondCfg{Field: "created", Operation: op, Value: value}
					cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, map[string]*interfaces.Property{"created": field})
					require.NoError(t, err)
					dsl, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
					require.NoError(t, err)
					encoded, err := json.Marshal(dsl)
					require.NoError(t, err)
					assert.Contains(t, string(encoded), `"format":"strict_date_optional_time_nanos"`)
					assert.Contains(t, string(encoded), literal)
					assert.NotContains(t, string(encoded), `"term":`)
					assert.NotContains(t, string(encoded), `"terms":`)
					assert.Equal(t, value, cfg.Value)
				})
			}
		}
	})

	t.Run("datetime keeps nanosecond precision", func(t *testing.T) {
		field := &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime}
		cfg := &interfaces.FilterCondCfg{Field: "created", Operation: ">", Value: "2026-10-19T00:00:00.123456789Z"}
		cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, map[string]*interfaces.Property{"created": field})
		require.NoError(t, err)
		dsl, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"range": map[string]any{"created": map[string]any{"gt": "2026-10-19T00:00:00.123456789Z", "format": "strict_date_optional_time_nanos"}}}, dsl)
	})
	t.Run("temporal input contract", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		for _, kind := range []string{interfaces.DataType_Datetime, interfaces.DataType_Date, interfaces.DataType_Time} {
			field := &interfaces.Property{Name: "value", OriginalName: "value", Type: kind}
			literals := []any{"2026-10-19T00:00:00+08:00", "2026-10-19 00:00:00", json.Number("1792339200000"), "1792339200000"}
			if kind == interfaces.DataType_Date {
				literals = []any{"2026-10-19"}
			}
			if kind == interfaces.DataType_Time {
				literals = []any{"14:30:00.123", "14:30:00.123000", "14:30:00.123000000"}
			}
			for _, op := range []string{"==", "!=", ">", ">=", "<", "<=", "in", "not_in", "range", "out_range", "between"} {
				var expected map[string]any
				for _, literal := range literals {
					value := literal
					switch op {
					case "in", "not_in", "range", "out_range", "between":
						value = []any{literal, literal}
					}
					cfg := &interfaces.FilterCondCfg{Field: "value", Operation: op, Value: value}
					cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, map[string]*interfaces.Property{"value": field})
					require.NoError(t, err)
					dsl, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
					require.NoError(t, err)
					encoded, err := json.Marshal(dsl)
					require.NoError(t, err)
					switch kind {
					case interfaces.DataType_Date:
						assert.Contains(t, string(encoded), "2026-10-19T00:00:00.000000000Z")
					case interfaces.DataType_Datetime:
						assert.Contains(t, string(encoded), "2026-10-18T16:00:00.000000000Z")
					case interfaces.DataType_Time:
						assert.Contains(t, string(encoded), "14:30:00.123")
					}
					if expected == nil {
						expected = dsl
					} else {
						assert.Equal(t, expected, dsl, "equivalent temporal inputs must compile identically")
					}
					assert.Equal(t, value, cfg.Value)
				}
			}
		}
	})

	t.Run("text aliases use the target keyword field", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		target := &interfaces.Property{Name: "title", OriginalName: "physical.title", Type: interfaces.DataType_Text,
			Features: []interfaces.PropertyFeature{{FeatureName: "raw", FeatureType: interfaces.PropertyFeatureType_Keyword,
				Config: map[string]any{"ignore_above": 8}}}}
		alias := &interfaces.Property{Name: "title_alias", OriginalName: "physical.alias", OriginalType: "alias",
			Type: interfaces.DataType_Text, Attributes: map[string]any{"path": "physical.title"}}
		schema := []*interfaces.Property{target, alias}
		fields := map[string]*interfaces.Property{target.Name: target, alias.Name: alias}
		mapping := map[string]interfaces.IndexFieldMeta{
			alias.OriginalName: {Type: "alias", Attributes: alias.Attributes},
			target.OriginalName: {
				Type: "text",
				SubFields: []interfaces.IndexSubFieldMeta{
					{Name: "raw", Type: "keyword", Attributes: map[string]any{"ignore_above": 8}},
				},
			},
		}
		for _, operation := range []string{
			filter_condition.OperationEqual, filter_condition.OperationNotEqual,
			filter_condition.OperationIn, filter_condition.OperationNotIn,
			filter_condition.OperationLike, filter_condition.OperationNotLike,
			filter_condition.OperationPrefix, filter_condition.OperationNotPrefix, filter_condition.OperationRegex,
			filter_condition.OperationContain, filter_condition.OperationNotContain,
		} {
			t.Run(operation, func(t *testing.T) {
				var value any = "hello"
				if operation == filter_condition.OperationIn || operation == filter_condition.OperationNotIn ||
					operation == filter_condition.OperationContain || operation == filter_condition.OperationNotContain {
					value = []any{"hello"}
				}
				cfg := &interfaces.FilterCondCfg{Field: alias.Name, Operation: operation,
					ValueFrom: interfaces.ValueFrom_Const, Value: value}
				condition, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
				require.NoError(t, err)
				dsl, err := conn.ConvertFilterCondition(condition, schema, mapping)
				require.NoError(t, err)
				encoded, err := jsoncodec.Marshal(dsl)
				require.NoError(t, err)
				assert.Contains(t, string(encoded), `"physical.title.raw"`)
				assert.NotContains(t, string(encoded), "title_alias")
			})
		}
		for _, field := range []string{target.Name, alias.Name} {
			for _, operation := range []string{filter_condition.OperationEqual, filter_condition.OperationNotEqual,
				filter_condition.OperationIn, filter_condition.OperationNotIn, filter_condition.OperationContain, filter_condition.OperationNotContain} {
				t.Run(field+"/"+operation+" preserves the request field on keyword overflow", func(t *testing.T) {
					var value any = "too-long-value"
					if operation == filter_condition.OperationIn || operation == filter_condition.OperationNotIn ||
						operation == filter_condition.OperationContain || operation == filter_condition.OperationNotContain {
						value = []any{value}
					}
					cfg := &interfaces.FilterCondCfg{Field: field, Operation: operation,
						ValueFrom: interfaces.ValueFrom_Const, Value: value}
					condition, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
					require.NoError(t, err)
					dsl, err := conn.ConvertFilterCondition(condition, schema, mapping)
					var limitErr *interfaces.KeywordLimitError
					require.ErrorAs(t, err, &limitErr)
					assert.Nil(t, dsl)
					assert.Equal(t, field, limitErr.Field)
					assert.Equal(t, 8, limitErr.Limit)
				})
			}
		}

		t.Run("field comparisons resolve aliases on both sides", func(t *testing.T) {
			cfg := &interfaces.FilterCondCfg{Field: alias.Name, Operation: filter_condition.OperationEqual,
				ValueFrom: interfaces.ValueFrom_Field, Value: alias.Name}
			condition, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
			require.NoError(t, err)
			dsl, err := conn.ConvertFilterCondition(condition, schema, nil)
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"script": map[string]any{"script": map[string]any{
				"source": "doc.containsKey(params.left) && doc.containsKey(params.right) && doc[params.left].size() > 0 && doc[params.right].size() > 0 && doc[params.left].value == doc[params.right].value",
				"params": map[string]any{"left": "physical.title.raw", "right": "physical.title.raw"},
			}}}, dsl)
		})
		t.Run("missing keyword feature is still rejected", func(t *testing.T) {
			target.Features = nil
			cfg := &interfaces.FilterCondCfg{Field: alias.Name, Operation: filter_condition.OperationEqual,
				ValueFrom: interfaces.ValueFrom_Const, Value: "hello"}
			condition, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
			require.NoError(t, err)
			dsl, err := conn.ConvertFilterCondition(condition, schema, mapping)
			require.ErrorContains(t, err, "no keyword feature")
			assert.Nil(t, dsl)
		})
	})
	t.Run("subfield aliases use the target keyword limit", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		target := &interfaces.Property{
			Name: "title", OriginalName: "physical.title", Type: interfaces.DataType_Text, OriginalType: "text",
			Features: []interfaces.PropertyFeature{
				{FeatureName: "exact", FeatureType: interfaces.PropertyFeatureType_Keyword},
				{FeatureName: "short", FeatureType: interfaces.PropertyFeatureType_Keyword, IsNative: true, Config: map[string]any{"ignore_above": 8}},
				{FeatureName: "physical.title.exact", FeatureType: interfaces.PropertyFeatureType_Keyword, IsNative: true, Config: map[string]any{"ignore_above": 256}},
			},
		}
		alias := &interfaces.Property{
			Name: "title_exact_alias", OriginalName: "physical.alias", OriginalType: "alias",
			Type: interfaces.DataType_String, Attributes: map[string]any{"path": "physical.title.exact"},
		}
		schema := []*interfaces.Property{target, alias}
		fields := map[string]*interfaces.Property{target.Name: target, alias.Name: alias}
		mapping := map[string]interfaces.IndexFieldMeta{
			alias.OriginalName: {Type: "alias", Attributes: alias.Attributes},
			target.OriginalName: {
				Type: "text",
				SubFields: []interfaces.IndexSubFieldMeta{
					{Name: "short", Type: "keyword", Attributes: map[string]any{"ignore_above": 8}},
					{Name: "exact", Type: "keyword", Attributes: map[string]any{"ignore_above": 256}},
				},
			},
		}
		atLimit := strings.Repeat("😀", 128)
		aboveLimit := atLimit + "x"
		for _, tc := range []struct {
			name      string
			operation string
			value     any
			want      map[string]any
		}{
			{"equal at limit", filter_condition.OperationEqual, atLimit, map[string]any{"term": map[string]any{alias.OriginalName: atLimit}}},
			{"equal above limit", filter_condition.OperationEqual, aboveLimit, nil},
			{"in with value above limit", filter_condition.OperationIn, []any{"short", aboveLimit}, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := &interfaces.FilterCondCfg{
					Field: alias.Name, Operation: tc.operation, ValueFrom: interfaces.ValueFrom_Const, Value: tc.value,
				}
				cond, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
				require.NoError(t, err)

				dsl, err := conn.ConvertFilterCondition(cond, schema, mapping)

				if tc.want != nil {
					require.NoError(t, err)
					assert.Equal(t, tc.want, dsl)
					return
				}
				var limitErr *interfaces.KeywordLimitError
				require.ErrorAs(t, err, &limitErr)
				assert.Equal(t, alias.Name, limitErr.Field)
				assert.Equal(t, 256, limitErr.Limit)
				assert.Nil(t, dsl)
			})
		}
		t.Run("missing alias mapping fails validation", func(t *testing.T) {
			condition, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{
				Field: alias.Name, Operation: filter_condition.OperationEqual, ValueFrom: interfaces.ValueFrom_Const, Value: "abc",
			}, fields)
			require.NoError(t, err)
			dsl, err := conn.ConvertFilterCondition(condition, schema, nil)
			require.ErrorContains(t, err, "missing stored source index alias mapping")
			assert.Nil(t, dsl)
		})
		t.Run("uses the supplied mapping without modifying it", func(t *testing.T) {
			mapping := map[string]interfaces.IndexFieldMeta{
				alias.OriginalName: {Type: "alias", Attributes: alias.Attributes},
				target.OriginalName: {
					Type: "text",
					SubFields: []interfaces.IndexSubFieldMeta{
						{Name: "exact", Type: "keyword", Attributes: map[string]any{"ignore_above": 4}},
					},
				},
			}
			cond, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{
				Field: alias.Name, Operation: filter_condition.OperationEqual, ValueFrom: interfaces.ValueFrom_Const, Value: "abcde",
			}, fields)
			require.NoError(t, err)

			children := []interfaces.FilterCondition{cond}
			for _, tc := range []struct {
				name      string
				condition interfaces.FilterCondition
			}{
				{"direct", cond},
				{"and", &filter_condition.AndCond{SubConds: children}},
				{"or", &filter_condition.OrCond{SubConds: children}},
				{"knn", &filter_condition.KnnVectorCond{
					Cfg:             &interfaces.FilterCondCfg{Value: []any{0.5}},
					FilterFieldName: "embedding",
					SubConds:        children,
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					dsl, err := conn.ConvertFilterCondition(tc.condition, schema, mapping)
					var limitErr *interfaces.KeywordLimitError
					require.ErrorAs(t, err, &limitErr)
					assert.Equal(t, alias.Name, limitErr.Field)
					assert.Equal(t, 4, limitErr.Limit)
					assert.Nil(t, dsl)
					assert.NotContains(t, mapping, "physical.title.exact")
				})
			}
		})
	})
	t.Run("native keyword fields use their own ignore_above", func(t *testing.T) {
		limited := &interfaces.Property{
			Name: "code", OriginalName: "physical.code", Type: interfaces.DataType_String, OriginalType: "keyword",
			Attributes: map[string]any{"ignore_above": json.Number("4")},
		}
		alias := &interfaces.Property{
			Name: "code_alias", OriginalName: "physical.alias", Type: interfaces.DataType_String, OriginalType: "alias",
			Attributes: map[string]any{"path": limited.OriginalName},
		}
		zeroLimit := &interfaces.Property{
			Name: "empty_code", OriginalName: "physical.empty_code", Type: interfaces.DataType_String, OriginalType: "keyword",
			Attributes: map[string]any{"ignore_above": json.Number("0")},
		}
		zeroLimitAlias := &interfaces.Property{
			Name: "empty_code_alias", OriginalName: "physical.empty_code_alias", Type: interfaces.DataType_String, OriginalType: "alias",
			Attributes: map[string]any{"path": zeroLimit.OriginalName},
		}
		withChild := &interfaces.Property{
			Name: "reference", OriginalName: "physical.reference", Type: interfaces.DataType_String, OriginalType: "keyword",
			Features: []interfaces.PropertyFeature{
				{FeatureName: "short", FeatureType: interfaces.PropertyFeatureType_Keyword, IsNative: true, Config: map[string]any{"ignore_above": 1}},
			},
		}
		schema := []*interfaces.Property{limited, alias, zeroLimit, zeroLimitAlias, withChild}
		fields := map[string]*interfaces.Property{
			limited.Name:        limited,
			alias.Name:          alias,
			zeroLimit.Name:      zeroLimit,
			zeroLimitAlias.Name: zeroLimitAlias,
			withChild.Name:      withChild,
		}
		mapping := map[string]interfaces.IndexFieldMeta{
			alias.OriginalName:          {Type: "alias", Attributes: alias.Attributes},
			limited.OriginalName:        {Type: "keyword", Attributes: limited.Attributes},
			zeroLimitAlias.OriginalName: {Type: "alias", Attributes: zeroLimitAlias.Attributes},
			zeroLimit.OriginalName:      {Type: "keyword", Attributes: zeroLimit.Attributes},
		}
		connector := &OpenSearchConnector{}
		for _, tc := range []struct {
			name      string
			field     *interfaces.Property
			value     string
			wantLimit *int
		}{
			{name: "root at limit", field: limited, value: "😀😀"},
			{name: "root above limit", field: limited, value: "😀😀x", wantLimit: new(4)},
			{name: "alias above limit", field: alias, value: "😀😀x", wantLimit: new(4)},
			{name: "root at zero limit", field: zeroLimit, value: ""},
			{name: "root above zero limit", field: zeroLimit, value: "x", wantLimit: new(0)},
			{name: "alias above zero limit", field: zeroLimitAlias, value: "x", wantLimit: new(0)},
			{name: "longer than unrelated child limit", field: withChild, value: "long-value"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := &interfaces.FilterCondCfg{
					Field: tc.field.Name, Operation: filter_condition.OperationEqual,
					ValueFrom: interfaces.ValueFrom_Const, Value: tc.value,
				}
				condition, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
				require.NoError(t, err)

				dsl, err := connector.ConvertFilterCondition(condition, schema, mapping)
				if tc.wantLimit != nil {
					var limitErr *interfaces.KeywordLimitError
					require.ErrorAs(t, err, &limitErr)
					assert.Equal(t, tc.field.Name, limitErr.Field)
					assert.Equal(t, *tc.wantLimit, limitErr.Limit)
					assert.Nil(t, dsl)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, map[string]any{"term": map[string]any{tc.field.OriginalName: tc.value}}, dsl)
			})
		}
	})
	conn := &OpenSearchConnector{}
	schema := opensearchConditionSchema()
	t.Run("rejects numeric boolean predicates", func(t *testing.T) {
		for _, operation := range []string{filter_condition.OperationTrue, filter_condition.OperationFalse} {
			condition := mustOSCondition(t, osConstCfg("age", operation, nil))
			got, err := conn.ConvertFilterCondition(condition, schema, nil)
			require.ErrorContains(t, err, "requires BOOLEAN")
			assert.Nil(t, got)
		}
	})
	tests := []struct {
		name string
		cfg  *interfaces.FilterCondCfg
		want map[string]any
	}{
		{
			name: "equal string uses keyword field",
			cfg:  osConstCfg("name", filter_condition.OperationEqual, "alice"),
			want: map[string]any{"term": map[string]any{"name": "alice"}},
		},
		{
			name: "equal text uses keyword subfield",
			cfg:  osConstCfg("body", filter_condition.OperationEqual, "hello"),
			want: map[string]any{"term": map[string]any{"body.user-defined-keyword-name": "hello"}},
		},
		{
			name: "not equal excludes unindexed values",
			cfg:  osConstCfg("name", filter_condition.OperationNotEqual, "alice"),
			want: map[string]any{
				"bool": map[string]any{
					"filter": map[string]any{"exists": map[string]any{"field": "name"}},
					"must_not": map[string]any{
						"term": map[string]any{"name": "alice"},
					},
				},
			},
		},
		{
			name: "gt builds range",
			cfg:  osConstCfg("age", filter_condition.OperationGt, 18),
			want: map[string]any{"range": map[string]any{"age": map[string]any{"gt": 18}}},
		},
		{
			name: "in builds terms",
			cfg:  osConstCfg("name", filter_condition.OperationIn, []any{"alice", "bob"}),
			want: map[string]any{"terms": map[string]any{"name": []any{"alice", "bob"}}},
		},
		{
			name: "like matches the complete pattern",
			cfg:  osConstCfg("name", filter_condition.OperationLike, "ali"),
			want: map[string]any{"wildcard": map[string]any{"name": "ali"}},
		},
		{
			name: "like escapes wildcard metacharacters in the value",
			cfg:  osConstCfg("name", filter_condition.OperationLike, `a*b?c`),
			want: map[string]any{"wildcard": map[string]any{"name": `a\*b\?c`}},
		},
		{
			name: "like treats an escaped percent as a literal character",
			cfg:  osConstCfg("name", filter_condition.OperationLike, `50\%`),
			want: map[string]any{"wildcard": map[string]any{"name": "50%"}},
		},
		{
			name: "range uses inclusive bounds",
			cfg:  osConstCfg("age", filter_condition.OperationRange, []any{18, 30}),
			want: map[string]any{"range": map[string]any{"age": map[string]any{"gte": 18, "lte": 30}}},
		},
		{
			name: "between uses inclusive bounds",
			cfg:  osConstCfg("created_at", filter_condition.OperationBetween, []any{"2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"}),
			want: map[string]any{"range": map[string]any{"created_at": map[string]any{"gte": "2026-01-01T00:00:00.000000000Z", "lte": "2026-01-02T00:00:00.000000000Z", "format": "strict_date_optional_time_nanos"}}},
		},
		{
			name: "not null builds exists",
			cfg:  osConstCfg("name", filter_condition.OperationNotNull, nil),
			want: map[string]any{"exists": map[string]any{"field": "name"}},
		},
		{
			name: "boolean equal true keeps term semantics",
			cfg:  osConstCfg("is_active", filter_condition.OperationEqual, true),
			want: map[string]any{"term": map[string]any{"is_active": true}},
		},
		{
			name: "boolean equal false keeps term semantics",
			cfg:  osConstCfg("is_active", filter_condition.OperationEqual, false),
			want: map[string]any{"term": map[string]any{"is_active": false}},
		},
		{
			name: "boolean null keeps missing value semantics",
			cfg:  osConstCfg("is_active", filter_condition.OperationNull, nil),
			want: map[string]any{"bool": map[string]any{"must_not": map[string]any{"exists": map[string]any{"field": "is_active"}}}},
		},
		{
			name: "boolean not null keeps exists semantics",
			cfg:  osConstCfg("is_active", filter_condition.OperationNotNull, nil),
			want: map[string]any{"exists": map[string]any{"field": "is_active"}},
		},
		{
			name: "boolean exist keeps exists semantics",
			cfg:  osConstCfg("is_active", filter_condition.OperationExist, nil),
			want: map[string]any{"exists": map[string]any{"field": "is_active"}},
		},
		{
			name: "boolean not exist keeps missing value semantics",
			cfg:  osConstCfg("is_active", filter_condition.OperationNotExist, nil),
			want: map[string]any{"bool": map[string]any{"must_not": map[string]any{"exists": map[string]any{"field": "is_active"}}}},
		},
		{
			name: "true builds boolean term",
			cfg:  osConstCfg("is_active", filter_condition.OperationTrue, nil),
			want: map[string]any{"term": map[string]any{"is_active": true}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cond := mustOSCondition(t, tt.cfg)

			got, err := conn.ConvertFilterCondition(cond, schema, nil)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("convert filter condition composite dsl", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		schema := opensearchConditionSchema()

		andCond := mustOSCondition(t, &interfaces.FilterCondCfg{
			Operation: filter_condition.OperationAnd,
			SubConds: []*interfaces.FilterCondCfg{
				osConstCfg("name", filter_condition.OperationEqual, "alice"),
				osConstCfg("age", filter_condition.OperationGte, 18),
			},
		})

		got, err := conn.ConvertFilterCondition(andCond, schema, nil)

		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"bool": map[string]any{
				"must": []map[string]any{
					{"term": map[string]any{"name": "alice"}},
					{"range": map[string]any{"age": map[string]any{"gte": 18}}},
				},
			},
		}, got)

		orCond := mustOSCondition(t, &interfaces.FilterCondCfg{
			Operation: filter_condition.OperationOr,
			SubConds: []*interfaces.FilterCondCfg{
				osConstCfg("name", filter_condition.OperationEqual, "alice"),
				osConstCfg("name", filter_condition.OperationEqual, "bob"),
			},
		})

		got, err = conn.ConvertFilterCondition(orCond, schema, nil)

		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"bool": map[string]any{
				"should": []map[string]any{
					{"term": map[string]any{"name": "alice"}},
					{"term": map[string]any{"name": "bob"}},
				},
				"minimum_should_match": 1,
			},
		}, got)
	})

	t.Run("convert filter condition fulltext dsl", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		schema := opensearchConditionSchema()

		matchCond := mustOSCondition(t, &interfaces.FilterCondCfg{
			Operation: filter_condition.OperationMatch,
			ValueFrom: interfaces.ValueFrom_Const,
			Value:     "hello",
			RemainCfg: map[string]any{"fields": []any{"name", "body"}},
		})

		got, err := conn.ConvertFilterCondition(matchCond, schema, nil)

		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"bool": map[string]any{
				"should": []map[string]any{
					{"match": map[string]any{"name.user-defined-fulltext-name": "hello"}},
					{"match": map[string]any{"body": "hello"}},
				},
				"minimum_should_match": 1,
			},
		}, got)

		multiMatchCond := mustOSCondition(t, &interfaces.FilterCondCfg{
			Operation: filter_condition.OperationMultiMatch,
			ValueFrom: interfaces.ValueFrom_Const,
			Value:     "hello",
			RemainCfg: map[string]any{
				"fields":     []any{"name", "body"},
				"match_type": "best_fields",
			},
		})

		got, err = conn.ConvertFilterCondition(multiMatchCond, schema, nil)

		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"multi_match": map[string]any{
				"query":  "hello",
				"fields": []string{"name.user-defined-fulltext-name", "body"},
				"type":   "best_fields",
			},
		}, got)
	})

	t.Run("convert filter condition knn vector dsl", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		schema := opensearchConditionSchema()
		cfg := &interfaces.FilterCondCfg{
			Field:     "embedding",
			Operation: filter_condition.OperationKnnVector,
			ValueFrom: interfaces.ValueFrom_Const,
			Value:     []float32{0.1, 0.2},
			RemainCfg: map[string]any{"limit_key": "k", "limit_value": 3},
			SubConds: []*interfaces.FilterCondCfg{
				osConstCfg("is_active", filter_condition.OperationTrue, nil),
			},
		}
		cond := mustOSCondition(t, cfg)

		got, err := conn.ConvertFilterCondition(cond, schema, nil)

		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"knn": map[string]any{
				"embedding": map[string]any{
					"vector": []float32{0.1, 0.2},
					"k":      3,
					"filter": map[string]any{
						"bool": map[string]any{
							"must": []map[string]any{
								{"term": map[string]any{"is_active": true}},
							},
						},
					},
				},
			},
		}, got)
	})

	t.Run("uses direct k when limit key is absent", func(t *testing.T) {
		cfg := &interfaces.FilterCondCfg{
			Field:     "embedding",
			Operation: filter_condition.OperationKnnVector,
			ValueFrom: interfaces.ValueFrom_Const,
			Value:     []float32{0.1, 0.2},
			RemainCfg: map[string]any{"k": 50},
		}

		got, err := conn.ConvertFilterCondition(mustOSCondition(t, cfg), schema, nil)

		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"knn": map[string]any{
				"embedding": map[string]any{
					"vector": []float32{0.1, 0.2},
					"k":      50,
				},
			},
		}, got)
	})
}

func TestOpenSearchConnectorConvertFilterConditionNotEqual(t *testing.T) {
	conn := &OpenSearchConnector{}
	t.Run("constant comparisons exclude unindexed values", func(t *testing.T) {
		tests := []struct {
			name       string
			field      *interfaces.Property
			value      any
			exactField string
			match      map[string]any
		}{
			{"boolean true", &interfaces.Property{Name: "flag", OriginalName: "flag", Type: interfaces.DataType_Boolean}, true, "flag", map[string]any{"term": map[string]any{"flag": true}}},
			{"boolean false", &interfaces.Property{Name: "flag", OriginalName: "flag", Type: interfaces.DataType_Boolean}, false, "flag", map[string]any{"term": map[string]any{"flag": false}}},
			{"physical boolean name", &interfaces.Property{Name: "flag", OriginalName: "physical_flag", Type: interfaces.DataType_Boolean}, true, "physical_flag", map[string]any{"term": map[string]any{"physical_flag": true}}},
			{"integer", &interfaces.Property{Name: "age", OriginalName: "age", Type: interfaces.DataType_Integer}, 18, "age", map[string]any{"term": map[string]any{"age": 18}}},
			{"string with keyword limit", &interfaces.Property{Name: "name", OriginalName: "name", Type: interfaces.DataType_String, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{"ignore_above": 256}}}}, "alice", "name", map[string]any{"term": map[string]any{"name": "alice"}}},
			{
				name: "text keyword subfield with length limit",
				field: &interfaces.Property{Name: "body", OriginalName: "physical_body", Type: interfaces.DataType_Text,
					Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Keyword, FeatureName: "raw", Config: map[string]any{"ignore_above": 256}}}},
				value: "hello", exactField: "physical_body.raw", match: map[string]any{"term": map[string]any{"physical_body.raw": "hello"}},
			},
			{"datetime", &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime}, "2026-10-19T00:00:00Z", "created",
				map[string]any{"range": map[string]any{"created": map[string]any{"gte": "2026-10-19T00:00:00.000000000Z", "lte": "2026-10-19T00:00:00.000000000Z", "format": "strict_date_optional_time_nanos"}}}},
			{"time", &interfaces.Property{Name: "clock", OriginalName: "clock", Type: interfaces.DataType_Time}, "12:00:00", "clock",
				map[string]any{"terms": map[string]any{"clock": []any{"12:00:00", "12:00:00.0", "12:00:00.00", "12:00:00.000", "12:00:00.0000", "12:00:00.00000", "12:00:00.000000", "12:00:00.0000000", "12:00:00.00000000", "12:00:00.000000000"}}}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				for _, operation := range []string{"!=", "not_eq"} {
					cfg := osConstCfg(tc.field.Name, operation, tc.value)
					cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, map[string]*interfaces.Property{tc.field.Name: tc.field})
					require.NoError(t, err)
					got, err := conn.ConvertFilterCondition(cond, []*interfaces.Property{tc.field}, nil)
					require.NoError(t, err)
					// NULL 和缺失字段都没有索引值，必须在同一个子条件内排除。
					assert.Equal(t, map[string]any{"bool": map[string]any{
						"filter":   map[string]any{"exists": map[string]any{"field": tc.exactField}},
						"must_not": tc.match,
					}}, got, operation)
					assert.Equal(t, tc.value, cfg.Value)
				}
			})
		}
	})

	t.Run("nested and or keep the existence guard on the inequality branch", func(t *testing.T) {
		cfg := &interfaces.FilterCondCfg{Operation: "and", SubConds: []*interfaces.FilterCondCfg{
			osConstCfg("age", ">=", 18),
			{Operation: "or", SubConds: []*interfaces.FilterCondCfg{
				osConstCfg("is_active", "!=", true),
				osConstCfg("is_active", "null", nil),
			}},
		}}
		cond := mustOSCondition(t, cfg)
		got, err := conn.ConvertFilterCondition(cond, opensearchConditionSchema(), nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"bool": map[string]any{"must": []map[string]any{
			{"range": map[string]any{"age": map[string]any{"gte": 18}}},
			{"bool": map[string]any{"minimum_should_match": 1, "should": []map[string]any{
				{"bool": map[string]any{
					"filter":   map[string]any{"exists": map[string]any{"field": "is_active"}},
					"must_not": map[string]any{"term": map[string]any{"is_active": true}},
				}},
				{"bool": map[string]any{"must_not": map[string]any{"exists": map[string]any{"field": "is_active"}}}},
			}}},
		}}}, got)
	})
}

func TestOpenSearchConnectorConvertFilterConditionNotIn(t *testing.T) {
	conn := &OpenSearchConnector{}
	for _, tc := range []struct {
		name       string
		field      *interfaces.Property
		values     []any
		exactField string
	}{
		{"boolean true", &interfaces.Property{Name: "flag", OriginalName: "flag", Type: interfaces.DataType_Boolean}, []any{true}, "flag"},
		{"boolean false", &interfaces.Property{Name: "flag", OriginalName: "flag", Type: interfaces.DataType_Boolean}, []any{false}, "flag"},
		{"both boolean values", &interfaces.Property{Name: "flag", OriginalName: "flag", Type: interfaces.DataType_Boolean}, []any{true, false}, "flag"},
		{"physical integer name", &interfaces.Property{Name: "age", OriginalName: "physical_age", Type: interfaces.DataType_Integer}, []any{18, 30}, "physical_age"},
		{"string with keyword limit", &interfaces.Property{Name: "name", OriginalName: "name", Type: interfaces.DataType_String,
			Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{"ignore_above": 256}}}}, []any{"alice", "bob"}, "name"},
		{"text keyword subfield with length limit", &interfaces.Property{Name: "body", OriginalName: "physical_body", Type: interfaces.DataType_Text,
			Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Keyword, FeatureName: "raw", Config: map[string]any{"ignore_above": 256}}}}, []any{"hello", "world"}, "physical_body.raw"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := osConstCfg(tc.field.Name, "not_in", tc.values)
			condition, err := filter_condition.NewFilterCondition(t.Context(), cfg, map[string]*interfaces.Property{tc.field.Name: tc.field})
			require.NoError(t, err)
			got, err := conn.ConvertFilterCondition(condition, []*interfaces.Property{tc.field}, nil)
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"bool": map[string]any{
				"filter":   map[string]any{"exists": map[string]any{"field": tc.exactField}},
				"must_not": map[string]any{"terms": map[string]any{tc.exactField: tc.values}},
			}}, got)
			assert.Equal(t, tc.values, cfg.Value)
		})
	}

	t.Run("nested and or keep explicit null alternatives", func(t *testing.T) {
		cfg := &interfaces.FilterCondCfg{Operation: "and", SubConds: []*interfaces.FilterCondCfg{
			osConstCfg("age", ">=", 18),
			{Operation: "or", SubConds: []*interfaces.FilterCondCfg{
				osConstCfg("name", "not_in", []any{"alice", "bob"}),
				osConstCfg("name", "null", nil),
			}},
		}}
		got, err := conn.ConvertFilterCondition(mustOSCondition(t, cfg), opensearchConditionSchema(), nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"bool": map[string]any{"must": []map[string]any{
			{"range": map[string]any{"age": map[string]any{"gte": 18}}},
			{"bool": map[string]any{"minimum_should_match": 1, "should": []map[string]any{
				{"bool": map[string]any{
					"filter":   map[string]any{"exists": map[string]any{"field": "name"}},
					"must_not": map[string]any{"terms": map[string]any{"name": []any{"alice", "bob"}}},
				}},
				{"bool": map[string]any{"must_not": map[string]any{"exists": map[string]any{"field": "name"}}}},
			}}},
		}}}, got)
	})
}

func TestOpenSearchConnectorConvertFilterConditionEqual(t *testing.T) {
	t.Run("uses each field's own keyword name for field comparison", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		schema := []*interfaces.Property{
			{Name: "left", OriginalName: "left", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{
				FeatureName: "raw", FeatureType: interfaces.PropertyFeatureType_Keyword,
			}}},
			{Name: "right", OriginalName: "right", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{
				FeatureName: "exact", FeatureType: interfaces.PropertyFeatureType_Keyword,
			}}},
		}
		fields := map[string]*interfaces.Property{"left": schema[0], "right": schema[1]}
		for _, operation := range []string{filter_condition.OperationEqual, filter_condition.OperationNotEqual} {
			cfg := &interfaces.FilterCondCfg{
				Field: "left", Operation: operation,
				ValueFrom: interfaces.ValueFrom_Field, Value: "right",
			}
			cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, fields)
			require.NoError(t, err)

			got, err := conn.ConvertFilterCondition(cond, schema, nil)

			require.NoError(t, err)
			operator := "=="
			if operation == filter_condition.OperationNotEqual {
				operator = "!="
			}
			assert.Equal(t, map[string]any{
				"script": map[string]any{"script": map[string]any{
					"source": "doc.containsKey(params.left) && doc.containsKey(params.right) && doc[params.left].size() > 0 && doc[params.right].size() > 0 && doc[params.left].value " + operator + " doc[params.right].value",
					"params": map[string]any{
						"left":  "left.raw",
						"right": "right.exact",
					},
				}},
			}, got)
		}
	})

	t.Run("passes custom keyword names as script parameters", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		schema := []*interfaces.Property{
			{Name: "left", OriginalName: "left", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{
				FeatureName: "ra'w", FeatureType: interfaces.PropertyFeatureType_Keyword,
			}}},
			{Name: "right", OriginalName: "right", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{
				FeatureName: "ex'act", FeatureType: interfaces.PropertyFeatureType_Keyword,
			}}},
		}
		fields := map[string]*interfaces.Property{"left": schema[0], "right": schema[1]}
		cfg := &interfaces.FilterCondCfg{
			Field: "left", Operation: filter_condition.OperationEqual,
			ValueFrom: interfaces.ValueFrom_Field, Value: "right",
		}
		cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, fields)
		require.NoError(t, err)

		got, err := conn.ConvertFilterCondition(cond, schema, nil)

		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"script": map[string]any{"script": map[string]any{
				"source": "doc.containsKey(params.left) && doc.containsKey(params.right) && doc[params.left].size() > 0 && doc[params.right].size() > 0 && doc[params.left].value == doc[params.right].value",
				"params": map[string]any{
					"left":  "left.ra'w",
					"right": "right.ex'act",
				},
			}},
		}, got)
	})

	t.Run("uses default keyword name when feature name is empty", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		cond := mustOSCondition(t, osConstCfg("body", filter_condition.OperationEqual, "hello"))
		schema := opensearchConditionSchema()
		schema[1].Features[0].FeatureName = ""

		got, err := conn.ConvertFilterCondition(cond, schema, nil)

		require.NoError(t, err)
		assert.Equal(t, map[string]any{"term": map[string]any{"body.keyword": "hello"}}, got)
	})

	t.Run("uses discovered keyword physical name", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		cond := mustOSCondition(t, osConstCfg("body", filter_condition.OperationEqual, "hello"))
		schema := opensearchConditionSchema()
		schema[1].Features[0] = interfaces.PropertyFeature{
			FeatureName: "body.raw",
			FeatureType: interfaces.PropertyFeatureType_Keyword,
			IsNative:    true,
		}

		got, err := conn.ConvertFilterCondition(cond, schema, nil)

		require.NoError(t, err)
		assert.Equal(t, map[string]any{"term": map[string]any{"body.raw": "hello"}}, got)
	})

	t.Run("treats keyword feature matching property name as a subfield", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		cond := mustOSCondition(t, osConstCfg("body", filter_condition.OperationEqual, "hello"))
		schema := opensearchConditionSchema()
		schema[1].Features[0].FeatureName = "body"

		got, err := conn.ConvertFilterCondition(cond, schema, nil)

		require.NoError(t, err)
		assert.Equal(t, map[string]any{"term": map[string]any{"body.body": "hello"}}, got)
	})

	t.Run("rejects text field without keyword feature", func(t *testing.T) {
		conn := &OpenSearchConnector{}

		cond := mustOSCondition(t, osConstCfg("body", filter_condition.OperationEqual, "hello"))
		got, err := conn.ConvertFilterCondition(cond, []*interfaces.Property{
			{
				Name:         "body",
				OriginalName: "body",
				Type:         interfaces.DataType_Text,
			},
		}, nil)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.ErrorContains(t, err, "no keyword feature")
		var buildErr *interfaces.ConditionBuildError
		require.ErrorAs(t, err, &buildErr)
	})

	t.Run("rejects exact text values above keyword ignore_above", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		cond := mustOSCondition(t, osConstCfg("body", filter_condition.OperationEqual, strings.Repeat("字", 257)))
		schema := opensearchConditionSchema()
		schema[1].Features[0].Config = map[string]any{"ignore_above": 256}

		got, err := conn.ConvertFilterCondition(cond, schema, nil)

		require.Error(t, err)
		assert.Nil(t, got)
		assert.ErrorContains(t, err, "exceeds keyword ignore_above 256")
		var limitErr *interfaces.KeywordLimitError
		require.ErrorAs(t, err, &limitErr)
		assert.Equal(t, "body", limitErr.Field)
		assert.Equal(t, 256, limitErr.Limit)
		var buildErr *interfaces.ConditionBuildError
		require.ErrorAs(t, err, &buildErr)
	})

	t.Run("rejects exact string values above keyword ignore_above", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		cond := mustOSCondition(t, osConstCfg("name", filter_condition.OperationEqual, "abcdef"))
		schema := opensearchConditionSchema()
		schema[0].Features = append(schema[0].Features, interfaces.PropertyFeature{
			FeatureName: interfaces.LocalIndexKeywordSubfieldName,
			FeatureType: interfaces.PropertyFeatureType_Keyword,
			Config:      map[string]any{"ignore_above": 5},
		})

		got, err := conn.ConvertFilterCondition(cond, schema, nil)

		require.Error(t, err)
		assert.Nil(t, got)
		assert.ErrorContains(t, err, "exceeds keyword ignore_above 5")
		var buildErr *interfaces.ConditionBuildError
		require.ErrorAs(t, err, &buildErr)
	})

	t.Run("uses the physical name for keyword limits and reports the public name", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		cond := mustOSCondition(t, osConstCfg("body", filter_condition.OperationEqual, strings.Repeat("字", 257))).(*filter_condition.EqualCond)
		cond.Lfield.OriginalName = "physical.body"
		schema := opensearchConditionSchema()
		schema[1].OriginalName = "physical.body"
		schema[1].Features[0].Config = map[string]any{"ignore_above": 256}

		got, err := conn.ConvertFilterCondition(cond, schema, nil)

		require.Error(t, err)
		assert.Nil(t, got)
		assert.ErrorContains(t, err, "exceeds keyword ignore_above 256")
		var limitErr *interfaces.KeywordLimitError
		require.ErrorAs(t, err, &limitErr)
		assert.Equal(t, "body", limitErr.Field)
		assert.Equal(t, 256, limitErr.Limit)
		var buildErr *interfaces.ConditionBuildError
		require.ErrorAs(t, err, &buildErr)
	})

	t.Run("counts supplementary characters as UTF-16 code units", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		cond := mustOSCondition(t, osConstCfg("body", filter_condition.OperationEqual, "😀"))
		schema := opensearchConditionSchema()
		schema[1].Features[0].Config = map[string]any{"ignore_above": int32(1)}

		got, err := conn.ConvertFilterCondition(cond, schema, nil)

		require.Error(t, err)
		assert.Nil(t, got)
		assert.ErrorContains(t, err, "exceeds keyword ignore_above 1")
	})
}

func TestOpenSearchConnectorConvertFilterConditionOrderedFieldComparison(t *testing.T) {
	conn := &OpenSearchConnector{}
	schema := []*interfaces.Property{
		{Name: "left", OriginalName: "le'ft", Type: interfaces.DataType_Integer},
		{Name: "right", OriginalName: "ri'ght", Type: interfaces.DataType_Integer},
	}
	fields := map[string]*interfaces.Property{"left": schema[0], "right": schema[1]}
	tests := []struct {
		operation string
		operator  string
	}{
		{operation: filter_condition.OperationGt, operator: ">"},
		{operation: filter_condition.OperationGte, operator: ">="},
		{operation: filter_condition.OperationLt, operator: "<"},
		{operation: filter_condition.OperationLte, operator: "<="},
	}

	for _, tt := range tests {
		t.Run(tt.operation, func(t *testing.T) {
			cfg := &interfaces.FilterCondCfg{
				Field:     "left",
				Operation: tt.operation,
				ValueFrom: interfaces.ValueFrom_Field,
				Value:     "right",
			}
			cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, fields)
			require.NoError(t, err)

			got, err := conn.ConvertFilterCondition(cond, schema, nil)

			require.NoError(t, err)
			assert.Equal(t, map[string]any{
				"script": map[string]any{"script": map[string]any{
					"source": "doc.containsKey(params.left) && doc.containsKey(params.right) && doc[params.left].size() > 0 && doc[params.right].size() > 0 && doc[params.left].value " + tt.operator + " doc[params.right].value",
					"params": map[string]any{
						"left":  "le'ft",
						"right": "ri'ght",
					},
				}},
			}, got)
		})
	}
}

func TestOpenSearchConnectorConvertFilterConditionAnd(t *testing.T) {
	t.Run("rejects non and condition", func(t *testing.T) {
		conn := &OpenSearchConnector{}
		schema := opensearchConditionSchema()

		got, err := conn.convertFilterConditionAnd(&filter_condition.EqualCond{}, schema, nil)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.ErrorContains(t, err, "condition is not")
	})
}

func mustOSCondition(t *testing.T, cfg *interfaces.FilterCondCfg) interfaces.FilterCondition {
	t.Helper()

	cond, err := filter_condition.NewFilterCondition(context.Background(), cfg, opensearchConditionFieldsMap())
	require.NoError(t, err)
	require.NotNil(t, cond)
	return cond
}

func osConstCfg(name string, op string, value any) *interfaces.FilterCondCfg {
	return &interfaces.FilterCondCfg{
		Field:     name,
		Operation: op,
		ValueFrom: interfaces.ValueFrom_Const,
		Value:     value,
	}
}

func opensearchConditionFieldsMap() map[string]*interfaces.Property {
	fields := map[string]*interfaces.Property{}
	for _, prop := range opensearchConditionSchema() {
		cp := *prop
		fields[prop.Name] = &cp
	}
	return fields
}

func opensearchConditionSchema() []*interfaces.Property {
	return []*interfaces.Property{
		{
			Name:         "name",
			OriginalName: "name",
			Type:         interfaces.DataType_String,
			Features: []interfaces.PropertyFeature{
				{FeatureName: "user-defined-fulltext-name", FeatureType: interfaces.PropertyFeatureType_Fulltext},
			},
		},
		{
			Name:         "body",
			OriginalName: "body",
			Type:         interfaces.DataType_Text,
			Features: []interfaces.PropertyFeature{
				{FeatureName: "user-defined-keyword-name", FeatureType: interfaces.PropertyFeatureType_Keyword},
			},
		},
		{Name: "age", OriginalName: "age", Type: interfaces.DataType_Integer},
		{Name: "created_at", OriginalName: "created_at", Type: interfaces.DataType_Datetime},
		{Name: "is_active", OriginalName: "is_active", Type: interfaces.DataType_Boolean},
		{Name: "embedding", OriginalName: "embedding", Type: interfaces.DataType_Vector},
	}
}

func TestFulltextFieldName(t *testing.T) {
	t.Run("fulltext field name string uses subfield", func(t *testing.T) {
		prop := &interfaces.Property{
			Name:         "team_name",
			OriginalName: "team_name",
			Type:         interfaces.DataType_String,
			Features: []interfaces.PropertyFeature{
				{FeatureName: "user-defined-name", FeatureType: interfaces.PropertyFeatureType_Fulltext},
			},
		}

		assert.Equal(t, "team_name.user-defined-name", fulltextFieldName(prop))
	})

	t.Run("fulltext field name accepts discovered physical name", func(t *testing.T) {
		prop := &interfaces.Property{
			Name:         "teamName",
			OriginalName: "team_name",
			Type:         interfaces.DataType_String,
			Features: []interfaces.PropertyFeature{
				{FeatureName: "team_name.analyzed", FeatureType: interfaces.PropertyFeatureType_Fulltext, IsNative: true},
			},
		}

		assert.Equal(t, "team_name.analyzed", fulltextFieldName(prop))
	})

	t.Run("fulltext feature matching property name remains a subfield", func(t *testing.T) {
		prop := &interfaces.Property{
			Name:         "team_name",
			OriginalName: "team_name",
			Type:         interfaces.DataType_String,
			Features: []interfaces.PropertyFeature{
				{FeatureName: "team_name", FeatureType: interfaces.PropertyFeatureType_Fulltext},
			},
		}

		assert.Equal(t, "team_name.team_name", fulltextFieldName(prop))
	})

	t.Run("fulltext field name text uses bare name", func(t *testing.T) {
		prop := &interfaces.Property{Name: "body", OriginalName: "body", Type: interfaces.DataType_Text}

		assert.Equal(t, "body", fulltextFieldName(prop))
	})

	t.Run("fulltext field name uses default when feature name is empty", func(t *testing.T) {
		prop := &interfaces.Property{
			Name:         "team_name",
			OriginalName: "team_name",
			Type:         interfaces.DataType_String,
			Features: []interfaces.PropertyFeature{
				{FeatureType: interfaces.PropertyFeatureType_Fulltext},
			},
		}

		assert.Equal(t, "team_name.fulltext", fulltextFieldName(prop))
	})

	t.Run("fulltext field name string no fulltext bare name", func(t *testing.T) {
		prop := &interfaces.Property{Name: "code", OriginalName: "code", Type: interfaces.DataType_String}

		assert.Equal(t, "code", fulltextFieldName(prop))
	})
}

func TestOpenSearchConnectorExactMatchName(t *testing.T) {
	conn := &OpenSearchConnector{}
	schema := []*interfaces.Property{{Name: "id", OriginalName: "physical_id", Type: interfaces.DataType_Integer}, {Name: "order.items", OriginalName: "order.items", Type: interfaces.DataType_String}}
	for _, originalName := range []string{"missing", "payload.id", "physical_id.child"} {
		field, err := conn.exactMatchName(originalName, schema)
		require.Error(t, err)
		assert.Empty(t, field)
		assert.Contains(t, err.Error(), "not found")
	}
	for _, originalName := range []string{"physical_id", "order.items"} {
		field, err := conn.exactMatchName(originalName, schema)
		require.NoError(t, err)
		assert.Equal(t, originalName, field)
	}
}

func TestValidateKeywordValues(t *testing.T) {
	for _, typ := range []string{interfaces.DataType_String, interfaces.DataType_Text} {
		for _, tc := range []struct {
			name     string
			value    any
			rejected bool
		}{
			{"at ASCII limit", strings.Repeat("X", 256), false},
			{"above ASCII limit", strings.Repeat("X", 257), true},
			{"at Unicode limit", strings.Repeat("字", 256), false},
			{"at supplementary limit", strings.Repeat("😀", 128), false},
			{"above supplementary limit", strings.Repeat("😀", 129), true},
			{"set with oversized candidate", []any{"CLOSED", strings.Repeat("X", 257)}, true},
			{"valid set", []any{"CLOSED", "OPEN"}, false},
		} {
			t.Run(typ+"/"+tc.name, func(t *testing.T) {
				schema := []*interfaces.Property{{Name: "status", OriginalName: "status", Type: typ, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{"ignore_above": 256}}}}}
				err := validateKeywordValues("status", "status", "status", tc.value, schema, nil)
				if !tc.rejected {
					require.NoError(t, err)
					return
				}
				var limit *interfaces.KeywordLimitError
				require.ErrorAs(t, err, &limit)
				assert.Equal(t, "status", limit.Field)
				assert.Equal(t, 256, limit.Limit)
				var condition *interfaces.ConditionBuildError
				require.ErrorAs(t, err, &condition)
			})
		}
	}
}

func TestOpenSearchConnectorConvertFilterConditionUnsignedFieldComparison(t *testing.T) {
	for _, types := range [][2]string{
		{interfaces.DataType_UnsignedInteger, interfaces.DataType_UnsignedInteger},
		{interfaces.DataType_UnsignedInteger, interfaces.DataType_Integer},
		{interfaces.DataType_Integer, interfaces.DataType_UnsignedInteger},
		{interfaces.DataType_UnsignedInteger, interfaces.DataType_Float},
		{interfaces.DataType_Float, interfaces.DataType_UnsignedInteger},
	} {
		for _, operation := range []string{"==", "!=", ">", ">=", "<", "<="} {
			t.Run(types[0]+"/"+operation+"/"+types[1], func(t *testing.T) {
				schema := []*interfaces.Property{
					{Name: "left", OriginalName: "physical.left", Type: types[0]},
					{Name: "right", OriginalName: "physical.right", Type: types[1]},
				}
				cfg := &interfaces.FilterCondCfg{Field: "left", Operation: operation,
					ValueFrom: interfaces.ValueFrom_Field, Value: "right"}
				condition, err := filter_condition.NewFilterCondition(t.Context(), cfg,
					map[string]*interfaces.Property{"left": schema[0], "right": schema[1]})
				require.NoError(t, err)
				dsl, err := (&OpenSearchConnector{}).ConvertFilterCondition(condition, schema, nil)
				require.NoError(t, err)
				script := dsl["script"].(map[string]any)["script"].(map[string]any)
				assert.Equal(t, map[string]any{"left": "physical.left", "right": "physical.right"}, script["params"])
				comparison := "new BigInteger(doc[params.left].value.toString()).compareTo(new BigInteger(doc[params.right].value.toString())) " + operation + " 0"
				if types[0] == interfaces.DataType_Float || types[1] == interfaces.DataType_Float {
					comparison = "doc[params.left].value " + operation + " doc[params.right].value"
				}
				assert.Equal(t,
					"doc.containsKey(params.left) && doc.containsKey(params.right) && doc[params.left].size() > 0 && doc[params.right].size() > 0 && "+comparison,
					script["source"])
			})
		}
	}
}

func TestOpenSearchConnectorConvertFilterConditionTemporalFieldComparison(t *testing.T) {
	for _, leftType := range []string{interfaces.DataType_Date, interfaces.DataType_Datetime, interfaces.DataType_Timestamp} {
		for _, rightType := range []string{interfaces.DataType_Date, interfaces.DataType_Datetime, interfaces.DataType_Timestamp} {
			schema := []*interfaces.Property{
				{Name: "start", OriginalName: "physical.start", Type: leftType},
				{Name: "end", OriginalName: "physical.end", Type: rightType},
			}
			fields := map[string]*interfaces.Property{"start": schema[0], "end": schema[1]}
			for _, operation := range []string{"==", "!=", ">", ">=", "<", "<="} {
				t.Run(leftType+"/"+operation+"/"+rightType, func(t *testing.T) {
					cfg := &interfaces.FilterCondCfg{Field: "start", Operation: operation,
						ValueFrom: interfaces.ValueFrom_Field, Value: "end"}
					condition, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
					require.NoError(t, err)
					dsl, err := (&OpenSearchConnector{}).ConvertFilterCondition(condition, schema, nil)
					require.NoError(t, err)
					script := dsl["script"].(map[string]any)["script"].(map[string]any)
					assert.Equal(t, map[string]any{"left": "physical.start", "right": "physical.end"}, script["params"])
					assert.Equal(t,
						"doc.containsKey(params.left) && doc.containsKey(params.right) && doc[params.left].size() > 0 && doc[params.right].size() > 0 && "+
							"doc[params.left].value.toInstant().compareTo(doc[params.right].value.toInstant()) "+operation+" 0",
						script["source"])
					assert.NotContains(t, script["source"], "toEpochMilli")
				})
			}
		}
	}
}

func TestIndexBeforeQuery(t *testing.T) {
	now := time.Date(2024, 3, 31, 0, 30, 0, 123456789, time.UTC)
	t.Run("range errors use normalized units", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "UTC") {
			return
		}
		for _, tc := range []struct {
			originalType, unit string
			inputs             []string
		}{
			{originalType: "date_nanos", unit: "day", inputs: []string{"day", "DAY", " Day ", "\tDaY\n"}},
			{originalType: "date", unit: "year", inputs: []string{"year", "YEAR", " Year ", "\tYeAr\n"}},
		} {
			for _, input := range tc.inputs {
				t.Run(tc.originalType+"/"+input, func(t *testing.T) {
					cond := &filter_condition.BeforeCond{
						Lfield: &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime, OriginalType: tc.originalType},
						Value:  []any{int64(2147483647), input},
					}
					dsl, err := indexBeforeQuery(cond, now)
					var rangeErr *interfaces.TemporalRangeError
					require.ErrorAs(t, err, &rangeErr)
					assert.Nil(t, dsl)
					assert.Equal(t, tc.unit, rangeErr.Unit)
					assert.Equal(t, input, cond.Value[1])
				})
			}
		}
	})
	t.Run("date nanos interval must produce a supported boundary", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "UTC") {
			return
		}
		for _, unit := range []string{"year", "month", "week", "day", "hour", "minute", "second"} {
			for _, originalType := range []string{"date", "date_nanos"} {
				t.Run(originalType+"/"+unit, func(t *testing.T) {
					// A large interval can be valid for date while exceeding date_nanos.
					interval := int64(2147483647)
					cond := &filter_condition.BeforeCond{Lfield: &interfaces.Property{Name: "created", OriginalName: "physical.created", Type: interfaces.DataType_Datetime, OriginalType: originalType}, Value: []any{interval, unit}}
					dsl, err := indexBeforeQuery(cond, now)
					if originalType == "date_nanos" || unit == "year" {
						var buildErr *interfaces.ConditionBuildError
						require.ErrorAs(t, err, &buildErr)
						assert.Contains(t, err.Error(), "created")
						assert.Nil(t, dsl)
					} else {
						require.NoError(t, err)
						assert.Contains(t, dsl, "range")
					}
				})
			}
		}
	})
	cutoffs := map[string]string{
		"year":   "2021-03-31T00:30:00.123456789Z",
		"month":  "2023-12-31T00:30:00.123456789Z",
		"week":   "2024-03-10T00:30:00.123456789Z",
		"day":    "2024-03-28T00:30:00.123456789Z",
		"hour":   "2024-03-30T21:30:00.123456789Z",
		"minute": "2024-03-31T00:27:00.123456789Z",
		"second": "2024-03-31T00:29:57.123456789Z",
	}
	for _, zone := range []string{"UTC", "Asia/Shanghai", "America/New_York"} {
		t.Run(zone, func(t *testing.T) {
			if !testutil.RunInTimeZone(t, zone) {
				return
			}
			for _, typ := range []string{interfaces.DataType_Date, interfaces.DataType_Datetime} {
				for _, unit := range []string{"year", "month", "week", "day", "hour", "minute", "second"} {
					t.Run(typ+"/"+unit, func(t *testing.T) {
						cfg := &interfaces.FilterCondCfg{Field: "at", Operation: "before", ValueFrom: interfaces.ValueFrom_Const, Value: []any{json.Number("3"), unit}}
						condition, err := filter_condition.NewFilterCondition(t.Context(), cfg, map[string]*interfaces.Property{"at": {Name: "at", OriginalName: "physical.at", Type: typ}})
						require.NoError(t, err)
						got, err := indexBeforeQuery(condition.(*filter_condition.BeforeCond), now)
						require.NoError(t, err)
						want, err := time.Parse(time.RFC3339Nano, cutoffs[unit])
						require.NoError(t, err)
						if zone == "America/New_York" && (unit == "month" || unit == "week") {
							want = want.Add(time.Hour)
						}
						if typ == interfaces.DataType_Date {
							location, err := time.LoadLocation(zone)
							require.NoError(t, err)
							year, month, day := want.In(location).Date()
							want = time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
						}
						assert.Equal(t, map[string]any{"range": map[string]any{"physical.at": map[string]any{
							"lt": want.Format(common.RFC3339FixedNanosLayout), "format": "strict_date_optional_time_nanos",
						}}}, got)
					})
				}
			}
		})
	}
	t.Run("emitted boundary follows standard library calendar arithmetic", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "America/New_York") {
			return
		}
		location, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		for _, value := range []string{"2024-03-11T06:30:00.123456789Z", "2024-11-04T06:30:00.123456789Z"} {
			t.Run(value, func(t *testing.T) {
				anchor, err := time.Parse(time.RFC3339Nano, value)
				require.NoError(t, err)
				want := anchor.In(location).AddDate(0, 0, -1)
				cond := &filter_condition.BeforeCond{Lfield: &interfaces.Property{Name: "at", OriginalName: "at", Type: interfaces.DataType_Datetime, OriginalType: "date_nanos"}, Value: []any{int64(1), "day"}}
				dsl, err := indexBeforeQuery(cond, anchor)
				require.NoError(t, err)
				assert.Equal(t, map[string]any{"range": map[string]any{"at": map[string]any{
					"lt": want.UTC().Format(common.RFC3339FixedNanosLayout), "format": "strict_date_optional_time_nanos",
				}}}, dsl)
			})
		}
	})
	t.Run("rejects reference timestamps as units", func(t *testing.T) {
		for _, reference := range []string{"2026-10-30T00:00:00Z", "1970-01-01T01:00:00.9Z"} {
			cond := &filter_condition.BeforeCond{Lfield: &interfaces.Property{Name: "at", OriginalName: "at", Type: interfaces.DataType_Datetime}, Value: []any{float64(3), reference}}
			got, err := indexBeforeQuery(cond, now)
			var buildErr *interfaces.ConditionBuildError
			require.ErrorAs(t, err, &buildErr)
			assert.Contains(t, err.Error(), "unit")
			assert.Nil(t, got)
		}
	})
	t.Run("invalid zone retains server configuration classification", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Invalid/Zone") {
			return
		}
		_, err := indexBeforeQuery(&filter_condition.BeforeCond{Lfield: &interfaces.Property{Name: "at", OriginalName: "at", Type: interfaces.DataType_Datetime}, Value: []any{float64(3), "day"}}, now)
		var zoneErr *interfaces.ServerTimeZoneError
		require.ErrorAs(t, err, &zoneErr)
	})
	for _, values := range [][]any{{float64(0), "day"}, {float64(-1), "month"}, {float64(1.5), "day"}, {float64(2147483648), "day"}, {float64(3), "unknown"}} {
		t.Run(fmt.Sprint(values), func(t *testing.T) {
			_, err := indexBeforeQuery(&filter_condition.BeforeCond{Lfield: &interfaces.Property{Name: "at", OriginalName: "at", Type: interfaces.DataType_Datetime}, Value: values}, now)
			var buildErr *interfaces.ConditionBuildError
			require.ErrorAs(t, err, &buildErr)
		})
	}
}

func TestValidateIndexTimeBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, value, typ string
		bad              bool
	}{
		{name: "epoch", value: "1970-01-01T00:00:00Z", typ: "date_nanos"},
		{name: "below epoch", value: "1969-12-31T23:59:59.999999999Z", typ: "date_nanos", bad: true},
		{name: "same instant in offset", value: "1970-01-01T08:00:00+08:00", typ: "date_nanos"},
		{name: "maximum nanos", value: "2262-04-11T23:47:16.854775807Z", typ: "date_nanos"},
		{name: "above maximum nanos", value: "2262-04-11T23:47:16.854775808Z", typ: "date_nanos", bad: true},
		{name: "ordinary date before epoch", value: "1900-01-01T00:00:00Z", typ: "date"},
		{name: "ordinary date after nanos maximum", value: "3000-01-01T00:00:00Z", typ: "date"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cutoff, err := time.Parse(time.RFC3339Nano, tc.value)
			require.NoError(t, err)
			cfg := &interfaces.FilterCondCfg{Field: "at", Operation: "before", Value: []any{1, "day"}}
			cond := &filter_condition.BeforeCond{Cfg: cfg, Lfield: &interfaces.Property{Name: "at", OriginalName: "at", OriginalType: tc.typ}}
			err = validateIndexTimeBoundary(cond, cutoff, 1, "day")
			if tc.bad {
				var rangeErr *interfaces.TemporalRangeError
				require.ErrorAs(t, err, &rangeErr)
				assert.Equal(t, tc.typ, rangeErr.FieldType)
				assert.Equal(t, "at", rangeErr.Field)
			} else {
				require.NoError(t, err)
			}
		})
	}
	t.Run("captures the actual field without retaining the condition", func(t *testing.T) {
		cfg := &interfaces.FilterCondCfg{Field: "published_at"}
		field := &interfaces.Property{Name: "source_at", OriginalName: "source_at", OriginalType: "date_nanos"}
		cond := &filter_condition.BeforeCond{Cfg: cfg, Lfield: field}
		err := validateIndexTimeBoundary(cond, time.Unix(0, -1), 1, "day")
		var temporal *interfaces.TemporalRangeError
		require.ErrorAs(t, err, &temporal)
		assert.Equal(t, "source_at", temporal.Field)
		cfg.Field = "renamed_request"
		field.Name = "renamed_source"
		assert.Equal(t, "source_at", temporal.Field)
	})
}

func TestIndexBeforeCutoff(t *testing.T) {
	for _, tc := range []struct {
		name, now, zone, unit, want string
		interval                    int64
	}{
		{name: "month end clamps", now: "2024-03-31T12:30:00.123456789Z", zone: "UTC", unit: "month", interval: 1, want: "2024-02-29T12:30:00.123456789Z"},
		{name: "leap year clamps", now: "2024-02-29T12:30:00Z", zone: "UTC", unit: "year", interval: 1, want: "2023-02-28T12:30:00Z"},
		{name: "calendar week", now: "2024-03-31T12:30:00Z", zone: "UTC", unit: "week", interval: 1, want: "2024-03-24T12:30:00Z"},
		{name: "day follows the location calendar", now: "2024-03-10T16:00:00Z", zone: "America/New_York", unit: "day", interval: 1, want: "2024-03-09T17:00:00Z"},
		{name: "month uses the current local date", now: "2024-03-30T16:30:00.123456789Z", zone: "Asia/Shanghai", unit: "month", interval: 1, want: "2024-02-28T16:30:00.123456789Z"},
		{name: "hours use elapsed time", now: "2024-03-10T07:30:00Z", zone: "America/New_York", unit: "hour", interval: 1, want: "2024-03-10T06:30:00Z"},
		{name: "large hours avoid duration overflow", now: "2024-03-31T00:00:00Z", zone: "UTC", unit: "hour", interval: 2147483647},
	} {
		t.Run(tc.name, func(t *testing.T) {
			anchor, err := time.Parse(time.RFC3339Nano, tc.now)
			require.NoError(t, err)
			location, err := time.LoadLocation(tc.zone)
			require.NoError(t, err)
			got := indexBeforeCutoff(anchor, tc.interval, tc.unit, location)
			assert.Equal(t, location, got.Location())
			if tc.want != "" {
				want, err := time.Parse(time.RFC3339Nano, tc.want)
				require.NoError(t, err)
				assert.True(t, got.Equal(want), "got %s, want %s", got, want)
			} else {
				assert.Equal(t, anchor.Unix()-tc.interval*3600, got.Unix())
			}
		})
	}
}

func TestOpenSearchConnectorTextKeywordOperations(t *testing.T) {
	conn := &OpenSearchConnector{}
	for _, op := range []string{"prefix", "not_prefix", "regex", "contain", "not_contain"} {
		t.Run(op, func(t *testing.T) {
			field := &interfaces.Property{Name: "body", OriginalName: "physical.body", Type: interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{{FeatureName: "raw", FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{"ignore_above": 8}}}}
			var value any = "hello"
			if op == "contain" || op == "not_contain" {
				value = []any{"hello", "world"}
			}
			cond, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{Field: "body", Operation: op, ValueFrom: interfaces.ValueFrom_Const, Value: value}, map[string]*interfaces.Property{"body": field})
			require.NoError(t, err)
			got, err := conn.ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
			require.NoError(t, err)
			switch op {
			case "prefix":
				assert.Equal(t, map[string]any{"prefix": map[string]any{"physical.body.raw": "hello"}}, got)
			case "not_prefix":
				assert.Equal(t, map[string]any{"bool": map[string]any{
					"filter":   map[string]any{"exists": map[string]any{"field": "physical.body.raw"}},
					"must_not": map[string]any{"prefix": map[string]any{"physical.body.raw": "hello"}},
				}}, got)
			case "regex":
				assert.Equal(t, map[string]any{"regexp": map[string]any{"physical.body.raw": "hello"}}, got)
			case "contain":
				assert.Equal(t, map[string]any{"bool": map[string]any{"should": []map[string]any{{"term": map[string]any{"physical.body.raw": "hello"}}, {"term": map[string]any{"physical.body.raw": "world"}}}, "minimum_should_match": 1}}, got)
			case "not_contain":
				assert.Equal(t, map[string]any{"bool": map[string]any{
					"filter": map[string]any{"exists": map[string]any{"field": "physical.body.raw"}},
					"must_not": []map[string]any{
						{"term": map[string]any{"physical.body.raw": "hello"}},
						{"term": map[string]any{"physical.body.raw": "world"}},
					},
				}}, got)
			}
			field.Features = nil
			got, err = conn.ConvertFilterCondition(cond, []*interfaces.Property{field}, nil)
			require.Error(t, err)
			assert.Nil(t, got)
			assert.Contains(t, err.Error(), "no keyword feature")
		})
	}
}

func TestOpenSearchConnectorConvertFilterConditionMixedTemporalFields(t *testing.T) {
	for _, temporal := range []string{interfaces.DataType_Date, interfaces.DataType_Datetime, interfaces.DataType_Timestamp} {
		for _, other := range []string{interfaces.DataType_Integer, interfaces.DataType_String} {
			for _, types := range [][2]string{{temporal, other}, {other, temporal}} {
				for _, op := range []string{"==", "!=", ">", ">=", "<", "<="} {
					t.Run(types[0]+"/"+op+"/"+types[1], func(t *testing.T) {
						schema := []*interfaces.Property{{Name: "left", OriginalName: "physical.left", Type: types[0]}, {Name: "right", OriginalName: "physical.right", Type: types[1]}}
						cond, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{Field: "left", Operation: op, ValueFrom: interfaces.ValueFrom_Field, Value: "right"}, map[string]*interfaces.Property{"left": schema[0], "right": schema[1]})
						require.NoError(t, err)
						dsl, err := (&OpenSearchConnector{}).ConvertFilterCondition(cond, schema, nil)
						var buildErr *interfaces.ConditionBuildError
						require.ErrorAs(t, err, &buildErr)
						assert.Nil(t, dsl)
					})
				}
			}
		}
	}
}
