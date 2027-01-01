# UCS · Unified Configuration Service

UCS gives each application one versioned YAML configuration, selected by application, DC, zone, and host. A Go application embeds the reader and resolves its values in process; everything else reads the same resolved values through a loopback REST API or through a file that an agent replaces atomically. Everything is stored in a MongoDB replica set, and every change is one numbered, validated revision.

## Contents

- [How it works](#how-it-works)
- [Quickstart](#quickstart)
- [Read from Go](#read-from-go)
- [Run the project checks](#run-the-project-checks)
- [Repository guide](#repository-guide)
- [Documentation](#documentation)
- [Contributing](#contributing)

## How it works

1. An application owns one YAML source document: a schema of typed keys with defaults, and overrides per scope. [Source schema](docs/reference/source-schema.md)
2. An operator publishes the document with `ucsctl`, the command-line client. Each publication is one transaction and one revision, guarded by an ETag so that two editors can't overwrite each other. [Revisions](docs/explanation/revisions.md)
3. A reader selects a scope, a selector, and UCS overlays the values from the schema defaults through the global overrides down to the host: defaults, global, DC, zone, host. Every leaf a scope supplies replaces the one above it; everything else is inherited. [Resolution](docs/explanation/resolution.md)
4. The values reach the application one of three ways, all from the same revision: the embedded Go reader, `GET /v1/config/{application}` on `ucsd server`, or a YAML file that `ucsd agent` keeps in step. [Architecture](docs/explanation/architecture.md)

The checkout example resolves to these values. A host selector always names its zone.

| Selector                                 | `http.timeoutMs` | `http.retries` | `features.coupons` |
| ---------------------------------------- | ---------------- | -------------- | ------------------ |
| `checkout`                               | 1000             | 1              | true               |
| `checkout`, zone `dc1`                   | 750              | 3              | true               |
| `checkout`, zone `dc1`, host `worker-01` | 500              | 3              | true               |

Compare the [source document](testdata/checkout.yaml) with the [resolved host file](testdata/worker-01.resolved.yaml).

## Quickstart

From the repository root, with Docker and Go 1.26.12 or newer:

```sh
docker compose -f test/integration/compose.yaml up -d --wait
make build
export UCS_MONGO_URI='mongodb://127.0.0.1:27018/?replicaSet=ucs-test'
UCS_SCHEMA_MONGO_URI="$UCS_MONGO_URI" bin/ucsctl schema apply
UCS_SCHEMA_MONGO_URI="$UCS_MONGO_URI" bin/ucsctl schema check
export UCS_READ_ALL_TOKEN='dev-read-token'
export UCS_ADMIN_TOKEN='dev-admin-token'
bin/ucsd server --admin-application checkout --admin-actor operator
```

The local fixture uses one URI for both roles. In deployment, give the schema administrator a separate `UCS_SCHEMA_MONGO_URI`. Apply the schema before starting the server on each database. Keep tokens and authenticated URIs in the environment. See [configuration](docs/reference/configuration.md) for YAML discovery and test-only TLS flags.

In a second terminal, publish the example application and read it:

```sh
export UCS_ADMIN_URL='http://127.0.0.1:8080'
export UCS_ADMIN_TOKEN='dev-admin-token'
export UCS_READ_ALL_TOKEN='dev-read-token'
bin/ucsctl upload testdata/checkout.yaml --create
curl --fail --silent --show-error \
  -H "Authorization: Bearer $UCS_READ_ALL_TOKEN" \
  'http://127.0.0.1:8080/v1/config/checkout?zone=dc1&host=worker-01'
```

After the startup banner, the upload prints `ucsctl: uploaded checkout at "r1"`, and the read returns the `worker-01` document from the table above. The [Quickstart tutorial](docs/getting-started/quickstart.md) walks through the same path with every output explained, then publishes a second revision. The two token values are examples for a loopback listener; see [Run the read server](docs/how-to/run-server.md) for real credentials and TLS.

## Read from Go

Pass the YAML bytes of a source document to `source.Parse(data, revision)` from `github.com/brambrist/ucs/source`. It validates every scope and returns an immutable `ucs.Reader`. The checkout fixture is exercised by `go test ./source -run TestCheckout -v`.

The function below accepts a reader from the caller, wraps it with the default read policy, and resolves the `worker-01` selector. The policy defaults to 3 attempts, 600 ms per attempt, and 2 s overall; an earlier caller deadline wins.

```go
package checkout

import (
    "context"

    "github.com/brambrist/ucs"
)

// ReadWorkerConfig resolves the configuration of worker-01 in zone dc1.
func ReadWorkerConfig(ctx context.Context, source ucs.Reader) (ucs.Snapshot, error) {
    reader, err := ucs.WithReadPolicy(source, ucs.DefaultReadPolicy())
    if err != nil {
        return ucs.Snapshot{}, err
    }
    return reader.Resolve(ctx, ucs.Selector{
        Application: "checkout",
        Zone:        "dc1",
        Host:        "worker-01",
    })
}
```

Read a value from the snapshot by property path with `snapshot.Lookup("http.timeoutMs")`: dot-separated keys and zero-based sequence indices, as in `application.tags[0]`. The `found` flag separates a present `null` from a missing key. [Go API](docs/reference/go-api.md)

For MongoDB, open `embedded.Open` for one selector or `embedded.OpenServer` for every application, and close the reader before you disconnect the client. Each reader owns one change stream. [Embed the Go reader](docs/how-to/embed-reader.md) has a complete program, [Read policy](docs/explanation/read-policy.md) the retries.

## Run the project checks

From the repository root, with Go 1.26.12 or newer:

```sh
make check
```

`make check` is the local gate that CI runs: formatting (`gofumpt` and `goimports`), `go vet`, `golangci-lint` (with the `wsl` whitespace linter), and the unit suite with the race detector. The unit suite needs no MongoDB. The linters and formatters are tool dependencies of `go.mod`, so nothing needs a separate install.

Release builds track Go files, `go.mod`, `go.sum`, and the Makefile. A second `make build` skips current binaries. The version stamp reflects the last rebuild. Use `make -B build` to refresh it when only metadata changes.

The integration tests run against a disposable single-member replica set. Start it, run the suite, and stop it:

```sh
make mongo-up
make test-integration
make mongo-down
```

`make mongo-up` needs a local `mongod`, MongoDB 8.0. With Docker, `docker compose -f test/integration/compose.yaml up -d --wait` starts the same fixture instead. The suite runs one package at a time, because MongoDB has one server-wide fail point. [test/README.md](test/README.md) has the details.

The documentation has its own gate:

```sh
make docs-install
make docs-check
```

`make docs-install` puts the toolchain in place once, and `make docs-check` runs markdownlint, prettier, Vale, lychee, Spectral, and a strict MkDocs build. [docs/README.md](docs/README.md) is the guide for writing pages. `make help` lists every target.

## Repository guide

| Path                                                                                            | Contents                                                                                                                                                                 |
| ----------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Module root                                                                                     | Public Go types: the reader contract, the selector, the read policy, and snapshot lookup, with their tests.                                                              |
| [`source/`](source/source.go), [`embedded/`](embedded/reader.go), [`remote/`](remote/reader.go) | Public packages: the YAML source reader, the MongoDB-backed reader, and the HTTP reader.                                                                                 |
| [`internal/`](internal)                                                                         | `server`, `cli`, `store` and its MongoDB `driver`, `admin`, `agent`, `archive`, `cache`, `resolver`, `propertypath`, `logging`, `buildinfo`, and the `mongotest` helper. |
| [`cmd/ucsd`](cmd/ucsd/README.md), [`cmd/ucsctl`](cmd/ucsctl/README.md)                          | Thin `main` packages that call `internal/server` and `internal/cli`.                                                                                                     |
| [`api/`](api/README.md)                                                                         | `openapi.yaml`, the contract of the HTTP API, and the source of the REST reference.                                                                                      |
| [`docs/`](docs/index.md)                                                                        | The documentation site: MkDocs Material, Diátaxis layout, with [the writing guide](docs/README.md).                                                                      |
| [`build/`](build/README.md), [`deploy/`](deploy/topology.yaml)                                  | The container recipe and a topology example for a deployment renderer.                                                                                                   |
| `scripts/`                                                                                      | Generators of documentation that must not be edited by hand, such as the CLI reference pages.                                                                            |
| [`specs/`](specs/001-unified-config/spec.md)                                                    | The design record: specification, design, interfaces, implementation sequence, and acceptance scenarios, each with notes on the current implementation.                  |
| [`test/`](test/README.md), [`testdata/`](testdata/checkout.yaml)                                | The integration environment: the Compose fixture and the Makefile targets; shared YAML fixtures for the tests.                                                           |
| [`tools/`](tools/docs/requirements.txt)                                                         | The documentation toolchain: pinned Python and Node packages, and the MkDocs hook that renders the OpenAPI contract.                                                     |
| `.github/`, `.vscode/`                                                                          | The CI workflow, Dependabot, the code owners, the PR template; editor launch profiles for debugging.                                                                     |

## Documentation

The documentation site is in `docs/` and builds with `make docs-serve`. Start with the [Quickstart](docs/getting-started/quickstart.md); the [reference](docs/reference/configuration.md) lists every flag, variable, and limit; the [decisions](docs/adr/index.md) record why UCS is built the way it is. The [CLI reference](docs/reference/cli/ucsctl.md) is generated from the help text of the binaries.

## Contributing

Read [CONTRIBUTING.md](CONTRIBUTING.md) before a pull request. It covers the prerequisites, the checks, the commit convention, and where tests and documentation go. [SECURITY.md](SECURITY.md) says how to report a vulnerability privately, and [CHANGELOG.md](CHANGELOG.md) records what changed.
