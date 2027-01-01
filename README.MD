# UCS · Unified Configuration Service

UCS gives each application a versioned YAML configuration selected by application, DC, zone, and host. Go applications can embed a reader. The stand-alone design gives other applications the same resolved values through a localhost REST API or an atomically updated file.

**Project status.** The Go reader contract, YAML source reader, retry policy, property resolver, startup cache primitives, and structured logger have unit tests. The MongoDB adapter and embedded reader support replica-set transactions and live subscriptions. UCS includes a stand-alone read server, remote Go reader, agent, administration API, and CLI. [Implementation sequence](specs/001-unified-config/tasks.md)

## Run the project checks

From the repository root, with Go 1.25 or later, run the following commands. The unit suite runs locally without a MongoDB cluster.

```sh
go test ./...
go test -race ./...
go vet ./...
```

## Debug Go locally

Install [Delve](https://github.com/go-delve/delve) for your Go toolchain and
put `dlv` on your `PATH`. From the repository root, build and launch either
command under Delve.

```sh
make debug
dlv exec ./bin/debug/ucsd -- server --database ucs
dlv exec ./bin/debug/ucsctl -- download checkout
```

`make debug` keeps source paths and debugging symbols and disables compiler
optimizations and inlining. It writes the binaries to `bin/debug/`. Arguments
after `--` go to the UCS command. Set the normal runtime environment described
in the [server](cmd/ucsd/README.md) and [CLI](cmd/ucsctl/README.md) guides.

To debug a single unit test without MongoDB, run:

```sh
dlv test ./source -- -test.run '^TestCheckout$'
```

At the Delve prompt, use `break main.main` for a command or `break TestCheckout`
for the test, then `continue` to reach the breakpoint.

In VS Code, install the Go extension (`golang.go`), open the repository root,
and choose **UCS: Debug server**, **UCS: Debug CLI download**, or
**UCS: Debug TestCheckout** in **Run and Debug**. Press **F5** to start.
The server and CLI profiles run `make debug` first and inherit the editor's
environment. For those profiles, start VS Code from an environment with the
required UCS variables set. Edit `.vscode/launch.json` to change command arguments.

## Inspect startup settings

Run `ucsd --version` or `ucsctl --version` to print the version, commit, and
build date. Both commands log a JSON startup banner to stderr with the build
metadata, selected mode, and effective settings. Each setting includes its
source (`linearg`, `env`, `conf file`, or `default`). The banner masks
credentials and connection URLs.

Commands read a flat YAML mapping of non-secret flags. UCS looks for
`--config PATH`, then `./.<name>`, then `~/.config/<name>`. Use
[ucsd.yaml](deploy/ucsd.yaml.example) for the server and storage,
[ucs-agent.yaml](deploy/ucs-agent.yaml.example) for the agent, and
[ucsctl.yaml](deploy/ucsctl.yaml.example) for the CLI. Use the flags supported
by the selected command. Schema commands also accept the server and CLI
templates and use their MongoDB settings.

Explicit flags, including `=false`, override file values. Omitted settings
use built-in defaults. UCS logs the file path or that defaults are in use.
Unknown keys, duplicate keys and files over 1 MiB fail startup. Supply
tokens and MongoDB URIs through the environment. Move any existing
`UCS_*` entries out of `ucsd.local.yaml` before using the local launcher.

```yaml
database: ucs
listen: "127.0.0.1:8080"
read-timeout: 2s
```

With the required credentials in the environment, start the server with
`ucsd server --config server.yaml`. The same option is available for the
agent, storage, and CLI subcommands.

On Linux, use `./stop-local.sh` to request graceful shutdown of a server
started by `./start-local.sh`. Use `./stop-local.sh reload` to send
`SIGHUP`. The server and agent handle `SIGHUP` by stopping the current
instance, rereading the startup YAML, and starting again in the same process.
The listener is briefly unavailable during reload. A failed restart exits
with an error. `SIGTERM` and Ctrl+C request shutdown.

For test environments with self-signed certificates, the agent accepts
`--upstream-tls-skip-verify`, the CLI accepts `--admin-tls-skip-verify`
and MongoDB connections accept `--mongo-tls-skip-verify`. These settings
default to false. Each bypass emits a warning and applies only to its own
client. The MongoDB flag enables TLS and skips server certificate verification.

Run `make build` to compile the release binaries. Make tracks Go sources,
`go.mod`, `go.sum` and the Makefile. Repeating the build with current
binaries skips compilation. Build metadata reflects the last rebuild.

## How a server inherits configuration

Each YAML source document defines typed keys, required defaults, optional descriptions, and overrides. Resolution applies defaults, then global, DC, zone, and host overrides. Each supplied leaf replaces the previous value. Omitted properties inherit, including siblings inside the same object. Explicit values such as zero and false are preserved.

A resolved YAML mapping can contain both parameters and nested mappings. UCS
preserves strings, integers, floats, booleans, sequences, and explicit null
values. Declare a parameter with `nullable: true` to allow a null default or
full-source override. A null in an override PATCH removes the override and
restores inheritance.

The checkout example produces these effective values. A host selector always includes its zone. [Complete source YAML](specs/001-unified-config/examples/checkout.yaml) · [Resolved worker file](specs/001-unified-config/examples/worker-01.resolved.yaml)

| Selector | http.timeoutMs | http.retries | features.coupons |
| --- | ---: | ---: | --- |
| checkout | 1000 | 1 | true |
| checkout / dc1 | 750 | 3 | true |
| checkout / dc1 / worker-01 | 500 | 3 | true |

Updating the DC retry count changes the value inherited by worker-01 while preserving its host-specific timeout.

## Read from Go

For a local source document, read the YAML bytes and pass them to `source.Parse(data, revision)` from `feanor/ucs/source`. It validates all scopes and returns an immutable `ucs.Reader`. Supply the revision associated with those bytes. The checkout fixture can be exercised with `go test ./source -run TestCheckout -v`. [Source reader](source/source.go)

The following application function accepts a reader supplied by the caller. It returns a snapshot containing the application revision and caller-owned YAML bytes. The retry policy defaults to three attempts, 600 ms per attempt, and two seconds overall. An earlier caller deadline takes precedence. [Reader contract](client.go) · [Read policy](read_policy.go)

Use `snapshot.Lookup("application.runtime.worker.tags[0]")` to read a value by
dot-separated path and zero-based sequence index. The returned `found` flag
distinguishes a present null from a missing property.

```go
package checkout

import (
    "context"

    "feanor/ucs"
)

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

In a long-running application, construct the wrapped reader once and reuse it across calls. For MongoDB, pass a database from your existing Go driver v2 client to `embedded.Open`. Use a replica set, enable read and change-stream access to the UCS collections, and configure the client with `SetRetryReads(false)` so UCS owns read retries. The reader warms the selected host, including inherited properties, and loads additional selectors on demand.

```go
// Imports include "feanor/ucs" and "feanor/ucs/embedded".
// db is a *mongo.Database. Keep reader alive for the application lifetime.
key := ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker-01"}
reader, err := embedded.Open(ctx, db, key, embedded.Options{})
if err != nil {
    return err
}
defer reader.Close()
snapshot, err := reader.Resolve(ctx, key)
if err != nil {
    return err
}
// Consume snapshot.YAML and snapshot.Revision here.
```

`embedded.OpenServer` stages all declared views before returning. Both modes default to 4,096 cached entries, 64 MiB of YAML and a 30-second freshness limit. Each reader owns a change stream. Reuse it across requests and close it before disconnecting the MongoDB client. [Reader implementation](embedded/reader.go)

## Stand-alone usage

Build the server and CLI and set the MongoDB replica-set URI. This example uses the local test fixture. Set `--database` to the namespace you want to serve. [MongoDB test fixture](internal/store/mongo/compose.test.yaml)

```sh
go build -o bin/ucsd ./cmd/ucsd
go build -o bin/ucsctl ./cmd/ucsctl
export UCS_MONGO_URI='mongodb://127.0.0.1:27018/?replicaSet=ucs-test'
export UCS_SCHEMA_MONGO_URI="$UCS_MONGO_URI"
bin/ucsctl schema apply --database ucs
bin/ucsctl schema check --database ucs
```

The disposable fixture uses one URI for both roles. In deployment, give `UCS_SCHEMA_MONGO_URI` to the schema administrator and `UCS_MONGO_URI` to the data service. Run schema setup before starting or upgrading the server. Repeat it for each database. The server checks the version before warming its cache. [Storage commands](cmd/ucsd/README.md#mongodb-storage-and-migration)

### Read any selector

Use an all-selector bearer token to serve every application and leaf in the database. Choose the selector in the request URL. Run the server and curl in separate terminals with the same token value.

```sh
export UCS_READ_ALL_TOKEN="$(openssl rand -hex 32)"
env -u UCS_READ_TOKEN -u UCS_ADMIN_TOKEN bin/ucsd server \
  --database ucs --listen 127.0.0.1:8080
```

```sh
curl --fail-with-body --silent --show-error \
  -H "Authorization: Bearer $UCS_READ_ALL_TOKEN" \
  'http://127.0.0.1:8080/v1/config/topology-prefill?dc=dc01&zone=dev&host=srv-0002'
```

### Read with a scoped workload token

Use `UCS_READ_TOKEN` to grant an exact selector. Include `--dc` for a DC-qualified selector. To grant several exact selectors, pass `--read-selectors selectors.json` in place of the selector flags. [Selector file format](cmd/ucsd/README.md)

```sh
export UCS_READ_TOKEN="$(openssl rand -hex 32)"
env -u UCS_READ_ALL_TOKEN -u UCS_ADMIN_TOKEN bin/ucsd server \
  --database ucs --listen 127.0.0.1:8080 \
  --application topology-prefill --dc dc01 --zone dev --host srv-0002
```

Send `UCS_READ_TOKEN` as the bearer credential and use the exact selector in the request URL.

### Enable source uploads and edits

Set a distinct `UCS_ADMIN_TOKEN` and choose the application it can administer with `--admin-application`. The read token and admin token have independent scopes. Use the same admin token in the terminal running `ucsctl`.

```sh
export UCS_READ_ALL_TOKEN="$(openssl rand -hex 32)"
export UCS_ADMIN_TOKEN="$(openssl rand -hex 32)"
env -u UCS_READ_TOKEN bin/ucsd server \
  --database ucs --listen 127.0.0.1:8080 \
  --admin-application checkout --admin-actor operator
```

```sh
export UCS_ADMIN_URL='http://127.0.0.1:8080'
bin/ucsctl upload specs/001-unified-config/examples/checkout.yaml --create
```

### Run an agent

The UCS agent runs alongside the consuming application and fetches its resolved YAML. In HTTP mode, start the agent against the zone service, then query it from another terminal. Each request supplies its own selector.

```sh
ucsd agent --upstream https://ucs.dc1.example --listen 127.0.0.1:8080
```

```sh
curl --fail 'http://127.0.0.1:8080/v1/config/checkout?zone=dc1&host=worker-01'
```

For an application that reads a YAML file, give the selector and output path to the agent at startup. The agent replaces the file atomically and preserves the last complete file on transient failures.

```sh
ucsd agent --upstream https://ucs.dc1.example \
  --application checkout --zone dc1 --host worker-01 \
  --output /run/checkout/config.yaml
```

## Administration and backups

DevOps operators use `ucsctl` against the authenticated administrative API. Create an application from its source YAML, download it for editing, and upload the change using the current head ETag. The sample update assumes the observed ETag was `"r12"`. A concurrent write causes the update to fail its precondition.

```sh
ucsctl upload specs/001-unified-config/examples/checkout.yaml --create
ucsctl download checkout --out checkout.yaml
ucsctl upload checkout.yaml --if-match '"r12"'
ucsctl download checkout --revision 10 --out previous.yaml
ucsctl backup --out ucs-backup.tar
```

To recover into an empty destination namespace, use `ucsctl restore --from ucs-backup.tar`. The design retains the most recent 20 revisions per application by default. REST CRUD and CLI operations enforce business/system option permissions and zone/host scope grants. [REST endpoints, permissions, and CLI contract](specs/001-unified-config/interfaces.md)

## Deployment and cache behavior

The deployment design uses an active-active UCS tier with at least three ready instances per zone and a MongoDB replica set. Each stand-alone server warms all live configurations and catches up on changes received during loading before becoming ready. After startup, cache misses load on demand and MongoDB change streams propagate updates. The capacity target is 10,000 aggregate configuration reads per second. [Example cluster topology](deploy/topology.yaml) · [Storage, failover, caching, and logging](specs/001-unified-config/design.md)

## Repository guide

| Path | Contents |
| --- | --- |
| Module root | Public Go types, read policy, and their tests |
| [internal](internal) | Resolver, cache, logging, and packages reserved for MongoDB, administration, and the agent |
| [cmd/ucsd](cmd/ucsd/README.md) and [cmd/ucsctl](cmd/ucsctl/README.md) | Server, agent, and administration CLI |
| [Behavioral specification](specs/001-unified-config/spec.md) | YAML model, inheritance, revision retention, and consistency |
| [Acceptance scenarios](specs/001-unified-config/acceptance.md) | Correctness, failover, and load-test criteria |
