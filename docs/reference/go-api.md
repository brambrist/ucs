# Go API

UCS is a Go module, `github.com/brambrist/ucs`, and the read side of the module is small: a `Reader` resolves a `Selector` into a `Snapshot`. Every reader, embedded in a service or talking HTTP to a server, implements that one method. This page is the map; the documentation of each symbol lives next to the code, and the examples at the end are the ones `go test` runs.

## Upstream TLS options

`remote.New` verifies certificates. For self-signed test endpoints, `remote.NewWithOptions` accepts `remote.Options{SkipTLSVerify: true}` and logs a warning. The option applies only to the new client.

## Read the documentation

- [The module on pkg.go.dev](https://pkg.go.dev/github.com/brambrist/ucs) renders every package, type and method with its doc comment and its examples. The page appears there once the module is published; until then, the next bullet gives the same text from a checkout.
- `go doc` prints the doc comments of the package in the current module: `go doc github.com/brambrist/ucs ReadPolicy`, `go doc ucs.Snapshot.Lookup`, or `go doc -all github.com/brambrist/ucs/source` for a whole package.
- The examples below are the `Example` functions of the packages, embedded from their `*_example_test.go` files. Every one that has an `// Output:` block is run by `go test`, so what you read is what runs; the one that needs MongoDB is compiled only and says so.

## The key types

| Type                  | Package    | Role                                                                                                                                                                               |
| --------------------- | ---------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `Reader`              | `ucs`      | `Resolve(ctx, Selector) (Snapshot, error)`: the one method every reader implements. Retry and bound a reader with `WithReadPolicy`.                                                |
| `SingleAttemptReader` | `ucs`      | `ResolveOnce`: the same read in exactly one attempt, for a caller that owns the retries and bounds the attempt with the context. The server uses it to honor a forwarded deadline. |
| `Snapshot`            | `ucs`      | A `Revision` and the resolved `YAML`, with `Lookup` for one value by property path and `Document` to decode once and read many.                                                    |
| `Selector`            | `ucs`      | An application and its optional `DC`, `Zone` and `Host`; `Validate` checks it, `Parents` lists what it inherits from.                                                              |
| `ReadPolicy`          | `ucs`      | `Timeout`, `AttemptTimeout` and `MaxAttempts`; the zero value is the default policy, `Normalized` validates it, and `Retry` runs one attempt under it.                             |
| `source.Source`       | `source`   | One validated revision of a source: `Parse` builds it, `Resolve` and `Provenance` read every scope of it, and the edit methods produce the next source.                            |
| `embedded.Reader`     | `embedded` | The MongoDB reader with a live cache: `Open` warms one selector, `OpenServer` every application, and a change stream keeps the cache current. Implements both reader interfaces.   |
| `remote.Reader`       | `remote`   | The HTTP client of a UCS server: `New` validates the address and the token, `Resolve` reads, and `Fetch` reads or polls with an ETag. Retries transient failures under its policy. |

## Errors

Every reader classifies its failures into the values below, so a caller tests with one `errors.Is` whatever the implementation. `embedded.ErrMissing` and `remote.ErrMissing` are `ucs.ErrMissing` itself.

| Error                                          | Meaning                                                                                                                                          | Who returns it                                                       |
| ---------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------ | -------------------------------------------------------------------- |
| `ucs.ErrMissing`                               | The application or the revision doesn't exist: never created, deleted or pruned. The client's to know.                                           | Every reader.                                                        |
| `ucs.ErrInvalidSelector`                       | The selector can't select: no application, an invalid application name, or a host without its zone.                                              | Every reader; `source.Source`.                                       |
| `ucs.ErrUnavailable`                           | A transient failure, eligible for retry: a transport error, a timeout, a `5xx` or `429` from the server.                                         | `remote.Reader`, `embedded.Reader`.                                  |
| `remote.ErrUnauthorized`                       | The server answered `401` or `403`: the token is unknown or doesn't cover the selector. Never retried.                                           | `remote.Reader`.                                                     |
| `ucs.ErrInvalidReadPolicy`                     | A policy `Normalized` rejects: a non-positive timeout, fewer than one attempt, an attempt timeout above the timeout.                             | `WithReadPolicy`, `ReadPolicy.Retry`, `remote.New`, `embedded.Open`. |
| `source.ErrInvalidSource`                      | A document that isn't valid UCS YAML: a source, a patch, local overrides or a parameter value. The message names the path and the line at fault. | `source.Parse` and the edit methods.                                 |
| `source.ErrPatchDenied`                        | An override change outside the grants the caller passed. A `403` on the administration API.                                                      | `PatchOverrides`, `ReplaceLocal`, `EditParameter`.                   |
| `context.Canceled`, `context.DeadlineExceeded` | The context ended before the read did. A read policy keeps the last attempt's error as the cause.                                                | Every reader.                                                        |

## Examples

### Read one value out of a snapshot

`Lookup` parses the YAML on every call; a caller that reads more than a few values decodes once with `Document` and looks up on the result.

```go
--8<-- "example_test.go:snapshot-lookup"
```

### List the scopes a selector inherits from

```go
--8<-- "example_test.go:selector-parents"
```

### Retry a reader under a policy

`WithReadPolicy` wraps any `Reader`; the wrapper below retries the first failure and succeeds on the second attempt. The storage in the example fails once on purpose:

```go
--8<-- "example_test.go:failing-reader"
```

```go
--8<-- "example_test.go:with-read-policy"
```

### Validate a policy before use

```go
--8<-- "example_test.go:read-policy-normalized"
```

### Validate a source, resolve it, trace a value

A source is validated once by `Parse` and then resolves every scope from memory:

```go
--8<-- "source/example_test.go:parse"
```

The effective values of the application, of a zone and of a host in that zone:

```go
--8<-- "source/example_test.go:resolve"
```

Where a parameter takes its value from, at a zone and at a host:

```go
--8<-- "source/example_test.go:provenance"
```

### Read over HTTP

`remote.New` refuses an address it can't serve before it contacts anything:

```go
--8<-- "remote/example_test.go:new"
```

`Fetch` reads a configuration, then polls it with the ETag it holds; the example runs a UCS service on `httptest`:

```go
--8<-- "remote/example_test.go:fetch"
```

### Embed the reader

`embedded.Open` needs a MongoDB replica set, since change streams and transactions require one, so this example is compiled and not run:

```go
--8<-- "embedded/example_test.go:open"
```
