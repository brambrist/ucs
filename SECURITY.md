# Security policy

## Supported versions

UCS has no tagged releases yet. The `main` branch is the only supported version: security fixes land there first, and only there.

| Version        | Supported |
| -------------- | --------- |
| `main`         | Yes       |
| Other branches | No        |

If you run a build from an older commit, update to `main` before you report a vulnerability, and say in the report which commit you tested.

## Report a vulnerability

Report privately through GitHub: open the [Security tab](https://github.com/brambrist/ucs/security) of the repository and choose **Report a vulnerability**. The report reaches the maintainer only, and nobody else sees it until a fix is published.

Please don't open a public issue, a pull request, or a discussion for a security problem.

A useful report contains:

- The commit or the version you tested, and how you ran it (`ucsd server`, `ucsd agent`, `ucsctl`, or a Go reader).
- The steps to reproduce the problem, with a proof of concept when you have one.
- The impact you see: what an attacker gains, and what access they need first.
- Whether the problem is already public or known to others.

You can expect an acknowledgment, then a fix on `main` and a note in the changelog that credits you, unless you prefer otherwise. If a report describes behavior that works as designed, the answer says why.

## What's in scope

- `ucsd`: the read server, the agent, and the storage commands.
- `ucsctl`: the command-line client.
- The Go packages an application imports: `ucs`, `source`, `embedded`, and `remote`.
- The container image from `build/Dockerfile`.

Out of scope: a deployment's own MongoDB, its network, and its secret management, except where UCS misleads about them; and a token or credential that an operator published by accident.

## Security by design

A few properties of UCS matter when you assess a report:

- A listener serves plain HTTP only on a numeric loopback address. Any other address requires TLS.
- Tokens are compared as SHA-256 digests in constant time, and must differ from one another on a server.
- A read credential is scoped to exact selectors; a source operator to one application, and optionally to granted classes and localities.
- Every source document is validated before anything is stored, and the response to a rejected one never carries an internal error text.
- A restore never extracts an archive to disk, and publishes only after every checksum and document validated.
