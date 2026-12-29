# Configuration

This page lists every environment variable, every flag, and every limit that a UCS process takes. The values come from the `--help` output of the binaries at commit `9d75910`. The generated pages [ucsd](cli/ucsd.md) and [ucsctl](cli/ucsctl.md) hold the verbatim help text.

## Environment variables

| Variable             | Read by                                           | Required when                                  | Contents                                                                            |
| -------------------- | ------------------------------------------------- | ---------------------------------------------- | ----------------------------------------------------------------------------------- |
| `UCS_MONGO_URI`      | `ucsd server`, `ucsd storage`                     | Always.                                        | The MongoDB connection string. It must name a replica set.                          |
| `UCS_READ_ALL_TOKEN` | `ucsd server`                                     | When no scoped read credential is configured.  | The bearer token that admits every selector.                                        |
| `UCS_READ_TOKEN`     | `ucsd server`, `ucsd agent`                       | For a scoped server, and always for the agent. | The bearer token that admits the configured selectors.                              |
| `UCS_ADMIN_TOKEN`    | `ucsd server`, `ucsctl upload`, `ucsctl download` | To publish or download source.                 | The source administrator's bearer token.                                            |
| `UCS_BACKUP_TOKEN`   | `ucsd server`, `ucsctl backup`                    | To back up.                                    | The backup operator's bearer token.                                                 |
| `UCS_RESTORE_TOKEN`  | `ucsd server`, `ucsctl restore`                   | To restore.                                    | The restore operator's bearer token.                                                |
| `UCS_ADMIN_URL`      | Every `ucsctl` command                            | Always.                                        | The base URL of the server: `https://`, or `http://` on a numeric loopback address. |

Three rules hold for the tokens on one server: a token can't contain whitespace, the credentials that are set must all differ, and `UCS_READ_ALL_TOKEN` can't be combined with `UCS_READ_TOKEN` or with a selector flag.

Two more variables belong to the test suite, not to the binaries: `UCS_TEST_MONGO_URI` and `UCS_TEST_MONGO_FAILPOINTS`. [test/README.md](https://github.com/brambrist/ucs/blob/main/test/README.md) in the repository documents them.

## Help and version

Both binaries answer `--help` with their usage on stdout and exit code `0`. Each command of `ucsd` has its own help, and `ucsctl` prints the flag descriptions of one command after the general usage:

```sh
ucsd --help
ucsd server --help
ucsd agent --help
ucsd storage --help
ucsctl --help
ucsctl upload --help
```

`--version` must be the only argument. It prints one line to stdout and exits with `0`:

```console
$ ucsd --version
ucsd 9d75910 (commit 9d75910, built 2026-12-29T10:35:51Z)
$ ucsctl --version
ucsctl 9d75910 (commit 9d75910, built 2026-12-29T10:35:51Z)
```

The version is `git describe --tags --always --dirty` at build time, and the commit and the build time are stamped by `make build`. A binary built with `go run` or `go build` reports `dev`, `unknown`, and `unknown`. A tree with uncommitted changes adds `-dirty` to the version.

## ucsd server

```text
Usage of ucsd server:

  ucsd server [flags]
```

| Flag                      | Type       | Default          | Contents                                                                                        |
| ------------------------- | ---------- | ---------------- | ----------------------------------------------------------------------------------------------- |
| `--listen`                | `string`   | `127.0.0.1:8080` | The HTTP listen address. Any address needs TLS, except a numeric loopback one.                  |
| `--database`              | `string`   | `ucs`            | The MongoDB database.                                                                           |
| `--tls-cert`              | `string`   | none             | The TLS certificate file. Required together with `--tls-key`.                                   |
| `--tls-key`               | `string`   | none             | The TLS key file. Required together with `--tls-cert`.                                          |
| `--application`           | `string`   | none             | The application `UCS_READ_TOKEN` admits.                                                        |
| `--dc`                    | `string`   | none             | The DC that selector is limited to.                                                             |
| `--zone`                  | `string`   | none             | The zone that selector is limited to.                                                           |
| `--host`                  | `string`   | none             | The host that selector is limited to. It requires `--zone`.                                     |
| `--read-selectors`        | `string`   | none             | A JSON file with the exact selectors `UCS_READ_TOKEN` admits. It excludes the four flags above. |
| `--read-timeout`          | `duration` | `2s`             | The total deadline of one read. Must be positive.                                               |
| `--read-attempt-timeout`  | `duration` | `600ms`          | The deadline of one attempt. Must be positive and not above `--read-timeout`.                   |
| `--read-max-attempts`     | `int`      | `3`              | The attempts one read may make. At least `1`.                                                   |
| `--retention`             | `int`      | `20`             | The revisions retained per application. At least `1`.                                           |
| `--admin-application`     | `string`   | none             | The application the source operator administers. Needs `UCS_ADMIN_TOKEN` and `--admin-actor`.   |
| `--admin-actor`           | `string`   | none             | The author recorded in every revision the operator publishes. Needs `--admin-application`.      |
| `--admin-override-grants` | `string`   | none             | A JSON file with the override grants of the operator. Without it, the operator has full access. |

The command takes no positional arguments. A zero `--read-*` flag selects the default.

## ucsd agent

```text
Usage of ucsd agent:

  ucsd agent [flags] --listen ADDRESS
  ucsd agent [flags] --output FILE --application NAME [--dc DC] [--zone ZONE] [--host HOST]
```

| Flag                     | Type       | Default          | Contents                                                                                       |
| ------------------------ | ---------- | ---------------- | ---------------------------------------------------------------------------------------------- |
| `--upstream`             | `string`   | none             | The URL of the read service: `https://`, or `http://` on a numeric loopback address. Required. |
| `--listen`               | `string`   | `127.0.0.1:8080` | The listen address of loopback mode. It must be a numeric loopback address.                    |
| `--output`               | `string`   | none             | The YAML file of file mode. Its directory must exist.                                          |
| `--application`          | `string`   | none             | The application of file mode.                                                                  |
| `--dc`                   | `string`   | none             | The DC of file mode.                                                                           |
| `--zone`                 | `string`   | none             | The zone of file mode.                                                                         |
| `--host`                 | `string`   | none             | The host of file mode. It requires `--zone`.                                                   |
| `--read-timeout`         | `duration` | `2s`             | As for `ucsd server`. Each fetch of the agent is one read.                                     |
| `--read-attempt-timeout` | `duration` | `600ms`          | As for `ucsd server`.                                                                          |
| `--read-max-attempts`    | `int`      | `3`              | As for `ucsd server`.                                                                          |

Exactly one of `--listen` and `--output` selects the mode, and the four selector flags belong to file mode only. The agent takes its credential from `UCS_READ_TOKEN`.

## ucsd storage

```text
Usage of ucsd storage:

  ucsd storage [flags] migrate
  ucsd storage [flags] delete-scope SCOPE_ID
```

| Flag         | Type     | Default | Contents              |
| ------------ | -------- | ------- | --------------------- |
| `--database` | `string` | `ucs`   | The MongoDB database. |

`migrate` takes no operand. `delete-scope` takes exactly one, the `_id` of a scope in `config_scopes`.

## ucsctl upload

```text
Usage of upload:
  -create
      create a missing application
  -if-match string
      expected source revision ETag
```

| Flag         | Type     | Contents                                                        |
| ------------ | -------- | --------------------------------------------------------------- |
| `--create`   | `bool`   | Create the application. It must not exist, or must be deleted.  |
| `--if-match` | `string` | The ETag of the current head, quotes included, as in `'"r12"'`. |

Exactly one of the two is required. `FILE` is a path, or `-` for stdin.

## ucsctl download

| Flag         | Type     | Default | Contents                                                                |
| ------------ | -------- | ------- | ----------------------------------------------------------------------- |
| `--out`      | `string` | `-`     | The destination file, or `-` for stdout. A file is replaced atomically. |
| `--revision` | `int`    | none    | A retained revision number, positive. Without it, the current source.   |

`APP` is the application name.

## ucsctl backup

| Flag    | Type     | Default | Contents                             |
| ------- | -------- | ------- | ------------------------------------ |
| `--out` | `string` | `-`     | The archive file, or `-` for stdout. |

## ucsctl restore

| Flag     | Type     | Default | Contents                                      |
| -------- | -------- | ------- | --------------------------------------------- |
| `--from` | `string` | none    | The archive file, or `-` for stdin. Required. |

## Exit codes and streams

| Binary   | Exit `0`                             | Exit `1`       | stdout                       | stderr                                 |
| -------- | ------------------------------------ | -------------- | ---------------------------- | -------------------------------------- |
| `ucsd`   | Help, version, a clean shutdown.     | Every error.   | Help and the version.        | JSON logs and one `ucsd stopped` line. |
| `ucsctl` | A successful command, help, version. | Every failure. | Data, help, and the version. | Plain-text diagnostics and results.    |

## Durations

The `duration` flags take Go's duration syntax: a number with a unit such as `500ms`, `2s`, `1m30s`.

## Limits and timeouts

None of these has a flag. Each is a constant in the code, listed here so that you can reason about a deployment.

| Setting                                   | Value                                                       | Where it lives                           |
| ----------------------------------------- | ----------------------------------------------------------- | ---------------------------------------- |
| Read policy                               | 2 s total, 600 ms per attempt, 3 attempts                   | Flags above, and `ucs.DefaultReadPolicy` |
| Pause between two attempts                | 20 ms, doubling, at most 200 ms, full jitter                | `ucs` package                            |
| Server cache                              | 4096 entries, 64 MiB of YAML, 30 s of freshness             | `embedded.Options`, `cache.EntryTTL`     |
| Warm-up of a server or a reader           | 30 s                                                        | `embedded.Options.StartupTimeout`        |
| Subscription reconnect                    | 100 ms, doubling, at most 5 s                               | `embedded` package                       |
| Agent poll                                | 1 s                                                         | `internal/agent`                         |
| HTTP server timeouts                      | 5 s headers, 10 s read, read timeout + 5 s write, 60 s idle | `internal/server`                        |
| Administration write request              | 1 min                                                       | `internal/admin`                         |
| One publication, read, or history listing | 5 s                                                         | `internal/server`, `publishTimeout`      |
| Commit retry of an unknown outcome        | 20 ms, doubling, at most 500 ms                             | `internal/store/driver`                  |
| Storage setup at startup                  | 10 s                                                        | `internal/server`                        |
| Shutdown and client disconnect            | 5 s each                                                    | `internal/server`                        |
| Legacy migration, one revision            | 30 s                                                        | `internal/store/driver`                  |
| `delete-scope`                            | 5 s                                                         | `internal/server`                        |
| `ucsctl` request, source operations       | 15 s                                                        | `internal/cli`                           |
| `ucsctl` request, archive operations      | 1 min                                                       | `internal/cli`                           |
| One source document                       | 16 MiB                                                      | `source.MaxSourceBytes`                  |
| One stored BSON document                  | 16 MiB                                                      | `internal/store/driver`                  |
| One namespace archive                     | 64 MiB                                                      | `store.MaxArchiveBytes`                  |
| One resolved document over HTTP           | 8 MiB                                                       | `remote` package                         |
| YAML held by the ETag memo of a server    | 16 MiB                                                      | `internal/server`                        |
| Validation text returned to a client      | 512 bytes                                                   | `internal/admin`                         |
| Error excerpt in a `ucsctl` message       | 200 bytes                                                   | `internal/cli`                           |

## Log output

`ucsd` logs JSON lines on stderr with `log/slog`. Every line has `time`, `level`, `msg`, and `component`, which is `ucsd`. The minimum level is `INFO`, and nothing changes it: there's no flag and no variable.

`ucsctl` doesn't log. It writes one plain-text line per result or failure to stderr, prefixed with `ucsctl:`.
