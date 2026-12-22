// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	bcommon "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/resultcache"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
)

// changingVega answers a read in a second and a fingerprint, which asks for one
// aggregated row, at once. Both follow version, the state of its only table.
type changingVega struct {
	interfaces.VegaBackendAccess
	mu       sync.Mutex
	version  int64
	noPaging bool // refuses a page size, as some API resources do
	limits   []int
	probes   int
}

func (v *changingVega) QueryResourceData(_ context.Context, _ string,
	params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
	v.mu.Lock()
	version := v.version
	fingerprint := params.Aggregation != nil && params.Paging.Limit == 1
	if fingerprint {
		v.probes++
	} else {
		v.limits = append(v.limits, params.Paging.Limit)
	}
	v.mu.Unlock()
	if !fingerprint {
		if v.noPaging && params.Paging.Limit > 0 {
			return nil, &interfaces.VegaDownstreamError{StatusCode: http.StatusBadRequest,
				ErrorCode: "VegaBackend.Query.InvalidParameter", Metadata: map[string]any{"stage": "request"},
				Details: "this API Resource does not support paging"}
		}
		time.Sleep(time.Second)
	}
	text := json.Number(strconv.FormatInt(version, 10))
	return &interfaces.DatasetQueryResponse{QuerySource: "source", TotalCount: &version,
		Entries: []map[string]any{{"__value": text, "customer_id": text, "notes": "n"}}}, nil
}

// withCache runs a test on a clock of its own against a service with a cache in
// an empty Redis and an object type that has an incremental key.
func withCache(t *testing.T, test func(t *testing.T, service *objectTypeService, vega *changingVega)) {
	// The logger's goroutine must not belong to the test's clock.
	logger.InitGlobalLogger(logger.LogSetting{LogLevel: "panic", LogFileName: os.DevNull})
	server := miniredis.RunT(t)
	synctest.Test(t, func(t *testing.T) {
		client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1, IdleCheckFrequency: -1})
		t.Cleanup(func() {
			synctest.Wait()
			_ = client.Close()
		})
		vega := &changingVega{version: 1}
		service := resourcePagingService(t, vega, 0)
		models := omock.NewMockOntologyManagerAccess(gomock.NewController(t))
		models.EXPECT().GetObjectType(gomock.Any(), "kn-1", "main", "customer").AnyTimes().Return(keyedObjectType(), true, nil)
		service.omAccess = models
		service.cache = resultcache.New(client, func() bcommon.ResultCacheSetting {
			return bcommon.ResultCacheSetting{Enabled: true, MaxEntryBytes: 1 << 20, IdleTTL: time.Hour, MinGain: 3}
		})
		test(t, service, vega)
	})
}

func keyedObjectType() interfaces.ObjectType {
	objectType := accessPlanObjectType()
	objectType.DataSource = &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "resource-1"}
	objectType.DataProperties = append(objectType.DataProperties,
		cond.DataProperty{Name: "seq", Type: "integer", MappedField: cond.Field{Name: "f_seq"}})
	objectType.IncrementalKey = "seq"
	return objectType
}

func userContext(id string) context.Context {
	return context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: id, Type: "user"})
}

func TestObjectReadsAreAnsweredFromTheCacheUntilTheDataChanges(t *testing.T) {
	aggregate := func(measure, operation string, groupBy ...string) func(context.Context, *objectTypeService) (any, error) {
		return func(ctx context.Context, service *objectTypeService) (any, error) {
			return service.AggregateObjectsByObjectTypeID(ctx, resourcePagingQuery(10), measure, operation, groupBy)
		}
	}
	for name, read := range map[string]func(context.Context, *objectTypeService) (any, error){
		"page": func(ctx context.Context, service *objectTypeService) (any, error) {
			return service.GetObjectsByObjectTypeID(ctx, resourcePagingQuery(10))
		},
		"count":           aggregate("", "count_rows"),
		"aggregate":       aggregate("seq", "count"),
		"count by group":  aggregate("", "count_rows", "id"),
		"values by group": aggregate("seq", "count", "id"),
	} {
		t.Run(name, func(t *testing.T) {
			withCache(t, func(t *testing.T, service *objectTypeService, vega *changingVega) {
				first, err := read(userContext("user-1"), service)
				require.NoError(t, err)
				for _, user := range []string{"user-1", "user-1", "user-2"} {
					again, err := read(userContext(user), service)
					require.NoError(t, err)
					assert.Equal(t, first, again)
				}
				assert.Len(t, vega.limits, 2, "all of them read as the network's proxy account")
				assert.NotZero(t, vega.probes)

				vega.version = 2
				changed, err := read(userContext("user-1"), service)
				require.NoError(t, err)
				assert.NotEqual(t, first, changed)
				assert.Len(t, vega.limits, 3)
			})
		})
	}
}

func TestCursorReadsAreNotCached(t *testing.T) {
	withCache(t, func(t *testing.T, service *objectTypeService, vega *changingVega) {
		for range 3 {
			query := resourcePagingQuery(10)
			query.PagingMode = new(interfaces.ResourceDataPagingModeCursor)
			_, err := service.GetObjectsByObjectTypeID(userContext("user-1"), query)
			require.NoError(t, err)
		}
		assert.Len(t, vega.limits, 3)
		assert.Zero(t, vega.probes)
	})
}

func TestASampleOfAnAPIThatRefusesPagingIsCachedWithoutAPageSize(t *testing.T) {
	withCache(t, func(t *testing.T, service *objectTypeService, vega *changingVega) {
		vega.noPaging = true
		for range 3 {
			_, err := service.getObjectPage(userContext("user-1"), resourcePagingQuery(10), objectReadSample)
			require.NoError(t, err)
		}
		assert.Equal(t, []int{10, 0, 10, 0, 10}, vega.limits, "the refusal is not kept")
	})
}

func TestResourceReadsAreCachedPerAccount(t *testing.T) {
	proxied := func(user, childID string) context.Context {
		return interfaces.WithTrustedProxyContext(userContext(user), &interfaces.TrustedProxyContext{
			Proxy:   interfaces.AccountInfo{ID: "user-1", Type: "user"},
			Binding: interfaces.TrustedProxyBinding{KNID: "kn-1", ChildID: childID, TargetID: "resource-1"},
		})
	}
	withCache(t, func(t *testing.T, service *objectTypeService, vega *changingVega) {
		read := func(ctx context.Context) int {
			before := len(vega.limits)
			_, err := service.readResource(ctx, keyedObjectType(), &interfaces.ResourceDataQueryParams{
				Paging: interfaces.ResourceDataPagingRequest{Mode: interfaces.ResourceDataPagingModeSingle, Limit: 10},
			})
			require.NoError(t, err)
			return len(vega.limits) - before
		}
		for _, ctx := range []context.Context{userContext("user-1"), userContext("user-2"),
			proxied("user-2", "customer"), proxied("user-2", "order")} {
			assert.Equal(t, []int{1, 1, 0}, []int{read(ctx), read(ctx), read(ctx)})
		}
		assert.Zero(t, read(proxied("user-3", "customer")), "the proxy reads the same for every caller")
	})
}

func TestResourceReadsWithoutAnIncrementalKeyAreNotCached(t *testing.T) {
	withCache(t, func(t *testing.T, service *objectTypeService, vega *changingVega) {
		objectType := keyedObjectType()
		objectType.IncrementalKey = ""
		for range 3 {
			_, err := service.readResource(userContext("user-1"), objectType, &interfaces.ResourceDataQueryParams{})
			require.NoError(t, err)
		}
		assert.Len(t, vega.limits, 3)
		assert.Zero(t, vega.probes)
	})
}
