# Dependencies

1. This service handles large-model and small-model API calls. It shares the same base image and database with `mf-model-manager`.

## Error Contract for the OpenAI-Compatible Surface

`/v1/chat/completions`, including the public route and the S2S `private` route, is declared as OpenAI-compatible.
Callers such as `@ai-sdk/openai-compatible`, `openai-python`, and LangChain parse responses with
`union(chunkSchema, errorSchema)`: either the top level contains `choices`, or the top level contains `error`.
Therefore, every failure exit on this route, including SSE frames and JSON bodies, must use this shape:

```json
{"error": {"message": "...", "type": "...", "param": null, "code": "..."}}
```

Rules:

- **Do not wrap with an envelope.** Model Factory's own `{code, description, detail, solution, link}`
  shape matches neither side. Clients throw `TypeValidationError` and expose the raw body to end users (#620).
- **Pass through compliant upstream errors as-is.** If the upstream returns `{"error": {...}}`, forward it directly.
  Do not stringify the JSON and put it into another field, because that forces callers to run `JSON.parse` twice.
- **Status codes follow upstream semantics, but dependency-side auth codes are not passed through.** Pass through
  4xx codes that describe a problem with the caller's current request itself, namely 400/408/413/422/429.
  Upstream 401/403/404 describe authentication between this service and the model provider. Passing them through
  would make callers interpret the result as their own credential or permission failure. This service's own 403
  means "no execute permission for this model"; dependency-side 401/403/404 are collapsed to `502`, with the real
  cause preserved in `error.type`. 5xx errors are collapsed to `503`, connection failures are `502`, and rate
  limiting or unavailability carries `Retry-After`. Mapping and classification are centralized in
  `app/utils/openai_error.py`.
- **Do not leak unknown upstream body shapes.** When none of the known fields, such as `error.message`, `message`,
  or `detail`, match, return fixed wording and write the original text only to logs. Provider 5xx responses often
  echo the full request, internal trace IDs, and gateway node names. Internal exceptions follow the same rule:
  `str(e)` must not enter `error.message`.
- **For streaming, send an error frame before closing the stream.** If an error occurs after the SSE stream has
  started, send one `data: {"error": {...}}` frame and then terminate. Do not place the error where a chunk should
  be. Note that `EventSourceResponse` flushes response headers before the generator runs, so streaming HTTP status
  is always 200 and errors can only be expressed by error frames.
- **Retry transient errors first.** Upstream 429/502/503/504 use backoff retries through `sleep_before_retry`;
  report the error only after retries are exhausted. 4xx parameter errors are not retried.
- **Adapt to upstreams that refuse what the gateway adds.** `OtherClient` always sends `top_k`, the two penalties,
  and, when a caller sets the thinking mode, `thinking`. When a 400/422 names one of them as unknown, the request is
  resent without it; a penalty other than 0 is never dropped. When Gemini reports a missing `thought_signature`,
  tool calls without one get Google's placeholder value. What worked is remembered per upstream URL and model until
  the process restarts.

The compatibility surface also covers the framework layer. Request bodies rejected by pydantic use FastAPI's
`RequestValidationError` handler and are converted by path into OpenAI error bodies in `_is_openai_compat` inside
`app/routers/__init__.py`. That handler is shared by the whole service. Small-model and model-management endpoints
are not compatibility surfaces and must continue to use the envelope shape, so do not apply this conversion globally.

Internal envelopes, including parameter validation, permission, and quota errors, are converted by
`llm_controller.envelope_error_response()` into the shape above before leaving the service. The original `code`
lands in OpenAI's `code` field, preserving the machine-readable identity.

Regression tests are in `app/test/test_openai_error.py` and `app/test/test_llm_error_contract.py`.

## Model Request Metering Receipts

Internal callers can provide `x-bkn-model-client-request-id` and
`x-bkn-model-agent-task-id` as UUIDs. The gateway responds with
`x-bkn-model-request-id`, allocated using the existing metering ID generator.
The first metering message for that request uses this ID as its `conf_id`.
The request-start and metering events link the client, Agent task and gateway
IDs, including subsequent metering entries and whether each entry was queued.
The gateway ID remains available for failed responses when the gateway creates
a response. Usage and queue delivery may still be unavailable.

Request-level reconciliation uses the metering transport record and the
gateway audit events. The Model Manager aggregates usage in its billing table,
so an individual request ID may be absent from that table.

Gateways sharing a metering store need distinct Snowflake worker identities.
The optional environment variables `MF_MODEL_SNOWFLAKE_DATACENTER_ID` and
`MF_MODEL_SNOWFLAKE_WORKER_ID` each accept integers from 0 to 31 and default
to 1.

## Optional Streaming Usage

For OpenAI-compatible API models (`OtherClient`), missing or null `usage` does
not fail a completed stream. Available provider counts are used for metering;
missing counts retain the existing integer placeholder of zero. Zero in this
case means unreported usage, not measured zero or an estimate. The success log
includes `usage_known: false` unless both input and output counts were reported.
The adapter does not fabricate a usage object for the client.

`[DONE]` terminates upstream reading. Provider cleanup and success metering finish
before exactly one terminal marker is sent. An upstream error or EOF without
`[DONE]` records failure once and closes with an error frame. A connection failure
after content has started is not retried, avoiding duplicate output. Client
cancellation propagates and releases the provider connection without recording a
model success or failure. Success diagnostic logging failures do not alter the
model outcome; metering transport failures retain their existing best-effort
behavior.

Regression tests are in `app/test/test_llm_error_contract.py`.

## Claude System Messages

Claude calls accept both OpenAI-style `messages` entries with `role: "system"`
and the existing top-level `system` array of Claude text blocks. For conversations
with multiple messages, the adapter removes system entries from the outgoing
conversation and appends their contents to the top-level system blocks in input
order. When both forms are supplied, explicit top-level blocks come first;
neither source is discarded. Existing block metadata such as `cache_control`
is preserved. No frontend request change is required.

Streaming and non-streaming calls use the same conversion without mutating the
input messages or top-level system blocks. A request containing only one system
message retains the existing behavior of sending it as a user message.

Regression tests are in `app/test/test_claude_messages.py`.

## Logging Discipline

When calling third-party models, request headers carry the provider `api_key`, and the request body carries the
user's full conversation content. If both are written into logs as-is, they leave this service through the log
collection pipeline, whose read-permission model is separate from credential management and business-data
management (#636).

All request context written to logs must go through `app/utils/log_redact.py`:

- `safe_headers(headers)` masks `Authorization`, `api-key`, `Cookie`, and similar fields. It preserves the `Bearer`
  scheme prefix and the first four characters, which is enough to identify which key was used but not enough to use
  the key. Other headers are preserved as-is.
- `request_digest(params)` compresses the request body into model, stream, message count, character count, role
  sequence, and sampling parameters. It contains no `content`.
- `messages_digest(messages)` is the shorthand used when only `messages` is available.
- `safe_url(url)` keeps only scheme, host, and path, and removes the entire query. Baidu OAuth puts
  `client_secret` in the query string, and `OtherClient.api_url` is freely configured by administrators.

**Successful paths follow the same rule.** `BaiduTianchenClient` previously logged full `messages` at INFO on every
call, which leaked more aggressively than the error-only paths. It now logs only the digest.

To reproduce issues, use the model and parameters in the digest together with the caller's own trace. Do not replay
the user's original text from logs. See `app/test/test_log_redact.py` for regression coverage, including a source
scan assertion that prevents leak points from being reintroduced.
