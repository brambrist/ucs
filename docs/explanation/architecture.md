# Architecture

UCS keeps every application's configuration in one MongoDB database, and delivers the resolved values to applications through three paths. This page shows the parts, how a value travels from a published document to an application, and where each responsibility lives in the code.

## The parts

```mermaid
flowchart LR
    op[Operator] -->|ucsctl| api[Administration API]
    api --> repo[Revision repository]
    repo --> db[(MongoDB replica set)]
    srv[ucsd server] -->|change stream| db
    emb[Embedded reader] -->|change stream| db
    srv -->|HTTP| rem[Remote reader]
    rem --> agent[ucsd agent]
    agent -->|atomic rename| file[config.yaml]
    app[Application] --> file
    app -->|in process| emb
```

Two binaries carry the system. `ucsd` runs the read server, the agent, and the storage maintenance. `ucsctl` uses the administration API for source and archive commands. Its schema commands connect directly to MongoDB with the schema administrator account. The administration API isn't a separate process: it's a set of routes that `ucsd server` registers when you give it the operator credentials.

## Three delivery modes

An application gets its configuration in one of three ways. All three resolve the same document with the same rules, so they agree on the values:

| Mode              | Who uses it                                                   | Path to the data                                             |
| ----------------- | ------------------------------------------------------------- | ------------------------------------------------------------ |
| Embedded reader   | A Go application with MongoDB access.                         | In process: a warm cache fed by MongoDB and a change stream. |
| Server read route | Any HTTP client with a read credential.                       | `GET /v1/config/{application}` on `ucsd server`.             |
| Agent             | An application that reads a file or prefers HTTP on its host. | `ucsd agent` polls the read route and publishes a file.      |

A fourth reader, the remote reader, is the HTTP client behind the server read route's consumers: the agent uses it, and a Go application can use it directly. [Embed the Go reader](../how-to/embed-reader.md) compares the two Go readers.

## The read path

A server or an embedded reader keeps resolved snapshots in an LRU cache, bounded by entries and by bytes. The cache is the reason a read is cheap: a hit returns a copy of bytes the process already holds.

```mermaid
flowchart TD
    req[Read request] --> auth{Credential and selector admitted}
    auth -->|no| err[401, 403, or 400]
    auth -->|yes| cache{Entry fresh}
    cache -->|yes| hit[Return the snapshot]
    cache -->|no| load[Load from MongoDB under the read policy]
    load --> put[Store in the cache]
    put --> hit
    db[(heads)] -.->|change stream event| inv[Drop every entry of the application]
    inv --> cache
```

Three mechanisms keep the cache honest:

- **Invalidation.** One change stream on the `heads` collection reports every publication. An event drops every cached entry of that application, so the next read loads the new revision.
- **Expiry.** An entry stays fresh for 30 seconds after its load, and the entries of a warm-up expire between 30 and 60 seconds after it, staggered by selector. Without an event, a read after that loads again, which bounds the staleness of a reader whose stream went silent.
- **Coalescing.** Two concurrent misses on one selector share one load.

## The publication path

A publication is one MongoDB transaction, so a reader sees either the old revision or the new one, never a mix:

```mermaid
sequenceDiagram
    actor Op as Operator
    participant API as Administration API
    participant Repo as Revision repository
    participant DB as MongoDB
    participant R as Servers and readers
    Op->>API: PUT source with If-Match
    API->>API: Check the precondition, validate the source
    API->>Repo: Publish mutation
    Repo->>DB: Transaction: read head, compare expected revision
    Repo->>DB: Insert revision, advance head, prune old revisions
    Repo->>DB: Replace configuration fragments, take the namespace lock
    Repo->>DB: Commit with majority write concern
    DB-->>Repo: Confirmed commit, or error
    Repo-->>API: New revision number
    API-->>Op: 204 with the new ETag
    DB-->>R: Change stream event on heads
```

Validation runs before the transaction opens, so an invalid document costs no transaction at all. Inside the transaction, the repository compares the head with the revision the client saw, inserts the next revision, advances the head, prunes revisions outside the retention window, and rewrites the fragments that hold the current values. [Revisions](revisions.md) follows the path in detail.

## One change stream per reader

Every server and every embedded reader opens exactly one change stream, on `heads`, and one goroutine to consume it. That's a deliberate economy: a change stream is a server-side cursor with a resume token, and a reader that opens many of them pays for each. The stream is also what makes the reader ready: `OpenServer` returns only after the stream is open and the cache is warm, and it reports the reader not ready again when the stream breaks.

## Why fragments

Current reads never parse YAML. A publication materializes every current value into the `config_fragments` collection, one document per application, scope, and parameter, and a read reconstructs the source from them. The YAML stays in the revision for history and for downloads. [ADR 0002](../adr/0002-fragment-storage.md) records the decision, and [Storage model](storage-model.md) shows the collections.

## Where the code lives

| Package                        | Responsibility                                                                |
| ------------------------------ | ----------------------------------------------------------------------------- |
| `ucs` (module root)            | The public contract: `Reader`, `Selector`, `Snapshot`, and the read policy.   |
| `source`                       | Parses and validates a source document, resolves a selector, edits overrides. |
| `embedded`                     | The MongoDB-backed reader with the live cache and the change stream.          |
| `remote`                       | The HTTP reader of the read route.                                            |
| `internal/server`              | The `ucsd` commands: server, agent, storage, and the read route.              |
| `internal/admin`               | The administration routes, credentials, and grants.                           |
| `internal/cli`                 | The `ucsctl` commands and the administration client.                          |
| `internal/agent`               | The file agent: polling, the lock, and atomic replacement.                    |
| `internal/store`, `.../driver` | The revision repository and its MongoDB binding.                              |
| `internal/archive`             | The tar archive format of backups.                                            |
| `internal/cache`               | The LRU cache and the warm-up staging.                                        |
| `internal/resolver`            | The overlay of defaults and overrides.                                        |

The public packages are the ones an application imports. Everything under `internal/` belongs to the two binaries.

## Decisions behind the shape

Four records explain the choices you notice in this page:

- [ADR 0001](../adr/0001-bearer-tokens.md): static bearer tokens per role, instead of an identity provider.
- [ADR 0002](../adr/0002-fragment-storage.md): fragments per scope, instead of whole documents per selector.
- [ADR 0003](../adr/0003-tar-archive.md): a USTAR tar with per-entry checksums for backups, with no on-disk extraction.
- [ADR 0004](../adr/0004-single-daemon.md): one binary with `server`, `agent`, and `storage` subcommands.
