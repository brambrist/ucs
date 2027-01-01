# Run the read server

`ucsd server` serves resolved configuration over HTTP. When you hand it the operator credentials, the same process also serves the administration API. This guide shows how to start the server, check it, and stop it.

Every command runs from the repository root after `make build`, and puts the binaries in `bin/`.

## Prerequisites

- A MongoDB replica set. Publications are multi-document transactions and live updates use change streams, so a standalone `mongod` can't serve UCS.
- The connection string of that replica set, with the `replicaSet` parameter. A multi-host seed list lets the driver survive the loss of one member: `mongodb://mongo-1,mongo-2,mongo-3/ucs?replicaSet=rs0`.
- At least one credential for reads. The server refuses to start without one.

## Start a server that serves every selector

Apply the storage schema once per database before starting the server. For this disposable replica set, the schema administrator and data service use the same URI. In deployment, give the schema administrator a separate URI with collection and index privileges. The server needs data access and change streams.

Generate a read credential and start the server with it:

```sh
export UCS_MONGO_URI='mongodb://127.0.0.1:27018/?replicaSet=ucs-test'
UCS_SCHEMA_MONGO_URI="$UCS_MONGO_URI" bin/ucsctl schema apply --database ucs
UCS_SCHEMA_MONGO_URI="$UCS_MONGO_URI" bin/ucsctl schema check --database ucs
export UCS_READ_ALL_TOKEN="$(openssl rand -hex 32)"
bin/ucsd server --database ucs
```

`UCS_READ_ALL_TOKEN` lets every reader with the token read every selector of the database. `--database` defaults to `ucs`, and `--listen` defaults to `127.0.0.1:8080`.

The server logs one JSON line per event on stderr. After the startup settings, the listener message shows the address:

```json
{"time":"2026-12-29T13:37:20.090457+03:00","level":"INFO","msg":"UCS listener started","component":"ucsd","address":"127.0.0.1:8080"}
```

For explicit setup at startup, set `UCS_SCHEMA_MONGO_URI` and pass `--storage-setup` with a validated admin, backup, or restore token. The server closes that connection after setup and checks the version through `UCS_MONGO_URI`.

For a YAML-based launch, copy `deploy/ucsd.yaml.example` to `.ucsd.yaml` or name the file with `--config PATH`. Use the same environment variables for credentials. For example, `bin/ucsd server --config server.yaml --storage-setup=false` skips setup even if the file enables it.

## What happens at startup

The server runs five steps in a fixed order, and each one can end the process with exit code 1:

1. Validate the command line: the read policy, every credential, the grant files, and the listener. Nothing contacts MongoDB before this step passes.
2. Connect the MongoDB client with retryable reads disabled, because UCS owns read retries itself.
3. Check storage version 2 before warmup. A missing marker requires `ucsctl schema apply`. A mismatch reports both versions. For a test startup, `--force-schema-override` permits either condition with a warning. A database or decoding error still stops startup.
4. Warm the read cache: subscribe to changes of the `heads` collection, read the current revision of every live application in one snapshot, resolve the declared views, and apply the changes that arrived meanwhile. One attempt takes at most 30 seconds.
5. Listen and serve.

A failed warm-up ends the process; the server doesn't retry it. Run it under a supervisor that restarts it, and give the restart a backoff.

## Enable the administration API

The administration API is off until you set the credentials that guard it. Each credential enables its own routes, and every credential must differ from the others:

```sh
export UCS_ADMIN_TOKEN="$(openssl rand -hex 32)"
export UCS_BACKUP_TOKEN="$(openssl rand -hex 32)"
export UCS_RESTORE_TOKEN="$(openssl rand -hex 32)"
bin/ucsd server \
  --admin-application checkout \
  --admin-actor operator
```

| Credential          | Routes it enables                                   | Flags it needs                         |
| ------------------- | --------------------------------------------------- | -------------------------------------- |
| `UCS_ADMIN_TOKEN`   | Publish, read, and roll back the source of one app. | `--admin-application`, `--admin-actor` |
| `UCS_BACKUP_TOKEN`  | `GET /admin/v1/backup`.                             | None.                                  |
| `UCS_RESTORE_TOKEN` | `POST /admin/v1/restore`.                           | None.                                  |

A source administrator has full access to its application unless you narrow it with `--admin-override-grants`. [Administer with ucsctl](administer-with-ucsctl.md) shows both roles at work, and [Configuration](../reference/configuration.md) lists every flag.

## Listen with TLS

UCS refuses to serve plain HTTP on any address other than a numeric loopback one. That includes the name `localhost`, which resolves to a loopback address but isn't one itself:

```console
$ bin/ucsd server --listen localhost:8080
{"time":"2026-12-29T13:40:55.247282+03:00","level":"ERROR","msg":"ucsd stopped","component":"ucsd","error":"TLS required outside a numeric loopback address"}
```

To serve other hosts, pass a certificate and a key together:

```sh
bin/ucsd server \
  --listen 0.0.0.0:8443 \
  --tls-cert /etc/ucs/tls.crt \
  --tls-key /etc/ucs/tls.key
```

For a test, a self-signed certificate with a subject alternative name is enough. The name must cover the address the clients use, because clients reject a certificate whose name doesn't match:

```sh
openssl req -x509 -newkey rsa:2048 -nodes -days 30 \
  -keyout ucs-tls.key -out ucs-tls.crt \
  -subj '/CN=ucs.local.test' \
  -addext 'subjectAltName=DNS:ucs.local.test,IP:127.0.0.1'
```

Check the listener with the certificate as the trust anchor:

```console
$ curl --cacert ucs-tls.crt --output /dev/null --write-out '%{http_code}\n' https://127.0.0.1:8443/readyz
204
```

`ucsctl` and the agent verify the certificate with the trust store of the operating system, so a private certificate authority must be in that store on every machine that runs them. There is no flag to skip the verification.

## Check the server

Two probes need no credential. They answer `204` with an empty body on success:

| Probe     | Answers `204` when                                    | Answers `503` when                                            |
| --------- | ----------------------------------------------------- | ------------------------------------------------------------- |
| `/livez`  | The process serves HTTP. It never fails otherwise.    | Never. Use it for a liveness probe.                           |
| `/readyz` | The read cache is warmed and the change stream is up. | The cache isn't complete or the subscription is reconnecting. |

Use `/readyz` for a readiness probe: the server is ready only after the warm-up, and again while it rebuilds its cache after a lost change stream. In both states the listener accepts connections, so a TCP check isn't enough.

To learn which build runs, ask the binary rather than the process:

```console
$ bin/ucsd --version
ucsd 9d75910 (commit 9d75910, built 2026-12-29T10:35:51Z)
```

## Stop the server

Send `SIGTERM` or `SIGINT`, for example with ++ctrl+c++ in the terminal. The server stops listening, lets the requests in flight finish for up to 5 seconds, closes the MongoDB client, and exits with code 0. It logs nothing on a clean shutdown.

A second signal during the shutdown kills the process at once, so a stuck shutdown never needs to wait.

## Tune the read policy

Three flags bound every read the server performs on a cache miss. The defaults are 2 seconds in total, 600 milliseconds per attempt, and 3 attempts:

```sh
bin/ucsd server --read-timeout 5s --read-attempt-timeout 1s --read-max-attempts 5
```

The per-attempt timeout must not exceed the total one, and at least one attempt is required. Zero values select the defaults. [Read policy](../explanation/read-policy.md) explains what the server retries and what it leaves to the caller.

## Read the startup errors

Every startup failure prints one `ERROR` line on stderr and exits with code 1. These are the ones you meet most often:

| `error` in the log line                                            | Cause                                                                                                  |
| ------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------ |
| `check MongoDB schema: MongoDB schema missing`                     | Run `ucsctl schema apply` on this database with `UCS_SCHEMA_MONGO_URI`.                                |
| `check MongoDB schema: MongoDB schema version mismatch`            | Compare the stored and required versions. Use `--force-schema-override` only for an intentional test.  |
| `set UCS_SCHEMA_MONGO_URI for --storage-setup`                     | Explicit startup setup requires the schema administrator URI.                                          |
| `set UCS_MONGO_URI and specify a database`                         | `UCS_MONGO_URI` is empty.                                                                              |
| `set UCS_READ_ALL_TOKEN for all selectors or UCS_READ_TOKEN ...`   | No read credential is set.                                                                             |
| `UCS_READ_ALL_TOKEN cannot be combined with UCS_READ_TOKEN or ...` | Both read credentials are set, or the all-selector token comes with a selector flag.                   |
| `TLS required outside a numeric loopback address`                  | A listener beyond loopback without a certificate and key.                                              |
| `source administration requires a distinct UCS_ADMIN_TOKEN, ...`   | `UCS_ADMIN_TOKEN` equals another credential, or an admin flag is missing, or `--retention` is below 1. |
| `open MongoDB reader: configuration temporarily unavailable ...`   | The warm-up failed, for example because MongoDB was unreachable.                                       |
| `listen on 127.0.0.1:8080: ...`                                    | The listener failed, for example because the port is in use.                                           |

The full list of flags and environment variables is in [Configuration](../reference/configuration.md), and [Debug a UCS deployment](debug.md) shows how to read the logs.
