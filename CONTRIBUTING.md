# Contributing to UCS

Thanks for your interest in improving UCS. This page explains what you need, how to run the checks, where tests and documentation go, and what a pull request must satisfy before review.

## Prerequisites

- Go 1.26.12 or newer, the version `go.mod` declares. An older Go downloads the right toolchain automatically when `GOTOOLCHAIN` is `auto`.
- `make`. Every check runs through a Makefile target, so that your machine runs what CI runs.
- For the integration tests, one of: Docker with the Compose plugin, or a local `mongod` (MongoDB 8.0 works).
- For documentation changes, Python 3.10 or newer, Node 22 or newer with npm, and `vale` and `lychee` on `PATH`. `make docs-install` installs the rest.

## Get the source

```sh
git clone https://github.com/brambrist/ucs.git
cd ucs
make build
bin/ucsd --version
```

`make build` writes `bin/ucsd` and `bin/ucsctl`. `make help` lists every target.

## Work with a coding agent

[AGENTS.md](AGENTS.md) at the repository root holds the instructions a coding agent needs: the commands, the layout, and the rules of this page in short form. Point the agent at it before it edits anything. The two files say the same thing; when a rule changes, change both.

## Run the checks

Run the full local gate before you push:

```sh
make check
```

It runs four steps in order, so the cheapest check fails first: the formatters (`gofumpt` and `goimports`), `go vet`, `golangci-lint` (with the `wsl` whitespace linter), and the unit suite with the race detector. The formatters and the linter are tool dependencies of `go.mod`, so every checkout runs the same versions. `make fmt` formats the tree in place, and `make lint-fix` applies the fixes the linter can make on its own.

The unit suite needs no MongoDB. The integration tests need a disposable replica set with test commands enabled:

```sh
make mongo-up
make test-integration
make mongo-down
```

With Docker, `docker compose -f test/integration/compose.yaml up -d --wait` starts the same fixture instead. The suite runs one package at a time, because MongoDB has one server-wide fail point; run it through the target and not with a plain `go test ./...`. [test/README.md](test/README.md) has the details and the variables.

`make verify` fails unless `go.mod` and `go.sum` are tidy. Run it after you add or remove a dependency.

## Write tests

- Unit tests live next to the code they test and run without MongoDB. Use a fake or `httptest` for the parts that would need a database or a server, as `internal/admin/fakes_test.go` and `internal/server/fakes_test.go` do.
- Integration tests start with `mongotest.Connect(t)` and `mongotest.Database(t, client, prefix)` from `internal/mongotest`. They skip when `UCS_TEST_MONGO_URI` is unset, create their own database, and drop it at the end.
- Tests that configure a fail point call `mongotest.Failpoints(t)` first and skip when it's false.
- Shared YAML fixtures live in `testdata/`. Add a new file there when more than one package reads it; keep a private fixture inside the test otherwise.
- Give a bug fix a test that fails without the fix. Give a new behavior a test that states it.

## Write documentation

The documentation is code: it lives in `docs/`, it's reviewed with the change, and a gate fails when it's wrong. [docs/README.md](docs/README.md) is the guide for writing pages. The rules that matter for every change:

- The pages follow Diátaxis: a tutorial in `getting-started/`, task pages in `how-to/`, precise pages in `reference/`, and rationale in `explanation/`. Put a page where its question belongs, and add it to the `nav` of `mkdocs.yml`.
- Every flag, variable, limit, status code, and function name comes from the code or from the real `--help` output. Nothing from memory.
- `docs/reference/cli/` is generated from the help text of the binaries. Regenerate it, never edit it.
- `api/openapi.yaml` is the contract of the HTTP API and the source of the REST reference. Change the contract with the handler.
- `specs/` is a design record. Don't rewrite it. When the code differs from a claim, add a _Current implementation_ note under the claim.
- Update `cmd/ucsd/README.md` and `cmd/ucsctl/README.md` only to point at the pages in `docs/`; the content lives there.

Run the documentation gate with:

```sh
make docs-install
make docs-format
make docs-check
```

`make docs-format` applies prettier and the markdownlint fixes; `make docs-check` runs markdownlint, prettier, Vale at error level, lychee on local links and anchors, Spectral on the contract, and a strict MkDocs build. A new page that isn't in the navigation fails the build on purpose.

A documentation change is done when `make docs-check` passes, every new page is in the `nav`, generated pages were regenerated and not edited, links to the specifications are absolute GitHub URLs, and `make check && make verify` still pass.

## Commit messages

Follow the [Conventional Commits](https://www.conventionalcommits.org/) specification. The subject line is `<type>(<scope>): <description>` in the imperative, under 72 characters, with an optional scope:

| Type       | Use for                                       |
| ---------- | --------------------------------------------- |
| `feat`     | A new capability.                             |
| `fix`      | A bug fix.                                    |
| `refactor` | A change that alters no behavior.             |
| `docs`     | Documentation only.                           |
| `test`     | Tests only.                                   |
| `build`    | The build system, the Makefile, dependencies. |
| `ci`       | The CI workflow and its configuration.        |
| `chore`    | Maintenance that fits nothing else.           |

The body explains what changed and why, wrapped like the bodies of the existing commits. A commit that adds a feature or fixes a bug says how it was verified.

## Open a pull request

1. Branch from `main`.
2. Make one change per pull request, or a set of changes that only make sense together.
3. Run `make check`, and `make test-integration` when the change touches storage, the server, or the agent.
4. Fill in the [pull request template](https://github.com/brambrist/ucs/blob/main/.github/PULL_REQUEST_TEMPLATE.md). Its checklist is the definition of done: tests, `make check`, documentation updated or marked as having no impact, and a changelog entry.
5. Add a line under `## [Unreleased]` in [CHANGELOG.md](CHANGELOG.md), in the section it belongs to.
6. Keep the branch rebased on `main` and force-push with lease.

A maintainer reviews every pull request; [CODEOWNERS](https://github.com/brambrist/ucs/blob/main/.github/CODEOWNERS) names the owner. Review comments are about the change, not about you: answer them in the thread, push a fix, or explain why the code stays as it is.

## Report a vulnerability

Don't open a public issue for a security problem. [SECURITY.md](SECURITY.md) says how to report one privately.

## Code style

The formatters and the linter carry the style, so the shortest rule is `make fmt` and `make lint`. Two conventions deserve a sentence each:

- Every exported identifier has a doc comment that states what the identifier is, its contract, and the errors it returns.
- A `nolint` directive names its linter and its reason, so that a suppression is always reviewable.
