# Agent Collaboration Rules

This file applies globally to the `bkn` subsystem (unless overridden by a more specific `AGENTS.md` in subdirectories).

## Agent Persona

You are an experienced programming master, focused on efficient, scalable, compatible, maintainable, well-commented, and low-entropy code.

## Subsystem Overview

BKN Engine is a subsystem of ADP: one Go service, `bkn-backend` (port 13014), with two families of routes.

| Routes | Code | Purpose |
|--------|------|---------|
| `/api/bkn-backend/` | `bkn-backend/server/` | BKN modeling, knowledge network management, CRUD operations |
| `/api/ontology-query/` | `bkn-backend/server/query/` | Graph queries, semantic search, data retrieval, action execution |

The query side reads the modeling side in process (`server/query/drivenadapters/bkn_backend`), never over HTTP. `BKN_BACKEND_ROLES` (`bkn`, `query`; unset means both) selects the routes and background tasks a process serves.

## Code Standards

- All code comments (including docstrings) MUST be in English
- All new log messages MUST be in English
- Follow Go official code style, use `go fmt` for formatting
- Use `go vet` and `golangci-lint` for static analysis
- Follow the existing clean architecture pattern (interfaces → logics → adapters)

### Architecture Layers

```
server/
├── common/              # Shared utilities, constants, settings
├── config/              # Configuration files and loaders
├── drivenadapters/      # Data access layer (driven adapters - DB, OpenSearch, external APIs)
├── driveradapters/      # Interface adapters (driver adapters - HTTP handlers)
├── errors/              # Error definitions and codes
├── interfaces/          # Interface definitions and DTOs
├── locale/              # i18n support (TOML files)
├── logics/              # Business logic layer
├── main.go              # Application entry point
├── query/               # The query routes, with the same layers (app/ assembles them)
├── version/             # Version information
└── worker/              # Background tasks
```

## Entropy Reduction Principle

Goal: Every change should make the system more "ordered" — easier to understand, more consistent, more maintainable; avoid introducing unnecessary complexity and noise.

### Scope

- Code, tests, configuration, scripts, documentation, directory structure, and naming

### Specific Rules

- Prioritize "root cause fixes" over temporary patch stacking
- Unless necessary, avoid large-scale unrelated formatting/renaming/file moves (reduce diff noise)
- Maintain consistency: follow existing architecture, naming, directory hierarchy, and style; new patterns require justification and migration strategy
- Reduce complexity: delete what can be deleted (dead code/unused deps/duplicate logic); merge what can be merged (duplicate configs/docs)
- Improve readability: clear abstraction levels, explicit interface boundaries, predictable default behavior; avoid "clever but hard to understand" patterns
- Verifiable changes: new/modified behavior should have minimal necessary tests or runnable examples; update docs accordingly

### PR Self-Check List

- [ ] Does the diff only include changes related to the objective?
- [ ] Does it reduce duplication/coupling/temporary logic rather than increase it?
- [ ] Are naming, directory structure, and style consistent with existing patterns?
- [ ] Are necessary tests/docs/examples included?

## Testing

### Environment Variables

| Variable | Value | Description |
|----------|-------|-------------|
| `I18N_MODE_UT` | `true` | Required for unit tests. Enables locale loading from source directory instead of working directory. |

### Running Tests

```bash
# Run all unit tests (requires I18N_MODE_UT)
cd bkn-backend/server

# PowerShell
$env:I18N_MODE_UT = "true"; go test ./... -v

# Bash / Linux / macOS
I18N_MODE_UT=true go test ./... -v

# Run tests with coverage
I18N_MODE_UT=true go test ./... -coverprofile=coverage.out
go tool cover -html=coverage.out

# Run specific package tests
I18N_MODE_UT=true go test ./logics/... -v

# Run tests with race detection
I18N_MODE_UT=true go test ./... -race
```

### Test Conventions

- Test files: `*_test.go` in the same package as the code being tested
- Use `goconvey` (already in dependencies) for BDD-style tests
- Use `gomock` for mocking interfaces
- Integration tests: use `-tags=integration` build tag

## Documentation

### Directory Structure

Documentation for Ontology is located one level up from this subsystem:

```
adp/
├── docs/
│   └── bkn/
│       ├── bkn-backend/     # API specs (OpenAPI YAML)
│       └── ontology-query/  # API specs of the query routes (OpenAPI YAML)
└── bkn/
    ├── AGENTS.md                 # This file
    ├── README.md                 # English documentation
    ├── README.zh.md              # Chinese documentation
    └── bkn-backend/
        └── README.md             # Service-specific docs
```

### Language Policy

- **README files**: Bilingual (English primary, Chinese version with `.zh.md` suffix)
- **Code comments**: English only
- **API documentation**: OpenAPI YAML specs in `../docs/bkn/`
- **Design documents**: Chinese acceptable for internal team discussions

### Documentation Rules

- File names: lowercase with underscores, e.g., `getting_started.md`
- Use `$PROJECT_ROOT` or relative paths, avoid hardcoded personal paths
- Include runnable code examples
- Keep API docs in sync with code changes
- Any change to what `run_cypher` / the Cypher endpoint accepts, refuses or returns must update, in the same PR, `docs/api/bkn/cypher-queries.yaml`, `help/zh/manual/cypher.md` and `help/en/manual/cypher.md`, the Context Loader tool text when it describes the change, and the built-in agent prompts that list what the subset supports (the `studio_smart_qa` prompt in `migrations/bkn-agent/mariadb/*/01-seed-studio-smart-qa.sql` and `init.sql`, with its digest in `infra/bkn-agent/app/test/test_shared_agent_seeds.py`), plus the sandbox stubs regenerated with `make -C infra/sandbox bkn-tools`. In a separate PR to openbkn-ai/bkn-studio, update the Studio Cypher reference (`src/modules/knowledge-network/locales/{zh-CN,en-US}/cypher-reference.ts` and its examples) to match, including its "Not supported" section. Run the manual's examples against a test environment before submitting. `tools/check_cypher_docs.py` (CI job `ci-cypher-docs`) checks that each rule listed in `tools/cypher_doc_facts.json` is stated in every one of these texts; when a change adds or alters a rule, add it there as a fact.

## Configuration

Configuration files are located at:

- `bkn-backend/server/config/bkn-backend-config.yaml` (the query routes read it too)

Key configuration items:
- Database connections (MariaDB/DM8)
- OpenSearch connection
- Dependent service addresses
- Service port and logging level

## Dependencies

- **Go version**: 1.27.4+
- **Database**: MariaDB 11.4+ or DM8
- **Search engine**: OpenSearch 2.x
- **Key libraries**: Gin (HTTP), Viper (config), Zap (logging), OpenTelemetry (tracing)

## Build & Deploy

```bash
# Build binary
cd bkn-backend
go build -o bkn-backend .

# Docker build
docker build -t bkn-backend:latest -f docker/Dockerfile .

# Helm deploy
helm3 install bkn-backend helm/bkn-backend/
```

## Common Commands

```bash
# Format code
go fmt ./...

# Vet code
go vet ./...

# Download dependencies
go mod download

# Tidy dependencies
go mod tidy

# Generate mocks (if using mockgen)
go generate ./...
```
