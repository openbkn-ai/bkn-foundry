# Context Loader

For Chinese documentation, please see [README-zh.md](README-zh.md).

## Module Overview

Agent Retrieval is the retrieval service component of the context-loader in ADP. It provides knowledge-network semantic search, ontology query proxying, logic property resolution, and MCP (Model Context Protocol) server capabilities. It integrates with ontology-query, ontology-manager, operator integration, and other services to support agent-driven knowledge retrieval.

## Core Features

Core features are four tools and the Context Loader MCP server:

1. **kn_search**: Knowledge network search (concept- and instance-level semantic retrieval)
2. **query_object_instance**: Query object-type instances in a knowledge network
3. **query_instance_subgraph**: Query subgraph around instances with configurable depth and relations
4. **get_logic_properties_values**: Resolve Cypher-backed logic properties and get property values
5. **Context Loader MCP Server**: Exposes the four tools above to MCP clients (e.g. Cursor, Claude Desktop)

## Durable answer handoff

After every Core replica/worker has upgraded and Core's durable-answer option is
enabled, set `observability.lifecycle.durable_answer_enabled=true` in this
service's Helm values (or `BKN_TRACE_DURABLE_ANSWER_ENABLED=true`). It defaults to
false. Completed MCP finish calls then send the governed answer artifact to
Core's SQL transaction instead of waiting for an artifact upload. Preparation
retains the one-second Trace observation budget. The authoritative
Interaction finish POST/replay has a separate five-second total budget; tool-attempt
finalization retains its existing post budget. The model's input schema and
business execution are unchanged.

Use the returned execution and evidence statuses independently: `completed`
with `assembling` means the business turn ended and its evidence is being
delivered. A Core rejection or uncertain response is not a completion ACK and
must not trigger re-execution of business tools. Disabling the option restores
the legacy synchronous answer path. Question artifacts and other artifact
writers retain their existing endpoint and credentials.

Interaction finish uses at most three identical POSTs within
`observability.lifecycle.finish_timeout_ms` / `BKN_TRACE_INTERACTION_FINISH_TIMEOUT_MS`
(default 5000 ms, accepted range 1–30000; invalid values fall back to 5000).
This is one total budget, including backoff, not a timeout per retry. Authorized
submission retains this finite budget across caller disconnects. Only Core's
matching Interaction ID and requested terminal status confirm success.
`interaction_finish_unconfirmed` is an MCP tool error with `retry_same_finish`:
repeat the original finish, never business tools. Error details identify stage,
cause code and request ID. Domain refusals are not retried or overwritten.
There is no durable client-side retry queue; process loss or a persistent outage
can still leave an unaccepted Interaction active until Core's normal lease expiry.

## Authorization Boundaries

Object surfaces (`search_schema`, `get_kn_detail`, `get_object_types`, object instances, subgraphs, and logic properties) consume ontology-query's authorization-safe results. Properties at `none` are omitted, `schema` properties expose metadata only, and `masked` instance values use Column Masking: the configured rule is applied only to the returned property value and never modifies source data. Only `full` properties may be used for filters, sorting, identities, or logic-property dependencies. REST and MCP adapters share these services; schema, object-instance, and logic-property responses expose the effective-permission summary supplied by ontology-query.

`list_resources`, `describe_resource`, and `run_sql` have been removed. They used the caller's own Vega resource permissions, were not constrained by object-property levels, and could expose raw physical columns. Aggregate with `run_cypher`.

## Optional HTTP MCP extensions

Context Loader can load paid tools from an HTTP extension provider without
embedding that provider's business logic. Set the Helm value
`mcpExtensionManifestURL` (environment variable
`CONTEXT_LOADER_EXTENSION_MANIFEST_URL`) to its manifest URL. The default is empty,
which keeps the existing tool catalogue unchanged. Restart Context Loader after
changing the manifest or its URL; a configured provider that cannot be loaded
prevents startup rather than advertising unusable tools.

For providers whose discovery endpoint is edition-gated, supply the provider-owned
JSON deployment artifact using Helm `mcpExtensionManifestJSON` (environment
`CONTEXT_LOADER_EXTENSION_MANIFEST_JSON`) alongside the URL. This registers the
schemas before the registry freezes, without an HTTP discovery request. Tool
visibility and calls still recheck the current licence; activation and revocation
take effect without a restart. The artifact must match the deployed provider.
Empty JSON retains the existing HTTP discovery mode, including startup failure
when that configured provider is unavailable. Community defaults stay empty.

For licensed providers, set Helm `licenseHub.url` to the licence hub, for example
`--set-string licenseHub.url=http://bkn-safe:3000`. The Chart injects `BKN_SAFE_URL`
only when this value is nonempty. The default is empty, including when the shared
platform `bknSafe.url` is configured. A hub address does not grant capabilities:
discovery and invocation still require a valid licence and the current user's
permissions. Retain this value in Helm values on upgrades; a manual Pod patch is
not an installation configuration.

To tell users about missing permissions outside the conversation, set Helm
`bknNotify.url` to bkn-notify's in-cluster address, for example
`--set-string bknNotify.url=http://bkn-notify:8080`; the Chart then injects
`BKN_NOTIFY_URL`. When `query_object_instance`, `get_logic_properties_values` or
`run_cypher` is refused and the permission guidance carries a request link, the
caller also receives an in-app notification
(`agent-retrieval.object_type.access_denied`) that opens the same prefilled
request dialog, at most once per user, permission and UTC day. Narrowed but
successful results do not notify. Empty leaves notifications off; turning request
links off (`permissionRequest.disabled`) turns these notifications off too.

For Eval, the enterprise bundle supplies its generated artifact and the EE backend manifest
`http://<bkn-backend-host>:<port>/api/bkn-backend/v1/eval-mcp/tools` and enable
`OPENBKN_EVAL_ENABLED=true` in that backend. Its delivery profile also supplies
Retrieval's `licenseHub.url`; the community installer retains existing Helm and
nonempty custom hub addresses on upgrades. Clients continue connecting to
`/api/agent-retrieval/v1/mcp/` or the compact MCP entry. Professional-or-higher licensing and backend user permissions
still apply. The provider publishes `bkn_eval_list_suites`, `bkn_eval_start_run`,
`bkn_eval_next_case`, `bkn_eval_submit_result`, and `bkn_eval_get_progress`.

The manifest owns tool schemas and a call path on the same origin. Context Loader
forwards only the authenticated transport's `Authorization` header to that path;
it does not trust account headers or credentials supplied as tool arguments and
does not follow redirects. Eval control tools can bootstrap a run without an
existing Interaction; business tools continue to require their normal lifecycle
context. Eval creates and verifies each question's Interaction and Trace in its
own backend. Existing business tools and their evidence handling are unchanged.

## Technical Architecture

### Tech Stack

- **Language**: Go 1.27.4
- **Web framework**: Gin 1.11
- **Observability**: OpenTelemetry
- **Cache**: Redis (optional, sentinel mode supported)
- **Validation**: go-playground/validator

### Project Structure

``` bash
server/
├── driveradapters/     # HTTP/MCP adapters
│   ├── knlogicpropertyresolver/
│   ├── knqueryobjectinstance/
│   ├── knquerysubgraph/
│   ├── knsearch/
│   ├── mcp/            # MCP server & schemas
│   └── mcpproxy/
├── drivenadapters/     # Data/backend clients
│   ├── ontology_query.go
│   ├── ontology_manager.go
│   ├── data_retrieval.go
│   ├── agent_app.go
│   └── ...
├── interfaces/         # Port interfaces
├── logics/             # Business logic
│   ├── knlogicpropertyresolver/
│   ├── knquerysubgraph/
│   └── knsearch/
├── infra/              # Config, logger, telemetry, i18n
│   ├── config/
│   ├── logger/
│   ├── telemetry/
│   └── localize/
└── main.go
```

## Quick Start

### Requirements

- Go 1.27.4+
- Access to ontology-query, ontology-manager, and other configured backends (or use ktctl to connect to a remote cluster)

### Local Development

1. **Clone**

   ```bash
   git clone <repo-url>
   cd context-loader/agent-retrieval
   ```

2. **Config**
   Edit `server/infra/config/agent-retrieval.yaml` (and optionally `agent-retrieval-secret.yaml`) with service hosts and ports. For local runs against a remote cluster, use ktctl and then `make build` so configs are copied to `/sysvol/config` and `/sysvol/secret`.

3. **Dependencies**

   ```bash
   go mod download
   ```

4. **Run**

   ```bash
   # Option A: with ktctl and make (recommended for dev)
   make build

   # Option B: run from server dir (config from default paths)
   cd server && go run main.go
   ```

   The service listens on `http://0.0.0.0:30779` by default.

### Make Targets

- `make help` – List targets
- `make lint` – Run golangci-lint
- `make test` – Unit tests
- `make test-cover` – Tests with coverage
- `make generate-mock` – Generate mocks
- `make helm-template` – Render Helm templates
- `make preview` – Preview API docs (from `docs/`)

### Docker

Build from the **agent-retrieval directory**, matching the CI build context so `go.mod` and `server/` are at the Docker build root:

```bash
# From context-loader/agent-retrieval
docker build -t agent-retrieval:latest -f docker/Dockerfile .
```

Run:

```bash
docker run -d -p 30779:30779 --name agent-retrieval agent-retrieval:latest
```

### Kubernetes / Helm

From `agent-retrieval` directory:

```bash
helm install agent-retrieval ./helm/agent-retrieval/
# Or render only:
helm template agent-retrieval ./helm/agent-retrieval -n <namespace> -f ./helm/agent-retrieval/values.yaml
```

## Configuration

Main config file: `server/infra/config/agent-retrieval.yaml`.

Key sections:

- **project**: `host`, `port` (default 30779), `language`, `logger_level`, `debug`
- **ontology_query**, **ontology_manager**, **data_retrieval**, **operator_integration**: backend service URLs/ports
- **oauth**: Hydra OAuth (for public API)
- **redis**: optional Redis (e.g. sentinel) for cache
- **concept_search_config**, **deploy_agent**, **rerank_llm**: feature-specific settings

Secrets and sensitive values: `server/infra/config/agent-retrieval-secret.yaml` (excluded from version control as needed).

### Outbound TLS

Outbound HTTPS calls skip certificate verification by default, because default installs reach
endpoints with self-signed certificates. To verify instead:

| Helm value | Env | Default |
| --- | --- | --- |
| `outboundTLS.insecureSkipVerify` | `OUTBOUND_TLS_INSECURE_SKIP_VERIFY` | `true` |
| `outboundTLS.caSecretName` / `caSecretKey` (mounted at `/sysvol/tls-ca/`) | `OUTBOUND_TLS_CA_FILE` | empty |

With `insecureSkipVerify: false`, certificates are verified against the system trust store plus
the optional CA bundle; the bundle is ignored while verification is off. An unreadable bundle is
logged and verification falls back to the system trust store. Plain-HTTP in-cluster calls are
unaffected.

`options.max_concurrency` of the logic-property resolver is limited to 64; larger values are
rejected with 400 (0 or negative still means the default of 4).

## Monitoring and Operations

- **Ready**: `GET /health/ready`
- **Liveness**: `GET /health/alive`

- **Logging**: Structured logging; level and output configurable via config.
- **Tracing**: OpenTelemetry; enable and configure in `observability` config.

Outside `dev` mode, Helm configures the liveness probe with a 10-second period,
5-second timeout, and 5 consecutive failures before restart. Override these settings
through `service.livenessProbe`. The endpoint checks the service process only and
does not check Trace or other dependencies.

## Development

- Follow Go standard style and project conventions.
- Clean architecture: keep driver/driven adapters, interfaces, and logics clearly separated.
- Run `make lint` and `make test` (or `make test-cover`) before submitting.

## Version

See `VERSION` in the project root.

## Support

- **Team**: OpenBKN
- **Docs**: See `docs/` (PRD, APIs, releases).
