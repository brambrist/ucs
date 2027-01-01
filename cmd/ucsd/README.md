# ucsd

`ucsd` is the UCS daemon. One binary, three subcommands:

- `ucsd server` serves resolved configuration over HTTP and, when its credentials are set, the administration API.
- `ucsd agent` keeps a YAML file in step with one selector, or serves the read route on the host's loopback interface.
- `ucsd storage` maintains MongoDB storage with `schema apply`, `schema check`, `migrate` and `delete-scope`.

The commands are implemented in [`internal/server`](../../internal/server); [`main.go`](main.go) only sets up signals, the logger, the exit code, and `--version`. Build it from the repository root with `make build`, which writes `bin/ucsd`.

Before server startup, run `ucsd storage schema apply` with `UCS_SCHEMA_MONGO_URI`. The server uses `UCS_MONGO_URI` to check the version and access data. Use `--config PATH` for non-secret settings. See [configuration](../../docs/reference/configuration.md).

The server and agent read `.ucsd.yaml` and `.ucs-agent.yaml` respectively. For test endpoints, `--mongo-tls-skip-verify` and `--upstream-tls-skip-verify` disable verification for their respective clients and log a warning.

## Help and version

```sh
bin/ucsd --help
bin/ucsd server --help
bin/ucsd agent --help
bin/ucsd storage --help
bin/ucsd --version
```

`--version` must be the only argument. It prints one line, `ucsd <version> (commit <commit>, built <date>)`, with the values `make build` stamped in.

## Documentation

The documentation lives in `docs/`, not in this file:

- [ucsd reference](../../docs/reference/cli/ucsd.md): every command and flag, generated from the help text.
- [Configuration](../../docs/reference/configuration.md): every environment variable, flag, and limit.
- [Run the read server](../../docs/how-to/run-server.md): startup, TLS, probes, shutdown, and the startup errors.
- [Run the agent](../../docs/how-to/run-agent.md): file mode and loopback mode.
- [Migrate storage](../../docs/how-to/migrate-storage.md): `migrate` and `delete-scope`.
- [Scope read tokens to selectors](../../docs/how-to/scope-read-tokens.md): the read credentials and the grants file.
- [Debug a UCS deployment](../../docs/how-to/debug.md): the log events, the database queries, and Delve.
