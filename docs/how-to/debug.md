# Debug a UCS deployment

This guide is for the moments when UCS doesn't do what you expect: a server that won't start, an agent that won't sync, or a value that resolves differently from what you thought. It starts with what the logs tell you, goes on to the database, and ends with the two Go debuggers: Delve on the command line and VS Code.

The commands run from the repository root.

## Read the logs

`ucsd` writes structured JSON to stderr, one line per event, at `INFO` level and above. The level is fixed: there's no flag to change it. Every line carries `time`, `level`, `msg`, and `component`, and most lines add fields.

Run a server or an agent through `jq` to read the events as they come:

```sh
bin/ucsd server --database ucs 2>&1 | jq --unbuffered -r '[.level, .msg, (.error // .revision // "")] | @tsv'
```

These are the events you meet, apart from the one-line startup errors that [Run the server](run-server.md) lists:

| Level   | `msg`                                                                                  | Fields                            | Meaning                                                                       |
| ------- | -------------------------------------------------------------------------------------- | --------------------------------- | ----------------------------------------------------------------------------- |
| `INFO`  | `UCS startup`                                                                          | `mode`, `options`, build metadata | The effective settings and their sources.                                     |
| `WARN`  | `starting with --force-schema-override`                                                | `error`                           | The server accepted a missing or mismatched schema marker.                    |
| `INFO`  | `UCS listener started`                                                                 | `address`                         | The listener is up.                                                           |
| `WARN`  | `UCS subscription interrupted`                                                         | `error`, `open`                   | The change stream ended. The reader isn't ready until it resumes.             |
| `WARN`  | `UCS subscription reconnect failed`                                                    | `error`                           | One reconnect attempt failed. The next follows after a backoff.               |
| `INFO`  | `UCS subscription restored`                                                            | `after`                           | The stream is back. `after` is how long the reader wasn't ready.              |
| `INFO`  | `configuration synced`                                                                 | `revision`                        | The agent wrote a new representation to its file.                             |
| `INFO`  | `configuration missing`                                                                | None                              | The agent got `404` and removed its file.                                     |
| `WARN`  | `configuration sync failed`                                                            | `error`                           | The agent's fetch failed. The file stays as it was.                           |
| `ERROR` | `upstream rejected the agent credential; check UCS_READ_TOKEN and the upstream grants` | `error`                           | The agent got `401` or `403`. The file stays as it was.                       |
| `ERROR` | `ucsd stopped`                                                                         | `error`                           | The process exits with code 1. The `error` names the cause.                   |
| `ERROR` | `http: TLS handshake error from ...`                                                   | None                              | A client spoke plain HTTP to a TLS listener, or didn't trust the certificate. |

The startup event contains non-secret command settings. It masks tokens and connection URLs. An agent error carries an excerpt of the upstream's response body, with the token replaced by `[redacted]`.

To see where the server got its settings, filter the startup event. The `config` option shows the file path or that defaults are in use.

```sh
bin/ucsd server 2>&1 | jq --unbuffered 'select(.msg == "UCS startup") | .options'
```

## Inspect the database

When a value looks wrong, look at what the database holds. `mongosh` with the same connection string answers most questions in one line:

```sh
export UCS_MONGO_URI='mongodb://127.0.0.1:27018/?replicaSet=ucs-test'
mongosh --quiet "$UCS_MONGO_URI" --eval 'db.getSiblingDB("ucs").heads.find().forEach(printjson)'
```

| Question                                            | Query in the `ucs` database                                                                    |
| --------------------------------------------------- | ---------------------------------------------------------------------------------------------- |
| Which revision is current, and is it deleted?       | `db.heads.find().forEach(printjson)`                                                           |
| Which revisions are retained, and who wrote them?   | `db.revisions.find({application: "checkout"}, {source: 0, yaml: 0}).forEach(printjson)`        |
| Which overrides exist, and for which scopes?        | `db.config_fragments.find({application_id: "checkout", is_deleted: false}).forEach(printjson)` |
| Which zones and hosts exist, and which are deleted? | `db.config_scopes.find().forEach(printjson)`                                                   |
| Which storage schema is installed?                  | `db.namespace.findOne({_id: "schema"})`                                                        |
| Was the migration completed?                        | `db.namespace.findOne({_id: "schema_version"})`                                                |

A revision with `is_deleted: true` is outside the retention window: it stays on disk, but no route serves it. [Storage model](../explanation/storage-model.md) explains each collection.

## Trace a value to its scope

The administration API answers where a value comes from, without any database query:

```sh
curl --silent -H "Authorization: Bearer $UCS_ADMIN_TOKEN" \
  "$UCS_ADMIN_URL/admin/v1/applications/checkout/parameter?zone=dc1&host=worker-01&path=http.timeoutMs"
```

`effective` is what the selector resolves to, `local` is the override at its own scope, `inherited` is the value one scope up, and `source` names the scope that supplies the value. [Administer with ucsctl](administer-with-ucsctl.md#edit-one-parameter) shows a full answer.

## Debug Go locally with Delve

Install [Delve](https://github.com/go-delve/delve) for your Go toolchain and put `dlv` on your `PATH`. From the repository root, build and launch either command under Delve.

```sh
make debug
dlv exec ./bin/debug/ucsd -- server --database ucs
dlv exec ./bin/debug/ucsctl -- download checkout
```

`make debug` keeps source paths and debugging symbols and disables compiler optimizations and inlining. It writes the binaries to `bin/debug/`. Arguments after `--` go to the UCS command. Set the normal runtime environment described in [Run the server](run-server.md) and [Administer with ucsctl](administer-with-ucsctl.md).

To debug a single unit test without MongoDB, run:

```sh
dlv test ./source -- -test.run '^TestCheckout$'
```

At the Delve prompt, use `break main.main` for a command or `break TestCheckout` for the test, then `continue` to reach the breakpoint.

## Debug Go locally in VS Code

1. Install the Go extension (`golang.go`) and open the repository root.
2. Start VS Code from an environment with the UCS variables set. The launch profiles inherit the editor's environment.
3. Pick **UCS: Debug server**, **UCS: Debug CLI download**, or **UCS: Debug TestCheckout** in **Run and Debug**.
4. Press **F5** to start. The server and CLI profiles run `make debug` first.

The profiles live in `.vscode/launch.json`. Edit the `args` of a profile to change the command line it launches.

## Debug the agent

The agent in file mode writes nothing until it has something to say. Check the file and the lock first:

```sh
ls -l /run/checkout/
```

A `config.yaml` with mode `-rw-------` and an empty `config.yaml.lock` next to it mean that an agent published the file and owns the path. A lock file without a `config.yaml` means that the agent never got a representation, or removed it after a `404`; the lock file also stays behind after an agent exits. [Run the agent](run-agent.md) maps every log line to its effect on the file.

## Debug TLS

Two failures show up as handshake errors in the server log:

- `client sent an HTTP request to an HTTPS server`: the client used `http://` with a TLS listener.
- `remote error: tls: bad certificate` or `unknown certificate authority`: the client doesn't trust the certificate. `ucsctl` and the agent use the trust store of the operating system, and `curl` needs `--cacert` with the certificate or its authority.

On the client side, the same failure appears as `tls: failed to verify certificate: x509: certificate signed by unknown authority`.

## Common symptoms

| Symptom                                                | Meaning                                                  | Where to look                                                                  |
| ------------------------------------------------------ | -------------------------------------------------------- | ------------------------------------------------------------------------------ |
| Read answers `401` `authentication required`           | The token differs from the server's read credential.     | `UCS_READ_ALL_TOKEN` or `UCS_READ_TOKEN` on both sides.                        |
| Read answers `403` `selector outside credential scope` | The token is scoped and the selector isn't in its grant. | [Scope read tokens](scope-read-tokens.md).                                     |
| Read answers `404` `configuration missing`             | The application doesn't exist, or is deleted.            | `db.heads.find()` in the database.                                             |
| Read answers `503` `configuration unavailable`         | A cache miss couldn't be loaded in time.                 | MongoDB availability, and the read policy flags.                               |
| `/readyz` answers `503` `reader unavailable`           | The cache is incomplete or the stream is down.           | `UCS subscription` events in the log.                                          |
| Upload answers `412` `revision precondition failed`    | The ETag isn't the current head.                         | The versions listing, and [Administer with ucsctl](administer-with-ucsctl.md). |
| Upload answers `422` with a path and a line            | The source document is invalid.                          | The message names the line. [Source schema](../reference/source-schema.md).    |
| Upload answers `409` `configuration scope is deleted`  | A zone or host in the source was retired.                | [Migrate storage](migrate-storage.md#delete-a-scope).                          |
