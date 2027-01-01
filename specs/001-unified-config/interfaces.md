# Delivery and administration interfaces

> **Status (2026-12-29):** Implemented with differences, at commit `9d75910`, each noted below. The route list, the status codes, and the schemas of the HTTP API are documented in [`api/openapi.yaml`](../../api/openapi.yaml), which is the source of truth and is rendered on the [REST API reference](https://github.com/brambrist/ucs/blob/main/docs/reference/rest-api.md); this file no longer duplicates them. The permission model is static bearer tokens per role, not roles from an identity provider. Current documentation: [REST API](https://github.com/brambrist/ucs/blob/main/docs/reference/rest-api.md), [Go API](https://github.com/brambrist/ucs/blob/main/docs/reference/go-api.md), [Administer with ucsctl](https://github.com/brambrist/ucs/blob/main/docs/how-to/administer-with-ucsctl.md).
>
> This file is a design record. Its text stays as written; the notes below say what the code does today.

## Runtime

The Go contract is [ucs.Reader](../../reader.go). A successful Resolve returns immutable-by-convention YAML bytes owned by the caller and the application revision. Map missing, invalid selector and unavailable to distinct Go errors. Honor context cancellation.

> **Current implementation (2026-12-29):** The contract lives in `reader.go` at the module root. The link above pointed at `client.go`, which was removed; it now points at the current file. The distinct errors are `ucs.ErrMissing` (one shared value for the store and both readers), `ucs.ErrInvalidSelector`, `ucs.ErrUnavailable`, `ucs.ErrInvalidReadPolicy`, `remote.ErrUnauthorized` for a rejected credential, and `source.ErrInvalidSource` for a document that fails validation ([Go API]({D}/reference/go-api.md)). The reader also offers `ucs.SingleAttemptReader.ResolveOnce` for callers that own their retries ([Read policy]({D}/explanation/read-policy.md)).

The network read contract is GET /v1/config/{application}?zone=dc1&host=worker-01. For explicit DCs use `?dc=east&zone=dev&host=worker-01`. A DC-only read supplies just `dc`. Return application/yaml and an ETag identifying the selected representation and revision. Accept If-None-Match and return 304 for an unchanged result. Return 400 for invalid selectors, 404 for missing applications and 503 for unavailable data. Scope workload credentials to their allowed applications and selectors. Apply the same restrictions when the agent forwards requests.

> **Current implementation (2026-12-29):** Implemented in `internal/server/read.go`. The read ETag is `"r<revision>-<sha256 of the YAML>"`, the administration ETag is `"r<revision>"`, and a read carries `X-UCS-Revision` and `Cache-Control: private, no-store`. `GET /livez` and `GET /readyz` answer 204 without a credential. A scoped credential admits exact selectors only. A request with `X-UCS-Timeout-Ms` gets one attempt under the forwarded deadline.

Agent invocations:

    ucsd agent --upstream https://ucs.dc1.example --listen 127.0.0.1:8080
    ucsd agent --upstream https://ucs.dc1.example --application checkout --zone dc1 --host worker-01 --output /run/checkout/config.yaml

File mode takes the complete selector from startup parameters. Loopback mode takes it from each request. Keep admin routes on the authenticated server listener.

> **Current implementation (2026-12-29):** Both modes work as written. File mode takes the complete selector from its startup parameters and validates it; loopback mode takes the selector from each request and refuses the selector flags instead (`TestParseAgentConfig` in `internal/server` guards the distinction). The admin routes are on the server listener only, as written.

## Administrative REST API

Paths below are relative to /admin/v1. Use TLS and authenticated principals on remote listeners. Derive roles from administrator-managed identity mappings. Audit writes with actor, application, affected scopes and revision.

> **Current implementation (2026-12-29):** Roles are static bearer tokens from environment variables, one per role (`UCS_ADMIN_TOKEN`, `UCS_BACKUP_TOKEN`, `UCS_RESTORE_TOKEN`), compared as SHA-256 digests in constant time; there is no identity provider ([ADR 0001]({D}/adr/0001-bearer-tokens.md)). Every revision records the actor, the operation, and the time; affected scopes aren't recorded. TLS is required on any listener that isn't a numeric loopback address. The table below is incomplete: the API also serves `HEAD /applications/{app}`, `POST /applications/{app}/rollback/{revision}`, and the local-configuration routes `/local`, `/effective`, and `/parameter` under `/applications/{app}`. [`api/openapi.yaml`](../../api/openapi.yaml) is the source of truth for the route list. Beside the statuses in the text below, the API answers 409 for a deleted scope and for a restore into a populated namespace, 413 for an oversized source or archive, and 503 for an unconfirmed commit ([REST API]({D}/reference/rest-api.md)).

| Method and path                             | Request and result                                                                                                   |
| ------------------------------------------- | -------------------------------------------------------------------------------------------------------------------- |
| POST /applications                          | Complete source YAML and If-None-Match: *. Create a missing application, return 201 and a head ETag.                 |
| GET /applications/{app}                     | Return complete current source YAML and head ETag.                                                                   |
| PUT /applications/{app}                     | Replace complete source YAML. Require matching application name and If-Match head ETag. Return new head ETag.        |
| PATCH /applications/{app}                   | Merge a YAML mapping into overrides only. Null removes an override. Validate the resulting source. Require If-Match. |
| DELETE /applications/{app}                  | Require If-Match and publish a tombstone. Return 204.                                                                |
| GET /applications/{app}/versions            | Return retained revision numbers, timestamps, actors and deletion flags.                                             |
| GET /applications/{app}/versions/{revision} | Return retained source or tombstone record. Return 404 for pruned history.                                           |
| GET /backup                                 | Export a versioned archive of heads and retained revisions at one consistent snapshot.                               |
| POST /restore                               | Import a validated archive into an empty namespace. Reject a populated destination with 409.                         |

Use 401 for missing identity, 403 for denied access, 422 for invalid source, 428 for missing write preconditions and 412 for failed preconditions. On conflicts the client downloads the new head before deciding whether to retry.

## Option and scope permissions

Grants include an action, application and option class (business or system). Zone writes additionally require zone-options permission for the target zone. Host writes require host-specific permission for the target zone/host. Global writes require a global scope grant. Authorize the complete diff server-side, including removed values. Schema changes require schema-admin plus affected old and new class/scope grants. Authorize create/delete as adding/removing the entire document. This prevents a class change or a bulk upload from bypassing field permissions. A full-source or history download requires read access to all included classes and scopes. Deny by default. Allow scoped administrators to submit a narrow PATCH. Backup and restore use distinct operator roles authorized across the exported or restored namespace.

> **Current implementation (2026-12-29):** Grants are exact and carry no action: one grant names one class, `business` or `system`, at one locality given by `dc`, `zone`, and `host` (`internal/admin/grant.go`). The server is configured for one source operator and one application. Without a grants file the operator is a full-source operator and may do everything, including schema changes. With a grants file the operator may call `HEAD`, `PATCH`, and the parameter routes, and only for changes that every grant covers, removals included; reading the source, the history, and the exports needs the full-source role. Backup and restore are two distinct roles, as written ([Administer with ucsctl]({D}/how-to/administer-with-ucsctl.md)).

## DevOps CLI

> **Current implementation (2027-01-01):** `ucsctl schema apply|check` and `ucsd storage schema apply|check` use `UCS_SCHEMA_MONGO_URI` to provision or verify the MongoDB storage schema. The server checks the `schema` marker with `UCS_MONGO_URI` before warmup. The `schema_version` marker records legacy migration separately. [Configuration](../../docs/reference/configuration.md) covers YAML precedence and the test-only TLS options.

    ucsctl download checkout --out checkout.yaml
    ucsctl upload checkout.yaml --if-match '"r12"'
    ucsctl upload checkout.yaml --create
    ucsctl download checkout --revision 10 --out previous.yaml
    ucsctl backup --out ucs-backup.tar
    ucsctl restore --from ucs-backup.tar

A rollback uploads the downloaded older source against the current head. Backup manifests enumerate applications, heads, archive format version, retained revision IDs and file checksums. Restore validates all references and checksums, stages into an isolated namespace and publishes only after full validation. Preserve revision IDs, tombstones and audit metadata. Keep restored data inaccessible on failure. Obtain credentials from the configured identity provider.

> **Current implementation (2026-12-29):** The commands above exist with these flags, and their success output is plain text on stderr, not JSON (`ucsctl: uploaded checkout at "r1"`). `ucsctl` has no rollback command: a rollback is `POST /applications/{app}/rollback/{revision}` with the current `If-Match`, which copies a retained revision into a new one instead of uploading the downloaded source. The archive is a USTAR tar with `manifest.json` (format version 1, heads, per-revision metadata and SHA-256), `manifest.sha256`, and `revisions/N.yaml`; restore validates everything in memory, never extracts to disk, and publishes in one transaction into an empty namespace, or answers 409 ([ADR 0003]({D}/adr/0003-tar-archive.md)). Credentials come from `UCS_ADMIN_URL`, `UCS_ADMIN_TOKEN`, `UCS_BACKUP_TOKEN`, and `UCS_RESTORE_TOKEN`.

## Read policy configuration

Embedded clients can call WithReadPolicy(reader, DefaultReadPolicy()) and adjust the ReadPolicy fields before wrapping the reader. A reader must honor its attempt context. A transient backend error wraps ErrUnavailable. Caller cancellation and deadline exhaustion remain detectable with errors.Is.

Server and agent flags are --read-timeout, --read-attempt-timeout and --read-max-attempts. File polling applies the policy to each fetch. Values must be positive and setting max attempts to one disables retry. Configure the MongoDB cluster URI at server or embedded-reader bootstrap. These runtime settings are independent of values in application configuration documents.

> **Current implementation (2026-12-29):** Implemented as written, with one addition: a zero flag selects the default, and the per-attempt timeout must not exceed the total one (`ucs.ReadPolicy.Normalized`). The backoff between attempts is 20 ms doubling to 200 ms with full jitter ([Read policy]({D}/explanation/read-policy.md)).
