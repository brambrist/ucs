# ucsctl

Prepare a new or existing MongoDB database with `bin/ucsctl schema apply --database ucs`.
Run `bin/ucsctl schema check --database ucs` to verify its storage version.
These commands connect directly to MongoDB using `UCS_SCHEMA_MONGO_URI`.

Use `--config PATH`, `./.ucsctl.yaml` or `~/.config/ucsctl.yaml` in that
order. [Example](../../deploy/ucsctl.yaml.example). Flags override the file.
For HTTP commands, `--admin-url` or `admin-url` in YAML overrides
`UCS_ADMIN_URL`. Schema operations accept the same file and use its database and pool
settings. Supply tokens and the schema URI through the environment.

For testing only, `--admin-tls-skip-verify` skips administrative HTTPS
certificate verification. `--mongo-tls-skip-verify` enables MongoDB TLS
with verification skipped for schema commands. Both default to false and
emit a warning when enabled.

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
