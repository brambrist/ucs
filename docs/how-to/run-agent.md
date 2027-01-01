# Run the agent

The agent brings one resolved configuration to an application that can't embed the Go reader. It has two modes: file mode keeps a YAML file in step with one selector, and loopback mode serves the read route on `127.0.0.1` for an application that prefers HTTP. This guide shows both.

The commands run from the repository root after `make build`. The agent needs a running `ucsd server` to read from, and the read credential that server accepts, in `UCS_READ_TOKEN`.

## Choose the mode

| Mode     | Flag that selects it | What the application gets                          | Selector comes from          |
| -------- | -------------------- | -------------------------------------------------- | ---------------------------- |
| File     | `--output FILE`      | A YAML file that the agent replaces atomically.    | Flags at startup.            |
| Loopback | `--listen ADDRESS`   | An HTTP endpoint on the host's loopback interface. | Each request's query string. |

Use `--output` for file mode. With neither flag the agent defaults to loopback mode on `127.0.0.1:8080`. With both flags the agent answers `choose loopback or file mode`.

## Run in file mode

Give the agent the upstream, the complete selector, and the path of the file to manage:

```sh
mkdir -p /run/checkout
export UCS_READ_TOKEN="$(openssl rand -hex 32)"
bin/ucsd agent --upstream https://ucs.dc1.example \
  --application checkout --zone dc1 --host worker-01 \
  --output /run/checkout/config.yaml
```

Use the same token value the server was started with, as `UCS_READ_ALL_TOKEN` or as its scoped `UCS_READ_TOKEN`. The upstream must be an `https` URL, or `http` on a numeric loopback address such as `http://127.0.0.1:8080`.

To use YAML, copy `deploy/ucs-agent.yaml.example`, set the upstream, selector and output path, and run `bin/ucsd agent --config agent.yaml` with `UCS_READ_TOKEN` set. For an isolated test with a self-signed upstream, `--upstream-tls-skip-verify` disables certificate verification and logs a warning.

The output directory must exist before the agent starts. The agent doesn't create it, and a missing directory ends the process with exit code 1:

```console
$ bin/ucsd agent --upstream http://127.0.0.1:8080 --application checkout --zone dc1 --host worker-01 --output /tmp/ucs-qs2/missing/config.yaml
{"time":"2026-12-29T13:47:46.925786+03:00","level":"ERROR","msg":"ucsd stopped","component":"ucsd","error":"resolve output directory: lstat /private/tmp/ucs-qs2/missing: no such file or directory"}
```

The error names the resolved path. On macOS, `/tmp` is a symbolic link to `/private/tmp`, and the agent resolves symbolic links before it takes the lock.

## What the agent does to the file

The agent fetches at once, and then asks the upstream every second whether the representation changed, sending the ETag it last received. When a new representation arrives, it replaces the file so that a reader never sees a partial document:

1. Write the document to a temporary file named `.ucs-*.yaml` in the output directory.
2. Sync the temporary file and close it.
3. Rename it over the output path. The rename is atomic on POSIX file systems.
4. Sync the directory, so the new name survives a crash.

The file has mode `0600`. The agent also creates an empty lock file next to it, `config.yaml.lock` in the example, and holds an exclusive `flock` on it for as long as it runs. A second agent on the same output path fails at once:

```console
{"time":"2026-12-29T13:39:10.381729+03:00","level":"ERROR","msg":"ucsd stopped","component":"ucsd","error":"take output lock: resource temporarily unavailable"}
```

The lock file stays behind after the agent exits. It's empty, and the next agent reuses it.

## Read the log

The agent logs JSON lines on stderr, one per event. The `msg` field tells you what happened:

| Level   | `msg`                                                                                  | Meaning and effect on the file                                                         |
| ------- | -------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------- |
| `INFO`  | `configuration synced`                                                                 | A new representation is in the file. `revision` names the revision.                    |
| `INFO`  | `configuration missing`                                                                | The upstream answered `404`. The agent removed the file.                               |
| `WARN`  | `configuration sync failed`                                                            | A transient failure: the upstream is down or answered `5xx`. The file stays as it was. |
| `ERROR` | `upstream rejected the agent credential; check UCS_READ_TOKEN and the upstream grants` | The upstream answered `401` or `403`. The file stays as it was.                        |

A failed refresh never empties or truncates the file: the last complete document stays in place until a new one arrives or the configuration is deleted.

## Delete the configuration

When the application is deleted upstream, the upstream answers `404` and the agent removes the file:

```console
{"time":"2026-12-29T13:39:24.365628+03:00","level":"INFO","msg":"configuration missing","component":"ucsd"}
```

While the application stays missing, the agent logs the same line once per poll and keeps polling. Recreate the application, and the file returns at the next poll.

## Fix a rejected credential

An authentication failure isn't transient, so the agent doesn't treat it as one. It logs at `ERROR` level on every poll and keeps the file, because only an operator can fix the cause:

```console
{"time":"2026-12-29T13:47:37.273424+03:00","level":"ERROR","msg":"upstream rejected the agent credential; check UCS_READ_TOKEN and the upstream grants","component":"ucsd","error":"upstream rejected credentials: HTTP 401 Unauthorized: authentication required"}
```

Check two things: `UCS_READ_TOKEN` holds the token the server was started with, and the server's grant covers the selector you passed. A scoped server answers `403` for a selector outside its grant, and the agent reports that the same way. Fix the cause and restart the agent; it doesn't re-read the environment.

## Tune the polling

The one-second interval is fixed. What you can change is how long each fetch may take, with the three read policy flags. They bound every fetch, and the defaults are 2 seconds in total, 600 milliseconds per attempt, and 3 attempts:

```sh
bin/ucsd agent --upstream https://ucs.dc1.example \
  --application checkout --zone dc1 --host worker-01 \
  --output /run/checkout/config.yaml \
  --read-timeout 5s --read-attempt-timeout 1s --read-max-attempts 5
```

## Run in loopback mode

The agent listens on a numeric loopback address, `127.0.0.1:8080` by default, and serves `GET /v1/config/{application}` to the processes of its host. It asks for no credential of its own; the loopback listener and a `Host` check are the boundary. The default clashes with a server on the same host, so pick another port. Each request names its selector in the query string, as with the server:

```sh
UCS_READ_TOKEN=token bin/ucsd agent --upstream https://ucs.dc1.example --listen 127.0.0.1:8081
```

```sh
curl --fail 'http://127.0.0.1:8081/v1/config/checkout?zone=dc1&host=worker-01'
```

Started against a server on the same host, the agent logs one line and answers the first request:

```console
$ UCS_READ_TOKEN=token bin/ucsd agent --upstream http://127.0.0.1:8090 --listen 127.0.0.1:8091
{"time":"2026-12-29T15:33:47.667921+03:00","level":"INFO","msg":"UCS listener started","component":"ucsd","address":"127.0.0.1:8091"}

$ curl --include 'http://127.0.0.1:8091/v1/config/checkout?zone=dc1&host=worker-01'
HTTP/1.1 200 OK
Content-Type: application/yaml
Etag: "r1-612cc0420ffcd758f066ec7836d3bde4a1194b41a7965896902c684a8831591e"
X-Ucs-Revision: 1

features:
    coupons: true
http:
    retries: 3
    timeoutMs: 500
```

The response is the server's, headers included: the read `ETag` of revision 1 and the `X-Ucs-Revision` the application can compare against later. The contract, from the code of `internal/server`:

- The listener accepts a numeric loopback address only. A request whose `Host` header names anything else gets `403`.
- The agent forwards the selector to the upstream with `UCS_READ_TOKEN`, and retries transient upstream failures under its read policy.
- An upstream `404` becomes `404` with the body `configuration missing`. An upstream `401` or `403` becomes `503` with the body `upstream rejected the agent credential`. Every other failure becomes `503`.
- The selector flags belong to file mode. With `--listen`, `--application`, `--dc`, `--zone` and `--host` are refused with `selector flags require file output`.

## Platform support

File mode relies on `flock(2)`. On platforms where Go's `syscall` package has no binding for it, which includes Windows, `solaris`, and `aix`, the agent refuses at startup with `agent file mode is not supported on this platform`.
