# Log callbacks (Langfuse)

Log callbacks are a **replaceable capability** (an ability with pluggable implementations),
not a plugin chain. An outer data-plane middleware tees inference request/response bodies,
the proxy injects structured facts at the accounting point, and the completed event is handed
to the selected implementation through an async dispatcher, which pushes observation data to
an external system. It is **off by default**: `-callback=none` (the default) installs no
collection middleware, starts no dispatcher and sends nothing outbound. `langfuse` and
`langfuse_otel` are the v1 implementations; **an unknown implementation name is rejected at
startup** rather than silently falling back. Enabling it needs **no SQL migration**: the core
schema (`sql/init.sql`) is unchanged and **no new HTTP routes are added**. Callbacks and request
logging are independent and can be enabled separately or together.

This document is the source of truth for configuration, data mapping and limitations. The
Chinese mirror is [log-callback.zh-CN.md](log-callback.zh-CN.md).

## What it does

The `langfuse` implementation uses the Langfuse ingestion API
`POST {host}/api/public/ingestion` (Basic auth + `{"batch":[...]}`) and delivers **one
`trace-create` and one `generation-create` per inference request**.

The `langfuse_otel` implementation targets self-hosted Langfuse v4 `events_only` deployments
(such as a docker-compose deployment); these **must use `langfuse_otel`**. The legacy
`langfuse` implementation uses `/api/public/ingestion`, which under v4 `events_only` accepts
only scores: it returns 207 with a 400 for every event, so all trace/generation events are
rejected. Both implementations share the same configuration keys; the endpoint is chosen by
the implementation name. See "Langfuse v4 (OTLP)".

| Item | Coverage |
|------|----------|
| Ingresses | `POST /v1/chat/completions`, `POST /v1/messages`, `POST /v1/responses` (exact paths + POST; everything else passes through) |
| Shapes | Streamed (SSE) and non-streamed; successes and failures (failures get `ERROR` level + an error message: `statusMessage` in `langfuse`, `langfuse.observation.status_message` in `langfuse_otel`) |
| Not traced | Auth failures and quota rejections (they never reach the accounting point, so no trace is produced); `background:true` Responses (the HTTP response returns early and generation happens in the background, so collector facts are dropped after the middleware returns); decisions/systemone custom ingresses |
| Transport | Async and best-effort; capture parsing, a full queue and delivery failures only produce a warn and a counter, never blocking or changing the data-plane response |

**Trace id vs request id.** The gateway generates a 16-random-byte (32 hex char) request id
and sets it on `X-AIGate-Request-Id`. Unless a client trace id is supplied, the Langfuse trace
id equals that request id, so it reconciles directly with the request-log row `id` (see
[request-log.md](request-log.md)). Clients can use `X-Langfuse-Trace-Id` (must match
`^[a-zA-Z0-9_-]{1,64}$`, otherwise ignored) and `X-Langfuse-Session-Id` (clipped to 200
bytes) to correlate across systems or group turns into a session. **Risk:** once a client
sets a trace id, the trace id is **no longer equal** to the request id, and short or repeated
ids merge several distinct requests into the same Langfuse trace. The gateway request id is
always kept in event `metadata` as `request_id`; use that field to reconcile per request.

## Core configuration

| Flag | Environment variable | Default | Meaning |
|------|----------------------|---------|---------|
| `-callback` | `AIGATE_CALLBACK` | `none` | Log callback implementation: `none` (default, off), `langfuse` or `langfuse_otel`; an unknown name is rejected at startup. |
| `-callback-config` | `AIGATE_CALLBACK_CONFIG` | (empty) | Inline JSON object handed verbatim to the callback plugin; a non-empty value must be a valid JSON object. |
| `-callback-config-file` | `AIGATE_CALLBACK_CONFIG_FILE` | (empty) | Path to a JSON config file; takes precedence over `-callback-config`. **Put Langfuse credentials here**. |

Precedence is flag > env > default, and a file wins over the inline config. The core only
validates the *shape*: a non-empty name, a valid JSON object for a non-empty inline config, and
a non-empty file path. The object's content belongs to the implementation. Built-in
implementations are `none` (no-op), `langfuse` and `langfuse_otel`.

**Even with `-callback=none`, `-callback-config[-file]` is still read** (same as requestlog):
the file wins over inline, both empty means `{}`, and whatever is loaded must be a valid JSON
object or startup fails. So with `-callback=none`, a missing file or invalid JSON **still refuses
to start**.

## Langfuse implementation configuration

Both Langfuse implementations share the same config parsing: config is a JSON object; `{}` (or
an empty value) means "use the implementation's defaults". `DisallowUnknownFields` applies, so
a misspelled key is a startup error, never silently normalised.

```json
{
  "host": "https://cloud.langfuse.com",
  "public_key": "pk-lf-...",
  "secret_key": "sk-lf-...",
  "environment": "production",
  "log_content": true,
  "timeout": "5s"
}
```

| Key | Required | Default | Meaning |
|-----|----------|---------|---------|
| `host` | no | `https://cloud.langfuse.com` | Langfuse base URL (without `/api/public`), trailing slashes stripped; `http` / `https` only, no credentials in the URL. Use your own address for self-hosted instances. |
| `public_key` | yes | — | Langfuse project public key. |
| `secret_key` | yes | — | Langfuse project secret key. |
| `environment` | no | `""` | Written to the trace `environment` field to distinguish environments. |
| `log_content` | no | `true` | Send bodies; `false` replaces both `input` and `output` with `redacted-by-aigate`. |
| `timeout` | no | `5s` | HTTP delivery timeout, parsed with `time.ParseDuration`; must be positive. |

**Full prompt/completion content is sent by default, which is a sensitive behaviour**: user
data and model responses are pushed to a third-party Langfuse instance. Set
`log_content=false` when content is not needed; redaction applies only to reported content,
so `modelParameters` is still extracted from the original request body. Credentials belong in
the file pointed to by `-callback-config-file` (mode 0600); **do not use inline
`-callback-config`**, which exposes them on the process command line. Startup logs carry only
the implementation name, never the config.

## Langfuse-side preparation

1. Create a project in Langfuse (Cloud or self-hosted) and obtain `public_key` /
   `secret_key`; either missing refuses startup.
2. For a self-hosted instance, set `host` to its base URL; the suffix is chosen by the
   implementation name: `langfuse` → `/api/public/ingestion`, `langfuse_otel` →
   `/api/public/otel/v1/traces`. The target comes from operator config, not request input, and
   uses a separate `http.Client` bounded by `timeout` (it does not go through the SSRF dialer).
3. Set `environment` to distinguish environments; clients pass `X-Langfuse-Session-Id` to
   group turns into a session.
4. Credentials file example (mode 0600), here for a self-hosted instance:

```json
{
  "host": "https://langfuse.internal",
  "public_key": "pk-lf-...",
  "secret_key": "sk-lf-...",
  "environment": "production",
  "log_content": true,
  "timeout": "5s"
}
```

```bash
chmod 600 /etc/aigate/callback.json
aigate -callback=langfuse -callback-config-file=/etc/aigate/callback.json
# systemd: EnvironmentFile=/etc/aigate/callback.env
#   AIGATE_CALLBACK=langfuse
#   AIGATE_CALLBACK_CONFIG_FILE=/etc/aigate/callback.json
# Docker: docker run -e AIGATE_CALLBACK=langfuse \
#   -e AIGATE_CALLBACK_CONFIG_FILE=/etc/aigate/callback.json \
#   -v /etc/aigate/callback.json:/etc/aigate/callback.json:ro ...
```

Startup performs local config validation only (required keys, host shape, timeout, unknown
fields); **no probe is sent to Langfuse**. Invalid credentials surface as a warn when the
first batch is delivered (network errors or non-2xx drop the batch with no retry).

## Data mapping

With the `langfuse` implementation, each event maps to two ingestion events; bodies use the
ingestion API's camelCase fields. `langfuse_otel` maps one root generation span per request
instead; see "Langfuse v4 (OTLP)".

### trace-create

| Field | Value |
|-------|-------|
| `id` | Event trace id (default = gateway request id, overridable with `X-Langfuse-Trace-Id`) |
| `name` | `aigate-chat` / `aigate-messages` / `aigate-responses` |
| `timestamp` | Request start (RFC3339Nano UTC) |
| `input` / `output` | Request body / reconstructed response; `redacted-by-aigate` when `log_content=false` |
| `userId` | Request-body `user`, or `metadata.user_id` for Anthropic; otherwise the gateway user ID |
| `sessionId` | `X-Langfuse-Session-Id` (omitted when empty) |
| `tags` | `["aigate"]` |
| `environment` | Config value (omitted when empty) |
| `metadata` | `request_id`, `api_key_id`, `user_id`, `group_id`, `path`, `status_code`, `billing_status_code`, `latency_ms`, `stream`, `attempts`, `truncated`, `model_requested`, `provider` (only ID fields, `billing_status_code`, and `model_requested` / `provider` are omitted on zero/empty values; `path`, `status_code`, `latency_ms`, `stream`, `attempts`, `truncated` are always reported) |

### generation-create

| Field | Value |
|-------|-------|
| `id` | Random 32 hex chars |
| `traceId` | Same as the trace id |
| `name` | Same as the trace name |
| `model` | `ModelResolved`, falling back to the `model` parsed from the request body |
| `startTime` / `endTime` / `completionStartTime` | Request start / end / first response byte |
| `input` / `output` | Same as trace |
| `usageDetails` | `input` (net of `cache_read_input_tokens`), `output`, `total`, `cache_read_input_tokens`, `cache_creation_input_tokens` (cache keys only when non-zero); **usage shares the same source as billing**, taken from the accounting point |
| `modelParameters` | Whitelist of scalar parameters from the request body (`temperature`, `top_p`, `max_tokens`, `stream`, etc.), passed through verbatim; string arrays for `stop` / `stop_sequences` are passed through too |
| `level` / `statusMessage` | `ERROR` / error message when status >= 400 or an error message is present; omitted on success; error message is `redacted-by-aigate` when `log_content=false` |
| `metadata` | Same as trace |

**Model naming.** `model` (`ModelResolved`) is the **upstream** `model_id` that served the
request — the accounting convention shared with billing and Langfuse; when no upstream was
resolved it falls back to `model_requested`. `metadata.model_requested` is the **downstream
service-model name** parsed from the request body (what the data-plane response body echoes).
The two intentionally differ: callbacks report the upstream name, the client-facing response
reports the downstream name.

`metadata.attempts` is the **model-level attempt count (fallback loop rounds)**, accumulated by
the three fallback loops at the start of each upstream attempt; it is **not the number of
physical requests**: L1 retries (automatic retries on connection failures, `429`, `5xx`,
`529`) happen inside a single attempt and are invisible to the callback. A path that only
reaches the accounting point without attempt counting is recorded as 1.

## Langfuse v4 (OTLP)

`-callback=langfuse_otel` uses **OTLP/HTTP JSON**: `POST {host}/api/public/otel/v1/traces`
with Basic auth (`public_key` / `secret_key`), `Content-Type: application/json` and the
`x-langfuse-ingestion-version: 4` request header. The configuration keys are identical to
`langfuse` (`host`, `public_key`, `secret_key`, `environment`, `log_content`, `timeout`); the
endpoint is chosen by the implementation name, so **the same credentials file is enough**. It
sends nothing to `/api/public/ingestion`.

Each inference request maps to **one root generation span** (rather than a `trace-create` plus
a `generation-create`): `kind=1` (`SPAN_KIND_INTERNAL`), a random 16-hex `spanId`, and start/end
times as decimal Unix-nanosecond strings; failures carry `status.code=2` (ERROR) and a message.
A whole batch of spans is packed into one `resourceSpans` (`service.name=aigate`, scope
`aigate.callback`) and sent in a single POST; delivery failures likewise only warn, with no
retry.

Main attribute names (OTLP `stringValue` / `intValue`):

| Attribute | Value |
|-----------|-------|
| `langfuse.observation.type` | Always `generation` |
| `langfuse.observation.input` / `langfuse.observation.output` | JSON string of the request body / reconstructed response; the bare marker `redacted-by-aigate` when `log_content=false` |
| `langfuse.observation.model.name` | Same as the legacy `model`: `ModelResolved`, falling back to the `model` parsed from the request body |
| `langfuse.observation.model.parameters` | JSON string of the same scalar parameter whitelist (and string arrays) as the legacy `modelParameters` |
| `langfuse.observation.usage_details` | JSON string with the same shape as the legacy `usageDetails`: `input` (net of `cache_read_input_tokens`), `output`, `total`, plus cache keys only when non-zero |
| `langfuse.observation.level` / `langfuse.observation.status_message` | `ERROR` / error message when status >= 400 or an error message is present; omitted on success; an empty error message falls back to `http.StatusText(status_code)`, then to `request failed`; with `log_content=false` the message is `redacted-by-aigate` (also used as `status.code=2` message) |
| `langfuse.observation.completion_start_time` | First response byte (RFC3339Nano UTC), only when present |
| `langfuse.trace.name` / `langfuse.trace.tags` | `aigate-chat` / `aigate-messages` / `aigate-responses`; `["aigate"]` as a JSON string |
| `langfuse.environment` | Config value (omitted when empty) |
| `user.id` / `session.id` | Same as the legacy `userId` / `sessionId`: request-body `user` / Anthropic `metadata.user_id`, otherwise the gateway user ID; `X-Langfuse-Session-Id`; omitted when empty |
| `gen_ai.usage.input_tokens` / `gen_ai.usage.output_tokens` | With usage present, the same integer values as `langfuse.observation.usage_details` `input` / `output`; with no usage, none of these three usage attributes are sent |
| `langfuse.observation.metadata` | JSON string of the same fields and omission rules as the `metadata` row above (including the gateway `request_id`) |

**traceId normalisation**: OTLP requires a 32-hex `traceId`. By default it is the gateway
request id (itself 32 hex); when a client-supplied `X-Langfuse-Trace-Id` is not 32-hex it is
**derived with sha256** (hex of the first 16 bytes), so the `traceId` equals neither the
client-supplied value nor the gateway request id. The gateway `request_id` is always kept in
`langfuse.observation.metadata`; use that field to reconcile per request. `session.id` still
comes from `X-Langfuse-Session-Id`.

Credentials file and startup example (placeholder values, mode 0600), in the same style as the
snippets above:

```json
{
  "host": "http://localhost:3000",
  "public_key": "pk-lf-...",
  "secret_key": "sk-lf-...",
  "environment": "production",
  "log_content": true,
  "timeout": "5s"
}
```

```bash
chmod 600 /etc/aigate/callback.json
aigate -callback=langfuse_otel -callback-config-file=/etc/aigate/callback.json
# systemd: EnvironmentFile=/etc/aigate/callback.env
#   AIGATE_CALLBACK=langfuse_otel
#   AIGATE_CALLBACK_CONFIG_FILE=/etc/aigate/callback.json
# Docker: docker run -e AIGATE_CALLBACK=langfuse_otel \
#   -e AIGATE_CALLBACK_CONFIG_FILE=/etc/aigate/callback.json \
#   -v /etc/aigate/callback.json:/etc/aigate/callback.json:ro ...
```

## Limitations and risks

- **Content is sent by default**: with `log_content=true` (default) full prompt/completion text
  goes to Langfuse; `log_content=false` makes `input`, `output` and the error message
  `redacted-by-aigate` (`statusMessage` in `langfuse`,
  `langfuse.observation.status_message` in `langfuse_otel`). Model parameters and metadata are
  still reported verbatim. Keep credentials in `-callback-config-file` (0600).
- **Redaction has a named boundary**: with `log_content=false`, `user.id` (request-body `user` /
  Anthropic `metadata.user_id`), `session.id` (`X-Langfuse-Session-Id` header) and the `stop` /
  `stop_sequences` entries of `model.parameters` (`langfuse.observation.model.parameters`) are
  still reported verbatim; all are client-controlled, and `user.id` / `session.id` are each
  capped at 200 bytes.
- **Half-streamed failures are ERROR too**: a request whose client-visible status is 200 but
  whose accounting point is 4xx/5xx (upstream breaks after partial SSE output) is also marked
  `ERROR`; `metadata.billing_status_code` records the accounting status while
  `metadata.status_code` remains the client-visible one.
- **Best-effort, lossy**: bounded queue capacity **256**, full means drop (counted on the
  `Submit` side as `callback_dropped`); delivery failures only warn, with **no retry**; the
  `langfuse` implementation also aggregates the `errors` array of a 2xx (including 207) response
  body into a single warn (`langfuse_otel` does not parse the response body), and that batch is
  not retried.
- **1 MiB truncation per body side**: request-body prefix and accumulated response are each
  capped at 1 MiB (same as `httpx.MaxBodyBytes`), setting `metadata.truncated` on overflow; a
  batch has an **8 MiB byte budget** accumulated from `len(Input)+len(Output)` (raw bodies, not
  the serialised size): the current batch flushes before exceeding it, and a single oversized
  event gets its own batch instead of being split. A batch holds at most 32 events and waits at
  most 2s before flushing.
  **The 8 MiB is only a single-batch POST budget, not a queued-memory cap**: 256 queue slots ×
  1 MiB per body side means up to roughly **512 MiB of body content waiting in memory**.
- **`attempts` is not the physical request count**: see above; L1 retries are invisible.
- **Shutdown shares a 10s budget**: `srv.Shutdown` → requestlog `writer.Stop` →
  `callbackDispatcher.Stop` → remaining queue Stops all share the same 10s; when the budget
  runs out, **undrained events are lost**, with one warn. `callback_dropped` **counts only
  `Submit`-side drops**, not shutdown-leftover or delivery-failure losses.
- **Trace id override risk**: with `X-Langfuse-Trace-Id`, the trace id is no longer the request
  id, and short/repeated ids merge multiple requests into one trace; the gateway request id
  remains as `request_id` in metadata (`metadata` in `langfuse`,
  `langfuse.observation.metadata` in `langfuse_otel`).
- **`background:true` Responses are not traced**, decisions/systemone ingresses are not
  collected, and auth failures and quota rejections produce no trace.
- **With either Langfuse implementation enabled, unknown config keys are startup errors**
  (`DisallowUnknownFields`), and unknown implementation names are startup errors too;
  `timeout` is parsed with `time.ParseDuration`, so an invalid, zero or negative value refuses
  startup (default `5s`). Even with `-callback=none` the config file is read, so a missing
  file or invalid JSON refuses startup.
- **No credentials are sent**: no plaintext API keys, request headers or client credentials;
  identity is only numeric IDs and the end-user identifier (`userId` in `langfuse`, `user.id` in
  `langfuse_otel`).
- **No new HTTP routes and no database schema change**; the core `sql/init.sql` is untouched and
  no MySQL migration is needed.
- **The legacy `langfuse` implementation is incompatible with self-hosted v4 `events_only`
  deployments**: such a deployment accepts only scores; `/api/public/ingestion` returns 207 with
  a 400 for every event, so all trace/generation events are rejected. These instances must use
  `langfuse_otel`, see "Langfuse v4 (OTLP)".
- **OTLP request body limit**: `/api/public/otel/v1/traces` is registered with
  `bodyParser: false` and limits the body via `LANGFUSE_OTEL_INGESTION_MAX_BODY_BYTES`, default
  **512 MiB** (configurable downward); bodies above **16 MiB** are only warned about. The 4.5 MB
  `bodyParser.sizeLimit` belongs to the legacy `/api/public/ingestion` route. The Dispatcher's
  per-batch **8 MiB** byte budget is accumulated from raw bodies (`len(Input)+len(Output)`), not
  the serialised size; v1 does not change the constants.
- **With `log_content=false` and an empty body, the bare marker is still sent**: the `input` /
  `output` attributes are still `redacted-by-aigate` (without JSON quotes), same as the legacy
  `langfuse` implementation; `langfuse.observation.model.parameters` is still extracted from the
  original request body.

## Related documents

- [Deployment and configuration table](deploy.md)
- [Request log plugin](request-log.md)
- [API.md](API.md), [openapi.yaml](openapi.yaml)
- [log-callback.zh-CN.md](log-callback.zh-CN.md) (Chinese mirror)
