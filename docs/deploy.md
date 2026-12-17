# Deployment

[English](deploy.md) | [简体中文](deploy.zh-CN.md)

This document covers how to run Tencent Cloud AIGate, the full configuration
reference, secret encryption, the Docker image, the upstream SSRF policy, and
day-to-day operations. For a project overview see the [README](../README.md).

The gateway is a single binary with an embedded `/ui/` console. It needs a database
(SQLite for local use, MySQL for production) and network access to the upstream
model endpoints it forwards to (and, if webhooks are configured, to the
receivers it delivers to).

## Local: SQLite

SQLite is intended for local development and evaluation. It is single-writer
and cannot be deployed as multiple replicas.

```bash
make run
```

`make run` builds `bin/aigate` and starts it with a SQLite file:

```bash
bin/aigate -db-type sqlite -db-dsn aigate.db -init-admin-token dev-admin-token
```

On SQLite the gateway creates its tables automatically at startup, so there is
no schema step. `make build` produces the binary on its own, and `make test`
runs the unit tests. Run `bin/aigate -version` to print the version, commit, build
time and Go version, without touching the database.

## Production: MySQL

Use MySQL for anything beyond local evaluation. Schema management is explicit:
the gateway does **not** auto-migrate MySQL, so import `sql/init.sql` first.

```bash
# 1) Create the database.
mysql -h 127.0.0.1 -P 3306 -u root \
  -e "CREATE DATABASE aigate DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;"

# 2) Import the schema.
mysql -h 127.0.0.1 -P 3306 -u root aigate < sql/init.sql
```

`sql/init.sql` creates every table (25 tables: `users`, `ai_model`,
`api_keys`, `llm_usage_logs`, `daily_usage_summaries`, `user_groups`,
`settings`, `credentials`, `webhooks`, `webhook_deliveries`, `response_states`,
`ai_model_prices`, `ai_model_price_rates`, `ai_model_price_corrections`,
`billing_calendar`, `currency_rates`, `ai_model_targets`,
`api_key_service_models`, `api_key_model_rate_limits`, `mcp_servers`,
`api_key_mcp_servers`, `mcp_tool_calls`, `guardrails`, `guardrail_bindings`,
`guardrail_runs`) and seeds the
singleton `settings` row used for global defaults.
`ai_model` holds both kinds of model row, distinguished by `model_type` (`up`
for upstream deployments, `down` for public downstream names); the protocol
column is `protocol_type` (empty on `down` rows). `ai_model_targets` holds the
routing edges (`router_id` = `down` row, `upstream_id` = `up` or `down` row) and
`api_key_service_models` key visibility (column `model_id`);
`api_key_model_rate_limits` holds the
per-key, per-downstream-model rate limits; `ai_model_price_rates` holds extension
rate rows and `ai_model_price_corrections` the price-correction audit. The three
`mcp_*` tables are the MCP gateway's server registry, per-key grants and tool-call
audit (see [docs/mcp.md](mcp.md)); the three `guardrail*` tables are the guardrail
engine's configuration, bindings and run audit (see [docs/guardrail.zh-CN.md](guardrail.zh-CN.md)).

Then start the gateway against the DSN. The DSN follows the
`go-sql-driver/mysql` format and must keep `parseTime=True`:

```bash
bin/aigate \
  -db-type mysql \
  -db-dsn 'user:password@tcp(127.0.0.1:3306)/aigate?charset=utf8mb4&parseTime=True&loc=Local' \
  -timezone Asia/Shanghai \
  -init-admin-token '<bootstrap-admin-token>' \
  -master-key '<64-hex-or-base64-key>'
```

The DSN is `user:password@tcp(host:port)/database?params`. Keep `parseTime=True`
so timestamp columns scan correctly, and set `charset=utf8mb4`.

Schema changes must be kept in sync between the GORM models and `sql/init.sql`
(the single source of truth for a fresh install): edit `sql/init.sql` directly.
**0.4.0 does not support in-place upgrades from 0.3.x or older** (0.3.0 did not either): back up any
existing MySQL instance (0.3.x or older), re-initialize it from the new
`sql/init.sql`, and recreate the application data (models, routing, keys, etc.);
the old schema cannot derive the new pricing tables or nano columns in place.
SQLite dev databases are rebuilt by AutoMigrate on startup (delete the old file).
0.4.0 is fresh-install only from 0.2.x/0.3.x: the incremental scripts shipped up to
0.4.0 (including `sql/20261216-rate-limit.sql`, which applies to pre-0.3.0 instances
only) must not be run against a 0.3.0 or 0.4.0 schema. The one script for the
auto-service-model release that **does** apply to a MySQL instance on the 0.4.0
schema is `sql/20261216-auto-service-model.sql` (see "Auto service model schema
upgrade" below); fresh installs from the updated `sql/init.sql` already include its
columns.

## Configuration reference

Every option is available as both a command-line flag and a `AIGATE_*`
environment variable. Precedence is: **flag > environment variable > default**.
Configuration is validated at startup; an invalid value (unknown `db-type`,
bad `timezone`, `usage-buffer < 1`, `webhook-buffer < 1`, a negative
`webhook-delivery-retention-days`, a negative `response-retention-days` or one
above 36500, a non-positive `response-background-timeout`, a
`quota-exceeded-status` other than 429 or 403, an invalid `redis-url`, a negative
`mcp-call-retention-days` or one above 36500, empty `addr`/`db-dsn`, or a
malformed master key) makes the process exit rather than fall back silently.

| Flag | Environment variable | Default | Validation / notes |
|------|----------------------|---------|--------------------|
| `-addr` | `AIGATE_ADDR` | `:8080` | Listen address. Must not be empty. |
| `-db-type` | `AIGATE_DB_TYPE` | `sqlite` | `sqlite` or `mysql`. |
| `-db-dsn` | `AIGATE_DB_DSN` | `aigate.db` | SQLite file path or MySQL DSN. Must not be empty. |
| `-timezone` | `AIGATE_TIMEZONE` | `Asia/Shanghai` | IANA name; used for quota windows and daily aggregation labels. Must load. |
| `-usage-buffer` | `AIGATE_USAGE_BUFFER` | `256` | Capacity of the async usage-write queue. Must be >= 1. |
| `-webhook-buffer` | `AIGATE_WEBHOOK_BUFFER` | `256` | Capacity of the webhook event queue. Must be >= 1; an invalid value is rejected at startup rather than silently clamped. |
| `-webhook-delivery-retention-days` | `AIGATE_WEBHOOK_DELIVERY_RETENTION_DAYS` | `7` | Days to retain `webhook_deliveries` rows before they are pruned (`0` = keep forever). The dispatcher prunes at startup and then hourly; must be >= 0. |
| `-allow-response-storage` | `AIGATE_ALLOW_RESPONSE_STORAGE` | `true` | Site-level Responses storage switch. When `false` every request is treated as `store:false`, and `store` / `previous_response_id` / `conversation` / `background` all return `400` (an explicit `store:true` is rejected rather than silently rewritten). |
| `-response-retention-days` | `AIGATE_RESPONSE_RETENTION_DAYS` | `7` | Days to retain `response_states` rows (`0` = keep forever). The gateway prunes at startup and then hourly; must be >= 0 and <= 36500. |
| `-response-background-timeout` | `AIGATE_RESPONSE_BACKGROUND_TIMEOUT` | `30m` | Maximum run time of a `background:true` Responses job; rows that time out or are left behind by a restart are marked `failed`. Must be positive. |
| `-max-request-body-mb` | `AIGATE_MAX_REQUEST_BODY_MB` | `200` | Data-plane (`/v1/*`) request body limit in MiB (1–1024). The 200 MiB default covers agent clients such as Codex, which resend the full history plus screenshots on every turn. Admin and user planes stay at 1 MiB. |
| `-quota-exceeded-status` | `AIGATE_QUOTA_EXCEEDED_STATUS` | `429` | `429` or `403` only. Status code used when a quota check rejects a request. |
| `-redis-url` | `AIGATE_REDIS_URL` | (empty) | Redis URL shared by rate limiting **and** routing runtime state (inflight, latency, health cooldown): `redis://` or `rediss://` (e.g. `redis://user:pass@host:6379/0`). Empty = in-process limiter and per-instance routing metrics, **per instance only** (correct for a single replica); a production multi-replica deployment **must** set Redis or each replica counts and routes on its own state. An invalid URL rejects startup (`invalid redis-url: ...`); a failed startup Ping only warns. See "Rate limiting" and "Routing runtime metrics". |
| `-init-admin-token` | `AIGATE_INIT_ADMIN_TOKEN` | (empty) | Bootstrap admin token. Empty means "generate and print once". |
| `-allow-private-upstreams` | `AIGATE_ALLOW_PRIVATE_UPSTREAMS` | `true` | Allow private/loopback upstreams; set `false` to enable SSRF strict mode. |
| `-master-key` | `AIGATE_MASTER_KEY` | (empty) | AES-256-GCM master key: 64 hex characters or base64 decoding to 32 bytes. Empty disables encryption (plaintext storage plus a startup warning). See "Secret encryption". |
| `-migrate-encrypt` | — | `false` | One-off start-up switch: encrypt existing plaintext secret rows and exit without serving. Requires `-master-key`. See "Secret encryption". |
| `-request-log` | `AIGATE_REQUEST_LOG` | `none` | Request-log implementation: `none` (default, off), `sqlite` or `es`. An unknown name is rejected at startup. Enabling it registers `GET /admin/request-logs` and `GET /admin/request-logs/{id}`. |
| `-request-log-config` | `AIGATE_REQUEST_LOG_CONFIG` | (empty) | Inline JSON object handed verbatim to the request-log plugin; a non-empty value must be a valid JSON object. |
| `-request-log-config-file` | `AIGATE_REQUEST_LOG_CONFIG_FILE` | (empty) | Path to a JSON config file; takes precedence over `-request-log-config`. **Put ES credentials here**, not in the inline flag or argv. |
| `-callback` | `AIGATE_CALLBACK` | `none` | Log callback implementation: `none` (default, off), `langfuse` or `langfuse_otel`. An unknown name is rejected at startup. |
| `-callback-config` | `AIGATE_CALLBACK_CONFIG` | (empty) | Inline JSON object handed verbatim to the callback plugin; a non-empty value must be a valid JSON object. |
| `-callback-config-file` | `AIGATE_CALLBACK_CONFIG_FILE` | (empty) | Path to a JSON config file; takes precedence over `-callback-config`. **Put Langfuse credentials here**. |
| `-mcp-enabled` | `AIGATE_MCP_ENABLED` | `false` | Site-level MCP gateway switch. Off by default: none of the `/mcp*` or `/admin/mcp/*` routes are registered (404). See [docs/mcp.md](mcp.md) to enable it. |
| `-mcp-call-retention-days` | `AIGATE_MCP_CALL_RETENTION_DAYS` | `30` | Days to retain `mcp_tool_calls` audit rows (`0` = keep forever). Pruned at startup and then hourly; must be >= 0 and <= 36500. |

The request-log plugin is **off by default**; the core storage schema is unchanged, so
enabling it needs **no SQL migration**. Implementation-specific configuration (and ES
credentials) belongs in the JSON supplied via `-request-log-config-file`, which keeps
secrets out of the process command line — see [docs/request-log.md](request-log.md).

With `-request-log=es`, ES must be reachable and the index creatable **before the gateway
starts**: `Init` probes/creates the index at startup (bounded by `timeout`, default `5s`)
and a failure makes the gateway refuse to start. Runtime ES outages, by contrast, only
produce warnings and never block the data plane.

Log callbacks are also **off by default** (`-callback=none`). With `-callback=langfuse` the
gateway asynchronously delivers a trace/generation to Langfuse per request; for the setup
(credentials file, coverage and limitations) see [docs/log-callback.md](log-callback.md).
For self-hosted Langfuse v4 `events_only` deployments (such as a docker-compose deployment) use
`-callback=langfuse_otel` (OTLP endpoint) instead: the legacy ingestion endpoint accepts only
scores there, returning 207 with a 400 for every event, so all trace/generation events are
rejected. Both implementations share the same config keys, so the same credentials file is
enough.

`-init-admin-token` is consulted only when no admin exists yet. If an admin is
already present the flag is ignored and a log line records that. The token is
stored as a hash; the plaintext is never persisted.

`-version` (or `--version`) prints the multi-line build info (`Tencent Cloud AIGate
<version>`, `commit`, `dirty`, `build time`, `go version`) and exits before any
configuration or database work; it takes no other flags. The same data is served
at runtime by `GET /version` (see `API.md`), where `started_at` is also included.

How the fields are filled:

- `version` is injected at build time. `make build` uses `git describe --tags
  --always --dirty`, so a local build may read `v0.1.0-59-g6d75021-dirty` rather
  than a bare `v0.1.0`. The Docker image takes `--build-arg VERSION=...` (CI passes
  the tag name). Neither form is strict SemVer — do not parse `version` as one;
  use the separate `dirty` field to detect an uncommitted tree.
- `commit` / `build_time` come from the Go toolchain's VCS stamp unless injected.
- `dirty` is only meaningful for builds made directly from a working tree. Docker
  and CI builds copy a clean tree, so it is always `false` there.

## Rate limiting

Rate limiting covers the three inference ingresses `POST /v1/chat/completions`,
`POST /v1/messages` and `POST /v1/responses` only. `/v1/decisions`, `/v1/systemone`,
internal routing decision calls, the MCP plane and `GET /v1/models` are **not** rate
limited.

**Window and buckets.** Every bucket is a fixed **60-second** window driven by its TTL;
with Redis, bucket keys are prefixed `aigate:rl:`. The window starts at the bucket's first
write: `PEXPIRE` sets the 60 s TTL on that first `INCRBY`, `PTTL` reports the remaining
window (used for `Retry-After`), and the key expiring starts the next window. The Lua script
deliberately does **not** call Redis `TIME`, so there is no replica clock drift and the
TTL-driven window can be advanced with miniredis `FastForward` in tests. A fixed window
permits a short burst across a window boundary (up to twice a limit in two adjacent
windows) — this is inherent to fixed windows and is expected. Three independent bucket
groups are checked with no mixing:

1. Key overall — `api_keys.rpm_limit` / `tpm_limit`.
2. Key × downstream service model — `api_key_model_rate_limits`, exposed on the admin
   key API as `model_rpm_limit` / `model_tpm_limit` maps keyed by the downstream
   `ai_model.name` (a `down` row).
3. Upstream provider model — `ai_model.rpm_limit` / `tpm_limit` on the selected `up` row,
   counted against the `provider_model_id` actually selected.

`0` means unlimited (the default for every field). RPM is counted once per request and
is never refunded; TPM reserves an input estimate plus an output reserve (default
`1024` tokens, capped by the smallest effective TPM limit) and is settled against real
usage when the request ends (multi-return / less-make-up). An early return after
reservation refunds the reserve in full. The upstream provider-model buckets are
incremented on every attempt even when their configured limit is `0` (`0` only disables
rejection, not counting), so `usage-based` and the strategy limit pre-filter can read
real usage.

**Redis and fail-open.** With `-redis-url` empty the gateway uses an in-process limiter
and logs `redis is not configured; rate limits are enforced per instance only`; a
multi-replica deployment must configure `redis://` / `rediss://` to share counters and routing
runtime state.
An invalid URL refuses to start (`invalid redis-url: ...`); a failed startup Ping only
produces a warning. Redis command errors during a request fail open: the gateway logs
`slog.Warn` and lets that request through, **without** falling back to in-process
counting (which would make multi-replica accounting drift). Buckets carry no
configuration, and limits are read from the database in real time, so changing a limit
takes effect immediately. Deleting or disabling a key or model needs no bucket
cleanup — the buckets expire naturally with the 60-second TTL.

**Rejections and routing.** Rate limiting is **always** `429` with `Retry-After` in
seconds (≥ 1), unrelated to `-quota-exceeded-status` (which only governs usage quotas).
Chat/Responses use the OpenAI-style error body, `/v1/messages` the Anthropic
`rate_limit_error` envelope; messages are `Key rate limit exceeded (rpm|tpm)`,
`Key model rate limit exceeded (rpm|tpm)` and `Upstream model rate limit exceeded`.
No `X-RateLimit-*` headers and no new webhook event types. An upstream whose bucket is
full is skipped for the next candidate in the chain; when all candidates are full and
no attempt was made the response is `429` (breaker-only skips keep `502`, and once an
attempt occurred the existing failure semantics remain). `background: true` Responses
reserves the primary upstream before creating the queued row (full → `429`, no row).

## Routing runtime metrics

Runtime-aware routing strategies read per-upstream routing state in addition to the rate-limit
buckets: inflight attempts, recent TTFT/total latency samples and health cooldown. Each upstream
attempt increments inflight while it is running (a 10-minute lease; the Redis key TTL is 20
minutes) and records at most the last 50 TTFT and total samples per model (sample keys are kept
for 1 hour and refreshed on each write); latency is recorded only for successful attempts.
Availability failures — connection/transport errors, retryable 5xx responses and a stream
interrupted after it started — count as failures; non-retryable 4xx, 429 and client cancellation
are neutral. Three failures within a 60-second window open a 30-second cooldown for that
upstream; a success clears the failure count and the cooldown. Before a strategy runs, all
cooled-down candidates are filtered out centrally; if every candidate is cooling down, all are
kept (fail-open). The strategy RPM/TPM pre-filter compares each candidate's current-window usage
plus the same TPM reservation used by enforcement (input estimate + output reserve, capped by the
smallest effective TPM limit) against its limit, so the pre-filter and the `429` path agree.

With `-redis-url` set, inflight, latency and health state is stored in Redis under the
`aigate:route:` key prefix and shared by all replicas, using the same client as rate limiting.
Metric reads and writes are bounded (200 ms snapshot, 500 ms finish); any Redis command error
fails open — metrics return empty/zero values and never fail a request — and triggers a
5-second command cooldown during which metric commands skip Redis (the error warning is
rate-limited to once per 10 seconds). With `-redis-url` empty, inflight, latency and health are
per-instance only, alongside the in-process rate limiter.

## Secret encryption

Two columns hold secrets: `credentials.secrets_json` (the upstream credentials; every
upstream `ai_model` row references one by `credential_id`) and `webhooks.secret`.
Model rows carry no key of their own. Both columns are covered by the same policy.

| State | Behaviour |
|-------|-----------|
| No master key configured | Values are stored as plaintext. The gateway logs a warning at startup: `AIGATE_MASTER_KEY is not configured: credential secrets and upstream api keys will be stored in plaintext...`. |
| Master key configured | New writes are encrypted with AES-256-GCM; the stored value is `enc:v1:<base64(nonce‖ciphertext)>`. Reads and forwards transparently decrypt to the plaintext for the upstream. |
| Malformed master key | The process refuses to start and reports why. |

**Master key format.** It must decode to exactly 32 bytes, given as either 64
hex characters or a base64 value (standard or URL-safe, padded or unpadded).
Generate one, for example, with:

```bash
openssl rand -hex 32
```

**"Configured means new writes are encrypted."** Enabling `-master-key` changes
how *new and updated* values are written; it does **not** rewrite rows already
stored in plaintext. Forwarding keeps working during the transition because the
reader treats any value without the `enc:v1:` prefix as plaintext (and decrypts
values that have it). To encrypt the existing rows in place, run the one-off
migration:

```bash
# Encrypt existing plaintext secret rows, then exit (no server is started).
bin/aigate -db-type mysql \
  -db-dsn '<DSN>' \
  -master-key '<key>' \
  -migrate-encrypt
```

The migration prints a single summary line:

```text
encryption migration finished: migrated=<n> skipped=<n> failed=<n>
```

- `migrated` — plaintext rows that were encrypted in this run.
- `skipped` — rows that were already `enc:v1:` ciphertext (or empty).
- `failed` — rows that could not be encrypted; the run does not abort on the
  first failure, so review the log for these.

The migration is **idempotent**: re-running it skips already-encrypted rows and
does not double-encrypt. It requires a master key; run without one it exits with
`-migrate-encrypt requires a master key`.

> **Back up the master key and keep it safe.** There is no key-escrow or
> recovery path: if the master key is lost, every encrypted value becomes
> unreadable and upstream calls fail. Store it in your secret manager, not in
> the repository or the database. Rotating the key is not supported by the
> current build — re-encrypting to a new key would require a dedicated
> migration.

## Docker

The repository ships a multi-stage `Dockerfile`: it builds a static binary
(CGO disabled; SQLite uses a pure-Go driver) and copies it into a minimal
`alpine` runtime that runs as a non-root user (UID/GID 65532).

```bash
docker build -t aigate .
```

Run it with SQLite (the default). The default DSN is `/data/aigate.db`, and the
image pre-creates `/data` as a writable volume for the non-root user, so mount a
host directory there to persist data:

```bash
docker run -d --name aigate \
  -p 8080:8080 \
  -v "$PWD/gateway-data:/data" \
  -e AIGATE_INIT_ADMIN_TOKEN='<bootstrap-admin-token>' \
  -e AIGATE_MASTER_KEY='<64-hex-or-base64-key>' \
  aigate
```

Notes:

- **Port** — the image exposes `8080`; publish it as needed (`-p 8080:8080`).
- **Data directory** — SQLite defaults to the container working directory path
  `/data/aigate.db`. Mount a volume at `/data` to keep the database across
  restarts; without a mount, a container restart loses all data.
- **Master key** — pass `-e AIGATE_MASTER_KEY=…` to enable encryption. Omit it
  to run in plaintext (with a startup warning); see "Secret encryption".
- **Health check** — the image declares a `HEALTHCHECK` that calls
  `GET /healthz` (via `wget`) every 30s, with a 3s timeout and a 5s start
  period. `docker ps` shows `healthy`/`unhealthy`; a healthy response is
  `{"status":"ok"}`.
- **MySQL** — override the command to point at an external database:
  `docker run ... aigate -db-type mysql -db-dsn '<DSN>' -master-key '<key>'`.

## Upstream SSRF policy

Outbound requests to upstream model endpoints and to webhook receivers
pass through SSRF protection on three points: URL validation before the request,
address validation at dial time (re-resolving DNS), and validation of every
redirect target.

The Langfuse log-callback egress is outside this policy: its target is set by the
operator-configured `host`, it uses the standard-library HTTP client instead of the
SSRF dialer, and `-allow-private-upstreams` does not apply to it.

Two tiers of addresses are denied:

1. **Permanently denied** — rejected regardless of configuration, because
   allowing them has no legitimate use. This covers cloud metadata endpoints
   (`169.254.169.254`, `100.100.100.200`, `fd00:ec2::254`), link-local
   (`169.254.0.0/16`, `fe80::/10`), unspecified (`0.0.0.0`, `::`),
   multicast/broadcast, `0.0.0.0/8`, `192.0.0.0/24`, `240.0.0.0/4`, and the
   TEST-NET ranges (`192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`).
2. **Denied in strict mode only** — allowed by default, rejected when
   `-allow-private-upstreams=false`. This covers loopback (`127.0.0.0/8`,
   `::1`), RFC1918 (`10/8`, `172.16/12`, `192.168/16`), CGNAT
   (`100.64.0.0/10`), `198.18.0.0/15`, ULA (`fc00::/7`), and `2001:db8::/32`.

Private and loopback upstreams are therefore usable out of the box — a local
Ollama/vLLM instance, a self-hosted model service on a private network, or a
local API proxy. When every upstream or webhook target must be public, tighten it:

```bash
bin/aigate ... -allow-private-upstreams=false
# or
AIGATE_ALLOW_PRIVATE_UPSTREAMS=false bin/aigate ...
```

In strict mode an upstream that resolves to a private or loopback address is
rejected with a `target address not allowed` error. The switch only controls
this tier; the permanently denied set (including cloud metadata addresses)
stays blocked in every configuration. The same policy applies to webhook
delivery, so a webhook receiver on a private network is governed by the same
switch.

Environment proxies (`HTTP_PROXY` / `HTTPS_PROXY`) are **not** honored for
upstream requests: with a proxy, the dial-time check would validate the proxy
address instead of the real target, which conflicts with the always-on SSRF
chain. Terminate egress through a transparent proxy or a dedicated NAT instead.

## Operations

### Start-up and graceful shutdown

On `SIGINT`/`SIGTERM` the gateway stops accepting new requests, waits up to
10 seconds for in-flight requests to finish, then drains in this order:
`srv.Shutdown` → request-log writer → callback Dispatcher → usage-write queue →
webhook event queue. All stages share the same 10-second budget, so undrained
events are lost when it runs out. The `stopped` log line reports four counters:
`usage_dropped`, `webhook_dropped`, `request_log_dropped` and `callback_dropped`
(the latter counts `Submit`-side drops only). The queues are written
asynchronously, so a small number of entries can be lost under extreme load; the
gateway is not the billing source of truth, and webhook delivery is best-effort
with retries.

### Logging

Logs are structured and go to stderr via `log/slog`. Startup logs the listen
address, DB type, timezone, and the SSRF setting (and a warning when no master
key is set); the `stopped` line logs all four dropped counters. Request-path
failures (model resolution, upstream errors, usage write failures) and webhook
delivery failures are logged with the relevant identifiers.

### First-boot admin token

When no admin exists and `-init-admin-token` is empty, the gateway generates a
token and prints it to stdout **once**, prefixed with
`initial admin token (shown once):`. Only the hash is stored, so a lost token
cannot be recovered — issue a new one from the admin API instead. Restarting
the gateway does not recreate or reprint the admin.

### Request limits

Request bodies are limited to 1 MiB. The HTTP server uses a 10-second header
read timeout; upstream calls use a 5-minute client timeout (30 minutes for a
streaming `/v1/messages` request).

### Health check

`GET /healthz` returns `{"status":"ok"}` and requires no authentication; use it
for liveness probes. The Docker image uses it as its `HEALTHCHECK`.

### Webhook delivery

Webhook subscriptions live under `/admin/webhooks`; each delivery is attempted
at most **3 times** (waiting 1s and 5s between attempts) with a 10-second
timeout per attempt, and the outcome is recorded as `success` or `failed`. See
the API reference's "Webhook event delivery" appendix for the envelope, headers,
and signature.

To debug deliveries, use the queryable delivery records:

```bash
# Inspect recent deliveries for a subscription (paginated, newest first).
curl -sS "http://127.0.0.1:8080/admin/webhooks/1/deliveries?page=1&page_size=50" \
  -H "Authorization: Bearer <ADMIN_TOKEN>"
```

Each record carries `status`, `attempts`, `last_status`, and `last_error`, which
distinguishes a receiver that is down (`network_unreachable`, `last_status` 0)
from one returning an error (`last_status` 5xx). Because delivery is
asynchronous, a receiver that is slow or unavailable cannot affect the data
plane: when the event queue (`-webhook-buffer`) is full, events are dropped and
counted rather than blocking.

> **No retention policy.** Delivery records are not trimmed or expired by the
> gateway; they accumulate indefinitely. There is no built-in TTL or pruning
> job, so plan to archive or delete old `webhook_deliveries` rows yourself.

## Building and testing

```bash
make build      # build bin/aigate
make test       # unit tests
make vet        # go vet
make test-e2e       # end-to-end smoke test on SQLite (no external service needed)
make test-e2e-mysql # the same suite on MySQL (starts a mysql:8.0 container; requires Docker)
```

Building from source requires **Go 1.27+** (the Go SDK and Go 1.22 routing patterns used by
the MCP gateway are pinned to that version).

`make test-e2e` builds both binaries and drives them with a mock upstream against a
throwaway SQLite database (created by the gateway via `AutoMigrate`, deleted after the run).
`make test-e2e-mysql` starts a disposable `mysql:8.0` container (Docker required; the host
`mysql` client is optional because the script falls back to `docker exec`), resets the
dedicated `aigate_e2e` database, imports `sql/init.sql`, and runs the same suite; set
`AIGATE_E2E_MYSQL_USE_EXISTING=1` to reuse an already running MySQL service instead. See
`test/e2e/README.md` for prerequisites and environment overrides.

## Historical: upgrading from 0.1.0 to 0.2.0 (0.2.x only; 0.4.0 is fresh-install only)

MySQL deployments do **not** auto-migrate; SQLite deployments pick everything up from
AutoMigrate at startup. On MySQL, run the scripts below **in this order** before
starting the new binary. A fresh install only needs `sql/init.sql`. The first four
are not idempotent — a second run fails with `Duplicate column name`, which is
deliberate. **The fifth is the exception**: `sql/20261214-mcp-gateway.sql` contains
only `CREATE TABLE IF NOT EXISTS` and can be re-run.

```bash
mysql -u... -p dbname < sql/20261123-cost-billing.sql         # billing_mode + prices/rates
mysql -u... -p dbname < sql/20261124-auto-routing.sql         # model routers + auto routing
mysql -u... -p dbname < sql/20261124-model-capabilities.sql   # context_window, max_output_tokens, supports_image, effort_levels
mysql -u... -p dbname < sql/20261130-model-compat-options.sql # compat_options (backfilled to '{}')
mysql -u... -p dbname < sql/20261214-mcp-gateway.sql         # MCP tables: mcp_servers / api_key_mcp_servers / mcp_tool_calls
```

All five only add columns/tables and rewrite no existing rows, so they can run online
without downtime; existing models keep their previous behaviour until someone sets the
new fields. The `response_states` table for stateful Responses calls is created by
AutoMigrate on SQLite and is part of `sql/init.sql` for MySQL — run that script first if
the instance predates it. The MCP plane also needs `-mcp-enabled=true` explicitly
(default `false`); creating the tables alone registers no MCP routes.

**Run the fifth script even when staying on `-mcp-enabled=false`.** Existing key-management
endpoints read `api_key_mcp_servers` on this version: `BuildKeyResponse` / `ListKeyResponses`
call `ListMCPServers` and credential deletion calls `CountMCPCredentialRefs`. On a MySQL
instance where `sql/20261214-mcp-gateway.sql` has not been applied, those pre-existing key
CRUD/list and credential-delete requests fail with 500. The upgrade must apply all five
scripts before starting the new binary; the switch only controls MCP routes.

The data-plane body limit is a flag rather than a schema change: `-max-request-body-mb`
defaults to 200 and applies to `/v1/*` only.

### Rate-limiting schema upgrade (pre-0.3.0 only)

`api_key_model_rate_limits` and the rate-limit columns shipped in **0.3.0** (`sql/init.sql`
created 24 tables then; 0.4.0 creates 26 including them). `sql/20261216-rate-limit.sql`
applies only to MySQL instances created before 0.3.0 (pre-0.3.0 / 20261216); do not run it
on 0.3.0 or 0.4.0 schemas. **0.4.0 is fresh-install only** from 0.2.x/0.3.x — import
`sql/init.sql`; the auto-service-model script below is the one that applies to a 0.4.0
schema.

> Historical note: at the time of this script the model schema was `provider_models` /
> `service_models`. On the current (merged `ai_model`) release the only supported install
> path is a fresh `sql/init.sql` (0.4.0+ fresh-install policy); the script below is kept for
> its historical upgrade window only.

```bash
mysql -u... -p dbname < sql/20261216-rate-limit.sql     # (historical, pre-0.3.0) api_keys / provider_models rpm_limit + tpm_limit, api_key_model_rate_limits
```

It is an **upgrade-only, non-idempotent** script (`ALTER TABLE ... ADD COLUMN` plus
`CREATE TABLE`); a second run fails with `Duplicate column name`, which is deliberate.
SQLite picks up the columns and the new table from AutoMigrate. The script only adds
columns/tables and rewrites no existing rows, so with no limits configured (all `0` =
unlimited) data-plane behaviour is unchanged.

### Auto service model schema upgrade (MySQL only; 0.4.0 schema → auto-service-model release)

> Historical note: this script targets the 0.4.0 schema, whose model tables were
> `provider_models` and `service_models` / `service_model_targets`. The current release
> merges them into `ai_model` + `ai_model_targets`; import the current `sql/init.sql` on a
> fresh database instead of running these incremental scripts.

The auto-created service model feature adds `service_models.auto_key` (`CHAR(64) NULL` with
unique key `uk_service_models_auto_key`), `service_model_targets.auto_created` (`TINYINT(1)
NOT NULL DEFAULT 0`), and `settings.auto_service_model_backfill_v1` (`TINYINT(1) NOT NULL
DEFAULT 0`). On MySQL, apply the new incremental script once before starting the new binary:

```bash
mysql -u... -p dbname < sql/20261216-auto-service-model.sql # auto_key + uk_service_models_auto_key, target auto_created, backfill marker
```

This is the upgrade script for a MySQL instance created from the 0.4.0 `sql/init.sql`
**before** these columns existed. Fresh installs from the updated `sql/init.sql` already
contain all three columns and must not run it. It is upgrade-only and non-idempotent
(`ALTER TABLE ... ADD COLUMN` and a new unique index); a second run fails with
`Duplicate column name`, deliberately. SQLite picks the columns up from AutoMigrate at
startup. The script only adds columns/indexes and rewrites no existing rows, so existing
routing behaviour is unchanged until the new binary backfills: on first start, the
one-time backfill (`settings.auto_service_model_backfill_v1`) creates one service model per
existing `(provider, model_id)` group, attaches `auto_created=true` edges, skips name clashes
with a warning, and marks the backfill done.
