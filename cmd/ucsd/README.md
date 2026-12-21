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

To grant the token access to several exact selectors, pass
`--read-selectors selectors.json` in place of `--application`, `--zone` and
`--host`. The file contains a nonempty JSON array, for example
`[{"application":"checkout","zone":"dc1","host":"worker-01"},{"application":"checkout","zone":"dc2"}]`.
Omitted locality fields match only an empty value for that field.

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

## Source administration

To enable administration for one application, set a
distinct `UCS_ADMIN_TOKEN` and add `--admin-application checkout --admin-actor ops`
to the server invocation. This operator has access to the full source for that
application. Use the operator token as a bearer credential on
`GET /admin/v1/applications/checkout` and pass the returned ETag as `If-Match` on
`PUT` to replace the source. `--retention` sets the number of revisions visible
through UCS and defaults to 20. MongoDB retains older revision documents with
`is_deleted: true`. Those documents are excluded from history, rollback, and
namespace exports, and continue to occupy MongoDB storage.

| Method | Path | Result |
| --- | --- | --- |
| `POST` | `/admin/v1/applications` | Create from source YAML with `If-None-Match: *`. Returns 201 with the new ETag and location. |
| `DELETE` | `/admin/v1/applications/{app}` | Publish a tombstone with `If-Match` set to the current ETag. Returns 204 with the tombstone ETag. |
| `GET` | `/admin/v1/applications/{app}/versions` | List retained revision metadata in a JSON `versions` array, newest first. |
| `GET` | `/admin/v1/applications/{app}/versions/{revision}` | Return source YAML or a JSON tombstone record. Pruned revisions return 404. |

These routes require the full-source operator. Deleting an application marks its
MongoDB head with `is_deleted: true` and publishes a tombstone revision.
Recreating a deleted application
continues its revision numbering.

Use `--admin-override-grants grants.json` to give the configured operator
override-only access. Each entry grants one class at one exact locality.
Omit both locality fields for a global grant. Set only `zone` for a zone grant.
Set both `zone` and `host` for a host grant. An empty array grants no edits.

```json
[
  {"class":"business"},
  {"class":"system","zone":"dc1","host":"worker-01"}
]
```

Send `PATCH /admin/v1/applications/checkout` with the current head ETag in
`If-Match` and a YAML mapping of `global`, `zones`, or `hosts` changes.
A null removes the named override and restores inheritance. Every changed
or removed value must be covered by a grant. A scoped operator can obtain
the head ETag with `HEAD` on the same route.

## Namespace archives

Set `UCS_BACKUP_TOKEN` to enable `GET /admin/v1/backup` and
`UCS_RESTORE_TOKEN` to enable `POST /admin/v1/restore`. Each bearer credential
must differ from the other configured credentials. Restore returns 409 when
the namespace already contains UCS heads or revisions. Create and restore
serialize through a write in the MongoDB `namespace` collection. Provision that
collection and grant the server write access when enabling create or restore.
