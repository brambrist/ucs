# Migrate storage

`ucsd storage` maintains the MongoDB database outside the request path. Its `migrate` command converts revisions that an earlier UCS format stored, and its `delete-scope` command retires a zone or host that no application uses any more. This guide shows when to run each one and what to check afterwards.

All storage commands take `--database`, which defaults to `ucs`. Use `UCS_SCHEMA_MONGO_URI` for schema operations and `UCS_MONGO_URI` for data access. Migration uses both. Scope deletion checks the schema using the data connection.

## Prepare a database

Before a first start or upgrade, run these commands with the schema administrator's URI in the environment:

```sh
bin/ucsctl schema apply --database ucs
bin/ucsctl schema check --database ucs
```

The same operations are available through `ucsd storage schema apply` and `ucsd storage schema check`. Apply creates the five collections and unique indexes before writing `{ _id: "schema", version: 2 }` to `namespace`. Repeating it preserves data. A fresh database can serve requests after setup. Run the legacy migration only when converting older revisions.

For a deployment with separate accounts, grant collection and index creation and marker writes to the schema administrator. The data account needs reads, writes, and change streams on the UCS database. Keep both URIs pointed at the same replica set. The example below uses one URI only for the disposable fixture.

## Know the two formats

UCS stores a live revision in one of two shapes:

| Format  | Where the source lives                              | Current values                                       |
| ------- | --------------------------------------------------- | ---------------------------------------------------- |
| Current | The `source` field, as a native BSON document.      | Materialized into the `config_fragments` collection. |
| Legacy  | The `yaml` field, as BSON binary data. No `source`. | None. Every read parsed the YAML.                    |

The current format is what every new publication writes. The `namespace` collection records that a migration completed in a marker document, `_id` `schema_version`, whose `schema_version` field is `2`.

## Decide whether to migrate

Run `migrate` once after you upgrade every server and embedded reader to the current version. Publishing a new revision already converts the application it touches, so the migration is for the revisions that nobody publishes: history, and applications at rest.

Upgrade in this order:

1. Stop the old servers and readers.
2. Deploy the new binaries.
3. Apply and check the schema on each database. Run `migrate` for databases with legacy revisions.
4. Start the servers.

A new binary reads both formats, but an old binary can't read the new one. Running the migration before every reader is upgraded serves old readers documents they can't parse.

## Run the migration

```sh
export UCS_MONGO_URI='mongodb://127.0.0.1:27018/?replicaSet=ucs-test'
export UCS_SCHEMA_MONGO_URI="$UCS_MONGO_URI"
bin/ucsd storage --database ucs migrate
```

```console
{"time":"2026-12-29T13:41:52.282573+03:00","level":"INFO","msg":"MongoDB revision migration complete","component":"ucsd","revisions":0}
```

The command applies the schema first, converts legacy revisions in place, and reports how many it converted. `0` means that nothing was left to do, which is the case for a database that the current version created.

Each revision is converted in its own transaction, with a budget of 30 seconds: the document changes together with its fragments, and with the head when the revision is the current one. Revision numbers don't change.

The run is safe to repeat and safe to overlap with another run. A revision that a concurrent run already converted does nothing. A revision that the current schema can't read or place is skipped and counted, and later runs skip it again until you repair or remove it. Any other error ends the run, names the document, and exits with code 1:

```text
migration stopped after 3 revisions: migrate legacy revision 507f...: ...
```

## Check the marker

A run that reaches its end upserts the migration marker. Read the three records by ID with `mongosh`:

```console
$ mongosh --quiet "$UCS_MONGO_URI" \
    --eval 'db.getSiblingDB("ucs").namespace.find().sort({_id: 1}).forEach(printjson)'
{
  _id: 'application-publication',
  generation: 7
}
{ _id: 'schema', version: 2 }
{
  _id: 'schema_version',
  completed_at: ISODate('2026-12-29T10:41:52.276Z'),
  schema_version: 2,
  skipped: 0
}
```

The publication lock tracks writes. A database with no publications may have no lock yet. The `schema` document records setup. In the `schema_version` document, `skipped` is the number of legacy revisions that stayed unconverted. `0` is what you want. A repeated run leaves the marker unchanged, unless the number of skipped revisions changed.

## Know what a scope is

Every zone and host that any application declares is one document in the `config_scopes` collection. Scopes are shared: the zone `dc1` is one document, whichever applications override values in it. Its `_id` is built from the path through the tree:

| Scope                     | `_id`                              |
| ------------------------- | ---------------------------------- |
| The root                  | `default`                          |
| DC `east`                 | `dc/east`                          |
| Zone `dev` in DC `east`   | `dc/east/zone/dev`                 |
| Host `srv-1` in that zone | `dc/east/zone/dev/server/srv-1`    |
| Zone `dc1` without a DC   | `legacy/zone/dc1`                  |
| Host `worker-01` in it    | `legacy/zone/dc1/server/worker-01` |

List the scopes of a database with their state:

```console
$ mongosh --quiet "$UCS_MONGO_URI" \
    --eval 'db.getSiblingDB("ucs").config_scopes.find({}, {_id: 1, is_deleted: 1}).forEach(d => print(d._id + " deleted=" + d.is_deleted))'
default deleted=false
legacy deleted=false
legacy/zone/dc1 deleted=false
legacy/zone/dc1/server/worker-01 deleted=false
legacy/zone/dc2 deleted=false
```

## Delete a scope

Deleting a scope retires it for every application in the database, and nothing restores it. The command refuses a scope that's in use: it must have neither an active fragment nor an active child scope. That makes the command useful in one situation only: a zone or host left behind after every application stopped declaring it.

```sh
bin/ucsd storage --database ucs delete-scope legacy/zone/dc2
```

A successful deletion prints nothing and exits with code 0. The scope stays in place with `is_deleted` set:

```console
$ mongosh --quiet "$UCS_MONGO_URI" \
    --eval 'db.getSiblingDB("ucs").config_scopes.find({}, {_id: 1, is_deleted: 1}).forEach(d => print(d._id + " deleted=" + d.is_deleted))'
default deleted=false
legacy deleted=false
legacy/zone/dc1 deleted=false
legacy/zone/dc1/server/worker-01 deleted=false
legacy/zone/dc2 deleted=true
```

From then on, a publication that declares the scope fails:

```console
$ bin/ucsctl upload checkout.yaml --if-match '"r8"'
ucsctl: administration API returned HTTP 409: configuration scope is deleted
```

Remove the zone or host from every source before you delete its scope, and make sure no application reintroduces it.

## Read the refusals

The command exits with code 1 and one `ERROR` line when it can't delete:

| `error` in the log line                                                                                 | Cause                                                               |
| ------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------- |
| `delete scope "legacy/zone/dc1": scope has active children or fragments`                                | A fragment or a child scope still refers to it. Remove those first. |
| `delete scope "default": a non-default scope id is required`                                            | The root scope can't be deleted.                                    |
| `delete scope "dc/nowhere": configuration scope "dc/nowhere": configuration or revision does not exist` | No scope has that id. Check the list above.                         |

## Next

- [Storage model](../explanation/storage-model.md): the five collections and the namespace lock.
- [Administer with ucsctl](administer-with-ucsctl.md): how a `409` from a deleted scope shows up in a publication.
