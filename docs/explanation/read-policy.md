# Read policy

Every read in UCS runs under one policy: how many attempts it gets, how long each attempt may take, and how long the whole call may take. The same three numbers bound an embedded reader, a server's cache miss, the agent's poll, and an HTTP client of the read route. This page explains the numbers, what they retry, and who owns the retries on each path.

## The three numbers

| Number          | Default | Bounds                                                      |
| --------------- | ------- | ----------------------------------------------------------- |
| Attempts        | 3       | How many tries one call may make, the first included.       |
| Attempt timeout | 600 ms  | Each try on its own.                                        |
| Total timeout   | 2 s     | The whole call: every attempt and every pause between them. |

The policy comes from `ucs.DefaultReadPolicy`. The `--read-*` flags set it for `ucsd server` and `ucsd agent`, `embedded.Options.Policy` sets it for an embedded reader, and `remote.New` takes it for a remote one. A zero policy means the default. Any other policy must have a positive total timeout, a positive attempt timeout no larger than the total, and at least one attempt.

## What one call looks like

```mermaid
sequenceDiagram
    participant C as Caller
    participant P as Read policy
    participant S as Source of the data
    C->>P: Resolve under a deadline
    P->>P: Bound the call: the earlier of the policy and the caller
    P->>S: Attempt 1, at most 600 ms
    S-->>P: Unavailable
    P->>P: Sleep a random time below 20 ms
    P->>S: Attempt 2, at most 600 ms
    S-->>P: Unavailable
    P->>P: Sleep a random time below 40 ms
    P->>S: Attempt 3, at most 600 ms
    S-->>P: Snapshot
    P-->>C: The snapshot
```

A success returns at once. A failure ends the call when it isn't retryable, when the attempts run out, or when a deadline passes.

## Which failures are retried

The policy retries two kinds of failure and nothing else:

- An error that wraps `ucs.ErrUnavailable`: the storage or the upstream failed transiently, with a network error or a timeout.
- An attempt that ran out of its own attempt timeout.

Everything else returns at once, because another attempt can't change the outcome:

| Failure                     | Error                    | Why no retry helps                |
| --------------------------- | ------------------------ | --------------------------------- |
| The application is absent   | `ucs.ErrMissing`         | Only a publication changes it.    |
| The selector is invalid     | `ucs.ErrInvalidSelector` | The caller must fix it.           |
| The credential was rejected | `remote.ErrUnauthorized` | Only an operator can fix it.      |
| The document doesn't parse  | A plain error            | The stored data must be repaired. |

## The earliest deadline wins

A call is bounded by two deadlines at once: the policy's total timeout and the caller's context. The earlier one ends the call. A caller with 200 milliseconds left gets one attempt at most, whatever the policy says, and a caller with no deadline gets the policy's 2 seconds.

When a context ends a call, the error keeps the cause: it wraps the context error and the error of the last attempt, so `errors.Is` finds both.

## Backoff with full jitter

Before every retry, the policy sleeps for a random duration from zero up to a window. The window starts at 20 milliseconds, doubles after every attempt, and never exceeds 200 milliseconds: 20, 40, 80, 160, 200. The sleep is uniformly random in the window, which is the full jitter strategy: callers that failed together don't retry together, and a store that just failed isn't hit by a synchronized second wave.

The pause counts against the total timeout. With the defaults, three attempts of 600 milliseconds and two pauses fit in 2 seconds; a shorter total timeout cuts the attempt sequence short.

## One retry owner per path

Retries multiply when two layers retry each other: three attempts at the top become nine at the bottom, and the inner layers outlive the caller's deadline. UCS avoids that by naming one owner of retries on each path and switching the other layers to single attempts:

| Path                                    | Owner of retries  | What the others do                                 |
| --------------------------------------- | ----------------- | -------------------------------------------------- |
| Embedded reader in an application       | The reader        | The MongoDB client, with retryable reads disabled. |
| Agent, or a Go client of the read route | The remote reader | The server makes one attempt for such a request.   |
| Any other HTTP client of the read route | The server        | The client gets the server's attempts.             |

The hand-over uses one header. A remote reader sends the time left in `X-UCS-Timeout-Ms`, a positive number of milliseconds. A server that receives the header calls `ResolveOnce` instead of `Resolve`: one attempt, under the smaller of the forwarded time and its own policy. The header is what tells the server that the caller owns the retries.

For the same reason, don't wrap an embedded reader in `ucs.WithReadPolicy` again: the reader applies its policy internally, and a second layer would multiply the attempts.

## Where the policy doesn't apply

The read policy bounds reads. Publications, backups, and restores have their own budgets: 5 seconds for a publication, a source read, or a history listing, and a minute for a whole write or archive request. Nor does the policy warm a reader: the warm-up has a budget of its own, 30 seconds, and no retries.

## Set the policy

For the two commands, the flags are the three numbers:

```sh
bin/ucsd server --read-timeout 5s --read-attempt-timeout 1s --read-max-attempts 5
```

In Go, the same fields are on `ucs.ReadPolicy`. Every constructor validates them through `Normalized`, which rejects a zero attempt count and an attempt timeout above the total one:

```go
policy := ucs.ReadPolicy{Timeout: 5 * time.Second, AttemptTimeout: time.Second, MaxAttempts: 5}
reader, err := embedded.Open(ctx, db, key, embedded.Options{Policy: policy})
```

[Configuration](../reference/configuration.md) lists the flags and their defaults.
