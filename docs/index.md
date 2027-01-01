# UCS documentation

UCS is the Unified Configuration Service. Every application owns one versioned YAML source document, and a reader selects the effective values by application, DC, zone, and host. Go applications embed the reader in process. Everything else reads the same resolved values over HTTP, or from a file that the agent replaces atomically.

The pages are grouped by the kind of question they answer.

| Section                                          | Question it answers                              | Start with                                    |
| ------------------------------------------------ | ------------------------------------------------ | --------------------------------------------- |
| [Getting started](getting-started/quickstart.md) | How do I run UCS for the first time?             | [Quickstart](getting-started/quickstart.md)   |
| How-to guides                                    | How do I accomplish a specific task?             | [Run the read server](how-to/run-server.md)   |
| Reference                                        | What exactly is the interface?                   | [REST API](reference/rest-api.md)             |
| Explanation                                      | Why is UCS built this way?                       | [Architecture](explanation/architecture.md)   |
| [Decisions](adr/index.md)                        | Which alternatives were considered and rejected? | [Architecture decision records](adr/index.md) |
| [Specifications](specs/index.md)                 | What did the specification ask for?              | [Specification index](specs/index.md)         |

## Who these pages are for

| If you are                             | Read these pages                                                                                                                                                                                          |
| -------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| A Go developer who reads configuration | [Quickstart](getting-started/quickstart.md), [Embed the Go reader](how-to/embed-reader.md), [Go API](reference/go-api.md), [Resolution](explanation/resolution.md)                                        |
| An operator who runs UCS               | [Run the read server](how-to/run-server.md), [Run the agent](how-to/run-agent.md), [Back up and restore](how-to/backup-restore.md), [Configuration](reference/configuration.md), [Debug](how-to/debug.md) |
| A team that owns configuration         | [Quickstart](getting-started/quickstart.md), [Source schema](reference/source-schema.md), [Administer with ucsctl](how-to/administer-with-ucsctl.md), [Resolution](explanation/resolution.md)             |
| A contributor to UCS                   | [Architecture](explanation/architecture.md), the [decisions](adr/index.md), [Debug](how-to/debug.md), and `CONTRIBUTING.md` in the repository                                                             |

## The two binaries

`ucsd` runs the read server, the agent, and the storage maintenance, and serves the administration API. `ucsctl` is the command-line client of the administration API. The generated reference pages [ucsd](reference/cli/ucsd.md) and [ucsctl](reference/cli/ucsctl.md) hold their help text.

## Contents

### Getting started

- [Quickstart](getting-started/quickstart.md): a server, one published application, and three reads, in five minutes.

### How-to guides

- [Run the read server](how-to/run-server.md)
- [Scope read tokens to selectors](how-to/scope-read-tokens.md)
- [Run the agent](how-to/run-agent.md)
- [Administer with ucsctl](how-to/administer-with-ucsctl.md)
- [Back up and restore a namespace](how-to/backup-restore.md)
- [Migrate storage](how-to/migrate-storage.md)
- [Embed the Go reader](how-to/embed-reader.md)
- [Debug a UCS deployment](how-to/debug.md)

### Reference

- [REST API](reference/rest-api.md), rendered from `api/openapi.yaml`
- [ucsd](reference/cli/ucsd.md) and [ucsctl](reference/cli/ucsctl.md), generated from the help text
- [Go API](reference/go-api.md)
- [Source schema](reference/source-schema.md)
- [Configuration](reference/configuration.md)

### Explanation

- [Architecture](explanation/architecture.md)
- [Resolution](explanation/resolution.md)
- [Revisions](explanation/revisions.md)
- [Read policy](explanation/read-policy.md)
- [Storage model](explanation/storage-model.md)

### Decisions

- [Architecture decision records](adr/index.md), with the [template](adr/template.md) and four records.
