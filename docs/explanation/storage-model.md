# Storage model

UCS keeps everything in one MongoDB database: five collections that hold the history, the current values, the scope tree, and one lock. This page describes each collection, the markers for setup and migration, and the lock that serializes every writer.

The names of collections and fields are part of the stored format. They don't change between releases.

## The five collections

```mermaid
erDiagram
    heads ||--o{ revisions : application
    heads ||--o{ config_fragments : application_id
    config_scopes ||--o{ config_fragments : scope_id
    config_scopes ||--o{ config_scopes : parent_id

    heads {
        string _id PK
        int number
        bool deleted
        bool is_deleted
    }
    revisions {
        objectid _id PK
        string application
        int number
        bool deleted
        bool is_deleted
        string actor
        string operation
        date createdat
        int rollbackfrom
        document source
    }
    config_fragments {
        string application_id
        string scope_id
        string fragment
        int revision
        any data
        any global
        bool has_global
        bool is_deleted
    }
    config_scopes {
        string _id PK
        string type
        string name
        string parent_id
        bool is_deleted
    }
    namespace {
        string _id PK
        int generation
        int version
        int schema_version
        int skipped
        date completed_at
    }
```

| Collection         | One document per                  | Holds                                                   |
| ------------------ | --------------------------------- | ------------------------------------------------------- |
| `heads`            | Application                       | The current revision number and the deletion state.     |
| `revisions`        | Revision                          | The immutable history: author, operation, time, source. |
| `config_fragments` | Application, scope, and parameter | The current values, materialized for reads.             |
| `config_scopes`    | Zone or host                      | The scope tree, shared by every application.            |
| `namespace`        | The lock and two version markers  | The markers record setup and migration separately.      |

`ucsctl schema apply` creates the five collections and their indexes using the schema administrator account. The server checks the version with its data account before warming the cache.

## Heads

`heads` has one document per application, keyed by the application name:

```javascript
{ _id: "checkout", number: 7, deleted: false, is_deleted: false }
```

`number` is the current revision. `deleted` is `true` while the current revision is a tombstone. `is_deleted` carries the same value, under the name an earlier release wrote. The head stays after deletion, so revision numbers are never reused.

## Revisions

`revisions` has one document per revision, with a unique index on `application` and `number`:

```javascript
{
  _id: ObjectId("..."), application: "checkout", number: 7,
  deleted: false, is_deleted: false,
  actor: "operator", operation: "create", createdat: ISODate("..."),
  rollbackfrom: 0, source: { apiVersion: "ucs/v1", application: "checkout", schema: { ... }, overrides: { ... } }
}
```

| Field          | Contents                                                                            |
| -------------- | ----------------------------------------------------------------------------------- |
| `application`  | The application name.                                                               |
| `number`       | The revision number, from 1.                                                        |
| `deleted`      | `true` for a tombstone. A tombstone has no `source`.                                |
| `is_deleted`   | `true` once retention pruned the revision. The document keeps every other field.    |
| `actor`        | The author recorded at publication: the `--admin-actor` of the server.              |
| `operation`    | `create`, `update`, `delete`, or `rollback`.                                        |
| `createdat`    | The time of the publication, in UTC.                                                |
| `rollbackfrom` | The target revision of a rollback, and `0` otherwise.                               |
| `source`       | The source document as a native BSON mapping. A legacy revision has `yaml` instead. |

Two flags mark a removed revision, and they mean different things. `deleted` marks a tombstone, which is a deliberate publication. `is_deleted` marks a pruned revision, which is history that fell out of the retention window. Both are excluded from the history listing and from backups.

## Fragments

`config_fragments` holds the current values of every application, so that a read never parses YAML. A unique index covers `application_id`, `scope_id`, and `fragment`:

```javascript
{ application_id: "checkout", scope_id: "legacy/zone/dc1", fragment: "http", revision: 7,
  data: { timeoutMs: 750, retries: 3 }, global: null, has_global: false, is_deleted: false }
```

| Field            | Contents                                                                          |
| ---------------- | --------------------------------------------------------------------------------- |
| `application_id` | The application.                                                                  |
| `scope_id`       | The scope the value belongs to. `default` is the application itself.              |
| `fragment`       | The name of a top-level key of the schema.                                        |
| `revision`       | The revision that last wrote the fragment.                                        |
| `data`           | The value at this scope: the schema default for `default`, an override otherwise. |
| `global`         | The global override of the key, on the `default` scope only.                      |
| `has_global`     | Whether a global override exists.                                                 |
| `is_deleted`     | `true` after a later revision dropped the value. The document stays in place.     |

One publication rewrites the fragments whose values changed and retires the ones that disappeared. [ADR 0002](../adr/0002-fragment-storage.md) records why UCS keeps this collection.

## Scopes

`config_scopes` is one tree of every zone and host that any application declares. Scopes are shared: `dc1` is one document, however many applications override values in it. That sharing is what makes `delete-scope` a namespace-wide operation.

| Field        | Contents                                                             |
| ------------ | -------------------------------------------------------------------- |
| `_id`        | The path from the root, for example `dc/east/zone/dev/server/srv-1`. |
| `type`       | `default`, `dc`, `zone`, or `server`.                                |
| `name`       | The zone, host, or DC name.                                          |
| `parent_id`  | The `_id` of the scope above, empty for the root.                    |
| `is_deleted` | `true` after `ucsd storage delete-scope`. Nothing sets it back.      |

Two trees hang from the root. The application-level zones, the ones a selector without `dc` reads, live under a locality named `legacy`: `legacy/zone/dc1` and `legacy/zone/dc1/server/worker-01`. The DC-qualified scopes live under their DC: `dc/east/zone/dev`. [Migrate storage](../how-to/migrate-storage.md#know-what-a-scope-is) lists every form.

## The namespace collection

`namespace` holds three kinds of document.

The first is the publication lock, `_id` `application-publication`. Every write transaction updates it once and increments its `generation`, which makes all writers conflict on one document. The lock serializes four write paths:

- A publication, which rewrites fragments.
- A restore, which must not race a create into an empty namespace.
- A scope deletion, which must not race the fragments that would use the scope.
- The conversion of a legacy revision, which writes fragments as well.

The setup marker, `_id` `schema`, records the required storage version. A fresh database has this marker after setup, even when it has no legacy revisions.

```js
{ _id: "schema", version: 2 }
```

The migration marker has `_id` `schema_version`:

```javascript
{ _id: "schema_version", schema_version: 2, skipped: 0, completed_at: ISODate("...") }
```

`ucsd storage migrate` upserts it at the end of a run. `schema_version` is `2` for the current format, in which revisions hold a native BSON source and fragments. `skipped` counts the legacy revisions the run couldn't convert. [Migrate storage](../how-to/migrate-storage.md) shows how to read it.

## Indexes

Two unique indexes guard the model:

| Collection         | Index                                                   | What it prevents                     |
| ------------------ | ------------------------------------------------------- | ------------------------------------ |
| `revisions`        | `{application: 1, number: 1}`, unique                   | Two revisions with one number.       |
| `config_fragments` | `{application_id: 1, scope_id: 1, fragment: 1}`, unique | Two values for one key at one scope. |

## What a restore writes

A restore publishes a whole namespace in one transaction, under the namespace lock, and only into a namespace with no head and no revision. It writes in an order that keeps readers consistent: the revisions first, then the fragments of the current revisions, then the heads. A reader that sees a head therefore finds its revision and its fragments already in place.

Scopes are rebuilt by the restore as it writes the fragments, and pruned revisions don't travel in an archive. A restored namespace starts with its history inside the retention window, and nothing older.
