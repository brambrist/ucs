# REST API

The reference below is rendered from `api/openapi.yaml` in the repository root. That file is the single source of the HTTP contract: every route `ucsd` serves is in it, and the prose on this page only explains what the reference can't show.

<redoc src="../api/openapi.yaml" />

## Keep the contract true to the code

The routes aren't listed by hand. The server records every route as it registers it, in `admin.Routes()` and `server.Routes()` ([`internal/admin/routes.go`](https://github.com/brambrist/ucs/blob/main/internal/admin/routes.go)), and the test `TestOpenAPIContractMatchesRoutes` parses `api/openapi.yaml` and fails while its operations differ from the union of the two tables, path value names aside, or while an operation names a security scheme that its route doesn't admit. So a route is documented in the change that registers it, never later.

To edit the contract:

1. Edit `api/openapi.yaml` (see its [README](https://github.com/brambrist/ucs/blob/main/api/README.md)): one operation per route, with a lowerCamelCase `operationId` and a tag the top-level `tags` declares.
2. Run `make docs-api-lint`, which lints the file with spectral and `.spectral.yaml`.
3. Run `make docs-build` and read this page: Redoc shows the contract the way readers see it.

`make docs-check` runs both commands, and so does the `docs` job of the CI workflow.

## Authentication

Every credential is a bearer token: the client sends `Authorization: Bearer <token>`, and the server compares the SHA-256 of the whole header with the digest of its configured header in constant time (`crypto/subtle.ConstantTimeCompare`). A wrong token costs the same as a right one, and a token that isn't configured authenticates nobody. A rejected or missing token answers `401` with `WWW-Authenticate: Bearer`.

| Routes                                           | Credential                               | Scope                                                                                                   |
| ------------------------------------------------ | ---------------------------------------- | ------------------------------------------------------------------------------------------------------- |
| `GET /livez`, `GET /readyz`                      | none                                     | Process probes.                                                                                         |
| `GET /v1/config/{application}`                   | `UCS_READ_ALL_TOKEN` or `UCS_READ_TOKEN` | Every selector, or the granted selectors only; see [Scope read tokens](../how-to/scope-read-tokens.md). |
| `/admin/v1/applications` and everything below it | `UCS_ADMIN_TOKEN`                        | The one application `--admin-application` names; any other `{app}` answers `403`.                       |
| `GET /admin/v1/backup`                           | `UCS_BACKUP_TOKEN`                       | The whole namespace; the route exists only while the credential is configured.                          |
| `POST /admin/v1/restore`                         | `UCS_RESTORE_TOKEN`                      | The whole namespace; the route exists only while the credential is configured.                          |

Two rules complete the table:

- A server configured with `UCS_READ_TOKEN` refuses a selector outside its grants with `403`. A listener without any token, as the loopback agent's, serves every selector, but only to a numeric loopback `Host` header; any other host answers `403`.
- A source operator configured with `--admin-override-grants` is narrowed to override edits: it may call `HEAD`, `PATCH`, `PUT …/local` and the two parameter edits, and only for the classes and scopes its grants name. The full-source routes answer `403`.

The archive credentials, the workload credential and the source credential must all differ; the server refuses to start otherwise.

## Revisions and their ETag formats

Every revision of an application has a number, and every answer that represents a revision carries it in the `ETag` header. The two families of routes use two formats:

- The administrative routes answer `"r12"`: the number of the revision (`revisionETag` in `internal/admin/http.go`).
- The read route answers `"r12-<sha256>"`: the number of the revision followed by the SHA-256 of the YAML served (`internal/server/etag.go`), and `X-UCS-Revision: 12` as well. Two representations at the same revision therefore have different ETag values, and a client polls the route with `If-None-Match`: an unchanged representation answers `304` without the body.

A successful write answers with the `ETag` of the new head. A write that changes nothing (a patch that alters no override, an edit that sets the value already set) answers `204` with the `ETag` of the current revision and publishes nothing.

## Preconditions

A write names the revision the client saw, so that two editors can't overwrite each other:

- A create sends `If-None-Match: *`: it fails when the application already has a live head.
- Every other write sends `If-Match: "r12"`, exactly one revision ETag: the replace, the patch, the rollback, the delete and every local edit.

The statuses tell the three failures apart:

| Status | Meaning                                                                                       |
| ------ | --------------------------------------------------------------------------------------------- |
| `428`  | The header is missing.                                                                        |
| `412`  | The header is malformed: unquoted, padded, `*`, or sent twice.                                |
| `412`  | The revision named is no longer the head, or the application is deleted or was never created. |

A retry after `412` starts with a fresh `HEAD` or `GET`, whose `ETag` goes into the next `If-Match`.

## Errors the reference can't explain alone

Every error body is plain text, one line, with the texts the reference quotes. Three deserve a sentence each:

- `409 configuration scope is deleted`: a source declares a zone or host that `ucsd storage delete-scope` retired. The publication fails, and so does every administrative read of an application that still declares the scope, until the scope leaves every source. See [Migrate storage](../how-to/migrate-storage.md).
- `422 invalid source document: …`: the body isn't valid UCS YAML. The body of the answer is the validation message, which names the path and the line at fault in the client's own document, cut to 512 bytes. The server doesn't log it, because it's the client's to fix.
- `503 commit outcome unknown; re-read the head before retrying (revision N may be visible)`: MongoDB didn't confirm the commit. The revision may or may not be visible; re-read the head before any retry, and never retry blindly. The other `503` bodies (`publication unavailable`, `source unavailable`, `backup unavailable`, `restore unavailable`) mean that nothing changed. See [Back up and restore](../how-to/backup-restore.md).

## Limits and timeouts

- A source body (create, replace, patch, local overrides, a parameter value) is at most 16 MiB (`source.MaxSourceBytes`); a larger one answers `413`.
- An archive, exported or restored, is at most 64 MiB (`store.MaxArchiveBytes`); a larger one answers `413`.
- Every administrative write and every archive request is bounded to one minute, body, work and transaction alike. Reads follow the read policy of the server; `X-UCS-Timeout-Ms` lets a client that owns its retries forward its remaining budget, and the read then makes exactly one attempt. See [Read policy](../explanation/read-policy.md).

## What the reference doesn't list

`http.ServeMux` answers two things for every route alike, so they appear in no operation:

- `404` for a path that no route registers, and `405` with an `Allow` header for a method that the path doesn't register.
- Every `GET` route also answers `HEAD`, with the headers of the `GET` and no body; `http.ServeMux` matches a `GET` pattern for `HEAD`. The administrative `HEAD /admin/v1/applications/{app}` is registered on its own because a scoped operator may call it and not `GET`.

Every administrative answer, errors included, carries `Cache-Control: private, no-store`.
