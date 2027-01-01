# Specifications

The specifications are the design inputs of the implementation. They stay in `specs/` at the repository root and are linked from here, not copied into the documentation. Every link opens the file on the `main` branch of the repository.

The files are records, not living documents. Each one carries a status block at the top and a _Current implementation_ note under every claim that the code contradicts, last verified on 2026-12-29. When a note and the original text disagree, the note describes what UCS does.

## 001 Unified configuration

| File                                                                                                                        | Contents                                                                                   | Status (2026-12-29)                                                                                                                                                                                                                                  |
| --------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| [Behavioral specification](https://github.com/brambrist/ucs/blob/main/specs/001-unified-config/spec.md)                     | The YAML model, inheritance, revision retention, and consistency.                          | Implemented, except the agent status endpoint. The capacity and placement numbers are targets.                                                                                                                                                       |
| [Storage and runtime design](https://github.com/brambrist/ucs/blob/main/specs/001-unified-config/design.md)                 | Publication, warm-up, reads and subscription, deployment, logging, timeouts, and failover. | Implemented with differences: the source bound is 16 MiB, the administration deadline is 5 s, startup makes one attempt, and metrics, a configurable log level, and an agent status are missing.                                                     |
| [Delivery and administration interfaces](https://github.com/brambrist/ucs/blob/main/specs/001-unified-config/interfaces.md) | The Go reader contract, the runtime read route, the administrative REST API, and the CLI.  | Implemented with differences: static tokens per role, exact grants, a rollback route, and more routes than the table lists. [`api/openapi.yaml`](https://github.com/brambrist/ucs/blob/main/api/openapi.yaml) is the source of truth for the routes. |
| [Implementation sequence](https://github.com/brambrist/ucs/blob/main/specs/001-unified-config/tasks.md)                     | The milestones and the evidence each one needs.                                            | Milestones 2 to 5 done; milestone 6 partly done: CI, the container recipe, and the documentation exist, telemetry and the load harness don't.                                                                                                        |
| [Release acceptance scenarios](https://github.com/brambrist/ucs/blob/main/specs/001-unified-config/acceptance.md)           | The correctness, failover, and load gates.                                                 | Each scenario maps to the tests that cover it. A8 and A9 aren't automated; A3, A4, A10, and A11 are partly automated.                                                                                                                                |

## Where the current documentation is

The specifications say what was asked for. These pages say what UCS does:

- [Architecture](../explanation/architecture.md), [Storage model](../explanation/storage-model.md), and [Read policy](../explanation/read-policy.md) for the design as implemented.
- [REST API](../reference/rest-api.md) for the routes, rendered from the OpenAPI contract.
- [Configuration](../reference/configuration.md) for every flag, variable, and limit.
- The [decisions](../adr/index.md) for the choices the specifications left open.
