# Administer with ucsctl

`ucsctl` publishes and downloads the source of an application through the administration API. The same binary also backs up and restores the whole namespace, which [Back up and restore a namespace](backup-restore.md) covers. This guide shows the source commands, and the `curl` calls for the operations that have no command yet: history, rollback, deletion, and override edits.

Every command runs from the repository root after `make build`, against a server that has `UCS_ADMIN_TOKEN` set and was started with `--admin-application` and `--admin-actor`.

## Prerequisites

`ucsctl` reads its token from the environment. Use `--admin-url` or `admin-url` in `ucsctl.yaml` for the server address. The environment supplies the fallback:

```sh
export UCS_ADMIN_URL='http://127.0.0.1:8080'
export UCS_ADMIN_TOKEN="$(openssl rand -hex 32)"
```

The URL must be `https://`, or `http://` on a numeric loopback address. A URL with credentials, a query, or a fragment is refused. The token is the value the server was started with, so export the same value in both terminals.

## Read the output

`ucsctl` keeps data and diagnostics apart, so that you can pipe a download:

- Data goes to stdout: the YAML of a download, the bytes of a backup, usage, and the version.
- Startup settings and warnings go to stderr as plain text. The result or failure line starts with `ucsctl:`.
- The exit code is `0` on success and `1` on every failure.

A successful upload prints the following result on stderr after the startup diagnostics:

```console
$ bin/ucsctl upload testdata/checkout.yaml --create
ucsctl: uploaded checkout at "r1"
```

## Create an application

Upload a complete source document with `--create`. The document must declare the application your credential administers:

```console
$ bin/ucsctl upload testdata/checkout.yaml --create
ucsctl: uploaded checkout at "r1"
```

`ucsctl` validates the document before it sends anything, and reports the path and the line of the first fault:

```console
$ printf 'application: checkout\n' | bin/ucsctl upload - --create
ucsctl: upload requires valid UCS source YAML: invalid source document: apiVersion: expected ucs/v1, found null
```

A file name of `-` reads the document from stdin. `--create` succeeds only once: the application must not exist.

## Download the source

Without options, `download` writes the current source to stdout and the ETag to stderr:

```console
$ bin/ucsctl download checkout --out checkout.yaml
ucsctl: downloaded checkout at "r1"
```

The `--out` file is replaced atomically, so a failed download leaves the previous file as it was. Omit `--out` to write to stdout. Add `--revision N` to read a retained revision instead of the current one:

```console
$ bin/ucsctl download checkout --revision 1 --out r1.yaml
ucsctl: downloaded checkout at "r1"
```

The stored source isn't byte-for-byte the file you uploaded. UCS keeps every value, type, description, and default, but it renders the document itself: keys are sorted and the indentation is four spaces. Edit what you downloaded, not what you remember.

## Replace the source with a precondition

Every publication is conditional on the revision you saw. Pass that revision's ETag with `--if-match`, quotes included, because they're part of the ETag:

```console
$ bin/ucsctl upload checkout.yaml --if-match '"r1"'
ucsctl: uploaded checkout at "r2"
```

When someone else published in the meantime, the server answers `412` and `ucsctl` reports it:

```console
$ bin/ucsctl upload checkout.yaml --if-match '"r1"'
ucsctl: administration API returned HTTP 412: revision precondition failed
```

Download the source again, apply your change to the new head, and upload with the new ETag. Never retry blindly: the ETag is what stops two editors from overwriting each other.

Exactly one of `--create` and `--if-match` is required. An ETag without quotes is refused before anything is sent: `ucsctl: --if-match requires a quoted revision ETag`.

## Inspect the history

The administration API lists the retained revisions, newest first. `ucsctl` has no command for it, so call the route with the credential:

```console
$ curl --silent -H "Authorization: Bearer $UCS_ADMIN_TOKEN" \
    "$UCS_ADMIN_URL/admin/v1/applications/checkout/versions"
{"versions":[{"revision":2,"deleted":false,"actor":"operator","operation":"update","createdAt":"2026-12-29T10:38:30.421Z"},{"revision":1,"deleted":false,"actor":"operator","operation":"create","createdAt":"2026-12-29T10:37:28.875Z"}]}
```

Each entry names the author, the operation, and the time in UTC. The list holds the revisions inside the retention window only.

## Roll back to a retained revision

A rollback publishes an older revision as a new one. It needs the current head's ETag and the number of a retained revision that isn't a tombstone:

```console
$ curl --silent --dump-header - --output /dev/null -X POST \
    -H "Authorization: Bearer $UCS_ADMIN_TOKEN" -H 'If-Match: "r2"' \
    "$UCS_ADMIN_URL/admin/v1/applications/checkout/rollback/1" \
    | grep -i -E '^(HTTP|etag)'
HTTP/1.1 204 No Content
Etag: "r3"
```

The application is at revision 3 now, whose `operation` is `rollback`. Revision 1 stays in the history. A target outside the retention window answers `404` with `target revision missing`, and a stale ETag answers `412`.

## Edit overrides in place

A `PATCH` merges a YAML mapping into the overrides and publishes the result. It needs the head's ETag, and it touches overrides only: the schema stays as it is. A `null` removes an override and restores inheritance. This patch removes the host's override, so `worker-01` inherits the zone's values again:

```console
$ curl --silent --dump-header - --output /dev/null -X PATCH \
    -H "Authorization: Bearer $UCS_ADMIN_TOKEN" -H 'If-Match: "r3"' \
    --data-binary $'hosts: {dc1: {worker-01: null}}\n' \
    "$UCS_ADMIN_URL/admin/v1/applications/checkout" \
    | grep -i -E '^(HTTP|etag)'
HTTP/1.1 204 No Content
Etag: "r4"
```

Any other value sets an override. This one gives the host its own timeout again:

```console
$ curl --silent --dump-header - --output /dev/null -X PATCH \
    -H "Authorization: Bearer $UCS_ADMIN_TOKEN" -H 'If-Match: "r4"' \
    --data-binary $'hosts: {dc1: {worker-01: {http: {timeoutMs: 400}}}}\n' \
    "$UCS_ADMIN_URL/admin/v1/applications/checkout" \
    | grep -i -E '^(HTTP|etag)'
HTTP/1.1 204 No Content
Etag: "r5"
```

The mapping may name `global`, `zones`, `hosts`, and `dcs`. A patch that changes nothing answers `204` with the current ETag and publishes no revision.

## Delete an application

Deletion publishes a tombstone: the head stays, reads answer `404`, and the revision numbers continue when you create the application again. It needs the current ETag, `"r5"` after the patches above:

```console
$ curl --silent --dump-header - --output /dev/null -X DELETE \
    -H "Authorization: Bearer $UCS_ADMIN_TOKEN" -H 'If-Match: "r5"' \
    "$UCS_ADMIN_URL/admin/v1/applications/checkout" \
    | grep -i -E '^(HTTP|etag)'
HTTP/1.1 204 No Content
Etag: "r6"
```

The versions listing shows the tombstone with `"deleted":true`.

## Edit one parameter

The parameter routes address one parameter by a property path. Set the host's timeout without touching the rest of the source:

```console
$ curl --silent --output /dev/null --write-out '%{http_code}\n' -X PUT \
    -H "Authorization: Bearer $UCS_ADMIN_TOKEN" -H 'If-Match: "r5"' \
    --data-binary $'450\n' \
    "$UCS_ADMIN_URL/admin/v1/applications/checkout/parameter?zone=dc1&host=worker-01&path=http.timeoutMs"
204
```

`DELETE` on the same route resets the parameter to inheritance. A path uses dots between keys and brackets for sequence indices, as in `application.tags[0]`. A sequence replaces as a unit, so its elements are read-only.

To learn where a value comes from, read the same route without a body:

```console
$ curl --silent -H "Authorization: Bearer $UCS_ADMIN_TOKEN" \
    "$UCS_ADMIN_URL/admin/v1/applications/checkout/parameter?zone=dc1&host=worker-01&path=http.timeoutMs"
effective:
    present: true
    value: 500
inherited:
    present: true
    value: 750
local:
    present: true
    value: 500
source:
    scope: server
    zone: dc1
    host: worker-01
```

`effective` is what the selector resolves to, `local` is the override at the selector's own scope, and `inherited` is the value one scope above. `source` names the scope that supplies the value: `server`, `zone`, `dc`, `global`, or `default` for a schema default.

Two more exports complete the picture: `/local` returns the overrides of one scope, and `/effective` returns the resolved configuration of one scope, both as YAML. The [REST API](../reference/rest-api.md) reference documents every route.

## Narrow an operator to override edits

A full-source operator can do everything above. To hand an application team less, start the server with a grants file:

```sh
bin/ucsd server \
  --admin-application checkout --admin-actor scoped-operator \
  --admin-override-grants grants.json
```

```json
[
  { "class": "business" },
  { "class": "system", "zone": "dc1", "host": "worker-01" }
]
```

Each grant covers one class, `business` or `system`, at one exact locality. Omit the locality for the application-wide scope. A host grant must name its zone. An empty array permits no edit at all. The scoped operator can then do this:

| Operation                                           | Status for the operator above                   |
| --------------------------------------------------- | ----------------------------------------------- |
| `HEAD` on the application, to learn the ETag        | `200`.                                          |
| `PATCH` a granted class at a granted locality       | `204`.                                          |
| `PATCH` a class or locality outside the grants      | `403`, and the head doesn't change.             |
| `PUT` or `DELETE` the source, read it, list history | `403`.                                          |
| `PUT` or `DELETE` a parameter                       | As the grants say: `204` inside, `403` outside. |

Every changed or removed value must be covered by a grant, including the values a patch removes by deleting an ancestor. [Scope read tokens](scope-read-tokens.md) narrows the read side the same way.

## Read the errors

`ucsctl` prints a final error line on failure. These are the ones you meet most often:

| Message on stderr                                                          | Cause                                                                                                                     |
| -------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------- |
| `UCS_ADMIN_URL must be an HTTPS or numeric loopback HTTP URL`              | The URL is missing or isn't allowed.                                                                                      |
| `set UCS_ADMIN_TOKEN to the operator bearer credential`                    | The token is empty or contains whitespace.                                                                                |
| `administration API returned HTTP 401: authentication required`            | The token differs from the server's `UCS_ADMIN_TOKEN`.                                                                    |
| `administration API returned HTTP 403: operation outside credential scope` | The application isn't the one the server's operator administers.                                                          |
| `administration API returned HTTP 404: source or revision missing`         | The application doesn't exist, or the revision was pruned.                                                                |
| `administration API returned HTTP 412: revision precondition failed`       | The ETag isn't the current head.                                                                                          |
| `administration API returned HTTP 409: configuration scope is deleted`     | A zone or host in the source was deleted with `ucsd storage delete-scope`.                                                |
| `administration API returned HTTP 503: commit outcome unknown; ...`        | The commit may or may not have happened. See [Back up and restore](backup-restore.md#when-the-commit-outcome-is-unknown). |
| `administration request failed: ...`                                       | The server couldn't be reached, or its certificate isn't trusted.                                                         |
