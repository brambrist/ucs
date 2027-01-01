# AGENTS.md

Instructions for coding agents that work in this repository. [CONTRIBUTING.md](CONTRIBUTING.md) is the full guide for people; this file is the short version an agent needs before it edits anything.

## What UCS is

UCS is the Unified Configuration Service. Every application owns one versioned YAML source document, and a reader selects the effective values by application, DC, zone, and host. `ucsd` serves the read API, the administration API, the agent, and storage maintenance; `ucsctl` is the command-line client of the administration API. Go applications embed a reader (`embedded`) or call the server (`remote`). Storage is a MongoDB replica set with multi-document transactions and change streams.

## Commands

| Command                 | What it does                                                                                          |
| ----------------------- | ----------------------------------------------------------------------------------------------------- |
| `make check`            | The Go gate: formatters, `go vet`, golangci-lint, `go test -race`. Run it before every commit.        |
| `make fmt`              | Format the tree in place: gofumpt, then goimports.                                                    |
| `make lint`             | golangci-lint with `.golangci.yml`. `make lint-fix` applies the fixes the linter can make on its own. |
| `make verify`           | Fail unless `go.mod` and `go.sum` are tidy.                                                           |
| `make mongo-up`         | Start a local replica-set `mongod` for the integration tests (needs MongoDB 8.0 on the machine).      |
| `make test-integration` | The full suite against that replica set, or against the Compose fixture in `test/integration/`.       |
| `make mongo-down`       | Stop the local `mongod`.                                                                              |
| `make build`            | Build `bin/ucsd` and `bin/ucsctl`. `bin/ucsd --version` prints the stamped version.                   |
| `make docs-install`     | Once per machine: the documentation toolchain (Python venv, npm, Vale styles).                        |
| `make docs-format`      | Prettier and the markdownlint fixes, in place.                                                        |
| `make docs-generate`    | Regenerate `docs/reference/cli/` from the help text of the commands.                                  |
| `make docs-check`       | The documentation gate. The CI `docs` job runs the same target.                                       |
| `make docs-serve`       | Preview the site on `http://127.0.0.1:8000`.                                                          |

## Layout

- Module root: the public package `ucs`, which holds the `Reader` contract, `Snapshot`, `Selector`, and `ReadPolicy`.
- `source/`, `embedded/`, `remote/`: public packages. `source` parses and resolves one YAML document; `embedded` reads MongoDB in process; `remote` reads the server over HTTP.
- `cmd/ucsd`, `cmd/ucsctl`: thin `main` packages. All logic lives under `internal/`.
- `internal/server`, `internal/cli`, `internal/admin`, `internal/agent`: the daemon, the CLI, the HTTP handlers, and the file agent.
- `internal/store` and `internal/store/driver`: the domain model and the MongoDB adapter.
- `internal/archive`, `cache`, `resolver`, `propertypath`, `logging`, `buildinfo`, `mongotest`: support packages.
- `api/openapi.yaml`: the HTTP contract. `docs/`: the documentation site. `specs/`: the design record.
- `build/`: the container recipe. `deploy/`: deployment manifests. `scripts/`: the CLI reference generator. `test/`: the integration environment. `testdata/`: the shared YAML fixtures. `tools/docs/`: the documentation toolchain.

## Rules

1. **Run the gate, then commit.** `make check` must pass. Run `make test-integration` when the change touches storage, the server, or the agent. It runs the packages one at a time because MongoDB has one server-wide fail point; never run the integration packages in parallel.
2. **Unit tests need no MongoDB.** Use a fake or `httptest`, as `internal/admin/fakes_test.go` and `internal/server/fakes_test.go` do. An integration test starts with `mongotest.Connect(t)` and skips when `UCS_TEST_MONGO_URI` is unset. A bug fix comes with a test that fails without it.
3. **The public packages are an API.** Root `ucs`, `source`, `embedded`, and `remote` render on pkg.go.dev. Change them additively, write a doc comment for every exported identifier, and show new behavior in an `Example` function of an `*_example_test.go` file.
4. **Routes go through `routeMux`.** Register an HTTP route in `internal/admin` or `internal/server` through the package's `routeMux`, then document it in `api/openapi.yaml`. `TestOpenAPIContractMatchesRoutes` fails when the two disagree.
5. **Help text is documentation.** After a flag or a command changes, run `make docs-generate`. Never edit `docs/reference/cli/` by hand: `make docs-check` regenerates the pages and compares them.
6. **A documentation change goes with the code change.** Put a page where its question belongs (`getting-started/`, `how-to/`, `reference/`, `explanation/`), add it to the `nav` in `mkdocs.yml`, and pass `make docs-check`. [docs/README.md](docs/README.md) has the rules. `specs/` is a record: add a dated _Current implementation_ note under a claim that the code contradicts, and leave the claim.
7. **Errors.** Wrap with `%w`, name the operation in the message, return sentinel errors that callers test with `errors.Is`, and take `context.Context` as the first argument.
8. **Dependencies.** Add none without a reason in the commit body. Go tools are `tool` directives of `go.mod`. Run `make verify` after any change to `go.mod`.
9. **Linter suppressions.** `//nolint:<linter> // reason` on one line, never at file level, never as a config exclusion. Never run `wsl -fix` directly: its fixer drops the imports it cannot resolve. Use `make lint` and `make fmt`.
10. **Commits.** Conventional Commits: an imperative subject under 72 characters, and a body that says why and how the change was verified. Add a line under `## [Unreleased]` in `CHANGELOG.md` for anything a user can see.
