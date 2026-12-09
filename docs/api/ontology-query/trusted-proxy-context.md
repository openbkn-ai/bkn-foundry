# Ontology Query trusted proxy context

This contract is cluster-internal. Public ontology-query requests never accept a
proxy identity, proxy version, downstream target, or operation from the client.
Ontology Query derives them from the current published `main` model after the
real caller's knowledge-network permission check succeeds.

## Caller and proxy identities

The account headers identify the original caller throughout the request.
Vega uses that identity for cursor ownership and quota. The proxy headers identify
the managed account used for the downstream resource permission check. These two
identities are sent to Vega. BKN resolves the published binding and mapping version
before making the request.

```text
x-account-id: <original caller id>
x-account-type: <original caller type>
x-proxy-account-id: <proxy app id>
x-proxy-account-type: app
traceparent: <W3C trace context>
```

The allowed combinations are:

| Child | Target | Operation |
| --- | --- | --- |
| `object_type` | `resource` | `view_detail` or `query_data` |
| `relation_type` | `resource` | `query_data` |
| `metric` | `resource` | `query_data` |

Logic properties are Cypher statements and need no proxy target of their own; they are read through the
Cypher route below.

## Internal dependencies

- Proxy and current-binding resolution: `POST /api/bkn-backend/in/v1/knowledge-networks/{kn_id}/proxy-account/resolve`
- Vega schema read: `GET /api/vega-backend/in/v1/proxy/resources/{resource_id}/schema?operation=view_detail`
- Vega data read: `POST /api/vega-backend/in/v1/proxy/resources/{resource_id}/data`
- Vega cursor close: `DELETE /api/vega-backend/in/v1/resources/cursors/{cursor}` uses the original caller's account ID and type to verify session ownership.
- Cypher logic property: `POST /api/bkn-backend/in/v1/knowledge-networks/{kn_id}/cypher-queries`, sent with the caller's identity after the knowledge-network checks on the instance read. bkn-backend applies the knowledge-network checks on the statement's concepts and properties and, when Vega refuses the caller on a resource, re-runs it under the network's managed proxy account (the same path as run_cypher).

The BKN resolver rebuilds the current published binding set and returns a
mapping only when that exact model version is synchronized. It must be available
to trusted ontology-query traffic after the caller's business PEP and must not
require the ordinary business caller to hold knowledge-network `authorize`.
Vega remains the final PEP for the proxy app's
current account state and target operation.

Missing or incomplete caller context, missing/disabled proxy mappings, non-ready
permission synchronization, model-version mismatch, invalid binding tuples, or
downstream permission dependency failures are fail-closed. No path may retry as
the caller or as a service administrator.
