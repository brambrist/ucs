# Architecture decision records

An architecture decision record (ADR) captures one decision that shaped UCS: the forces at the time, the choice, and what followed from it. The records here were written after the fact. The code made each decision first, and the record states it so that the next change starts from the reasons, not from the code alone.

## How to read a record

Every record has the same sections:

- **Status**: `Accepted`, `Superseded` by a later record, or `Deprecated`.
- **Context**: the problem and the forces in play.
- **Decision**: what UCS does.
- **Consequences**: what gets easier, what gets harder.

The [template](template.md) holds the full list of sections.

## The records

| Number                           | Decision                                                                             | Status   |
| -------------------------------- | ------------------------------------------------------------------------------------ | -------- |
| [0001](0001-bearer-tokens.md)    | Static bearer tokens per role, compared in constant time, with no identity provider. | Accepted |
| [0002](0002-fragment-storage.md) | Configuration fragments per scope, next to the complete source of every revision.    | Accepted |
| [0003](0003-tar-archive.md)      | A USTAR tar archive with per-entry SHA-256 for backups, decoded in memory.           | Accepted |
| [0004](0004-single-daemon.md)    | One `ucsd` binary with `server`, `agent`, and `storage` subcommands.                 | Accepted |

## What the records have in common

Three preferences run through them. UCS keeps its dependencies few: no identity provider, no message bus, no separate storage service beyond MongoDB. UCS makes every write one transaction: a publication, a restore, a scope deletion. And UCS prefers a format you can inspect with standard tools: YAML documents, a tar archive, a handful of collections with stable names.

## When to write one

Write a record when a change alters one of these decisions, or adds a decision of the same weight. Start from the [template](template.md), give the record the next number, and mark the record it replaces as `Superseded`.
