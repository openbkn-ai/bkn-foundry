// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/rest"
)

// Every answer an agent reads stays in its context for all later steps, so a question the
// network has no data for gets dearer with each search it repeats in other words. From
// noticeSearches on, an answer says to stop looking; past maxSearches the tool stops
// answering and says what to do instead.
const (
	noticeSearches = 3
	maxSearches    = 6
	// noticeQueries is the run_cypher call from which on the answer says to conclude. There is
	// no last query: each may be the one the answer needs.
	noticeQueries = 10

	repeatIdleTTL    = 30 * time.Minute
	maxRepeatEntries = 10000
)

type repeatEntry struct {
	searches, queries int
	seen              time.Time
}

// repeatCounter counts an interaction's searches and queries. It lives in memory: a restart or
// another replica starts over, which only lets an agent search a little longer.
type repeatCounter struct {
	mu      sync.Mutex
	entries map[string]*repeatEntry
	now     func() time.Time
}

func newRepeatCounter() *repeatCounter {
	return &repeatCounter{entries: map[string]*repeatEntry{}, now: time.Now}
}

// managedRepeats is shared by every locale and profile: they serve the same interactions.
var managedRepeats = newRepeatCounter()

// add counts one call in the interaction and returns how many of its kind it has made.
func (c *repeatCounter) add(interactionID string, query bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	entry := c.entries[interactionID]
	if entry == nil || now.Sub(entry.seen) > repeatIdleTTL {
		if len(c.entries) >= maxRepeatEntries {
			c.drop(now)
		}
		entry = &repeatEntry{}
		c.entries[interactionID] = entry
	}
	entry.seen = now
	if query {
		entry.queries++
		return entry.queries
	}
	entry.searches++
	return entry.searches
}

// drop removes the idle entries, and all of them when none is idle.
func (c *repeatCounter) drop(now time.Time) {
	for id, entry := range c.entries {
		if now.Sub(entry.seen) > repeatIdleTTL {
			delete(c.entries, id)
		}
	}
	if len(c.entries) >= maxRepeatEntries {
		clear(c.entries)
	}
}

// repeatLimitMiddleware runs inside the lifecycle guard, so a refused search is still an
// Operation in Trace and only a managed call is counted.
func repeatLimitMiddleware(counter *repeatCounter) server.ToolHandlerMiddleware {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			interactionID := interactionIDOf(req)
			query := req.Params.Name == toolKeyRunCypher
			if interactionID == "" || (!query && !looksForConcepts(req)) || !readByModel(req) {
				return next(ctx, req)
			}
			n := counter.add(interactionID, query)
			args := map[string]any{"N": n}
			if !query && n > maxSearches {
				return mcp.NewToolResultError(renderDetailNotice(ctx, "agentRetrieval.Detail.RepeatSearchStop",
					map[string]any{"N": maxSearches})), nil
			}
			result, err := next(ctx, req)
			if err != nil || result == nil {
				return result, err
			}
			switch {
			case query && n >= noticeQueries:
				return withRepeatNotice(result, renderDetailNotice(ctx, "agentRetrieval.Detail.RepeatQueryNotice", args)), nil
			case !query && n >= noticeSearches && !result.IsError:
				return withRepeatNotice(result, renderDetailNotice(ctx, "agentRetrieval.Detail.RepeatSearchNotice", args)), nil
			}
			return result, nil
		}
	}
}

func interactionIDOf(req mcp.CallToolRequest) string {
	managed, _ := req.GetArguments()["bkn_context"].(map[string]any)
	id, _ := managed["interaction_id"].(string)
	return id
}

// readByModel reports whether the answer goes to a model. A program asks for JSON, and may
// well read every page.
func readByModel(req mcp.CallToolRequest) bool {
	format, err := GetResponseFormatFromRequest(req)
	return err == nil && format == rest.FormatTOON
}

// looksForConcepts reports whether the call looks for object or relation types: a schema
// search, unless it asks for neither, or a listing without ids. Reading known types by id or
// name, get_kn_detail included, is not a search. Neither is a listing off main: search_schema
// reads main only, so the navigation shell sends the caller to the pages there.
func looksForConcepts(req mcp.CallToolRequest) bool {
	arguments := req.GetArguments()
	switch req.Params.Name {
	case toolKeySearchSchema:
		scope, _ := arguments["search_scope"].(map[string]any)
		return scope["include_object_types"] != false || scope["include_relation_types"] != false
	case toolKeyGetObjectTypes, toolKeyGetRelationTypes:
		ids, _ := arguments["ids"].([]any)
		if req.Params.Name == toolKeyGetRelationTypes && len(ids) == 0 {
			ids, _ = arguments["object_type_ids"].([]any)
		}
		branch := strings.TrimSpace(req.GetString("branch", ""))
		return len(ids) == 0 && (branch == "" || branch == "main")
	}
	return false
}

func withRepeatNotice(result *mcp.CallToolResult, notice string) *mcp.CallToolResult {
	if notice == "" {
		return result
	}
	noted := *result
	noted.Content = append(append([]mcp.Content{}, result.Content...), mcp.NewTextContent(notice))
	return &noted
}
