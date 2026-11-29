# Event v1.2.1 deployment and recovery

The Event Layer owns two YDB row tables. Release engineering applies
`schema.yql` against the target database using a schema administrator.
Run the migration before starting publishers or reconciliation. Reapplying
the migration preserves rows. Verify schema compatibility and grants
independently because `IF NOT EXISTS` leaves an existing schema intact.

```sh
ydb -e "$YDB_ENDPOINT" -d "$YDB_DATABASE" yql -f deploy/event/schema.yql
```

Use dedicated, short-lived YDB credentials with TLS. Verify effective and
inherited permissions through negative and positive staging tests.

| Identity | Permissions |
|---|---|
| Migration administrator | Create and describe both tables, manage ACLs, audit restores |
| Reconciler | Database connect plus SELECT and UPDATE ROW on `replica_owners` |
| Publisher | Database connect, describe both fencing tables, SELECT on owners, SELECT/UPDATE ROW on guards, module-owned state access and write access to configured topics |
| Consumer | Its own consumer and projection permissions |

Run one reconciler configuration per StatefulSet. The publisher and reconciler
derive `replica_owners` and `replica_publication_guards` from the absolute
database path reported by the connected driver. Use the same authoritative
fencing database when deployments share a physical topic and potentially
share producer identities. Where that is impossible, isolate producer
identities or topics. Both fencing tables require row storage, the `replica`
primary key, non-null fencing columns of the documented types, and TTL disabled.

## Provision and roll out

1. Create the example StatefulSet at zero replicas. Resolve the real
   StatefulSet UID from its API object and supply it to both manifests
   through the trusted deployment pipeline. Pod UID, Pod name and namespace
   come from the Downward API. The publisher has no Kubernetes API token. Verify DNS and network reachability
   to every YDB endpoint advertised by Discovery, and to the Kubernetes
   API from the reconciler.
2. Configure `slots` as the range from ordinal zero through the largest
   ordinal that can ever hold ownership for this incarnation. Keep this
   maximum in deployment records after scale-down. Expand Role resource
   names and the configured range before scaling beyond it. Each configured
   slot is reconciled independently in a bounded transaction.
3. Build the reconciliation image from the repository. Put the approved
   YDB root bundle into the build context as `ca-certificates.crt`. The
   image exposes this bundle via `SSL_CERT_FILE`. Kubernetes supplies its
   service account CA separately.

   ```sh
   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$CONTEXT/event-reconciler" ./cmd/event-reconciler
   docker build -f deploy/event/Dockerfile -t "$RECONCILER_IMAGE" "$CONTEXT"
   ```

4. Apply `reconciler.yaml` with rendered names, UID, endpoint, image and
   credentials. Supply the writer token at `YDB_TOKEN_FILE` through the
   deployment's credential provider. The process rereads projected tokens.
   Kubernetes authentication uses the service account token, CA and named
   GET permissions. Roll the deployment after changing its ConfigMap.
5. Start publisher replicas. Before accepting commands, bind to the
   process's own UID and run `Publisher.CheckReadiness`. Register the
   check with the platform health composition on `/readyz`. Retry startup
   binding within the startup budget while the reconciler assigns ownership.
   Stop admitting requests on SIGTERM, allow bounded work to drain and
   close the YDB driver. Choose grace and readiness budgets consistent with
   caller deadlines and the service SLO. The publisher manifest is a
   composition example for a future business module.
6. Verify the release configuration against a disposable environment.
   The smoke fixture exercises the packaged reconciler, dedicated YDB grants,
   TLS, and StatefulSet recreation.

   ```sh
   bash internal/platform/event/testdata/reconciler-smoke.sh
   ```

7. For recreation, include the prior active incarnation and its full historical
   slot range in the new configuration. Retain evidence of all other
   predecessors. The reconciler retires supplied slots after Kubernetes
   confirms the old controllers are gone. Before activating a replacement in
   YDB, it checks stored slots for unretired predecessors or ranges that are
   too small. The active-incarnation row uses a reserved key in
   `replica_owners`. Every positive slot reconciliation also reads this row
   within its transaction, so a stale configuration cannot create another
   slot for a replaced controller. If retirement is interrupted, repeat with
   the same inventory. Open traffic after the new bindings are ready.
8. For upgrade from v1.2, establish that the canonical ownership table contains
   all prior slots and generations, including historical ordinals. Stop older
   reconcilers and fence their credentials before using the activation barrier.
   If an earlier deployment used alternate fencing paths or any history is
   missing, keep publisher admission stopped until storage and credentials
   have been reconciled. An empty canonical table is only authoritative for
   an audited fresh deployment. Set `bootstrap: true` only after that audit
   or after reconciling the canonical legacy history. Reset it after the first
   activation. Preserve tombstones and the activation row
   when returning to an older configuration.

Pod replacement in a StatefulSet reuses the producer prefix and advances
the generation. A deleting or absent Pod clears the active binding.
Scale-up can fill a vacant slot with a new UID and another generation.
A deleted, deleting or replaced StatefulSet leaves a terminal tombstone.
Deleting Kubernetes objects or losing API access alone cannot revoke
YDB access. If observations fail, reconciliation preserves the last
committed binding and reports failure. The maximum stale-owner interval
therefore depends on Kubernetes observation availability and the workload
fencing policy. A security incident requires revocation of the affected YDB
credentials as well as workload isolation. A compromised process with
direct writes to business state or topics can bypass the library.
A Pod UID and a Producer ID identify instances and sources and confer no
cryptographic authentication. Restrict workload creation and mutation
permissions in publisher namespaces.

## Operational response

- **Retire or decommission.** Stop command admission and drain. Keep the
  reconciler and its Role active until ownership rows are vacant after
  scale-down or terminal after StatefulSet deletion. Verify the generation
  on every authorized ordinal before removing the reconciler and revoking
  credentials. A former process with an admitted transaction must conflict
  with the retirement. Durable rows and guard revisions stay in YDB.
- **Recover ownership after a restore.** Stop command admission and drain.
  Stop old reconcilers, isolate all old publishers and consumers, and revoke or
  rotate obsolete credentials before restoring fencing state. Confirm admitted
  transactions have resolved or are fenced. Choose a common cut for business
  rows, command receipts, both fencing tables, topic data, producer sequence
  metadata and consumer offsets. YDB backup collections cover tables. Establish
  a separate supported recovery mechanism for topic data, sequence metadata and
  consumer offsets on the target service. Keep consumers stopped until receipt,
  event and offset reconciliation is complete. Restore into an isolated
  environment first. Preserve or reconstruct terminal tombstones and activation
  history. If continuity cannot be proven, use fresh workload identities and
  a new StatefulSet incarnation after fencing the old credential set, with a
  reviewed replay and deduplication plan. Never re-enable an older active
  binding or reset a generation while its previous identity can still write.
  Compare receipt fingerprints and IDs, exact topic contents and per-partition
  consumer positions before enabling traffic. Production restore coverage and
  the coordinated recovery drill remain release gates.
  In the local YDB 26.3.1.25 drill, `tools dump` captured data for business
  state, receipts and both fencing tables. A tables-only restore reproduced all
  four rows including the terminal owner generation and guard revision.
  The topic export contained creation metadata and ACL. CLI 2.27.0
  rejected the exported topic definition during a combined restore. The CLI
  bundled with the server image (2.33.0) restored the schema and consumer.
  The original topic had end offset 1 and committed offset 1. The restored
  topic had both offsets at zero. Producer sequence continuity and a
  coordinated restore require a separate supported recovery mechanism.
- **Ownership rejection or node failure.** Inspect Kubernetes object and
  reconciler availability, UID and generation for the slot, effective ACLs
  and the previous authorized process. Restore trusted observation and
  verify a handoff from YDB before resuming command traffic.
- **Lane saturation.** Compare wait, acquisition failures, native
  transaction duration and writer initialization latency. Shorten
  callbacks and evaluate topic throttling, conflicts and skew. Scale
  stable slots only after a service SLO and realistic load test.
- **Ambiguous commit.** Read the durable command receipt with the original
  command identity and fingerprint. The module decides how to reconcile
  an absent or pending receipt and retries with the same logical event
  IDs. Inspect transaction conflicts and timeouts. A staged event counter
  is not evidence of a committed business operation.
- **Topic incompatibility.** Inspect active partition coverage, retention
  and quotas. Verify topic layout, permissions and transactional writes
  with equivalent credentials against dedicated test topics. Readiness
  checks metadata without sending synthetic events or mutating the guard.
- **Producer growth or consumer lag.** Compare creation rate against rollout
  and restart history, check retained count from supported YDB metrics,
  and investigate unexpected writer identities. Configure lag alerts in
  the consumer's owning service using the consumer SLO.

## Monitoring and capacity

Use the supported YDB Prometheus exporter and a scoped scrape target.
In the local 26.3.1.25 node exporter at `/counters/prometheus`, the
observed counters include `PQ_SourceIdCreated` and `PQ_WriteError` with
`counters="tablets",type="PersQueue",category="app"`,
`Issues_YQL:KIKIMR_LOCKS_INVALIDATED{counters="kqp"}`, and the
`Transactions_Pure_ServerDurationMs` histogram. `LatencyMs` and `infly`
are available with `counters="grpc",subsystem="serverStats",stream="StreamWrite"`.
These stream series aggregate the node without topic labels. The creation
counter is node level and cannot supply retained-per-partition counts. Confirm the
deployment's aggregation and labels before enabling the example rules.
Configure the [supported YDB monitoring](https://ydb.tech/docs/en/reference/observability/metrics/)
and check all topic, partition and stream series at the actual cluster.
Where retained-count telemetry is missing, inventory stable deployment
slots and historical incarnations, then work with the YDB operator to
validate retained counts through supported monitoring. The test harness
can sample a disposable partition tablet. The production code makes
no calls to HTML monitoring pages.

Budget each hot partition for the active slots across all writers plus
historical incarnations and retired slots until eviction, split parents
and children, external writers, and YDB internal records. The YDB
recommendation of roughly 100,000 sources in 14 days per partition is
planning guidance. Verify effective Source ID lifetime and caps and use
an explicit margin. M8 example warning/critical planning thresholds are
50,000/80,000, subject to cluster evidence. Report actual retained count
separately from source creation.

Publish and transaction snapshots expose staged counts, confirmed
DoTx outcomes, explicit ambiguous commit responses, explicit commit
conflicts, handoffs, retirements, ownership rejection and lane use/wait.
Counters are cumulative per process. A successful no-op DoTx can avoid a
commit RPC. An aborted commit response is an observed commit-stage
conflict, and an explicit UNDETERMINED response is a lower bound on
unknown outcomes. Handoff metrics count direct active UID replacements
and retirement metrics count confirmed transitions to vacancy or a
terminal tombstone. Service telemetry should integrate these snapshots
and SDK timing hooks. No OpenTelemetry MeterProvider, TracerProvider or
exporter is configured in the existing production Go composition. The Event
package exposes its snapshots without installing global providers. Publisher
export and latency histogram observations require an approved service-side
provider. Supply `event.TimingObservers` to the Transactor constructor to
record individual lane wait and end-to-end SDK transaction observations in
seconds. Export snapshot counters and lane gauges through the composition's
meter. A duration includes all SDK attempts for one call. Use bounded labels
and exclude workload UIDs, producer identities, tenants and event IDs.
The reconciler exposes `/readyz` and `/metrics`
on its pod health port with reconciliation error count and last successful
timestamp. Freshness expires after 45 seconds without a successful cycle.
Inventory and retirement failures include their stage in logs. Readiness loss
does not revoke YDB publication rights.

Supply a cluster-specific `m8_ydb_producer_creations_per_second_budget` per
scrape job to enable the example churn alert. Use a separate retained-source
gauge with verified exporter labels for the 50,000/80,000 M8 planning budgets
or a ratio against a configured budget. Check the target exporter before
enabling retained-source thresholds.

Keep one lane. Measure end-to-end service time and shared partition
contention before setting capacity. The event limits are 512 KiB
serialized envelope, 100 events and 8 MiB per call by default. Several
topics can be staged per transaction. Its owner must budget total state
and event bytes, time, and retry cost across all topics.

## Resource Manager cutover evidence

Keep application ingress closed during a change of publication mode. Record
the authoritative database and table prefix, build and config digests, all
legacy writers including jobs outside Kubernetes, all native replicas and
the consumer inventory in the release record. Drain legacy Organization
create and verify there are no outstanding transactions or eligible
legacy writers. Keep unrelated legacy producers running only if operations
can prove the admission switch excludes Organization create everywhere.

Run the read-only inventory under an approved account. Substitute the
reviewed Resource Manager table prefix into the pragma and retain the result
with the release record. Run before and after drain and investigate changes.

```sh
{ printf 'PRAGMA TablePathPrefix("%s");\n' "$APPROVED_RM_TABLE_PREFIX"
  cat deploy/event/resource-manager-outbox-inventory.yql
} | ydb -e "$YDB_ENDPOINT" -d "$YDB_DATABASE" yql -f /dev/stdin
```

| Event | Producer | Physical table | Delivery evidence |
|---|---|---|---|
| `resource.created.v1`, `resource.updated.v1`, `resource.state_changed.v1` | Resource Manager catalog | `m8-resource-manager/outbox` | JSON, tenant partition key, initially `PENDING`, zero attempts |
| `group_affiliation.changed.v1`, `group_affiliation.removed.v1`, `environment_binding.changed.v1`, `environment_binding.removed.v1` | Resource Manager relationship/catalog mutations | Same | Initially `PENDING` |
| `organization_relationship.created.v1`, `organization_relationship.updated.v1`, `organization_relationship.closed.v1` | Resource Manager organization relationship catalog | Same | Initially `PENDING` |
| `org_structure.changed.v1` | Resource Manager OrgUnit snapshot commit | Same | JSON, tenant/organization partition key, initially `PENDING` |

The repository establishes the producers and initial status. Deployed
pending counts, relays, subscriptions, retries, retention and downstream
ordering guarantees need evidence from the deployment and consumer owners.
Preserve all historical rows. Existing receipts must prevent republishing
a previously committed creation. Require an acknowledged consumer baseline,
a decision for each historical pending Organization creation, and a durable
cutover record before opening native ingress. Record the source state
watermark and consumer offsets when the baseline is captured. Check one
publication strategy per deployed writer. A deployment unable to establish
these conditions cannot open production ingress.

For rollback close native admission and drain, fence the obsolete native
writers, and reconcile successful commands against receipts and native
consumer checkpoints. Preserve existing native messages and current
receipts. Open legacy only after consumers accept the resulting boundary
and all native writers are proven stopped or fenced. The isolated fixtures
exercise legacy receipt replay and native restart. Mixed fleet exclusion and
rollback with independently deployed consumers remain release gates.

## Credentials and shutdown

Update projected secret files by atomic rename or the platform's atomic
secret volume update. Use a controlled rolling Pod replacement for Resource
Manager's YDB token, introspection client secret, server certificate and
private CA bundles. Their current composition reads them at startup.
Maintain authorization for the old and new credential during overlap only
as approved by the operator. Verify readiness and a scoped command using
the replacement, then revoke the retired credential and verify rejection.
SpiceDB/Access transport credentials rotate in the Access deployment.
Certificate expiration monitoring and credential-provider verification are
release gates. Do not copy credential contents into logs or release evidence.

Resource Manager closes Organization command admission and readiness in its
last-started Fx hook. HTTP and gRPC drain before storage. The Fx budget is
25 seconds and the example Pod termination grace is 30 seconds. HTTP closes
remaining connections on shutdown timeout, and gRPC waits for handlers after
forced transport stop. A timeout can leave a submitted commit ambiguous.
Retry with the same command identity and fresh authorization.

## Recovery evidence and ownership

| Component | Owner | Recovery boundary and evidence |
|---|---|---|
| Resource rows, receipts and OrgUnit heads/snapshots | Resource Manager | Restore a common authoritative YDB cut. Verify receipt fingerprints, IDs, snapshots and revisions. The prior drill demonstrated table recovery. |
| Owners, guards and tombstones | Event operations | Restore a common cut, isolate old workloads and revoke old credentials first. Audit previous incarnations before activating a new one. |
| Topic data, producer sequences and consumer offsets | Event operations and consumer owners | Verify separately on the deployed YDB version. The previous local drill restored topic definition and consumer registration with zero offsets and missing messages. |
| Access projection and checkpoints | Access | Stop serving decisions until policy head and authoritative RM snapshots are reconciled. Rebuild graph and re-certify checkpoints if graph state was lost. |
| Historical actor, event ID, time and initial resource snapshot | Resource Manager and audit owner | Current state and receipts alone cannot reconstruct historical facts. Determine required retention and integrity before production. |

Set RPO and RTO with the component owners. Until a coordinated drill
demonstrates a common cut, no production recovery objective is verified.
Use a new topic and deliberate offset reset only after writers are fenced and
consumers accept the authoritative baseline. Retain the gap in audit
evidence instead of creating replacement events with invented identities.

Run the Organization-specific restore experiment on a disposable cluster
with the pinned YDB image. It compares the source and restored resource,
receipt and head, measures Topic offsets, and verifies that a retired slot
cannot bind after replacement activation. It uses a new prefix in the same
local YDB instance. An independent failure domain, credential revocation,
consumer rebuild and production RPO/RTO require a coordinated environment.

```sh
M8_RM_STAGING_RECOVERY=1 bash deploy/event/resource-manager-auth-staging.sh
```

The YDB CLI's [export file structure](https://ydb.tech/docs/en/reference/ydb-cli/export-import/file-structure)
describes Topic definition export. Test the actual [backup and restore mechanism](https://ydb.tech/docs/en/concepts/backup)
available in the deployed version before relying on delivery history or
consumer position.

## Resource Manager network-path workload

The staging script can exercise independent service processes against the
real TLS, identity fixture, AuthZEN, SpiceDB and YDB path. It checks exact
resource, OrgUnit head, receipt and event ID sets. It counts publication
sources observed in messages. Retained-sequence metadata still requires
server-side measurement. Choose 1, 2 or 4 publisher processes,
up to 64 clients, and a duration up to 30 minutes.

```sh
M8_RM_STAGING_LOAD_DURATION=8m M8_RM_STAGING_LOAD_REPLICAS=2 \
  M8_RM_STAGING_LOAD_CLIENTS=8 bash deploy/event/resource-manager-auth-staging.sh
```

CI exercises a one-minute run. Independent Tenant workloads, bursts,
credential revocation and replica replacement under sustained traffic
require additional scenarios. Keep commands and events per second distinct
from internal publish attempts and staged messages. Deployment-specific
SLOs need an approved traffic profile and measurements in that environment.
