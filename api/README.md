# API contract

`openapi.yaml` is the OpenAPI contract of the HTTP API of `ucsd`: the runtime read route and the administrative API. It is the single source of the REST reference: [docs/reference/rest-api.md](../docs/reference/rest-api.md) renders it with Redoc, and `mkdocs serve` rebuilds that page when the file changes.

The contract is written from the route tables of the server, not by hand from memory: [`internal/admin`](../internal/admin/routes.go) and [`internal/server`](../internal/server/routes.go) record every route as they register it on the mux (`admin.Routes()`, `server.Routes()`), and the [interface specification](../specs/001-unified-config/interfaces.md) says why the routes exist. The test `TestOpenAPIContractMatchesRoutes` ([`internal/server/routes_test.go`](../internal/server/routes_test.go)) parses this file and fails while its operations differ from the union of the two tables, or while an operation names a security scheme its route doesn't admit.

## Edit and lint the contract

1. Edit `openapi.yaml`. Give every operation a lowerCamelCase `operationId` and keep it under a tag that the top-level `tags` declares. Document a route in the same change that registers it.
2. Run `make test` (or `go test ./internal/server`): the route test reads this file and names every operation that is missing, stale or misattributed.
3. Run `make docs-api-lint`. Spectral applies the `spectral:oas` rules plus the overrides in [`.spectral.yaml`](../.spectral.yaml). Spectral fails only on errors, so the overrides turn the rules the contract must satisfy into errors.
4. Run `make docs-build` and read the REST reference. Redoc shows the contract the way readers see it, including the schema layout.

`make docs-check` runs the lint and the build, and so does the `docs` job of the CI workflow; `make check` runs the route test. The contract is versioned with the repository. Bump `info.version` when a release changes the API.
