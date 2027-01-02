# Notification types

bkn-notify stores `kind` and `params` and never interprets them. This list is
the contract between a publishing service and the Studio text templates: a
service adds a row in the same pull request that starts publishing the type,
and Studio adds the Chinese and English templates for it (enterprise types
through the enterprise Studio extension's `locales`).

Rules for each column, from the publishing guide in the design
(`docs/foundry/bkn-notify/design/` in bkn-docs):

- **kind**: `<source>.<object>.<event>`, the source being the Helm chart name.
- **Dedup key**: identifies one event; a reminder's key must be derivable again
  when the item ends, so that it can be closed.
- **Recipients**: user account ids; application accounts are skipped where the
  service can tell them apart.
- **Params**: plain text, only what every recipient may see when it is
  published. Mark each as required or optional; Studio shows `fallback_title`
  when a required one is missing.
- **Reminder**: whether the notification is closed when the item ends, and
  whether it is a todo reminder (the item is already in the top bar's todo
  count).

Repeats merge without the publisher's help: a recipient's new notification of
the same source, kind and `fallback_title`, whose link is the same up to its
fragment, is shown in place of their newest one while that one is unread, not
in the trash, not closed and not a todo reminder, with a repeat count. The
fallback title and the link, query included, are therefore what tells two
events apart. Most publishers put the object's id in the link (a task id, a
request id, a run id), so only occurrences about the same object merge. A kind
whose link carries no id merges distinct events that share a title: what-if
runs link to `/workshop`, so two runs of the same question are shown as one.
Todo reminders never merge.

| kind | Source | Trigger | Recipients | Dedup key | Params | Actions | Reminder |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `vega-backend.build_task.completed` | vega-backend | A manually started index build task completes; keys builds, which follow writes to the data, never notify | The task's creator; application accounts are skipped | `<task_id>:completed:<finish_time>` | `resource_name` required; `catalog_name` optional | `view_task`: `/task-management?tab=index-build&task_id=<task_id>` | No |
| `vega-backend.build_task.failed` | vega-backend | An index build task fails, manual or scheduled; keys builds excluded | As above | `<task_id>:failed:<finish_time>` | `resource_name` required; `catalog_name` optional | `view_failure`: same link | No |
| `vega-backend.discover_task.completed` | vega-backend | A manually started discovery task completes | As above | `<task_id>:completed:<finish_time>` | `catalog_name` required; `resource_name` optional | `view_task`: `/task-management?tab=discover&task_id=<task_id>` | No |
| `vega-backend.discover_task.failed` | vega-backend | A discovery task fails, manual or scheduled | As above | `<task_id>:failed:<finish_time>` | `catalog_name` required; `resource_name` optional | `view_failure`: same link | No |
| `vega-backend.semantic_understanding_task.failed` | vega-backend | A semantic understanding task fails; completion does not notify | As above | `<task_id>:failed:<finish_time>` | `resource_name` required; `catalog_name` optional | `view_failure`: `/task-management?tab=semantic-understanding&task_id=<task_id>` | No |
| `bkn-safe.permission_request.created` | bkn-safe | A permission request is submitted | The reviewers eligible at that moment | `<request_id>:created` | `requester_name`, `resource_name`, `resource_type` required; `operations` optional, comma-separated codes, left out for a policy proposal | `review`: `/account/permission-requests?tab=todo&order_type=permission&request_id=<request_id>` | Todo reminder. Closed for everyone when the request ends; closed for one reviewer when that reviewer rejects and others remain |
| `bkn-safe.permission_request.granted`, `.rejected`, `.invalidated`, `.resource_deleted` | bkn-safe | The request ends with that status; a withdrawal only closes the reminder | The requester; application and contact accounts are skipped | `<request_id>:<status>` | `resource_name`, `resource_type` required | `view_request`: `/account/permission-requests?tab=mine&order_type=permission&request_id=<request_id>` | No |
| `agent-retrieval.object_type.access_denied` | agent-retrieval | `query_object_instance`, `get_logic_properties_values` or `run_cypher` is refused and the permission guidance carries a request link; one per grant or property shortfall | The calling user; application accounts, callers who cannot view the object type and deployments with request links off get no link and so no notification | `perm:<sha256 of resource, scope and sorted operations or properties>:<UTC date>`, so one missing permission notifies at most once a UTC day | `kn_id`, `ot_id`, `scope` required; `object_type_name` required, left out when the name cannot be read; with scope `grant`, `operations` required (comma-separated codes); with scope `property_grants`, `properties` (at most 20 names) and `property_count` required. Past 4 KB `properties` is left out first, then `object_type_name` | `request_permission` or `request_property_permission`: `/knowledge-network/workspace/<kn_id>/object-types/<ot_id>/detail` with the request prefill values | No |
| `bkn-agent.subagent_group.finished` | bkn-agent | All sub-agents of a group have ended | The user the work belongs to | `group:<group_id>`, or of a single run its task id in place of the group's | `finished`, `failed` required | `/account/assistant?group=<group_id>` | No |
| `bkn-agent.approval.pending` | bkn-agent | A background run paused for its user to confirm or continue | The user the work belongs to | `<approval_id>` for steps to confirm; `continue:<random>` when the run only waits to be continued (service restarted, authorization ran out, approval given elsewhere) | `title` required | `/account/assistant?approval=<approval_id>`; to continue `/account/assistant?task=<task_id>` | Closed when the step is decided, continued, cancelled or lapses. Not a todo reminder, so that the bell counts it; `channels` takes it to those set to `todo` |
| `bkn-agent.ontology_optimization.finished` | bkn-agent | The optimization agent hands over its result, also when it ended early and had changed something | The user the work belongs to | `optimization:<task_id>` | `network`, `changes` required | `/account/assistant?task=<task_id>` | Closed when the user publishes, discards or reverts everything. Not a todo reminder, as above |
| `bkn-agent.schedule.finished` | bkn-agent | One run of a schedule ends, as its notification setting says | The user the work belongs to | `schedule:<schedule_id>:<random>` | `title`, `outcome` required | `/account/assistant?schedule=<schedule_id>&at=<ms>`, `at` only keeps unread ones apart | No |
| `bkn-agent.schedule.reminder` | bkn-agent | A reminder or digest is due | The user the work belongs to | `schedule:<schedule_id>:<random>` | `text` required | `/account/assistant?schedule=<schedule_id>&at=<ms>`, `at` only keeps unread ones apart | No |
| `bkn-agent.schedule.paused` | bkn-agent | A schedule paused itself, or expired after 7 days | The user the work belongs to | `schedule:<schedule_id>:<random>` | `title`, `reason` required | `/account/assistant?schedule=<schedule_id>&at=<ms>`, `at` only keeps unread ones apart | No |
| `bkn-agent.message.received` | bkn-agent | A colleague sent a message through the assistant | The recipients the sender chose | `message:<message_id>` | `sender` required; never the message text | `/account/assistant?message=<message_id>` | No |
| `bkn-connect.grant.missing` | bkn-connect | Somebody calls a published MCP server with their own account and has never signed in to it, or has revoked that. Calls without a user's token, and calls of a draft or a test, never notify; this goes for all kinds of bkn-connect | The calling user | `never:<connection_id>:<user_id>:<UTC date>`, so at most once a UTC day, as all kinds of bkn-connect | `server_name` required | `/connections/authorize/<connection_id>` | Closed when the user signs in, or the MCP server is taken offline or deleted. Not a todo reminder |
| `bkn-connect.grant.expired` | bkn-connect | As above, and the authorization is no longer valid | The calling user | `grant:<grant_id>:<time of authorization>:<UTC date>` | `server_name` required | `/connections/authorize/<connection_id>` | Closed when the user signs in again or revokes, otherwise as above. Not a todo reminder |
| `bkn-connect.grant.insufficient` | bkn-connect | As above, and the call needs a scope the user has not authorized | The calling user | `grant:<grant_id>:<time of authorization>:<UTC date>` | `server_name` required | `/connections/authorize/<connection_id>` | As above. Not a todo reminder |
| `bkn-connect.shared_grant.expired` | bkn-connect | A call fails because the account that all callers share has to sign in again, also when it lacks a scope | The administrator who signed in; when disabled, the connection's creator | `grant:<grant_id>:<time of authorization>:<UTC date>` | `server_name` required | `/data-connect?connection=<connection_id>` | Closed when somebody signs in again or revokes, otherwise as above. Not a todo reminder |
| `bkn-connect.credential.rejected` | bkn-connect | The MCP server answers 401 to the fixed credential | The administrator who last changed the connection's settings; when disabled, its creator | `setting:<connection_id>:<since when it is rejected>:<UTC date>` | `server_name` required | `/data-connect?connection=<connection_id>` | Closed when the credential is replaced or a test passes, otherwise as above. Not a todo reminder |
| `bkn-connect.client.rejected` | bkn-connect | The authorization server rejects the platform as its client, in a call or when a user signs in | As above | `setting:<connection_id>:<since when it is rejected>:<UTC date>` | `server_name` required | `/data-connect?connection=<connection_id>` | Closed when the client is saved again or the server accepts it again, otherwise as above. Not a todo reminder |
