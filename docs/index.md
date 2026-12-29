# UCS documentation

UCS is the Unified Configuration Service. Every application owns one versioned YAML source document, and a reader selects the effective values by application, DC, zone, and host. Go applications embed the reader. Everything else reads the same resolved values through the loopback REST API or through a file that the agent replaces atomically.

The pages are grouped by the kind of question they answer.

| Section                                          | Question it answers                              | Start with                                    |
| ------------------------------------------------ | ------------------------------------------------ | --------------------------------------------- |
| [Getting started](getting-started/quickstart.md) | How do I run UCS for the first time?             | [Quickstart](getting-started/quickstart.md)   |
| How-to guides                                    | How do I accomplish a specific task?             | [Run the read server](how-to/run-server.md)   |
| Reference                                        | What exactly is the interface?                   | [REST API](reference/rest-api.md)             |
| Explanation                                      | Why is UCS built this way?                       | [Architecture](explanation/architecture.md)   |
| Decisions                                        | Which alternatives were considered and rejected? | [Architecture decision records](adr/index.md) |
| Specifications                                   | What did the specification ask for?              | [Specification index](specs/index.md)         |

## The two binaries

`ucsd` runs the read server, the agent and the administration API. `ucsctl` is the command-line client of the administration API. Their reference pages are [ucsd](reference/cli/ucsd.md) and [ucsctl](reference/cli/ucsctl.md).

## Status

Most pages are placeholders while the documentation is being written. The [repository README](https://github.com/brambrist/ucs#readme) already covers running the server, the agent and the CLI from the checkout.
