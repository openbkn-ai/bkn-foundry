# bkn-connect

Connections to external systems. A connection holds an address, the way to
sign in and the credential; bkn-connect stores the credential encrypted and
hands it to a calling service of the platform for one call at a time. It does
not relay the call: the calling service talks to the external system itself.
The first user is the execution factory, for MCP servers. The design is in
bkn-docs: `docs/foundry/bkn-connect/design/issue-567-mcp-connection-design.md`.

| API | Prefix | Exposed | Callers |
| --- | --- | --- | --- |
| Public | `/api/bkn-connect/v1` | Ingress | a user's browser: the OAuth sign-in, the user's own credentials |
| Internal | `/api/bkn-connect/in/v1` | Cluster only | platform services, with `X-Service-Id` and `X-Service-Key` |

The internal API hands out credentials. The chart refuses an Ingress path that
would reach it.

So far the service starts, checks its keys and tables and answers
`/health/alive` and `/health/ready`; the APIs follow.

## Layout

```text
app/
  main.py       process entry: settings, database and table check, HTTP app
  config.py     settings from the environment and the key directory
  crypto.py     encryption of credentials, key ids, key rotation
  db.py         the five tables as the code sees them
  errors.py     error answers: error_code, message, trace_id
  tracing.py    trace id of a request, request log
  routes/       HTTP routes; internal.py holds the check of calling services
charts/bkn-connect/
tests/
```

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
| `CONNECT_LOG_LEVEL` | `info` | `debug`, `info`, `warning` or `error` |

A setting that is missing or wrong stops the start with one log line,
`bkn-connect cannot start: …`, that names the setting and never its value.

## Keys

`CONNECT_KEYS_DIR` holds files. On Kubernetes they are the entries of the
Secret `bkn-connect-keys` (`keysSecret` in `values.yaml`).

| File | Content |
| --- | --- |
| `secret-keys` | `<id>:<base64 of 32 bytes>`, several separated by commas. The first encrypts, all decrypt. The id is the first 8 hex digits of the key's SHA-256 and is checked at start. |
| `<service id>`, for example `agent-operator-integration` | that service's keys, separated by commas, each at least 32 characters |

Back the Secret up with the database. Without the keys the stored credentials
cannot be read, and every user has to enter them again.

`python -m app.crypto` prints a new `secret-keys` entry. Rotating takes two
restarts, because during a rolling restart the old pod cannot read what the new
one encrypts with a key it does not have:

1. Add the new entry at the end of the list and restart.
2. Move it to the front and restart. Credentials saved from then on use it.
3. Keep the old entry as long as a stored credential uses it (`f_key_id`).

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

`make test-integration` drops and creates the five tables, so it accepts only a
schema with `test` in its name.

In tests, credentials are the strings in `tests/conftest.py`'s `MARKS`. After
every test a fixture looks for them in the logs, the answers and the database,
where none may appear.
