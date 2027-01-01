# Embed the Go reader

A Go application can read UCS configuration in process. The embedded reader talks to MongoDB directly, keeps a warm cache, and follows a change stream, so reads after the first cost no database round trip and no network hop. This guide shows how to add the reader to a program and how to stay out of its way.

The example uses the fixture of the [Quickstart](../getting-started/quickstart.md) tutorial: the `checkout` application published to the database `ucs` of a replica set on `127.0.0.1:27018`.

## Prerequisites

- Go 1.26.12 or newer.
- The module `github.com/brambrist/ucs`, and `go.mongodb.org/mongo-driver/v2` for the client. Both go into your `go.mod`.
- A MongoDB replica set, and a user with read access and the change-stream privilege on the UCS database. The reader only reads: it creates nothing.

## Write the program

The program below opens a reader for one selector, resolves it, reads two values, and loads a second selector on demand:

```go
package main

import (
    "context"
    "errors"
    "fmt"
    "log"
    "time"

    "go.mongodb.org/mongo-driver/v2/mongo"
    "go.mongodb.org/mongo-driver/v2/mongo/options"

    "github.com/brambrist/ucs"
    "github.com/brambrist/ucs/embedded"
)

func main() {
    ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
    defer cancel()

    // The caller owns the client. UCS owns read retries, so the driver must not retry reads itself.
    client, err := mongo.Connect(options.Client().
        ApplyURI("mongodb://127.0.0.1:27018/?replicaSet=ucs-test").
        SetRetryReads(false))
    if err != nil {
        log.Fatal(err)
    }
    // Deferred calls run last first: the reader closes before the client disconnects.
    defer func() { _ = client.Disconnect(ctx) }()

    key := ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker-01"}
    // Open warms the selector and opens one change stream, and blocks until both are done.
    reader, err := embedded.Open(ctx, client.Database("ucs"), key, embedded.Options{})
    if err != nil {
        log.Fatal(err)
    }
    defer reader.Close()

    snapshot, err := reader.Resolve(ctx, key)
    switch {
    case errors.Is(err, ucs.ErrMissing):
        log.Fatal("the application is absent or deleted")
    case errors.Is(err, ucs.ErrUnavailable):
        log.Fatalf("MongoDB did not answer in time: %v", err)
    case err != nil:
        log.Fatal(err)
    }
    timeout, found, err := snapshot.Lookup("http.timeoutMs")
    if err != nil || !found {
        log.Fatalf("http.timeoutMs: found=%t err=%v", found, err)
    }
    coupons, _, _ := snapshot.Lookup("features.coupons")
    fmt.Printf("revision %d: http.timeoutMs=%v features.coupons=%v\n", snapshot.Revision, timeout, coupons)

    // ResolveOnce makes exactly one attempt under the caller's deadline.
    attempt, stop := context.WithTimeout(ctx, 200*time.Millisecond)
    defer stop()
    other := ucs.Selector{Application: "checkout", Zone: "dc1"}
    if _, err := reader.ResolveOnce(attempt, other); err != nil {
        log.Fatal(err)
    }
    fmt.Println("zone dc1 loaded on demand")
}
```

Against the server and data of that tutorial, it prints:

```console
revision 1: http.timeoutMs=500 features.coupons=true
zone dc1 loaded on demand
```

The rest of this guide explains each choice in the program.

## Create the client with retries off

UCS retries transient read failures itself, under its read policy, and it must be the only party that does: two layers of retries multiply the attempts and outlive the caller's deadline. Disable the driver's retryable reads with `SetRetryReads(false)`, as the program does. [Read policy](../explanation/read-policy.md) explains the budget.

Create one `mongo.Client` per process and reuse it. The driver keeps one topology and one pool for the client, and a client per reader wastes both.

## Choose what to warm

Two constructors cover the two ways to use the reader:

| Constructor           | Warms                                            | Serves                                                    |
| --------------------- | ------------------------------------------------ | --------------------------------------------------------- |
| `embedded.Open`       | One selector, with its inherited values.         | That selector warm. Every other selector loads on demand. |
| `embedded.OpenServer` | Every live application and every declared scope. | The whole database warm. This is what `ucsd server` uses. |

`embedded.Open` fits an application that needs its own configuration. It returns once the selector is warm and the change stream is open, so the first `Resolve` after startup is a cache hit. `embedded.OpenServer` is for services that serve many applications, such as the stand-alone server.

Both constructors return an error when the warm-up fails, for example because MongoDB is unreachable. A warm-up that MongoDB failed to complete wraps `ucs.ErrUnavailable`.

## Set the options

A zero `embedded.Options` takes every default:

| Field            | Default                 | Meaning                                                              |
| ---------------- | ----------------------- | -------------------------------------------------------------------- |
| `MaxEntries`     | `4096`                  | Snapshots the cache holds. The least recently used one leaves first. |
| `MaxBytes`       | `64 MiB`                | YAML bytes the cache holds in total.                                 |
| `Policy`         | 2 s, 600 ms, 3 attempts | The read policy for cache misses. A zero value selects the default.  |
| `StartupTimeout` | `30s`                   | The budget of one warm-up, and of one resync after a lost stream.    |
| `Logger`         | `nil`                   | An `*slog.Logger` for subscription events. `nil` disables logging.   |

Every limit must be positive. The policy goes through `ucs.ReadPolicy.Normalized`, which rejects a per-attempt timeout above the total one.

## Keep one reader and one stream

Each reader owns one change stream on the `heads` collection, and a goroutine that applies its events. Create the reader once, keep it for the lifetime of the process, and share it between requests: it's safe for concurrent use.

Close the reader before you disconnect the client, as the deferred calls in the program do. `Close` stops the stream, waits for its goroutine to exit, and cancels the `Resolve` calls in flight through their contexts. It doesn't wait for those calls to return, so stop calling `Resolve` first. You can call `Close` more than once, and from several goroutines.

Each reader is one stream, so a few readers per process cost a few cursors. Hundreds of them cost hundreds, and each one warms its own cache. Prefer one `OpenServer` reader over many `Open` readers in one process.

## Decide who retries

The reader implements two interfaces, and the choice between them is the retry ownership of your call path:

- `ucs.Reader.Resolve` loads a cache miss under the read policy: up to three attempts, bounded by the total timeout. Use it when your code makes one call and expects an answer.
- `ucs.SingleAttemptReader.ResolveOnce` makes exactly one attempt under the context you pass. Use it when your code owns the retries, or when a deadline came from your own caller and must be honored as it is.

Don't wrap the embedded reader in `ucs.WithReadPolicy` again. The reader already applies its policy internally, and a second layer multiplies the attempts. The stand-alone server calls `ResolveOnce` when a request carries the `X-UCS-Timeout-Ms` header, because that header says the client owns the retries and forwards what's left of its budget.

## Handle the errors

`Resolve` and `ResolveOnce` return the same errors:

| Error                    | Meaning                                                                    | Retry?                       |
| ------------------------ | -------------------------------------------------------------------------- | ---------------------------- |
| `ucs.ErrInvalidSelector` | The selector is invalid, for example a host without a zone.                | No. Fix the selector.        |
| `ucs.ErrMissing`         | The application doesn't exist or was deleted.                              | No, until someone publishes. |
| `ucs.ErrUnavailable`     | MongoDB failed transiently: a network error or a timeout.                  | Yes, under the read policy.  |
| The context's error      | Your context ended, or the reader closed.                                  | No.                          |
| Any other error          | A stored document doesn't parse. The error names application and revision. | No. Repair the data.         |

Test with `errors.Is`. The store, the embedded reader, and the remote reader return one shared `ucs.ErrMissing` value, so a single check covers all of them.

## Read values from a snapshot

A `ucs.Snapshot` holds the revision and the resolved YAML as caller-owned bytes. Two helpers save you a YAML parse:

- `Snapshot.Lookup("http.timeoutMs")` returns one value by property path, with a `found` flag that separates a present `null` from a missing key.
- `Snapshot.Document()` decodes the YAML once. Read many values from the result with `Document.Lookup`, instead of parsing the YAML again for each.

A path uses dots between keys and zero-based brackets for sequence indices, as in `application.tags[0]`, and quotes for keys with punctuation, as in `application["logging.level"]`. The [Go API](../reference/go-api.md) reference documents both.

## Read over HTTP instead

When the application shouldn't hold MongoDB credentials, put a `ucsd server` in front and read through `remote.New`:

```go
reader, err := remote.New("https://ucs.dc1.example", token, ucs.DefaultReadPolicy())
```

The remote reader sends the token as a bearer credential, retries `5xx` and transport failures under the policy, and sends its remaining budget in `X-UCS-Timeout-Ms` so that the server makes one attempt. An upstream `401` or `403` returns `remote.ErrUnauthorized`, which no policy retries. The upstream must be `https://`, or `http://` on a numeric loopback address.

## Read a file instead

Without MongoDB, `source.Parse` turns a YAML document into a `ucs.Reader` for one revision. The reader resolves any selector of the document in memory, with no cache and no stream:

```go
func readFixture(ctx context.Context) (ucs.Snapshot, error) {
    data, err := os.ReadFile("checkout.yaml")
    if err != nil {
        return ucs.Snapshot{}, err
    }
    reader, err := source.Parse(data, 1)
    if err != nil {
        return ucs.Snapshot{}, err
    }
    return reader.Resolve(ctx, ucs.Selector{Application: "checkout", Zone: "dc1", Host: "worker-01"})
}
```

The second argument of `source.Parse` is the revision number that every snapshot reports. This is the fastest way to try resolution in a test, and the way the repository's own tests exercise the fixture.

## Next

- [Go API](../reference/go-api.md): every exported type of the reader packages.
- [Read policy](../explanation/read-policy.md): attempts, timeouts, backoff, and retry ownership.
- [Resolution](../explanation/resolution.md): how a selector picks its values.
