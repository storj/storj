# Storj Development Guide for Claude

## Overview

Storj is a decentralized cloud storage network where data is encrypted, split into pieces using erasure coding, and distributed across thousands of storage nodes worldwide. This repository contains the core components that power the network.

### Key Architectural Concepts

**Data Flow**: Files → Encryption → Erasure Coding (80 pieces, 29 needed to recover) → Distributed Storage Nodes → Metadata stored in Satellite

**Core Components**:
- **Satellite**: Centralized coordinator managing metadata, node selection, payments, and network health
- **Storage Nodes**: Distributed edge nodes storing encrypted file pieces
- **Uplink**: Client library for uploading/downloading data (separate repository)

## Build/Test/Lint Commands

- Build: `go build ./...` or `go build ./cmd/[component]`
- Single Test: `go test -v ./package/path -run TestName`
- Lint: `make llint`
- Lint only one package: `make llint LINT_TARGET=./<directory>`
- Format imports: `gci write --section Standard --section Default --section 'Prefix(storj.io/)' <file>`

### Running Unit Tests

- Database tests read their connection strings from `STORJ_TEST_POSTGRES`, `STORJ_TEST_COCKROACH` and `STORJ_TEST_TIDB`. When a variable is empty or `omit`, those tests are **skipped, not failed**. A green run without the variable set has not tested any database code.
- By default run unit tests with Postgres (`test-with-postgres` skill). For metabase changes also run TiDB (`test-with-tidb` skill).
- CI (`Jenkinsfile.verify`) runs Postgres and TiDB; Cockroach is omitted there.
- Makefile targets that start the databases in Docker: `make test/postgres`, `make test/tidb`, `make test/cockroach` (`make test` = Postgres + Cockroach). Narrow them with `TEST_TARGET=./satellite/metabase/...`.

## Code Style Guidelines

- Packages: Use `storj.io/storj/...` import paths
- Commit style: `{scope}: {message}` format (e.g., `satellite/metainfo: add validation`). Never add AI attribution (author, committer or other additional lines) to the commit.
- Error handling: Always check errors, use proper context. Use `github.com/zeebo/errs`. Wrap errors from external sources.
- Naming: Use descriptive names, prefer clarity over brevity
- Go formatting: Follow standard Go conventions (`gofmt`)
- Import order and grouping:
    * First group should include standard golang SDK libraries
    * Next group the 3rd party libraries
    * Last group: all the `storj.io` libraries.
- Import orders can be forced with `gci write --section Standard --section Default --section 'Prefix(storj.io/)'`
- Use `monkit` instrumentation patterns for metrics (Usually it's the `defer mon.Task()(&ctx)(&err)` pattern)
- Comments: Use meaningful comments for complex code sections. Only mention the return types when it add additional info.
- Tests: Write comprehensive tests for new functionality

## Repository Structure

Storj is a distributed cloud storage network with components:
- `./satellite`: Manages metadata, payments, and network orchestration
- `./storagenode`: Stores encrypted file pieces
- `./multinode`: Component to manage multiple storagenodes together
- `./shared` and `./private`: generic tools which can be used from both, or even from external locations (prefer `./shared`)
- `./cmd`: Command-line entry points for all components
- `./web`: Frontend applications (Vue 3 + TypeScript for satellite console and storage node dashboard)

### Satellite Subsystems (./satellite)

The satellite is a modular monolith. Key areas:

**Metadata & Storage**:
- `metabase`: Core metadata storage (segments, objects, buckets) - uses PostgreSQL/CockroachDB/TiDB
- `metainfo`: gRPC API for object metadata operations (upload/download/delete)
- `buckets`: Bucket management

**Data Integrity & Repair**:
- `repair/checker`: Scans for under-replicated segments
- `repair/repairer`: Coordinates piece repair with storage nodes
- `repair/queue`: Prioritizes segments needing repair
- `audit`: Verifies storage nodes are storing data correctly

**Node Management**:
- `overlay`: Node discovery and reputation tracking
- `contact`: Storage node check-ins and communication
- `nodeselection`: Algorithms for selecting nodes (geofencing, subnet diversity)
- `nodeevents`: Tracks node lifecycle events
- `reputation`: Manages node reliability scores

**Accounting & Billing**:
- `accounting`: Tracks storage and bandwidth usage
- `accounting/tally`: Counts stored data
- `accounting/rollup`: Aggregates usage for billing
- `payments`: Stripe integration for customer billing
- `compensation`: Storage node payout calculations

**User Management**:
- `console`: Web console backend (user, project, API key management)
- `console/consoleweb`: HTTP API and web server
- `admin`: Administrative API for support operations

**Garbage Collection**:
- `gc/sender`: Sends bloom filters to storage nodes
- `gc/bloomfilter`: Generates filters of retained pieces
- `gc/piecetracker`: Tracks piece deletions

**Other Systems**:
- `orders`: Bandwidth allocation and settlement
- `gracefulexit`: Managed node departure protocol
- `emission`: Carbon emissions tracking
- `analytics`: Usage analytics and telemetry

## Architecture Patterns

### Satellite Wiring: Two Builds

The satellite has two ways of putting services together. **Production runs the modular build**, so every satellite service must be wired there. The legacy peer is kept only for old tests.

**Modular build (what prod runs)**: `satellite/satellite/main.go` → `satellite/run`. The prod image (`satellite-modular`) runs it as `satellite <subcommand>` (`api`, `core`, `repair`, `ranged-loop`, `auditor`, `gc-bf`, `gc-sender`, `admin`, `console`, `change-stream`, …). Ignore the "EXPERIMENTAL" comment in `satellite/satellite/main.go`; this is the prod entry point.
- Built on the `mud` dependency injection library (`shared/mud`, see its README).
- Each package has a `mud.go` with `func Module(ball *mud.Ball)` that registers its components: `mud.Provide[*Service](ball, NewService)`, `config.RegisterConfig[Config](ball, "prefix")`, and `mud.View` for parts of `satellite.DB`. `satellite/mud.go` calls all package modules; some components are provided there directly because of circular dependencies.
- `Run(ctx) error` and `Close() error` methods of a component are found and called automatically.
- Each subcommand in `satellite/run/<name>.go` has a `GetSelector` that lists the components that run in that process. A component that is provided but not selected (and not a dependency of a selected one) never runs.

**Legacy peer (`cmd/satellite`, used by testplanet)**: `satellite/peer.go` (`DB` interface, `Config`), `satellite/api.go`, `core.go`, `repairer.go`, `rangedloop.go`, … construct services by hand. It is kept only for the existing testplanet tests; new services do not need to be wired here.

**Trap**: testplanet uses the legacy peer, so a green testplanet test does not prove the modular wiring works. A missing `mud.Select`, or a dependency tagged `mud.Optional`/`mud.Nullable` that nothing selects, silently gives a nil or no-op in prod while the legacy peer works. This happened to the node selection trackers (choice-of-N picked nodes at random in prod). Wiring is tested in `satellite/run/*_test.go` (see `TestApi`: assert that your component is in `mud.FindSelectedWithDependencies` for its subcommand) and with `mudplanet` (`shared/mudplanet`, e.g. `satellite/smoke_test.go`).

**Prefer `mudplanet` over testplanet.** Write new integration tests with mudplanet. testplanet is legacy, and all testplanet tests should be migrated to mudplanet eventually.

### Database Abstraction (DBX)
- Schema defined in `.dbx` files under `satellite/satellitedb/dbx/`
- DBX generates Go code for PostgreSQL and CockroachDB
- Access via interface methods on `satellite.DB` (the `DB` interface in `satellite/peer.go`)
- Example: `DB.OverlayCache()` returns the overlay database interface
- The metabase is separate: it has its own adapters (Postgres/Cockroach in `satellite/metabase/db.go`, TiDB in `satellite/metabase/adapter_tidb.go`)

### Ranged Loop Pattern
For efficient processing of large datasets:
- `satellite/metabase/rangedloop`: Parallel processing of metabase segments
- Multiple observers can process segments concurrently
- Used by repair checker, garbage collection, accounting tally

### Monkit Instrumentation
All service methods should include monitoring:
```go
func (s *Service) Method(ctx context.Context) (err error) {
    defer mon.Task()(&ctx)(&err)  // Tracks execution time and errors
    // ... implementation
}
```

### Error Wrapping
Use `github.com/zeebo/errs` for error classes:
```go
var Error = errs.Class("mypackage")
return Error.Wrap(err)  // Wrap external errors
return Error.New("description")  // Create new errors
```

### Configuration
- All services use struct-based configuration
- Legacy peer (old tests only): configs are composed in `satellite.Config` (in `satellite/peer.go`)
- Modular build: each config is registered in the package's `mud.go` with `config.RegisterConfig[Config](ball, "prefix")`. Use the same prefix as the flag name of the field in `satellite.Config` (e.g. `NodeEvents` → `"node-events"`), so both builds read the same flags.
- Can be set via CLI flags, environment variables, or YAML files

## Common Workflows

### Adding a New Satellite Service

1. Create package under `./satellite/myservice/`
2. Define Config struct and Service struct, with monkit instrumentation
3. Add database interface to `satellite.DB` if needed (plus DBX schema and migration, see below)
4. Add `satellite/myservice/mud.go` with `Module(ball)` (`mud.Provide` + `config.RegisterConfig`), call it from `satellite/mud.go`, and add `mud.Select[*myservice.Service](ball)` to the selector of each subcommand in `satellite/run/` that should run it
5. Write tests: unit or mudplanet tests for behavior (not testplanet), and a check in `satellite/run/<subcommand>_test.go` that the subcommand selects the component

### Database Schema Changes

Satellite DB (`satellitedb`):
1. Modify `.dbx` files in `satellite/satellitedb/dbx/`
2. Add a migration step with the next `Version` to the list in `satellite/satellitedb/migrate.go`
3. Add `satellite/satellitedb/testdata/postgres.vN.sql`, following `satellite/satellitedb/testdata/README.md` exactly
4. Run `go generate ./satellite/satellitedb/...` (regenerates DBX code and `migratez.go` from the latest testdata file; or use the `dbx-regenerate` skill)
5. Run `./satellite/satellitedb/...` tests with Postgres

Metabase: add a step to `PostgresMigration` in `satellite/metabase/db.go` and update the TiDB schema in `satellite/metabase/adapter_tidb_scheme.sql`, then test with Postgres and TiDB. TiDB has a single "initial setup" migration step, so editing the schema file does not change existing prod TiDB databases; that needs a separate rollout.

### Adding API Endpoints

**Console API** (HTTP):
- Add methods to `satellite/console/service.go`
- Add HTTP handlers in `satellite/console/consoleweb/`
- Update generated API docs in `satellite/console/consoleweb/consoleapi/apidocs.gen.md`

**Metainfo API** (gRPC):
- Modify `satellite/metainfo/endpoint.go`
- Update proto definitions if needed

**Admin API**:
- Add endpoints in `satellite/admin/`

### Running Local Development Environment

See `DEVELOPING.md` for detailed instructions:
- Use `storj-up` for local multi-node setup
- Supports PostgreSQL and CockroachDB backends
- Frontend development requires npm for web applications

## Domain Glossary

- **Stripe**: A fixed-size subdivision of a remote segment that serves as the erasure encoding boundary. Each stripe is erasure encoded individually to generate multiple erasure shares. Stripes are the unit on which audits are performed.
- **Erasure Share**: Output of erasure coding a single stripe. Each stripe generates multiple erasure shares with indices (e.g., 0, 1, 2, ..., n-1). Only a subset of erasure shares are needed to recover the original stripe (e.g., 29 out of 80 shares).
- **Piece**: Data stored on a single storage node for a remote segment. A piece is the concatenation of all erasure shares with the same index from all stripes in that segment. For example, the piece at index 3 contains the 3rd erasure share from every stripe in the segment.
- **Segment**: A portion of a file (typically 64 MB). Remote segments are composed of multiple stripes that are erasure encoded. Inline segments (small data) are stored directly without erasure encoding.
- **Object**: A complete file in the metabase (may consist of multiple segments)
- **Node ID**: Unique identifier for a storage node (derived from node's public key)
- **Satellite ID**: Unique identifier for a satellite
- **Uplink**: Client software for uploading/downloading data
- **Metabase**: The database storing object/segment metadata
- **Order**: Cryptographic authorization for bandwidth usage
- **Graceful Exit**: Protocol for storage nodes to leave network safely
- **Audit**: Process of verifying storage nodes store data correctly
- **Repair**: Process of regenerating lost pieces on new nodes
- **Tally**: Counting stored data for accounting purposes
- **Rollup**: Aggregating usage data over time periods

## Testing

### Test Types
- **Unit tests**: Standard Go tests alongside code (`*_test.go`)
- **Integration tests**: Use `mudplanet` (`shared/mudplanet`); it uses the modular wiring that prod runs. testplanet (legacy peer wiring) is only for existing tests, which should be migrated to mudplanet
- **Modular wiring tests**: `satellite/run/*_test.go` check that each subcommand selects its components
- **DBX tests**: Test database operations with multiple backends
- **Backward compatibility tests**: In `testsuite/backward-compatibility/` (run in premerge CI, not in verify)
- **UI tests**: Playwright tests in `testsuite/playwright-ui/` (`make test/integration/ui`); frontend unit tests in `web/satellite/tests/unit/`

### Test Patterns
- Use `mudplanet` for new integration tests requiring full satellite + nodes (not `testplanet`)
- Mock external dependencies (Stripe, email services)
- Use `satellite.DB.Testing()` for database test utilities
- Prefer table-driven tests for multiple input scenarios

## Additional Resources

- **DEVELOPING.md**: Detailed development setup and workflows
- **CONTRIBUTING.md**: How to contribute code and report issues
- **docs/testplan/**: Test plan templates and existing test plans
- **satellite/console/consoleweb/consoleapi/apidocs.gen.md**: Console API reference
- **satellite/admin/api-docs.gen.md**: Admin API reference
- Design documents: https://github.com/storj/design-docs
