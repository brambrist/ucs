# ucsctl

`ucsctl` connects to MongoDB for schema commands and to the UCS administration API for source and archive commands. It publishes and downloads the source of an application, and backs up or restores a whole namespace. Five commands:

- `ucsctl schema apply|check [--database NAME]` connects directly to MongoDB with `UCS_SCHEMA_MONGO_URI`.
- `ucsctl upload FILE (--create | --if-match '"r12"')`
- `ucsctl download APP [--revision N] [--out FILE]`
- `ucsctl backup [--out FILE]`
- `ucsctl restore --from FILE`

The commands are implemented in [`internal/cli`](../../internal/cli); [`main.go`](main.go) only sets up signals and the exit code. Build it from the repository root with `make build`, which writes `bin/ucsctl`.

For command settings, use `--config PATH` or a local `.ucsctl.yaml`. Set `admin-url` in YAML or use `UCS_ADMIN_URL` for HTTP operations. Keep tokens and MongoDB URIs in the environment. See [configuration](../../docs/reference/configuration.md).

## Help and version

```sh
bin/ucsctl --help
bin/ucsctl schema --help
bin/ucsctl upload --help
bin/ucsctl download --help
bin/ucsctl backup --help
bin/ucsctl restore --help
bin/ucsctl --version
```

`--version` must be the only argument. It prints one line, `ucsctl <version> (commit <commit>, built <date>)`, with the values `make build` stamped in.

## Output

Data goes to stdout and diagnostics to stderr, so a download can be piped. The startup banner and warnings are plain text. The result or failure line starts with `ucsctl:`. An upload reports its result on stderr after the startup banner:

```console
$ bin/ucsctl upload testdata/checkout.yaml --create
ucsctl: uploaded checkout at "r1"
```

## Documentation

The documentation lives in `docs/`, not in this file:

- [ucsctl reference](../../docs/reference/cli/ucsctl.md): every command and flag, generated from the help text.
- [Configuration](../../docs/reference/configuration.md): `UCS_ADMIN_URL`, the operation credentials, and every flag.
- [Administer with ucsctl](../../docs/how-to/administer-with-ucsctl.md): create, download, replace with an ETag, history, rollback, and override edits.
- [Back up and restore a namespace](../../docs/how-to/backup-restore.md): `backup` and `restore`, the archive layout, and the size limits.
- [REST API](../../docs/reference/rest-api.md): the API the client talks to.
