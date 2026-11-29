# ADR-0002 — Native YDB Transactional Events

- Status: User-directed architectural baseline v1.2.1; formal repository approval pending PR review
- Baseline implementation: `3ca31c6feeb550cbc721678faea8e5378b5c0844` (PRs #77 and #78)
- Decision recorded: 2026-11-29
- Date: 2026-11-27
- Affected: shared event infrastructure and future module-by-module migration
- Requirements: ARCH-001, ARCH-002, ARCH-003, ARCH-006, DATA-002, DATA-003

## Decision

Use one versioned Protobuf Event envelope and a flat shared Go package.
YDB coordinates one native serializable read-write transaction containing
state, optional command receipt and required topic writes. The transaction
owner runs the transaction through the protected Publisher. The Publisher
supplies the business callback with an attempt-local `*event.Transaction`,
and aborts an attempt after a publication or transactional read failure. The SDK handles transactional
writer initialization, staging, flush, cleanup and supported retries.

Module owners define event types and typed constructors and own trusted
tenant and source context, business state, command idempotency and consumer
reconciliation. The shared layer validates the envelope and decoded payload,
enforces per-call limits, resolves configured topics and provides staging
counters. Logical identity, partition locality and cross-replica ordering
remain distinct.

## Stable Producer Identity decision

Stable, reusable producer identities use the unified Publisher API.
The pinned SDK/server pair allows two independent transactions using the
same Producer ID to commit business state while YDB suppresses one of the
events. The regression holds a sequenced write before send, commits a
competing write, then releases the delayed write. Both state rows exist
and only the competing event is present.

Kubernetes ordinal stability alone cannot establish ownership. The
publisher holds a single local lane from before opening the transaction to
after SDK attempts and writer completion. It checks ownership inside every
attempt and advances a separate row keyed by the replica. This row makes
unresolved attempts across same-Pod process restarts conflict. In the event
of a conflict the losing attempt rolls back, and SDK retry initializes a
fresh writer. Only the Producer ID is reused. The SDK owns its partition
suffix and sequence initialization. Use one nonempty batch per physical
topic per attempt.

A StatefulSet preserves ordinal exclusivity by waiting for confirmed
termination, which can block replacement during a network partition. A
Kubernetes Lease or a YDB Coordination Node semaphore alone cannot fence
requests already in flight to YDB. A live experiment verifies that a
privileged generation change invalidates a stale publication transaction
when that transaction reads the generation under serializable isolation.
The fixture verifies state and delivery after the stale attempt aborts and
the replacement reuses the same Producer ID. The handoff implementation
binds the generation to the Pod UID returned by an authenticated Kubernetes
API read for a pinned StatefulSet incarnation. It compares that observation
against a serializable ownership row and keeps the publisher on a read-only
credential for that row. The live Kubernetes fixture exercises node
partition and Pod replacement, then both kinds of uncertainty around a
same-Pod process restart. The reconciler uses a named StatefulSet and Pod GET
with authenticated TLS and a separate YDB ownership writer. It reads the
ownership generation before observing Kubernetes under a bounded deadline,
so SDK retries obtain a fresh observation.

A missing or deleting Pod clears its active binding without removing
generation history. A deleted, deleting or replaced StatefulSet permanently
retires the old incarnation's rows. Provisioning supplies predecessor UIDs
and their maximum authorized ordinal ranges, and the reconciler retires
those slots before assigning the new incarnation. The old ownership read
conflicts with retirement even though a recreated StatefulSet uses a new
Producer ID. Publisher credentials cannot change the ownership table.
Separate ownership and guard tables preserve distinct ACLs. See the
[deployment and recovery runbook](../../../deploy/event/README.md).

See the [v1.1 verification](../../../internal/platform/event/README.md#v11-stable-producer-identity-verification)
for the counterexample, sequential reuse, metadata measurements, rollout
conditions and unverified scenarios.

## Alternatives

- **Native keyed MultiWriter** routes an aggregate within configured partition
  bounds and supports batches spanning partitions. It opens a stream for each
  touched partition. The selected protected implementation reuses a stable
  prefix with SDK-managed partition suffixes; random per-attempt identities
  are retained only in isolated negative controls and benchmarks.
- **Native Single Writer** has one stream initialization per writer. It can
  support a fixed-partition workload, while multi-partition routing would need
  additional coordination or an explicit partition policy. The benchmark
  measures the end-to-end cost of both approaches.
- **Native CDC** exposes storage changes and has its own schemas and lifecycle.
  Business event identity and semantics would still require owner-defined
  mapping, and CDC cannot express all domain facts from a row change.
- **Traditional outbox** supports systems without native topics and existing
  cutover paths, at the cost of relay, checkpoints, cleanup and reconciliation
  infrastructure. Existing module outboxes remain in place.

## Compatibility and release evidence

The tested server image is local YDB 26.3.1.25 with Go SDK v3.157.1. Provision
keyed topics with partition bounds. The SDK API is experimental. The wire
fields and their numbers are preserved. The contract narrows UUID spelling
and metadata size. The routing key format changes to length-prefixed identity
bytes passed to the SDK hasher. Check for external writers using the old key
before a routing change on an existing stream.

Live tests cover table/topic commit and rollback, offset visibility during
staging, multiple topics, 1/4/16 partitions, independent replicas, reader
restart and command receipt reconciliation. The Event Layer CI also exercises
load-induced partition splitting, recovery after a hard server restart and
loss of a tablet-hosting process in a replicated test cluster. The metadata
soak directly samples retained source records from the YDB partition tablet.
A separate live test confirms TTL cleanup below the partition start offset
and retention of records whose offsets still exist. Size the hottest
partition using stable slot counts, historical incarnations, split partitions,
other writers, source TTL and message retention, and
verify the actual production failure domains and recovery budget before
enabling writes. See the [Event Layer README](../../../internal/platform/event/README.md)
for commands, scope of evidence and migration constraints.

### v1.2.1 transaction and deployment boundary

`Publisher.WithinTransaction` passes an attempt-local `*event.Transaction`
with typed query parameters, materialized single-row reads, publication and
bounded native transactional batch reading. The native transaction stays in
the Publisher and remains under SDK lifecycle control. The scope invalidates
before completion. A native SDK negative control committed a state write via
`query.WithCommit()` despite a later callback error. The corresponding
protected YQL test rejected `COMMIT`. The boundary assumes trusted code and
driver defaults. Business modules still own event obligation, command receipts,
authorization and deterministic identities.

Fencing paths derive from the connected YDB database name. The ownership
table also holds a controller activation row. Replacement activation verifies
the known slots against actual stored ownership and requires the prior
activation's retirement. The same row fences positive slot writes from old
reconciler configurations. Upgrade requires a verified canonical inventory and
fencing binaries that predate this barrier. Readiness inspects both schemas and
does not stage events.

Pilot and production conditions are documented in the [Event Layer README](../../../internal/platform/event/README.md)
and [deployment runbook](../../../deploy/event/README.md). Keep target-cluster
telemetry, workload sizing and repeatable split evidence under target
settings, independent failure domains and coordinated backup/restore as
explicit gates. The local four-slot protected fixture observed a split,
verified both children and resumed after committed offsets.

## Normative M8 Event v1.2.1 baseline

The user directs v1.2.1 to be the baseline for subsequent M8 module integrations.
This freezes architectural invariants, not SDK patch versions or proven bug fixes.
Formal architecture/security review and merge follow the repository approval model;
this record is not an independent human review or authorization to deploy.

New or migrated event-producing mutations MUST use the protected Publisher in the
same native YDB SERIALIZABLE_RW transaction as authoritative state and applicable
command receipts. Keep the native transaction private; use typed query parameters
and attempt-scoped Exec, QueryRow, Publish and bounded ReadBatch. Never pass
arbitrary ExecuteOption values or commit from the business callback. Preserve one
nonempty batch per physical topic per attempt, SDK-managed writer lifecycle,
sequence numbers and retries. Keep one stable producer lane per replica and
canonical ownership/guard tables, generation checks, controller activation and
retirement barrier. No random production producer identity or independent
state/event commit. Stable event IDs and command idempotency remain module-owned.
Do not assume strict cross-replica event order or exactly-once external effects.

Keep domain code independent of protobuf and infrastructure. Modules own typed
payload contracts and event obligations, tenant/subject authorization, aggregate
revision, single-writer boundaries, receipt reconciliation and consumer recovery.
Consumers must not read another module's storage or acknowledge transactional
input outside the native transaction. Separate event type, identity and routing
from command identity and projection consistency. Do not introduce a second event
bus, generic outbox, producer pool or consumer framework without a new reviewed ADR.
Existing module outboxes remain until a separately reviewed cutover drains or
reconciles outstanding records; never silently dual-publish or discard them.

Evidence: final PR #78 head and main share tree
`4330c1cec4bd47a9278ddbb328d7829c74d265bf`; Event Layer CI run 46246447978
passed all four jobs. Verified on YDB 26.3.1.25 / Go SDK v3.157.1. The extended
30-minute soak (56,322 events, 16 retained source IDs) is reported in PR #77,
not an independently repeated production capacity test.

Next step: a single Resource Manager CreateResource vertical slice in a disposable
or staging environment. Preserve existing authorization, ownership and contract
semantics; do not activate production traffic or migrate Access as part of this
baseline decision. Production remains gated by actual workload SLOs, canonical
bootstrap inventory, telemetry and retained-source metrics, target failure domains,
coordinator failure, count-cap eviction and coordinated disaster recovery.
Table-only restore did not restore topic messages or consumer offsets in the
local drill. Record future changes to these invariants in a reviewed ADR.
