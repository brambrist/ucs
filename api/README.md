# API contract

`openapi.yaml` is the OpenAPI contract of the HTTP API of `ucsd`: the runtime read route and the administrative API. It is the single source of the REST reference: [docs/reference/rest-api.md](../docs/reference/rest-api.md) renders it with Redoc, and `mkdocs serve` rebuilds that page when the file changes.

The file is a stub that declares only the readiness probe. The full contract is written from the handlers in [`internal/server`](../internal/server) and the [interface specification](../specs/001-unified-config/interfaces.md).

## Edit and lint the contract

1. Edit `openapi.yaml`. Give every operation a lowerCamelCase `operationId` and keep it under a tag that the top-level `tags` declares.
2. Run `make docs-api-lint`. Spectral applies the `spectral:oas` rules plus the overrides in [`.spectral.yaml`](../.spectral.yaml). Spectral fails only on errors, so the overrides turn the rules the contract must satisfy into errors.
3. Run `make docs-build` and read the REST reference. Redoc shows the contract the way readers see it, including the schema layout.

`make docs-check` runs both commands, and so does the `docs` job of the CI workflow. The contract is versioned with the repository. Bump `info.version` when a release changes the API.
