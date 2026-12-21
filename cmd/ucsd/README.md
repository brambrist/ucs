# ucsd

Run the read service with a MongoDB replica set containing the UCS collections.
Set `UCS_MONGO_URI` and `UCS_READ_TOKEN` through the process environment.

```sh
go run ./cmd/ucsd server --database ucs --application checkout --zone dc1 --host worker-01
```

The token grants access to the exact application, zone and host supplied at
startup. Omit zone and host for an application-wide selector. Send the token
as `Authorization: Bearer <token>` with requests to
`GET /v1/config/checkout?zone=dc1&host=worker-01`.

The listener defaults to `127.0.0.1:8080`. Set `--tls-cert` and `--tls-key`
when binding outside a numeric loopback address. `/livez` checks the HTTP
listener and `/readyz` tracks warmup and subscription availability.
Successful reads include an ETag and `X-UCS-Revision`. Clients can use
`If-None-Match` to avoid downloading unchanged YAML.

The runtime and planned administration interfaces are described in the
[delivery specification](../../specs/001-unified-config/interfaces.md).

## Agent

Use a workload token matching the selector served by the upstream. The
agent forwards it from `UCS_READ_TOKEN`.

```sh
go run ./cmd/ucsd agent --upstream https://ucs.dc1.example --listen 127.0.0.1:8080
go run ./cmd/ucsd agent --upstream https://ucs.dc1.example --application checkout --zone dc1 --host worker-01 --output /run/checkout/config.yaml
```

The loopback listener uses the same GET route as the server. In file mode,
create the output directory before starting the agent. The agent fetches
immediately, then polls once a second with an ETag. A successful update
atomically replaces the file with mode 0600. A transient failure preserves
the last complete file. An upstream 404 removes the file. The agent logs
published revisions, missing configuration and sync errors to stderr.
