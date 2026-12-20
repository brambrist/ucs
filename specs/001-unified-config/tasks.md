# Implementation sequence

Start with one working path from source YAML to a resolved Go snapshot. The current resolver accepts normalized Go values. The public reader types, retry wrapper, structured logger, and warmup staging functions exist and have unit tests. Parsing, a concrete reader, live cache maintenance, MongoDB access, and command entry points are still open.

## Next change: resolve the checkout fixture from YAML

- [ ] Decode one source document using the [v1 schema rules](spec.md). Validate defaults and override types, reject duplicate keys and unknown fields, and retain descriptions in the source representation.
- [ ] Convert the validated source to the existing resolver input. Resolve a selector and encode the resulting values as YAML for a snapshot using the supplied application revision.
- [ ] Add table-driven tests that read the [checkout source](examples/checkout.yaml) from disk. Compare parsed output for global, DC, known host and unknown host selectors. Include explicit zero/false, missing defaults, and invalid input.
- [ ] Demonstrate that worker-01 receives its own 500 ms timeout and inherits three retries from dc1. Change only the DC retry count in the test input and verify the host inherits the change. Compare against the [expected host file](examples/worker-01.resolved.yaml) before the change.

This change is complete when the fixture and validation tests pass under `go test -race ./...` without MongoDB. Publication-time rejection and revision checks follow in the storage milestone.

## Subsequent milestones

| Order | Deliverable | Evidence required to finish |
| --- | --- | --- |
| 2. Versioned storage | Build a replica-set integration fixture and a MongoDB repository for heads, revisions, conditional publication, tombstones, retention and rollback. Reuse the YAML validator. | Two writers racing on one revision produce one commit. An invalid upload leaves the head unchanged. Verify retained history, recreation and ambiguous commit handling against the cluster (A2, A3, storage portion of A11). |
| 3. Embedded reader and live cache | Wire the repository into a Go reader. Add selector-only startup, coalesced misses, eviction, bounded stale reads and resumable change-stream processing. Implement the server scan and stream handoff using the existing warmup primitives. | A Go caller reads a stored revision and observes a later edit. Updates and deletes during warmup survive handoff. Interrupted scans publish nothing, and expired stream history triggers recovery (A4). |
| 4. Stand-alone delivery | Implement the server read endpoint, workload authentication, readiness, remote Go reader, loopback agent and atomic file writer. Wire shared read deadlines, one retry owner per request path, and structured diagnostics. | A server becomes ready only after warming all live applications. All delivery modes produce identical values for a revision. A failed refresh preserves the previous file. Exercise a primary election and cancellation across modes (A5, A10, A11). |
| 5. Administration and recovery | Implement authenticated CRUD, scoped RBAC, CLI upload/download, retained versions and archive backup/restore. | Concurrent and unauthorized edits preserve the correct head. A restored namespace reproduces retained history, and a corrupt archive publishes nothing (A3, A6, A7, A10). |
| 6. Deployment and capacity | Package zone deployments, telemetry and a reproducible load and failover harness. | Run three ready replicas per zone in two zones, exercise failover, and repeat the 10,000 aggregate reads/s benchmark at ten and thirty total instances. Record latency, errors, convergence and resource demand (A8, A9). |

Use the [acceptance scenarios](acceptance.md) for exact workloads and thresholds. Include package-level unit tests in each milestone, use controlled events and a fake clock for cache races and expiry, and run replica-set integration tests for database transactions, elections and change-stream continuity. Before production sizing, repeat the capacity run with the intended document sizes, selector distribution, cache hit rate and update rate.
