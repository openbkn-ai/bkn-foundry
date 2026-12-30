# bkn-agent

The platform's built-in Agent runtime (Epic #202; design: `docs/design/bkn-agent/features/202-bkn-agent.md`).

Legacy management and service-call APIs remain internal. Version 0.2.1 adds user execution APIs with independent credential verification; do not expose the entire service or legacy API through the gateway. By default, the chart creates a scoped Ingress for Studio access through the unified gateway, exposing `/api/bkn-agent/v1/metric-design/executions`, `/api/bkn-agent/v1/executions` (including result recovery), `/api/bkn-agent/v1/me/agents`, `/api/bkn-agent/v1/networks` (the latter currently contains only Agent-setting handlers), and `/api/bkn-agent/v1/admin/agents`. Set `publicIngress.enabled=false` for internal-only installations, or `publicIngress.adminAgentsEnabled=false` to keep the built-in Agent administration route internal. Agent settings require a verified account and a supported public Agent ID; a network's setting also requires that knowledge network's permission. There is no separate permission on the Agent. All reads and writes under `/admin/agents`, including Prompt content and version history, require `admin-agent:manage`; the seeded super-admin has this permission through its wildcard grant. Neither `/api/bkn-agent/in/v1` nor other legacy management APIs are exposed. The Ingress disables proxy buffering for SSE and sets a 180-second read timeout.

- Engine: LangGraph (Python)
- Model: mf-model-api (OpenAI-compatible, cluster-internal `/api/private`; an empty model uses the platform default)
- Agent features may resolve a user-visible `model_id` through the shared model-manager client, which verifies the caller's permission before returning trusted model metadata. Public executions (`model_id` on the request) and metric design use this capability per conversation; the choice does not change the built-in Agent's default model and cannot change within a thread. Configure `MF_MODEL_MANAGER_PUBLIC_BASE` if the in-cluster model-manager address differs from the default.
- Tools: Community mounts `context_loader`, `builtin` and `agent` references only. From 0.2.2, `toolbox` references, external `type: "mcp"` references and Skill mounts (`skills`, the `read_skill_file` tool) are part of the Professional edition: their implementation is not in this repository and the Community image does not install it. See "Editions" below.
- Storage: shared `openbkn` database, `agent_`-prefixed tables; migrations in `migrations/bkn-agent/`

## Run locally

```bash
pip install --require-hashes -r requirements.lock
uvicorn main:app --port 30800
```

See `app/config.py` for key environment variables (`RDS*`, `MF_MODEL_API_PRIVATE_BASE`, `OPERATOR_INTEGRATION_BASE`, and `CHECKPOINTER_BACKEND`).

## 0.2.2 Eval assistant initialization

Current fresh installs use `migrations/bkn-agent/mariadb/0.2.2/init.sql`, the
complete Agent snapshot. Upgrades from 0.2.1 execute only
`0.2.2/06-seed-eval-assistant.sql` for this release. The dedicated
`eval_assistant` and its Prompt are created only when missing, published with
the platform-default model, and repeated execution preserves administrator
changes. Released 0.2.1 scripts do not contain this seed.

Eval business tables remain private to the EE backend and use its own
`eval/migrations/mariadb/0.2.2/init.sql` plus the explicit `eval-init` command.
They are not part of the shared Agent database migrations. Neither Agent nor
Eval service startup applies these database changes automatically.

## 0.2.1 LangGraph dependency baseline (#2174 / #537)

The runtime lock pins LangGraph 1.2.15 and the complete dependency trees for LangChain, the checkpoint/MySQL saver, MCP adapters, and observability integrations. `requirements.txt` still declares acceptable ranges. Docker installs from `requirements.lock`; CI installs from that runtime lock and the constrained `test-requirements.lock`. Both verify distribution hashes. Test dependencies do not enter the runtime image.

```bash
pip install --require-hashes -r test-requirements.lock
OTEL_ENABLED=false python -m pytest -q
```

For an explicit upgrade, generate the two coordinated locks, review version and hash differences, and then test. Do not re-resolve dependencies during the build:

```bash
uv pip compile requirements.txt --python-version 3.12 --universal --generate-hashes --output-file requirements.lock
uv pip compile requirements.txt test-requirements.txt --constraint requirements.lock --python-version 3.12 --universal --generate-hashes --output-file test-requirements.lock
```

`fixtures/langgraph/checkpoint-1.2.9.json` was captured in an isolated LangGraph 1.2.9 environment and records the other dependency versions used during capture. The compatibility test reads this checkpoint under the new baseline and continues a real Agent conversation. It verifies library-level compatibility, not every historical production checkpoint or MariaDB. `scripts/capture_langgraph_checkpoint.py` uses only an in-memory saver, a fake model, and local tools; it makes no external calls.

For rollback, restore `requirements.txt`, both locks, and their adapters from the same verified commit, then rebuild. Do not delete historical checkpoints. Do not perform a production upgrade or rollback before recovery compatibility has been accepted against a real database.

## Trace Evidence installation and upgrade

Fresh Helm installations enable `observability.evidencePublisher.enabled` by default. Before enabling it, provide Kafka brokers and an existing Secret (default: `bkn-trace-evidence-kafka`) with nonempty `username` and `password`. The standard installer follows the platform's existing Kafka credential preparation flow, validates the runtime ranges of brokers, queue, and retry settings before installing Agent, and performs a read-only check of the final reference. Operators of standalone Helm installations must prepare these references beforehand. Deployments without Kafka should explicitly set `observability.evidencePublisher.enabled=false`; this renders neither Kafka nor admission configuration and does not check the Kafka Secret. Artifact upload has separate credentials.

The standard installer's override order is: chart/install defaults → installed collection switch and queue parameters → current config file → CLI `--set`. An upgrade does not automatically enable a previously disabled publisher; set it to true explicitly in persistent configuration. Connection addresses and Secret references are resolved from the current installation configuration rather than old installer-enforced defaults (including the retired port 8080 config endpoint). Store custom connections in the current config file or supply them explicitly through installation environment variables or CLI options. Only supported collection switches and queue parameters are retained; inline credentials and legacy internal OAuth/signature configuration are not. Do not use blanket `--reuse-values`.

Internal policy, configuration, heartbeat, and ACK use the existing `agent-observability-internal:8081` endpoint; they do not need an internal OAuth or signature Secret. Starting the publisher does not mean admission is enabled or events have been persisted: central policy, budgets, Kafka consumption, and Ledger/projections each retain their own contracts. A runtime Kafka/control initialization failure records the error type but allows Agent to start; restart after correcting persistent configuration. It does not fabricate events, bypass admission, or claim complete authentication records. Budgets and consumer settings are managed by their respective deployment configurations.

**No tools by default:** `agent.tools` is the complete tool set. Zero declarations mean zero tools. To use tools, explicitly declare `type: "context_loader"`, `"builtin"` or `"agent"` references in the Agent definition (Professional adds `"toolbox"` and `"mcp"`; a failed toolbox reference is an error there, not a silent fallback).

## API

The contract is frozen in `docs/api/bkn-agent/bkn-agent.yaml` (OpenAPI 3.1, #212). API changes start with the specification: update implementation routes/models, run `python scripts/export_openapi.py` to regenerate the spec, and use `app/test/test_contract.py` to enforce parity.

`/api/bkn-agent/v1/` provides Agent CRUD, `POST /chat` (SSE), `POST /run` plus `GET /tasks/{id}`, `POST /invoke/{agent_id}` (synchronous; responds only at a terminal state), `GET /threads/{id}` (conversation history), Prompt management and caller overrides (`/prompts`, `/agents/{id}/prompt`), and import/export (`/export`, `/import`). Import/export includes the Agent definition and current Prompt version, preserves the original ID through idempotent upsert, records the same name under a different ID as a failure without aborting, and warns about missing cross-environment references.

### Reusing asynchronous tasks

`POST /run` supports task Agents and published chat Agents as stateless single
turns, using the same execution runner as `/invoke`. It accepts an optional `Idempotency-Key` header (1–200 characters).
For the same caller type, caller ID, Agent ID and key, concurrent or repeated
requests return the same stored task, including its terminal output. Only the
successful primary-key reservation submits work. A changed request body, locale
or thinking-mode header with that key returns HTTP 409
`BknAgent.Task.IdempotencyConflict`. Without the header, each request continues
to create a new task. Task reads retain caller authorization.

The task input records the server-derived locale and thinking mode as
`request_context` for consumers validating recovered results. No additional
queue or task table is created. Existing Agent restart handling still marks
unfinished work failed; an explicit retry uses a new key.

## Context budget on the public execution surface

Public execution (`/executions`) applies the merged Agent `limits` to what each model call sees. It changes only the copy sent to the model; stored conversation history retains complete tool results. The defaults in `app/core/agent_settings.py` are:

| Field | Default | Meaning |
| --- | --- | --- |
| `data_result_chars` | 60000 (previously 12000) | Maximum characters in one data-tool result; truncate excess and tell the model to request fewer columns instead of paginating |
| `schema_result_chars` | 120000 (previously 24000) | Maximum characters in one schema/discovery-tool result |
| `keep_tool_results` | 3 | Keep at least the latest three tool results for the current question while their total stays under 120000 characters (the latest result is always kept); retain older results while within the `keep_tool_results × data_result_chars` budget (previously only the latest three were kept) |
| `summarize_after_tokens` | 60000 | Summarize earlier questions after the conversation exceeds this token count; do not summarize the current question |

Whatever these caps add up to, the current question's kept results stay under 120000 characters in total (`QUESTION_RESULT_CHARS` in `app/core/context_budget.py`), about 86k tokens even for Chinese text, because the current question is never summarized. The latest result is always kept. A result dropped before the model has seen it (parallel calls that pass the total together) gets a placeholder asking for a smaller query instead of telling the model to reuse it.

The global assistant sends a history that only grows, so that the model's prompt cache keeps working. `keep_tool_results` does not apply to it: all results stay until together they pass `QUESTION_RESULT_CHARS`, then the oldest are replaced until half of that is left.

If the model cannot write the summary, the conversation stays as it is and the next question tries again.

Removed results become placeholders that identify the original call and size. Repeated read-only calls within the same question, such as `run_cypher` and `query_object_instance`, reuse an earlier successful result instead of calling the backend again.

## Execution Factory registration

There is none. Published Agents used to be registered automatically in the Execution Factory toolbox (#212); that behavior has been removed. Agents are exposed only through this service's own `/api/bkn-agent/v1` API, with no duplicate tool description in the factory. To attach one Agent to another, use a `type: agent` entry in `tool_refs` rather than the factory.

## Built-in Agent default data (#2170)

Built-in Agents use fixed IDs. Their configuration, shared Prompts, and Prompt history live in existing database tables. `core-data-migrator` installs all default data; there is no JSON config package, extra bootstrap table, or application startup Job, and the former `deploy/` directory has been removed. Administrators edit shared configuration through the existing management API. Initialization does not overwrite existing Agents.

Business provenance uses these same shared configuration and administrator
permissions. It does not create a directory account or use a bootstrap Job or
bootstrap Secret. Existing `provenanceBootstrap` and
`enterpriseBusinessProvenance.bootstrap` chart values are ignored by the new
charts. An old Secret marked `helm.sh/resource-policy: keep` may remain unused;
this change does not delete it. Historical SQL creator UUIDs are retained as
initialization metadata and cannot authenticate as the retired account.


Default translations are provided only for the Prompt version referenced by a built-in Agent's Initial configuration. Initial is resolved by its stored Prompt reference, not by assuming Prompt version 1. Other versions start without translations; administrators may add or edit them explicitly.

Each Prompt version has an optional original language (`f_source_language`). Fresh-install defaults explicitly declare their Chinese or English original language. The schema migration does not identify or backfill legacy languages; administrators confirm an unmarked original’s language when editing it or adding a translation. New Studio publications explicitly select the original language and create a version without inherited translations.

The admin shared-Prompt read returns canonical `source_content`, `source_language`, a canonical-content hash, stored `translations`, and the actually selected `content_language`. A matching translation is displayed/executed; otherwise the canonical original is used. Raw Prompt reads/exports remain canonical.

`PUT /api/bkn-agent/v1/admin/agents/{agent_id}/prompt/versions/{version}/translations/{language}` adds or edits one translation using the existing management permission. It requires the original language and canonical-content SHA-256. It never creates a Prompt/Agent version or changes the active pointer. Changed active versions/originals/language metadata are rejected with 409. Concurrent writes serialize on the parent Prompt to merge languages without losing updates. Existing translations are preserved, including data from older preview backfills.

The migration `25-prompt-source-language.sql` adds the nullable language column; prepare and approve migrations before deploying the ORM. There is no automatic translation service.

The locale backfills include `0.2.1/10-claim-prompt-locales.sql`,
`0.2.1/16-builtin-prompt-locales.sql`, and the exact historical Object Metric
Designer repair in `0.2.1/30-object-metric-designer-locale.sql`; the normal
migrator runs them with the other `0.2.1` deltas when upgrading from an earlier
release. Migration 30 runs after the source-language schema migration and only
adds a missing en-US translation to the official v1 Chinese body identified by
its Prompt ID, version, owner, Initial reference, and canonical-content SHA-256.
It records zh-CN only when the source language is still unmarked and no stored
zh-CN variant would be reinterpreted, and preserves other translations and an
existing en-US value. The fresh-install
snapshot `0.2.1/init.sql` includes the complete locale snapshot and the binding
index below. Do not rerun the previous version's initialization snapshot.

The version-based migrator does not reselect a directory already recorded as
installed. For an existing `0.2.1` deployment, include only migration 30 as an
explicit, approved data-repair step before rolling out the Agent image, then
verify the exact Prompt row and its resolved en-US content. Do not replay
`init.sql` or reset migration progress to deliver this repair.

Run the platform migration phase before starting the new Agent image: the ORM
requires the nullable `f_localized_content` column. The backfills match the
official owner, exact canonical-content hash, absent variable schema (SQL NULL
or JSON null), and the intended Initial Prompt reference. They never rewrite
canonical bodies, current-version pointers, caller overrides, or an existing
translation for the target language. An older controlled preview migration is
safe: the deltas are idempotent.

After the migrator succeeds, the deployment can perform this read-only schema
preflight with its approved connection options; stop rollout if it fails:

```sh
mysql --defaults-extra-file="$MYSQL_DEFAULTS_FILE" < infra/bkn-agent/scripts/check-prompt-locales.sql
```

The preflight returns no Prompt body. Normal migration backup/approval applies;
DDL is not transactionally rolled back. Validate both languages in the target
environment after rollout. Isolated migration tests do not replace deployment
acceptance.
Rolling back the application can retain the extra column; deleting it is
unnecessary and would discard translations. No online translation, additional
Prompt query, or Trace list/detail loading is involved.

The 0.2.1 fresh-install and upgrade paths are:

- Fresh installation runs `migrations/bkn-agent/mariadb/0.2.1/init.sql`, retaining the original ten tables and semantic-understanding definitions while adding the Agent settings/version tables, Studio Smart QA, Cypher generation, Object Metric Designer, and two business-provenance Agents.
- Upgrade runs the numbered scripts from `01-seed-studio-smart-qa.sql` through `07-seed-object-metric-designer.sql` in order. The Agent seed scripts add only missing defaults; `03-upgrade-business-provenance-defaults.sql` restores official default fixes missed by direct upgrades from an older EE version without changing table schema. Scripts `04-agent-settings.sql` and `05-agent-versions.sql` add the settings and version tables.
- Existing fixed-ID Agents retain their model, tools, status, Prompt reference, and history. The business-provenance optimizer moves from a 180-second to a 600-second limit only when the original management principal is still the last updater and the entire `limits` value matches the old default. It adds a new Prompt version only for an exact match to the published 0.1.4/0.1.5 defaults maintained by that principal and without custom variables. Administrator edits, rollbacks, and conflicting versions remain untouched. Shared Prompt edits use the existing version-management capability; personal override tables and old APIs are not removed here.
- New Agents are written last, so a compatible incomplete default Prompt can be completed on retry. Prompt or name conflicts fail rather than taking over customer configuration. The migrator commits statements individually; it does not promise a cross-table transaction rollback, and a conflict may leave an unreferenced default Prompt row.

Studio Smart QA has fixed ID `studio_smart_qa`. It is published from installation, with an empty model that inherits the platform default, and declares the full Context Loader MCP. `runtime.contextLoaderMcpUrl` / `CONTEXT_LOADER_MCP_URL` selects the full `/mcp/` or compact `/mcp-compact/` endpoint. See #2173 below for the public user entry point, network scope, and permission checks. No placeholder basic-data QA Agent is created. Built-in Agents seeded as drafts by earlier 0.2.1 scripts are published by `41-publish-builtin-agents.sql`.

Cypher generation has fixed ID `cypher_generation`. `06-seed-cypher-generation.sql` installs missing defaults; it is also published with an empty model. It loads only `get_kn_detail`, `search_schema`, `get_object_types`, `get_relation_types`, `search_instance`, and `run_cypher` from the full Context Loader. It writes a complete query with `RETURN` and `LIMIT` using real property names, runs the same query through `run_cypher`, and returns only a query that passed that trial. Prefer nodes, relations, or virtual edges; return scalars when the user asks only for statistics. The caller runs the Cypher code block unchanged.

Object Metric Designer has fixed ID `object_metric_designer`. `07-seed-object-metric-designer.sql` installs missing defaults; it is published with an empty model and no tools or skills. From 0.3.0 its code, entry point and seed are the enterprise edition's (see Editions). Only the restricted `/api/bkn-agent/v1/metric-design/executions` entry point can provide the current form and authorized candidates and receive a server-validated field-level proposal. The Agent does not save, publish, or query metric instance data. Follow-up turns are bound to the real user, knowledge network, object type, metric type, and draft version.

For phase two, Studio calls the existing metric APIs for validation and trial calculation only after an explicit user action. The Agent receives at most a limited `diagnostic` for the current form revision (status, issues, warnings, value type/unit, row count, and duration). It receives no instance identifiers or detail values, and it does not treat client-reported diagnostics as proof of server-side correctness. Trial calculation retains the existing `query_data` path and its underlying data permissions, timeouts, and result limits.

The two business-provenance Agents retain their original fixed IDs, owner, and tool declarations. Missing defaults install the current Prompt and limits; old defaults are repaired only under the conditions above. SQL registration does not create an EE management identity or open license-controlled EE entry points. `python -m app.bootstrap.business_provenance` remains as a compatibility command for deployment scripts: it only verifies the management principal, Agent ownership, and shared Prompt; it no longer calls `/import` or overwrites administrator changes. The old JSON-file environment override is unsupported and fails if set explicitly; manage shared configuration through the management API. The old `scripts/import-business-provenance-optimizer.sh` script has been removed.

Migration execution, production configuration, and deployment still require Owner confirmation. This change was not migrated against a real database locally. If a test environment has already run an older PR's three-table 0.2.1 script, do not automatically drop tables or fabricate migration records. The migrator will not rerun numbered scripts already marked installed; inspect that environment's version and script progress separately before arranging a supplemental migration.

The complete design lives in the [simplified bkn-docs plan](https://github.com/openbkn-ai/bkn-docs/blob/main/docs/foundry/bkn-agent/design/issue-2151-builtin-agent-registration.md).

### Lifecycle owner attribution

For Context Loader interactions, `bkn_start_interaction` returns response-only
`owner` metadata derived from its authenticated account context after Core accepts
Start. Agent preserves that owner with the interaction for Kafka evidence and
private artifact ingress. Question and result artifact bodies also carry the
existing `application_principal_id` and `effective_subject_id` fields from that
owner, because Core persists artifact attribution from the body. Without a
lifecycle owner they retain the trace identity/account fallback used by evidence.
It does not replace caller authentication, tool headers,
or model-visible parameters. Older Context Loader responses without owner still
load tools, but log a coverage warning and cannot establish corrected evidence
attribution. Upgrade Context Loader together with Agent for this contract.

## Agent configuration transaction locks

`0.2.1/11-agent-prompt-index.sql` adds the nonunique BTREE index
`ix_agent_prompt_id_agent_id (f_prompt_id, f_agent_id)` through the normal migrator;
the `0.2.1/init.sql` snapshot includes it.

Migrate before starting this image, then run `scripts/check-agent-prompt-index.sql`
and verify the two index columns in that order. The MySQL/MariaDB locking query
explicitly uses this index; it keeps current-read and range-lock semantics while
avoiding a full Agent-table scan. Ordinary writes to existing Agents bound to
other Prompts remain independent. New bindings and rebindings in the selected
range wait until the transaction commits; normal InnoDB adjacent index-gap
contention may still apply to insertions. The index migration changes no Agent,
Prompt, version, locale, or override contents and can be rerun safely. Retain the
index when rolling back the image; dropping it is unnecessary.

Shared Prompt publication records history for the same current-read Agent set it
locked, including bindings newer than an existing repeatable-read snapshot. If
an internal edit rebinds the selected Agent after an administrator's initial
read, the administrator transaction releases its old range and retries before
making any changes. Three consecutive rebindings return HTTP 409 with the
existing `BknAgent.ParamError.Conflict` envelope; reload and retry. These locks
are confined to configuration writes and do not add work to Trace list/detail
reads.

## Public user execution API (#2173)

`POST /api/bkn-agent/v1/executions` returns SSE; `GET /api/bkn-agent/v1/executions/{run_id}` reads run status and the committed result; `POST /api/bkn-agent/v1/executions/{run_id}/cancel` requests cancellation. All three require `Authorization: Bearer ...`. OAuth credentials are validated through Hydra, and `bak_` AppKeys through bkn-safe. These three routes also accept a `bex_` execution credential, which bkn-safe issues to a background run (such as a scenario regression) so it can go on for the person who started it after that person's sign-in lapses. bkn-safe verifies it, and the run acts as that person under their live permissions. It is accepted only for the knowledge network and Agent it was issued for (a different `context.kn_id` or `agent_id` returns 403 `BknAgent.Execution.Forbidden`), never on Agent settings or the metric designer, and it is forwarded to Context Loader like any other credential. External account headers are not accepted as identity. Dependency addresses are configured with `runtime.hydraAdminBase` / `HYDRA_ADMIN_BASE` and `runtime.bknSafeBase` / `BKN_SAFE_BASE`; the original caller credential is forwarded downstream.

The API serves `studio_smart_qa`, `eval_assistant`, `cypher_generation`, `graph_explorer`, and `analysis_writer`. From 0.2.2, the Community built-in Agents are `studio_smart_qa`, `cypher_generation`, and the two semantic-understanding Agents. Every other built-in Agent (Eval, object metric design, the graph explorer, business provenance, and BKN projects) is part of the Professional edition: below it they are not listed, every route that names them, public or internal, returns 404 `BknAgent.NotFound`, and another Agent cannot mount them as a tool. Before use, an administrator must complete shared configuration and publish the Agent, and the caller must have the knowledge network's `view_detail` permission. Access follows the network's authorization alone: the Agent's own `use` permission is not checked. Downstream services continue to enforce actual data and action permissions. This API does not automatically publish an Agent, grant permissions, or modify defaults. The Eval assistant only proposes controlled workspace actions; the Eval service still validates and executes every state change.

```json
{
  "agent_id": "studio_smart_qa",
  "message": "Analyze orders in the current network",
  "client_request_id": "request-unique-01",
  "context": {"kn_id": "network-01"}
}
```

`context` may also name the network version the run reads: `kn_version` is `running`, `draft` or a version number, and `draft_revision` pins one draft revision and is only accepted with `kn_version=draft` (422 otherwise). bkn-agent sends them to Context Loader as `X-Kn-Version` / `X-Kn-Draft-Revision` and also pins them into every network-scoped tool call, because a tool argument overrides the header; a model-supplied version or revision that differs returns `ToolScopeMismatch`. The network is the run's own: every scoped tool call is sent with `context.kn_id`, whatever `kn_id` the model wrote, so a model that miscopies the id still reads the run's network and never another one. The run's record and its result `context` keep the version. Without these fields nothing is sent and the run reads the version the network runs: a scoped tool call may leave the version out or name `running`, and one that names `draft`, a version number, a `draft_revision` or `branch=draft` returns `ToolScopeMismatch`, since the caller did not ask for unpublished or older definitions. BKN-project uses `kn_version=draft` with the draft revision it read to run its regression on the draft before publishing.

```json
"context": {"kn_id": "network-01", "kn_version": "draft", "draft_revision": 128}
```

`context.workshop_task` (`{"app_id": ..., "task_id": ...}`) names the Workshop task a run analyses. Only the Enterprise edition's Workshop task tools read it, as the graph explorer's tools read `context.canvas`: other Agents ignore it, and one that is not an object is read as no task. Unset, it stays out of the run's record; a thread stays about the task it began with, or about none (409 otherwise). It is not in the published Community contract.

Include the first turn's `thread_id` from `meta` on follow-up turns; use a new thread when switching networks or network versions. Requests cannot override the model, tools, Skill, or Prompt. The new entry point always uses the shared Prompt; the old API's personal and request overrides remain compatible.

SSE events are `meta/token/tool_started/tool_finished/usage/result/terminal`, with a `run_id` and monotonically increasing sequence number. Tool events reference a real call ID; parameters and results are size-limited and redacted. The result is written to the existing `t_agent_task` before a successful terminal event is sent; GET can recover the committed result. Missing actual usage is explicitly marked unavailable. See the [OpenAPI contract](../../docs/api/bkn-agent/bkn-agent.yaml) for endpoint and error details.

The full Context Loader MCP remains registered through the existing full/compact endpoint. Network scope is checked during execution. Tools without a trustworthy network constraint, such as arbitrary code execution, cross-Agent calls, or other unsupported types, are unavailable rather than silently allowed. This delivery does not imply that graph-exploration tools, canvas results, or frontend migration are complete.

The same account type, account ID, and `client_request_id` never execute twice. Reusing an ID with different input or while a run is active returns 409; retrying after a terminal state returns the stored result. Cancellation returns the actual committed state, so a later GET may be needed to await completion. Disconnects stop execution, and process interruption follows the old task recovery path to mark failure. SSE replay, background continuation after disconnect, and multi-replica coordination are not promised. The chart remains single-replica. No database tables or columns are added.

## BKN-project native concept evidence

Migration `40-concept-native-evidence.sql` publishes the existing built-in
`bkn-project-concept-extraction` as Agent v3 with bilingual Prompt v2. It changes
citations and property examples to `{sample_id}` references to server-verified
native fragments. The project provider expands references to original text and
locations; the model never copies a quote or chooses an ambiguous occurrence.
It does not change business modeling, adoption, source permissions or heldout
selection, and adds no new Agent ID, table or service.

The upgrade locks Agent then Prompt, preserves historical versions and only
advances verified official defaults. Customized/newer prompts, models, tools,
skills, limits and explicit rollbacks are preserved; an administrator must review
and publish compatible custom configuration separately. Fresh installations seed
the current native protocol directly. Existing installations must back up and
explicitly apply migration 40 before rolling out its paired project provider;
no live migration is performed by this change. Do not replay unrelated deltas.
When rolling back an existing installation, coordinate the previous project
binary with its preserved prior Agent snapshot; a Prompt-head change alone does
not select a task's pinned version.

## Checking the assistant's answers

`scripts/assistant_conversations.py` asks a running platform the questions of `fixtures/assistant/conversations.yaml`,
each several times, and judges every answer by rule: the card it must stop at and what the card shows, or words without a
card. It rejects every card, so nothing changes. The paid distribution has questions of its own in the same format.

    BKN_BASE_URL=https://<platform> python scripts/assistant_conversations.py --times 5

Run it before and after a change of the assistant's prompt, tools or model. The same question can end differently from one
run to the next, so compare counts over several runs, not single answers.

## Editions

Community mounts `context_loader`, `builtin` and `agent` tools. `toolbox` references, external `mcp` references and Skill mounts are Professional:

- Saving (`POST`/`PUT /agents`, import) an Agent that carries one returns 403 `BknAgent.Edition.ToolRefRequired` (`toolbox`, `mcp`) or `BknAgent.Edition.SkillRequired` (Skill mounts). The seeded Agents use only `context_loader` and `builtin`.
- An Agent that already carries such a mount still runs: the paid mount is skipped and the reason is logged (`[Tools] skipped ... Professional edition`).
- The implementation lives in a separate Python distribution in the enterprise repository. It plugs in through the `openbkn.ee` entry point group (`app/extension.py` is the socket) and answers to the deployment's licence: below Professional it behaves as Community. `scripts/check_no_ee_package.py` and the `ci-bkn-agent-community-image` workflow keep it out of this image.
- `runtime.operatorIntegrationBase` (`OPERATOR_INTEGRATION_BASE`) is only read by the enterprise distribution and is empty by default.
- The built-in Agents behind Professional and Enterprise features keep their code in the same distribution from 0.3.0: the what-if stages and their `/whatif/*` routes, the metric designer's `/metric-design/executions` entry, and the graph explorer's built-in tools. It registers them through the socket (`add_router`, `add_builtin_provider`, `add_structured_execution`, `add_error_messages`) and seeds the Agents through its own migration unit (`bkn-agent-ee`), which runs after this service's. This service seeds only the Community Agents; their ids and tables stay here, and an upgrade keeps the rows earlier versions seeded.
