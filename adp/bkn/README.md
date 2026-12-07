# BKN Engine

[中文](README.zh.md) | English

`adp/bkn` contains the BKN Engine backend services for Business Knowledge Network
modeling and query. It is part of BKN Foundry and is not a standalone product UI.

The subsystem is one Go service, BKN Backend (`bkn-backend/`, default port `13014`).
It serves two families of routes:

| Routes | Code | Responsibility |
| --- | --- | --- |
| `/api/bkn-backend/` | `bkn-backend/server/` | Knowledge network modeling, validation, import/export, concept indexing, metrics, risk types, versions, and action schedules |
| `/api/ontology-query/` | `bkn-backend/server/query/` | Object data query, property query, subgraph query, action execution, action logs, and metric data query |

The query routes read the modeling side in process. `BKN_BACKEND_ROLES` (`bkn`,
`query`, or both when unset) selects which routes and background tasks a process
serves, so the two can run as separate workloads from the same image.

## Capability Scope

Implemented and actively maintained capabilities:

- Knowledge network CRUD and validation.
- Object type, relation type, action type, concept group, metric, risk type, and action schedule management.
- BKN package import/export through the public API.
- Concept indexing and search through OpenSearch plus the configured embedding model.
- Object instance, object property, subgraph, and object-started subgraph queries.
- Action execution with asynchronous execution records, status query, logs, and cancellation.
- Metric query and dry-run execution through the query routes and VEGA resource data.
- Trace outbox inspection and manual retry/abandon operations for BKN Trace integration.

Known boundaries:

- Branch is supported as a model/query dimension, but this directory does not expose a complete branch lifecycle API such as create, merge, publish, or rollback.
- Fine-grained permission integration is not fully enforced in `bkn-backend`; some permission hooks are still disabled in the service layer.
- Natural-language planning and high-level context retrieval are handled by `adp/context-loader`, not by `adp/bkn` directly.
- Query execution depends on BKN metadata, VEGA resource data, OpenSearch indexes, and model-factory embedding configuration.
- Some advanced metric fields are only partially available end to end; use the OpenAPI notes and integration tests as the source of truth.

## Repository Layout

```text
adp/bkn/
  bkn-backend/       # The BKN service; query routes under server/query/
  AGENTS.md          # Agent collaboration rules for this subsystem
  README.md          # This file
  README.zh.md       # Chinese overview
```

`server/` and `server/query/` follow the same broad layout:

```text
server/
  common/            # Shared helpers, settings, and condition handling
  config/            # Local configuration files
  drivenadapters/    # Database, OpenSearch, model-factory, VEGA, and downstream clients
  driveradapters/    # HTTP handlers and routers
  errors/            # Service error definitions
  interfaces/        # DTOs and service interfaces
  locale/            # i18n resources
  logics/            # Business logic
  main.go            # Service entrypoint
```

`server/` also contains `worker/` for background indexing and job execution,
and `bkn-specification/` for BKN package parsing/import-export support.
`server/query/app` assembles the query routes; `server/app` boots the process
and mounts them.

## API Documentation

The canonical API documentation lives at the repository root:

| Service | OpenAPI source |
| --- | --- |
| `/api/bkn-backend/` | `docs/api/bkn/*.yaml` |
| `/api/ontology-query/` | `docs/api/ontology-query/ontology-query.yaml` |

Generate or lint docs from the repository root:

```bash
npm install
make api-docs-lint
make api-docs-html
```

Public API prefixes:

```text
/api/bkn-backend/v1
/api/ontology-query/v1
```

Internal API prefixes:

```text
/api/bkn-backend/in/v1
/api/ontology-query/in/v1
```

## Local Development

Prerequisites:

- Go 1.27.4+
- MariaDB 11.4+ or DM8
- OpenSearch 2.x
- Running dependencies configured in `bkn-backend/server/config/bkn-backend-config.yaml`

Run BKN Backend:

```bash
cd adp/bkn/bkn-backend/server
go mod download
go run main.go
```

Health checks:

```bash
curl http://localhost:13014/api/bkn-backend/v1/health
curl http://localhost:13014/api/ontology-query/v1/health
```

## Testing

The service's Makefile is the standard local entrypoint.

```bash
cd adp/bkn/bkn-backend
make test
make test-cover
make lint
make ci
make test-helm
```

Unit tests require `I18N_MODE_UT=true`; the Makefile sets it automatically.

## Deployment

The normal deployment path is through the installer and release manifests in
[openbkn-deploy](https://github.com/openbkn-ai/openbkn-deploy).

For service-level image/chart work:

```bash
cd adp/bkn/bkn-backend
docker build -t bkn-backend:latest -f docker/Dockerfile .
```

The Helm chart is kept next to the service:

```text
adp/bkn/bkn-backend/helm/bkn-backend/
```

## Notes for Maintainers

- Keep this README aligned with the actual routers and root OpenAPI files.
- Do not reintroduce links to legacy `api_doc/*.html` outputs.
- If a capability is implemented by another subsystem, name that subsystem instead
  of describing it as native to `adp/bkn`.
