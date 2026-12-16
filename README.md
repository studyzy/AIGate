<p align="center">
  <img src="assets/logo.svg" alt="Tencent Cloud AIGate" width="360">
</p>

<h1 align="center">One binary. Every model call routed, governed, and accounted.</h1>

<p align="center">
  <a href="README.md">English</a> | <a href="README.zh-CN.md">简体中文</a>
</p>

<p align="center">
  <a href="https://github.com/TencentCloud/aigate/actions/workflows/ci.yml"><img src="https://github.com/TencentCloud/aigate/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="License: Apache-2.0"></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/Go-1.27%2B-00ADD8.svg" alt="Go 1.27+"></a>
  <a href="CHANGELOG.md"><img src="https://img.shields.io/badge/version-v0.1.0-informational.svg" alt="v0.1.0"></a>
</p>

**Tencent Cloud AIGate is a self-hosted, single-binary LLM gateway.** It puts
OpenAI and Anthropic behind one endpoint and makes the enterprise requirements —
service-model routing, four-tier token quotas, usage accounting, signed
webhooks, SSRF-hardened egress — default behavior instead of add-ons.

- **Keep your SDK and your upstream.** Clients speak OpenAI or Anthropic;
  upstreams can be either protocol. AIGate translates when they differ and
  passes through natively when they match.
- **Govern without a platform team.** Model bindings, quotas, usage accounting,
  key lifecycle, event webhooks, MCP server registration and per-key tool grants
  are built in. There is no proxy fleet or sidecar to operate.
- **Run it like a CLI, not a platform.** One static binary or a non-root
  container; SQLite for a laptop, MySQL for production.

## Quick start

Docker is the fastest path:

```bash
docker run --rm -p 8080:8080 \
  -e AIGATE_INIT_ADMIN_TOKEN=dev-admin-token \
  -v aigate-data:/data \
  ghcr.io/tencentcloud/aigate:0.1.0
```

For a self-contained end-to-end run — model, user, key and a chat completion
through a local mock upstream, no external API key required:

```bash
./demo/quickstart.sh
```

Or build from source:

```bash
make run
```

Then open <http://localhost:8080/ui/> in a browser and sign in with the
`-init-admin-token` value to manage models, credentials, keys and usage.

Full configuration, MySQL, credential encryption and container details:
[docs/deploy.md](docs/deploy.md).

For the `aigatectl` management CLI, see [docs/CLI.md](docs/CLI.md).

## Why AIGate

- **Built for model access, not general API traffic.** Routing, quotas,
  credentials, usage and webhooks are first-class concepts, not plugin chains.
  Where a capability needs another backend, its **implementation is replaceable**
  rather than chained: request logging ships `none` / `sqlite` / `es` behind one
  interface (see [docs/request-log.md](docs/request-log.md)).
- **Production-extracted.** AIGate is the model-access layer of
  [ClawPro](https://cloud.tencent.com/document/product/213/129156), so its
  behavior reflects request patterns and failure modes that have already run in
  production.
- **Boring on purpose.** The admin console is embedded in the same binary — no
  separate frontend service, no sidecars, no proxy fleet; a single static binary
  with SQLite or MySQL.

## When not to use AIGate

- You need an end-user portal or a web admin UI — AIGate is an API-only service.
- You need a model marketplace, resale or customer billing product.
- You need agent orchestration or a workflow engine — those belong to adjacent
  layers; MCP access is provided by the gateway.
- You need a Python-native plugin ecosystem and do not want a Go service.

## How it compares

| | AIGate | LiteLLM | One API | Kong / Envoy AI Gateway |
|---|---|---|---|---|
| Form factor | single Go binary / container | Python proxy + SDK | Go service + web UI | general gateway + plugins |
| Protocol surface | OpenAI + Anthropic, ingress and upstream | broad provider adapters | OpenAI-compatible | plugin-dependent |
| Quotas | four-tier built in | budgets / rate limits | user / channel quotas | plugin or config |
| BYOK | per-key binding, encrypted at rest | provider keys | channel keys | plugin |
| UI | embedded `/ui/` console | admin UI | web UI | separate |
| Best fit | teams that want governance without a platform | Python-centric stacks | multi-channel key distribution | an existing gateway stack |

> Directional comparison; check each project's current documentation before
> choosing. AIGate deliberately does less: it is a gateway, not a platform.

<p align="center">
  <img src="assets/architecture.svg" alt="Clients send OpenAI- or Anthropic-format requests with an sk- key; the gateway handles auth, model routing, quota, usage accounting, webhook events and SSRF-hardened egress; upstreams are an OpenAI-compatible endpoint or the Anthropic Messages API" width="100%">
</p>

## Origin

AIGate is incubated by [ClawPro](https://cloud.tencent.com/document/product/213/129156),
Tencent Cloud's enterprise AI agent management platform. Building governed
model access for an entire workforce is what shaped this gateway: multi-tenant
quotas, per-key model bindings, complete usage accounting and hardened outbound
access are defaults, not add-ons. The full story is in
[docs/why-aigate.md](docs/why-aigate.md).

## Start here

- [Why AIGate](docs/why-aigate.md)
- [API reference](docs/API.md)
- [Deployment](docs/deploy.md)
- [MCP gateway](docs/mcp.md)
- [Roadmap](docs/ROADMAP.md)
- [Contributing](CONTRIBUTING.md)
- [Security policy](SECURITY.md)

## Features

- **Admin console (Web UI)** — a React SPA embedded in the same binary under
  `/ui/`, covering models, credentials, keys, users, groups, usage, settings,
  webhooks and import; English and Simplified Chinese with instant switching.
- **Dual-format data plane** — `POST /v1/chat/completions`, `POST /v1/messages`
  (Anthropic Messages ingress), and `GET /v1/models`, authenticated with `sk-`
  keys that are stored only as SHA-256 hashes and never in plaintext.
- **Anthropic ingress with passthrough fidelity** — `x-api-key` (preferred) or
  `Authorization: Bearer`; an `anthropic-messages` upstream receives the request
  natively (so `cache_control` and other Anthropic-only fields survive), while
  an OpenAI-compatible upstream gets full request/response/SSE translation.
- **Dual upstream adapters** — one request path reaches either an
  OpenAI-compatible endpoint or an Anthropic Messages endpoint.
- **Service models with 1:N routing** — clients call a stable downstream
  service-model name; its routing strategy (`decision`) picks among candidate
  upstreams attached through scoped, prioritized target edges, and falls back
  within that candidate set. Forced replacement of the upstream model ID,
  `max_tokens` cap enforcement, and opt-in custom-header passthrough remain.
- **Quota and usage accounting** — four-level token quotas (global → model →
  user → key) with `429`/`Retry-After` rejection; group-level overrides for the
  global tier; per-request logs plus daily aggregates (including cache
  read/write tokens), written asynchronously so forwarding is never blocked;
  CSV/JSON usage export and per-key usage trends.
- **Credential vault** — upstream credentials are managed separately from
  models and referenced by `credential_id`; secrets are masked on read and
  encrypted at rest with AES-256-GCM when a master key is configured.
- **Legacy import** — `POST /admin/import` ingests existing groups, users,
  credentials, provider models, service models, routing edges, and keys in one
  idempotent, dry-run-capable call.
- **Connectivity testing** — `POST /admin/provider-models/{id}/connectivity`
  probes an upstream with a minimal request and returns a structured error
  classification.
- **Self-service keys** — users mint and rotate their own keys under
  `/api/user/keys`, bounded by a per-user limit and a model scope derived from
  their existing keys; a single-key usage trend endpoint is included.
- **Key lifecycle** — optional per-key expiry (`expires_at`, RFC 3339; an
  explicit `null` clears it) with `expired_at` recording the first rejection:
  an expired key is rejected exactly like an invalid credential and emits
  `key.expired` once per validity window. Deleting an upstream model is refused
  while service-model edges still reference it.
- **Webhook event egress** — `request.completed`, `quota.exceeded`,
  `key.disabled`, and `key.expired` are delivered asynchronously with HMAC-SHA256
  signatures, retries, and queryable delivery records (older rows are pruned
  after `-webhook-delivery-retention-days`, default 7 days).
- **Admin API** — models, credentials, keys, users, groups, settings, webhooks,
  import, and usage queries under `/admin/*`; Bearer-only, no frontend.
- **MCP gateway** — opt-in (`-mcp-enabled`, off by default): aggregates upstream
  MCP servers into `/mcp` and `/mcp/{name}` endpoints, authenticated with `sk-`
  keys and scoped by per-key server/tool grants, with server-prefixed tool names
  and an `mcp_tool_calls` audit table that stores no bodies or credential
  plaintext. Supports Streamable HTTP and legacy SSE; the registry is managed via
  `/admin/mcp/servers` and the WebUI page. See [docs/mcp.md](docs/mcp.md).
- **Hardened outbound path** — every upstream request (and every webhook
  delivery) passes through SSRF protection: URL validation, dial-time
  re-resolution, and redirect checks.
- **Single binary and container** — static build; a multi-stage `Dockerfile`
  runs as a non-root user with a health check.

## Quick start from source (SQLite)

Requires Go 1.27+.

```bash
make run
```

`make run` builds `bin/aigate` and starts it over a local SQLite file. The
equivalent explicit invocation is:

```bash
go run ./cmd/aigate -db-type sqlite -db-dsn aigate.db -init-admin-token dev-admin-token
```

With `-init-admin-token`, the first boot creates an admin with exactly that
token. Boots after the first one are idempotent: an existing admin makes the
flag a no-op. Omit the flag instead and the gateway generates an admin token
and prints it once on stdout.

`-master-key` / `AIGATE_MASTER_KEY` is **optional**. When it is not set,
credential secrets (`credentials.secrets_json`) and webhook secrets are stored in
plaintext and the gateway logs a startup warning; set it to encrypt them at rest
(see [docs/deploy.md](docs/deploy.md)).

### Minimal end-to-end example

The IDs `1` (credential), `2` (provider model), `3` (service model), `4` (target), `5` (user)
below are the ones this flow creates on a fresh database; substitute whatever your own calls
return.

```bash
ADMIN=dev-admin-token
BASE=http://127.0.0.1:8080

# 1) Store the upstream key in a credential. Upstream keys live only in
#    credentials.secrets_json; provider model rows carry no key.
curl -sS "$BASE/admin/credentials" \
  -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"name": "zhipu",
       "secrets": [{"key": "Authorization", "value": "Bearer <upstream-api-key>"}]}'

# 2) Register an upstream provider model that references the credential.
#    `model_type` picks the adapter:
#    - openai-completions: url is the OpenAI-compatible base URL; the gateway
#      appends only /chat/completions (e.g. OpenAI ".../v1", Zhipu ".../api/paas/v4")
#    - anthropic-messages: url is the host (the gateway appends /v1/messages)
curl -sS "$BASE/admin/provider-models" \
  -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{
        "provider": "zhipu",
        "model_id": "glm-5.1",
        "model_name": "GLM-5.1",
        "url": "https://open.bigmodel.cn/api/paas/v4",
        "credential_id": 1,
        "model_type": "openai-completions"
      }'

# 3) Create a downstream service model (the public name clients send) and
#    attach the upstream to it as a target edge. With one candidate the
#    decision strategy short-circuits to it (decision_model_id is still a
#    required config field).
curl -sS "$BASE/admin/service-models" \
  -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d "{
        \"name\": \"glm-5.1\",
        \"routing_strategy\": \"decision\",
        \"routing_strategy_args\": \"{\\\"decision_model_id\\\": 2}\"
      }"

curl -sS "$BASE/admin/service-models/3/targets" \
  -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"provider_model_id": 2}'

# 4) Create the user that owns the data-plane key and issue a key bound to the
#    downstream service model. The sk- token is returned exactly once.
curl -sS "$BASE/admin/users" \
  -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"username": "demo"}'

curl -sS "$BASE/admin/keys" \
  -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"name": "demo-key", "user_id": 5,
       "bindings": [{"service_model_id": 3}]}'

# 5) Forward a request through the gateway using the sk- token, naming the
#    downstream service model. The same token also works on the
#    Anthropic-compatible ingress via x-api-key.
curl -sS "$BASE/v1/chat/completions" \
  -H "Authorization: Bearer sk-..." -H 'Content-Type: application/json' \
  -d '{"model": "glm-5.1", "messages": [{"role": "user", "content": "hello"}]}'

curl -sS "$BASE/v1/messages" \
  -H "x-api-key: sk-..." -H 'Content-Type: application/json' \
  -d '{"model": "glm-5.1", "max_tokens": 64,
       "messages": [{"role": "user", "content": "hello"}]}'
```

The request `model` must be a **downstream service model** name; it is matched
on the normalized `name_key` (case-insensitive, `/` and `:` treated as `-`).
There is no `provider/model_id` prefix matching and no primary-model fallback:
omitting `model` is a `400 model is required`. The response body echoes the
downstream name (`glm-5.1`), while `X-AIGate-Routed-Model` reports the upstream
`model_id` that actually served the request (`X-AIGate-Fallback-Model` when a
fallback applied). Drop `"stream": true` into the body to get an SSE response.
`GET /v1/models` lists the key's enabled downstream models, and `GET /healthz`
is an unauthenticated liveness probe.

## Production (MySQL)

SQLite is for local use only (single-writer, no multi-replica deployment).
Production uses MySQL; create the database, import `sql/init.sql`, and point
`-db-dsn` at it. Full instructions, the complete configuration reference, the
credential-encryption runbook, the Docker notes, and the upstream SSRF policy are
in [docs/deploy.md](docs/deploy.md).

## Configuration

Every option is available as both a flag and a `AIGATE_*` environment
variable; a flag takes precedence over the environment variable, which takes
precedence over the default.

| Flag | Environment variable | Default | Purpose |
|------|----------------------|---------|---------|
| `-addr` | `AIGATE_ADDR` | `:8080` | Listen address |
| `-db-type` | `AIGATE_DB_TYPE` | `sqlite` | `sqlite` or `mysql` |
| `-db-dsn` | `AIGATE_DB_DSN` | `aigate.db` | SQLite file path or MySQL DSN |
| `-timezone` | `AIGATE_TIMEZONE` | `Asia/Shanghai` | IANA timezone for quota windows and daily aggregates |
| `-usage-buffer` | `AIGATE_USAGE_BUFFER` | `256` | Capacity of the async usage-write queue (must be >= 1) |
| `-webhook-buffer` | `AIGATE_WEBHOOK_BUFFER` | `256` | Capacity of the webhook event queue (must be >= 1) |
| `-webhook-delivery-retention-days` | `AIGATE_WEBHOOK_DELIVERY_RETENTION_DAYS` | `7` | Days to retain `webhook_deliveries` rows (`0` = keep forever; must be >= 0) |
| `-allow-response-storage` | `AIGATE_ALLOW_RESPONSE_STORAGE` | `true` | Responses storage switch; `false` makes `store`/`previous_response_id`/`conversation`/`background` return 400 |
| `-response-retention-days` | `AIGATE_RESPONSE_RETENTION_DAYS` | `7` | Days to retain `response_states` rows (`0` = keep forever; must be 0–36500) |
| `-response-background-timeout` | `AIGATE_RESPONSE_BACKGROUND_TIMEOUT` | `30m` | Run-time cap for `background:true` jobs (timed-out or restart-orphaned rows become `failed`; must be positive) |
| `-max-request-body-mb` | `AIGATE_MAX_REQUEST_BODY_MB` | `200` | Data-plane request body limit in MiB (1–1024) |
| `-quota-exceeded-status` | `AIGATE_QUOTA_EXCEEDED_STATUS` | `429` | Status code for quota rejection (`429` or `403`) |
| `-init-admin-token` | `AIGATE_INIT_ADMIN_TOKEN` | (empty) | Bootstrap admin token; generated and printed once when empty |
| `-allow-private-upstreams` | `AIGATE_ALLOW_PRIVATE_UPSTREAMS` | `true` | Allow private/loopback upstreams (default; set `false` for SSRF strict mode) |
| `-master-key` | `AIGATE_MASTER_KEY` | (empty) | 64-hex or base64 32-byte key for AES-256-GCM; empty = plaintext + warning |
| `-migrate-encrypt` | — | `false` | One-off: encrypt existing plaintext secret rows, then exit (requires a master key) |
| `-request-log` | `AIGATE_REQUEST_LOG` | `none` | Request-log implementation: `none` (default, off), `sqlite` or `es` |
| `-request-log-config` | `AIGATE_REQUEST_LOG_CONFIG` | (empty) | Inline JSON config passed verbatim to the request-log plugin |
| `-request-log-config-file` | `AIGATE_REQUEST_LOG_CONFIG_FILE` | (empty) | JSON config file path (takes precedence); put ES credentials here so they stay out of argv |
| `-callback` | `AIGATE_CALLBACK` | `none` | Log callback implementation: `none` (default, off), `langfuse` or `langfuse_otel`. An unknown name is rejected at startup. |
| `-callback-config` | `AIGATE_CALLBACK_CONFIG` | (empty) | Inline JSON object handed verbatim to the callback plugin; a non-empty value must be a valid JSON object. |
| `-callback-config-file` | `AIGATE_CALLBACK_CONFIG_FILE` | (empty) | Path to a JSON config file; takes precedence over `-callback-config`. **Put Langfuse credentials here**. |

Invalid configuration is rejected at startup rather than silently defaulted.
`-version` prints the version, commit, build time and Go version and exits; the same
data is served at runtime by `GET /version`. The authoritative table lives in
[docs/deploy.md](docs/deploy.md).

## Documentation

| Topic | Location |
|-------|----------|
| Background and design principles | [docs/why-aigate.md](docs/why-aigate.md) |
| API reference — endpoints, payloads, examples | [docs/API.md](docs/API.md) |
| Deployment, configuration, encryption, Docker | [docs/deploy.md](docs/deploy.md) |
| OpenAPI 3.0 document | [docs/openapi.yaml](docs/openapi.yaml) |
| Changelog | [CHANGELOG.md](CHANGELOG.md) |

## Contributing

Feedback and pull requests are welcome — open an issue or a pull request on
the repository.

## License

Apache-2.0 — see [LICENSE](LICENSE) and [NOTICE](NOTICE).
