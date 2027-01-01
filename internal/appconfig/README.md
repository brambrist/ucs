# Startup options

Register non-secret flags with built-in defaults before parsing. Resolve YAML
only after parsing all arguments, including flags following a CLI operand.
`flags.Visit` records explicit flags before file values are applied.
`Resolve` returns provenance with masked endpoints. `Options.Credentials` records the presence of environment values without storing them.

`MongoURI` takes a credential-free MongoDB base, a separate credential pair
and the replica-set name. It escapes user info and retains unrelated query
options. Supply resulting connection strings via `UCS_MONGO_URI` and
`UCS_SCHEMA_MONGO_URI`. The helper accepts `mongodb` and `mongodb+srv`, rejects embedded credentials and empty hosts, and replaces any existing `replicaSet` option. Credentials and the replica-set name must be nonempty.

Shared files can contain settings for a sibling command. Storage commands
validate the server or CLI settings in the file and apply the MongoDB options.
