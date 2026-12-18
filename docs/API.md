# API Reference

[English](API.md) | [简体中文](API.zh-CN.md)

Tencent Cloud AIGate is a self-hosted LLM API gateway. It answers five surfaces — the data plane, the admin plane, the user plane, the MCP plane, and an unauthenticated health check — and ships an embedded admin console at `/ui/` in the same binary.

All examples below use the base URL `http://127.0.0.1:8080`.

## 1. Overview

### Planes and authentication

| Plane | Path prefix | Authentication | Credential |
|-------|-------------|----------------|------------|
| Data plane | `/v1/*` | `Authorization: Bearer <token>`; `/v1/messages` also accepts `x-api-key` | Data-plane key (`sk-…`) |
| Admin plane | `/admin/*` | `Authorization: Bearer <token>` | Access token of a user with `role=admin` (`gk-…`) |
| User plane | `/api/user/*` | `Authorization: Bearer <token>` | Access token of any enabled user (`gk-…`) |
| MCP plane | `/mcp/*` | `x-api-key` (preferred) or `Authorization: Bearer <token>` | Data-plane key (`sk-…`) |
| Health check | `/healthz` | none | — |
| Build info | `/version` | none | — |

The `Authorization` header value must start with `Bearer ` (case-insensitive scheme match on the admin plane; the data plane requires the exact `Bearer ` prefix). The token is trimmed of surrounding whitespace. Tokens are never accepted from query strings or other headers. On `/v1/messages` and the MCP plane, an `x-api-key` header takes precedence over `Authorization` when both are present.

On the user plane, a `user`-role token is forced to act on its own data; an `admin`-role token may target another user with `?user_id=`.

### Error response format

Every error response — on all planes — uses a single shape, with `code` equal to the HTTP status code:

```json
{
  "error": {
    "message": "invalid API key",
    "type": "error",
    "code": 401
  }
}
```

The one exception is the data plane's `/v1/messages`, which uses the Anthropic error envelope (see that endpoint).

Optionally, an error body may carry extra keys next to the mandatory three. Quota rejections add `unit` (`token` or `cost`) and, for cost rules, `currency` — see §3.10.

### Admin token bootstrap

On startup the gateway ensures that at least one `role=admin` user exists:

| Situation | Behaviour |
|-----------|-----------|
| An admin already exists | Nothing is created. If `-init-admin-token` was supplied, it is ignored and a log line is emitted. |
| No admin, `-init-admin-token <TOKEN>` supplied | The user `admin` is created with that token. |
| No admin, no token supplied | A token is generated and **printed once to stdout** as `initial admin token (shown once): gk-…` |

### Token security semantics

| Rule | Detail |
|------|--------|
| Storage | Only the SHA-256 hash and a display prefix (`sk-abcd1234…wxyz`) are persisted. Plaintext is never stored. |
| One-time disclosure | The plaintext is returned exactly once — at creation and at rotation. No list or detail endpoint ever echoes it. |
| Upstream credentials | Stored only in `credentials.secrets_json` and referenced by `ai_model.credential_id` (upstream rows, `model_type='up'`); plaintext is never returned by any response (see §3.2). Model rows carry no key of their own. |
| Credential secrets | Credential values are returned masked on every read (see §3.2); the plaintext is never echoed back. |
| Webhook secrets | Webhook secrets are write-only: the read side always returns a mask (see §3.8). |
| Rotation | `rotate` replaces the stored token hash and prefix; the previous credential stops working immediately. |
| Presentation | `token` is omitted from responses outside creation/rotation (`omitempty`). |

### Request body limits

- The data plane (`/v1/*`) caps request bodies at **200 MiB** by default, configurable with `-max-request-body-mb` (`AIGATE_MAX_REQUEST_BODY_MB`, 1–1024); the admin and user planes stay at 1 MiB. Larger bodies are rejected outright — never truncated: the data plane returns `413`, the admin and user planes return `400`, all with `request body too large`.
- Write endpoints require a JSON object body. An empty body yields `400`: the data plane reports `invalid json body`; the admin and user planes append the parser cause, e.g. `invalid json body: EOF`.
- The MCP plane (`/mcp*`) is capped separately by the MCP SDK at **8 MiB** (`MaxRequestBodyBytes`), outside the 1 MiB `httpx` limit; `tools/call` arguments can be large text.

## 2. Data plane

### POST /v1/chat/completions

Forward an OpenAI-style chat completion request to the upstream model bound to the presented key. Streaming and non-streaming are both supported; for `anthropic-messages` models the request/response are translated to and from the Anthropic Messages API.

**Authentication:** `Authorization: Bearer sk-…`

**Request fields**

The body is an OpenAI Chat Completions object. The gateway reads and rewrites only the fields below; everything else is forwarded untouched.

| Field | Type | Required | Notes |
|-------|------|----------|-------|
| `model` | string | **yes** | Target model. Must be non-empty and resolve to a downstream service model (`ai_model.name_key` with `model_type='down'`) that this key is bound to (see resolution rules). |
| `stream` | bool | no | `true` selects SSE streaming. |
| `max_tokens` | integer | Truncated down to the key's `max_tokens` limit when that limit is `> 0`. |
| `max_completion_tokens` | integer | Truncated by the same ceiling. |
| any other field | — | no | Passed through as-is. |

**Gateway transformations (before forwarding)**

| Transformation | Rule |
|----------------|------|
| Model substitution | The body's `model` is replaced with the resolved upstream `model_id` (original casing preserved). The client's value is never forwarded verbatim. |
| `max_tokens` cap | Applies only when the key's `max_tokens > 0`. Both `max_tokens` and `max_completion_tokens` are capped if present. If **neither** is present, `max_tokens` is injected at the limit. If the limit is `<= 0`, the body is left untouched. The model's `max_output_tokens` is a capability declaration and never caps a request. |
| Parameter normalisation | For OpenAI-type upstreams, GPT-5+ and o-series models receive the parameter under `max_completion_tokens` instead of `max_tokens` (and vice versa for other models). |
| Streaming | For `stream: true`, an OpenAI-type upstream additionally receives `stream: true` and `stream_options.include_usage: true`. |
| Custom headers | See "Custom header passthrough" below. |

**Model resolution rules**

A request names a **downstream service model** (`ai_model` row with `model_type='down'`), not an upstream row. The
service model's `name_key` (its `name` lower-cased, trimmed and with `/` `:` normalised to `-`)
is the only match key: case and `/`/`:`/`-` differences are absorbed by that normalisation,
and there is **no** `provider/model_id` prefix disambiguation.

| Client `model` | Result |
|----------------|--------|
| absent or empty string | `400 model is required`. There is no default (primary) model. |
| matches a **bound** enabled service model, whose candidate set is non-empty | Forward to the candidate selected by the service model's routing strategy (`routing_strategy` / `routing_strategy_args`). The served upstream is reported in `X-AIGate-Routed-Model`. |
| no service model with that `name_key` (unknown, or disabled) | `400 unknown model`. |
| service model exists but the key is not bound to it | `400 model not allowed for this key`. |
| bound service model, but its candidate set is empty (most specific scope tier matched yet all its upstreams are disabled / none usable) | `400 no available upstream model for this model`. The gateway never falls back to a wider scope tier. |

A service model resolves its **candidates** from `ai_model_targets` edges in the most
specific matching scope tier, `key` > `user` > `group` > `global`; the selected candidate is
chosen by the service model's `routing_strategy` / `routing_strategy_args` (built-ins:
`decision`, `simple-shuffle`, `least-busy`, `latency-based`, `usage-based` and `cost-based`;
see §3.11). Ties and any strategy error fall back to the first candidate ordered by
`(priority, upstream_id)`. Within one scope tier, priority is only an ordering hint,
not a hard tier or a uniqueness constraint, so several upstreams may share a priority. The
candidate set is also the fallback chain: when an
upstream fails after retries and the selected upstream's `compat_options.fallback` is `on`,
the next candidate is tried (see §3.11 and the `compat_options` table in §2).

A candidate edge may point at an `up` row (a direct forwarding target) **or at another
`down` row** (recursive routing): the down candidate is resolved through its own routing
strategy and candidate edges before returning. Recursion is checked as follows: a path that
revisits a router already on the current path fails the request with
`400 routing loop detected`; more than 4 nested levels under the requested router fails with
`400 routing depth limit exceeded`. Recursive hops only consider `global` scope edges (the
key / user / group scope tiers of a down candidate are not re-evaluated, because the
requested key did not bind that downstream name); the request's key must still be bound to
the **requested** service model (`model not allowed for this key` otherwise). A fallback
chain that reaches a down candidate resolves it recursively too. The response body and
`Resolved` identity fields keep the **outermost** requested downstream name, while
`X-AIGate-Routed-Model` reports the `model_id` of the finally selected `up` row.

Three independent switches gate a candidate: the downstream service model row's `enabled`,
the edge `ai_model_targets.enabled`, and the target `ai_model` row's `enabled`. A disabled
downstream name is `unknown model`; a disabled upstream inside the matched tier surfaces as
`no available upstream model for this model`.

Upstream credentials are resolved live from the selected candidate's `credential_id` (first
header secret). A missing, disabled or undecryptable credential is **not** a terminal error:
the gateway logs a warning, skips that candidate and tries the next one; only when every
candidate is unusable does the request fail with `500 internal server error`.

The same resolution, quota, and `max_tokens` logic applies to `/v1/chat/completions`,
`/v1/messages`, and `/v1/responses`.

**Response headers**

| Header | Meaning |
|--------|---------|
| `X-AIGate-Routed-Model` | The upstream `model_id` that actually served the request. |
| `X-AIGate-Fallback-Model` | Present only when a fallback to another candidate succeeded; carries that candidate's upstream `model_id`. `X-AIGate-Routed-Model` is updated to the final target. |

The response body **echoes the downstream name the client asked for** (the
`ai_model.name` of the requested down row); it never carries the upstream `model_id`. The same downstream-name
echo applies to `response_states.request_model`, webhook events and `GET /v1/models` (see §2
`GET /v1/models`).

**Custom header passthrough**

A model may declare `custom_http_headers` (a JSON object of string values). Passthrough is all-or-nothing:

| Condition | Behaviour |
|-----------|-----------|
| Every configured header is present on the inbound request with an **exactly equal** value | Those headers are forwarded to the upstream (canonicalised name). |
| Any configured header is missing or has a different value | **No** custom header is forwarded at all, and a warning is logged. |
| Model has no `custom_http_headers` | No custom header handling. |

**Request example**

```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer <SK_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "glm-5.1",
    "messages": [{"role": "user", "content": "hello"}],
    "stream": false
  }'
```

**Response — non-streaming**

The upstream status code and response body are passed through **verbatim** (no re-wrapping). A `200` therefore contains whatever the upstream returned, e.g.:

```json
{
  "id": "chatcmpl-…",
  "object": "chat.completion",
  "created": 1730000000,
  "model": "glm-5.1",
  "choices": [
    {
      "index": 0,
      "message": {"role": "assistant", "content": "hi"},
      "finish_reason": "stop"
    }
  ],
  "usage": {"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7}
}
```

Upstream error statuses (e.g. `400`, `429`) are also passed through unchanged, with the upstream body.

**Response — streaming (`stream: true`)**

The response uses `Content-Type: text/event-stream` with `Cache-Control: no-cache` and `X-Accel-Buffering: no`, and is flushed incrementally. For an `anthropic-messages` upstream the Anthropic SSE events are converted into OpenAI `chat.completion.chunk` frames and terminated with `data: [DONE]`. If the upstream returns a non-`200` status before the stream starts, that status and body are passed through as JSON. Usage is recorded after the stream ends.

**Errors**

| Status | `message` | Cause |
|--------|-----------|-------|
| 401 | `missing API key` / `invalid API key` | No `Authorization` header (`missing`) vs malformed, unknown, or disabled key (`invalid`). |
| 400 | `failed to read request body` | The request body could not be read. |
| 413 | `request body too large` | The request body exceeds the data-plane limit (default 200 MiB, `-max-request-body-mb`); rejected outright, never truncated. |
| 400 | `invalid json body` | The body is not a JSON object. |
| 400 | `model is required` | No `model` field, or it is empty. |
| 400 | `unknown model` | No enabled service model has this `name_key` (unknown or disabled). |
| 400 | `model not allowed for this key` | The service model exists and is enabled, but the key is not bound to it. |
| 400 | `no available upstream model for this model` | No usable candidate in the most specific scope tier (e.g. all its upstreams are disabled). Never falls back to a wider tier. |
| 400 | `routing strategy is not available` | The service model's `routing_strategy` names no registered strategy (configuration error). |
| 400 | `routing loop detected` | A `down` candidate re-enters a router already on the current resolution path. |
| 400 | `routing depth limit exceeded` | Recursive resolution exceeds 4 nested levels under the requested router. |
| 429 / 403 | `Global token quota exceeded` / `Model daily token quota exceeded` / `User token quota exceeded` / `Key token quota exceeded` | A quota check rejected the request. The status is `-quota-exceeded-status` (default `429`) and a `Retry-After` header is set. The body also names the measurement: `unit` (`token` or `cost`) and, for cost rules, `currency` — see §3.10. |
| 429 | `Key rate limit exceeded (rpm\|tpm)` / `Key model rate limit exceeded (rpm\|tpm)` / `Upstream model rate limit exceeded` | A rate limit bucket is full. Always `429` with `Retry-After` (seconds, ≥ 1), unrelated to `-quota-exceeded-status`; see "429 rate limiting" below. |
| 500 | `internal server error` | Failed to resolve the model (database error), or every candidate's credential is missing/disabled/undecryptable. |
| 500 | `streaming not supported by server` | `stream: true` but the server cannot flush the response. |
| 502 | `failed to connect to LLM backend` | Non-streaming: DNS/connect/TLS/timeout failure reaching the upstream. Details (including upstream addresses) are logged server-side only. |

#### 429 rate limiting

This ingress (like `/v1/messages` and `/v1/responses`) is rate limited by three independent
bucket groups: the key overall (`api_keys.rpm_limit` / `tpm_limit`), the key × downstream
service model (`model_rpm_limit` / `model_tpm_limit` on the key), and the selected upstream
provider model (`ai_model.rpm_limit` / `tpm_limit` on the selected `up` row). `0` = unlimited. Buckets use a fixed
**60 s** window (TTL-driven; Redis keys are prefixed `aigate:rl:`), so a burst at a window
boundary is possible. RPM is counted once per request and never refunded; TPM reserves the input
estimate plus an output reserve (default 1024) and is settled against real usage when the request
ends (multi-return / less-make-up). Config changes take effect immediately. Redis command errors
fail open with a `slog.Warn` (no failover to in-process counting); see "Rate limiting" in
`docs/deploy.md`.

A rate-limited request **always** returns `429` with `Retry-After` in seconds (≥ 1), regardless
of `-quota-exceeded-status` (that flag only governs usage-quota rejections). Here and on
`/v1/responses` the body is the OpenAI-style error envelope; `/v1/messages` uses the Anthropic
`rate_limit_error` envelope, also with `Retry-After`. Messages are
`Key rate limit exceeded (rpm|tpm)`, `Key model rate limit exceeded (rpm|tpm)` and
`Upstream model rate limit exceeded`. No `X-RateLimit-*` headers are returned and no new webhook
event types are emitted.

An upstream whose bucket is full is skipped for the next candidate in the chain; when all are
full and no attempt was made the response is `429` (breaker-only skips keep `502`; once an attempt
occurred the existing failure semantics remain). For `background: true` Responses, the primary
upstream is reserved before the queued row is created (full → `429`, no row). `/v1/decisions`,
`/v1/systemone`, internal routing decision calls, the MCP plane and `GET /v1/models` are **not**
rate limited.

### POST /v1/messages

Anthropic Messages ingress. Forward an Anthropic-format request to the upstream model bound to the presented key, preserving Anthropic semantics for Anthropic upstreams and translating for OpenAI-compatible ones. Streaming and non-streaming, text, images, and tool calls are supported.

**Authentication:** `x-api-key: sk-…` (preferred) or `Authorization: Bearer sk-…`. Authentication failures always use the Anthropic error envelope.

**Request fields**

The body is an Anthropic Messages object. The gateway validates and rewrites only the fields below.

| Field | Type | Required | Notes |
|-------|------|----------|-------|
| `model` | string | **yes** | Must be non-empty. Resolved against the key's bindings exactly as on `/v1/chat/completions`. |
| `max_tokens` | integer | **yes** | Must be an integer `> 0`. Truncated down to the key's `max_tokens` limit when that limit is `> 0`. |
| `stream` | bool | no | `true` selects Anthropic SSE streaming. |
| `messages` / `system` / `tools` / `tool_choice` / `thinking` / `stop_sequences` | — | no | See the two upstream paths below. |
| any other field | — | no | Preserved in passthrough; otherwise forwarded as far as the conversion allows. |

Validation order: `model` missing → `400 model is required`; `max_tokens` missing or `<= 0` → `400 max_tokens is required`.

**Upstream paths**

The resolved upstream model's `protocol_type` selects one of two paths:

| Upstream | Behaviour |
|----------|-----------|
| `anthropic-messages` | **Native passthrough.** The inbound body is forwarded unchanged except that `model` is replaced with the resolved upstream ID and `max_tokens` is capped by the key limit. Anthropic-only fields such as `cache_control` are therefore preserved end to end. Upstream responses (JSON or SSE) are returned verbatim. |
| `openai-completions` (and any other type, including `openai-responses`) | **Translation.** The Anthropic request is converted to an OpenAI request (`system` → a system message, images → data URIs, `tool_use`/`tool_result` → `tool_calls`/`role=tool`, `tools`/`tool_choice`/`stop_sequences` mapped), and the OpenAI response or SSE stream is translated back into Anthropic format. |

Passthrough request headers: `x-api-key` (resolved upstream key), `anthropic-version` (inbound value, defaulting to `2023-06-01`), `anthropic-beta` (forwarded when present), plus any matched `custom_http_headers`.

Upstream timeouts: 5 minutes non-streaming, 30 minutes streaming.

**Streaming event sequence**

For the translation path, the SSE stream is a well-formed Anthropic event sequence:

```text
message_start → content_block_start → content_block_delta* → content_block_stop
             → (further blocks) → message_delta → message_stop
```

The passthrough path forwards the upstream's own Anthropic event stream unchanged. Either way, usage is recorded after the stream ends (input/cache counts come from `message_start.message.usage`, output from `message_delta.usage`).

**Response — non-streaming**

A `200` returns the Anthropic Messages response object (verbatim for passthrough; translated from the OpenAI response for the conversion path).

**Errors**

All errors use the Anthropic envelope:

```json
{
  "type": "error",
  "error": {"type": "invalid_request_error", "message": "max_tokens is required"}
}
```

| Status | `error.type` | Cause |
|--------|--------------|-------|
| 401 | `authentication_error` | Missing or invalid/disabled key. |
| 400 | `invalid_request_error` | Unreadable body, invalid JSON, missing `model`, or missing/zero `max_tokens`; `unknown model` / `model not allowed for this key` / `no available upstream model for this model` from model resolution; also a translation failure. |
| 413 | `invalid_request_error` | The request body exceeds the data-plane limit (default 200 MiB, `-max-request-body-mb`); rejected outright, never truncated. |
| 429 / 403 | `rate_limit_error` | Quota exceeded (same status as configured by `-quota-exceeded-status`); a `Retry-After` header is set. |
| 429 | `rate_limit_error` | Rate limit exceeded; **always** `429` (unrelated to `-quota-exceeded-status`) with `Retry-After` (seconds, ≥ 1). See "429 rate limiting" below. |
| 500 | `api_error` | Internal error, or streaming not supported by the server. |
| 502 | `api_error` | Could not connect to the upstream, or the upstream response could not be translated. |

#### 429 rate limiting

The same 60 s fixed-window limiter as `/v1/chat/completions` applies (see its "429 rate limiting"
note): three independent bucket groups — key overall, key × downstream service model, and the
selected upstream provider model — with `0` = unlimited. Rate limiting is **always** `429` with
`Retry-After` (seconds, ≥ 1), unrelated to `-quota-exceeded-status`; on this ingress the body is
the Anthropic `{"type": "error", "error": {"type": "rate_limit_error", "message": "…"}}`
envelope, while chat/responses use the OpenAI-style error body. The messages are
`Key rate limit exceeded (rpm|tpm)`, `Key model rate limit exceeded (rpm|tpm)` and
`Upstream model rate limit exceeded`. No `X-RateLimit-*` headers, no new webhook events.

An upstream whose bucket is full is skipped for the next candidate; all full with no attempt →
`429` (breaker-only skips keep `502`). `/v1/embeddings` uses the same buckets (key overall, key ×
service model, upstream model). `/v1/decisions`, `/v1/systemone`, internal routing
decision calls, the MCP plane and `GET /v1/models` are **not** rate limited.

**Known limitations**

- The translation path (OpenAI-compatible upstream) is **lossy** for fields that have no OpenAI equivalent — `cache_control` in particular is dropped. Use an `anthropic-messages` upstream when cache-control breakpoints matter.
- Unknown request fields are ignored rather than rejected (forward compatible).

```bash
curl http://127.0.0.1:8080/v1/messages \
  -H "x-api-key: <SK_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4",
    "max_tokens": 256,
    "messages": [{"role": "user", "content": "hello"}]
  }'
```

### GET /v1/models

`mode` is derived from the protocol family of the service model's candidate upstreams: any candidate in the embedding family (`openai-embeddings`) → `"embedding"`; otherwise any candidate in the decision family (`openai-decisions` / `systemone`) → `"decisions"`; otherwise (including no candidate edges) → `"chat"`. Downstream rows do not store an upstream protocol; `mode` is computed per request from the `ai_model_targets` edges.

List the models available to the presented key, in OpenAI list format.

**Authentication:** `Authorization: Bearer sk-…`

**Response**

| Field | Type | Notes |
|-------|------|-------|
| `object` | string | Always `"list"`. |
| `data[].id` | string | The **downstream service model `name`** (the same name the client sends as `model`). |
| `data[].object` | string | Always `"model"`. |
| `data[].created` | integer | Unix seconds at request time (not a stored timestamp). |
| `data[].owned_by` | string | Always `"aigate"`. |
| `data[].context_window` | integer \| null | Context window in tokens, so a downstream agent can budget its prompt. `null` when not configured. |
| `data[].max_output_tokens` | integer \| null | Largest output the model can produce. `null` when not configured. Must never be confused with the key's `max_tokens` limit, which is a gateway-side cap. |
| `data[].supports_image` | bool | Whether the model accepts image input. `false` when not configured. |
| `data[].effort_levels` | string[] \| null | Accepted `reasoning_effort` values, ascending (`none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`). `null` when not configured. |
| `data[].name` | string | Display name (`model_name`); falls back to `id`. |
| `data[].display_name` | string | Same value as `name`; the alias read by Claude Code gateway discovery. |
| `data[].context_length` | integer | Same value as `context_window`; omitted when unconfigured. |
| `data[].max_input_tokens` | integer | Derived input ceiling: `context_window - max_output_tokens`, or `context_window` when the output limit is absent. Omitted when the subtraction is `<= 0` or nothing is configured. This is a **derived** value, not a pass-through of an upstream number. |
| `data[].input` / `data[].input_modalities` | string[] | `["text","image"]` when `supports_image`, otherwise `["text"]`. |
| `data[].output_modalities` | string[] | Always `["text"]`. |
| `data[].mode` | string | Derived from candidate upstream protocol families: `"embedding"`, `"decisions"`, or `"chat"` (default, including no candidates). |
| `data[].effort.supported_levels` | string[] | `effort_levels` without `none`; omitted when unconfigured or when only `none` was configured (nothing left to advertise). |
| `data[].supported_reasoning_levels` / `data[].reasoning.supported_efforts` | string[] | `effort_levels` without `minimal` (`none` stays as the off switch); omitted when unconfigured or when filtering leaves no level. |

Only the key's bound **enabled** downstream service models are returned; each appears once under
its `name`. There is no synthetic `auto` item. A key holding the wildcard binding
(`service_model_id: 0`) lists every enabled downstream service model, including ones added later.

**Fetching from an upstream whose `max_input_tokens` is a true input ceiling**: that
number is treated as the context window, so the downstream `max_input_tokens` is that
value minus the model's output limit. `POST /admin/provider-models/discover` returns exactly what the
upstream declared, so review `model_info` before saving if the upstream's own numbers are an
input ceiling rather than a total capacity.

The alias fields are projections of the same four capability declarations. Fields derivable from
identity or gateway behaviour (`name`, `display_name`, `input`, `input_modalities`,
`output_modalities`, `mode`) are present on every row; capability-derived fields
(`context_length`, `max_input_tokens`, `effort`, `supported_reasoning_levels`, `reasoning`) are
**omitted** when their truth is unconfigured or when filtering leaves no value to advertise — they
never appear as `null`, empty arrays or empty objects. `context_window` is the **input plus output** token capacity ([DeepSeek's definition](https://api-docs.deepseek.com/zh-cn/api/list-models.md)),
and `context_length` is the same number. The `auto` pseudo-model keeps its minimal four-field
shape. No `default_level` / `default_effort` is advertised because the gateway has no such truth.

The four capability fields are **declarations only**: they are set on the model in the admin
plane and passed through verbatim so downstream agents can size their requests. The gateway
does not enforce them — it does not reject long prompts, image input or an unlisted
`reasoning_effort`. Output length is still capped solely by the key's `max_tokens`.

```bash
curl http://127.0.0.1:8080/v1/models \
  -H "Authorization: Bearer <SK_TOKEN>"
```

```json
{
  "object": "list",
  "data": [
    {
      "id": "glm-5.1",
      "object": "model",
      "created": 1730000000,
      "owned_by": "aigate",
      "context_window": 200000,
      "max_output_tokens": 128000,
      "supports_image": true,
      "effort_levels": ["low", "medium", "high"]
    }
  ]
}
```

**Errors**

| Status | `message` |
|--------|-----------|
| 401 | `missing API key` / `invalid API key` |
| 500 | `internal server error` |

### POST /v1/responses

OpenAI Responses API ingress. Forwards a Responses request to the upstream model bound to the
presented key: native passthrough for `openai-responses` upstreams, translation through chat
completions for `openai-completions` / `anthropic-messages` upstreams. Streaming and
non-streaming, text, images and function tool calls are supported, along with the four stateful
options `store`, `previous_response_id`, `conversation` and `background`.

**Authentication:** `Authorization: Bearer sk-…`. Errors use this document's `ErrorResponse`
envelope (**not** the Anthropic envelope), with `code` equal to the HTTP status code.

> ⚠️ **Privacy warning 1: `store` defaults to `true` — omitting it still persists.**
>
> Under OpenAI semantics the default value of `store` is `true`. So **when the client sends no
> `store` field at all, the gateway still writes this turn's conversation content to the database**,
> retained for 7 days by default (`-response-retention-days`). This is the opposite of the intuition
> that nothing is saved unless explicitly requested.
>
> | Goal | How |
> |------|-----|
> | Do not persist this turn | Send `"store": false` **explicitly**. |
> | Forbid persistence site-wide | Start with `-allow-response-storage=false` (or `AIGATE_ALLOW_RESPONSE_STORAGE=false`): every request is treated as `store:false` and all stateful features are unavailable. |
> | Shorten retention | `-response-retention-days` (default `7`, `0` = keep forever). |
>
> With storage disabled site-wide, an **explicit** `"store": true` returns `400 response storage is
> disabled on this gateway` — the gateway rejects it outright instead of silently rewriting it to
> `store:false`, which would leave you believing the data was saved when it was not.

> ⚠️ **Privacy warning 2: `store: false` ≠ "does not read the database".**
>
> Whenever a request carries `previous_response_id` or `conversation`, the gateway **still reads**
> the parent row's history and prepends it to this request's `input` before sending it upstream.
> `store: false` only means "**this turn's result is not written to storage**". It is **not** a
> privacy switch: the previous turn's content is still read out and sent to the upstream provider.
>
> To touch no history at all, send neither `previous_response_id` nor `conversation`, and pass
> `"store": false` explicitly.

**Request fields**

The request body is an OpenAI Responses object. The gateway only reads and rewrites the fields
below; every other field is forwarded verbatim on the passthrough path.

| Field | Type | Required | Notes |
|-------|------|----------|-------|
| `model` | string | no | Target model. Resolution rules are identical to `/v1/chat/completions` (downstream service model `name_key`; `model is required` / `unknown model` / `model not allowed for this key` / `no available upstream model for this model`). |
| `input` | string \| array | **yes** | A string, or an array of input items. On the translation path, producing no chat message at all yields `400 invalid input`. |
| `instructions` | string | no | System prompt. Mapped to a system message on the translation path; **not** written into the conversation history snapshot (so a later turn does not re-inject it). |
| `stream` | bool | no | `true` selects SSE streaming. |
| `max_output_tokens` | integer | no | Capped by the key's `max_tokens` limit when that limit is `> 0`. |
| `tools` | array | no | Responses flat tool array; a non-array yields `400 invalid tools`. |
| `tool_choice` / `text` / any other field | — | no | Forwarded verbatim on the passthrough path; forwarded as far as it maps on the translation path. |
| `store` | bool | no | **Defaults to `true`** (i.e. persisted by default — see warning 1). A non-boolean yields `400 invalid store`. |
| `previous_response_id` | string | no | Continue from the given turn (see warning 2). |
| `conversation` | string \| `{"id": "…"}` | no | Continue from the newest completed row in the conversation (see warning 2). |
| `background` | bool | no | `true` runs the request asynchronously (see "Background execution" below). |

**Stateful rules**

| Case | Behaviour |
|------|-----------|
| `previous_response_id` and `conversation` both present | `400 previous_response_id and conversation are mutually exclusive`. |
| `previous_response_id` names a row that is missing, **owned by another user**, or already pruned | `404 previous response not found`. All three cases share the **same code and wording**, leaving no gap for enumerating another user's response IDs. |
| `conversation` names a conversation with no usable row | Treated as a new conversation (no error). |
| The newest row in a conversation is `DELETE`d | That `conversation` falls back to the previous row; with no earlier row it is treated as a new conversation. |
| The parent row's `items` snapshot is corrupt | Degraded to "no history" (the request does not fail). |
| Site `-allow-response-storage=false` plus any stateful field | `400`: `previous_response_id`/`conversation` report `response storage is disabled on this gateway, previous_response_id and conversation are unavailable`; `background:true` reports `response storage is disabled on this gateway, background is unavailable`. |

The history used for continuation is a **cumulative snapshot**: each row's snapshot = the previous
history + this turn's `input` + this turn's output items, **excluding** `instructions`. Another
data-plane key belonging to the same user may continue that user's rows (ownership is checked per
user, not per key).

> ⚠️ **All data-plane keys of the same user share one conversation space.**
> Ownership is checked per **user**, not per key — that way rotating a key does not orphan existing
> conversations. The trade-off: if you issue several keys for one user to serve **different
> downstream applications**, application B can read application A's full conversation history if it
> obtains A's `previous_response_id`. `conversation` deserves extra care: its ID is an arbitrary
> client-supplied string, so the same name refers to the same history for that user.
> **To isolate applications, give each one its own user** rather than relying on separate keys.

**Upstream paths**

The resolved upstream model's `protocol_type` selects the path:

| Upstream | Behaviour |
|----------|-----------|
| `openai-responses` | **Passthrough.** The request body is forwarded verbatim (only `model` is replaced with the upstream ID and `store:false` is **forced**) to `<url>/responses`. The upstream response and SSE stream are relayed as-is, rewriting only `id` / `model` in terminal events. |
| `openai-completions` / `anthropic-messages` | **Translation.** The Responses request is converted to an OpenAI chat request (`instructions`/system → system message, input items → messages, `max_output_tokens` → `max_tokens`, `text.format` → `response_format`, flat `tools` → nested `tools`), and the chat response or SSE deltas are translated back into a Responses response / event sequence. |

Both paths **force the upstream `store: false`** — the gateway never duplicates your data into the
upstream vendor's storage. Upstream timeouts are the same on both: 5 minutes non-streaming,
30 minutes streaming.

**Response — non-streaming**

`200` returns a Responses response object. `id` is always a gateway-generated `resp_` + 32 hex
digits, never a passthrough of the upstream ID; the upstream ID is not recorded or exposed.

```json
{
  "id": "resp_0f3a6c1d8b2e4a7c9d5f1b3e6a8c0d2e",
  "object": "response",
  "model": "glm-5.1",
  "status": "completed",
  "output": [
    {
      "type": "message",
      "role": "assistant",
      "content": [{"type": "output_text", "text": "hi", "annotations": []}]
    }
  ],
  "usage": {
    "input_tokens": 5,
    "output_tokens": 2,
    "total_tokens": 7,
    "input_tokens_details": {"cached_tokens": 0},
    "output_tokens_details": {"reasoning_tokens": 0}
  }
}
```

`status` values: `queued`, `in_progress`, `completed`, `incomplete`, `failed`, `cancelled`.
An upstream `finish_reason=length` yields `incomplete` with
`incomplete_details: {"reason": "max_output_tokens"}` — truncation is reported explicitly, never
silently treated as success. `failed` carries `error: {"message": "…", "type": "background_error"}`;
common `message` values include `failed to connect to LLM backend`,
`upstream returned status <code>`, `invalid upstream response` and `internal server error`.

**Response — streaming (`stream: true`)**

`Content-Type: text/event-stream` with `Cache-Control: no-cache` and `X-Accel-Buffering: no`. The
translation path's event order is:

```text
response.created → response.in_progress
  → response.output_item.added → response.content_part.added
  → response.output_text.delta* → response.output_text.done
  → response.content_part.done → response.output_item.done
  → response.completed（or response.incomplete / response.failed / error）
```

When the chat upstream streams tool calls, each one becomes its own `function_call` item:

```text
response.output_item.added
  → response.function_call_arguments.delta* → response.function_call_arguments.done
  → response.output_item.done
```

`message` and `function_call` items do not share `output_index`. If the upstream fails mid-stream,
the gateway emits `event: error` followed by a terminal event — a truncated stream is never reported
as `status: "completed"`.

The passthrough path relays the upstream's own Responses event stream as-is, rewriting only `id` /
`model` in terminal events. Usage is recorded after the stream ends.

**Model compatibility options (`compat_options`)**

A model's `compat_options` (see §3.1 `POST /admin/provider-models`) adapts `/v1/responses` traffic to its upstream. All fields are optional; an empty object means "no adaptation" and keeps the behaviour described above.

| Field | Type | Effect |
|-------|------|--------|
| `default_max_output_tokens` | integer | Filled in when the client sends no `max_output_tokens` (Anthropic otherwise defaults to 4096 and long agent turns end as `incomplete`). |
| `max_output_tokens_limit` | integer | Model-level cap on `max_output_tokens`; the key's `max_tokens` still applies and the stricter value wins. |
| `default_reasoning_effort` | string | Filled in when the client sends no `reasoning.effort` (`none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`). |
| `upstream_headers` | object | Fixed headers sent on every upstream call (e.g. `anthropic-beta`); they win over passthrough `custom_http_headers`. Authentication and transport headers are rejected. At most 32 entries. |
| `responses_route` | string | `anthropic-messages` models only: `chat` (default) translates through chat completions; `messages` translates Responses ⇄ Anthropic Messages directly — see below. |
| `anthropic_thinking` | object | `messages` route: the `thinking` object sent upstream as-is (e.g. `{"type":"adaptive"}`). With `type: adaptive`, `reasoning.effort` maps to `output_config.effort`. When unset, a `reasoning.effort` yields `{"type":"enabled","budget_tokens":N}`. |
| `reasoning_history` | string | `openai-responses` models: which history `reasoning` items are forwarded — `keep` (default), `openai_only` (drop plain-text reasoning and non-OpenAI ciphertext, e.g. after switching from another model mid-session) or `drop`. |
| `strip_images` | bool | Replace input images with a short text note (upstreams that reject or silently ignore images). |
| `repair_history` | bool | `openai-responses` models: repair history before passthrough — drop item ids in foreign formats or with a prefix that does not match the item type (strict upstreams reject them after a mid-session model switch), repair or drop malformed tool arguments, rename duplicate `call_id`s, drop `__unknown_tool__` placeholder calls and unwrap serialized `[{type=text, text=…}]` assistant text. The `messages` route always applies these repairs and also drops unpaired calls/results. |
| `max_retries` | integer | Every data-plane route: retries (0–5, backoff 1 s then 3 s) on connection errors, `429`, `5xx` and `529` **before any byte reaches the client**. Request bodies are replayed; abandoned response bodies are drained and closed. `4xx` is never retried. |
| `stream_idle_timeout_seconds` | integer | `messages` route: longest silence between upstream SSE events (0–3600, `0` = unlimited); on timeout the stream ends with `response.failed`. |
| `fallback` | string | `off` (default) or `on`. When `on`, a request that still fails after `max_retries` is retried against the next candidate in the **same downstream service model's candidate set** (ordered by `(priority, upstream_id)`, excluding the one already tried), the candidate set being the most specific matching scope tier's edges. Only happens **before the first byte is written**; `4xx` never falls back; a target whose `context_window` cannot hold the same history is skipped. The upstream actually used is in the `X-AIGate-Fallback-Model` response header, and `X-AIGate-Routed-Model` is updated to it. |
| `breaker_threshold` | integer | Open a per-model circuit breaker after this many consecutive availability failures **within a 60 s window** (0–100, `0` = disabled). While open, the model is skipped entirely — including as a fallback target. The counter is cleared by a success, by a failure more than 60 s after the previous one, and by the cooldown elapsing (so a model that fails twice a day is never tripped, and an upstream that stays down still gets a probe after its cooldown). |
| `breaker_cooldown_seconds` | integer | How long the breaker stays open (0–3600, default 30 when `breaker_threshold` is set). Requires `breaker_threshold`. |

The `messages` route keeps what the chat translation loses: `instructions` and leading `system` / `developer` messages become `system`; thinking blocks are returned as `reasoning` items whose `encrypted_content` (prefix `aigate-anthropic-thinking-v1:`) replays the signed block on the next turn; `custom` tools (e.g. Codex `apply_patch`) are projected to a single `input` string parameter and returned as `custom_tool_call`; `namespace` tools are flattened; hosted tools are dropped; images inside tool results move to their own user message. Inline (base64) images bound for an Anthropic upstream are normalized first: WebP is re-encoded as PNG (Anthropic intermittently rejects some WebP files — large, lossless or ICC-tagged — with `400 Could not process image`, and an image left in history then fails every later turn), and images over 8000 px or 5 MB are scaled down. Images that cannot be decoded, and GIFs, are forwarded unchanged. History is repaired before conversion (non-object arguments, duplicate `call_id`s and unpaired calls/results). If the upstream rejects a replayed thinking signature with `400`, the request is retried once without history thinking. A context-length `400` on a streaming request ends as `response.failed` with `code: context_length_exceeded`, so Codex compacts the history and retries. On every route, reasoning items produced by the `messages` route are dropped before an `openai-responses` passthrough.


**Background execution (`background: true`)**

1. The gateway first completes authentication, model resolution and quota checks — **a rejected
   request never leaves a row behind**; it then inserts a row with `status: queued` and **returns
   that object immediately** (HTTP `200`).
2. The background task advances the status to `in_progress` and finally settles on `completed` /
   `failed` (or `cancelled` after a cancel).
3. The client polls `GET /v1/responses/{id}`. The `POST` reply and the `GET` before the background
   write-back are **the same row, byte-for-byte identical**.
4. Total task time is bounded by `-response-background-timeout` (default `30m`).

`background: true` requires persistence (the result needs somewhere to live): `store` is always
`true`, and an explicit `store: false` returns `400 background requires store to be true` (a
self-contradiction in the parameters, checked before the site switch).

A process restart can leave in-flight rows nobody will ever advance: after startup the gateway
marks `queued` / `in_progress` rows older than the background timeout as `failed` every minute,
with `error.message` set to `interrupted by restart`. In a multi-instance deployment the background
task runs on **the instance that received the request** and is not migrated; the status lives in the
database, so polling another instance still observes the correct status.

**Errors**

| Status | `message` | Cause |
|--------|-----------|-------|
| 401 | `missing API key` / `invalid API key` | No `Authorization` header vs malformed, unknown or disabled. |
| 400 | `failed to read request body` | The request body could not be read. |
| 413 | `request body too large` | Body exceeds the data-plane limit (default 200 MiB, `-max-request-body-mb`); rejected outright, never truncated. |
| 400 | `invalid json body` | The body is not a JSON object. |
| 400 | `invalid input` / `invalid tools` | `input` produced no message / `tools` is not an array (translation path). |
| 400 | `invalid store` / `invalid background` | A field that must be boolean is not. |
| 400 | `previous_response_id and conversation are mutually exclusive` | Both continuation fields present. |
| 404 | `previous response not found` | Parent row missing, owned by another user, or pruned. |
| 400 | `background requires store to be true` | `background:true` conflicts with an explicit `store:false`. |
| 400 | `response storage is disabled on this gateway` | Storage disabled site-wide but the client explicitly asked for `store:true`. |
| 400 | `response storage is disabled on this gateway, previous_response_id and conversation are unavailable` | Storage disabled site-wide but a continuation field was sent. |
| 400 | `response storage is disabled on this gateway, background is unavailable` | Storage disabled site-wide but `background:true` was requested. |
| 400 | `model is required` / `unknown model` / `model not allowed for this key` / `no available upstream model for this model` | Model resolution failed (same rules as `/v1/chat/completions`). |
| 429 / 403 | The same quota messages as `/v1/chat/completions` | Quota check rejected the request; the status comes from `-quota-exceeded-status`, with `Retry-After`. |
| 429 | `Key rate limit exceeded (rpm\|tpm)` / `Key model rate limit exceeded (rpm\|tpm)` / `Upstream model rate limit exceeded` | Rate limit exceeded; **always** `429` (unrelated to `-quota-exceeded-status`) with `Retry-After` (seconds, ≥ 1). See "429 rate limiting" below. |
| 500 | `internal server error` | Internal error (including entropy failure while generating a `resp_` ID). |
| 502 | `failed to connect to LLM backend` / `invalid upstream response` | Cannot reach the upstream / the upstream response cannot be parsed. |

#### 429 rate limiting

The same 60 s fixed-window limiter as `/v1/chat/completions` applies (see its "429 rate limiting"
note): three independent bucket groups — key overall, key × downstream service model, and the
selected upstream provider model — with `0` = unlimited. Rate limiting is **always** `429` with
`Retry-After` (seconds, ≥ 1), unrelated to `-quota-exceeded-status`; here and on chat the body is
the OpenAI-style error envelope, while `/v1/messages` uses the Anthropic `rate_limit_error`
envelope. The messages are `Key rate limit exceeded (rpm|tpm)`,
`Key model rate limit exceeded (rpm|tpm)` and `Upstream model rate limit exceeded`. No
`X-RateLimit-*` headers, no new webhook events.

An upstream whose bucket is full is skipped for the next candidate; all full with no attempt →
`429` (breaker-only skips keep `502`). `background: true` reserves the primary upstream before
creating the queued row (full → `429`, no row). `/v1/embeddings` uses the same buckets (key
overall, key × service model, upstream model). `/v1/decisions`, `/v1/systemone`, internal
routing decision calls, the MCP plane and `GET /v1/models` are **not** rate limited.

**Unsupported capabilities**

- **Built-in tools** (`web_search`, `file_search`, `code_interpreter`, …): they have no counterpart
  on the translation path and are **dropped**. `function` tools are mapped as-is; `namespace`
  tools (e.g. Codex MCP servers) are flattened to `namespace__name`; `custom` tools (e.g. Codex
  `apply_patch`) are projected to a function with a single `input` string parameter. Tool calls
  come back as `function_call` (with `namespace` when the tool had one) or `custom_tool_call`,
  and history calls of either kind are replayed under the same flattened names. Tools added
  mid-session through `additional_tools` input items are declared as well.
- **Responses-only structures**: `reasoning` items, `encrypted_content`, built-in tool outputs and
  `annotations` are **lossy** (dropped) on the translation path. Use an `openai-responses` upstream
  when these must survive end to end.
- **Non-function tools and upstream-side `store`**: the upstream `store` is always forced to
  `false`; the gateway does not let the upstream persist on your behalf.
- Unknown request fields are forwarded verbatim on the passthrough path and ignored rather than
  rejected on the translation path (forward compatibility).

**Request example — stateless (explicitly not persisted)**

```bash
curl http://127.0.0.1:8080/v1/responses \
  -H "Authorization: Bearer <SK_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "glm-5.1",
    "input": "hello",
    "store": false
  }'
```

**Request example — stateful continuation**

```bash
# Turn 1: store defaults to true, so this turn IS persisted
curl http://127.0.0.1:8080/v1/responses \
  -H "Authorization: Bearer <SK_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"model": "glm-5.1", "input": "hello"}'
# → {"id": "resp_0f3a…", "status": "completed", …}

# Turn 2: continue from the previous turn
curl http://127.0.0.1:8080/v1/responses \
  -H "Authorization: Bearer <SK_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "glm-5.1",
    "input": "say it again",
    "previous_response_id": "resp_0f3a…"
  }'
```

### GET /v1/responses/{id}

Reads one stored response. The returned object has the same shape as the `POST /v1/responses`
reply.

**Authentication:** `Authorization: Bearer sk-…`

**Response:** `200` returns that row's response object — a `status: queued` object while the
background task has not written back yet, and the terminal object (`completed` / `incomplete` /
`failed` / `cancelled`) afterwards.

```bash
curl http://127.0.0.1:8080/v1/responses/resp_0f3a… \
  -H "Authorization: Bearer <SK_TOKEN>"
```

**Errors**

| Status | `message` |
|--------|-----------|
| 401 | `missing API key` / `invalid API key` |
| 404 | `previous response not found` (missing / owned by another user / pruned — same code and wording) |
| 500 | `internal server error` |

### DELETE /v1/responses/{id}

Deletes a finished response. **Only terminal** rows (`completed` / `failed` / `incomplete` /
`cancelled`) may be deleted; an in-flight row must be `cancel`led first.

**Authentication:** `Authorization: Bearer sk-…`

**Response:** `200`

```json
{"id": "resp_0f3a…", "object": "response.deleted", "deleted": true}
```

Deleting the newest row of a conversation makes that `conversation` fall back to the previous row;
with no earlier row it is treated as a new conversation. After deletion the ID can no longer be used
as a `previous_response_id` (it returns 404).

**Errors**

| Status | `message` | Cause |
|--------|-----------|-------|
| 401 | `missing API key` / `invalid API key` | — |
| 404 | `previous response not found` | Missing / owned by another user / pruned. |
| 400 | `response is still running, cancel it before deleting` | The row is still `queued` / `in_progress`. |
| 500 | `internal server error` | — |

### POST /v1/responses/{id}/cancel

Cancels an in-flight (`queued` / `in_progress`) response: the status becomes `cancelled` and its
in-progress **upstream request is interrupted** (so compute and quota are not burned until the
background timeout).

**Authentication:** `Authorization: Bearer sk-…`

**Response:** `200` returns the cancelled response object (`status: "cancelled"`).

**A terminal row cannot be cancelled** and returns `400`, whose body is the error envelope **plus
the current response object** — the client gets the result or the failure reason without issuing
another GET:

```json
{
  "error": {
    "message": "response already finished and cannot be cancelled",
    "type": "invalid_request_error"
  },
  "response": {
    "id": "resp_0f3a…",
    "object": "response",
    "status": "completed",
    "output": []
  }
}
```

When a cancel races a completion, **whichever arrives first wins**: if the terminal status is
already written, the cancel simply returns that terminal status.

**Errors**

| Status | `message` | Cause |
|--------|-----------|-------|
| 401 | `missing API key` / `invalid API key` | — |
| 404 | `previous response not found` | Missing / owned by another user / pruned. |
| 400 | `response already finished and cannot be cancelled` | The row is terminal (the body also carries a `response` field). |
| 500 | `internal server error` | — |

### POST /v1/embeddings (embedding models)

Forward an OpenAI-compatible embeddings request (`input` string or array, optional `dimensions` / `encoding_format`) to an upstream whose `protocol_type` is `openai-embeddings`. The endpoint resolves the downstream service model exactly like `/v1/chat/completions` (model binding, quota, routing strategy, candidates), then forwards to `<url>/embeddings` with only the body's `model` replaced by the resolved upstream `model_id`.

- **Protocol guard**: only `openai-embeddings` models are accepted; a chat or decision model resolves to `400 no available upstream model for this model` (its protocol family is filtered out of the embedding ingress's candidates) and never reaches an upstream.
- **Response**: `Content-Type: application/json`, upstream status code relayed. Only 2xx bodies have the top-level `model` field rewritten to the downstream service model name; non-2xx upstream error bodies are passed through byte-for-byte. Streaming is not supported.
- **Rate limit, circuit breaker and fallback**: the same 60 s window buckets as `/v1/chat/completions` (key overall, key × service model, upstream model) apply; an embedding request has no output tokens, so the TPM reservation is the estimated input size only (no default output reserve). Fallback candidates are limited to the embedding protocol family.
- **Billing**: embedding models default to `billing_mode: input_only`; for a 200 response usage rows record `completion_tokens = 0` and `total_tokens = prompt_tokens`, while the response body keeps the upstream `usage` verbatim. If the upstream omits `usage`, the provider estimates it from the input text.

```bash
curl http://127.0.0.1:8080/v1/embeddings \
  -H "Authorization: Bearer sk-your-data-plane-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"text-embedding-3-small","input":"hello world"}'
```

### POST /v1/decisions and POST /v1/systemone (decision models)

Decision models do not generate text. They answer typed questions and return
probabilities. The gateway exposes both protocols and lets either ingress reach
either upstream format (cross-protocol calls are translated by the gateway).

| Ingress | Protocol | Upstream `protocol_type` |
|---------|----------|-----------------------|
| `POST /v1/decisions` (alias `POST /decisions`) | OpenAI Decisions | `openai-decisions` or `systemone` |
| `POST /v1/systemone` (alias `POST /systemone`) | TypeSafe System One | `systemone` or `openai-decisions` |

Neither ingress streams: `stream: true` is rejected with `400`.

These ingresses (and the internal routing decision calls made by the `decision` strategy) are
**not** rate limited; only `/v1/chat/completions`, `/v1/messages` and `/v1/responses` are.

**OpenAI Decisions request** — `model`, `input` (string or message array) and
`questions` (1..128 items, `type` = `predicate` | `choice` | `score` | `box`;
`choices` 2..255 unique string/boolean values; `levels` 2..10 labelled levels;
optional `safety_identifier`).

**System One request** — `model`, `state` (string, object or array) and
`questions` (1..128 keys; key order is the answer order; `type` = `noul` |
`choice` | `score` | `box`; `criteria` is a 1..255 key map for `choice` and a
1..10 string array for `score`; optional `images` / `assets`).

The question-type names are protocol-specific: `noul` on `/v1/decisions` and
`predicate` on `/v1/systemone` are rejected with a 400 that names the
equivalent type.

**Response** — always in the ingress protocol: `/v1/decisions` returns an
`answers` array in request order (each with `name` and `type`), `/v1/systemone`
returns an `answers` object keyed by question name. Both keep the upstream
`usage` object. A refusal surfaces as `{"type":"refusal","name":...}` on the
OpenAI ingress, while a System One upstream `422 decision_refused` is relayed
verbatim.

**Cross-protocol mapping** — message arrays are joined with `\n\n` into
`state`; `predicate` <-> `noul`; `choices[{value,description}]` <-> `criteria{key: description}`
(boolean values become the strings `true`/`false`); `levels[{label,description}]`
<-> `criteria: [label, ...]`; `box` <-> `box`. Lossy fields are rejected with a
400 rather than dropped: `assets` (to OpenAI), `safety_identifier` (to System
One), and `input` messages whose role is neither `user`, `system` nor
`developer`.

**Billing** — decision models default to `billing_mode: input_only`: usage rows
record `completion_tokens = 0` and `total_tokens = prompt_tokens`, while the
response body still carries the upstream usage verbatim. Setting
`billing_mode: per_token` records the upstream numbers as reported.

## 3. Admin plane

All `/admin/*` routes require `Authorization: Bearer <ADMIN_TOKEN>` where the token belongs to a user with `role=admin`. Path `{id}` values must be positive integers; a non-numeric or zero value yields `400 invalid <model|credential|key|user|group|webhook|service model|target> id`. A missing target yields `404 <model|credential|key|user|group|webhook|service model|target> not found`.

See "Authentication failures" in the appendix for `401` vs `403` semantics.

Upstream models (§3.1) and downstream service models (§3.11) are two kinds of row in the
single `ai_model` table, distinguished by `model_type` (`up` | `down`) and served through two
separate resource paths that filter on it. `ai_model.protocol_type` holds the upstream
protocol value (the field that was previously called `model_type`); admin model responses
return it as `protocol_type` alongside a read-only `kind`.

### 3.1 Provider models

An **upstream provider model** is one deployable upstream: provider + one credential + one
upstream `model_id`. Upstream rows and downstream service models (§3.11) share the single
`ai_model` table and are told apart by `model_type` (`up` for upstream rows, `down` for
service models); a row is one or the other, never both. The admin API keeps the two resource
paths (`/admin/provider-models` and `/admin/service-models`); each filters the same table by
`model_type`. Model objects returned by the API (the `/admin/provider-models*` routes return
`kind: "up"` rows):

| Field | Type | Notes |
|-------|------|-------|
| `id` | integer | Server-assigned. |
| `kind` | string | Read-only resource kind: `up` on this resource (downstream service-model responses in §3.11 return `down`). Both resources share `ai_model`. |
| `provider` | string | Free-form label. |
| `model_id` | string | Upstream model identifier sent to the provider. |
| `model_name` | string | Display name. |
| `url` | string | Upstream base URL. |
| `credential_id` | integer | Credential referenced for the upstream key; `0` means none. |
| `protocol_type` | string | Upstream protocol (`ai_model.protocol_type`, formerly `model_type`): `openai-completions`, `anthropic-messages`, `openai-responses`, `openai-decisions`, `systemone`, `gemini-generate-content` or `openai-embeddings`. It also determines how `url` is joined (see "Upstream URL joining" in §8). |
| `billing_mode` | string | Billing basis: `per_token` (default, recorded as reported) or `input_only` (completion recorded as 0). Decision protocol types and `openai-embeddings` default to `input_only` on creation. |
| `custom_http_headers` | object \| null | Allowed headers for passthrough (string values). |
| `compat_options` | object | Model compatibility options for `/v1/responses` (see "Model compatibility options" in §2 `POST /v1/responses`); `{}` when unset. |
| `quota_day` | integer | Model-level daily token quota; `-1` means unlimited. |
| `rpm_limit` | integer | Upstream-model requests per minute; `0` = unlimited. Counted in its own 60 s bucket group (see "429 rate limiting" in §2). |
| `tpm_limit` | integer | Upstream-model tokens per minute; `0` = unlimited. Tokens are reserved at admission and settled against real usage at request end. |
| `enabled` | bool | Disabled models are immediately unroutable. |
| `currency` | string | Pricing currency (ISO 4217). `""` = unconfigured, and the model does not participate in cost accounting (see "Cost billing" in §3.10). |
| `enable_peak_pricing` | bool | Peak/off-peak pricing switch (default `false`). When off, the period dimension is fixed to `""`: only the base prices and `rates` rows with `period=""` apply (`peak` / `offpeak` rows are ignored). |
| `use_upstream_cost` | bool | Trust the upstream-reported `usage.cost` (default `true`). When on and the upstream reports `cost > 0`, that value is used instead of computing from the price table. |
| `context_window` | integer | Context window in tokens; `0` = unconfigured. Declared capability, shown to operators only — it does not reject long requests. |
| `max_output_tokens` | integer | Largest output the model can produce; `0` = unconfigured. Declared capability, surfaced in `GET /v1/models` — it never caps a request (only the key's `max_tokens` does). |
| `supports_image` | bool | Declares that the model accepts image input. Shown only — image requests are not rejected yet. |
| `effort_levels` | array of string | Accepted `reasoning_effort` levels, normalised to ascending ladder order (`none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`). `[]` = unconfigured. Declared capability, shown only. |
| `current_price` | object \| null | The currently effective price snapshot (the newest one whose `effective_at` is not in the future); `null` when the model has no price yet. Same shape as a price row (`base` + `rates`, see §3.10). Filled by single-model reads and by list/group responses, including `GET /admin/provider-models`. |
| `created_at` / `updated_at` | string | RFC 3339 timestamps. |

`api_key` is **never** present in any response: provider model rows store no key. The upstream key is
resolved live from `credential_id`'s first header secret (§3.2); a missing, disabled or
undecryptable credential makes that candidate unusable at data-plane time (`slog.Warn`, skip to
the next candidate).

Creating an upstream model also ensures an **auto-created service model** for its
`(provider, model_id)` group, and attaches the group's variants to it as `auto_created=true`
global target edges (see "Auto-created service models" in §3.11). The same ensure runs when a
model group or a new variant is created. Renaming `provider` / `model_id` through
`PUT /admin/provider-models/{id}` follows the rename rules in §3.11 (the old group keeps its
auto-created instance while other rows share the old identity; renaming the last row migrates
the ownership key; a destination key clash falls back to the destination instance with a
warning). Deleting a model or a variant row first removes its `auto_created=true`
target edges; remaining manual edges still reject the delete with `409` and the auto-created
service model itself is retained in that case. Otherwise, if no manual edge remains and the
auto-created service model is left with zero targets and no other router targets it, it is
cascade-deleted together with its dependent rows (key bindings, key-level rate limits,
`scope=model` guardrail bindings) in the same transaction.

#### POST /admin/provider-models

| Field | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| `provider` | string | no | `""` | |
| `model_id` | string | **yes** | — | Must be non-empty after trimming. |
| `model_name` | string | no | `""` | |
| `url` | string | **yes** | — | Must be non-empty after trimming. |
| `credential_id` | integer | no | `0` | Must reference an existing credential, else `400 credential <id> not found`. |
| `model_type` | string | **yes** | — | Protocol value of the new upstream row (stored in `ai_model.protocol_type`; the **response** field is `protocol_type`). Must be `openai-completions`, `anthropic-messages`, `openai-responses`, `openai-decisions`, `systemone`, `gemini-generate-content` or `openai-embeddings`. |
| `billing_mode` | string | no | derived | `per_token` or `input_only`; decision models default to `input_only`. |
| `custom_http_headers` | object | no | none | JSON object of string values; `null` stores an empty value. |
| `compat_options` | object | no | `{}` | Strictly validated: unknown fields or out-of-range values yield `400` with a message naming the field (e.g. `compat_options.responses_route must be one of: chat, messages`). |
| `quota_day` | integer | no | `-1` | |
| `rpm_limit` | integer | no | `0` | Requests per minute for this upstream model; `0` = unlimited. Negative → `400 rpm_limit must not be negative`. |
| `tpm_limit` | integer | no | `0` | Tokens per minute for this upstream model; `0` = unlimited. Negative → `400 tpm_limit must not be negative`. |
| `enabled` | bool | no | `true` | |
| `currency` | string | no | `""` | Pricing currency, ISO 4217 three letters (case-insensitive, normalised to upper case). Anything else yields `400 currency must be a 3-letter ISO 4217 code`. |
| `enable_peak_pricing` | bool | no | `false` | |
| `use_upstream_cost` | bool | no | `true` | |
| `context_window` | integer | no | `0` | Must be `>= 0`, else `400 context_window must not be negative`. |
| `max_output_tokens` | integer | no | `0` | Must be `>= 0`, else `400 max_output_tokens must not be negative`. |
| `supports_image` | bool | no | `false` | |
| `effort_levels` | array of string | no | `[]` | Each entry must be a known level and must not repeat, else `400` (`effort_levels contains an unknown level: ...` / `... a duplicate level: ...`). Case-insensitive; stored in ladder order. |

```bash
curl -X POST http://127.0.0.1:8080/admin/provider-models \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "provider": "zhipu",
    "model_id": "glm-5.1",
    "model_name": "GLM-5.1",
    "url": "https://open.bigmodel.cn/api/paas/v4",
    "credential_id": 1,
    "model_type": "openai-completions",
    "quota_day": -1,
    "enabled": true
  }'
```

Response `201 Created` — a model object as described above. The auto-created service model and
its `auto_created=true` edges are written in the same transaction; if the default name clashes
with an existing service model, the create still succeeds, the automatic ensure is skipped and
a warning is logged (see §3.11).

| Status | Condition |
|--------|-----------|
| 201 | Created. |
| 400 | Invalid JSON; empty `model_id`; empty `url`; invalid `model_type` (protocol value); malformed `custom_http_headers`; unknown `credential_id`; negative `rpm_limit` / `tpm_limit` (`... must not be negative`). |
| 401 / 403 | Authentication / authorisation failure. |
| 500 | Database error. |

#### GET /admin/provider-models

Response `200 OK`:

```json
{"models": [ /* model objects */ ]}
```

The array is `[]` when no models exist. Each object's `current_price` is populated (the currently effective snapshot, or `null`), matching single-model reads.

#### GET /admin/provider-models/{id}

Response `200 OK` — a single model object. `404 model not found` when absent.

#### PUT /admin/provider-models/{id}

Partial update. Only the fields present in the body are changed (absent fields are untouched).
Renaming `provider` and/or `model_id` follows the auto-created ownership rules in §3.11: the
old group's instance is left in place while other rows still share the old identity (only the
renamed row is moved to the destination instance), the last-row rename migrates the ownership
key while keeping the instance name and existing edges, and a destination key clash attaches
the row to the existing destination instance and retains the old instance with a warning.

| Field | Type | Notes |
|-------|------|-------|
| `provider` | string | |
| `model_id` | string | Rejected with `400` if empty. |
| `model_name` | string | |
| `url` | string | Rejected with `400` if empty. |
| `credential_id` | integer | `> 0` must reference an existing credential; `0` detaches the reference. |
| `model_type` | string | Protocol value (request field name; stored in `ai_model.protocol_type`). Must be a valid enum. |
| `custom_http_headers` | object \| null | An object replaces the value; `null` clears it. |
| `compat_options` | object \| null | An object replaces the whole value; `null` or `{}` clears it. Same validation as on create. |
| `quota_day` | integer | |
| `rpm_limit` | integer | `>= 0`; `0` = unlimited. Negative → `400 rpm_limit must not be negative`. |
| `tpm_limit` | integer | `>= 0`; `0` = unlimited. Negative → `400 tpm_limit must not be negative`. |
| `enabled` | bool | |
| `currency` | string | ISO 4217 three letters; `""` clears the pricing currency. Changing it invalidates the model's price cache immediately and never rewrites rows already accounted. |
| `enable_peak_pricing` | bool | |
| `use_upstream_cost` | bool | |
| `context_window` | integer | `>= 0`. |
| `max_output_tokens` | integer | `>= 0`; `0` clears the model-level ceiling (the key ceiling still applies). |
| `supports_image` | bool | |
| `effort_levels` | array of string | Replaces the whole list; `[]` clears it. Same validation as creation. |

```bash
curl -X PUT http://127.0.0.1:8080/admin/provider-models/1 \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"enabled": false}'
```

Response `200 OK` — the updated model object.

| Status | Condition |
|--------|-----------|
| 200 | Updated. |
| 400 | Invalid JSON; empty `model_id`/`url`; invalid `model_type` (protocol value); malformed `custom_http_headers`; unknown `credential_id`; negative `rpm_limit` / `tpm_limit` (`... must not be negative`); invalid id; changing the protocol (`model_type` request field) across the chat/decision family while the model still has a manual target edge (`upstream model is a target of N service model(s); detach it before changing model_type family`). Auto-created edges do not block the change. |
| 404 | Model not found. |

#### DELETE /admin/provider-models/{id}

Deletes an upstream provider model. In the same transaction, target edges created by the
auto-creation flow (`auto_created=true`) are removed first. If any **manual** target edge still
references the row, nothing is deleted and the request fails with `409`; detach those targets
first. If removing those edges leaves an auto-created service model (`auto_key` non-null) with
zero remaining target edges and no other router targets it, that service model and its dependent
rows (key bindings, key-level rate limits, `scope=model` guardrail bindings) are
**cascade-deleted** in the same transaction. Manual service models (`auto_key` null) are untouched.

Deletion **cascades** the model's price snapshots and their rate rows in the same transaction,
even when historical `llm_usage_logs.price_id` rows reference those snapshots; the usage rows
and `ai_model_price_corrections` audit rows are retained. Direct
`DELETE /admin/model-prices/{id}` keeps its `409` billed-usage guard.

Response `200 OK`:

```json
{"ok": true}
```

| Status | Condition |
|--------|-----------|
| 200 | Deleted; its price snapshots and rate rows are cascaded in the same transaction even with referencing usage (usage and correction audit rows are retained). |
| 400 | Invalid id. |
| 404 | Model not found. |
| 409 | `provider model is referenced by N service model target(s); detach them before deleting` (counts manual edges after auto edges are excluded). |

#### POST /admin/provider-models/{id}/connectivity

Probe an upstream with a minimal request — one user message asking the model to reply with the single word `hello`, `max_tokens=8` — to check that the address is reachable, the credential is valid, and the model actually answers.

**The probe result is always returned with HTTP `200`**; success or failure lives in the body's `ok` field:

| Body | Meaning |
|------|---------|
| `{"ok": true, "latency_ms": N, "reply": "hello", "upstream_id": "…", "upstream_model": "…"}` | Success. `latency_ms` is the full round trip in milliseconds — measured after the response body has been read, not when headers arrive — rounded and at least `1`. `reply` is the assistant text the upstream actually returned; `upstream_id`/`upstream_model` are what the upstream reported, for correlating with its own logs. |
| `{"ok": false, "error_kind": "…", "message": "…"}` | Failure. `error_kind` is a closed enum; `message` is human-readable. |

`error_kind` values:

| Value | Cause |
|-------|-------|
| `network_unreachable` | DNS/connect/TLS/timeout, or an SSRF rejection (the default catch-all). |
| `invalid_api_key` | The upstream rejected the credential. |
| `forbidden` | The upstream forbade the request. |
| `rate_limited` | The upstream rate-limited the probe. |
| `upstream_server` | The upstream returned a 5xx. |
| `upstream_client` | The upstream returned another 4xx. |

When a model has no `credential_id` reference, the probe sends no `Authorization` header. If the
upstream then answers 401, `error_kind` stays `invalid_api_key` but the `message` gains a trailing
`no upstream API key is configured for this model ...` hint, so a missing local key is not
mistaken for a wrong one. An empty key alone is not a failure (local Ollama / vLLM often
need no auth).

A 2xx response alone is not treated as success: the body must parse into a non-empty assistant message, otherwise the probe fails with `upstream_client`. This keeps a gateway that answers 200 without actually calling the model from looking reachable.

The outbound request uses the same SSRF protection as the data plane: a private/loopback upstream is allowed by default; start with `-allow-private-upstreams=false` for strict mode, which blocks it and classifies the failure as `network_unreachable`. The upstream key is resolved live from the credential's first header secret; a resolution failure is a server-configuration error and returns `500` rather than a probe result.

Only an invalid path id (`400`) and a missing model (`404`) use the standard error envelope.

| Status | Condition |
|--------|-----------|
| 200 | Probe completed (whether `ok` is true or false). |
| 400 | Invalid id. |
| 404 | Model not found. |
| 500 | Credential/secret resolution failed. |

#### POST /admin/provider-models/discover

List the model ids an upstream exposes, so a console can offer a picker instead of asking operators to copy `model_id` by hand.

Request body:

| Field | Type | Meaning |
|-------|------|---------|
| `model_type` | string, required | `openai-completions`, `anthropic-messages` or `gemini-generate-content`. |
| `url` | string, required | Same semantics as an upstream `ai_model` row's `url`: `openai-completions` is a base ending in `/v1`, `anthropic-messages` is the host. |
| `api_key` | string, optional | Used directly — for a key that has not been stored yet. Retained for compatibility. |
| `credential_id` | number, optional | Resolve the credential's first header secret instead of passing a key. `0` means no credential. |

Both key sources are optional. `api_key` wins when both are present. When `api_key` is empty and `credential_id` is `0` (or omitted), the request is sent anonymously to the upstream `/models` endpoint without an `Authorization` header.

The result follows the connectivity convention — always HTTP `200`, with success or failure in the body:

| Body | Meaning |
|------|---------|
| `{"ok": true, "models": ["gpt-4o", …]}` | Model ids reported by the upstream `/models` endpoint. |
| `{"ok": false, "error_kind": "…", "message": "…"}` | Same `error_kind` enum as the connectivity probe. |

On success the body also carries `model_info`: an array of the parsed capability truth shape
(`id`, and optionally `name`, `context_window`, `max_output_tokens`, `supports_image`,
`effort_levels`, `mode`), one entry per id in `models` and in the same order. Only fields the upstream
actually declared appear; an upstream that returns bare ids yields entries with only `id`.
`models` stays a `string[]`, and the failure body is unchanged. The parser accepts DeepSeek-style
and capability-rich listings as well as the legacy OpenAI / Anthropic / Gemini shapes, normalising
their aliases into this shape.

`mode` comes from the upstream model entry's `mode` (alias priority `mode` > `model_info.mode` >
`architecture.mode`) and is normalised to `chat` / `embedding` / `decisions`: LiteLLM's
`evaluation` maps to `decisions`, and missing or unknown values omit the field (e.g. LiteLLM
entries without a `mode`). When creating a provider in the console, this field selects the model
protocol automatically: `embedding` → `openai-embeddings`, `decisions` → `openai-decisions`, and
anything else keeps the protocol chosen in the form.

Outbound requests use the data-plane SSRF protection: private/loopback targets are allowed by default; with `-allow-private-upstreams=false` they are blocked and reported as `network_unreachable`.

| Status | Condition |
|--------|-----------|
| 200 | Discovery completed (whether `ok` is true or false). |
| 400 | Invalid `model_type`/`url`, or a positive `credential_id` whose credential has no header secret. |
| 404 | Positive `credential_id` not found. |

#### Model groups

A **model group** is the set of upstream `ai_model` rows (`model_type='up'`) sharing `(provider, model_id)`: one
logical upstream model with one or more credential/URL variants. Every variant is still an
ordinary provider-model row; any row ID in the group can be used as `{id}` below — the server
resolves the whole group through that row's `(provider, model_id)`.

**Field ownership:**

- **Model-level (group-shared) fields** — `model_name`, `model_type`, `billing_mode`,
  `custom_http_headers`, `compat_options`, `quota_day`, `rpm_limit`, `tpm_limit`, `currency`,
  `enable_peak_pricing`, `use_upstream_cost`, `context_window`,
  `max_output_tokens`, `supports_image`, `effort_levels` — are configured once for
  the group and written to every variant row in the same transaction.
- **Variant-level fields** — `credential_id`, `url`, `enabled` — belong to each row. They are
  maintained through variant creation or `PUT /admin/provider-models/{id}` and are not changed by
  the group update endpoint. `enabled` may also be set when creating a group (applies to every
  created variant).
- `provider` and `model_id` identify the group and cannot be changed through the group update
  endpoint (the request body does not include them).

All group mutations run in a single transaction: either every variant is changed or none is.
Deleting a group removes all variants and their price snapshots atomically and is refused while
any variant is referenced by a service-model target edge. Group price writes, deletes and corrections apply to
every variant atomically; concurrent variant additions are serialized on the group so the
duplicate-credential check cannot be bypassed.

##### POST /admin/provider-model-groups

Creates one variant per deduplicated entry in `credential_ids`. The request body uses the same
fields as `POST /admin/provider-models`, except `credential_ids` replaces `credential_id`; all
other fields apply to every created row. `model_id`, `url`, `model_type` and `credential_ids`
are required; `provider` is optional and defaults to `""`.

`credential_ids` must be a non-empty array. Duplicate IDs are removed keeping first-seen order;
`0` (no credential) must not be mixed with positive IDs; each positive ID must reference an
existing credential (`400 credential <id> not found`).

Response `201 Created`:

```json
{"models": [ /* one model object per deduplicated credential_id, in that order */ ]}
```

The group's auto-created service model and one `auto_created=true` edge per created variant are
ensured in the same transaction; a name clash is skip-and-warn only (see §3.11).

| Status | Condition |
|--------|-----------|
| 201 | Created. |
| 400 | Invalid JSON; missing/invalid required fields; empty `credential_ids`; mixing `0` with a real credential; unknown credential. |
| 401 / 403 | Authentication / authorisation failure. |
| 409 | A provider model group with the same `provider` and `model_id` already exists. |
| 500 | Database error. |

##### PUT /admin/provider-model-groups/{id}

Applies model-level fields from the request body to every variant in the group in one
transaction and returns the updated group. The request body accepts the same fields as `PUT /admin/provider-models/{id}` minus `provider`, `model_id`, `url`, `credential_id` and
`enabled` (the identity fields and variant-level fields are omitted and not modified).
Changing `model_type` across the chat/decision family is rejected with `400` while any variant is a
target of a manual service-model edge (`auto_created=false`); auto-created edges do not block it.

Response `200 OK`:

```json
{"models": [ /* updated model objects with current_price filled */ ]}
```

| Status | Condition |
|--------|-----------|
| 200 | Updated. |
| 400 | Invalid JSON; invalid id; invalid field values; malformed `custom_http_headers`/`compat_options`; cross-family `model_type` change while a variant has a manual target edge. |
| 401 / 403 | Authentication / authorisation failure. |
| 404 | Model/group not found. |
| 500 | Database error. |

##### DELETE /admin/provider-model-groups/{id}

Deletes every variant in the group and all of their price snapshots and rate rows in one
transaction. Deletion **cascades** even when historical `llm_usage_logs.price_id` rows reference
those snapshots; the usage rows and `ai_model_price_corrections` audit rows are retained
(direct `DELETE /admin/provider-model-groups/{id}/prices/{price_id}` and
`DELETE /admin/model-prices/{id}` keep their `409` billed-usage guard). Target edges created by
the auto-creation flow (`auto_created=true`) are removed first; if any **manual** target edge
still references a variant, nothing is deleted and the request fails with
`409 provider model is referenced by N service model target(s); detach them before deleting`.
If removing those edges leaves an auto-created service model (`auto_key` non-null) with zero
remaining target edges and no other router targets it, that service model and its dependent rows
are **cascade-deleted** in the same transaction.

Response `200 OK`:

```json
{"ok": true}
```

| Status | Condition |
|--------|-----------|
| 200 | Deleted; all variants, price snapshots and rate rows are cascaded (usage and correction audit rows are retained). |
| 400 | Invalid id. |
| 401 / 403 | Authentication / authorisation failure. |
| 404 | Model/group not found. |
| 409 | Referenced by one or more service-model targets. |
| 500 | Database error. |

##### POST /admin/provider-model-groups/{id}/prices

Appends the same price snapshot to every variant in the group in one transaction. The request
body is identical to `POST /admin/provider-models/{id}/prices`: `base` with all four required
`*_nanos` decimal strings, optional `rates[]` where each row requires `amount_nanos`, JSON
string `peak_hours`, and `effective_at` (see §3.10). Duplicate `effective_at` on any variant
returns `409 a price for model <id> already exists at <RFC3339>`.

Response `201 Created`:

```json
{"models": [ /* group model objects with current_price filled */ ]}
```

| Status | Condition |
|--------|-----------|
| 201 | Appended to every variant. |
| 400 | Invalid JSON; invalid id; invalid price fields. |
| 401 / 403 | Authentication / authorisation failure. |
| 404 | Model/group not found. |
| 409 | A price already exists at that `effective_at`. |
| 500 | Database error. |

##### DELETE /admin/provider-model-groups/{id}/prices/{price_id}

Deletes the price snapshots and their rate rows at `price_id`'s `effective_at` from every
variant in the group in one transaction. `price_id` must belong to one of the group's rows;
otherwise `404 price not found`. If any `llm_usage_logs` row references any snapshot being
deleted, nothing is deleted and the request returns `409 price snapshot has billed usage;
correct it instead of deleting`. Unlike this direct price deletion, deleting the whole upstream
model or model group cascades price snapshots/rates regardless of referencing usage while
retaining the usage and correction audit rows.

Response `200 OK`:

```json
{"ok": true}
```

| Status | Condition |
|--------|-----------|
| 200 | Deleted across the group. |
| 400 | Invalid id or `price_id`. |
| 401 / 403 | Authentication / authorisation failure. |
| 404 | Model/group not found, or price not in this group. |
| 409 | Any variant snapshot at this `effective_at` is referenced by billed usage (`price snapshot has billed usage; correct it instead of deleting`). |
| 500 | Database error. |

##### POST /admin/provider-model-groups/{id}/prices/{price_id}/correct

Corrects the group price snapshots at `price_id`'s `effective_at` across every variant in one
transaction and recomputes the historical computed usage that references any of them. The
request body is identical to `POST /admin/model-prices/{id}/correct`: it requires explicit
`peak_hours`, `base` (all four `*_nanos` fields), and `rates` (each row with `amount_nanos`),
and rejects `provider_model_id`, `currency`, or `effective_at` if present. `price_id` must
belong to one of the group's rows; otherwise `404 price not found`. Recompute semantics match
single-snapshot correction (§3.10), applied across every variant snapshot; failure rolls the
whole group correction back and the models' pricing caches are invalidated after commit.

Response `200 OK`:

```json
{"models": [ /* group model objects with current_price filled */ ], "affected_usage_count": 0, "skipped_upstream_count": 0, "resynced_usage_count": 0}
```

| Status | Condition |
|--------|-----------|
| 200 | Corrected and recomputed across the group. |
| 400 | Invalid JSON; invalid id or `price_id`; invalid/missing price fields; immutable field present. |
| 401 / 403 | Authentication / authorisation failure. |
| 404 | Model/group not found, or price not in this group. |
| 500 | Database error. |

##### POST /admin/provider-model-groups/{id}/variants

Adds a credential variant to the group in one transaction. The new row copies all model-level
fields from the addressed row, copies the representative row's current effective price snapshot
(if any), and defaults `url` to the representative's `url` when omitted/blank.
Adding a variant also ensures the group's auto-created service model and attaches the new row as
an `auto_created=true` edge (skip-and-warn on a name clash; see §3.11).

| Field | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| `credential_id` | integer | **yes** | — | Must reference an existing credential; `0` means no credential. Must not duplicate another variant's `credential_id` in the group. |
| `url` | string | no | representative's `url` | Blank/whitespace copies the representative's `url`. |
| `enabled` | bool | no | `true` | |

Response `201 Created`:

```json
{"model": { /* the created variant, with current_price filled */ }}
```

| Status | Condition |
|--------|-----------|
| 201 | Variant created. |
| 400 | Invalid JSON; invalid id; missing `credential_id`; unknown credential. |
| 401 / 403 | Authentication / authorisation failure. |
| 404 | Model/group not found. |
| 409 | `a variant with this credential already exists in the model group`. |
| 500 | Database error. |

### 3.2 Credentials

Upstream credentials group one or more secrets and are referenced by a model's `credential_id`. The upstream key comes only from the credential's first `location=header` secret, resolved live at forward time (no snapshot); model rows store no `api_key`. A missing, disabled, undecryptable or header-less credential makes that candidate unavailable: the gateway routes around it within the candidate list, and only when every candidate is unusable does the request fail with `500 internal server error`.

Credential objects returned by the API:

| Field | Type | Notes |
|-------|------|-------|
| `id` | integer | Server-assigned. |
| `name` | string | Unique after trimming and case-insensitive comparison. |
| `description` | string | |
| `secrets` | array | Secret items; `value` is always a mask. |
| `enabled` | bool | A disabled credential makes the referencing candidate unavailable at forward time; the gateway routes around it within candidates. |
| `model_refs` | integer | Read-only. Number of upstream `ai_model` rows (`model_type='up'`) that reference this credential. |
| `mcp_refs` | integer | Read-only. Number of `mcp_servers` rows that reference this credential. |
| `created_at` / `updated_at` | string | RFC 3339 timestamps. |

Secret item objects:

| Field | Type | Notes |
|-------|------|-------|
| `key` | string | Header name. |
| `value` | string | Masked on read: first 2 + `*`*(n-4) + last 2 for values longer than 4; an all-`*` mask for shorter values. |
| `location` | string | Only `header` is supported; omitted/empty is normalised to `header`. |

#### POST /admin/credentials

| Field | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| `name` | string | **yes** | — | Must be non-empty after trimming. Unique after trimming and case-insensitive comparison; duplicate yields `400 credential name already exists`. |
| `description` | string | no | `""` | |
| `secrets` | array | no | none | Each item needs a non-empty `key`; `location` must be `header`. |
| `enabled` | bool | no | `true` | |

```bash
curl -X POST http://127.0.0.1:8080/admin/credentials \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "zhipu-prod",
    "description": "production upstream key",
    "secrets": [{"key": "Authorization", "value": "Bearer <UPSTREAM_KEY>", "location": "header"}]
  }'
```

Response `201 Created` — a credential object with masked `secrets`.

| Status | Condition |
|--------|-----------|
| 201 | Created. |
| 400 | Invalid JSON; empty `name`; duplicate `name` (`credential name already exists`); a secret with an empty `key` or a `location` other than `header`. |
| 500 | Database error. |

#### GET /admin/credentials

```json
{"credentials": [ /* credential objects, secrets masked */ ]}
```

#### GET /admin/credentials/{id}

Response `200 OK` — a single credential object (secrets masked). `404 credential not found` when absent.

#### PUT /admin/credentials/{id}

Partial update.

| Field | Type | Notes |
|-------|------|-------|
| `name` | string | Rejected with `400` if empty. When the trimmed name differs from the current name it must be unique after trimming and case-insensitive comparison, excluding this credential itself; duplicate yields `400 credential name already exists`. |
| `description` | string | |
| `secrets` | array | When present, **replaces** all secrets. Omit the field to leave them untouched. |
| `enabled` | bool | |

Response `200 OK` — the updated credential object.

#### DELETE /admin/credentials/{id}

Deletes the credential. If any model or MCP server still references it, the request is rejected with `409` and a message naming the reference count (`credential is referenced by N model(s); detach them before deleting` or `credential is referenced by N mcp server(s); detach them before deleting`):

```json
{
  "error": {
    "message": "credential is referenced by 2 model(s); detach them before deleting",
    "type": "error",
    "code": 409
  }
}
```

Detach the models (set their `credential_id` to `0` or another credential) and MCP servers first.

| Status | Condition |
|--------|-----------|
| 200 | Deleted (`{"ok": true}`). |
| 404 | Credential not found. |
| 409 | Still referenced by one or more models or MCP servers. |

### 3.3 Keys

Data-plane keys (`sk-…`) owned by a user and optionally bound to a set of downstream service models.

Key objects returned by the API:

| Field | Type | Notes |
|-------|------|-------|
| `id` | integer | Server-assigned. |
| `name` | string | |
| `user_id` | integer | Owning user ID. |
| `group_id` | integer | Optional group, `0` when unset. |
| `proxy_token_prefix` | string | Display prefix, e.g. `sk-abcd1234…wxyz`. |
| `max_tokens` | integer | Request-side cap; `<= 0` means unlimited. |
| `rpm_limit` | integer | Key-wide requests per minute; `0` = unlimited. |
| `tpm_limit` | integer | Key-wide tokens per minute; `0` = unlimited. |
| `model_rpm_limit` | object | Per-downstream-model requests per minute, keyed by downstream `ai_model.name` (`model_type='down'`); only non-zero entries, `{}` when unconfigured. |
| `model_tpm_limit` | object | Per-downstream-model tokens per minute, keyed by downstream `ai_model.name` (`model_type='down'`); only non-zero entries, `{}` when unconfigured. |
| `token_quota_rules` | string | Per-key period quota as normalised rule JSON; `""` = no key-level limit. Read-only on the user plane. |
| `enabled` | bool | Disabled keys fail data-plane authentication with `401`. |
| `expires_at` | string / null | Optional expiry (RFC 3339, UTC); `null` = never expires. |
| `expired_at` | string / null | First observed rejection after expiry; `null` = not recorded. |
| `created_at` / `updated_at` | string | RFC 3339 timestamps. |
| `bindings` | array | Binding views (`[]` when none). |
| `mcp_servers` | array | MCP server grants (`[]` when none); see below. |
| `token` | string | **Only** present in the create and rotate responses. |

Binding view objects — a binding only expresses **visibility** (which downstream service models this
key may call); routing to upstream rows is a property of the service model, not the binding:

| Field | Type | Notes |
|-------|------|-------|
| `service_model_id` | integer | Referenced downstream service model ID; `0` is the wildcard item. |
| `name` | string | Downstream service model `name`; `"*"` for the wildcard item. |
| `name_key` | string | Normalised match key. |
| `display_name` | string | Display name. |
| `description` | string | Description. |
| `enabled` | bool | Whether the downstream service model is enabled. |
| `context_window` | integer | Declared capability. |
| `max_output_tokens` | integer | Declared capability. |
| `supports_image` | bool | Declared capability. |
| `effort_levels` | string | Declared capability (comma-separated ladder). |

For a key with the wildcard binding, the `bindings` view starts with
`{service_model_id: 0, name: "*", enabled: true}` (all other fields zero); detail and list
responses agree.

MCP grant view objects (`mcp_servers[]`):

| Field | Type | Notes |
|-------|------|-------|
| `server_id` | integer | Referenced MCP server ID. |
| `name` | string | Server name; filled in from server configuration, read-only on requests. |
| `prefix` | string | Tool-name prefix; filled in from server configuration, read-only on requests. |
| `allowed_tools` | array | Allowed upstream tool names for that server; `[]` = all tools, still bounded by the server-level allow/deny lists. |

#### POST /admin/keys

| Field | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| `name` | string | no | `""` | |
| `user_id` | integer | **yes** | — | Must reference an existing user; otherwise `400 user_id does not exist`. |
| `group_id` | integer | no | `0` | |
| `max_tokens` | integer | no | `0` | `<= 0` means no cap. |
| `rpm_limit` | integer | no | `0` | Key-wide requests per minute; `0` = unlimited. Negative → `400 rpm_limit must not be negative`. |
| `tpm_limit` | integer | no | `0` | Key-wide tokens per minute; `0` = unlimited. Negative → `400 tpm_limit must not be negative`. |
| `model_rpm_limit` | object | no | `{}` | Map of downstream model name (`ai_model.name` of a `down` row) → requests per minute; `0` = unlimited for that model. Negative values, empty keys and unknown downstream names yield `400`. |
| `model_tpm_limit` | object | no | `{}` | Map of downstream model name (`ai_model.name` of a `down` row) → tokens per minute; `0` = unlimited for that model. Negative values, empty keys and unknown downstream names yield `400`. |
| `token_quota_rules` | string | no | `""` | Per-key period quota (rule array JSON, validated and normalised). `""` = no key-level limit; `"[]"` = explicitly unlimited. |
| `expires_at` | string | no | `null` | RFC 3339 timestamp; omitted/`null` = never expires. An unparsable value is rejected with `400 expires_at must be an RFC3339 timestamp`. |
| `bindings` | array | no | none | See below. |

Each binding object:

| Field | Type | Required | Notes |
|-------|------|----------|-------|
| `service_model_id` | integer | **yes** | Either `> 0` and referencing an existing downstream service model, or `0` for all enabled downstream models (including future ones); `0` must be exclusive. |

Bindings are a **set** of downstream service model IDs: `[]` means "can call nothing". `0` is an
exclusive wildcard sentinel for all enabled downstream models (including future ones), resolved
at request time; it cannot be mixed with other IDs or repeated. A duplicate ID returns
`duplicate service model binding: service_model_id N` (including `N=0`); mixing `0` with a
positive ID returns `service_model_id 0 must be exclusive`. There is no `role`, `sort_order` or
per-binding `api_key`.

Note: the per-user `settings.user_key_limit` applies to the self-service API (§4.4), **not** to admin-created keys.

```bash
curl -X POST http://127.0.0.1:8080/admin/keys \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "team-a default",
    "user_id": 2,
    "group_id": 0,
    "max_tokens": 8192,
    "bindings": [
      {"service_model_id": 1},
      {"service_model_id": 2}
    ]
  }'
```

Response `201 Created` — a key object whose `token` field holds the one-time plaintext (`sk-…`). This is the only time it is returned besides rotation.

| Status | Condition |
|--------|-----------|
| 201 | Created. |
| 400 | Invalid JSON; unknown `user_id`; unknown `service_model_id`; duplicate binding (`duplicate service model binding: service_model_id N`); `0` mixed with positive IDs (`service_model_id 0 must be exclusive`); negative rate limits (`rpm_limit must not be negative` / `tpm_limit must not be negative` / `model_rpm_limit must not be negative` / `model_tpm_limit must not be negative`); empty map keys (`model_rpm_limit key must not be empty`); unknown downstream name (`unknown service model "…"`). |
| 401 / 403 | Authentication / authorisation failure. |
| 500 | Database error. |

#### GET /admin/keys

Response `200 OK`:

```json
{"keys": [ /* key objects, without token */ ]}
```

#### GET /admin/keys/{id}

Response `200 OK` — a single key object (no `token`). `404 key not found` when absent.

#### PUT /admin/keys/{id}

Partial update.

| Field | Type | Notes |
|-------|------|-------|
| `name` | string | |
| `max_tokens` | integer | |
| `rpm_limit` | integer | `>= 0`; `0` = unlimited. Negative → `400 rpm_limit must not be negative`. |
| `tpm_limit` | integer | `>= 0`; `0` = unlimited. Negative → `400 tpm_limit must not be negative`. |
| `model_rpm_limit` | object | When present, **replaces the whole RPM metric** for all downstream models (per-metric whole replacement); `{}` clears it. Map keys are downstream model names (`ai_model.name` of a `down` row), values `>= 0` (`0` = unlimited). Omit to leave it untouched. |
| `model_tpm_limit` | object | When present, **replaces the whole TPM metric** for all downstream models (per-metric whole replacement); `{}` clears it. Map keys are downstream model names (`ai_model.name` of a `down` row), values `>= 0` (`0` = unlimited). Omit to leave it untouched. |
| `token_quota_rules` | string | `""` clears the key-level quota; otherwise a valid rule array (validated and normalised). |
| `enabled` | bool | |
| `expires_at` | string / null | An RFC 3339 value sets a new expiry (and clears `expired_at`); an explicit `null` clears both; anything else is `400`. |
| `bindings` | array | When present, **replaces** all bindings; `[]` clears them (can call nothing). `[{service_model_id: 0}]` sets the wildcard (all enabled downstream models, including future ones), and `0` must be exclusive; duplicates or mixes are rejected with `400` as above. Omit the field to leave bindings untouched. |
| `mcp_servers` | array | When present, **replaces** all MCP server grants; `[]` clears them. Omit to leave them untouched. Each item needs only `server_id` and `allowed_tools`; `name` / `prefix` are ignored. An unknown server yields `400 mcp server not found`. |

`user_id` and `group_id` are not updatable.

```bash
curl -X PUT http://127.0.0.1:8080/admin/keys/1 \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"enabled": false, "bindings": []}'
```

Response `200 OK` — the updated key object (no `token`).

| Status | Condition |
|--------|-----------|
| 200 | Updated. |
| 400 | Invalid JSON; invalid binding set; invalid MCP grant set or unknown server; negative rate limits, empty map keys or unknown downstream names in `model_rpm_limit` / `model_tpm_limit` (`... must not be negative`, `model_..._limit key must not be empty`, `unknown service model "…"`); invalid id. |
| 404 | Key not found. |

#### DELETE /admin/keys/{id}

Deletes the key and its bindings. Response `200 OK`:

```json
{"ok": true}
```

#### POST /admin/keys/{id}/rotate

Issues a new `sk-` credential and invalidates the old one immediately. The key's bindings and settings are preserved.

Response `200 OK` — the key object with a fresh one-time `token`.

| Status | Condition |
|--------|-----------|
| 200 | Rotated. |
| 400 | Invalid id. |
| 404 | Key not found. |

### 3.4 Users

Users hold access tokens (`gk-…`) used to authenticate on the admin plane (when `role=admin`) and the user plane.

User objects returned by the API:

| Field | Type | Notes |
|-------|------|-------|
| `id` | integer | Server-assigned. |
| `name` | string | |
| `role` | string | `admin` or `user`. |
| `group_id` | integer | `0` when unset. |
| `api_token_prefix` | string | Display prefix. |
| `enabled` | bool | Disabled users fail authentication with `401`. |
| `created_at` / `updated_at` | string | RFC 3339 timestamps. |
| `token` | string | **Only** present in the create and rotate responses. |

#### POST /admin/users

| Field | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| `name` | string | no | `""` | |
| `role` | string | no | `user` | Must be `admin` or `user`. |
| `group_id` | integer | no | `0` | |
| `enabled` | bool | no | `true` | |

```bash
curl -X POST http://127.0.0.1:8080/admin/users \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"username": "alice", "role": "user", "group_id": 0}'
```

Response `201 Created` — a user object whose `token` holds the one-time plaintext (`gk-…`).

| Status | Condition |
|--------|-----------|
| 201 | Created. |
| 400 | Invalid JSON; invalid `role`. |
| 500 | Database error. |

#### GET /admin/users

Response `200 OK`:

```json
{"users": [ /* user objects, without token */ ]}
```

There is no single-user `GET /admin/users/{id}` endpoint.

#### PUT /admin/users/{id}

Partial update.

| Field | Type | Notes |
|-------|------|-------|
| `name` | string | |
| `role` | string | Must be `admin` or `user`. |
| `group_id` | integer | |
| `enabled` | bool | |

Response `200 OK` — the updated user object (no `token`). `404 user not found` when absent.

#### DELETE /admin/users/{id}

Deletes the user and cascades to that user's keys and their bindings. Historical usage logs are retained.

Response `200 OK`:

```json
{"ok": true}
```

#### POST /admin/users/{id}/rotate

Issues a new access token and invalidates the old one immediately.

Response `200 OK` — the user object with a fresh one-time `token`.

### 3.5 Groups

Groups carry a token-quota policy that users can be assigned to (`user.group_id`). During a data-plane quota check, a user's group policy is the first tier of the resolution chain (group policy → global default).

Group objects returned by the API:

| Field | Type | Notes |
|-------|------|-------|
| `id` | integer | Server-assigned. |
| `name` | string | |
| `token_quota_rules` | string | JSON **text** containing a rule array. `""` means **unconfigured** (fall back to the global default); `"[]"` means explicitly unlimited; otherwise the normalised rule JSON. |
| `global_token_quota_rules` | string | Group-level global-quota override. `""` = unconfigured (fall back to the site rules and `global_quota_scope`); `"[]"` = explicitly unlimited; otherwise the group's own rules, counted **per group**. |
| `created_at` / `updated_at` | string | RFC 3339 timestamps. |

#### POST /admin/user-groups

| Field | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| `name` | string | no | `""` | |
| `token_quota_rules` | string | no | `""` | Omitted/empty = unconfigured. Otherwise must be a valid JSON array (rules are validated and normalised). |
| `global_token_quota_rules` | string | no | `""` | Optional group-level override of the global quota; same validation. When set (including `"[]"`), the group is checked against its own rules with per-group usage. |

```bash
curl -X POST http://127.0.0.1:8080/admin/user-groups \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"name": "team-a", "token_quota_rules": "[{\"mode\":\"day\",\"limit\":1000000}]"}'
```

Response `201 Created` — a group object.

| Status | Condition |
|--------|-----------|
| 201 | Created. |
| 400 | Invalid JSON; `token_quota_rules` not a JSON array or failing rule validation. |
| 500 | Database error. |

#### GET /admin/user-groups

```json
{"user_groups": [ /* group objects */ ]}
```

#### GET /admin/user-groups/{id}

Response `200 OK` — a single group object. `404 group not found` when absent.

#### PUT /admin/user-groups/{id}

Partial update.

| Field | Type | Notes |
|-------|------|-------|
| `name` | string | |
| `token_quota_rules` | string | Same validation as create. |
| `global_token_quota_rules` | string | Same validation as create; `""` clears the override. |

Response `200 OK` — the updated group object.

#### DELETE /admin/user-groups/{id}

Deletes the group itself; it does **not** cascade to users or keys. A user whose `group_id` now dangles falls back to the global default rules.

Response `200 OK`:

```json
{"ok": true}
```

### 3.6 Usage queries

#### GET /admin/usage/summary

Aggregated token usage. Query parameters:

| Parameter | Type | Notes |
|-----------|------|-------|
| `group_by` | string | `date` (default), `model`, `key`, `user`, or `group`. |
| `start` / `end` | string | `YYYY-MM-DD`, interpreted in the business timezone; `end` includes the whole day. |
| `user_id` / `group_id` / `api_key_id` / `provider_model_id` / `service_model_id` | integer | Optional filters. `provider_model_id` is the upstream model that served the request; `service_model_id` is the downstream service model the request resolved to. |

```json
{
  "group_by": "date",
  "rows": [
    {
      "date": "2026-09-01T16:00:00Z",
      "prompt_tokens": 120,
      "completion_tokens": 40,
      "total_tokens": 160,
      "prompt_cache_read_tokens": 0,
      "prompt_cache_write_tokens": 0,
      "request_count": 3,
      "currency": "",
      "cost_vendor_nanos": "0",
      "cost_platform_nanos": "500000000"
    }
  ],
  "total_cost_platform_nanos": "500000000",
  "platform_currency": "CNY"
}
```

The `date` field is present only when `group_by=date`. `rows` is `[]` when there is no data.

Money fields (details in §3.10; all amounts are decimal strings in nanos):

| Field | Notes |
|-------|-------|
| `cost_platform_nanos` | Settlement amount in nanos of `platform_currency` (decimal string). Already normalised at accounting time, so it adds up across any grouping. |
| `cost_vendor_nanos` | Model-currency amount in nanos (decimal string). **Meaningful only when `group_by=model`** — other groupings may span currencies, so it is always `"0"` there. |
| `currency` | Currency of the row's amounts. Only unique for `group_by=model`; otherwise it is `MAX(currency)`. |
| `mixed_currency` | Present as `true` when the row spans several pricing currencies; treat the amounts per model then. |
| `total_cost_platform_nanos` / `platform_currency` | Envelope-level sum of the returned rows (nanos decimal string), in the platform settlement currency. |

#### GET /admin/usage/logs

Per-request usage details, newest first. Accepts the same time-range and id filters as `summary`, plus `page` (default 1) and `page_size` (default 50, capped at 500).

```json
{
  "logs": [
    {
      "id": 1,
      "api_key_id": 3,
      "user_id": 2,
      "group_id": 1,
      "provider_model_id": 1,
      "service_model_id": 2,
      "model": "glm-5.1",
      "provider": "zhipu",
      "prompt_tokens": 120,
      "completion_tokens": 40,
      "total_tokens": 160,
      "prompt_cache_read_tokens": 0,
      "prompt_cache_write_tokens": 0,
      "status_code": 200,
      "latency": 512,
      "currency": "CNY",
      "cost_vendor_nanos": "500000000",
      "cost_platform_nanos": "500000000",
      "created_at": "2026-09-01T16:00:00Z"
    }
  ],
  "total": 42,
  "page": 1,
  "page_size": 50
}
```

Errors on both: `400` for an invalid date, `group_by`, or id filter; `500` on a database error.

#### GET /admin/usage/export

Streams usage details (the same fields as `/admin/usage/logs`) as a downloadable file. Accepts the same time-range and id filters as `logs`; the export is streamed in batches (never loading the whole table into memory).

| Parameter | Type | Notes |
|-----------|------|-------|
| `format` | string | `csv` (default) or `json`. Anything else returns `400 format must be csv or json`. |
| `start` / `end` / `user_id` / `group_id` / `api_key_id` / `provider_model_id` / `service_model_id` | — | Same semantics as `/admin/usage/logs`. |

- `format=csv` → `text/csv` attachment with a header row (`id,api_key_id,user_id,group_id,provider_model_id,service_model_id,model,provider,prompt_tokens,completion_tokens,total_tokens,prompt_cache_read_tokens,prompt_cache_write_tokens,status_code,latency,cost_vendor_nanos,cost_platform_nanos,created_at`).
- `format=json` → `{"logs": [ … ]}` streamed with the same row objects as `logs` (`cost_vendor_nanos`, `cost_platform_nanos` and `currency` included).

Money amounts are **integer nanos** encoded as decimal digit strings in both formats (the CSV columns and JSON fields have the same names) — see §3.10 for the unit and the meaning of the two columns.

```bash
curl -OJ http://127.0.0.1:8080/admin/usage/export?format=csv&start=2026-09-01   -H "Authorization: Bearer <ADMIN_TOKEN>"
```

### 3.7 Settings

Global settings, stored as a single row.

| Field | Type | Notes |
|-------|------|-------|
| `default_token_quota_rules` | string | JSON text containing a rule array. Applied to a user with no group policy. |
| `global_token_quota_rules` | string | JSON text containing a rule array. The global tier. |
| `global_quota_scope` | string | `site` or `group`. How global usage is counted. |
| `user_key_limit` | integer | Maximum self-service keys per user; default `5`; `0` = unlimited (see §4.4). |
| `platform_currency` | string | Platform settlement currency (ISO 4217, upper case); default `CNY`. Every request's `cost_platform_nanos` is converted to this currency at accounting time and frozen there. |

#### GET /admin/settings

Returns the current settings, creating the default row on first access. Defaults are `"[]"`, `"[]"`, `site`, `5`, `CNY`.

```json
{
  "default_token_quota_rules": "[]",
  "global_token_quota_rules": "[]",
  "global_quota_scope": "site",
  "user_key_limit": 5,
  "platform_currency": "CNY"
}
```

#### PUT /admin/settings

Partial update.

| Field | Type | Notes |
|-------|------|-------|
| `default_token_quota_rules` | string | Must be a valid JSON **array** (an empty string or `null` is rejected). |
| `global_token_quota_rules` | string | Must be a valid JSON array. |
| `global_quota_scope` | string | Must be `site` or `group`. |
| `user_key_limit` | integer | Must be `>= 0`; `0` means unlimited. |
| `platform_currency` | string | Must be a 3-letter ISO 4217 code; an empty string is rejected (there is no "unset" settlement currency). Case-insensitive, stored upper case. Changing it only affects requests accounted afterwards. |

```bash
curl -X PUT http://127.0.0.1:8080/admin/settings \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"global_quota_scope": "group", "user_key_limit": 10}'
```

Response `200 OK` — the full settings object.

| Status | Condition |
|--------|-----------|
| 200 | Updated. |
| 400 | Invalid JSON; rules not a JSON array; invalid scope; `user_key_limit < 0`; invalid `platform_currency`. |
| 500 | Database error. |

### 3.8 Webhooks

Webhook subscriptions receive outbound events. Delivery is asynchronous and signed; see the appendix for the exact semantics.

Webhook objects returned by the API:

| Field | Type | Notes |
|-------|------|-------|
| `id` | integer | Server-assigned. |
| `name` | string | |
| `url` | string | Receiver URL; must be `http` or `https`. |
| `secret` | string | **Always a mask** (write-only). |
| `event_types` | array | Subscribed types; `[]` means all. |
| `enabled` | bool | Disabled subscriptions receive nothing. |
| `created_at` / `updated_at` | string | RFC 3339 timestamps. |

#### POST /admin/webhooks

| Field | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| `name` | string | no | `""` | |
| `url` | string | **yes** | — | Must parse as an `http`/`https` URL with a host. |
| `secret` | string | no | `""` | Used to sign deliveries (at most 256 bytes); never read back. |
| `event_types` | array | no | `[]` | Non-empty strings; `[]` (or omitted) subscribes to all. |
| `enabled` | bool | no | `true` | |

```bash
curl -X POST http://127.0.0.1:8080/admin/webhooks \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"name": "siem", "url": "https://example.com/hooks/llm",
       "secret": "<HMAC_SECRET>", "event_types": ["quota.exceeded"]}'
```

Response `201 Created` — a webhook object; `secret` is a mask.

| Status | Condition |
|--------|-----------|
| 201 | Created. |
| 400 | Invalid JSON; invalid URL; an `event_types` entry that is empty. |
| 500 | Database error. |

#### GET /admin/webhooks

```json
{"webhooks": [ /* webhook objects, secrets masked */ ]}
```

#### GET /admin/webhooks/{id}

Response `200 OK` — a single webhook object (secret masked). `404 webhook not found` when absent.

#### PUT /admin/webhooks/{id}

Partial update.

| Field | Type | Notes |
|-------|------|-------|
| `name` | string | |
| `url` | string | Must be a valid `http(s)` URL. |
| `secret` | string | **An empty string means "keep the current secret"** — the field cannot be read back, so it also cannot be cleared with an empty value. |
| `event_types` | array | Replaces the subscription set; `[]` subscribes to all. |
| `enabled` | bool | |

Response `200 OK` — the updated webhook object.

#### DELETE /admin/webhooks/{id}

Response `200 OK`:

```json
{"ok": true}
```

#### GET /admin/webhooks/{id}/deliveries

Paginated delivery records for the subscription, newest first (`page` default 1, `page_size` default 50, capped at 500).

| Field | Type | Notes |
|-------|------|-------|
| `id` | integer | Delivery ID. |
| `webhook_id` | integer | Owning subscription. |
| `event_type` | string | Delivered event type. |
| `status` | string | `pending`, `success`, or `failed`. |
| `attempts` | integer | Attempts made so far. |
| `last_status` | integer | HTTP status of the last attempt (`0` for a network error). |
| `last_error` | string | Error text of the last attempt. |
| `created_at` / `updated_at` | string | RFC 3339 timestamps. |

```json
{
  "deliveries": [
    {"id": 11, "webhook_id": 1, "event_type": "quota.exceeded", "status": "success",
     "attempts": 2, "last_status": 200, "last_error": "",
     "created_at": "2026-09-01T16:00:00Z", "updated_at": "2026-09-01T16:00:06Z"}
  ],
  "total": 1,
  "page": 1,
  "page_size": 50
}
```

### 3.9 Import

Import existing data (groups, users, credentials, upstream models, downstream models, routing
edges and keys) in one call. This is the only **bulk** write surface — every entity also has its
own `POST` endpoint, and `GET /admin/usage/export` is a usage-detail export unrelated to this
endpoint.

**Processing order** is fixed as
`user_groups → users → credentials → provider_models → service_models → targets → auto service models → keys`:
a later entry may reference an entity created earlier in the same request (a provider model
references a credential by name, a routing edge references a downstream name and an upstream
model, a key references downstream names). `dry_run=true` validates and plans without writing.
The `auto service models` step runs after the explicit `service_models` and `targets` entries:
each newly imported `(provider, model_id)` group gets its auto-created service model and
`auto_created=true` edges ensured (see §3.11), so an explicitly imported service model of the
same name wins and the automatic ensure is skipped with a warning.

The payload section names (`provider_models[]`, `service_models[]`, `targets[]`, `keys[]`) are
the **import contract** and are unchanged; in the merged schema they create `ai_model` rows with
`model_type='up'` / `model_type='down'` and `ai_model_targets` edges respectively.

**Idempotency keys** — an entity that already exists is reported as `skipped`, so re-running
the same payload never duplicates data:

| Kind | Idempotency key |
|------|-----------------|
| `user_groups` | `name` |
| `users` | `name` |
| `credentials` | `name` |
| `provider_models` | `(provider, model_id)` among up rows |
| `service_models` | `name_key` (the normalized form of `name`) among down rows |
| `targets` | `(service_model name_key, (provider, model_id), scope, scope_id)` — keyed on the upstream's **identity** `(provider, model_id)`, not on a numeric row id, so `dry_run` resolves new rows consistently |
| `keys` | `token` (compared after hashing) |

A repeated entry **inside the same payload** is treated the same way (the second one is
`skipped`), so a payload may legally contain duplicates.

Auto-created service models and their `auto_created` target edges are maintained per newly
imported provider-model group and reported in `details` (kinds `service_model` / `target`). A
name-key clash records a `service_model` `skipped` warning with message
`auto service model skipped: name key already taken` (counted in `skipped`, not `errors`).
`dry_run=true` reports the same planned auto `created` / `skipped` entries without writing.

**Request body**

| Field | Type | Notes |
|-------|------|-------|
| `dry_run` | bool | Plan only, no writes. |
| `user_groups[].name` | string | Required. |
| `user_groups[].token_quota_rules` | string | Optional; validated like `/admin/user-groups`. |
| `users[].username` | string | Required. |
| `users[].role` | string | `admin` or `user`; default `user`. |
| `users[].group` | string | Group **name**; empty = no group. Must resolve to an existing/planned group. |
| `credentials[].name` | string | Required. |
| `credentials[].description` | string | Optional. |
| `credentials[].enabled` | bool | Optional; default `true`. |
| `credentials[].secrets` | array | Same shape and validation as `POST /admin/credentials`: `[{key, value, location}]`; `key` required, `location` only `header` (omitted → `header`). Values are encrypted at rest and never echoed. |
| `provider_models[].provider` / `model_id` | string | `model_id` required; `(provider, model_id)` is the key. |
| `provider_models[].url` | string | Required. |
| `provider_models[].credential` | string | Credential **name**; empty = no credential. Must resolve to an existing/planned credential. |
| `provider_models[].model_type` | string | Protocol value (stored in `ai_model.protocol_type`): `openai-completions`, `anthropic-messages`, `openai-responses`, `openai-decisions`, `systemone`, `gemini-generate-content` or `openai-embeddings`. |
| `provider_models[].model_name` | string | Optional display name. |
| `provider_models[].quota_day` / `enabled` | integer / bool | Optional; defaults `-1` / `true`. |
| `provider_models[].context_window` | integer | Optional capability declaration; must be `>= 0` (validated like `POST /admin/provider-models`) and is copied to the auto-created service model. |
| `provider_models[].max_output_tokens` | integer | Optional capability declaration; must be `>= 0` and is copied to the auto-created service model. |
| `provider_models[].supports_image` | bool | Optional capability declaration; copied to the auto-created service model. |
| `provider_models[].effort_levels` | array | Optional; same validation and normalization as `POST /admin/provider-models`; copied to the auto-created service model. |
| `provider_models[].compat_options` | object | Optional; same validation as `POST /admin/provider-models`. |
| `service_models[].name` | string | Required. The public downstream name; `name_key` is derived from it. |
| `service_models[].display_name` / `description` | string | Optional. |
| `service_models[].enabled` | bool | Optional; default `true`. |
| `service_models[].routing_strategy` | string | Required; must be a registered strategy (see `GET /admin/service-models/strategies`). |
| `service_models[].routing_strategy_args` | string | Strategy-private config JSON; validated and normalized like `POST /admin/service-models`. |
| `service_models[].context_window` / `max_output_tokens` / `supports_image` / `effort_levels` | integer / integer / bool / array | Optional capability declarations; only surfaced by `/v1/models`, never enforced. |
| `targets[].service_model` | string | Downstream **name**; required and must resolve. |
| `targets[].provider` / `model_id` | string | Upstream model reference; required and must resolve to an existing/planned upstream row (`ai_model` with `model_type='up'`). |
| `targets[].scope` / `scope_id` | string / integer | Optional; default `global` / `0`. A non-global scope requires a `scope_id`. |
| `targets[].priority` | integer | Optional; default `0`. Lower is tried first within the scope tier. |
| `targets[].enabled` | bool | Optional; default `true`. |
| `keys[].token` | string | **Plaintext**; required. Hashed on import and never stored or echoed. |
| `keys[].user` | string | Owner **name**; required and must resolve. |
| `keys[].group` | string | Group name; empty = none. |
| `keys[].name` / `max_tokens` | string / integer | Optional. |
| `keys[].service_models` | array | Downstream **names** this key may call; empty = the key can call nothing. Duplicates within one entry are rejected. |

Upstream keys are **not** part of the model rows: put them in `credentials[].secrets` and
reference that credential from `provider_models[].credential`.

Imported target edges carry **no weight field** and cannot set `auto_created`; routing weights
belong only to the owning service model's `routing_strategy_args` (see §3.11), and imported
manual edges are stored with `auto_created=false`.

**Response**

```json
{
  "dry_run": false,
  "summary": {"created": 7, "skipped": 1, "errors": 1},
  "details": [
    {"kind": "group", "ref": "team-a", "action": "created"},
    {"kind": "provider_model", "ref": "zhipu/glm-5.1", "action": "created"},
    {"kind": "target", "ref": "glm-5.1→zhipu/glm-5.1", "action": "created"},
    {"kind": "key", "ref": "[REDACTED]…wxyz", "action": "error", "message": "user not found: bob"}
  ]
}
```

- `details[].kind` is `group` / `user` / `credential` / `provider_model` / `service_model` /
  `target` / `key`.
- `details[].action` is `created` / `skipped` / `error`; `message` is present for errors.
  Auto-creation name clashes are `service_model` entries with `action=skipped` and a `message`
  (`auto service model skipped: name key already taken`).
- `details[].ref` carries only non-sensitive identifiers — a name, `provider/model_id`,
  `service_model→provider/model_id` (with an `@scope:scope_id` suffix for non-global edges), or
  a token display prefix — never a token plaintext and never a secret value.

A single failing entry is recorded and the rest continue; the request itself returns `200`.
Imported users do **not** return an access token (one is generated and its plaintext
discarded); issue one later with `POST /admin/users/{id}/rotate`.

```bash
curl -X POST http://127.0.0.1:8080/admin/import \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "dry_run": true,
    "user_groups": [{"name": "team-a", "token_quota_rules": "[{\"mode\":\"day\",\"limit\":1000000}]"}],
    "users": [{"username": "bob", "role": "user", "group": "team-a"}],
    "credentials": [{"name": "zhipu", "secrets": [{"key": "Authorization", "value": "Bearer <UPSTREAM_KEY>"}]}],
    "provider_models": [{"provider": "zhipu", "model_id": "glm-5.1", "url": "https://open.bigmodel.cn/api/paas/v4",
                         "credential": "zhipu", "model_type": "openai-completions"}],
    "service_models": [{"name": "glm-5.1", "routing_strategy": "decision",
                        "routing_strategy_args": "{\"decision_model_id\": 1}"}],
    "targets": [{"service_model": "glm-5.1", "provider": "zhipu", "model_id": "glm-5.1"}],
    "keys": [{"name": "bob-default", "user": "bob", "group": "team-a", "token": "sk-legacy-…",
              "service_models": ["glm-5.1"]}]
  }'
```

### 3.10 Cost billing

The gateway can bill by **money** next to tokens: each model carries a price table, every
request records what it cost, quotas can be limited in money, and the usage reports expose
the amounts. Nothing here is on by default — a model with no `currency` simply keeps
recording `0`.

#### Money is integer nanos (JSON strings)

Every amount in the API is an **integer number of nanos** (`_nanos` suffix), one nano being
`1e-9` of a currency unit. One currency unit is `1000000000` nanos, so 0.075 CNY per
million tokens is stored as the unit price `"75000000"`, and one token costs `75` nanos —
no longer truncated to zero as with micros.

Every `*_nanos` field crossing the JSON API — price `base.*_nanos` and
`rates[].amount_nanos`, usage `cost_vendor_nanos` / `cost_platform_nanos`, summary
`total_cost_platform_nanos` — is a **decimal string** (`"75000000"`, matching
`^[0-9]+$`); the server stores int64 internally. The reason is JS `Number`'s safe-integer
limit of about `9e15`, which is exceeded at roughly 9 million currency units in nanos.
In requests, a JSON number, negative value, non-numeric string or value beyond int64 for a
`*_nanos` field returns 400. CSV exports use the same `cost_vendor_nanos` /
`cost_platform_nanos` columns with decimal digit string values. `/api/user/quota` `used`
is a string for both token and cost rules; `limit` stays a JSON number.

Unit prices remain **amount units per million tokens**, now in nanos: "1 CNY per million
tokens" is `"1000000000"`, and "0.075 CNY per million" is `"75000000"`. The cost formula
is `Σ(component tokens × component unit price nanos) / 1_000_000`, using 128-bit
multiply-add and saturating to the int64 maximum on overflow. **`currency_rates.rate_micros`
is unchanged**: it is still a micros ratio (JSON number), and conversion remains
`amount × rate_micros / 1e6` with `amount` now in nanos.

#### Two money columns, two currencies

Each usage row carries two amounts (nanos decimal strings), both frozen at accounting time:

| Field | Currency | Meaning |
|-------|----------|---------|
| `cost_vendor_nanos` | `ai_model.currency` of the selected upstream row at accounting time | What the request cost in the provider's currency. |
| `cost_platform_nanos` | `settings.platform_currency` (default `CNY`) | The same cost converted to the settlement currency, via the FX rate effective at accounting time. |

Both are written once, when the request is accounted. Appending a new price, changing a
model currency, an FX rate or `platform_currency` later **never rewrites history**: old rows
keep the amounts they were billed at (explicit price correction is the only exception, see
below). Same-currency models need no rate (`platform = vendor`). When the model currency
differs from the settlement currency and no rate covers the accounting instant, the vendor
amount is still stored and the platform amount is recorded as `"0"`.

Usage rows do not carry the model currency: join `ai_model.currency` (the upstream row) for
`cost_vendor_nanos`. That is why a summary row's `currency` describes only
`cost_platform_nanos` / the `group_by=model` amounts, and why `cost_vendor_nanos` is
`"0"` outside `group_by=model`.

#### Price snapshots: base + rates

Prices live in append-only snapshots. Each snapshot consists of a header, four **base**
prices `base`, and zero or more **extension rate rows** `rates` — the fixed six peak/off-peak
columns are gone:

| Field | Meaning |
|-------|---------|
| `base.input_nanos` / `base.output_nanos` / `base.cache_read_nanos` / `base.cache_write_nanos` | Base input / output / cache-read / cache-write price (nanos per million tokens, decimal string). The final fallback when no extension row matches a component; `0` is a valid price. |
| `rates[].component` | `input` / `output` / `cache_read` / `cache_write`. |
| `rates[].period` | `peak` / `offpeak` / `""` (empty string = period-agnostic wildcard). |
| `rates[].context_min_tokens` | Minimum prompt token count for the row to apply (integer, `>= 0`; `0` = base tier). |
| `rates[].amount_nanos` | Row unit price (nanos per million tokens, decimal string). |

Rate rows are unique on `(component, period, context_min_tokens)`. Pricing works as follows:

1. **Token split**: `prompt = max(0, prompt_tokens)`;
   `cache_read = min(max(0, prompt_cache_read_tokens), prompt)`;
   `cache_write = min(max(0, prompt_cache_write_tokens), prompt - cache_read)`;
   `input = prompt - cache_read - cache_write`; `output = max(0, completion_tokens)`.
   All four components are non-negative and `input + cache_read + cache_write == prompt`.
2. **Each component resolves independently**: candidates must match the component,
   `context_min_tokens <= prompt_tokens`, and `period` equal to the current period or the
   empty string (when the current period is `""`, only empty-string rows match). Pick the
   **largest `context_min_tokens` tier first** (tier priority beats period exactness); within
   that tier an exact `period` beats the `""` wildcard; if no row matches, fall back to
   `base.<component>_nanos`. Partial component/tier configurations are supported.
3. **Cost**: `Σ(component tokens × component unit price nanos) / 1_000_000` yields nanos
   (128-bit multiply-add, saturating to the int64 maximum).
4. **`cache_write` is independent**: cached write tokens are no longer folded into input
   cache-miss; they are priced with the `cache_write` component. With no matching row,
   `base.cache_write_nanos` applies and its default `0` means **free** — it never falls
   back to the input price.
5. **Upstream-reported cost wins**: when `use_upstream_cost` is `true` (the default) and the
   upstream response carries `usage.cost > 0`, that value (rounded to nanos; NaN/Inf/non-positive
   treated as 0) is stored as `cost_vendor_nanos` and no price is consulted.
6. **Otherwise the gateway computes it**, with `enable_peak_pricing` governing the period:
   - `enable_peak_pricing = false` (the default) → period is fixed to `""`: **only base
     prices and `rates` rows with `period=""` apply**, and all `peak` / `offpeak` rows
     are ignored. This is breaking: the old implementation always used the off-peak columns;
     a model that only configured `peak` / `offpeak` rows with a `0` base now bills `0`.
   - `enable_peak_pricing = true` → the peak/off-peak decision below; when the schedule
     cannot be evaluated (no `peak_hours`, bad timezone, malformed window, all `days` out
     of range) the request is billed at **peak** prices — fail closed, never a silent
     discount. Only models that opted in can take this path.

**Changing a price is not correcting one.** To adjust the regular price,
`POST /admin/provider-models/{id}/prices` appends a new snapshot (effective for new requests
from `effective_at`, never rewriting history). If an existing snapshot was entered wrong,
use `POST /admin/model-prices/{id}/correct` to fix it and recompute the historical usage
that references it.

#### Peak hours and the billing calendar

`peak_hours` is per price snapshot and is passed as a JSON **string**:

```json
{
  "timezone": "Asia/Shanghai",
  "windows": [
    {"days": [1, 2, 3, 4, 5], "start": "09:00", "end": "12:00"},
    {"days": [1, 2, 3, 4, 5], "start": "14:00", "end": "18:00"}
  ]
}
```

- `timezone` is an IANA name; `windows` must be non-empty when a timezone is given.
- `days` uses Go `time.Weekday` numbering (`0` = Sunday … `6` = Saturday) and names the day
  the window **starts**.
- `start`/`end` are `HH:MM` (`24:00` is valid). The interval is half-open `[start, end)`;
  `end <= start` wraps past midnight, and the next day's `[00:00, end)` also counts.
- `{}`, an empty string, and the literal string `"null"` all mean "no schedule"; a JSON `null` is rejected on correction as a missing required field (on create it decodes as an empty string, also meaning no schedule).
- The **billing calendar** overrides the weekday rule: a date registered with
  `is_workday: false` is never peak (holidays), a date registered `true` stays a working day
  (make-up working days). Unregistered dates fall back to Monday–Friday = working day.
- Admin writes reject a `peak_hours` that could not be evaluated (bad timezone, malformed
  clock, unusable `days`), because such a value would silently bill peak forever.

#### Routes and validation

| Route | Purpose |
|-------|---------|
| `GET /admin/provider-models/{id}/prices` | List price snapshots, newest first: `{"prices": [...]}`. Each snapshot carries `base`, `rates`, and `usage_count`. |
| `POST /admin/provider-models/{id}/prices` | **Append** a snapshot (price adjustment; never rewrites history); `201` with the price row. `effective_at` (RFC 3339) is required; `currency` defaults to the model's. A duplicate `effective_at` for the same model returns `409`. |
| `DELETE /admin/model-prices/{id}` | Delete a price row by **price** id: `{"ok": true}`. If any `llm_usage_logs.price_id = id` row references it, returns `409` (`price snapshot has billed usage; correct it instead of deleting`); unreferenced snapshots remain deletable and existing correction audit rows are never deleted. Deleting the upstream model or model group instead cascades all of its snapshots/rates even with referencing usage, retaining usage and audit rows. |
| `POST /admin/model-prices/{id}/correct` | **Correct** an existing snapshot and recompute the historical computed usage that references it; the request must explicitly provide `peak_hours`, `base`, and `rates` (see below), responds `200` with `{"price", "affected_usage_count", "skipped_upstream_count", "resynced_usage_count"}`; unknown price returns `404`. |
| `POST /admin/provider-model-groups/{id}/prices` | Append the same `base + rates` snapshot to every variant in the group; responds `201` with `{"models": [...]}`. Duplicate `effective_at` on any variant returns `409`. |
| `DELETE /admin/provider-model-groups/{id}/prices/{price_id}` | Delete the group snapshots and their rate rows at that `effective_at`; `409` when any referencing usage exists. |
| `POST /admin/provider-model-groups/{id}/prices/{price_id}/correct` | Correct every variant snapshot at that `effective_at` and recompute historical computed usage; same required `peak_hours` + `base` + `rates` body as single correction; responds `200` with `{"models": [...], "affected_usage_count", "skipped_upstream_count", "resynced_usage_count"}`. |
| `GET /admin/billing-calendar?year=2026[&month=10]` | Registered dates for the year (or month): `{"year": 2026, "days": [...]}`. `year` defaults to the current business-timezone year. |
| `PUT /admin/billing-calendar` | Upsert by date: `{"days": [{"date": "2026-10-01", "is_workday": false, "note": "国庆"}]}`. Non-empty array, unique dates, `is_workday` required on every entry; responds with the same shape. |
| `DELETE /admin/billing-calendar/{date}` | Remove the override for a `YYYY-MM-DD` date: `{"ok": true}`. |
| `GET /admin/currency-rates?from=USD&to=CNY` | Rate snapshots for the pair (both required): `{"from_currency": "USD", "to_currency": "CNY", "rates": [...]}`. |
| `POST /admin/currency-rates` | Append a rate: `{"from_currency", "to_currency", "effective_at", "rate_micros"}` → `201`. Same currency returns `400`; duplicate `effective_at` returns `409`. |
| `DELETE /admin/currency-rates/{id}` | Delete a rate row by id: `{"ok": true}`. |

Validation shared by create and correction (English messages, always `400`):

- `currency`: three-letter ISO 4217 (case-insensitive, stored uppercase); create defaults to
  the model's current currency; missing/invalid in both places is `400`; immutable on correction.
- `effective_at`: required RFC 3339 timestamp; duplicate `effective_at` for the same model is
  `409`; immutable on correction.
- `peak_hours`: JSON string; empty string, the literal string `"null"`, and `{}`
  mean no schedule, otherwise it must be evaluable (rules above). A JSON `null` is rejected
  on correction as a missing required field; on create it decodes as an empty string (no
  schedule).
- `base`: required on create and correction; must be a JSON object with all four fields
  `input_nanos` / `output_nanos` / `cache_read_nanos` / `cache_write_nanos` present and
  non-null (omitted, `null`, `{}`, or any missing/null field is `400`). Each value must be
  a valid non-negative decimal integer string (`^[0-9]+$` and within int64); JSON numbers,
  negatives and malformed strings are `400`. There are no implicit zero defaults.
- `rates`: may be omitted or `[]` on create (on correction it must be present); each row
  requires `component` ∈ `input|output|cache_read|cache_write`, `period` ∈
  `""|peak|offpeak`, `context_min_tokens` integer `>= 0`, and a non-null
  `amount_nanos` non-negative decimal integer string (missing or `null` `amount_nanos` is
  `400`); duplicate `(component, period, context_min_tokens)` in one snapshot is `400`.
- Correction additionally requires `peak_hours`, `base`, and `rates` explicitly (omitted or
  `null` is `400`; the whole price is replaced, never silently zeroed), requires all four
  `base` fields present and non-null (partial or `{}` base is `400`), and rejects any
  request that contains `provider_model_id`, `currency`, or `effective_at` (regardless of
  value) with `400`.
- The old six peak/off-peak price request fields are no longer read: unknown JSON fields are
  ignored, and a legacy body without `base` now returns `400` because `base` is required.
  Switch clients to `base + rates`.

Price object fields: `id`, `provider_model_id`, `currency`, `effective_at`,
`peak_hours`, `base`, `rates` (each row includes `id`), `usage_count` (number of usage
rows referencing the snapshot; accurate in price lists and correction responses, `0` in
create responses and the model's `current_price`), and `created_at`. `rates` is sorted by
`(component, period, context_min_tokens)`. `DELETE` succeeds only for snapshots with
`usage_count == 0`; referenced snapshots can only be corrected.

**Correction recomputation** (`POST /admin/model-prices/{id}/correct`) runs in a single
transaction; any failure rolls everything back, and the model's pricing cache is invalidated
after commit:

- Updates `peak_hours` and `base` and replaces all `rates` of the snapshot;
  `provider_model_id`, `currency`, and `effective_at` stay unchanged.
- Scans `llm_usage_logs WHERE price_id = id`: recomputes and updates
  `pricing_source='computed'` rows; `pricing_source='upstream'` rows keep their amounts
  and are counted in `skipped_upstream_count`.
- Reuses the recorded `pricing_period`; when `peak_hours` changed and the recorded period
  is non-empty, re-evaluates peak/off-peak at the row's `created_at` using the corrected
  schedule and the **current** `billing_calendar` and writes it back; a recorded `""`
  (peak pricing disabled) stays `""`.
- Converts platform amounts with the recorded `fx_rate_micros` (`0` stays `0`; same
  currency `1e6` is equivalent to no conversion).
- Applies each recalculated row's delta to existing `daily_usage_summaries` rows (only rows
  with `count_toward_quota=true` and `total_tokens > 0`; no new summary rows are created).
- Appends an `ai_model_price_corrections` audit row with normalized before/after snapshot
  JSON, `affected_usage_count`, `skipped_upstream_count`, and `corrected_at`; the audit is
  append-only and is not deleted with the price or model.
- After the correction transaction commits, the handler invalidates the model cache and
  runs a post-commit resync in a fresh transaction: it re-reads the corrected snapshot,
  scans computed rows again (catching rows accounted concurrently while the correction
  ran), recomputes them from the stored `pricing_period` (re-evaluating peak/off-peak when
  `peak_hours` changed), updates only rows whose vendor/platform/period actually changed,
  applies the daily-summary deltas, and writes no audit row. `resynced_usage_count`
  reports how many rows this pass updated. A resync failure is logged as a warning and the
  request still returns `200` because the correction is already committed; likewise
  post-commit snapshot/count read failures fall back to a response built from the request
  (logging a warning) instead of returning `500`.
- Correcting a snapshot with no usage still updates the snapshot; all counts are `0`.

`rate_micros` reads "1 unit of `from_currency` = `rate_micros/1e6` units of `to_currency`"
(the usual FX quotation, applied as a multiplication). It must be between `1` and
`1000000000`: this is an **FX ratio**, still in micros and still a JSON number, not renamed
to `rate_nanos`.

Every successful write invalidates the data plane's in-process cache for that kind of data,
so the next request already sees the new price, calendar or rate — no restart needed.

**Create example** (`POST /admin/provider-models/1/prices`):

```json
{
  "currency": "CNY",
  "effective_at": "2026-12-16T00:00:00Z",
  "peak_hours": "{}",
  "base": {
    "input_nanos": "75000000",
    "output_nanos": "300000000",
    "cache_read_nanos": "15000000",
    "cache_write_nanos": "93750000"
  },
  "rates": [
    {"component": "input", "period": "peak", "context_min_tokens": 0, "amount_nanos": "150000000"},
    {"component": "output", "period": "offpeak", "context_min_tokens": 128000, "amount_nanos": "600000000"}
  ]
}
```

`201` response (ids and timestamps are illustrative):

```json
{
  "id": 7,
  "provider_model_id": 1,
  "currency": "CNY",
  "effective_at": "2026-12-16T00:00:00Z",
  "peak_hours": "{}",
  "base": {
    "input_nanos": "75000000",
    "output_nanos": "300000000",
    "cache_read_nanos": "15000000",
    "cache_write_nanos": "93750000"
  },
  "rates": [
    {"id": 11, "component": "input", "period": "peak", "context_min_tokens": 0, "amount_nanos": "150000000"},
    {"id": 12, "component": "output", "period": "offpeak", "context_min_tokens": 128000, "amount_nanos": "600000000"}
  ],
  "usage_count": 0,
  "created_at": "2026-12-16T01:02:03Z"
}
```

**Correction example** (`POST /admin/model-prices/7/correct`; all three mutable fields are
required):

```json
{
  "peak_hours": "{}",
  "base": {
    "input_nanos": "75000000",
    "output_nanos": "200000000",
    "cache_read_nanos": "15000000",
    "cache_write_nanos": "93750000"
  },
  "rates": []
}
```

`200` response:

```json
{
  "price": {
    "id": 7,
    "provider_model_id": 1,
    "currency": "CNY",
    "effective_at": "2026-12-16T00:00:00Z",
    "peak_hours": "{}",
    "base": {
      "input_nanos": "75000000",
      "output_nanos": "200000000",
      "cache_read_nanos": "15000000",
      "cache_write_nanos": "93750000"
    },
    "rates": [],
    "usage_count": 12,
    "created_at": "2026-12-16T01:02:03Z"
  },
  "affected_usage_count": 10,
  "skipped_upstream_count": 2,
  "resynced_usage_count": 0
}
```

```bash
# Bill an upstream that prices in USD against a CNY settlement currency
# (rate_micros remains a micros ratio)
curl -X POST http://127.0.0.1:8080/admin/currency-rates \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"from_currency": "USD", "to_currency": "CNY", "effective_at": "2026-11-01T00:00:00Z", "rate_micros": 7100000}'
```

#### Quota rules in money

Quota rules gained an optional `unit`:

| `unit` | Window usage compared with `limit` |
|--------|------------------------------------|
| `""` / `"token"` (default) | `SUM(total_tokens)` — unchanged behaviour of every pre-existing rule. |
| `"cost"` | `SUM(cost_platform_nanos)` against `limit × 1_000_000_000`; `limit` is a **whole-unit** amount of the settlement currency, capped at `9,223,372,036` (`MaxCostLimit`; exceeding it returns `400 cost limit must be <= 9223372036`). |

Anything else in `unit` is rejected on write. `unit=token` (and the empty string) is
normalised away, so stored rule JSON for existing rules stays byte-identical. See
`/api/user/quota` (§4.2) for how the unit surfaces in the per-rule view: `used` is a
decimal string, and for cost rules it is the platform-settlement-currency amount in nanos.
The `quota.exceeded` webhook's `used` field is likewise nanos for cost rules and a token
count for token rules (`limit` remains the configured rule value).

#### Quota rejections carry `unit` and `currency`

A quota rejection still logs `… token quota exceeded` and still returns
`-quota-exceeded-status` (default `429`) with `Retry-After`, but the error body now names
the measurement:

```json
{
  "error": {
    "message": "User token quota exceeded",
    "type": "error",
    "code": 429,
    "unit": "cost",
    "currency": "CNY"
  }
}
```

`unit` is always present (`token` or `cost`; a rule without `unit` reports `token`).
`currency` is present only for `cost` rules and is the platform settlement currency. On
`/v1/messages` the envelope stays Anthropic-shaped and carries no extra keys.

### 3.11 Service models (downstream model names and routing)

A **service model** is the public, stable model name clients send as `model`. It is an
`ai_model` row with `model_type='down'` (upstream rows are `model_type='up'`, §3.1); the two
share the `ai_model` table but keep separate resource paths — `/admin/service-models` filters
`model_type='down'`. A service model owns the routing configuration (a strategy plus its
private JSON config) and the set of candidate upstreams attached via **target edges**
(`ai_model_targets`). There is no separate routing-rule table and no `auto` pseudo-model:
every request names a service model, and each service model is 1:1 with its routing
configuration. A candidate edge may target an `up` row or another `down` row (recursive
routing, §2).

**Service model object**

| Field | Type | Notes |
|-------|------|-------|
| `id` | integer | Server-assigned. |
| `kind` | string | Read-only. Always `"down"` on this resource (upstream model responses return `"up"`). |
| `protocol_type` | string | Always the empty string for a `down` row (`protocol_type` carries the protocol value only on `up` rows). |
| `name` | string | Public name; echoed back to clients. `name_key` is derived from it. |
| `name_key` | string | Read-only normalised match key (`name` lower-cased, trimmed, `/` and `:` → `-`), globally unique. The data plane matches only on it. |
| `display_name` / `description` | string | Optional. |
| `enabled` | bool | Disabled service models resolve to `unknown model`. |
| `routing_strategy` | string | Registered strategy name: `decision`, `simple-shuffle`, `least-busy`, `latency-based`, `usage-based` or `cost-based`. |
| `routing_strategy_args` | string | Strategy-private config JSON string. Parsed, validated and normalised by the strategy on write; unknown fields are rejected. Accepted fields per strategy are listed under "Strategies" below. |
| `context_window` / `max_output_tokens` / `supports_image` / `effort_levels` | int / int / bool / string[] | Capability declarations, shown by `/v1/models` only, never enforced. |
| `created_at` / `updated_at` | string | RFC 3339 timestamps. |

**Target edge object**

| Field | Type | Notes |
|-------|------|-------|
| `id` | integer | Server-assigned. |
| `service_model_id` | integer | Owning service model (`ai_model_targets.router_id`; must be a `down` row). |
| `provider_model_id` | integer | Target `ai_model.id` (`ai_model_targets.upstream_id`); may be an `up` row or another `down` row (recursive routing). |
| `scope` / `scope_id` | string / integer | `global` (default, scope_id `0`), `key`, `user` or `group`; unknown scope → `400`. |
| `priority` | integer | Ordering hint within a scope tier; several edges may share a priority. |
| `enabled` | bool | Edge-level switch. |
| `auto_created` | bool | Read-only. `true` when the edge was created/maintained by the auto-creation flow; `false` for manually created edges. Not accepted on create/update (unknown JSON fields are ignored). |
| `created_at` / `updated_at` | string | RFC 3339 timestamps. |

The edge uniqueness constraint is `(service_model_id, provider_model_id, scope, scope_id)` on
`ai_model_targets(router_id, upstream_id, scope, scope_id)`: the
same upstream cannot appear twice in the same scope tier. Across tiers it may.
Target edges carry **no weight**; routing weights live only in the owning service model's
`routing_strategy_args` (see `simple-shuffle` below).

The internal `auto_key` of an auto-created service model is **not** exposed by any endpoint;
auto-created instances look like ordinary service models in the response.

**Routes**

| Route | Purpose |
|-------|---------|
| `GET /admin/service-models` | List service models: `{"service_models": [...]}`. |
| `POST /admin/service-models` | Create: `{"name", "display_name", "description", "enabled", "routing_strategy", "routing_strategy_args", "context_window", "max_output_tokens", "supports_image", "effort_levels"}` → `201`. `enabled` defaults to `true`. Duplicate `name_key` → `409 a service model with the same name already exists`. |
| `GET /admin/service-models/{id}` | One service model. |
| `PUT /admin/service-models/{id}` | Partial update; absent fields unchanged. Strategy config is re-validated; normalised config is written back. |
| `DELETE /admin/service-models/{id}` | Delete: `204`. In the same transaction clears its target edges, key bindings and `guardrail_bindings.scope=model` bindings. |
| `GET /admin/service-models/strategies` | Available strategies and their config fields: `{"strategies": [...]}`. `503` when the data plane is not wired. |
| `POST /admin/service-models/{id}/preview` | Run this service model's strategy for a real key without sending a forwarding request: `{"api_key_id", "request": {...}}` → `{"service_model_id", "strategy", "provider_model_id", "model_id", "model_name", "cause", "detail"}`. `cause` is one of `single_candidate` / `short_circuit` / `llm_classifier` / `non-chat request` / `simple_shuffle` / `least_busy` / `latency_based` / `usage_based` / `cost_based` / `first_candidate` (`first_candidate`: the strategy produced no usable answer, so the first candidate by `(priority, upstream_id)` is used; `non-chat request`: the request carries no chat messages (e.g. an embedding request), so `decision` skips the decision model and returns the first priced candidate). For the `decision` strategy this really calls the decision model. |
| `GET /admin/service-models/{id}/targets` | List edges: `{"targets": [...]}`. |
| `POST /admin/service-models/{id}/targets` | Create an edge: `{"provider_model_id", "scope", "scope_id", "priority", "enabled"}` → `201`. `provider_model_id` may reference an `up` row or another `down` row (`ai_model.id`). Duplicate four-tuple → `409 this upstream model is already a target in the same scope`; unknown `provider_model_id` → `400 upstream model N not found`. |
| `PUT /admin/service-models/{id}/targets/{target_id}` | Partial update of an edge owned by service model `{id}`; a target belonging to another service model yields `404 target not found`. |
| `DELETE /admin/service-models/{id}/targets/{target_id}` | Delete an edge: `204`. If the service model is auto-created (`auto_key` non-null) and removing this edge leaves it with zero targets and no other router targets it, the auto-created service model and its dependent rows are cascade-deleted in the same transaction. |

**Strategies are pluggable.** `GET /admin/service-models/strategies` publishes each strategy's
config field list so a client can render a form without hardcoding any strategy. Fields carry
`key`, `type` (`string` | `int` | `bool` | `enum` | `model` | `json`), `title`, `description`,
`default`, `enum`, `min`, `max` and `required`.

**Validation.** Structural checks in the admin plane — name required, strategy required and
registered (`400 unknown routing strategy: <name>`), capability values non-negative, scope
legal — plus the strategy's own validator (required, unknown and out-of-range fields) both run
before writing, so a misconfigured service model is a `400` rather than a runtime surprise.
`routing_strategy_args` is normalised by the strategy on write.

**Strategies.** Six strategies are built in. Strategy names and `routing_strategy_args` field
names are AIGate's own; the selection semantics follow common routing practice, and the
configuration is self-contained: there is no `ttl` or `ttft_percentile` parameter,
`priority` is not a hard tier, and weights are not set on target edges — they live in the
routing instance's `routing_strategy_args`. All strategies reject unknown fields with `400`
and have their config normalised on write.

- `decision` — asks a decision-protocol model which candidate is the cheapest that can still
  handle the request. Config: `decision_model_id` (required, an `ai_model.id` that must be an
  `up` row whose `protocol_type` is a decision protocol — `openai-decisions` or `systemone`;
  pointing at any other row fails the decision call with
  `decision model is not a decision-protocol model`. It is a site-level ID that is not itself
  a candidate), `max_candidates`, `max_short_tokens`, `max_context_tokens`, `max_chars`,
  `timeout_ms`, `cooldown_seconds`, `short_circuit_enabled`. Causes: `single_candidate`,
  `short_circuit`, `llm_classifier`, `non-chat request` (embedding or other non-chat request skips the decision model).
- `simple-shuffle` — weighted random among the candidates. Config: `weights` (JSON object
  mapping the canonical positive base-10 `provider_model_id` string — e.g. `"12"`, not `"0"`,
  `"+1"`, `"01"` or whitespace-padded — to an integer 1..10000) and `default_weight` (integer
  1..10000, default `1`, used for any candidate not listed in `weights`). Empty input is
  accepted and normalised to `{"weights":{},"default_weight":1}`. Weight keys refer to candidate
  `ai_model` IDs (an upstream row, or a down row when routing recursively). This is the strategy
  used by auto-created routing instances. Cause: `simple_shuffle`.
- `least-busy` — picks the candidate with the fewest inflight requests; ties are broken at
  random. Config: `{}` only. Cause: `least_busy`.
- `latency-based` — picks randomly among the candidates whose average latency is within
  `buffer_percent` of the lowest average; streaming uses TTFT and non-streaming uses total
  latency, an empty corresponding series falls back to the other one, and no samples count as
  `0` ms (warm-up for new candidates). Config: `max_samples` (integer 1..50, default `10`,
  number of most recent samples averaged) and `buffer_percent` (integer 0..100, default `0`).
  Cause: `latency_based`.
- `usage-based` — picks the candidate with the lowest TPM usage in the current 1-minute window
  (the same counter that enforces upstream rate limits); ties are broken at random. Config:
  `{}` only. Cause: `usage_based`.
- `cost-based` — picks the candidate with the lowest currently effective price; candidates
  without a comparable price sort after priced ones, and ties keep candidate order. Config:
  `{}` only. Cause: `cost_based`.

Except for `decision`, the strategies filter out candidates that have already reached their
upstream `rpm_limit` / `tpm_limit` (the same 1-minute counters that produce `429`); `cost-based`
only does so when it has more than one candidate. The TPM check uses the same reservation amount
as enforcement:
estimated input tokens plus output reserve (the first positive `max_tokens` /
`max_completion_tokens` / `max_output_tokens` in the request, otherwise 1024), capped by the
smallest positive TPM limit among the key, the key × model limit row and all candidates, and at
least 1. `decision` and `cost-based` short-circuit to `single_candidate` when the candidate set
has exactly one candidate before any upstream-limit filtering (so a sole candidate is returned
even if it is over its limit; `cost-based` with more than one initial candidate still returns
`cost_based` even if filtering leaves one eligible candidate). The four filtering strategies
(`simple-shuffle`, `least-busy`, `latency-based`, `usage-based`) apply upstream-limit filtering
first and return `single_candidate` only when exactly one eligible candidate remains, so a sole
candidate that is over its upstream limit is filtered out and the request falls through to
`first_candidate`. If a strategy cannot produce a usable answer (including all candidates being
over their upstream limits, or a decision-model failure), the gateway falls back to the first
candidate by `(priority, upstream_id)` with cause `first_candidate`.

**Runtime metrics and cooldown.** Runtime-aware strategies also read per-upstream inflight
attempts, recent TTFT/total latency samples and health cooldown, merged with the current-window
upstream RPM/TPM usage above. Upstream RPM/TPM buckets are counted on every attempt even when
their limit is `0` (`0` disables rejection only), so `usage-based` and the limit pre-filter see
real usage. Each attempt increments inflight with a 10-minute lease; up to the last 50 TTFT and
total samples per model are kept for 1 hour (refreshed on each write); latency samples are
recorded only for successful attempts. Availability failures — connection/transport errors,
retryable 5xx responses and a stream interrupted after it started — count as failures;
non-retryable 4xx, 429 and client cancellation are neutral. Three failures within a 60-second
window open a 30-second cooldown for that upstream; a success clears the failure count and
cooldown. Cooled-down candidates are filtered out centrally before the strategy runs; if every
candidate is cooling down, all candidates are kept (fail-open). With `-redis-url` configured,
inflight, latency and health state is shared between replicas through Redis (key prefix
`aigate:route:`), using the same client as rate limiting; metric reads/writes are bounded (200 ms
snapshot, 500 ms finish), any Redis command error fails open (empty/zero metrics, never a failed
request) and triggers a 5-second command cooldown. With `-redis-url` empty, inflight, latency,
health and rate-limit counters are per-instance.

**Auto-created service models.** So that every configured upstream model is immediately
callable by a public name, the gateway maintains one auto-created routing instance per
`(provider, model_id)` group. Ownership is recorded in an internal `auto_key`
(`sha256(provider + "\x00" + model_id)`, hex) that is not exposed through the API; manually
created service models have no `auto_key` and are never claimed by this flow.

- **Trigger points.** Creating a provider model (`POST /admin/provider-models`), creating a
  model group, adding a group variant, importing provider models (after explicit
  `service_models` / `targets` import sections), and the one-time startup backfill.
- **Default name.** `<provider>/<model_id>`, normalised to `name_key` like any service model.
  If the name or its normalised key exceeds 191 runes, the name is truncated and suffixed with
  `-` plus the first 12 hex characters of the `auto_key`.
- **Defaults.** `display_name` = upstream `model_name` (or `model_id` when empty),
  `enabled=true`, `routing_strategy=simple-shuffle`, `routing_strategy_args="{}"`; capability
  fields (`context_window`, `max_output_tokens`, `supports_image`, `effort_levels`) are copied
  from the upstream model. The group's variants are attached as `global` / `scope_id=0` /
  `priority=0` / `enabled=true` / `auto_created=true` target edges.
- **Manual instances win.** If the computed `name_key` already belongs to a manual service
  model (or another instance), the ensure step does **not** take over, rename, modify or attach
  edges to it: it is skipped and a warning is logged. The provider-model / group / variant
  write still succeeds; import records a `skipped` detail with message
  `auto service model skipped: name key already taken`.
- **Non-destructive maintenance.** Once an auto-created instance exists, ensure only adds
  missing `auto_created` edges; it never overwrites an administrator's rename, strategy,
  strategy args, capabilities or `enabled` value, and never creates a duplicate edge when a
  manual edge already occupies the same four-tuple.
- **Lifecycle.** Renaming an upstream `provider` / `model_id` (single-row
  `PUT /admin/provider-models/{id}`; model-group updates reject changing these fields) updates
  the auto-created attachment as follows. If other rows still share the old identity, the old
  instance's `auto_key` is **not** moved: the renamed row's `auto_created` edges are removed and
  the destination group (all rows with the new identity) is ensured, so the row attaches to the
  destination auto-created instance (created if absent, with the same name-conflict skip rule);
  the old group keeps its auto-created instance with its remaining rows. If the renamed row was
  the last row of the old identity and an old auto-created instance exists, its `auto_key`
  migrates to the new identity (the instance, its name and its existing edges are kept) and the
  destination group is then ensured to attach any pre-existing destination rows. If the new
  `auto_key` is already held by another auto-created instance, it is not overwritten: the row's
  `auto_created` edges are removed, the destination instance takes over the row, and the old
  instance is retained (now orphaned) with a warning. If no old auto-created instance exists,
  only the destination group is ensured. Manual edges, instance names, strategies, strategy
  args and capability fields are never modified by a rename, and no auto-created edges are moved
  between service models beyond deleting the renamed row's `auto_created` edges in the cases
  above. Deleting a provider model, variant row or group first removes only its
  `auto_created=true` edges, still returns `409` while manual edges remain, and **retains** the
  auto-created service model. Deleting an auto-created service model removes its ownership; a
  later provider-model create, group create or variant create (or re-import) may recreate it
  with default values, while the one-time backfill will not resurrect it once its marker is
  set.
- **One-time startup backfill.** On startup the gateway checks the internal
  `settings.auto_service_model_backfill_v1` marker (not exposed by `/admin/settings`). When it
  is false, the gateway ensures an instance for every existing `(provider, model_id)` group,
  skipping name conflicts with a warning, then sets the marker to true. A failure only logs a
  warning and leaves the marker false so the next start retries.

**Billing and observability.** The decision call is recorded in usage detail with
`count_toward_quota = 0`: its cost is visible but it does not consume the user's quota. Usage
rows record both `provider_model_id` (the upstream that served the request) and
`service_model_id` (the downstream name). The served upstream `model_id` is reported in the
`X-AIGate-Routed-Model` response header (and `X-AIGate-Fallback-Model` when a fallback applied);
the response body echoes the downstream `name` the client asked for. Earlier builds also
returned a router identifier header; that header is gone, and usage has no `router_id` column.

### 3.12 Request Logs

Request logs record the raw client-side request/response pair for every inference
ingress. They are **off by default** (`-request-log=none`): the two routes below are
registered only when a plugin is enabled and return `404` otherwise. Only admins can
read them (they hang off the existing `/admin/` auth subtree). Each captured request
carries an `X-AIGate-Request-Id` response header equal to the log row's `id`. See
[docs/request-log.md](request-log.md) for the plugin contract, per-implementation
configuration, retention and the recipe for adding an implementation.

#### GET /admin/request-logs

Paginated request-log rows, newest first. **Rows contain metadata only** — no request or
response bodies and no headers; fetch `GET /admin/request-logs/{id}` for the full entry.
All 13 filter parameters are optional and may be combined; `0` / empty means "no filter".

| Parameter | Type | Notes |
|-----------|------|-------|
| `start` / `end` | string | Time range. `YYYY-MM-DD` (business timezone, whole day; `end` includes that day) or RFC3339 (`2026-11-25T10:30:00+08:00` / `...Z`). Both bounds are normalised to a half-open UTC interval `[start, end)`: a date `end` becomes exclusive via +1 day, an RFC3339 `end` is exclusive as given. A value containing `T` is parsed as RFC3339. `start > end` → `400 invalid time range`. |
| `api_key_id` | integer | Filter by key. The admin plane resolves the key's current `proxy_token_hash` and filters on it; an unknown key → `404 api key not found`. When given together with `api_key_hash`, `api_key_id` wins. |
| `api_key_hash` | string | Filter directly by credential sha256 hex. **After a key rotate, older rows are reachable only via this parameter**, not `api_key_id`. |
| `model` | string | Exact match on the model name parsed from the request body. |
| `path` | string | Exact match on the ingress path, e.g. `/v1/messages`. |
| `status_code` | integer | Exact HTTP status code match. |
| `stream` | bool | `true` / `false` — only streaming or non-streaming rows. |
| `min_latency_ms` / `max_latency_ms` | integer | Inclusive latency bounds (ms). `min > max` → `400 invalid latency range`. |
| `q` | string | Full text, best effort: `LIKE` in sqlite, `multi_match` in ES; no consistent scoring is promised. |
| `page` / `page_size` | integer | Defaults `1` / `50`; `page_size` capped at `500`. `(page-1)*page_size + page_size` must not exceed the shared `10000` result window, else `400 page out of range`. |

```json
{
  "logs": [
    {
      "id": "0123456789abcdef0123456789abcdef",
      "created_at": "2026-11-25T08:12:34.512Z",
      "method": "POST",
      "path": "/v1/chat/completions",
      "model": "glm-5.1",
      "api_key_hash": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
      "status_code": 200,
      "latency_ms": 512,
      "stream": false,
      "error": "",
      "truncated": false
    }
  ],
  "total": 42,
  "page": 1,
  "page_size": 50
}
```

`logs` is `[]` (never `null`) when nothing matches. Both implementations return the same
field set and the same filter/pagination semantics. `created_at` is UTC; `error` is a
status classification only when `status_code >= 400`; `truncated` marks a body cut at the
1 MiB capture limit.

Errors: `400` (invalid parameter, time/latency range, or page outside the result
window), `401` (missing/invalid token), `403` (not an admin), `404` (`api key not found`
when `api_key_id` refers to a missing key), `500` (storage error).

#### GET /admin/request-logs/{id}

Returns the full entry for one request: the list row plus `request_body`,
`response_body`, `request_headers` and `response_headers`. `request_body` is the raw
client request body as sent; `response_body` is the raw response body (the raw SSE bytes
for streaming responses). Header fields are JSON objects of whitelisted headers.
Credential headers are never stored.

Path parameter `id` — the 32-character hex request ID from `X-AIGate-Request-Id`.

```json
{
  "id": "0123456789abcdef0123456789abcdef",
  "created_at": "2026-11-25T08:12:34.512Z",
  "method": "POST",
  "path": "/v1/chat/completions",
  "model": "glm-5.1",
  "api_key_hash": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
  "status_code": 200,
  "latency_ms": 512,
  "stream": false,
  "error": "",
  "truncated": false,
  "request_body": "{\"model\":\"glm-5.1\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}",
  "response_body": "{\"id\":\"chatcmpl-1\",\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}",
  "request_headers": "{\"Content-Type\":[\"application/json\"],\"User-Agent\":[\"openai-python/1.0\"]}",
  "response_headers": "{\"Content-Type\":[\"application/json\"],\"X-AIGate-Request-Id\":[\"0123456789abcdef0123456789abcdef\"]}"
}
```

Errors: `400` (empty id), `401` (missing/invalid token), `403` (not an admin),
`404` (`request log not found`), `500` (storage error).

### 3.13 MCP servers

The admin plane registers upstream MCP servers, probes connectivity and reads tool catalogs.
Everything lives under the existing `/admin/` subtree and is always registered. The admin
plane still uses a `role=admin` `gk-…` token, unrelated to the `sk-…` key authentication of
the downstream MCP plane.

| Method | Path | Notes |
|--------|------|-------|
| GET | `/admin/mcp/servers` | List (includes disabled); optional `enabled=true|false`, `keyword` (case-insensitive substring of name/alias/prefix/description) |
| POST | `/admin/mcp/servers` | Create, 201 |
| POST | `/admin/mcp/servers/test` | Probe an unsaved form |
| GET | `/admin/mcp/servers/{id}` | Detail |
| PUT | `/admin/mcp/servers/{id}` | Partial update |
| DELETE | `/admin/mcp/servers/{id}` | Delete; also deletes the referencing key grants in one transaction |
| POST | `/admin/mcp/servers/{id}/test` | Probe a saved server |
| GET | `/admin/mcp/servers/{id}/tools` | Full tool catalog (including filtered-out tools, each marked `allowed`) |

Server object:

| Field | Type | Notes |
|-------|------|-------|
| `id` | integer | Server-assigned. |
| `name` | string | Unique name; also the `/mcp/{name}` path value. |
| `alias` | string | Optional alias; when non-empty, used as the tool-name prefix. |
| `prefix` | string | Tool-name prefix computed on write from `alias` (else `name`) and unique; not accepted as input. |
| `description` | string | Description. |
| `transport` | string | `http` (Streamable HTTP) or `sse`; defaults to `http`. |
| `url` | string | Upstream MCP server URL. |
| `auth_mode` | string | `none` (default) or `credential`; M1 supports only these two. |
| `credential_id` | integer | Required and `> 0` with `auth_mode=credential`, otherwise must be `0`. Responses return only the ID, never the credential plaintext. |
| `custom_headers` | object | JSON object of custom headers; values must be strings and `Authorization` / `x-api-key` are forbidden; empty object as `{}`. |
| `tool_allowlist` / `tool_denylist` | array | Server-level allow/deny lists; the deny list wins. An empty array disables that list. |
| `timeout_seconds` | integer | Per-RPC context timeout in seconds (default 60); no client-level timeout, so SSE long-lived connections are not cut short. |
| `enabled` | boolean | Defaults to `true`; disabled servers are absent from the registry and tool catalog. |
| `created_at` / `updated_at` | string | RFC 3339 timestamps. |

`name` and `alias` must match `^[A-Za-z0-9][A-Za-z0-9_.]{0,63}$` (no `-`, which is the
tool-name separator) and cannot be a reserved route word (`enabled` / `sse` / `toolsets`);
violations produce
`400 prefix must match ^[A-Za-z0-9][A-Za-z0-9_.]{0,63}$ (hyphen is the tool-name separator)`
or `400 prefix "<name>" is a reserved route word`. A non-string `custom_headers` value yields
`400 custom headers value for "<key>" must be a string`; a credential header yields
`400 custom headers must not set credential header "<key>"`. Duplicate name/prefix yields
`409 mcp server name or prefix already exists`. An invalid path id yields
`400 invalid mcp server id`.

Create, partial update and "probe an unsaved form" share one input object (all fields above
except `id` / `prefix` / `created_at` / `updated_at` are optional): creation fills omitted
fields from column defaults, updates change only present fields, and changing `name` / `alias`
recomputes `prefix`. Every write reloads the in-process registry and invalidates the tool
catalog cache immediately.

`GET /admin/mcp/servers` responds `200 OK`:

```json
{"mcp_servers": [ /* server objects */ ]}
```

`mcp_servers` is `[]` (never `null`) for an empty list or an empty filter result. An `enabled`
value other than `true`/`false` yields `400 enabled must be true or false`.

`POST /admin/mcp/servers/test` and `POST /admin/mcp/servers/{id}/test` connect to the upstream,
complete `initialize` and fetch `tools/list`, following the same convention as §3.1's model
connectivity probe: **always 200**, with success/failure in `ok`; only "server not found" (404),
"invalid id" (400) and credential-resolution failures (500) use the unified error envelope:

| Field | Type | Notes |
|-------|------|-------|
| `ok` | boolean | Whether the probe succeeded. |
| `latency_ms` | integer | Round-trip time in milliseconds. |
| `server_name` / `server_version` | string | Server info from the upstream `initialize` result. |
| `tool_count` | integer | Size of the full upstream tool catalog. |
| `tools_preview` | array | `[{name, description}]`, at most 10 entries; `[]` on failure. |
| `error_kind` | string | Failure classification (e.g. `timeout` / `unauthorized` / `unreachable`); `""` on success. |
| `message` | string | Failure hint; the raw upstream error chain (which may contain URLs and credential plaintext) is never echoed. |

`GET /admin/mcp/servers/{id}/tools` responds `200 OK`, including tools filtered out by the
server-level allow/deny lists:

```json
{"tools": [{"name": "echo", "description": "Echo the input", "allowed": true}]}
```

`DELETE /admin/mcp/servers/{id}` returns the usual `200 OK` `{"ok": true}`.

Deleting a credential still referenced by an MCP server makes `DELETE /admin/credentials/{id}`
return `409 credential is referenced by %d mcp server(s); detach them before deleting`
(model references use `... %d model(s) ...`; both are checked, MCP references first).

### 3.14 Guardrails

Guardrails inspect request and response text at `pre_call`, `post_call` and `logging_only`
stages. Configuration lives in three MySQL tables (`guardrails`, `guardrail_bindings`,
`guardrail_runs`); the deployment and operations runbook is
[docs/guardrail.zh-CN.md](guardrail.zh-CN.md). All routes below require the admin token
(`auth.RequireAdmin`). Writes persist first and then synchronously reload the engine snapshot
on the current instance; other instances converge within the 30 s snapshot TTL.

Four kinds are registered: `keyword` (local keywords/regex), `llm_judge` (LLM judge),
`decision_model` (decision model) and `http` (generic remote HTTP guardrail).

`keyword` rules accept `block` / `mask` / `log` / `tokenize`. `tokenize` replaces matched
spans with reversible tokens (`[[AIGATE_PII:<TYPE>:<16 hex>]]`) before forwarding and restores
them in the response; mappings live in memory or Redis (`-redis-url`), encrypted with the
master key. Scope is the virtual key plus an optional session id from `X-AIGate-Session-Id`
(header precedence) or `metadata.session_id` (stripped before forwarding). Without a master
key, or on storage errors, `tokenize` degrades to the irreversible `mask_tag`. Request and
response logs/callbacks record masked PII fragments (`ab****om`) instead of raw text.

**Guardrail object** (returned by the list, detail, create and update routes):

| Field | Type | Notes |
|-------|------|-------|
| `id` | integer | Server-assigned. |
| `name` | string | Unique, 1–128 characters. |
| `kind` | string | One of the registered kinds. |
| `enabled` | bool | Only an admin can disable a guardrail. |
| `event_hooks` | array | Non-empty subset of `pre_call`, `post_call`, `logging_only`. |
| `action` | string | Default action (`block` when omitted); `action_effective=false` means it is display-only for this kind. |
| `action_effective` | bool | `true` only for `llm_judge`, whose top-level action is the action source. |
| `failure_mode` | string | `fail_open` / `fail_closed`, explicitly stored; `keyword` is always `fail_closed`, `llm_judge` always `fail_open`. |
| `stream_mode` | string | `off` / `observe` / `buffer` (stored value). |
| `timeout_ms` | integer | 100–60000, default 5000. |
| `config` | object | Kind-specific JSON, validated with `DisallowUnknownFields`; secret values are masked on read, so **`config` from a read is not a write-back payload**. |
| `bindings` | array | Binding objects, `[]` when unbound. |
| `runtime` | object | **This instance's** runtime state: `invalid`, `last_error` (optional), `effective_stream_mode`, `downgrade_reason` (optional). Not a database field. |
| `created_at` / `updated_at` | string | RFC 3339 timestamps. |

**Binding object**: `id`, `guardrail_id`, `scope` (`site` / `model` / `key`), `target_id`
(`0` for `site`), `enabled`, `created_at`. `scope=model` refers to a **downstream service model**
(`ai_model.id` of a `down` row, i.e. a service model), so binding a guardrail to a public name does not drift when its routing
candidates change. Deleting a service model or key also deletes its bindings in the same
transaction.

**Run object** (`guardrail_runs`): `id`, `request_id`, `api_key_id`, `user_id`, `group_id`,
`model`, `guardrail_id`, `guardrail_name`, `kind`, `stage`, `action`, `latency_ms`,
`score` (nullable), `detail` (structured JSON; never contains the original text), `created_at`.

#### GET /admin/guardrails

```json
{"items": [ /* guardrail objects with bindings and runtime */ ]}
```

`items` is `[]` (never `null`). The `runtime` sub-object is per instance; in a multi-instance
deployment a downgrade seen here is not a cluster-wide fact.

#### POST /admin/guardrails

| Field | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| `name` | string | **yes** | — | Unique, 1–128 characters. |
| `kind` | string | **yes** | — | Must be a registered kind. |
| `enabled` | bool | no | `true` | |
| `event_hooks` | array | **yes** | — | Non-empty, only `pre_call` / `post_call` / `logging_only`; duplicates rejected. |
| `action` | string | no | `block` | `llm_judge` / `decision_model` only accept `block` / `log`; `keyword` / `decision_model` reject `mask`; `http` **rejects the field when present**. |
| `failure_mode` | string | no | kind default | `keyword` only `fail_closed`; `decision_model` / `http` accept `fail_open` / `fail_closed`; `llm_judge` **rejects the field when present** (always fail-open). |
| `stream_mode` | string | no | `observe` | `off` / `observe` / `buffer`. |
| `timeout_ms` | integer | no | `5000` | 100–60000; a kind-specific `config.timeout` takes precedence. |
| `config` | object | **yes** | — | Validated by the kind; unknown keys are rejected. `http` also rejects a `url` pointing at `/v1/*` and an unknown `credential_id`. |
| `bindings` | array | no | — | Whole-set binding replacement; each item is `{scope, target_id, enabled}`. |

```bash
curl -X POST http://127.0.0.1:8080/admin/guardrails \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"name": "prompt-injection-filter", "kind": "keyword",
       "event_hooks": ["pre_call"], "failure_mode": "fail_closed",
       "config": {"words": [{"value": "ignore previous instructions", "action": "block"}]},
       "bindings": [{"scope": "site", "target_id": 0, "enabled": true}]}'
```

Response `201 Created` — a guardrail object. Statuses: `400` (invalid JSON, unknown field,
validation failure, duplicate name, bad binding), `401`, `403`, `500` (storage error or
`guardrail_reload_failed`).

#### GET /admin/guardrails/{id}

Response `200 OK` — one guardrail object with its full (masked) config and bindings.
`400` (invalid path id), `401`, `403`, `404` (`guardrail not found`), `500`.

#### PUT /admin/guardrails/{id}

Partial update; any field of the create body may appear. Pointer fields distinguish "absent"
from an explicit zero value, so `enabled: false`, `config: {}` and `bindings: []` are honoured.
`bindings`, when present, replaces the whole set; if the guardrail row was saved but the binding
replacement failed, the response is `400`/`500` with a `guardrail saved, but bindings were not
replaced: …` message. Response `200 OK` — the updated guardrail object.

**Do not PUT back the `config` from a `GET`**: secret-like values are masked on read (e.g.
`header_secrets.Authorization: "api_key"` becomes `"ap***ey"`), and writing a mask back would
replace the real credential key and break the guardrail at runtime (`has no usable header secret`,
503 under `fail_closed`). Such a `config` is rejected with `400`; either re-send the original
secret keys or omit `config` to keep the stored value (the same applies to `POST`).

#### DELETE /admin/guardrails/{id}

Deletes the guardrail and its bindings; returns `200 OK` `{"ok": true}`.
`400`/`401`/`403`/`404`/`500` as above.

#### GET /admin/guardrails/kinds

```json
{"items": [{"name": "keyword", "actions": ["allow", "flag", "mask", "block"],
            "supports_mask": true,
            "events": ["pre_call", "post_call", "logging_only"],
            "failure_modes": ["fail_closed"], "default_failure_mode": "fail_closed",
            "buffer_ok": false}]}
```

One item per registered kind (sorted): supported `actions`, `supports_mask`, supported `events`,
allowed `failure_modes`, `default_failure_mode` and whether the kind may run with
`stream_mode=buffer` (`buffer_ok`).

#### GET /admin/guardrails/presets

```json
{"items": [{"name": "us_ssn", "category": "PII", "description": "…",
            "embedded": true, "contextual": false, "default_action": "block"}]}
```

The embedded preset pattern library; `embedded` marks an in-gateway implementation,
`contextual` a pattern with a nearby-keyword constraint, and `default_action` a preset's
built-in action (9 presets carry one).

#### GET /admin/guardrails/templates

```json
{"items": [ /* template summaries: id, title, description, complexity, tags,
              definition count, parameters, availability */ ]}
```

Lists the 16 embedded policy templates. The optional `lang` query parameter selects the language
of the card display fields (`title`, `description`, `complexity`, `tags`, and parameter
`label`/`placeholder`): `zh-CN` serves Chinese from the embedded Chinese overlay; any other value
(including `en`, absent, or unknown) serves English. Missing translations fall back to English.
Statuses: `401`, `403`, `503` (embedded template data could not be loaded).

#### POST /admin/guardrails/templates/{id}/instantiate

Instantiates one template in a single transaction. Body (all fields optional):
`parameters` (string map), `model_id` (chat model used by `llm_enrichment`), `name_prefix`.

```json
{"created": [ /* names of the created guardrails */ ],
 "skipped": [{"name": "…", "reason": "name already exists"}],
 "note": "created guardrails are disabled and unbound; review and enable them individually; …"}
```

Created guardrails are **always `enabled=false` and unbound**. `llm_enrichment` templates make
two real upstream calls and abort the whole instantiation (rolled back) on failure.
Statuses: `400` (invalid body / parameter), `401`, `403`, `404` (unknown template),
`500`, `502` (`llm_enrichment` failure), `503` (dependency unavailable).

#### GET /admin/guardrails/{id}/bindings

```json
{"bindings": [ /* binding objects */ ]}
```

`400` (invalid path id), `401`, `403`, `404` (`guardrail not found`), `500`.

#### PUT /admin/guardrails/{id}/bindings

Whole-set replacement; `bindings` is required and may be `[]` to unbind everything.
`scope` ∈ `site|model|key`; `scope=site` requires `target_id=0`, `model` (`ai_model.id` of a `down` row) /
`key` (`api_keys.id`) must reference an existing target; `(scope, target_id)` must not repeat. Response `200 OK` —
`{"bindings": [...]}` with the stored rows.

#### POST /admin/guardrails/{id}/test

```json
{"texts": ["用户提示词"], "metadata": {"model": "gpt-4o", "stage": "pre_call"}}
```

`texts` is required and non-empty; `metadata` may carry `model`, `stage` (default `pre_call`),
`route`, `input_type`, `request_id`, `stream`. The test uses the guardrail's **current**
configuration even when `enabled=false`, is not restricted by `event_hooks`, does **not**
write `guardrail_runs` and does **not** send webhooks — but `llm_judge`, `decision_model` and
`http` guardrails **make real upstream calls and consume them**.

```json
{"action": "block",
 "results": [{"guardrail_name": "pii", "kind": "keyword", "action": "block",
              "event": "pre_call", "reason": "…", "categories": ["secret"],
              "score": null, "latency_ms": 2}],
 "note": "test is not restricted by event_hooks; …"}
```

Statuses: `400` (invalid body, unknown guardrail or invalid config), `401`, `403`,
`429` (per-admin rate limit: 20 calls per minute), `500`,
`503` (guardrail unavailable / engine not assembled).

#### GET /admin/guardrail-runs

Paginated run records, newest first. Optional query parameters: `request_id`, `guardrail_id`,
`action`, `start` / `end` (`YYYY-MM-DD` or RFC3339, normalised to the half-open UTC interval
`[start, end)`), `page` (default `1`), `page_size` (default `50`, cap `500`).

```json
{"runs": [ /* run objects; detail is structured JSON, never the original text */ ],
 "total": 42, "page": 1, "page_size": 50}
```

Statuses: `400` (invalid filter), `401`, `403`, `500`.

#### GET /admin/guardrail-runs/{id}

Response `200 OK` — one run object including `detail`. `400` (invalid path id), `401`, `403`,
`404` (`guardrail run not found`), `500`.

**Data-plane contract.** Guardrails add three incremental response headers:
`X-AIGate-Request-Id` (32 hex, shared with `guardrail_runs.request_id` and the request log),
`X-AIGate-Guardrails` (comma-separated names of guardrails executed in `pre_call`, by ID) and
`X-AIGate-Guardrail-Outcome` (`allow` / `flag` / `mask` / `block` / `error`, when the decision
is known). Errors use the standard `{"error": {...}}` envelope with `type` set to
`guardrail_violation` (`400` on a `block`), `guardrail_unavailable` (`503` under
`fail_closed`) or `unknown_guardrail` (`400`); a failed admin-plane snapshot reload uses
`guardrail_reload_failed` (`500`). The error detail may add `guardrail_name`,
`guardrail_kind`, `stage` and `categories`. Request `metadata.guardrails` may **name**
guardrails to enable but has no key to disable them; the key is stripped before forwarding.

## 4. User plane

Prefix `/api/user/*`. Any enabled user token (`user` or `admin`) may authenticate. A `user`-role token is forced to act on its own data (its `user_id` is ignored); an `admin`-role token may target another user with `?user_id=`.

### 4.1 GET /api/user/me

Returns the caller's identity, including the group name (empty when ungrouped or when the group has been deleted).

```json
{"id": 2, "username": "alice", "role": "user", "group_id": 1, "group_name": "team-a"}
```

### 4.2 GET /api/user/quota

Per-rule view of the target user's effective quota rules (resolved through the group policy → global default chain).

| Field | Type | Notes |
|-------|------|-------|
| `user_id` | integer | The resolved target user. |
| `usages[]` | array | One entry per effective rule. |
| `usages[].rule_index` | integer | Rule index within the resolved set. |
| `usages[].mode` | string | `day`, `month`, `year`, or `custom`. |
| `usages[].limit` | integer | `-1` means the window is computed but usage is unlimited. With `unit=cost` it is a whole-unit amount of the settlement currency (capped at `9,223,372,036`, see §3.10). |
| `usages[].unit` | string | `token` or `cost`. Always a literal, so a rule written without `unit` reports `token`. |
| `usages[].used` | string | Usage in the current window as a decimal string (both token and cost rules): tokens when `unit=token`, settlement-currency **nanos** when `unit=cost` (1 unit = `1e9` nanos). |
| `usages[].active` | bool | Whether the rule currently applies. |
| `usages[].period_start` / `period_end` | integer \| null | Window bounds as Unix seconds; `null` end means open-ended. |

```json
{
  "user_id": 2,
  "usages": [
    {"rule_index": 0, "mode": "day", "limit": 1000000, "unit": "token", "used": "25310",
     "active": true, "period_start": 1758038400, "period_end": 1758124800}
  ]
}
```

### 4.3 Usage queries

`GET /api/user/usage/summary`, `GET /api/user/usage/logs`, and `GET /api/user/usage/by-model` mirror the admin endpoints but are row-level isolated: a `user`-role token always sees its own usage regardless of any `user_id` filter.

| Endpoint | Notes |
|----------|-------|
| `GET /api/user/usage/summary` | Same parameters and response as `/admin/usage/summary` (`group_by`, `start`/`end`, id filters). |
| `GET /api/user/usage/logs` | Same as `/admin/usage/logs`, with `page` / `page_size` pagination (newest first). |
| `GET /api/user/usage/by-model` | Same as `summary` but always grouped by `model`; a `group_by` parameter is ignored. |

### 4.4 Self-service keys

`/api/user/keys` lets a user mint and manage their own data-plane keys. Three guardrails apply:

- **Count limit** — `settings.user_key_limit` (default `5`; `0` = unlimited). Exceeding it returns `400 key limit reached (limit N)`.
- **Model scope** — a new or updated key may only bind downstream service models that already appear in **any** of the user's existing keys. Binding a service model outside that set returns `400 model not available for this user`; if the user has no bindable models at all, it returns `400 no available models, please contact an administrator`.
  A wildcard binding (`service_model_id: 0`) does not widen that scope: a user whose only key is a wildcard key still has no bindable models.
- **MCP grant scope** — `mcp_servers` (§3.3) is readable on the user plane; on create or update it may only select servers and tools already granted to the user's existing keys (a per-user union, not a site-wide one). Exceeding it returns `403 mcp server not available for this user` or `403 mcp tool not available for this user`. The whole request is validated before any write.

Isolation: a key that is missing **or** owned by someone else returns `404 key not found`, so ids cannot be probed.

Methods: `POST /api/user/keys`, `GET /api/user/keys`, `GET /api/user/keys/{id}`, `PUT /api/user/keys/{id}`, `DELETE /api/user/keys/{id}`, `POST /api/user/keys/{id}/rotate`.

The key object is the same shape as the admin key object (§3.3). `token` is returned only by create and rotate.

#### POST /api/user/keys

| Field | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| `name` | string | no | `""` | |
| `max_tokens` | integer | no | `0` | `<= 0` means no cap. |
| `bindings` | array | no | none | `[{service_model_id}]`; every entry must be within the user's scope (a downstream service model already bound by one of the user's existing keys). The wildcard `service_model_id: 0` is not accepted here: `403 model not available for this user`. |
| `mcp_servers` | array | no | none | `[{server_id, allowed_tools}]`; must stay within the union of the user's existing grants. Empty `allowed_tools` means "all tools of this server" but cannot widen a narrowed tool ceiling. |

`token_quota_rules` is **read-only** on the user plane: the field is returned by the key APIs but attempts to set it are ignored (only administrators can configure key-level quotas).

```bash
curl -X POST http://127.0.0.1:8080/api/user/keys \
  -H "Authorization: Bearer <USER_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"name": "my-key", "max_tokens": 4096,
       "bindings": [{"service_model_id": 1}]}'
```

Response `201 Created` — the key object with a one-time `token`.

| Status | Condition |
|--------|-----------|
| 201 | Created. |
| 400 | Invalid JSON; key limit reached; a model outside the allowed scope; no available models; an invalid binding set. |
| 403 | `mcp_servers` outside the user-level grant union; `bindings` containing `service_model_id: 0` (`model not available for this user`). |
| 404 | The target user does not exist. |

#### GET /api/user/keys

```json
{"keys": [ /* key objects, without token */ ]}
```

#### GET /api/user/keys/{id}

Response `200 OK` — a single key object (no `token`). `404 key not found` when absent or not owned.

#### PUT /api/user/keys/{id}

Partial update.

| Field | Type | Notes |
|-------|------|-------|
| `name` | string | |
| `max_tokens` | integer | |
| `enabled` | bool | |
| `bindings` | array | When present, replaces all bindings; re-validated against the model scope. The wildcard `service_model_id: 0` is not accepted (`403 model not available for this user`). |
| `mcp_servers` | array | When present, replaces all MCP server grants; re-validated against the user-level union; `[]` clears them. |

#### DELETE /api/user/keys/{id}

Response `200 OK`:

```json
{"ok": true}
```

#### POST /api/user/keys/{id}/rotate

Issues a new `sk-` credential and invalidates the old one immediately. Response `200 OK` — the key object with a fresh one-time `token`.

#### GET /api/user/keys/{id}/usage

Per-day usage trend of a single key (the same daily aggregation as `/api/user/usage/summary`). `user`-role tokens may only query their own keys (anything else is `404 key not found`); an `admin` token may query any key with `?user_id=`.

| Parameter | Type | Notes |
|-----------|------|-------|
| `start` / `end` | string | `YYYY-MM-DD` (business timezone, inclusive). When both are omitted the range defaults to the **last 30 days**. |

```json
{
  "key_id": 3,
  "group_by": "date",
  "start": "2026-09-03",
  "end": "2026-10-02",
  "rows": [
    {"date": "2026-10-02T00:00:00Z", "prompt_tokens": 120, "completion_tokens": 40,
     "total_tokens": 160, "prompt_cache_read_tokens": 0, "prompt_cache_write_tokens": 0,
     "request_count": 1}
  ]
}
```

## 5. MCP plane

The MCP plane aggregates registered upstream MCP servers into a downstream MCP endpoint with
authentication, per-key authorisation and tool-call auditing. Its routes are always registered;
with no upstream servers registered the server list is simply empty. The three tables and the
retention period are covered in [docs/deploy.md](deploy.md); capabilities,
client setup examples and authorisation semantics are in [docs/mcp.md](mcp.md).

| Method | Path | Notes |
|--------|------|-------|
| POST | `/mcp` | Aggregate endpoint, Streamable HTTP JSON-RPC |
| GET | `/mcp` | SSE stream of the aggregate endpoint |
| DELETE | `/mcp` | End the session |
| GET | `/mcp/enabled` | Switch probe, no authentication, returns only `{"enabled": true}` |
| POST | `/mcp/{name}` | Single-server endpoint (Streamable HTTP JSON-RPC) |
| GET | `/mcp/{name}` | SSE stream of the single-server endpoint |
| DELETE | `/mcp/{name}` | End the session |
| GET | `/mcp/sse` | Legacy SSE: open the stream |
| POST | `/mcp/sse` | Legacy SSE: message return (with `?sessionid=`) |

Static routes win over `/mcp/{name}`: `/mcp/enabled` and `/mcp/sse` reach their own handlers;
`/mcp/a/b` is 404. `GET /mcp/enabled` returns only a boolean, never a catalog or grant info.
`/mcp/sse/messages` is **not registered**: the legacy SSE `endpoint` event supplies the return
URL with `?sessionid=`, and clients POST to that URL.

### Authentication and authorisation

- Every MCP HTTP request (including GET/POST/DELETE carrying a session id) is authenticated
  again. `x-api-key` takes precedence over `Authorization: Bearer`; both carry a data-plane
  `sk-…` key. A missing token yields `401 missing API key`; an unknown, disabled or expired key
  yields `401 invalid API key` (indistinguishable), and an expired key also emits one
  `key.expired` event.
- The accessible server set comes from `api_key_mcp_servers`; disabled or deleted servers are
  absent from the registry and are never invented. The aggregate endpoint can **narrow** the set
  with `?servers=a,b` or `x-mcp-servers: a,b` (query parameter first), never widen it;
  this narrowing is re-evaluated on every `sk-`-authenticated Streamable HTTP request
  (including GET/DELETE with a session id). Legacy `/mcp/sse` is the exception: the server set
  is fixed when the GET stream opens and intersected with current grants per request; SSE POST
  does not accept these parameters. Narrowing does not apply to `/mcp/{name}`;
  `/mcp/{name}` requires the name to be granted, otherwise
  `403 MCP server is not available to this key`.
- Per-key `allowed_tools` narrows the tool set further: `[]` means all tools of that server.
  Server-level `tool_denylist` wins over `tool_allowlist`; both apply to every key and cannot be
  bypassed by key grants.
- Sessions are bound to the key that opened them: POSTing to someone else's legacy SSE
  `sessionid` returns `401`, and reusing someone else's `Mcp-Session-Id` on Streamable HTTP
  returns `403 session does not belong to this key`. Neither may reuse another key's tool scope.

Tool names are `{prefix}-{tool}`, with `prefix` taken from the server's `alias` (else `name`);
the catalog is cached for 60 seconds by default (shorter with an upstream TTL hint) and invalidated after admin writes. `tools/list` shows only
the tools visible to that key; `tools/call` with an ungranted tool name returns JSON-RPC
`-32602`, while upstream unavailability, timeouts and disabled credentials return `-32603`
(without falling back to another credential). Catalogs beyond 2000 tools are truncated and
marked in `_meta["aigate/truncated"]`.

Every request gets a 32-character hex `X-AIGate-Request-Id` response header that matches
`mcp_tool_calls.request_id`. The audit table stores metadata only (session id, key/user/group
ids, server, tool name, request/response byte counts, `is_error`, `error_kind`, `latency_ms`) —
**no tool call bodies and no credential plaintext**. `error_kind` is a closed enum: `""`,
`upstream_timeout`, `upstream_unreachable`, `upstream_error`, `invalid_arguments`,
`tool_not_found`, `forbidden`. Writes are asynchronous; a full queue drops and counts rows rather
than blocking MCP requests. Retention is controlled by `-mcp-call-retention-days` (default 30,
`0` = keep forever).

## 6. Health check

### GET /healthz

No authentication.

Response `200 OK`:

```json
{"status": "ok"}
```

## 7. Build info

### GET /version

No authentication. Returns the build and startup identity of the running binary, so an
operator can confirm which code and commit a deployment actually serves. It carries no
configuration, dependency or endpoint information.

Response `200 OK`:

```json
{
  "version": "v0.1.0",
  "commit": "b5744933e2f316b6d50f780ed7f7c7fb1cb87dcc",
  "build_time": "2026-11-23T03:49:23Z",
  "dirty": true,
  "go_version": "go1.27.5",
  "started_at": "2026-11-23T05:56:29Z"
}
```

| Field | Meaning |
|-------|---------|
| `version` | Build-time string: the injected value (`-ldflags`), falling back to the compiled-in default. `make build` injects `git describe --tags --always --dirty` (e.g. `v0.1.0-59-g6d75021-dirty`), so it is **not** strict SemVer — do not parse it as one. |
| `commit` | Full git commit; injected value first, otherwise the Go toolchain's VCS stamp. `unknown` when neither is available. |
| `build_time` | RFC3339 UTC build (commit) time; `unknown` when unavailable. |
| `dirty` | `true` when the tree had uncommitted changes at build time, i.e. the binary matches no commit exactly. Only meaningful for builds made directly from a working tree: Docker and CI builds copy a clean tree, so it is always `false` there. |
| `go_version` | Go toolchain that compiled the binary. |
| `started_at` | RFC3339 UTC process start time; `unknown` if the process did not record it. |

## 8. Appendix

### Status code summary

| Status | Where | Meaning |
|--------|-------|---------|
| 200 | all planes | Success; `DELETE` returns `{"ok": true}`. |
| 201 | admin writes (models, credentials, keys, users, groups, webhooks, MCP servers); user-plane key creation | Resource created. |
| 400 | all planes | Malformed body, invalid path id, or a field/business validation failure. |
| 401 | all planes | Credential missing, malformed, unknown, or disabled. |
| 403 | admin / user / MCP planes | Admin: valid credential but not `admin` role; user plane: `mcp_servers` outside the user-level grant union; MCP plane: server not granted or session belongs to another key. |
| 404 | admin / user planes | Target resource does not exist (or is not owned). |
| 409 | admin plane | Credential is still referenced by a model or MCP server and cannot be deleted; duplicate MCP server name/prefix; a price or currency rate already exists at that `effective_at`. |
| 429 / 403 | data plane | Quota exceeded; the exact status is `-quota-exceeded-status` (default `429`) and a `Retry-After` header is set. The body carries `unit` (`token` / `cost`) and, for cost rules, `currency` (§3.10). |
| 429 | data plane | Rate limit exceeded (three ingresses only); **always** `429` regardless of `-quota-exceeded-status`, with `Retry-After` in seconds (≥ 1). OpenAI-style body on chat/responses, Anthropic `rate_limit_error` on `/v1/messages` (§2 "429 rate limiting"). |
| 500 | all planes | Internal error. |
| 503 | data plane / guardrail admin test | A `fail_closed` guardrail failed (`guardrail_unavailable`), or the guardrail engine is unavailable. |
| 502 | data plane | Upstream connection failure or an untranslatable upstream response. |

### Authentication failures: 401 vs 403

| Condition | Status | `message` |
|-----------|--------|-----------|
| Header missing, not `Bearer …`, or token unknown | 401 | `missing or invalid bearer token` |
| Token valid but the user is disabled | 401 | `user is disabled` |
| Token valid, user enabled, role not permitted | 403 | `insufficient role` |

On the data plane, an absent credential yields `401 missing API key`; an unknown key and a disabled key are indistinguishable and both yield `401 invalid API key`. On `/v1/messages`, the same conditions yield `401` with `error.type = authentication_error`.

The MCP plane uses the same `401 missing API key` / `401 invalid API key` and adds
`403 MCP server is not available to this key` and `403 session does not belong to this key`;
user-plane self-grants outside the MCP scope return `403 mcp server not available for this user`
/ `403 mcp tool not available for this user`. Tool errors inside an MCP session use JSON-RPC
error codes (`-32602` / `-32603`), not HTTP statuses.

### Webhook event delivery

**Envelope.** Each delivery `POST`s a JSON body to the subscription URL:

```json
{
  "id": "11",
  "type": "quota.exceeded",
  "created_at": "2026-09-01T16:00:00Z",
  "data": { }
}
```

`id` is the delivery ID (also the row id in `/admin/webhooks/{id}/deliveries`); `created_at` is UTC.

**Headers.**

| Header | Value |
|--------|-------|
| `Content-Type` | `application/json` |
| `X-Gateway-Event` | Event type (e.g. `request.completed`) |
| `X-Gateway-Delivery` | Delivery ID |
| `X-Gateway-Signature` | `sha256=<hex(hmac-sha256(secret, raw_body))>` |

Verify the signature by computing HMAC-SHA256 over the **raw request body** with the subscription secret, hex-encoding it, and comparing it to the value after `sha256=`.

**Delivery semantics.**

- Delivery is asynchronous and serialised by a single consumer; it never blocks the data plane.
- Each attempt has a **10-second timeout**. The delivery is retried on a non-2xx response or a network error.
- **At most 3 attempts**; before the 2nd and 3rd attempts the dispatcher waits **1s** and **5s** respectively.
- The delivery record is updated on every attempt (`attempts`, `last_status`, `last_error`) and ends in a terminal `success` or `failed`.
- The event queue (`-webhook-buffer`, default `256`) is bounded: when it is full, new events are dropped and counted (`webhook_dropped`) rather than blocking.
- Retries reuse the same delivery ID, so a receiver may see the same event more than once. Treat delivery as **at-least-once** and deduplicate by `X-Gateway-Delivery`. After the final attempt fails, the event is not re-sent.

**Event types and `data` fields.**

| `type` | Emitted when | `data` fields |
|--------|--------------|---------------|
| `request.completed` | A data-plane forward (including streaming) finishes. | `api_key_id`, `user_id`, `group_id`, `model`, `provider`, `status_code`, `latency_ms`, `usage` (`prompt_tokens`, `completion_tokens`, `total_tokens`, `prompt_cache_read_tokens`, `prompt_cache_write_tokens`) |
| `quota.exceeded` | A request is rejected by a quota check. | `api_key_id`, `user_id`, `group_id`, `model`, `kind` (`global` / `model` / `user` / `key`), `limit`, `used` (for `unit=cost` rules this is the platform-settlement-currency amount in **nanos**; for token rules it is the token count; `limit` is the configured rule value) |
| `key.disabled` | An admin disables or deletes a key. | `key_id`, `name`, `user_id`, `reason` (`disabled` / `deleted`) |
| `key.expired` | A key is used after its `expires_at` (emitted once per validity window, on the first rejection). | `key_id`, `name`, `user_id` |
| `guardrail.blocked` | A `pre_call` or `post_call` guardrail rejects content. | `request_id`, `guardrail`, `kind`, `stage`, `model`, `categories` |
| `guardrail.flagged` | A guardrail matches but only records the hit (`log` / `flag`). | `request_id`, `guardrail`, `kind`, `stage`, `model`, `categories` |
| `guardrail.error` | A guardrail fails (including `fail_closed` unavailability). | `request_id`, `guardrail`, `kind`, `stage`, `model`, `categories`, `error_type` |

Only enabled subscriptions whose `event_types` is empty or contains the event type receive it.

### Secret encryption

The gateway can encrypt secret columns at rest with AES-256-GCM:

| Topic | Detail |
|-------|--------|
| Covered columns | `credentials.secrets_json`, `webhooks.secret`. Model rows carry no key of their own; upstream keys live only in the credential vault. |
| Ciphertext format | `enc:v1:` + base64(nonce ‖ ciphertext); a value with the prefix is treated as ciphertext, anything else as plaintext. |
| Master key | 64 hex characters or base64 decoding to 32 bytes (`-master-key` / `AIGATE_MASTER_KEY`). |
| Not configured | Values are stored in plaintext and a warning is logged at startup; reads still work. |
| Configured | New/updated values are encrypted; existing plaintext rows are left as-is until migrated. |
| Migration | `-migrate-encrypt` encrypts existing plaintext rows in place and exits, printing `migrated`/`skipped`/`failed`; it is idempotent and requires a master key. |

See [docs/deploy.md](deploy.md) for the full runbook, including the warning to back up the master key (a lost key makes every encrypted value unreadable).

### Operational notes

| Topic | Detail |
|-------|--------|
| Request log / callback capture | Request/response capture (request log and callback middleware) covers `/v1/chat/completions`, `/v1/messages`, `/v1/responses`, `/v1/decisions`, `/v1/systemone`; `/v1/embeddings` is **not** captured in this release. |
| Upstream URL joining | See "Upstream URL joining" below. Trailing slashes on `url` are trimmed. |
| SSRF policy | Outbound requests (upstreams and webhook receivers) always run through URL, dial and redirect validation. Private/loopback targets are **allowed by default**; start with `-allow-private-upstreams=false` (or `AIGATE_ALLOW_PRIVATE_UPSTREAMS=false`) for strict mode. The permanently denied set (cloud metadata, link-local, unspecified, multicast, TEST-NET) is blocked in every configuration. |
| Body size | 200 MiB per request on the data plane by default (`-max-request-body-mb`), 1 MiB on the admin/user planes; larger bodies are rejected (`413` on the data plane, `400` on the admin/user planes) — never truncated. |
| Business timezone | Affects quota windows and usage/date bookkeeping only; it does not change API responses. |
| Usage write path | Usage is written asynchronously; under extreme load a small number of entries can be dropped and the gateway is not the billing source of truth. |
| Delivery retention | `webhook_deliveries` rows are kept indefinitely — there is no TTL, pruning, or table cap. |

#### Upstream URL joining

`ai_model.protocol_type` (the protocol value of an `up` row; the request field behind it is
`model_type`) has several values, and their `url` semantics **differ from each
other** — check them one by one when configuring a model:

| `protocol_type` | `url` should be | The gateway actually requests |
|--------------|-----------------|-------------------------------|
| `openai-completions` | `<host>/v1` | `<url>/chat/completions` |
| `openai-responses` | `<host>/v1` | `<url>/responses` |
| `anthropic-messages` | `<host>` (**without** `/v1`) | `<url>/v1/messages` |
| `openai-decisions` | `<host>/v1` | `<url>/decisions` |
| `systemone` | `<host>/v1` | `<url>/systemone` |
| `gemini-generate-content` | `https://generativelanguage.googleapis.com/v1beta` | `<url>/models/{model}:generateContent` (streaming: `<url>/models/{model}:streamGenerateContent?alt=sse`) |
| `openai-embeddings` | `<host>/v1` | `<url>/embeddings` |

Trailing slashes on `url` are trimmed. Hence `https://api.openai.com/v1` with `openai-responses`
becomes `https://api.openai.com/v1/responses`, while the same `url` with `anthropic-messages`
becomes `https://api.openai.com/v1/v1/messages` (wrong).

An empty or unknown `protocol_type` is treated as `openai-completions` (for compatibility with
historical data); set it explicitly when creating a model.

#### Gemini upstream (`gemini-generate-content`) limits

- **Single candidate only**: `n > 1` returns 400.
- **Images**: `image_url` must be an `https://` URL with a file extension
  (`.png`/`.jpg`/`.jpeg`/`.webp`/`.gif`/`.heic`/`.heif`) or a base64 data URI. The gateway
  never downloads the image; an `https` URL is fetched by Google. A missing extension or
  an `http://` URL returns 400.
- **Thought signature**: multi-turn tool calling on Gemini 3.x / 2.5 depends on
  `thoughtSignature`. The gateway encodes it into the returned `tool_calls[].id`
  (as `call_xxx_ts_<signature>`); clients must echo that `id` back unchanged. Through the
  `/v1/responses` ingress the signature degrades to Gemini's skip sentinel, because that
  ingress does not carry reasoning items.
- **Not supported**: audio, video and PDF input; Google-side tools (`googleSearch`,
  `codeExecution`); Vertex AI endpoints; explicit `cachedContents` management.

#### Responses stateful options and retention

| Topic | Detail |
|-------|--------|
| Storage switch | `-allow-response-storage` (`AIGATE_ALLOW_RESPONSE_STORAGE`, default `true`). Once `false`, every request is treated as `store:false` and `store:true` / `previous_response_id` / `conversation` / `background` all return `400`. |
| Retention | `-response-retention-days` (`AIGATE_RESPONSE_RETENTION_DAYS`, default `7`): days to retain `response_states` rows; `0` = keep forever; must be between `0` and `36500`. The gateway prunes once at startup and then hourly. |
| Background timeout | `-response-background-timeout` (`AIGATE_RESPONSE_BACKGROUND_TIMEOUT`, default `30m`): total run time of a `background:true` job; must be positive. |
| What is stored | Each row keeps the rewritten cumulative `items` snapshot (excluding `instructions`) and the response body. **Conversation content is user data** — configure the switch and retention to match your compliance requirements. |
| Expiry | Once a row is pruned its ID can no longer be used as `previous_response_id` (`404`); a `conversation` whose newest row it was falls back to the previous row. |

### Request log configuration

Request logging is a pluggable capability, **off by default**. The core only carries the
three "how to hand config to the plugin" settings below; the JSON content belongs to the
implementation (see [docs/request-log.md](request-log.md)).

| Flag | Environment variable | Default | Notes |
|------|----------------------|---------|-------|
| `-request-log` | `AIGATE_REQUEST_LOG` | `none` | Implementation name: `none` / `sqlite` / `es`. Unknown names are rejected at startup. |
| `-request-log-config` | `AIGATE_REQUEST_LOG_CONFIG` | (empty) | Inline JSON object passed verbatim to the implementation; a non-empty value must be a valid JSON object. |
| `-request-log-config-file` | `AIGATE_REQUEST_LOG_CONFIG_FILE` | (empty) | Path to a JSON config file; takes precedence over `-request-log-config`. Use it for ES credentials so they stay out of argv. |

The core storage schema is unchanged — **no SQL migration is needed**.
