# ucsd

Use `--config PATH` or copy the [server](../../deploy/ucsd.yaml.example) or
[agent](../../deploy/ucs-agent.yaml.example) template to `./.ucsd.yaml` or
`./.ucs-agent.yaml`. The next search location is `~/.config/` with the same
name without the leading dot. Explicit flags override YAML, including
`--storage-setup=false`. Supply tokens and MongoDB URIs via the environment.
The server and agent read the file again on SIGHUP. Storage commands
use the database and MongoDB settings from the same file.

Test environments can set `--upstream-tls-skip-verify` for the agent or
`--mongo-tls-skip-verify` for MongoDB. Both default to false and produce a
warning when enabled. The MongoDB switch enables TLS with server certificate
verification disabled. The listener still uses its own certificate settings.

Run the read service with a MongoDB replica set containing the UCS collections.
For a single listener that serves every selector in its database, set
`UCS_MONGO_URI` and `UCS_READ_ALL_TOKEN` through the process environment.
Send the all-selector token as the bearer credential and supply the selector
in the URL.

```sh
go run ./cmd/ucsd server --database ucs
```

For a scoped workload credential, set `UCS_READ_TOKEN` in place of
`UCS_READ_ALL_TOKEN` and configure the allowed selectors.

```sh
go run ./cmd/ucsd server --database ucs --application checkout --zone dc1 --host worker-01
```

The token grants access to the exact application, zone and host supplied at
startup. Omit zone and host for an application-wide selector. Send the token
as `Authorization: Bearer <token>` with requests to
`GET /v1/config/checkout?zone=dc1&host=worker-01`.

To grant the token access to several exact selectors, pass
`--read-selectors selectors.json` in place of `--application`, `--dc`,
`--zone` and `--host`. The file contains a nonempty JSON array, for example
`[{"application":"checkout","zone":"dc1","host":"worker-01"},{"application":"checkout","zone":"dc2"}]`.
Omitted locality fields match only an empty value for that field.

For a DC-qualified scope, add `--dc east` or `"dc":"east"` to an exact
selector grant, and include `dc=east` in the request query. An application can
declare DC overrides under `overrides.dcs`. Each DC can contain `values`,
`zones`, and `hosts`:

```yaml
overrides:
  dcs:
    east:
      values:
        http: {retries: 3}
      zones:
        dev:
          http: {retries: 4}
      hosts:
        dev:
          worker-01:
            http: {retries: 5}
```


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
| `POST` | `/admin/v1/applications/{app}/rollback/{revision}` | Publish a retained non-tombstone revision as a new head. Requires the current `If-Match` ETag. |

These routes require the full-source operator. Deleting an application marks its
MongoDB head with `is_deleted: true` and publishes a tombstone revision.
Recreating a deleted application
continues its revision numbering.

Use `--admin-override-grants grants.json` to give the configured operator
override-only access. Each entry grants one class at one exact locality.
Omit locality fields for a global grant. Set `dc` for a DC grant. Add `zone`
and, for a host grant, `host` to qualify a scope within a DC. For
application-level zones and hosts, omit `dc`. An empty array grants no edits.

```json
[
  {"class":"business"},
  {"class":"system","zone":"dc1","host":"worker-01"}
]
```

Send `PATCH /admin/v1/applications/checkout` with the current head ETag in
`If-Match` and a YAML mapping of `global`, `zones`, `hosts`, or `dcs` changes.
A null removes the named override and restores inheritance. Every changed
or removed value must be covered by a grant. A scoped operator can obtain
the head ETag with `HEAD` on the same route.

## Local configuration and provenance

The following routes extend `/admin/v1/applications/{app}`. The optional
`dc`, `zone`, and `host` query parameters select an exact scope. With none,
the local scope is the application's global overrides. The full source
endpoint includes schema defaults.

| Method and suffix | Result |
| --- | --- |
| `GET /local` | Export local overrides as YAML, including explicit nulls. |
| `PUT /local` | Replace local overrides from a YAML mapping. Supply `If-Match`. |
| `GET /effective` | Export resolved YAML with inherited values. |
| `GET /parameter?path=...` | Return effective, local, and inherited values with presence flags and source scope. |
| `PUT /parameter?path=...` | Set a local parameter from one YAML value, including null. Supply `If-Match`. |
| `DELETE /parameter?path=...` | Reset a local parameter to inheritance. Supply `If-Match`. |

Use dotted paths such as `application.runtime.port`, quoted mapping keys
such as `application["logging.level"]`, and URL-encode the path parameter.
Sequence indices such as `tags[0]` are readable through provenance. Writes
replace a complete sequence. Full-source operators can read all three
exports. Scoped operators can write only changes covered by their grants.

## MongoDB storage and migration

Use `UCS_SCHEMA_MONGO_URI` for schema commands and explicit startup setup.
Use `UCS_MONGO_URI` for data access and change streams. Migration uses both.
Before first startup or upgrade, run `bin/ucsd storage schema apply --database ucs`
and `bin/ucsd storage schema check --database ucs`. The server checks the
version before warmup. For a missing or mismatched version,
`--force-schema-override` starts with a warning. Database and decoding errors
still stop startup. Explicit `--storage-setup` applies the schema before
checking it and requires an admin, backup or restore token.

UCS stores scope identities in `config_scopes` and current BSON fragments in
`config_fragments`. Each fragment is keyed by application, scope, and branch.
Publication updates the fragments, application head, and native BSON revision
in a single transaction. Current reads use the fragments. Historical reads use
the retained revision. YAML downloads preserve document values and types.
Formatting, comments, and key order may change.

Publishing a new revision converts the current application to BSON fragments.
To convert existing revisions and materialize an existing legacy head without
publishing, run the migration with MongoDB write and setup permissions:

```sh
bin/ucsd storage --database ucs migrate
```

The migration can be rerun and keeps existing revision numbers. Upgrade UCS
servers and embedded MongoDB readers before publishing BSON revisions or
running the migration. HTTP clients continue to receive YAML.

The `storage --database ucs delete-scope SCOPE_ID` command soft-deletes an
unused scope. It requires the scope to have no active children or fragments.
Scope IDs are stored in `config_scopes`, for example
`dc/dc01/zone/dev/server/srv-0002`.

## Namespace archives

Set `UCS_BACKUP_TOKEN` to enable `GET /admin/v1/backup` and
`UCS_RESTORE_TOKEN` to enable `POST /admin/v1/restore`. Each bearer credential
must differ from the other configured credentials. Restore returns 409 when
the namespace already contains UCS heads or revisions. Create and restore
serialize through a write in the MongoDB `namespace` collection. Provision that
collection and grant the server write access when enabling create or restore.
