# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html). UCS has no tagged release yet, so everything below is unreleased.

## [Unreleased]

### Added

- Schema commands for `ucsctl` and `ucsd storage` use `UCS_SCHEMA_MONGO_URI` to provision version 2. The server checks the marker before warming the cache. Apply the schema before upgrading each database.
- Server, agent and CLI commands read non-secret YAML settings, report their sources, and offer separate test-only TLS overrides.

- Documentation site under `docs/`: MkDocs with the Material theme in strict mode, laid out by Diátaxis, with a quickstart, how-to guides, reference pages, explanations, architecture decision records, and an index of the specifications. `docs/README.md` is the guide for writing pages.
- Documentation toolchain and gate: `make docs-install`, `make docs-format`, `make docs-check`, `make docs-build`, and `make docs-serve`. The gate runs markdownlint-cli2, prettier, Vale at error level, lychee offline on local links and anchors, Spectral on `api/openapi.yaml`, and the strict build.
- OpenAPI contract `api/openapi.yaml` for the HTTP API, rendered on the REST reference page, with a Spectral ruleset.
- CI workflow: lint, unit tests with the race detector on three toolchain and OS cells, cross-compilation checks, integration tests against the Compose fixture, `govulncheck`, `make build` with a `--version` check, a container image build that's never pushed, and a documentation job that runs when a documentation input changes.
- Dependabot configuration for the Go modules, the GitHub Actions, the base images, and the documentation toolchain.
- Container recipe `build/Dockerfile`: static `ucsd` and `ucsctl` on distroless `static`, running as `nonroot`, with `build/README.md`.
- `--version` for `ucsd` and `ucsctl`, printing the version, the commit, and the build time that `make build` stamps in through `internal/buildinfo`.
- `make lint`, `make lint-fix`, `make fmt`, `make fmt-check`, and `make check`, with golangci-lint, gofumpt, and goimports as tool dependencies of `go.mod` and a deliberate linter configuration in `.golangci.yml`.
- `internal/mongotest` for the integration tests, the Compose fixture `test/integration/compose.yaml`, `test/README.md`, and the targets `make mongo-up`, `make mongo-down`, and `make test-integration`.
- Go API: `ucs.SingleAttemptReader` and `embedded.Reader.ResolveOnce` for callers that own their retries; `ucs.Selector.Parents`; `store.IndeterminateCommit`, which names the revision of an unconfirmed commit; `store.ErrScopeDeleted`; `ucs.Snapshot.Document`, which decodes a snapshot once for many lookups.
- `driver.Adapter.MigrateLegacyReport`, which skips the legacy revisions it can't convert and reports them, and a `schema_version` marker in the `namespace` collection at the end of a run.
- `CONTRIBUTING.md`, `SECURITY.md`, `.github/CODEOWNERS`, and a pull request template.
- Fuzz targets for the property path, the source parser, and the override patch, and benchmarks for the cache, the parser, the resolver, and the snapshot lookup.

### Changed

- The module path is `github.com/brambrist/ucs`, so the repository can be fetched with `go get`.
- `go.mod` requires Go 1.26.12, and the dependency bumps carry the fixes for `golang.org/x/net` that `mongo.Connect` reaches.
- `cmd/ucsd` and `cmd/ucsctl` are thin `main` packages. The daemon logic moved to `internal/server` and the client logic to `internal/cli`, both behind entry points that take their dependencies as parameters.
- `internal/store/mongo` is `internal/store`, with the MongoDB binding in `internal/store/driver`, so the package name matches the name every caller already used.
- The shared YAML fixtures moved from `specs/` to `testdata/` at the module root.
- `ReadPolicy.Normalized` validates every policy the same way: the zero value means the default, and the per-attempt timeout must not exceed the total one (`ErrInvalidReadPolicy`). A deadline that ends a call keeps the last attempt's cause.
- Source validation failures wrap `source.ErrInvalidSource` with the path and the line of the fault; nesting is bounded at 64 levels; a parameter of type `number` always resolves to a float; `Selectors` is sorted.
- The remote reader returns `remote.ErrUnauthorized` for `401` and `403`, carries an excerpt of the response body in its errors, drains the bodies it doesn't use, and retries `5xx`.
- The embedded reader marks itself ready only once a resumed stream is live, resyncs after repeated clean exits of the stream, and wraps warm-up and refresh failures in `ErrUnavailable`.
- The admin routes take option structs, and their status mapping is consistent: a deleted scope is `409`, an invalid source is `422` with the validation text, an unconfirmed commit is a distinct `503` that names the candidate revision, and restore bodies are size-limited.
- The server validates its whole configuration, including the read policy and token whitespace, before it contacts MongoDB. `ucsd --help` prints usage to stdout with exit code `0`.
- The cache staggers the expiry of a published generation and exposes its entry TTL.
- MongoDB transactions run their abort, session end, and cursor close on a context that outlives the request, so an expired request no longer holds the namespace lock. An unknown commit result is retried on the same session with jittered exponential backoff, from 20 ms up to 500 ms.
- Archives read revision sources up to 16 MiB instead of a private 1 MiB cap, and `Encode` refuses an oversize revision up front with `archive.ErrSourceTooLarge` instead of producing a backup that can't be restored.
- The warm-up scan reads the revisions and the fragments of all heads with one query per collection.
- `make build` rebuilds when sources or build inputs change, and `make verify` is read-only (`go mod tidy -diff`).
- `README.MD` is `README.md`, with `.editorconfig` and `.gitattributes` for a consistent tree across platforms.

### Fixed

- `make mongo-up` hands the forked `mongod` absolute paths: with relative ones it started a listener and then exited, because `--fork` changes the working directory to `/`.
- `ucsd agent --output` no longer breaks cross-compilation: `flock` is isolated to the platforms whose `syscall` package has it, and the others get a clear error.
- A waiter of a shared cache fill no longer inherits another caller's timed-out attempt as a `503`: the cache compares errors with `errors.Is`, so the waiter starts a fill of its own.
- The gosec findings are resolved without weakening the rule set: the revision conversions go through `store.SnapshotRevision`, and the path elements of the CLI go through `url.PathEscape`.
- The deferred `Close` and `Remove` calls state whether their error matters, instead of dropping it silently.
- `TestSharedFillInvalidation` asserts both results of its shared fill, instead of one twice.
- The listener and the test request are bound to their context, as `noctx` requires.

[Unreleased]: https://github.com/brambrist/ucs/compare/main...HEAD
