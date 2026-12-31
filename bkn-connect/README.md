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

So far there is the internal API with fixed credentials (`static`):
[`docs/api/bkn-connect/internal.yaml`](../docs/api/bkn-connect/internal.yaml).
OAuth and the public API follow.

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
  errors.py          error answers: error_code, message, trace_id
  tracing.py         trace id of a request, request log
  routes/            HTTP routes; internal.py also checks the calling service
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
every test a fixture looks for them in the logs, the answers and the database,
where none may appear.
