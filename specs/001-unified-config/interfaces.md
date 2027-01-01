# Delivery and administration interfaces

## Command configuration

A command reads one flat YAML mapping up to 1 MiB. Search order is
`--config PATH`, `./.<name>`, then `~/.config/<name>`. Names are
`ucsd.yaml` for server and storage, `ucs-agent.yaml` for agent and
`ucsctl.yaml` for CLI. Explicit flags override file values, including false.
Unknown fields and secret keys fail validation. Tokens and MongoDB URIs
come from the environment. The startup log records the selected file and
effective option sources. Pool sizes default to 0 minimum and 100 maximum.

The optional test flags `--upstream-tls-skip-verify` (agent),
`--admin-tls-skip-verify` (CLI) and `--mongo-tls-skip-verify` (database)
disable verification only for their own clients and log a warning.
All default to false. HTTP clients continue to reject redirects.

## Storage schema

`ucsctl schema apply|check` and `ucsd storage schema apply|check` accept
`--database NAME` (default `ucs`). Apply creates collections and unique indexes
before writing the version to `namespace` under `_id: "schema"`. Check reads
the marker only. Schema operations use `UCS_SCHEMA_MONGO_URI`. Migration applies the schema first and uses `UCS_MONGO_URI` for data writes. Server startup checks
before warmup. `--force-schema-override` permits a missing or mismatched
version with a warning. `--storage-setup` requires a validated admin, backup
or restore credential.

## Runtime

The Go contract is [ucs.Reader](../../client.go). A successful Resolve returns immutable-by-convention YAML bytes owned by the caller and the application revision. Map missing, invalid selector and unavailable to distinct Go errors. Honor context cancellation.

The network read contract is GET /v1/config/{application}?zone=dc1&host=worker-01. For explicit DCs use `?dc=east&zone=dev&host=worker-01`. A DC-only read supplies just `dc`. Return application/yaml and an ETag identifying the selected representation and revision. Accept If-None-Match and return 304 for an unchanged result. Return 400 for invalid selectors, 404 for missing applications and 503 for unavailable data. Scope workload credentials to their allowed applications and selectors. Apply the same restrictions when the agent forwards requests.

Agent invocations:

    ucsd agent --upstream https://ucs.dc1.example --listen 127.0.0.1:8080
    ucsd agent --upstream https://ucs.dc1.example --application checkout --zone dc1 --host worker-01 --output /run/checkout/config.yaml

File mode takes the complete selector from startup parameters. Loopback mode takes it from each request. Keep admin routes on the authenticated server listener.

## Administrative REST API

Paths below are relative to /admin/v1. Use TLS and authenticated principals on remote listeners. Derive roles from administrator-managed identity mappings. Audit writes with actor, application, affected scopes and revision.

| Method and path | Request and result |
| --- | --- |
| POST /applications | Complete source YAML and If-None-Match: *. Create a missing application, return 201 and a head ETag. |
| GET /applications/{app} | Return complete current source YAML and head ETag. |
| PUT /applications/{app} | Replace complete source YAML. Require matching application name and If-Match head ETag. Return new head ETag. |
| PATCH /applications/{app} | Merge a YAML mapping into overrides only. Null removes an override. Validate the resulting source. Require If-Match. |
| DELETE /applications/{app} | Require If-Match and publish a tombstone. Return 204. |
| GET /applications/{app}/versions | Return retained revision numbers, timestamps, actors and deletion flags. |
| GET /applications/{app}/versions/{revision} | Return retained source or tombstone record. Return 404 for pruned history. |
| GET /backup | Export a versioned archive of heads and retained revisions at one consistent snapshot. |
| POST /restore | Import a validated archive into an empty namespace. Reject a populated destination with 409. |

Use 401 for missing identity, 403 for denied access, 422 for invalid source, 428 for missing write preconditions and 412 for failed preconditions. On conflicts the client downloads the new head before deciding whether to retry.

## Option and scope permissions

Grants include an action, application and option class (business or system). Zone writes additionally require zone-options permission for the target zone. Host writes require host-specific permission for the target zone/host. Global writes require a global scope grant. Authorize the complete diff server-side, including removed values. Schema changes require schema-admin plus affected old and new class/scope grants. Authorize create/delete as adding/removing the entire document. This prevents a class change or a bulk upload from bypassing field permissions. A full-source or history download requires read access to all included classes and scopes. Deny by default. Allow scoped administrators to submit a narrow PATCH. Backup and restore use distinct operator roles authorized across the exported or restored namespace.

## DevOps CLI

    ucsctl download checkout --out checkout.yaml
    ucsctl upload checkout.yaml --if-match '"r12"'
    ucsctl upload checkout.yaml --create
    ucsctl download checkout --revision 10 --out previous.yaml
    ucsctl backup --out ucs-backup.tar
    ucsctl restore --from ucs-backup.tar

A rollback uploads the downloaded older source against the current head. Backup manifests enumerate applications, heads, archive format version, retained revision IDs and file checksums. Restore validates all references and checksums, stages into an isolated namespace and publishes only after full validation. Preserve revision IDs, tombstones and audit metadata. Keep restored data inaccessible on failure. Obtain credentials from the configured identity provider.

## Read policy configuration

Embedded clients can call WithReadPolicy(reader, DefaultReadPolicy()) and adjust the ReadPolicy fields before wrapping the reader. A reader must honor its attempt context. A transient backend error wraps ErrUnavailable. Caller cancellation and deadline exhaustion remain detectable with errors.Is.

Server and agent flags are --read-timeout, --read-attempt-timeout and --read-max-attempts. File polling applies the policy to each fetch. Values must be positive and setting max attempts to one disables retry. Configure the MongoDB cluster URI at server or embedded-reader bootstrap. These runtime settings are independent of values in application configuration documents.
