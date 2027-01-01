# Scope read tokens to selectors

A read credential comes in one of two kinds. The all-selector credential opens every selector of the database, and a scoped credential opens only the selectors you name at startup. This guide shows how to choose between them and how to configure a scoped credential.

The commands run from the repository root after `make build`. Prepare the database with [schema setup](migrate-storage.md#prepare-a-database) before launching the server.

## Choose the kind of credential

| What the reader needs                    | Credential           | Flags                                             |
| ---------------------------------------- | -------------------- | ------------------------------------------------- |
| Every application and every scope        | `UCS_READ_ALL_TOKEN` | None.                                             |
| One application, with or without a scope | `UCS_READ_TOKEN`     | `--application`, plus `--dc`, `--zone`, `--host`. |
| A list of selectors                      | `UCS_READ_TOKEN`     | `--read-selectors FILE`.                          |

The two credentials are mutually exclusive. With both set, the server refuses to start, and so it does when the all-selector credential comes with any selector flag:

```console
$ UCS_MONGO_URI='mongodb://127.0.0.1:27018/?replicaSet=ucs-test' \
  UCS_READ_ALL_TOKEN=all UCS_READ_TOKEN=scoped bin/ucsd server
{"time":"2026-12-29T13:40:55.189549+03:00","level":"ERROR","msg":"ucsd stopped","component":"ucsd","error":"UCS_READ_ALL_TOKEN cannot be combined with UCS_READ_TOKEN or selector flags"}
```

Tokens can't contain whitespace, because no client could send such a value in one header. Generate them with `openssl rand -hex 32`.

## Grant one selector

The selector flags name one exact scope for `UCS_READ_TOKEN`. A host needs its zone:

```sh
export UCS_MONGO_URI='mongodb://127.0.0.1:27018/?replicaSet=ucs-test'
export UCS_READ_TOKEN="$(openssl rand -hex 32)"
bin/ucsd server --application checkout --zone dc1 --host worker-01
```

The credential admits `checkout?zone=dc1&host=worker-01` and nothing else. Every locality you leave out narrows the grant: the token above gets `403` for the zone alone, and for the application alone. Leave out zone and host to grant the application-wide scope:

```sh
bin/ucsd server --application checkout
```

A DC-qualified scope adds `--dc`. The grant is about the selector, not about what the source declares: a granted selector with an unknown zone resolves to the values of the scope above it.

## Grant several selectors

A grants file holds a JSON array of selectors. Each entry is exact, like the single selector above:

```json
[
  { "application": "checkout", "zone": "dc1", "host": "worker-01" },
  { "application": "checkout", "zone": "dc1" },
  { "application": "payments", "dc": "east" }
]
```

The server reads the file at startup and refuses it when it's empty, when an entry names an unknown field, or when a selector is invalid. A host entry without a zone is invalid. Pass the file instead of the selector flags; the two can't be combined:

```sh
bin/ucsd server --read-selectors selectors.json
```

## Check what the credential admits

Ask the server for a selector inside the grant and for one outside it:

```console
$ curl --output /dev/null --write-out '%{http_code}\n' \
    -H "Authorization: Bearer $UCS_READ_TOKEN" \
    'http://127.0.0.1:8080/v1/config/checkout?zone=dc1&host=worker-01'
200
$ curl --output /dev/null --write-out '%{http_code}\n' \
    -H "Authorization: Bearer $UCS_READ_TOKEN" \
    'http://127.0.0.1:8080/v1/config/checkout?zone=dc1&host=worker-02'
403
```

The server answers `401` when the token is wrong, `403` when the token is right but the selector is outside its scope, and `404` when the selector is admitted but the application doesn't exist. The body names the case: `authentication required`, `selector outside credential scope`, or `configuration missing`.

## Use a scoped credential with the agent

The agent in file mode forwards `UCS_READ_TOKEN` to the upstream server. Start the agent with the same token the server was configured for, and give it a selector inside the grant:

```sh
export UCS_READ_TOKEN='the token the server was started with'
bin/ucsd agent --upstream https://ucs.dc1.example \
  --application checkout --zone dc1 --host worker-01 \
  --output /run/checkout/config.yaml
```

A selector outside the grant makes the upstream answer `403`, which the agent reports as a rejected credential. [Run the agent](run-agent.md) lists every outcome.

## Next

- [Configuration](../reference/configuration.md): every flag and environment variable.
- [Architecture decision 0001](../adr/0001-bearer-tokens.md): why UCS uses static tokens.
