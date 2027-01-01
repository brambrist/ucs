# Implementation sequence

The YAML source reader now resolves a complete source document into a Go snapshot. The public reader types, retry wrapper, structured logger, and warmup staging functions also have unit tests. Versioned storage and the embedded reader have replica-set integration coverage.

## Storage, startup and build changes

Implemented in the order specified by [td.md](../../td.md). The startup
loader now lives in `internal/appconfig`. Normal startup checks the storage
version, and release builds track source changes.

Run `go vet ./...` and `go test ./...` after each step. For storage changes, also run the replica-set suites below with `UCS_TEST_MONGO_URI` set. Update the root README, affected command and package docs, and [CLI and interface contracts](interfaces.md) with each change.

### 1. Version the MongoDB storage schema

Start with `internal/store/mongo/driver/schema.go` and `schema_test.go`. Add the missing-schema error alongside the repository errors in `internal/store/mongo/repository.go`. Then wire the commands through `cmd/ucsd/storage.go`, `cmd/ucsd/main.go` and `cmd/ucsctl/main.go`. Share the schema operation between both binaries. Update the existing `Setup` callers in the driver, embedded reader, delivery, source and archive tests before removing the old entry point.

- [x] Move the existing collection and index setup into `driver.ApplySchema`. Write the version to `namespace` under `_id: "schema"` only after all five collections and both unique indexes are ready. Preserve the separate `application-publication` document. Start at version 2 so version 1 and a missing record exercise distinct cases.
- [x] Add `store.ErrSchemaMissing`, `CheckSchema` and `CheckSchemaAgainst`. Include the stored and required versions on mismatch. Direct operators to `schema apply` for a missing marker and to `--force-schema-override` for a mismatch.
- [x] Check the schema before server warmup in every mode. Allow the override with a warning only for missing or mismatched versions. Propagate database and decoding errors. Require explicit `--storage-setup` and a validated admin, backup or restore token for startup DDL.
- [x] Add `ucsctl schema apply|check` and `ucsd storage schema apply|check`. Apply before `storage migrate` and check before `delete-scope`. Keep legacy BSON conversion in the migration command.
- [x] Test all version comparisons, a fresh database, repeat application, failure before the marker write, and startup with each flag. Update the driver, delivery, CLI and archive fixtures to provision their test databases explicitly. Verify ordinary startup issues no DDL.
- [x] Exercise an upgrade from the current layout. Publish an application using the existing collections and indexes, remove the schema marker, and confirm startup fails with the apply instruction. Apply twice and verify the head, retained revisions and publication generation are unchanged. Read the published configuration after reapplying the schema. Also verify that an empty database with the marker accepts a first restore.

### 2. Separate MongoDB credentials

Centralize connection options for both binaries. Test the URI helper independently of MongoDB. For the role test, use a disposable replica set with authentication enabled and two users scoped to the same database.

- [x] Use `UCS_SCHEMA_MONGO_URI` for schema commands and explicit setup, and `UCS_MONGO_URI` for server data, change streams, migration writes and scope deletion. Close the setup client after DDL. Keep the two connections on the same target database. Test with separate roles and verify that ordinary server startup works with only data permissions.
- [x] Build URIs from a credential-free base, credentials and replica-set name. Accept `mongodb` and `mongodb+srv`, escape credentials and query values, preserve unrelated options and reject embedded credentials, empty bases and unsupported schemes. Test both schemes, multiple hosts, special characters, existing query parameters and error redaction.
- [x] Verify that the data user can publish and observe a change stream but cannot create indexes. Verify that migration applies the schema with the administrative connection before converting revisions with the data connection. Check that a missing schema URI stops explicit setup before any write.

### 3. Finish command YAML configuration

Move the loader and its tests from `internal/startup/options.go` and `options_test.go` together. Update the server, agent and storage parsers in `cmd/ucsd` and both the source and archive parsers in `cmd/ucsctl`. Keep the startup banner consistent across commands.

- [x] Move shared loading and resolution into `internal/appconfig`. Use one registration function per command and capture `flags.Visit` before setting file values. Test explicit `=false`, including flags after a CLI operand. Keep the existing size and validation checks.
- [x] Use `--config PATH`, then `./.<name>`, then `~/.config/<name>`. The file names are `ucsd.yaml` for server and storage, `ucs-agent.yaml` for the agent and `ucsctl.yaml` for the CLI. Fail on an unreadable explicit path or invalid file. Log the selected path or that defaults are in use. Recheck discovery on reload.
- [x] Allow only command-specific non-secret settings, including endpoints, database, retention, pool sizes, selectors and schema flags. Keep the MongoDB credentials type separate from YAML. Reject token and credential keys. Preserve `UCS_ADMIN_URL` as an environment input for the CLI. Test precedence, unknown fields, oversized files and redaction.
- [x] Add `deploy/*.example` templates and ignore filled local files. Update the local launcher setup instructions so operators can move credentials out of `ucsd.local.yaml` before upgrading.

### 4. Add opt-in TLS settings for test environments

Wire the three settings through `remote/reader.go`, `cmd/ucsctl/main.go` and the shared MongoDB connection options from step 2. Exercise the agent and CLI against local HTTPS test servers and the MongoDB option against a TLS-enabled replica set.

- [x] Add independent options for the agent upstream, CLI administrative HTTPS and MongoDB connections. Preserve `remote.New` and add a constructor with options. Keep verification enabled by default and warn when a bypass is active. Scope transport changes to the individual client.
- [x] Test default rejection and explicit acceptance of a self-signed certificate, warning output, and isolation between clients. Retain the existing redirect and loopback HTTP rules.

### 5. Make release builds incremental

Change the release binary rule in `Makefile`. Check the direct targets `make bin/ucsd` and `make bin/ucsctl` as well as `make build`, since the local launcher uses the direct server target.

- [x] Replace `FORCE` with Go files discovered by `find`, plus `go.mod` and `go.sum`. Prune Git, binary and temporary directories. Keep `$(BIN_DIR)` order-only and retain build metadata on rebuilds.
- [x] Run `make build` twice and verify the second run leaves both binary timestamps intact. Touch a shared Go source, verify both binaries rebuild, then verify the next run is current.

### 6. Verify documentation and upgrade order

- [x] Walk through the examples in the root and command READMEs, package docs, deployment templates and interface specification. Cover source upload and download, schema errors, credentials, config precedence, TLS warnings and migration.
- [x] For an existing installation, move secrets into the environment, provision the schema account and run `ucsctl schema apply` followed by `ucsctl schema check` against the target database before starting the upgraded server. Verify a data-only restart and a CLI source round trip. Follow the [reader upgrade order](../../cmd/ucsd/README.md) before converting legacy revisions.

## Completed: resolve the checkout fixture from YAML

- [x] Decode one source document using the [v1 schema rules](spec.md). Validate defaults and override types, reject duplicate keys and unknown fields, and retain descriptions in the source representation.
- [x] Convert the validated source to the existing resolver input. Resolve a selector and encode the resulting values as YAML for a snapshot using the supplied application revision.
- [x] Add table-driven tests that read the [checkout source](examples/checkout.yaml) from disk. Compare parsed output for global, DC, known host and unknown host selectors. Include explicit zero/false, missing defaults, and invalid input.
- [x] Demonstrate that worker-01 receives its own 500 ms timeout and inherits three retries from dc1. Change only the DC retry count in the test input and verify the host inherits the change. Compare against the [expected host file](examples/worker-01.resolved.yaml) before the change.

The fixture and validation tests pass under `go test -race ./...` without MongoDB. Publication-time rejection and revision checks follow in the storage milestone.

## Versioned storage progress

The [repository](../../internal/store/mongo/repository.go) validates mutations and publishes revision, head, audit metadata and pruning operations through a transaction interface. Unit tests exercise create/update races, deletion and recreation, rollback, retention, validation failure, transaction abort and a lost commit acknowledgement using a test double.

The [single-member replica-set fixture](../../internal/store/mongo/compose.test.yaml) is for transaction integration testing. From the repository root, run `docker compose -f internal/store/mongo/compose.test.yaml up -d --wait` to start it and `docker compose -f internal/store/mongo/compose.test.yaml down` to remove it. The [Go driver adapter](../../internal/store/mongo/driver/adapter.go) creates the collections and unique revision index, binds operations to a snapshot transaction, and retries an unknown commit on the same session. Run `go mod tidy` to resolve the driver dependencies, then run `UCS_TEST_MONGO_URI='mongodb://localhost:27018/?replicaSet=ucs-test' UCS_TEST_MONGO_FAILPOINTS=1 go test -race -v ./internal/store/mongo/driver` against the disposable fixture. The single-member fixture passed ten consecutive race-enabled runs, including concurrent creates and updates, rollback, pruning, and same-transaction commit retry. Multi-member primary election remains part of A11.

## Embedded reader and live cache

The [reader](../../embedded/reader.go) supports selector-only startup, full server staging, bounded LRU caching, and change-stream recovery. The live test interrupts a cursor, injects history loss, updates a DC during startup, then deletes and recreates the application. With the disposable fixture above, use `UCS_TEST_MONGO_URI='mongodb://localhost:27018/?replicaSet=ucs-test' UCS_TEST_MONGO_FAILPOINTS=1 go test -race -p 1 -count=1 ./...`. Serialize packages because both integration suites configure the same MongoDB failpoint.

## Milestone gates

| Order | Deliverable | Evidence required to finish |
| --- | --- | --- |
| 2. Versioned storage | Build a replica-set integration fixture and a MongoDB repository for heads, revisions, conditional publication, tombstones, retention and rollback. Reuse the YAML validator. | Two writers racing on one revision produce one commit. An invalid upload leaves the head unchanged. Verify retained history, recreation and ambiguous commit handling against the cluster (A2, A3, storage portion of A11). |
| 3. Embedded reader and live cache | Wire the repository into a Go reader. Add selector-only startup, coalesced misses, eviction, bounded stale reads and resumable change-stream processing. Implement the server scan and stream handoff using the existing warmup primitives. | A Go caller reads a stored revision and observes a later edit. Updates and deletes during warmup survive handoff. Interrupted scans publish nothing, and expired stream history triggers recovery (A4). |
| 4. Stand-alone delivery | Implement the server read endpoint, workload authentication, readiness, remote Go reader, loopback agent and atomic file writer. Wire shared read deadlines, one retry owner per request path, and structured diagnostics. | A server becomes ready only after warming all live applications. All delivery modes produce identical values for a revision. A failed refresh preserves the previous file. Exercise a primary election and cancellation across modes (A5, A10, A11). |
| 5. Administration and recovery | Implement authenticated CRUD, scoped RBAC, CLI upload/download, retained versions and archive backup/restore. | Concurrent and unauthorized edits preserve the correct head. A restored namespace reproduces retained history, and a corrupt archive publishes nothing (A3, A6, A7, A10). |
| 6. Deployment and capacity | Package zone deployments, telemetry and a reproducible load and failover harness. | Run three ready replicas per zone in two zones, exercise failover, and repeat the 10,000 aggregate reads/s benchmark at ten and thirty total instances. Record latency, errors, convergence and resource demand (A8, A9). |

Use the [acceptance scenarios](acceptance.md) for exact workloads and thresholds. Include package-level unit tests in each milestone, use controlled events and a fake clock for cache races and expiry, and run replica-set integration tests for database transactions, elections and change-stream continuity. Before production sizing, repeat the capacity run with the intended document sizes, selector distribution, cache hit rate and update rate.
