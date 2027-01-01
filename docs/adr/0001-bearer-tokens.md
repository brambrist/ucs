# ADR 0001: Bearer tokens

## Status

Accepted.

## Date

Recorded 2026-12-29. The code decided before the record existed.

## Context

UCS serves two kinds of caller over HTTP: workloads that read configuration and operators who change it. Both need to be told apart, and the service specification asked for roles derived from administrator-managed identity mappings, in other words for an identity provider.

The places UCS runs made that cost hard to justify. A zone service that must be up before the applications it configures can't depend on a third system. The readers are small: an agent on a host, a Go process, a `curl` in a boot script. What they need is one value they can present, not a login flow.

The requirements that stayed are modest. A reader must be limited to the selectors it was given. An operator must be limited to one application, and, optionally, to a class of overrides at one locality. A token must be revocable, and two tokens must never be comparable by timing.

## Decision

UCS authenticates with static bearer tokens, one per role, each from its own environment variable:

| Variable             | Role                                                   |
| -------------------- | ------------------------------------------------------ |
| `UCS_READ_ALL_TOKEN` | Read every selector.                                   |
| `UCS_READ_TOKEN`     | Read the selectors named by flags or by a grants file. |
| `UCS_ADMIN_TOKEN`    | Publish and read the source of one application.        |
| `UCS_BACKUP_TOKEN`   | Export the namespace.                                  |
| `UCS_RESTORE_TOKEN`  | Restore the namespace.                                 |

The server keeps no token. It keeps the SHA-256 digest of the `Authorization` header that presents each token, `sha256.Sum256("Bearer " + token)`, and admits a request when the digest of the presented header equals it under `subtle.ConstantTimeCompare` (`internal/server/read.go`, `internal/admin/http.go`). The credentials on one server must differ, and a token can't contain whitespace.

Authorization is exact. A scoped read token admits the selectors it was configured with and nothing more. A source operator with a grants file may change only the classes and localities the file names, and every change or removal in a patch must be covered.

## Consequences

What gets easier:

- No external dependency. A server needs MongoDB and five values.
- Revocation is a restart with a different value.
- The comparison is constant-time on digests, so a token never appears in memory as a comparison operand.
- The same mechanism guards every route, and a route exists only when its credential is set.

What gets harder:

- There's no rotation without a restart, and no per-user identity: every publication records the server's `--admin-actor`, not the person who ran `ucsctl`.
- A token is the role. Whoever holds it has it, which is why plain HTTP is limited to a numeric loopback listener.
- Tokens live in the environment, so the secret management of the host is part of the trust model.

A later identity provider can sit behind the same `credential` check: the routes ask whether the request carries the credential, not where the credential came from.

## Related

[Scope read tokens](../how-to/scope-read-tokens.md), [Run the server](../how-to/run-server.md), and the permission model of the interface specification, which this decision narrows.
