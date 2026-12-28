# ucsctl

The commands are implemented in [`internal/cli`](../../internal/cli); `main.go` only sets up signals, the logger and the exit code.

Build from the repository root with `make bin/ucsctl`. Set `UCS_ADMIN_URL`
to the UCS server base URL and `UCS_ADMIN_TOKEN` to a full-source operator
credential. The client accepts HTTPS and numeric loopback HTTP.

```sh
bin/ucsctl upload checkout.yaml --create
bin/ucsctl upload checkout.yaml --if-match '"r12"'
bin/ucsctl download checkout
bin/ucsctl download checkout --out current.yaml
bin/ucsctl download checkout --revision 10 --out previous.yaml
```

Upload sends the full YAML source. Create requires a missing application.
Conditional replacement requires the current ETag. Upload and download report
the returned ETag as JSON on stderr. Download renders the stored source as
YAML and writes it to stdout by default or atomically replaces the requested
output file. Comments, formatting, and key order may change after storage.

## Archive recovery

Set `UCS_BACKUP_TOKEN` to export the server's MongoDB namespace and
`UCS_RESTORE_TOKEN` to restore to a server configured for an empty namespace.
Both commands use `UCS_ADMIN_URL`.

```sh
bin/ucsctl backup --out ucs-backup.tar
bin/ucsctl restore --from ucs-backup.tar
```

Backup streams tar bytes to stdout when `--out` is omitted. Restore validates
the versioned manifest, checksums, and source documents before committing.
The archive preserves retained revisions, tombstones, actors, and timestamps.
The maximum archive size is 64 MiB.
