# ADR 0004: Single daemon

## Status

Accepted.

## Date

Recorded 2026-12-29. The code decided before the record existed.

## Context

UCS has three runtime roles. A read server serves a zone. An agent runs next to each application that wants a file or a loopback endpoint. A storage maintenance tool converts and cleans the database, and runs by hand, once per upgrade.

Built as three programs, they would have shared almost everything: the MongoDB binding, the read policy, the read route, the logger, the credential checks, and the signal handling. Three programs would also have meant three version lines to keep in step, and three artifacts for an operator to ship into places where only one belongs, such as the host of a single application.

## Decision

One binary, `ucsd`, with three subcommands (`internal/server/server.go`):

| Subcommand | Role                                                                    |
| ---------- | ----------------------------------------------------------------------- |
| `server`   | The read server, with the administration routes its credentials enable. |
| `agent`    | The file agent, or the loopback listener, in front of a read server.    |
| `storage`  | `migrate` and `delete-scope`, against the database directly.            |

`cmd/ucsd/main.go` adds only process concerns: the signal context, the JSON logger, the `--version` line, and the exit code. `ucsctl` stays a second binary, because it runs on an operator's machine and talks to the server over HTTP, not to MongoDB.

The agent and the server serve the same read route from the same table: `internal/server` builds one handler for the read route and the probes, and the loopback agent serves it with a remote reader behind it.

## Consequences

What gets easier:

- One artifact, one version, one set of flags and one log format across the roles. `ucsd --version` answers for all three.
- The container image ships two binaries, `ucsd` and `ucsctl`, and nothing selects a role at build time. The role is a subcommand.
- A fix in the read route or the credential check reaches the server and the agent in one change, because both compile the same code.

What gets harder:

- A host that needs only the agent receives the binary that can also run a server and a migration. The credentials in the environment decide what a process can do, not the artifact, so a deployment must keep operator credentials off the hosts that run agents.
- `--version` and `--help` have to work both at the top level and per subcommand, which is why `ucsd --version` is accepted as the only argument.

## Related

[Architecture](../explanation/architecture.md) and [Run the agent](../how-to/run-agent.md).
