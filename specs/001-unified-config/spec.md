# Unified configuration service

## Consumer contract

One application owns a YAML source document. Its schema is a mapping of root keys. Every declared node requires a type and a default and may have a description. Objects also require named properties. Their default must equal the mapping of child defaults. Every leaf requires a business or system class. Mappings may contain both parameters and nested mappings. UCS supports strings, integers, numbers, booleans, and arrays. Declare homogeneous scalar items with `items: {type: string}` or another supported scalar type. Use `items: {type: any}` for mixed YAML sequences, including nested values. Use `nullable: true` on a parameter to allow explicit null in defaults or full-source overrides. Null in an override PATCH removes that override and restores inheritance. Duplicate keys, aliases, unknown fields and mismatched types fail validation before publication.

A selector comprises an application, an optional DC, an optional zone and an optional host within that zone. Compare identifiers exactly. Resolution overlays schema defaults, the application-wide global values, DC values, zone values and host values in order. DC-qualified zones and hosts are scoped to that DC. Selectors without a DC use the application-level zone and host mappings. Merge objects recursively and replace each supplied leaf, including a whole array. For each missing server property, inherit from its zone, DC, global values, and schema defaults in that order. An explicit false, zero, empty string or empty array is a value. Store only explicit overrides. Changing a DC property updates inheriting servers on their next resolved revision. Removing a server override restores inheritance. Reject host without zone. A valid selector with no matching overrides receives inherited values. Return a new YAML mapping containing values only. See the [source](../../testdata/checkout.yaml) and [resolved host file](../../testdata/worker-01.resolved.yaml).

Before readiness a stand-alone server caches all current configurations. Embedded initialization warms only the requested selector. Later cache misses load lazily.

Go callers can link the resolver using the public Reader contract. Provide an embedded Mongo-backed implementation and a remote implementation for callers using service credentials. Other applications can query a loopback agent with a selector or consume a persisted YAML snapshot. Embedded readers use read-only MongoDB credentials.

## Revisions and consistency

Revision numbers increase per application. Each committed change publishes one complete source revision, including schema and overrides. Retain the newest N revisions per application, counting the current one and delete tombstones. N is operator-configurable, positive, and defaults to 20. A delete makes current reads return missing. Recreating the application continues its revision sequence. Rolling back publishes a retained document as a new revision. History is administrative data.

Each response is internally consistent at one revision. Across readers, changes propagate asynchronously. With a healthy database and network, target convergence within two seconds for 99% of changes. In degraded operation, allow already cached values for at most 30 seconds since last verified fresh, then return unavailable. A published file retains its last complete contents on transient failure. Consumers that require freshness must monitor the agent's sync status. On confirmed deletion remove the managed file and report missing.

## Capacity and placement

Plan for tens of simultaneously active UCS server replicas, with at least three in every zone including each DC. Clients prefer their local zone. Any ready replica may serve reads and administrative writes. Design for 10,000 aggregate configuration reads per second. The benchmark profile and failover gates are in [acceptance.md](acceptance.md).
