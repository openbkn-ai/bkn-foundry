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

No service publishes yet; the first sources add their rows as they start.

| kind | Source | Trigger | Recipients | Dedup key | Params | Actions | Reminder |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `agent-retrieval.object_type.access_denied` | agent-retrieval | `query_object_instance`, `get_logic_properties_values` or `run_cypher` is refused and the permission guidance carries a request link; one per grant or property shortfall | The calling user; application accounts, callers who cannot view the object type and deployments with request links off get no link and so no notification | `perm:<sha256 of resource, scope and sorted operations or properties>:<UTC date>`, so one missing permission notifies at most once a UTC day | `kn_id`, `ot_id`, `scope`, `object_type_name` required; `operations` (scope `grant`, comma-separated codes) or `properties` (scope `property_grants`, at most 20 names) with `property_count`. Past 4 KB `properties` goes, then `object_type_name` | `request_permission` or `request_property_permission`: `/knowledge-network/workspace/<kn_id>/object-types/<ot_id>/detail` with the request prefill values | No |
