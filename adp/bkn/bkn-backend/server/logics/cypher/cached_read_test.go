// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/relationfilter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/resultcache"
)

// changingVega answers a statement or a page in a second and a fingerprint at
// once. Both follow version, the state of its tables.
type changingVega struct {
	interfaces.VegaBackendAccess
	mu      sync.Mutex
	version string
	refused string
	took    time.Duration
	// readers are the accounts that read data, probers those that took
	// fingerprints, probed the tables they were taken of.
	readers, probers, probed []string
	timeouts                 []int
	pages                    []interfaces.ResourceDataPagingRequest
}

func (v *changingVega) account(ctx context.Context, isProxyReq bool) (string, error) {
	account, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	if isProxyReq {
		account, _ = interfaces.ProxyAccountFromContext(ctx)
	}
	if account.ID == v.refused {
		return "", interfaces.NewDependencyError("vega", "raw_query", interfaces.DependencyForbidden, http.StatusForbidden)
	}
	return account.ID, nil
}

func (v *changingVega) RawQuery(ctx context.Context, request *interfaces.RawQueryRequest,
	isProxyReq bool) (*interfaces.RawQueryResponse, error) {
	account, err := v.account(ctx, isProxyReq)
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	v.readers, v.timeouts = append(v.readers, account), append(v.timeouts, request.QueryTimeoutSec)
	v.mu.Unlock()
	time.Sleep(max(v.took, time.Second))
	return &interfaces.RawQueryResponse{
		Columns: []interfaces.RawQueryColumn{{Name: "id", Type: "string"}}, Entries: []map[string]any{{"id": v.version}},
	}, nil
}

func (v *changingVega) QueryResourceData(ctx context.Context, resourceID string,
	params *interfaces.ResourceDataQueryParams, isProxyReq bool) (*interfaces.DatasetQueryResponse, error) {
	account, err := v.account(ctx, isProxyReq)
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	response := &interfaces.DatasetQueryResponse{QuerySource: interfaces.VEGA_QUERY_SOURCE_SOURCE}
	if params.Aggregation != nil {
		v.probers, v.probed = append(v.probers, account), append(v.probed, resourceID)
		response.Entries = []map[string]any{{"__value": json.Number(v.version)}}
		return response, nil
	}
	v.readers, v.pages = append(v.readers, account), append(v.pages, params.Paging)
	time.Sleep(time.Second) // nothing reads pages concurrently
	response.Entries = []map[string]any{{"f_id": v.version, "f_total": v.version}}
	return response, nil
}

func (v *changingVega) GetResourcesByIDs(context.Context, []string, bool) ([]*interfaces.VegaResource, error) {
	return nil, nil
}

func (v *changingVega) CloseResourceDataCursor(context.Context, string, bool) error { return nil }

// withCache runs a test on a clock of its own with a cache in an empty Redis.
func withCache(t *testing.T, test func(t *testing.T, cache *resultcache.Cache)) {
	// The logger's goroutine must not belong to the test's clock.
	logger.InitGlobalLogger(logger.LogSetting{LogLevel: "panic", LogFileName: os.DevNull})
	server := miniredis.RunT(t)
	synctest.Test(t, func(t *testing.T) {
		client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1, IdleCheckFrequency: -1})
		t.Cleanup(func() {
			synctest.Wait()
			_ = client.Close()
		})
		test(t, resultcache.New(client, func() common.ResultCacheSetting {
			return common.ResultCacheSetting{Enabled: true, MaxEntryBytes: 1 << 20, IdleTTL: time.Hour, MinGain: 3}
		}))
	})
}

// keyed gives every object type of a service an incremental key.
func keyed(service *cypherQueryService) *cypherQueryService {
	for _, objectType := range service.schema.(*fakeSchemaSource).objectTypes {
		key := dataProperty("seq", "f_seq")
		key.Type = "integer"
		objectType.DataProperties = append(objectType.DataProperties, key)
		objectType.IncrementalKey = "seq"
	}
	return service
}

func userContext(id string) context.Context {
	return context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: id, Type: interfaces.ACCESSOR_TYPE_USER})
}

// ask returns the id of the only row.
func ask(t *testing.T, ctx context.Context, service *cypherQueryService, query string) any {
	t.Helper()
	result, err := service.Query(ctx, interfaces.CypherQuery{KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: query})
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	return result.Entries[0]["id"]
}

const (
	orderQuery = "MATCH (o:Order) RETURN o.id AS id LIMIT 5"
	joinQuery  = "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) RETURN o.id AS id LIMIT 5"
)

func TestAStatementIsAnsweredFromTheCacheUntilTheDataChanges(t *testing.T) {
	withCache(t, func(t *testing.T, cache *resultcache.Cache) {
		vega := &changingVega{version: "1"}
		service := keyed(relationService(nil, &stubPermission{}, nil))
		service.vba, service.cache = vega, cache
		for range 4 {
			assert.Equal(t, "1", ask(t, userContext("user-1"), service, joinQuery))
		}
		assert.Len(t, vega.readers, 2, "the first read learns the cost, the second fills the cache")
		assert.ElementsMatch(t, []string{"res_order", "res_customer"},
			slices.Compact(slices.Sorted(slices.Values(vega.probed))), "every table is checked")

		vega.version = "2"
		assert.Equal(t, "2", ask(t, userContext("user-1"), service, joinQuery))
		assert.Len(t, vega.readers, 3)

		ask(t, userContext("user-2"), service, joinQuery)
		assert.Equal(t, "user-2", vega.readers[3], "another account reads for itself")
	})
}

func TestAStatementReadAsTheProxyIsSharedBetweenCallers(t *testing.T) {
	withCache(t, func(t *testing.T, cache *resultcache.Cache) {
		vega := &changingVega{version: "1", refused: "user-1"}
		service := keyed(relationService(nil, &stubPermission{}, &stubProxies{mapping: readyProxy()}))
		service.vba, service.cache = vega, cache
		for range 3 {
			ask(t, userContext("user-1"), service, orderQuery)
		}
		assert.Equal(t, []string{"proxy-1", "proxy-1"}, vega.readers)
		assert.Equal(t, []string{"proxy-1"}, slices.Compact(vega.probers), "the proxy that reads also checks")

		vega.refused = "user-2"
		ask(t, userContext("user-2"), service, orderQuery)
		assert.Len(t, vega.readers, 2)
	})
}

func TestAStatementWithoutAKeyForEveryTableIsNotCached(t *testing.T) {
	for name, change := range map[string]func(objectTypes []*interfaces.ObjectType){
		"no key":              func(types []*interfaces.ObjectType) { types[1].IncrementalKey = "" },
		"a key that is gone":  func(types []*interfaces.ObjectType) { types[1].IncrementalKey = "gone" },
		"a key without field": func(types []*interfaces.ObjectType) { types[1].DataProperties[2].MappedField = nil },
		"a key of text":       func(types []*interfaces.ObjectType) { types[1].DataProperties[2].Type = "string" },
	} {
		t.Run(name, func(t *testing.T) {
			withCache(t, func(t *testing.T, cache *resultcache.Cache) {
				vega := &changingVega{version: "1"}
				service := keyed(relationService(nil, &stubPermission{}, nil))
				service.vba, service.cache = vega, cache
				change(service.schema.(*fakeSchemaSource).objectTypes)
				for range 3 {
					ask(t, userContext("user-1"), service, joinQuery)
				}
				assert.Len(t, vega.readers, 3)
				assert.Empty(t, vega.probed)
			})
		})
	}
}

func TestTheTimeLeftIsNotPartOfTheCacheKey(t *testing.T) {
	withCache(t, func(t *testing.T, cache *resultcache.Cache) {
		vega := &changingVega{version: "1"}
		service := keyed(testService(t, nil, &stubPermission{}))
		service.vba, service.cache = vega, cache
		for _, timeout := range []int{30, 20, 10} {
			_, err := service.Query(userContext("user-1"), interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: orderQuery, TimeoutSec: timeout,
			})
			require.NoError(t, err)
		}
		assert.Equal(t, []int{30, 20}, vega.timeouts)
	})
}

func TestAReadThatWaitedAsLongAsItMayTimesOut(t *testing.T) {
	withCache(t, func(t *testing.T, cache *resultcache.Cache) {
		vega := &changingVega{version: "1"}
		service := keyed(testService(t, nil, &stubPermission{}))
		service.vba, service.cache = vega, cache
		vega.took = 5 * time.Second
		ask(t, userContext("user-1"), service, orderQuery)

		var leader sync.WaitGroup
		leader.Go(func() { ask(t, userContext("user-1"), service, orderQuery) })
		defer leader.Wait()
		time.Sleep(time.Second)
		synctest.Wait() // the leader is past the permission fake, which takes one caller at a time
		started := time.Now()
		_, err := service.Query(userContext("user-1"), interfaces.CypherQuery{
			KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: orderQuery, TimeoutSec: 2,
		})
		assert.Equal(t, http.StatusGatewayTimeout, statusOf(t, err))
		assert.Equal(t, 2*time.Second, time.Since(started))
		assert.Len(t, vega.readers, 2, "it sent no statement of its own")
	})
}

func TestTableSourcesCoverSubplansAndBackingTables(t *testing.T) {
	customer := objectType("ot_customer", "Customer", resource("res_customer", "customers"),
		dataProperty("seq", "f_seq"))
	customer.IncrementalKey = "seq"
	schema := &Schema{objectTypesByID: map[string]*interfaces.ObjectType{"ot_customer": customer}}
	known := PlanTable{ResourceID: "res_customer", ObjectTypeID: "ot_customer", PermissionFilter: &PlanRelationMembership{
		Scope: relationfilter.Filter{Stages: []relationfilter.Stage{{ResourceID: "res_scope"}}},
	}}
	backing := PlanTable{ResourceID: "res_link", ObjectTypeID: "ot_customer", Backing: true}
	plan := &Plan{Tables: []PlanTable{known}, Union: &PlanUnion{Parts: []*Plan{{Tables: []PlanTable{backing}}}}}

	assert.Equal(t, []resultcache.Source{
		{ResourceID: "res_customer", Field: "f_seq", Type: "string"}, {ResourceID: "res_scope"}, {ResourceID: "res_link"},
	}, tableSources(plan, schema))
}

func TestOnlySinglePagesOfABindJoinAreCached(t *testing.T) {
	withCache(t, func(t *testing.T, cache *resultcache.Cache) {
		vega := &changingVega{version: "1"}
		service := keyed(relationService(nil, &stubPermission{}, nil))
		service.vba, service.cache = vega, cache
		schema, err := LoadSchema(context.Background(), service.schema, allowAll{}, "kn_1", interfaces.MAIN_BRANCH)
		require.NoError(t, err)
		plan := &Plan{Tables: []PlanTable{
			{ResourceID: "res_order", ObjectTypeID: "ot_order"}, {ResourceID: "res_link", Backing: true},
		}}
		read := service.tableReader(plan, schema, false)
		for _, test := range []struct {
			resourceID string
			paging     interfaces.ResourceDataPagingRequest
			reads      int
		}{
			{"res_order", interfaces.ResourceDataPagingRequest{Mode: interfaces.VEGA_PAGING_MODE_SINGLE, Limit: 5}, 2},
			{"res_order", interfaces.ResourceDataPagingRequest{Mode: interfaces.ResourceDataPagingModeCursor, Limit: 5}, 4},
			{"res_order", interfaces.ResourceDataPagingRequest{Cursor: "next"}, 4},
			{"res_link", interfaces.ResourceDataPagingRequest{Mode: interfaces.VEGA_PAGING_MODE_SINGLE, Limit: 5}, 4},
		} {
			vega.pages, vega.probed = nil, nil
			for range 4 {
				_, err := read(userContext("user-1"), test.resourceID, &interfaces.ResourceDataQueryParams{Paging: test.paging})
				require.NoError(t, err)
			}
			assert.Len(t, vega.pages, test.reads, "%s %+v", test.resourceID, test.paging)
			for _, probed := range vega.probed {
				assert.Equal(t, "res_order", probed, "a page checks only its own table")
			}
		}
	})
}
