// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"time"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/resultcache"
)

// rawQuery answers a statement from the result cache, or runs it with the time
// the query has left then.
func (s *cypherQueryService) rawQuery(ctx context.Context, query interfaces.CypherQuery, compiled *compiledQuery,
	request interfaces.RawQueryRequest, isProxyReq bool) (*interfaces.RawQueryResponse, error) {
	keyed := request
	keyed.QueryTimeoutSec = 0
	read := s.cacheRequest(ctx, "raw query", keyed, tableSources(compiled.plan, compiled.schema), isProxyReq)
	read.Deadline = time.Now().Add(s.remaining(ctx, query))
	return resultcache.Read(ctx, s.cache, read, func(ctx context.Context) (*interfaces.RawQueryResponse, error) {
		timeoutSec, err := s.statementTimeoutSec(ctx, query)
		if err != nil {
			return nil, interfaces.NewDependencyError("vega", "raw_query", interfaces.DependencyTimeout, 0)
		}
		sent := request
		sent.QueryTimeoutSec = timeoutSec
		response, err := s.vba.RawQuery(ctx, &sent, isProxyReq)
		rejection := statementRejection(err)
		if rejection == nil || rejection.Kind != interfaces.DependencySQLSourceAliasConflict {
			return response, err
		}
		// Vega reports the conflict during binding, before executing the read.
		// Retry under the same identity with distinct names for the SQL projections.
		names := newSQLProjectionNames()
		if compiled.graph != nil {
			sent.Query, err = compiled.graph.generate(DialectMySQL, interfaces.CYPHER_DEFAULT_LIMIT, names)
		} else {
			sent.Query, err = Generate(compiled.plan, GenerateOptions{
				Dialect: DialectMySQL, DefaultLimit: interfaces.CYPHER_DEFAULT_LIMIT, names: names,
			})
		}
		if err != nil {
			return nil, err
		}
		sent.QueryTimeoutSec, err = s.statementTimeoutSec(ctx, query)
		if err != nil {
			return nil, interfaces.NewDependencyError("vega", "raw_query", interfaces.DependencyTimeout, 0)
		}
		response, err = s.vba.RawQuery(ctx, &sent, isProxyReq)
		if err == nil {
			restoreProjectionNames(response, names.aliases)
		}
		return response, err
	})
}

func restoreProjectionNames(response *interfaces.RawQueryResponse, aliases map[string]string) {
	names := make(map[string]string, len(aliases))
	for name, alias := range aliases {
		names[alias] = name
	}
	for i := range response.Columns {
		if name, found := names[response.Columns[i].Name]; found {
			response.Columns[i].Name = name
		}
	}
	for i, row := range response.Entries {
		values := make(map[string]any, len(row))
		for name, value := range row {
			if original, found := names[name]; found {
				name = original
			}
			values[name] = value
		}
		response.Entries[i] = values
	}
}

// tableReader reads the bind-join executor's pages. A single page may come from
// the result cache; a cursor belongs to the read that opened it.
func (s *cypherQueryService) tableReader(plan *Plan, schema *Schema, isProxyReq bool) dataReader {
	return func(ctx context.Context, resourceID string,
		params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
		query := func(ctx context.Context) (*interfaces.DatasetQueryResponse, error) {
			return s.vba.QueryResourceData(ctx, resourceID, params, isProxyReq)
		}
		if params.Paging.Mode != interfaces.VEGA_PAGING_MODE_SINGLE {
			return query(ctx)
		}
		var sources []resultcache.Source
		for _, source := range tableSources(plan, schema) {
			if source.ResourceID == resourceID {
				sources = append(sources, source)
			}
		}
		return resultcache.Read(ctx, s.cache,
			s.cacheRequest(ctx, "resource data "+resourceID, params, sources, isProxyReq), query)
	}
}

// cacheRequest describes a read Vega authorizes as the caller, or as the
// network's proxy account whoever the caller is.
func (s *cypherQueryService) cacheRequest(ctx context.Context, api string, body any, sources []resultcache.Source,
	isProxyReq bool) resultcache.Request {
	account, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	if isProxyReq {
		account, _ = interfaces.ProxyAccountFromContext(ctx)
	}
	return resultcache.Request{
		Identity: []any{isProxyReq, account.Type, account.ID}, API: api, Body: body, Sources: sources,
		Probe: func(ctx context.Context, resourceID string,
			params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
			return s.vba.QueryResourceData(ctx, resourceID, params, isProxyReq)
		},
	}
}

// tableSources lists every table a plan reads with the incremental key of its
// object type. A relation's backing table has no object type, and so no key.
func tableSources(plan *Plan, schema *Schema) []resultcache.Source {
	sources := make([]resultcache.Source, 0, len(plan.Tables))
	for _, table := range plan.Tables {
		source := resultcache.Source{ResourceID: table.ResourceID}
		if objectType := schema.objectTypesByID[table.ObjectTypeID]; objectType != nil && !table.Backing {
			for _, property := range objectType.DataProperties {
				if property.Name == objectType.IncrementalKey && property.MappedField != nil {
					source.Field, source.Type = property.MappedField.Name, property.Type
				}
			}
		}
		sources = append(sources, source)
	}
	for _, sub := range plan.subPlans() {
		sources = append(sources, tableSources(sub, schema)...)
	}
	return sources
}
