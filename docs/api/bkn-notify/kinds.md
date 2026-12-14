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
