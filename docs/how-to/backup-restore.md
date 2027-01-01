# Back up and restore a namespace

A UCS backup is one tar archive of everything a database holds: the head of every application and every retained revision, with its author and time. This guide shows how to enable the two archive routes, take a backup, look inside it, and restore it into an empty namespace.

The commands run from the repository root after `make build`.

## Enable the archive routes

Backup and restore each have their own credential, and a route exists only when its credential is set. Every credential on a server must differ from the others:

```sh
export UCS_MONGO_URI='mongodb://127.0.0.1:27018/?replicaSet=ucs-test'
export UCS_SCHEMA_MONGO_URI="$UCS_MONGO_URI"
bin/ucsctl schema apply --database ucs
export UCS_READ_ALL_TOKEN="$(openssl rand -hex 32)"
export UCS_BACKUP_TOKEN="$(openssl rand -hex 32)"
export UCS_RESTORE_TOKEN="$(openssl rand -hex 32)"
bin/ucsd server
```

The disposable replica set uses one URI for both roles. Use distinct accounts for deployment. Keep the two token values apart. A backup operator can't restore, and a restore operator can't read the backups, which makes sense when the two jobs belong to different people.

## Take a backup

`ucsctl` calls the server's `GET /admin/v1/backup` route and writes the archive to a file:

```sh
export UCS_ADMIN_URL='http://127.0.0.1:8080'
export UCS_BACKUP_TOKEN='the value the server was started with'
bin/ucsctl backup --out ucs-backup.tar
```

```console
ucsctl: namespace backup saved
```

Without `--out`, the archive goes to stdout, so `bin/ucsctl backup > backup.tar` works too. The file is written atomically with mode `0600`: `ucsctl` reads the whole archive, decodes it, and only then replaces the destination, so a truncated transfer never destroys a good backup.

The server reads every head and every retained revision in one transaction, so the archive is consistent: it shows the namespace at one instant.

## Look inside the archive

The archive is an uncompressed tar file in USTAR format, which `tar` lists:

```console
$ tar -tvf ucs-backup.tar
-rw-------  0 0      0         1668 Jan  1  1970 manifest.json
-rw-------  0 0      0           64 Jan  1  1970 manifest.sha256
-rw-------  0 0      0          987 Jan  1  1970 revisions/0.yaml
-rw-------  0 0      0          987 Jan  1  1970 revisions/1.yaml
-rw-------  0 0      0          987 Jan  1  1970 revisions/2.yaml
-rw-------  0 0      0          883 Jan  1  1970 revisions/3.yaml
-rw-------  0 0      0          987 Jan  1  1970 revisions/4.yaml
-rw-------  0 0      0          987 Jan  1  1970 revisions/6.yaml
```

| Entry              | Contents                                                                                                                                     |
| ------------------ | -------------------------------------------------------------------------------------------------------------------------------------------- |
| `manifest.json`    | `version`, the `heads`, and one entry per revision with its number, flags, author, operation, time, rollback source, file name, and SHA-256. |
| `manifest.sha256`  | The SHA-256 checksum of `manifest.json`.                                                                                                     |
| `revisions/N.yaml` | The source of the revision at index `N` of the manifest. A tombstone has no file.                                                            |

Every entry has a fixed modification time, so two backups of the same namespace produce the same bytes. The manifest names one file per live revision and its checksum:

```sh
tar -xOf ucs-backup.tar manifest.json | jq .
```

```json
{
  "version": 1,
  "heads": [{ "application": "checkout", "revision": 7, "deleted": false }],
  "revisions": [
    {
      "application": "checkout",
      "revision": 1,
      "deleted": false,
      "actor": "operator",
      "operation": "create",
      "createdAt": "2026-12-29T10:37:28.875Z",
      "file": "revisions/0.yaml",
      "sha256": "443b7c09b3f91df6fb40232d0fcedbea605fdd4171f4b5b4a6e0ec97f4015aa7"
    }
  ]
}
```

The listing above is shortened to one revision. Revisions outside the retention window are gone before the backup: the archive holds what the history lists, tombstones included.

## Restore into an empty namespace

Restore replaces a whole namespace, so it refuses a destination that already holds a head or a revision. To restore next to the running service, use `UCS_SCHEMA_MONGO_URI` to prepare an empty database, then point a second server at it:

```sh
bin/ucsctl schema apply --database ucs-restored
bin/ucsd server --database ucs-restored --listen 127.0.0.1:8082
```

Start that server with `UCS_READ_ALL_TOKEN` and `UCS_RESTORE_TOKEN` set, and with the same `UCS_MONGO_URI`. Then restore from the client side:

```sh
export UCS_ADMIN_URL='http://127.0.0.1:8082'
export UCS_RESTORE_TOKEN='the value that server was started with'
bin/ucsctl restore --from ucs-backup.tar
```

```console
ucsctl: namespace restored
```

The server never extracts an archive to disk. It reads the body into memory, checks the end marker, the entry names and formats, the manifest checksum, the revision sequence, and every source document, and publishes everything in one transaction. A failed check leaves the destination as it was.

These are the failures you meet:

| Status | Body                               | Cause                                                              |
| ------ | ---------------------------------- | ------------------------------------------------------------------ |
| `409`  | `restore destination is populated` | The destination holds a head or a revision.                        |
| `413`  | `archive exceeds the size limit`   | The body is larger than 64 MiB.                                    |
| `422`  | `invalid archive`                  | A checksum, an entry, the manifest, or a source document is wrong. |

`ucsctl` reports each as `administration API returned HTTP <status>: <body>`. A corrupt archive changes nothing: flipping one byte in a revision file is enough to get `422`, because every source carries its checksum in the manifest.

Once the restored server serves the data, switch your readers to it, or stop it and start the production server on that database.

## Respect the size limits

Three limits guard the database and the archive:

| Limit                    | Value  | Enforced by                                                   | Message                                                   |
| ------------------------ | ------ | ------------------------------------------------------------- | --------------------------------------------------------- |
| One source document      | 16 MiB | `ucsctl` before the upload, and the server on every write.    | `source exceeds 16 MiB`, status `413`.                    |
| One stored BSON document | 16 MiB | The storage layer, before it writes.                          | `configuration cannot be stored as BSON`, status `422`.   |
| One archive              | 64 MiB | The server on backup and on restore, and `ucsctl` on restore. | `namespace exceeds the archive size limit`, status `413`. |

An upload over the first limit never leaves your machine:

```console
$ bin/ucsctl upload big.yaml --if-match '"r6"'
ucsctl: source exceeds 16 MiB
```

Every source inside the limit round-trips through a backup. Should a larger source ever reach storage, the encoder refuses it up front with `archive.ErrSourceTooLarge`, because an archive could never read it back, and the decoder reports the same error by name instead of masking it as a checksum failure.

## When the commit outcome is unknown

A publication is one MongoDB transaction. When the driver loses the connection during the commit, it retries the commit on the same session with a pause between attempts, from 20 milliseconds up to 500 milliseconds, until the 5-second budget of the publication ends. If the outcome is still unconfirmed, the server answers `503` with this body:

```text
commit outcome unknown; re-read the head before retrying (revision 8 may be visible)
```

The revision in parentheses is the one the publication attempted. The transaction either committed or not, and the server doesn't know which. Find out before you publish again:

1. Read the current head, with `HEAD` on the application or with the versions listing.
2. If the head is at the attempted revision, the commit happened. Don't publish again.
3. If the head is still at the previous revision, the commit didn't happen. Publish again with the ETag of that revision.

A retry with the ETag you used the first time is safe in both cases: the precondition turns a repeated publication into a `412`. A restore can report the same outcome without a revision number; a repeated restore then answers `409` if the first one committed.

## Automate the backup

A backup needs no downtime, because it reads one consistent snapshot. Run it as often as your retention window allows you to lose, and keep the archives outside the database host:

```sh
bin/ucsctl backup --out "ucs-backup-$(date -u +%Y%m%dT%H%M%SZ).tar"
```

Check each archive with `tar -tvf` before you trust it, and rehearse the restore into an empty database from time to time.

## Next

- [Administer with ucsctl](administer-with-ucsctl.md): the source commands of the same binary.
- [Migrate storage](migrate-storage.md): what the `schema_version` marker in the database means.
- [Revisions](../explanation/revisions.md): retention, tombstones, and the publication transaction.
