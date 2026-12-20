# Storage and runtime design

## Publication

Use a MongoDB replica set supporting multi-document transactions and change streams. Store heads by application ID and immutable revisions under a unique compound index on (application, revision). A head records the current revision and deletion state. Bound source size to 1 MiB for v1. Validate candidates outside the transaction. Inside a transaction, compare the expected head, insert the next revision or tombstone, advance the head, record actor and operation, and prune revisions older than the retention window. Use majority write concern. Retain the head after deletion to prevent reuse of revision IDs. Competing writes from different UCS replicas must yield one winner per expected revision. On ambiguous commit, resolve the transaction result before reporting success.

## Startup warmup

Each stand-alone server warms every live application's current configuration across all DCs and servers before advertising readiness. Use a single consistent MongoDB snapshot and a bounded cursor. Validate each source, resolve its application default view and every explicitly configured zone and host, and stage these entries with their application revision. Tombstones and historical revisions are excluded. An empty successful scan is a valid ready state.

Embedded initialization takes one selector and warms only its effective configuration at the current revision, including inherited properties. Use a selector-scoped read and observe changes for its application. Return initialization errors to the caller. Subsequent requests for other selectors may load lazily. Loopback and file agents remain consumers of the zone service.

For both modes establish a stream boundary at the snapshot time, capture changes during the load and replay them through a captured post-scan watermark before publishing. Replace each changed application's staged views from a consistent current revision, or remove them on deletion. Serialize publication and handoff to live event processing so an older staged revision cannot overwrite an update. A server may use inherited cached views for unknown hosts only while the application's generation is complete. After eviction, expiry or invalidation treat missing entries as cache misses unless completeness is re-established.

Build the warm set privately with entry and byte limits, including a separate bound for queued changes. Discard incomplete generations on validation, capacity, timeout, cursor or stream failure. Keep the server unready until a full attempt succeeds. Retry transient startup failures with jitter under the process lifecycle, using an operator-configurable startup deadline per attempt independent of interactive read timeouts. Cancellation stops startup. A permanently oversized or invalid configuration surfaces an actionable startup error.

## Reads and subscription

Share one process-wide subscriber per embedded Mongo client or UCS server. Subscribe to head changes before making the process ready. A cold read loads head and revision from one consistent MongoDB snapshot on the primary. Coalesce concurrent misses by selector. Cache immutable resolved bytes in an LRU bounded by entries and total bytes, and return a copy to Go callers. Cache keys include all selector components. A head event invalidates every cached selector for that application, including deleted configurations. Track an application generation across in-flight loads and discard a fill if its generation changed. Keep generation records only while there are entries or fills using them.

On disconnect, mark the subscriber degraded and resume from its last processed token. If history has expired, reopen the stream, advance a process-wide generation, flush the cache, and discard older in-flight fills. After loss of stream history repeat the mode-specific warmup before marking the recovered generation ready. Expire or revalidate entries after 30 seconds even if no event arrives. Concurrent reads can continue through another ready replica. Export hit rate, memory, coalesced misses, database latency, stream lag, reconnects and served revision.

## Deployment

Deploy a separate replica group per zone, initially three instances on distinct nodes. Scale individual groups while preserving their minimum. Spread MongoDB voting members across failure domains compatible with the intended majority availability. Use zone-local discovery and health-checked routing. Drain a server before termination and use rolling updates that preserve three ready instances per zone through surge capacity. Size MongoDB connections for the maximum server and embedded reader counts. See the [topology example](../../deploy/topology.yaml).

Agents are additional processes colocated with consumers. They poll the zone read service conditionally with the last ETag at most one second apart during healthy operation. File mode writes a temporary file in the destination directory with restricted permissions, flushes it, renames atomically and syncs the directory. Enforce one agent writer per path. Expose last successful sync, revision and errors in agent status.

## Logging

Use Go's log/slog. Server, agent and CLI commands send structured JSON to stderr at info level by default and accept a configurable minimum level. Embedded readers accept the host application's logger and stay quiet when none is supplied. Include component, event and applicable selector, revision and request ID. Log startup, shutdown, committed revisions and recovery at info, degraded subscriptions at warn, and terminal operation failures at error. Log changes in health once per transition. Count successful reads and cache hits with metrics to keep the 10k RPS path quiet by default.

Use explicit metadata fields at each call site. Exclude configuration values, YAML payloads, authorization headers, MongoDB connection strings and raw upstream errors that could contain them. Record a bounded error category for failures. The transactional audit record remains the source of administrative history.

## Timeouts, retries and cluster failover

Deploy MongoDB as a replica-set cluster. Bootstrap each UCS server and embedded Mongo reader with a multi-host seed URI containing the replica-set name, or an SRV URI for the cluster. Reuse a topology-discovering client and its pool for the process lifetime. The driver selects the elected primary for consistent cache fills and revision writes. A local agent uses its zone service as upstream.

Use the shared Go ReadPolicy for configuration reads. Defaults are a two-second total deadline, 600 milliseconds per attempt and three attempts including the initial call. The earliest caller or policy deadline wins. Include server selection, pool checkout, network I/O and backoff in the same budget. All underlying operations must honor context cancellation. Retry transient unavailability (including primary elections), transport timeouts and HTTP 502/503/504. Return authorization, validation and missing-configuration failures immediately. Use full jitter with an exponential ceiling starting at 20 milliseconds and capped at 200 milliseconds.

Assign one retry owner per request path. Embedded Mongo reads own their retries and disable driver retryable reads for that path. Remote readers and local agents own retries to the zone server. For these requests the server runs one cache-fill attempt with driver read retries disabled. The UCS transport sends the remaining attempt budget as a relative duration in X-UCS-Timeout-Ms. A positive X-UCS-Timeout-Ms also signals that the caller owns retries. The receiver makes at most one attempt and caps its deadline at the smaller of the forwarded duration and its local timeout. Externally initiated server reads without an upstream retry owner use the normal server policy. Forward cancellation and never restart an exhausted request as a fresh operation. Keep the existing stale-cache limit and file behavior during outages.

Administrative mutations have a separate configurable operation deadline (default ten seconds). Use the MongoDB transaction retry protocol within this deadline. Retry an ambiguous commit on the same transaction, and report an indeterminate outcome if the budget expires. Clients must reconcile the head before resubmitting. Backup and restore use their own job deadlines. Change-stream reconnects run under the process lifecycle context with bounded connection attempts and jittered backoff, resetting after recovery.
