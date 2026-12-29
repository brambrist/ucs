# ADR 0003: Tar archive

## Status

Accepted.

## Date

Recorded 2026-12-29. The code decided before the record existed.

## Context

A backup of UCS must answer three questions later: is this the archive I wrote, does it hold complete documents, and can it be restored without doing harm? A namespace can hold hundreds of applications and thousands of retained revisions, and a restore runs at the worst possible moment, when someone is already under pressure.

Archive formats bring their own history of trouble. Path traversal in extracted entries, ambiguous formats, partial reads that look complete. A restore must also never publish half a namespace: either the whole archive lands, or nothing does.

Two limits frame the problem. One source is at most 16 MiB, and one namespace archive is at most 64 MiB. The second limit means that an archive fits in memory with room to spare.

## Decision

A backup is an uncompressed tar file in USTAR format, and nothing else (`internal/archive/archive.go`):

| Entry              | Contents                                                                                            |
| ------------------ | --------------------------------------------------------------------------------------------------- |
| `manifest.json`    | `version`, every head, and per revision its metadata, its file name, and the SHA-256 of its source. |
| `manifest.sha256`  | The SHA-256 of `manifest.json`.                                                                     |
| `revisions/N.yaml` | The source of the revision at index `N`. A tombstone has no file.                                   |

Entries are regular files with mode `0600` and a fixed modification time, so the same namespace produces the same bytes.

The decoder never extracts to disk. It reads the whole archive into memory, checks the end marker, and accepts only regular USTAR entries with the expected names in the expected order. It verifies the manifest checksum and every source checksum, validates the revision sequence and lifecycle, and parses every source document. A size failure is reported by name, `archive.ErrSourceTooLarge`, and not masked as a checksum error.

Restore publishes the validated snapshot in one MongoDB transaction, under the namespace lock, and only into a namespace with no head and no revision. A populated destination answers `409`, and a damaged archive answers `422` with nothing published.

## Consequences

What gets easier:

- The archive lists with `tar` and reads with any JSON tool. There's no UCS-specific reader for inspection.
- A corrupt archive fails before the transaction opens. One flipped byte in a source is enough.
- No file that came from an archive ever reaches a file system, so path traversal isn't a question.
- Deterministic bytes make two backups of one namespace comparable.

What gets harder:

- USTAR only: no long names, no extended attributes, no compression. Compress outside, and the decoder refuses anything else.
- The whole archive sits in memory during a backup and during a restore. The 64 MiB limit is what keeps that safe, and it's also a ceiling on the size of a namespace.
- A change to the layout needs a new `version` in the manifest, and the decoder accepts one version.

## Related

[Back up and restore a namespace](../how-to/backup-restore.md) and [Revisions](../explanation/revisions.md).
