# ADR 0002: Fragment storage

## Status

Accepted.

## Date

Recorded 2026-12-29. The code decided before the record existed, and the migration to this format is what `ucsd storage migrate` performs.

## Context

A read in UCS resolves one selector of one application. The source document holds the values by scope, in YAML, and the first storage format kept it at that: a revision stored its YAML as BSON binary data, and every read parsed the YAML, validated it, and resolved the selector in memory.

That format made three things expensive. Every current read paid for a parse. A publication rewrote the whole application, whatever changed. And the administration routes that edit one parameter, or report where a value comes from, had to reconstruct the scope structure from the text on every call.

MongoDB adds a constraint of its own: one document is at most 16 MiB, so a design that put all selectors of an application into one document would have put a low ceiling on the application.

## Decision

A revision is stored twice, in two shapes that serve two readers:

- `revisions` keeps the complete source of every revision as a native BSON document in `source`. It's the history: what a download returns and what a rollback copies.
- `config_fragments` keeps the current values, one document per application, scope, and parameter, with the revision that last wrote it. It's what a read reconstructs the source from.

A publication writes both in one transaction (`internal/store/driver/fragments.go`). It rewrites the fragments whose values changed and marks the ones that disappeared with `is_deleted: true`. The scope tree, every zone and host any application declares, lives in `config_scopes` and is shared by every application, keyed by a path such as `dc/east/zone/dev/server/srv-1`.

## Consequences

What gets easier:

- A current read touches fragments only. The server's warm-up reads every head with one query per collection.
- A publication writes what changed, not everything.
- Edits address one value: a parameter route reads and writes one fragment, and provenance is a lookup of the scopes above.
- The schema of a revision remains the template, so a fragment alone never decides what a document contains.

What gets harder:

- Every publication writes the source and then its fragments, so a wide application costs more per publication than per read.
- Scopes are shared, which makes deleting one a namespace-wide and permanent operation: `ucsd storage delete-scope` can't know which application will declare the zone next.
- Databases from the first format need `ucsd storage migrate`, and the marker `schema_version: 2` tells an operator that a run completed.

## Related

[Storage model](../explanation/storage-model.md), [Migrate storage](../how-to/migrate-storage.md), and [Resolution](../explanation/resolution.md).
