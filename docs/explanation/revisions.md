# Revisions

Every change to an application's source is one revision: a numbered, immutable document with its author and time. Revisions give UCS its history, its rollback, and the precondition that stops two editors from overwriting each other. This page follows a publication through the database and shows what readers see afterwards.

## One publication, one transaction

A publication stores everything it changes in one MongoDB transaction on the primary, with snapshot isolation and a majority write concern:

```mermaid
sequenceDiagram
    actor Op as Operator
    participant API as Administration API
    participant Repo as Repository
    participant DB as MongoDB
    Op->>API: Source with If-Match "rN"
    API->>Repo: Publish: expected N, source
    Repo->>Repo: Validate the source before any transaction
    Repo->>DB: Open transaction
    Repo->>DB: Read the head
    Repo->>Repo: Head at N and live, or conflict
    Repo->>DB: Insert revision N plus 1
    Repo->>DB: Advance the head with a precondition on N
    Repo->>DB: Mark revisions outside the retention window
    Repo->>DB: Rewrite the fragments, take the namespace lock
    Repo->>DB: Commit, retry an unknown outcome on the same session
    Repo-->>API: Revision N plus 1
    API-->>Op: 204 with ETag
```

Validation runs first and outside the transaction: an invalid document never opens one. Inside, each step can fail with a status the caller can act on. A head that moved on fails with `412`. A document MongoDB can't store fails with `422`.

## Heads and revisions

Two collections hold the history of an application:

- `heads` has one document per application: the current revision number and whether that revision is a tombstone.
- `revisions` has one document per revision: the application, the number, the author, the operation, the time in UTC, the source as a native BSON document, and the rollback source when the operation is a rollback.

Revision numbers start at 1 and increase by one per publication. The head stays through deletion, so a number is never reused.

## Two ETag formats

Two parts of the server hand out an ETag, in two formats:

| Route family       | ETag              | Example                                                       |
| ------------------ | ----------------- | ------------------------------------------------------------- |
| Administration API | `"r<N>"`          | `"r12"`, the revision number in quotes.                       |
| Read route         | `"r<N>-<digest>"` | `"r1-a4511022..."`, the revision and the SHA-256 of the YAML. |

The administration ETag is the precondition of every write: pass it in `If-Match`, and the publication succeeds only while the head is still at that revision. The read route's ETag identifies the representation: the same YAML at another revision is another ETag. A reader sends it back in `If-None-Match` and gets `304` while nothing changed.

## Retention and pruning

Each publication keeps the newest revisions of its application and retires the rest. The number is `--retention`, 20 by default. After a publication creates revision `N`, every revision at or below `N` minus the retention is pruned:

| Retention | Publication                 | Retained and readable | Pruned  |
| --------- | --------------------------- | --------------------- | ------- |
| 3         | Revision 5                  | 3, 4, 5               | 1, 2    |
| 3         | Revision 6, a rollback to 4 | 4, 5, 6               | 1, 2, 3 |

Pruning marks rather than deletes. A pruned revision keeps its document and gains `is_deleted: true`. It stays out of the history listing, can't be downloaded, can't be rolled back to, and isn't exported in a backup, but it continues to occupy storage. The retention window counts the current revision and tombstones alike.

## Rollback

A rollback publishes an older revision as a new one. The server copies the source of the target revision into the next revision, records the operation as `rollback`, and notes the target in `rollbackFrom`. The target must be inside the retention window and must not be a tombstone:

- A pruned target answers `404`, `target revision missing`.
- A tombstone as target answers `422`, `cannot roll back to a tombstone`.
- A stale `If-Match` answers `412`.

A rollback is a publication like any other: it needs the current ETag, it appears in the history, and readers learn of it through the change stream.

## Tombstones and recreation

Deleting an application publishes a tombstone: a revision with `deleted: true` and no source. The head moves to it and stays there. From then on:

- Reads answer `404`, and a file agent removes its file.
- The history listing shows the tombstone with `"deleted":true`.
- A create succeeds again and continues the numbering.

Recreating an application never reuses a revision number, because the head is never removed. The new first revision is the tombstone's number plus one.

## When the commit outcome is unknown

A MongoDB commit can fail without saying whether it took effect: the connection drops after the server committed but before the client read the answer. The driver then retries the commit on the same session, with a pause that doubles from 20 milliseconds up to 500 milliseconds, until the publication's budget of 5 seconds ends.

If the outcome is still unknown, the repository returns an error that wraps `store.ErrCommitIndeterminate` and names the revision the publication attempted. The administration API turns it into `503` with a body that tells the client what to do:

```text
commit outcome unknown; re-read the head before retrying (revision 8 may be visible)
```

The transaction either committed or not, and no retry can find out which. Only reading the head can. [Back up and restore](../how-to/backup-restore.md#when-the-commit-outcome-is-unknown) shows the two outcomes and what to do for each.

## How readers learn of a new revision

Readers don't poll the database. The `heads` collection has a change stream, and every server and embedded reader holds one:

1. The publication commits, and the head document changes.
2. The change stream delivers an event with the application's name.
3. The reader drops every cached entry of that application.
4. The next read loads the new revision.

The path is push, end to end: a committed publication reaches every reader's cache as an invalidation without any polling. Cache entries also expire after 30 seconds, so a reader whose stream went silent converges anyway within that bound.

## Why one transaction per publication

A source, its fragments, and its head change together or not at all. A reader that loads between two publications therefore sees a complete revision, never a new head with old values. That holds for rollback and deletion too, which publish through the same path. The transaction is also what makes the ETag precondition reliable: the comparison of the head and the advance of the head happen in one step, so two writers with the same ETag can't both succeed.
