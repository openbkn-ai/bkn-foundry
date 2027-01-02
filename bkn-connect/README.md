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
| Internal | `/api/bkn-connect/in/v1` | Cluster only | platform services, with `X-Service-Id` and `X-Service-Key`; for `oauth_personal` also with the token of the user they act for |

The internal API hands out credentials. The chart refuses an Ingress path that
would reach it.

Both are described in [`docs/api/bkn-connect`](../docs/api/bkn-connect/):
`connections.yaml` and `internal.yaml`. There are fixed credentials (`static`)
and OAuth, with one account for all callers (`oauth_shared`) or one for each
user (`oauth_personal`).

A connection has no permissions of its own. Whoever may view or modify the
resource that uses it, for example the MCP server, may view the connection or
replace its credential. Signing in for oneself needs no permission once the
resource is published. bkn-connect asks bkn-safe with every request and keeps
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
  outbound.py        requests to addresses that others have named
  oauth/             finding the authorization server (discovery.py, challenge.py),
                     becoming its client (registration.py, client.py, setup.py),
                     signing in (flow.py), what users have authorized (grants.py),
                     the token for one call, renewed when it is due (tokens.py)
  auth_types/        one entry per way to authenticate
  resource_types.py  one entry per kind of resource that uses connections
  caller.py          who is signed in, and for whom a service of the platform calls
  authz.py           what that user may do with which connections
  peers.py           requests to Hydra and bkn-safe
  notices.py         telling those who can help when calls fail, over bkn-notify
  daily.py           what is looked after once a day
  audit.py           records for the platform's audit
  locale/            texts that people read
  errors.py          error answers: error_code, message, trace_id
  tracing.py         trace id of a request, request log
  routes/            HTTP routes: public.py and oauth.py, and internal.py, which also checks the
                     calling service
charts/bkn-connect/
tests/
  mock_provider/     an MCP server with its authorization server, also as a process of its own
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
| `CONNECT_STUDIO_URL` | | public address of Studio, where users go after signing in |
| `CONNECT_INTERNAL_HOSTS` | | where OAuth requests must not go, see below; the chart sets `*.svc,*.cluster.local` |
| `CONNECT_CLIENT_METADATA_DOCUMENT` | `false` | `true` publishes the platform's description as an OAuth client; needs an https `CONNECT_PUBLIC_URL` |
| `CONNECT_HYDRA_ADMIN_URL` | `http://bkn-safe-hydra-admin:4445` | checks access tokens |
| `CONNECT_SAFE_URL` | `http://bkn-safe:3000` | permissions, names of accounts, AppKeys, credentials of background runs |
| `BKN_NOTIFY_URL` | | address of bkn-notify, for example `http://bkn-notify:8080`; unset, nobody is told when calls fail |
| `CONNECT_LOG_LEVEL` | `info` | `debug`, `info`, `warning` or `error` |
| `BKN_AUDIT_KAFKA_BROKERS` | | unset, nothing is recorded for the audit |
| `BKN_AUDIT_KAFKA_USERNAME`, `BKN_AUDIT_KAFKA_PASSWORD` | | required with brokers; SASL PLAIN |
| `BKN_AUDIT_ENVIRONMENT` | | required with brokers; `development`, `test`, `staging` or `production` |

A setting that is missing or wrong stops the start with one log line,
`bkn-connect cannot start: …`, that names the setting and never its value.

## OAuth

OAuth needs `CONNECT_PUBLIC_URL` and `CONNECT_STUDIO_URL`. Without them nothing
of it can be set up, and `redirect_uri` of a connection is null.

An administrator names the authorization server and the client, then signs in
for all (`oauth_shared`) or leaves that to the users (`oauth_personal`). The
rules are those of the MCP specification of 2026-07-28; an authorization server
has to use https and support PKCE with S256. There are three ways to become a
client: entering one that was registered by hand, registering automatically
(RFC 7591), and the platform's own description, whose address is then the client
id. The last one is off by default, because the authorization server has to be
able to read that address.

`<CONNECT_PUBLIC_URL>/api/bkn-connect/v1/oauth/callback` is where users come
back. When the public address changes, nobody can sign in at a connection
until an administrator has entered the new address at the authorization server
and saved the client again. Authorizations that exist go on.

Another authorization server or client id ends every authorization of the
connection. The administrator is told how many before it happens.

Nothing is stored between leaving and coming back. What is needed then is in
`state`, encrypted with the first of the `secret-keys`; it is valid for 10
minutes, and only in the browser with the matching cookie. The request log
leaves out queries, as the one of the callback has the code in it. The log of a
gateway in front may have it: the code cannot be used without what is in
`state`.

### Handing out tokens

A calling service asks for the credential of every call and gets the access
token as a header. With `oauth_personal` it passes on the token of the user it
acts for: the sign-in token, an AppKey (`bak_…`) or the credential of a
background run (`bex_…`, only together with the knowledge network it was issued
for). An account id proves nothing and is not looked at. Without a user who can
be verified and whose account is enabled the answer is 409 `IDENTITY_MISSING`,
also for the token of an application.

A token is renewed one minute before it expires, and when the calling service
reports that the external system answered 401. Where the authorization server
does not say how long a token lasts, it is used until then. Without a refresh
token it is used to its end.

Many authorization servers take an authorization back when a refresh token is
used twice. So one request renews a grant while the others wait, in all
replicas: `f_lock_until` is set with a conditional update, for 30 seconds, and
no request to a server is sent later than 15 seconds after that. The clocks of
the replicas may differ by a few seconds, not more. If the one request gets no
token, those that waited fail with it.

| What the authorization server says | The authorization | The calling service gets |
| --- | --- | --- |
| no answer, a status of 500 or above | stays | 502 `IDP_UNREACHABLE`; the next call tries again |
| `invalid_grant`, or what some servers say instead | ends | `oauth_personal`: 409 `AUTHORIZATION_REQUIRED` with the address where the user signs in; `oauth_shared`: 409 `CREDENTIAL_INVALID` |
| `invalid_client` | stays | 409 `CREDENTIAL_INVALID`; the connection shows `client_rejected` until a token is given out again or the client is replaced |
| anything else | stays | 502 `IDP_UNREACHABLE` with the reason `refused` or `unusable_answer` |

When the external system asks for more scopes (403, `insufficient_scope`),
they are requested as well the next time somebody signs in. Until then the token
is still used for all other calls.

Once a day, for the first time ten minutes after the start, the authorizations of
users who no longer exist are deleted, and notices that are solved but still open
are closed. Every replica does this; doing it twice changes nothing.

### Where requests may go

Addresses come from administrators and from external servers. `outbound.py`
resolves a name once, checks every address it gets, and connects to exactly
that one. It refuses this machine, link-local addresses, the metadata services
of clouds and what `CONNECT_INTERNAL_HOSTS` lists: names (`mariadb`), all names
under a domain (`*.svc`) and networks (`10.96.0.0/12`), separated by commas. A
short name counts as the full name it resolves to. Names do not cover addresses
that are entered as numbers: add the service and pod networks of the cluster
for those. Other private networks are allowed, as most companies have their
servers there.

Redirects are not followed, an answer may have 1 MiB, and a request ends after
15 seconds, finding the address included. Proxy settings of the environment are ignored: a proxy would resolve
the name again. An authority of the company's own is added with `SSL_CERT_FILE`,
which replaces the built-in list; or turn off checking for one connection.

All of this is about the requests of bkn-connect itself. Calls to the external
system are made by the calling service.

## Notifications

A call in the background, by a schedule or a program with an AppKey, has nobody
who reads its error. So when a call fails for want of something that a person can
do, bkn-connect also tells that person, over bkn-notify: users about their own
authorization, administrators about a shared one, a fixed credential or the OAuth
client. The six kinds, with their recipients and links, are in
[`docs/api/bkn-notify/kinds.md`](../docs/api/bkn-notify/kinds.md). They have the
name of the connection in them, which is that of the MCP server, and nothing else.

- Only failed calls do this, and users who cannot sign in because the client is
  rejected. Nothing is looked for in advance, and nobody is told that an
  authorization will expire.
- Nobody is told about calls with a draft, tests (`purpose: test`), calls without
  a user who can be verified, other 403 answers, an authorization server that
  cannot be reached and a missing encryption key.
- It is one notice per problem and UTC day, however many calls fail in however many
  replicas, until the problem is solved. Signing in again makes the next failure
  another problem, and so does a passed test or a client that is accepted again;
  renewing a token does not.
- It is closed when the problem is solved, or the resource is deleted or no longer
  published.

No request waits for this. One thread in each replica does it, and reads from the
database what is wrong now, so it does not matter in which order things arrive.
`t_connection_notice` has the notices that are not closed. They are written there
before they are sent; what bkn-notify did not take is sent again with the next
failed call, and what it did not close is closed by the daily work, which also
deletes what is older than 90 days. Each time there is a line
`the notices of connection … are not up to date: …` in the log.

## Audit

Creating and deleting a connection, replacing its credential, saving its OAuth
client, authorizing and revoking are recorded in the platform's audit, over the
Kafka topic `openbkn.audit.v1`; so are those that were refused for lack of
permission. A record names the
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

One of these tests sends 20 calls at a time to two processes when a token is
due, and checks that the authorization server is asked once. It does so 5 times.
After changes to `oauth/tokens.py` or `oauth/grants.py`, run it more often, with
the same `BKN_CONNECT_TEST_DSN`: `make test-refresh-race COUNT=100`.

`make test-integration` runs all tests on MariaDB, with those added that need
its row locks. It drops and creates the five tables, so it accepts only a schema
with `test` in its name.

In tests, credentials are the strings in `tests/conftest.py`'s `MARKS`. After
every test a fixture looks for them in the logs, the answers, the database, the
notices and the audit records, where none may appear. Hydra, bkn-safe, bkn-notify
and Kafka are stood in for by `Platform` in the same file, the MCP server and its
authorization server by `tests/mock_provider`.

The mock provider also runs on its own, for tests of other services:

```bash
python -m tests.mock_provider --address https://mock.example.com:9443 \
  --cert cert.pem --key key.pem
```

The MCP server is at `/mcp`, with the tool `whoami`, and the authorization
server at `/idp`. The client `bkn` with the secret `oauth-MARK-client-secret` is
registered; signing in asks for any name, and `nobody` declines. `GET /control`
shows the options and the requests so far, `PUT /control` changes options, for
example `{"token_ttl": 5}` or `{"registrations": ["dynamic"]}`; they are
described in `provider.py`.
