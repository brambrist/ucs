# Pull request

<!-- Fill in the sections, then delete the parts that don't apply. -->

## What this changes

<!-- One or two sentences: what the pull request does, and which issue or discussion it answers, if any. -->

## Why

<!-- The problem, and why this change solves it. Name the alternatives you rejected and the reason. -->

## How it was verified

<!-- The commands you ran and what they printed, or the test that fails without the change. -->

- [ ] The change has tests, or the checklist below says why it needs none.
- [ ] `make check` passes locally.
- [ ] `make test-integration` passes locally, or the change touches no storage, server, or agent code.
- [ ] `make verify` passes when the change touches `go.mod` or `go.sum`.

## Documentation

- [ ] The documentation is updated: the pages in `docs/` that describe the changed behavior, and the generated pages when a flag or a command changed.
- [ ] No docs impact: the change alters no behavior that a page describes. Say why below.
- [ ] `make docs-check` passes locally, or the change touches no documentation.

<!-- If "No docs impact" is checked, say why here. -->

## Changelog

- [ ] `CHANGELOG.md` has an entry under `## [Unreleased]`, in the section it belongs to.
- [ ] This change doesn't belong in the changelog: a typo, a test, or a refactor with no visible effect.

## Checklist

- [ ] The commit messages follow the Conventional Commits specification.
- [ ] The branch is rebased on `main`.
- [ ] The change is one logical change, or the parts only make sense together.
