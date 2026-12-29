# Specifications

The specifications are the design inputs of the implementation. They stay in `specs/` at the repository root and are linked from here, not copied into the documentation. Every link opens the file on the `main` branch of the repository.

## 001 Unified configuration

- [Behavioral specification](https://github.com/brambrist/ucs/blob/main/specs/001-unified-config/spec.md): the YAML model, inheritance, revision retention and consistency.
- [Storage and runtime design](https://github.com/brambrist/ucs/blob/main/specs/001-unified-config/design.md): publication, warmup, reads and subscription, deployment, logging, timeouts and failover.
- [Delivery and administration interfaces](https://github.com/brambrist/ucs/blob/main/specs/001-unified-config/interfaces.md): the Go reader contract, the runtime read route, the administrative REST API and the CLI.
- [Implementation sequence](https://github.com/brambrist/ucs/blob/main/specs/001-unified-config/tasks.md): the milestones and the evidence each one needs.
- [Release acceptance scenarios](https://github.com/brambrist/ucs/blob/main/specs/001-unified-config/acceptance.md): the correctness, failover and load gates.
