# bkn-notify

In-app notification service. Services publish a notification to one or more
users through the internal API; Studio lists them under the bell through the
user API. The design is in bkn-docs:
`docs/foundry/bkn-notify/design/issue-3628-站内通知服务-技术设计.md`.

| API | Prefix | Exposed | Spec |
| --- | --- | --- | --- |
| User | `/api/notify/v1` | Ingress; any user token (OAuth or `bak_` API key) | [notifications.yaml](../docs/api/bkn-notify/notifications.yaml) |
| Internal | `/api/notify/in/v1` | Cluster only; callers are not authenticated | [internal.yaml](../docs/api/bkn-notify/internal.yaml) |

Notification types are listed in [kinds.md](../docs/api/bkn-notify/kinds.md).
The service can also remind recipients by email or Feishu. Each user turns a
configured channel on for themselves (`/api/notify/v1/settings/channels`, off
by default; todo reminders or everything). A publish queues the sends in its
transaction, and a worker in every replica claims them, skips what was read or
closed meanwhile, retries after 1, 5, 30 minutes and 2 hours, and sums up what
exceeds 20 messages per user and channel an hour. Only the fallback title and a
link leave the platform. Addresses are read from bkn-safe at send time.

The tables come from `migrations/bkn-notify`, run by data-migrator. The
supported database is MariaDB 10.10 or later: the search lowers text by a
`uca1400` collation, as the platform's bkn-agent migrations already require,
so on a MySQL server or an older MariaDB a list request with `q` fails.

Repeats merge on publish. Each occurrence is stored as its own row, under its
own dedup key; a new one whose source, kind, fallback title and link (the
fragment aside, the query included) match the recipient's newest unread, open,
non-todo notification counts one repeat more and hides that one
(`superseded_by`). Hidden rows are left out of every list, count and user
operation and are deleted at their own expiry. Publishes that may merge for
one recipient are serialised by a row of `bkn_notify_merge_lock` per
recipient and merge key; see `LockLatest` in `drivenadapter/mariadb`.

## Layout

```text
server/
  main.go               process entry: logging, signals
  boot/                 configuration and wiring; the only package that sees every layer
  domain/entity/        notification model and field rules (standard library only)
  domain/service/       use cases: publish, close, inbox operations, cleanup
  port/driver/          what the adapters that drive the service call
  port/driven/          what the service needs: store, token verifier
  driveradapter/api/    HTTP (gin)
  driveradapter/job/    daily cleanup, outbound sender
  driveradapter/metrics/ Prometheus counters at /metrics
  drivenadapter/mariadb/ store on MariaDB
  drivenadapter/memory/ store in memory, for tests
  drivenadapter/smtp/   email channel
  drivenadapter/feishu/ Feishu channel
  drivenadapter/safe/   recipients' addresses from bkn-safe
  drivenadapter/token/  Hydra and bkn-safe API key introspection, summary cache
```

`architecture_test.go` fails the build when a package imports against this
direction.

## Configuration

Environment variables; the chart sets them from `values.yaml`.

| Variable | Default | |
| --- | --- | --- |
| `NOTIFY_HTTP_ADDR` | `:8080` | |
| `NOTIFY_DB_HOST`, `NOTIFY_DB_USER` | | required |
| `NOTIFY_DB_PORT`, `NOTIFY_DB_NAME`, `NOTIFY_DB_PASSWORD` | `3306`, `openbkn` | |
| `NOTIFY_DB_TYPE` | | MariaDB or MySQL, anything else is refused; MySQL is a compatibility label only, the database must be MariaDB 10.10 or later |
| `NOTIFY_DB_MAX_OPEN_CONNS` | `20` | |
| `NOTIFY_HYDRA_ADMIN_URL` | `http://bkn-safe-hydra-admin:4445` | OAuth token introspection |
| `NOTIFY_BKN_SAFE_URL` | `http://bkn-safe:3000` | API key introspection |
| `NOTIFY_INTROSPECT_TIMEOUT` | `5s` | |
| `NOTIFY_SUMMARY_TOKEN_CACHE_TTL` | `30s` | summary route only; `0s` turns it off |
| `NOTIFY_RETENTION_DAYS`, `NOTIFY_TRASH_RETENTION_DAYS` | `90`, `30` | |
| `NOTIFY_CLEAN_INTERVAL`, `NOTIFY_CLEAN_BATCH` | `24h`, `1000` | |
| `NOTIFY_METRIC_SOURCES` | first-release sources | other sources are counted as `other` |
| `NOTIFY_LOG_LEVEL` | `info` | |
| `NOTIFY_STUDIO_URL` | | public Studio address; no channel is available without it |
| `NOTIFY_DEFAULT_LOCALE` | `zh-CN` | language of outbound messages (`zh-CN` or `en-US`) for a user whose settings hold none; saving a setting stores the request's `Accept-Language` |
| `NOTIFY_SMTP_HOST`, `NOTIFY_SMTP_FROM` | | both needed for email |
| `NOTIFY_SMTP_PORT`, `NOTIFY_SMTP_USER`, `NOTIFY_SMTP_PASSWORD` | `587` | 465 speaks TLS at once, other ports use STARTTLS when offered; no user, no authentication |
| `NOTIFY_FEISHU_APP_ID`, `NOTIFY_FEISHU_APP_SECRET` | | both needed for Feishu |
| `NOTIFY_FEISHU_BASE_URL` | `https://open.feishu.cn` | |

## Tests

```bash
make test                     # no external services
make lint
BKN_NOTIFY_TEST_MYSQL_DSN='root:pass@tcp(127.0.0.1:3306)/notify_test' make test-integration
```

The integration tests create the tables from the migration in the given
schema, so point the DSN at a disposable one on MariaDB 10.10 or later. They
check the publish/close locking in both orders, that a deadlock is retried,
and that concurrent publishes of one merge key build one chain of repeats.
