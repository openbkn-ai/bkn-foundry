# Trace rolling updates

The Deployment explicitly uses `RollingUpdate`, integer `maxUnavailable: 0`
and `maxSurge: 1`. `/health/ready` gates replacement availability. Reserve one
additional Pod's resources; a failed pull, failed startup/readiness or scheduling
constraint should keep the existing healthy replica while Kubernetes waits.

On Kubernetes 1.30+ the kubelet runs a native five-second `preStop.sleep` before
SIGTERM, allowing Service endpoint removal to propagate while the old process
still serves connections. The 40-second termination grace includes that delay
and the application's existing 30-second shutdown budget. The native hook needs
no shell in the distroless image. Kubernetes 1.23–1.29 remain render-compatible
without this hook; uninterrupted successful replacement is not certified there.
On 1.30–1.33 keep the default `PodLifecycleSleepAction` feature gate enabled.
See the [Kubernetes feature gate reference](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/).
Existing Pods do not acquire a hook retroactively: the first replacement from
an older Chart still terminates the old Pod without this delay. Plan that
transition separately; the continuity acceptance uses an already updated baseline.

This strategy does not establish cross-version database compatibility. Before
CE/EE switching, verify both images' embedded migration versions/checksums and
shared worker behavior. Use fixed images and a dedicated test database. Helm
rollback restores release resources, not database migrations. In particular an
image recognizing only `038` cannot read a database already migrated to `039`;
do not remove ledger entries to make it start (EE #445).

`make helm-lint` renders single- and multi-replica configurations and checks
strategy plus probes. Runtime acceptance must separately cover failed pulls,
failed readiness/startup, insufficient resources, success and timeout rollback.
Use real CE/EE images for schema and switch validation; an HTTP fixture alone
does not validate Enterprise entitlement, Kafka consumers or business workers.

Vega is a separate exception: its startup recovery currently marks all running
tasks interrupted without checking live process ownership. Do not apply this
Trace rollout policy to Vega until that overlap behavior is resolved. See deploy
issue #69 for the evidence, maintenance alternative and outstanding review.

## Scheduled historical archives

Existing installations retain manual archive behavior after an upgrade. For a
release with a MariaDB core store and a working archive object store, opt in by
setting `observability.archive.schedule.logsEnabled` and/or
`observability.archive.schedule.tracesEnabled`. Set `hourUTC` to an integer from
0 to 23 (default 2). The service checks at startup and every 15 minutes after
that hour, using the existing archive job store and worker. A run already
submitted that UTC day, including a manual run, satisfies the schedule. The
usual per-kind lock, retries and verified cleanup apply. Set the flags back to
`false` to stop new scheduled submissions. Existing runs remain recoverable.

The archive eligibility windows remain 30 days for logs and 7 days for Trace.
The schedule archives managed log records and completed Trace interactions,
including the spans linked to those interactions. Standalone spans without an
interaction and interactions retained by the archive policy stay online.

## Cold storage for unlinked technical spans

Roll out `observability.archive.coldSpans.readEnabled=true` to every Trace
reader with `retentionDays=0` first. Readers merge hot and cold spans by Trace
and Span ID using the existing authorization rules. After isolated validation,
set `retentionDays` explicitly to start hourly sweeps of raw spans whose
`startTime` is older than that many days and whose Trace ID has no current
MariaDB call fact. Already-linked and recent spans stay in hot storage for the
usual interaction archive flow.

Cold batches are compressed and content-addressed in the configured archive
object store. A sweep reads the object back and verifies its checksum, publishes
its searchable Trace ID catalog, then deletes only the frozen OpenSearch
versions. A late call fact can still include those cold spans in Trace detail,
Span browsing and interaction archive packages. Preserve the archive prefix,
object-store contents and the `bkn-trace-cold-spans-v1-*` catalog together. Stop
new cleanup with `retentionDays=0` and keep cold reads enabled after any sweep
has removed hot copies. Older readers lack cold lookup, so after enabling
cleanup a rollback must use a reader-capable build. The catalog is additive and
requires no MariaDB schema change or original SS4O index migration.

Track live documents and primary-store bytes separately during rollout.
OpenSearch removes frozen versions from search before background segment merge
releases their disk space. The sweeper does not force-merge a live index. The
isolated load test measures both values before and after a manual merge on its
disposable index. An interrupted sweep can be retried without losing an
unverified hot version or returning duplicate cold spans.
