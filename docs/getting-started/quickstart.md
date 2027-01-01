# Quickstart

In this tutorial you run UCS on your machine for the first time. You start a read server on a local MongoDB replica set, publish the `checkout` example application, and read its resolved configuration for three selectors. At the end you publish a second revision and see the reads change.

The whole path takes about five minutes. You need:

- Go 1.26.12 or newer, the version `go.mod` declares, and `make`.
- Docker with the Compose plugin, for the MongoDB fixture.
- `curl`.

Run every command from the repository root. You use two terminals: one for the server, one for everything else.

## Start MongoDB

UCS keeps configuration in a MongoDB replica set, because every publication is a multi-document transaction. The repository ships a disposable single-member replica set for its integration tests:

```sh
docker compose -f test/integration/compose.yaml up -d --wait
```

The fixture listens on `127.0.0.1:27018`, keeps its data in memory, and names the replica set `ucs-test`. Its health check initiates the replica set, so `--wait` returns once a primary accepts writes.

**Note:** `make mongo-up` starts the same `mongod` without Docker, but it leaves the replica set uninitiated: the first integration test run initiates it. This tutorial uses the Compose fixture, so that you need no extra step.

## Build the binaries

```console
$ make build
==> building ucsctl
==> building ucsd
```

`make build` compiles `bin/ucsd`, the server and the agent, and `bin/ucsctl`, the command-line client. It stamps both with the commit at the time of the last rebuild. Repeated builds skip current binaries. Inspect the stamp with `--version`:

```console
$ bin/ucsd --version
ucsd 9d75910 (commit 9d75910, built 2026-12-29T10:35:51Z)
```

Your line shows your commit and build time. A tree with uncommitted changes adds `-dirty` to the version.

## Start the server

The server takes its credentials from the environment. Prepare the database before starting the server. The disposable fixture uses one URI for both roles. In the first terminal, run:

```sh
export UCS_MONGO_URI='mongodb://127.0.0.1:27018/?replicaSet=ucs-test'
UCS_SCHEMA_MONGO_URI="$UCS_MONGO_URI" bin/ucsctl schema apply
UCS_SCHEMA_MONGO_URI="$UCS_MONGO_URI" bin/ucsctl schema check
export UCS_READ_ALL_TOKEN='dev-read-token'
export UCS_ADMIN_TOKEN='dev-admin-token'
bin/ucsd server --admin-application checkout --admin-actor operator
```

| Setting                        | What it does here                                                          |
| ------------------------------ | -------------------------------------------------------------------------- |
| `UCS_MONGO_URI`                | The replica set to connect to.                                             |
| `UCS_READ_ALL_TOKEN`           | The credential readers present. It allows every selector of the database.  |
| `UCS_ADMIN_TOKEN`              | The credential `ucsctl` presents. It must differ from the read credential. |
| `--admin-application checkout` | Lets that credential administer the `checkout` application only.           |
| `--admin-actor operator`       | The name recorded as the author of every revision `ucsctl` publishes.      |

The server validates these settings before it contacts MongoDB, checks the schema, and warms its cache. After the startup settings, look for the listener message:

```json
{"time":"2026-12-29T13:37:20.090457+03:00","level":"INFO","msg":"UCS listener started","component":"ucsd","address":"127.0.0.1:8080"}
```

The server listens on `127.0.0.1:8080` and speaks plain HTTP there, because a numeric loopback address is the only listener that UCS opens without TLS.

**Warning:** The two token values above are examples for a loopback listener. Generate real ones with `openssl rand -hex 32` before you run anything that other hosts can reach. See [Run the server](../how-to/run-server.md).

## Check that the server is ready

Open a second terminal and set the same values there:

```sh
export UCS_ADMIN_URL='http://127.0.0.1:8080'
export UCS_ADMIN_TOKEN='dev-admin-token'
export UCS_READ_ALL_TOKEN='dev-read-token'
```

Ask the readiness probe:

```console
$ curl --silent --output /dev/null --write-out '%{http_code}\n' http://127.0.0.1:8080/readyz
204
```

`204` means that the server warmed every live application and follows further changes. The probe answers `503` until then.

## Publish the example application

`testdata/checkout.yaml` is a complete UCS source document: a schema with typed keys and defaults, and overrides for a zone and for one host. Create the application from it:

```console
$ bin/ucsctl upload testdata/checkout.yaml --create
ucsctl: uploaded checkout at "r1"
```

`ucsctl` validates the document on your side, and the server validates it again before it stores anything. `"r1"` is the ETag of the first revision. A second `--create` fails, because the application now exists:

```console
$ bin/ucsctl upload testdata/checkout.yaml --create
ucsctl: administration API returned HTTP 412: revision precondition failed
```

## Read the resolved configuration

A read selects an application by path and a scope by query parameters. Read the application-wide configuration first, with its headers. Three headers that every response carries, `Accept-Ranges`, `Content-Length`, and `Date`, are left out here:

```console
$ curl --fail --silent --show-error --include \
    -H "Authorization: Bearer $UCS_READ_ALL_TOKEN" \
    'http://127.0.0.1:8080/v1/config/checkout'
HTTP/1.1 200 OK
Cache-Control: private, no-store
Content-Type: application/yaml
Etag: "r1-a45110225eb7d98c88d8f90688613342c9b3696672d7b2489e1ec8e5ccb1f472"
X-Ucs-Revision: 1

features:
    coupons: true
http:
    retries: 1
    timeoutMs: 1000
```

The body holds values only: no schema and no descriptions. The `ETag` header identifies the representation, and `X-UCS-Revision` names the revision it came from.

Now add a zone, and then a host:

```console
$ curl --fail --silent --show-error \
    -H "Authorization: Bearer $UCS_READ_ALL_TOKEN" \
    'http://127.0.0.1:8080/v1/config/checkout?zone=dc1'
features:
    coupons: true
http:
    retries: 3
    timeoutMs: 750
```

```console
$ curl --fail --silent --show-error \
    -H "Authorization: Bearer $UCS_READ_ALL_TOKEN" \
    'http://127.0.0.1:8080/v1/config/checkout?zone=dc1&host=worker-01'
features:
    coupons: true
http:
    retries: 3
    timeoutMs: 500
```

## What just happened

The three reads return three different documents from one revision. Each selector inherits what the scopes above it set, and replaces only the keys that it overrides itself:

| Selector                                 | `http.timeoutMs` | `http.retries` | `features.coupons` | Why                                                     |
| ---------------------------------------- | ---------------- | -------------- | ------------------ | ------------------------------------------------------- |
| `checkout`                               | 1000             | 1              | true               | Schema defaults, then the global override of `coupons`. |
| `checkout`, zone `dc1`                   | 750              | 3              | true               | The zone overrides both `http` keys.                    |
| `checkout`, zone `dc1`, host `worker-01` | 500              | 3              | true               | The host overrides `timeoutMs` and inherits the rest.   |

The host document carries the same values as `testdata/worker-01.resolved.yaml`, the file the tests compare against. UCS renders it with sorted keys and four-space indentation, so the two files differ in layout and agree in content.

Note that `dc1` is a zone here, not a DC: the example declares it under `overrides.zones`. A DC-qualified selector adds the `dc` query parameter.

## Publish a second revision

Every download and upload carries an ETag, so that two people can't overwrite each other. Download the current source, which reports its ETag:

```console
$ bin/ucsctl download checkout --out checkout.yaml
ucsctl: downloaded checkout at "r1"
```

Open `checkout.yaml` and change the zone's `retries` from `3` to `5`:

```yaml
zones:
    dc1:
        http:
            retries: 5
            timeoutMs: 750
```

Upload the file with the ETag you saw:

```console
$ bin/ucsctl upload checkout.yaml --if-match '"r1"'
ucsctl: uploaded checkout at "r2"
```

The quotes are part of the ETag. Read the host again:

```console
$ curl --fail --silent --show-error \
    -H "Authorization: Bearer $UCS_READ_ALL_TOKEN" \
    'http://127.0.0.1:8080/v1/config/checkout?zone=dc1&host=worker-01'
features:
    coupons: true
http:
    retries: 5
    timeoutMs: 500
```

The host inherited the zone's new retry count and kept its own `timeoutMs`. This is inheritance in one picture: a change at a wider scope reaches every selector that doesn't override the key.

## Stop the server

In the first terminal, press ++ctrl+c++. The server stops accepting connections, lets the requests in flight finish, and exits with code 0. Then remove the file and the fixture you created:

```sh
rm checkout.yaml
docker compose -f test/integration/compose.yaml down -v
```

## Where to go next

- [Run the server](../how-to/run-server.md): TLS, probes, shutdown, and every flag.
- [Scope read tokens](../how-to/scope-read-tokens.md): hand out a credential for one selector instead of for everything.
- [Run the agent](../how-to/run-agent.md): keep a resolved YAML file next to an application.
- [Resolution](../explanation/resolution.md): the rules behind the three documents you read.
