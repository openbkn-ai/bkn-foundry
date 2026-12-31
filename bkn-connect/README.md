# bkn-connect

Connections to external systems. A connection holds an address, the way to
sign in and the credential; bkn-connect stores the credential encrypted and
hands it to a calling service of the platform for one call at a time. It does
not relay the call: the calling service talks to the external system itself.
The first user is the execution factory, for MCP servers. The design is in
bkn-docs: `docs/foundry/bkn-connect/design/issue-567-mcp-connection-design.md`.

| API | Prefix | Exposed | Callers |
| --- | --- | --- | --- |
| Public | `/api/bkn-connect/v1` | Ingress | Studio, with the access token of the signed-in user |
| Internal | `/api/bkn-connect/in/v1` | Cluster only | platform services, with `X-Service-Id` and `X-Service-Key` |

The internal API hands out credentials. The chart refuses an Ingress path that
would reach it.

Both are described in [`docs/api/bkn-connect`](../docs/api/bkn-connect/):
`connections.yaml` and `internal.yaml`. So far there are fixed credentials
(`static`); OAuth follows.

A connection has no permissions of its own. Whoever may view or modify the
resource that uses it, for example the MCP server, may view the connection or
replace its credential. bkn-connect asks bkn-safe with every request and keeps
nothing; when it gets no answer, the request fails with 503.

## Layout

```text
app/
  main.py            process entry: settings, database and table check, HTTP app
  config.py          settings from the environment and the key directory
  crypto.py          encryption of credentials, key ids, key rotation
  rekey.py           command: encrypt what is stored with the first key
  db.py              the five tables as the code sees them, transactions
  connections.py     creating, changing and finding a connection
  references.py      which resources use a connection; deleting with the last one
  material.py        handing out a credential, and what became of it
  state.py           ready, incomplete or invalid, and why
  auth_types/        one entry per way to authenticate
  resource_types.py  one entry per kind of resource that uses connections
  caller.py          who is signed in, for the public API
  authz.py           what that user may do with which connections
  peers.py           requests to Hydra and bkn-safe
  audit.py           records for the platform's audit
  locale/            texts that people read
  errors.py          error answers: error_code, message, trace_id
  tracing.py         trace id of a request, request log
  routes/            HTTP routes: public.py, and internal.py, which also checks the calling service
charts/bkn-connect/
tests/
```

A new way to authenticate or a new kind of resource is an entry in
`auth_types/` or `resource_types.py`; the other modules do not ask which one
they are dealing with.

The tables come from `migrations/bkn-connect`, run by data-migrator. The
service does not create or change tables; it does not start when one is missing.

## Configuration

Environment variables; the chart sets them from `values.yaml`.

| Variable | Default | |
| --- | --- | --- |
| `CONNECT_KEYS_DIR` | | required; the directory with the keys, see below |
| `RDSHOST`, `RDSUSER` | | required |
| `RDSPORT`, `RDSDBNAME` | `3306`, `openbkn` | |
| `RDSPASS` | | |
| `CONNECT_HOST`, `CONNECT_PORT` | `0.0.0.0`, `8080` | |
| `CONNECT_PUBLIC_URL` | | public address of the platform's gateway, for OAuth callbacks |
| `CONNECT_STUDIO_URL` | | public address of Studio |
| `CONNECT_HYDRA_ADMIN_URL` | `http://bkn-safe-hydra-admin:4445` | checks access tokens |
| `CONNECT_SAFE_URL` | `http://bkn-safe:3000` | permissions, names of accounts |
| `CONNECT_LOG_LEVEL` | `info` | `debug`, `info`, `warning` or `error` |
| `BKN_AUDIT_KAFKA_BROKERS` | | unset, nothing is recorded for the audit |
| `BKN_AUDIT_KAFKA_USERNAME`, `BKN_AUDIT_KAFKA_PASSWORD` | | required with brokers; SASL PLAIN |
| `BKN_AUDIT_ENVIRONMENT` | | required with brokers; `development`, `test`, `staging` or `production` |

A setting that is missing or wrong stops the start with one log line,
`bkn-connect cannot start: …`, that names the setting and never its value.

## Audit

Creating and deleting a connection and replacing its credential are recorded in
the platform's audit, over the Kafka topic `openbkn.audit.v1`; so is a
replacement that was refused for lack of permission. A record names the
connection and the account, and never says anything about the credential.
Records are sent after the change is made: one that Kafka does not take within
10 seconds is lost, does not fail the request, and leaves a line
`audit record lost: …` in the log.

## Keys

`CONNECT_KEYS_DIR` holds files. On Kubernetes they are the entries of the
Secret `bkn-connect-keys` (`keysSecret` in `values.yaml`).

| File | Content |
| --- | --- |
| `secret-keys` | `<id>:<base64 of 32 bytes>`, several separated by commas. The first encrypts, all decrypt. The id is the first 8 hex digits of the key's SHA-256 and is checked at start. |
| `<service id>`, for example `agent-operator-integration` | that service's keys, separated by commas, each at least 32 characters |

Back the Secret up with the database. Without the keys the stored credentials
cannot be read, and every user has to enter them again.

`python -m app.crypto` prints a new `secret-keys` entry. Do not put it first right
away: during a rolling restart the old pod cannot read what the new one
encrypts with a key it does not have. Calls go on during all four steps:

1. Add the new entry at the end of the list and restart.
2. Move it to the front and restart. Credentials saved from then on use it.
3. When no old pod is left, encrypt the stored credentials with it:
   `kubectl exec deploy/bkn-connect -- python -m app.rekey`. The command can be
   stopped and repeated. It ends with exit code 1 and the number of credentials
   that still use another key, if there are any.
4. Only when it reports none, remove the old entry and restart.

A credential whose key is missing is not changed. Its connection shows
`key_missing` until the key is back or the credential is entered again.

A service key is rotated in the same way: list both, restart, change the
calling service, remove the old one and restart.

Keys are read at start only.

## Tests

Python 3.12.

```bash
python3.12 -m venv .venv && . .venv/bin/activate
pip install -r requirements.lock -r test-requirements.lock
make lint
make test              # no external services
make test-chart        # helm required

docker run -d --rm --name connect-test-db -p 127.0.0.1:33317:3306 \
  -e MARIADB_ROOT_PASSWORD=pw -e MARIADB_DATABASE=bkn_connect_test mariadb:11.4
BKN_CONNECT_TEST_DSN='mysql+pymysql://root:pw@127.0.0.1:33317/bkn_connect_test?charset=utf8mb4' \
  make test-integration
```

`make test-integration` runs all tests on MariaDB, with those added that need
its row locks. It drops and creates the five tables, so it accepts only a schema
with `test` in its name.

In tests, credentials are the strings in `tests/conftest.py`'s `MARKS`. After
every test a fixture looks for them in the logs, the answers, the database and
the audit records, where none may appear. Hydra, bkn-safe and Kafka are stood in
for by `Platform` in the same file.
