# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### ⚠️ Breaking

**The model tables are merged back into a single `ai_model` table, and downstream candidates
may now be routed recursively.** There is no automatic migration, dual-write or compatibility
layer; MySQL deploys import the updated `sql/init.sql` on a fresh database (or recreate the
affected tables) and SQLite picks the schema up through AutoMigrate.

- **Schema.** `provider_models` and `service_models` are replaced by one `ai_model` table with
  a `model_type` column (`up` | `down`) telling the two kinds apart; the protocol column is
  renamed to `protocol_type` (empty string on `down` rows, default `openai-completions` on
  `up` rows). Routing edges move to `ai_model_targets(router_id, upstream_id, scope, scope_id,
  priority, enabled, auto_created)`: `router_id` must be a `down` row; `upstream_id` may be an
  `up` row **or another `down` row**. `api_key_service_models.service_model_id` is renamed to
  `api_key_service_models.model_id`; usage/billing columns `provider_model_id` /
  `service_model_id` keep their names and refer to the `ai_model` rows.
- **Admin API.** `/admin/provider-models*` and `/admin/service-models*` keep their resource
  paths and filter the shared `ai_model` table by `model_type`. Model responses gain a
  read-only `kind` (`up` | `down`); the protocol value is returned as `protocol_type` (the
  request bodies keep `model_type` to express the protocol value). Target create/update
  messages now read `upstream model N not found` / `this upstream model is already a target in
  the same scope`; the cross-family change error reads `upstream model is a target of N
  service model(s); detach it before changing model_type family`. `decision_model_id` points
  to an `ai_model.id` that must be an `up` row with a decision protocol, otherwise the
  decision call fails with `decision model is not a decision-protocol model`.
- **Data plane.** A `down` candidate recurses: it is resolved through its own strategy and
  candidate edges. Recursion has a depth limit of 4 (`400 routing depth limit exceeded`) and
  detects cycles (`400 routing loop detected`); recursive hops only consider `global` scope
  edges. Fallback chains resolve `down` candidates recursively too. The response body still
  echoes the outermost requested downstream name; `X-AIGate-Routed-Model` reports the finally
  selected `up` row's `model_id`.
- **WebUI model-service page.** Row actions split into Routing settings / Preview / Edit /
  Delete; the Routing settings drawer combines strategy, params and candidate edges, the Edit
  drawer keeps basic info + capabilities only, the new model-service drawer configures
  everything in one form. Strategy args get a visual editor: `simple-shuffle` `weights` is a
  row editor (upstream picker over all `/admin/provider-models` rows + weight 1..10000;
  out-of-range rows are dropped) and `decision_model_id` is a dropdown of decision-protocol
  upstream rows (`kind !== "down"` and `protocol_type` in `openai-decisions`/`systemone`, with
  an empty-state hint). The candidate-edge picker still lists upstream rows only (targets may
  reference a `down` row via the API, resolved recursively by the data plane). The preview
  diagram shows candidate upstream cards → hit strategy + params → downstream model, with
  cause + `#provider_model_id` in the result strip, no selected-card styling, and
  loading/error/empty states for the candidate edges.

### Added

- **Embedding models (end to end).** New upstream protocol `openai-embeddings` (upstream
  `POST <url>/embeddings`; `url` must include `/v1`) and new data-plane ingress
  `POST /v1/embeddings`: it resolves the downstream service model through the same chain as
  `/v1/chat/completions` (key binding, quota, routing strategy, candidates), forwards with
  only `model` replaced by the upstream `model_id`, relays the upstream status and body (2xx
  bodies have the top-level `model` rewritten to the downstream name; non-2xx error bodies
  pass through byte-for-byte), and applies the same 60 s rate-limit buckets, circuit breaker
  and fallback (fallback candidates are restricted to the embedding protocol family). An
  embedding request has no output tokens, so its TPM reservation is the estimated input size
  without the default output reserve. Embedding models default to `billing_mode: input_only`;
  on a 200 response usage rows record `completion_tokens = 0` and
  `total_tokens = prompt_tokens`, and a missing upstream `usage` is estimated from the input
  text. Chat/Responses/decision ingresses reject embedding models, `/v1/embeddings` rejects
  non-embedding models, `guardrail` chat-model resolution and admin model connectivity probes
  are protocol-family aware (embedding models are probed via `/embeddings`), and changing
  `model_type` across families (chat ↔ embedding ↔ decision) is blocked while a manual
  target references the model, and request-log/callback capture does not include `/v1/embeddings`.
- **Model `mode` (`chat` / `embedding` / `decisions`).** `POST /admin/provider-models/discover`
  now parses the upstream `mode` of each model (`mode` > `model_info.mode` > `architecture.mode`,
  LiteLLM's `evaluation` normalised to `decisions`, unknown/missing omitted) and returns it as
  `model_info[].mode`. The provider drawer maps it on import: `embedding` creates
  `openai-embeddings` models, `decisions` creates `openai-decisions` models, everything else
  keeps the form's protocol; the protocol select no longer offers `systemone` for new models
  (existing `systemone` models stay editable; the protocol remains accepted by the API and
  `/v1/systemone`). `GET /v1/models` now derives `data[].mode` from the service model's
  candidate upstream protocol families (embedding → `embedding`, decision → `decisions`,
  otherwise `chat`, including models with no candidates) instead of always `"chat"`.
- **Reversible PII tokenization (guardrails).** `keyword` rules accept a new `tokenize`
  action: matched spans are replaced with `[[AIGATE_PII:<TYPE>:<16 hex>]]` tokens before
  reaching the upstream model and restored in responses (streaming SSE included, including
  Responses `*.done` / `completed` events). Mappings live in memory or Redis (`-redis-url`),
  encrypted with the master key; scope is the virtual key plus an optional session id from
  `X-AIGate-Session-Id` or `metadata.session_id` (stripped before forwarding). Degrades to
  the irreversible `mask_tag` when the master key is missing or storage fails. Request and
  response logs/callbacks (including Langfuse) now record masked PII fragments
  (first 2 + `****` + last 2 runes) instead of raw text.
- **All-models key bindings.** Administrators can bind a key to `service_model_id: 0` through
  `bindings` on `POST /admin/keys` and `PUT /admin/keys/{id}`: a runtime wildcard over every
  enabled downstream service model, so models added later become usable without re-binding.
  `0` must be exclusive (mixing it with positive IDs returns 400
  `service_model_id 0 must be exclusive`; a duplicate returns
  `duplicate service model binding: service_model_id 0`), while `[]` still means no models.
  Key detail and list responses echo the wildcard as a `bindings` item with
  `service_model_id: 0`, `name: "*"` and `enabled: true`, and `GET /v1/models` lists all enabled
  downstream names for such keys. The self-service API rejects `0` with 403
  `model not available for this user`, and a wildcard key does not widen the user's model scope.
  The WebUI model binding control is now a multi-select with an "All models" option.
- **Localized guardrail policy template cards.** `GET /admin/guardrails/templates` accepts an
  optional `lang` query parameter: `zh-CN` returns the card display fields (`title`, `description`,
  `complexity`, `tags`, and parameter `label`/`placeholder`) from the embedded
  `policy_templates_zh.json` overlay; `en`, absent, or unknown values return English. Missing ids
  or fields fall back to English. The WebUI template list now requests the current interface
  language and refetches on language switch. English template definitions and instantiation are
  unchanged.
- **Auto-created service models.** Every `(provider, model_id)` group now gets an automatically
  maintained service model: default name `<provider>/<model_id>` (truncated by rune and suffixed
  with `-` plus the first 12 hex characters of `auto_key` when the name or normalised key would
  exceed 191 runes), `display_name` from the upstream `model_name` (or `model_id` when empty),
  `enabled=true`, `routing_strategy=simple-shuffle`, `routing_strategy_args="{}"`, capability
  fields (`context_window`, `max_output_tokens`, `supports_image`, `effort_levels`) copied from
  the upstream, and one `auto_created=true` `global` target edge per variant. Ownership uses the
  internal `service_models.auto_key` (`sha256(provider + "\x00" + model_id)`, hex), which is not
  exposed by the API. A manually created service model of the same name is never taken over,
  renamed or given edges: the automatic ensure is skipped with a warning (import records a
  `skipped` detail with message `auto service model skipped: name key already taken`). Creating
  a provider model, model group or group variant, importing provider models (after explicit
  `service_models` / `targets`), and a one-time startup backfill all ensure the instance. Ensure
  never overwrites an administrator's name, strategy, strategy args, capabilities or `enabled`.
  Renaming upstream `provider` / `model_id` preserves the old group's instance while other rows
  remain (moving only the renamed row to the destination instance), migrates `auto_key` when the
  renamed row was the last row of the old group (keeping its name and edges and attaching existing
  destination rows), and falls back to the existing destination instance with a warning when the
  destination `auto_key` is already taken. Deleting an upstream model, variant or group removes
  only `auto_created=true` edges (manual edges still return `409`) and retains the auto-created
  service model. A deleted auto-created instance can be recreated by a later
  provider-model/group/variant creation or re-import, but the one-time backfill
  (`settings.auto_service_model_backfill_v1`) does not run again.
- **Built-in routing strategies.** `simple-shuffle`, `latency-based`, `least-busy`, `usage-based`
  and `cost-based` are registered alongside `decision`, all driven by the routing instance's
  `routing_strategy_args` JSON. `simple-shuffle` accepts
  `{"weights":{"<provider_model_id>":1..10000},"default_weight":1..10000}` (canonical positive
  base-10 `provider_model_id` keys; a missing candidate weight uses `default_weight`, default
  `1`; unknown fields rejected; empty input accepted and normalised to
  `{"weights":{},"default_weight":1}`). `latency-based` accepts `max_samples` (1..50, default
  `10`) and `buffer_percent` (0..100, default `0`). `least-busy`, `usage-based` and `cost-based`
  accept `{}` only. Strategy names and arguments are AIGate's own: semantics are borrowed from
  common routing practice; the configuration is self-contained (no `ttl` / `ttft_percentile`;
  `priority` is an ordering hint, not a hard tier; weights live in the routing instance JSON, not
  on targets). `GET /admin/service-models/strategies` now emits `json` field types for the
  strategy form, and preview `cause` gains `simple_shuffle`, `least_busy`, `latency_based`,
  `usage_based` and `cost_based`.
- **Routing runtime metrics and health cooldown.** Runtime-aware strategies also read per-upstream
  inflight attempts, recent TTFT/total latency samples and health cooldown. Each attempt takes a
  10-minute inflight lease; at most the last 50 samples per latency kind are kept for 1 hour
  (refreshed on write); three failures within a 60-second window (connection/transport errors,
  retryable 5xx, or a stream interrupted after it started; non-retryable 4xx, 429 and client
  cancellation are neutral) open a 30-second cooldown, and a success clears the count and
  cooldown. Cooled-down candidates are filtered centrally before strategy selection; if every
  candidate is cooling down, all are kept (fail-open). The strategy RPM/TPM pre-filter uses the
  same TPM reservation as enforcement (input estimate + output reserve, capped by the smallest
  effective TPM limit among key, key-model and candidates), and upstream RPM/TPM buckets count
  every attempt even when their limit is `0` (only rejection is disabled). `-redis-url` now shares
  both the rate-limit counters and this routing runtime state between replicas (routing keys under
  `aigate:route:`); without it both are per-instance. Redis metric errors fail open with a
  5-second command cooldown, and metric reads/writes are bounded (200 ms snapshot, 500 ms finish).
- **`auto_created` on target edges.** Service-model target responses expose read-only
  `auto_created`; target create/update requests accept neither `auto_created` nor a weight.
  `POST /admin/import` `provider_models[]` accepts optional `context_window`,
  `max_output_tokens`, `supports_image` and `effort_levels` (validated like
  `POST /admin/provider-models`) and copies them to the auto-created service model. Import
  ensures auto service models after explicit entries, reports planned/created auto entries in
  `details` (also under `dry_run=true`), and records manual name conflicts as `skipped` warnings.
- **WebUI service-model routing form.** New service models default to `simple-shuffle`; strategy
  `json` fields render as editable JSON textareas, and auto-created target edges carry an
  "Auto" badge. Creating or updating a provider model invalidates the service-model cache.
- **WebUI 亮色/暗色主题**：支持亮色、暗色与跟随系统三态，配色复刻 DSH Web 的 token；切换控件位于顶栏语言切换旁与登录页右上角，偏好记忆在 `localStorage` 的 `aigate.ui.theme`（默认跟随系统），首屏内联脚本避免加载时闪白。

### Changed

- **MCP gateway is always on.** The `-mcp-enabled` / `AIGATE_MCP_ENABLED` site-level switch is
  removed: `/mcp*` and `/admin/mcp/*` routes are always registered, and an instance with no
  registered upstream MCP servers simply serves an empty server list. `GET /mcp/enabled`
  remains as a boolean probe.
- **Upstream model lifecycle now maintains service models.** Creating a provider model, model
  group or variant atomically ensures the group's auto-created service model and
  `auto_created=true` edges. Deleting an upstream model, variant or group first removes only
  its `auto_created` edges; remaining manual edges still reject the delete with `409`, and the
  auto-created service model is retained. Renaming `provider` / `model_id` migrates `auto_key`
  only when the renamed row is the last row of the old group; otherwise the old instance stays
  with the remaining rows and the row attaches to the destination auto-created instance (see
  `docs/API.md`). Manual same-name service models are never hijacked.
- **Upstream model lifecycle cascade-deletes empty auto service models.** Deleting an upstream
  model, a model group, or the last auto-created candidate edge of an auto-created service model
  (`auto_key` non-null) now removes that service model and its dependent rows (key bindings,
  key-level rate limits, `scope=model` guardrail bindings) in the same transaction. Manual
  service models are untouched; an upstream still referenced by manual edges still returns
  `409` and keeps its auto-created service model.
- **Import processing order.** `POST /admin/import` now runs
  `user_groups → users → credentials → provider_models → service_models → targets → auto service models → keys`;
  explicit `service_models` / `targets` win over auto-created entries. Target edges imported by
  any path carry no weight; weights are only in `routing_strategy_args`.
- **Service model strategy contract.** `docs/API.md`, `docs/API.zh-CN.md` and
  `docs/openapi.yaml` now document the six strategies, the per-strategy
  `routing_strategy_args` schemas, the reservation-based upstream limit filter, the
  cooldown/inflight context, the new preview causes and the read-only `auto_created` target
  field.

### Database migration

- **MySQL: `sql/20261216-auto-service-model.sql`.** Adds `service_models.auto_key` (`CHAR(64)
  NULL`) with unique key `uk_service_models_auto_key`, `service_model_targets.auto_created`
  (`TINYINT(1) NOT NULL DEFAULT 0`), and `settings.auto_service_model_backfill_v1`
  (`TINYINT(1) NOT NULL DEFAULT 0`). The script is upgrade-only and non-idempotent (a second
  run fails with `Duplicate column name`); run it before starting the new binary on a MySQL
  instance whose schema predates this change. Fresh installs from the updated `sql/init.sql`
  already contain these columns and must not run it. SQLite picks the columns up through
  AutoMigrate. On first start the one-time backfill creates the auto-created service models
  (name clashes are skipped with a warning; failure leaves the marker false to retry).

## [0.4.0] - 2026-12-16

### ⚠️ Breaking

**Billing amounts moved from micros (10^-6) to nanos (10^-9), and the price API contract
is replaced by `base + rates` with decimal-string nanosecond fields.** There is no automatic
migration and no dual-write or legacy JSON compatibility layer.

- **Price API replaced.** `ai_model_prices` drops the six `peak_*` / `offpeak_*` price
  columns and now stores four base prices (`base_input_nanos`, `base_output_nanos`,
  `base_cache_read_nanos`, `base_cache_write_nanos`). Extension rows live in the new
  `ai_model_price_rates` table keyed by `(component, period, context_min_tokens)`, with
  `component` in `input | output | cache_read | cache_write` and `period` in
  `"" | peak | offpeak`. `POST /admin/provider-models/{id}/prices`,
  `GET /admin/provider-models/{id}/prices`, and `current_price` now use the
  `base { input_nanos, output_nanos, cache_read_nanos, cache_write_nanos } + rates[]`
  shape; the old six response columns no longer exist, and the six old request fields are
  no longer read (unknown JSON fields are ignored; an old payload without `base` now
  returns `400` because all four `base` fields are required — switch clients to
  `base + rates`).
  Every `*_nanos` field is a non-negative decimal **string** in JSON (a bare JSON number is
  rejected with 400). Rate resolution picks the largest `context_min_tokens <= prompt_tokens`
  tier first, then an exact `period` over the `""` wildcard, falling back to the component's
  `base_*_nanos`. Validation rejects invalid component/period, negative values, duplicate
  `(component, period, context_min_tokens)` combinations, invalid `peak_hours` and invalid
  currency (same rules as before for `effective_at`/duplicate 409).
- **Nanos everywhere, renamed fields.** `llm_usage_logs` and `daily_usage_summaries`
  rename `cost_vendor_micros` → `cost_vendor_nanos` and `cost_platform_micros` →
  `cost_platform_nanos`; `mcp_tool_calls.cost_micros` → `cost_nanos` (schema only, no
  readers/writers yet). Admin and user usage summary/logs JSON rename correspondingly to
  `cost_vendor_nanos`, `cost_platform_nanos`, and `total_cost_platform_nanos` and emit
  them as decimal strings; `GET /admin/usage/export` uses the same renamed CSV header and
  writes decimal digit strings in both CSV and JSON exports. `currency_rates.rate_micros`
  is **unchanged**: it remains a micros ratio (JSON number, `1e-6` precision), and the
  conversion formula stays `amount × rate_micros / 1e6` with `amount` now in nanos.
  Internal calculations use 128-bit products and saturate to `math.MaxInt64` on overflow.
- **Quota fields and limits.** `/api/user/quota` `RuleUsage.used` is now a decimal
  **string** for both token and cost rules; `limit` stays a JSON number. Cost rules compare
  `SUM(cost_platform_nanos)` against `limit × 1_000_000_000`, and the cost `limit` upper
  bound is now `MaxCostLimit = 9,223,372,036` (previously `9,000,000,000,000`; validation
  error `cost limit must be <= 9223372036`). `quota.exceeded` webhook `used` is now the
  platform-settlement-currency amount in **nanos** for cost rules (tokens are unchanged for
  token rules).
- **`cache_write` is billed independently.** Cached write tokens are split out of input
  (no longer folded into input cache-miss) and priced by `cache_write`; when no matching
  rate row exists, `base_cache_write_nanos` applies and its default `0` means **free** —
  it does **not** fall back to the input price. Token splitting clamps negative values to 0
  and guarantees `input + cache_read + cache_write == prompt`.
- **`enable_peak_pricing=false` semantics changed.** When peak pricing is disabled,
  `period` is fixed to `""`: only `base` and `rates` rows with `period=""` apply;
  `peak` / `offpeak` rows are ignored (previously requests always used the off-peak
  columns). If a model only configured `peak`/`offpeak` rows while its base price is `0`,
  requests are now billed `0`. With `enable_peak_pricing=true`, peak/off-peak resolution is
  unchanged and an unevaluable schedule still fails closed to `peak`.
- **Schema: 26 tables, no in-place upgrade.** `sql/init.sql` now creates **26 tables**
  (was 24 in 0.3.1): the 23 base tables, `api_key_model_rate_limits` shipped in 0.3.0, and the
  new `ai_model_price_rates` and `ai_model_price_corrections`;
  `llm_usage_logs` adds `price_id`, `pricing_period`, `pricing_source`, and
  `fx_rate_micros`; cost columns are renamed as above. MySQL instances (0.3.x or older) are
  **not supported for in-place upgrade** — back up, re-initialize from the new
  `sql/init.sql`, and recreate downstream data. SQLite dev databases are rebuilt from
  AutoMigrate (delete the old file). 0.4.0 is fresh-install only: the incremental scripts
  shipped up to 0.4.0 (including `sql/20261216-rate-limit.sql`, which applies to pre-0.3.0
  instances only) must not be run against a 0.3.0 or 0.4.0 schema.

### Added

- **Price correction endpoint `POST /admin/model-prices/{id}/correct`.** Fixes a mistaken
  existing snapshot and recalculates the historical usage rows that reference it. The
  request requires explicit `peak_hours`, `base`, and `rates` (omitted or `null`
  fields are 400; the full price is replaced) and rejects `provider_model_id`, `currency`
  or `effective_at` if present (400). It returns `200` with
  `{"price": ..., "affected_usage_count": N, "skipped_upstream_count": M, "resynced_usage_count": R}`; unknown price
  is `404`. In a single transaction it rewrites the snapshot header and replaces all rate
  rows, recomputes `pricing_source='computed'` usage rows (`upstream`-reported rows keep
  their amounts and are counted as skipped), re-evaluates `pricing_period` when
  `peak_hours` changed for previously peak-enabled rows (keeping `""` for peak-disabled
  rows), converts platform amounts with the recorded `fx_rate_micros`, applies deltas to
  existing `daily_usage_summaries` rows for quota-counting usage, and appends an
  `ai_model_price_corrections` audit row with normalized before/after snapshot JSON, the
  usage counts, and `corrected_at`. Any failure rolls everything back; the model's pricing cache
  is invalidated after commit. Correcting a snapshot with no usage still updates the
  snapshot with counts `0`. Price **adjustments** remain append-only snapshots and never
  rewrite history.
- **`usage_count` and delete protection for price snapshots.** Price objects now carry
  `usage_count`, the number of `llm_usage_logs` rows referencing the snapshot (accurate in
  price lists and correction responses; `0` in create responses and the model's
  `current_price`). `DELETE /admin/model-prices/{id}` returns `409` with
  `price snapshot has billed usage; correct it instead of deleting` when any usage row
  references the snapshot; unreferenced snapshots remain deletable, and correction audit
  rows are never deleted with the price or model.
- **Model group price endpoints follow the nanos contract.**
  `POST /admin/provider-model-groups/{id}/prices` accepts the same `base` + `rates`
  string-nanos body as single-model create (all four `base` fields and each rate's
  `amount_nanos` are required). `DELETE /admin/provider-model-groups/{id}/prices/{price_id}`
  deletes the snapshots and their rate rows for every variant and returns `409` when any
  variant snapshot is referenced by usage. New
  `POST /admin/provider-model-groups/{id}/prices/{price_id}/correct` requires explicit
  `peak_hours`, `base`, and `rates`, corrects every variant snapshot at that effective time,
  recomputes historical computed usage, and returns
  `{"models": [...], "affected_usage_count": N, "skipped_upstream_count": M, "resynced_usage_count": R}`.
- **Context-length tiers and independent cache-write pricing** are expressible through
  `rates` rows without adding columns. The WebUI price editor edits four base prices plus
  extension rows, warns when peak pricing is disabled (only base and wildcard rows apply)
  and when `base_cache_write_nanos` is `0` while input price is `> 0` (cache writes are
  free), supports the "append adjustment" vs "correct and recompute history" flows with a
  confirmation dialog, and disables deleting snapshots with `usage_count > 0`. Usage and
  quota views render nanos using string/BigInt arithmetic.

## [0.3.1] - 2026-12-16

### Added

- **Credentials page and reference counts.** The console adds a credentials page (list with name,
  masked API Key, model/MCP reference counts and status, name search, create/edit/delete).
  Credential responses now include read-only `model_refs` and `mcp_refs` (row counts referencing
  provider models and MCP servers); credential names are unique after trimming and
  case-insensitive comparison on create and rename (`400 credential name already exists`).
- **Provider model group endpoints.** `POST /admin/provider-model-groups`,
  `PUT`/`DELETE /admin/provider-model-groups/{id}`,
  `POST /admin/provider-model-groups/{id}/prices`,
  `DELETE /admin/provider-model-groups/{id}/prices/{price_id}`, and
  `POST /admin/provider-model-groups/{id}/variants` manage `(provider, model_id)` groups and their
  credential variants transactionally: group updates sync model-level fields across variants,
  price writes/deletes apply to every variant, variant creation copies the representative's
  model-level fields and all price snapshots (including future-dated snapshots) with their rate
  rows, and deleting a group is refused with 409 while any variant is a service-model target. `GET /admin/provider-models` now populates
  `current_price`.
- **Provider page aggregation and multi-credential UI.** The providers page aggregates model
  entries by `(provider, model_id)`, expands them into credential variants, allows selecting
  existing/new/no credentials, edits model-level display name/capabilities/prices once with
  transactional sync to all variants, maintains each variant's credential/URL/enabled state and
  connectivity test, and shows credential names in service-model upstream candidates.
- **Anonymous model discovery.** `POST /admin/provider-models/discover` allows `credential_id=0`
  with an empty `api_key` to query the upstream `/models` anonymously without sending an
  `Authorization` header; `api_key` is retained for compatibility.

## [0.3.0] - 2026-12-16

### ⚠️ Breaking

**The model routing contract is replaced: a public service model (`service_models`) now
routs to 1..N upstream provider models (`provider_models`) through scoped, prioritized target
edges, instead of key-bound `ai_models` with a `role=primary/fallback` pair.** There is no
automatic migration and no dual-write compatibility layer.

- **Tables**: `ai_models` is renamed `provider_models` (one row = provider + one key + one
  upstream `model_id`; it no longer stores an `api_key`). New: `service_models` (the public
  downstream name + its `routing_strategy`), `service_model_targets` (the N:N edges carrying
  `scope` / `scope_id` / `priority` / `enabled`), `api_key_service_models` (key visibility,
  replacing `api_key_models`). Deleted: `model_routers`, `api_key_models`,
  `llm_usage_logs.router_id`, the eight `settings.auto_router_*` columns.
  `llm_usage_logs` / `daily_usage_summaries` gain `service_model_id` and rename
  `ai_model_id` → `provider_model_id`; `ai_model_prices` renames its `ai_model_id` →
  `provider_model_id`; `api_key_models`/BYOK columns (`user_key_required`, binding `api_key`,
  `role`, `sort_order`) are gone. `sql/init.sql` then created **23 tables** (was 22 — the
  three guardrail/MCP tables stay; `model_routers`/`api_key_models` are removed).
- **Upgrading**: existing MySQL instances are **not** supported for in-place upgrade — back
  up, re-install with the new `sql/init.sql`, and re-create downstream names and routing
  edges (the old database cannot derive them). The six `sql/2026*.sql` incremental scripts
  (`20261123-cost-billing.sql`, `20261124-auto-routing.sql`, `20261124-model-capabilities.sql`,
  `20261130-model-compat-options.sql`, `20261214-guardrails.sql`, `20261214-mcp-gateway.sql`)
  and `sql/20261216-rate-limit.sql` apply to **pre-0.3.0 (0.2.x) only** and must not be run
  against a 0.3.0 or 0.4.0 schema. SQLite dev databases are rebuilt from AutoMigrate (reset
  the file).
- **Endpoints**: `/admin/models` → `/admin/provider-models` (CRUD, `/discover`,
  `/{id}/connectivity`, `/{id}/prices`); the seven `/admin/model-routers*` endpoints are
  removed. New: `/admin/service-models` CRUD, `/admin/service-models/strategies`,
  `/admin/service-models/{id}/preview`, and `/admin/service-models/{id}/targets` (+
  `/{target_id}`). `POST /admin/import` accepts the five-section payload
  (`credentials`, `provider_models`, `service_models`, `targets`, `keys`) in the order
  `user_groups → users → credentials → provider_models → service_models → targets → keys`.
  `GET /admin/usage/export` is unchanged (usage export).
- **Keys**: bindings are `service_model_id` sets — `role`, `sort_order`, `api_key` and
  `has_key` are gone; deleting a service model clears its targets, key bindings and
  `guardrail_bindings.scope=model` bindings in one transaction; deleting a provider model
  is refused while any target edge references it (409); `scope=model` guardrail bindings now
  point at `service_models.id`.
- **Data-plane contract**: the request must name a downstream service model (no `primary`
  fallback, no `provider/model_id` prefix disambiguation, no `auto` pseudo-model). Response
  bodies / `response_states.request_model` / `/v1/models` echo the downstream `name`; the
  served upstream `model_id` is reported in `X-AIGate-Routed-Model` (and
  `X-AIGate-Fallback-Model` when fallback applied). `X-AIGate-Router-Id` is removed.
  Upstream credentials are resolved live from the selected candidate's `credential_id`
  (first header secret) with **no** fallback to a model-owned key; an unavailable credential
  skips to the next candidate and only fails the request when every candidate is unusable.
- **Error message mapping** (contractual, English):

  | Scenario | 0.2.x | 0.3.0 |
  | --- | --- | --- |
  | `model` missing | chat/Responses fell back to primary; Anthropic `model is required` | `model is required` (400) |
  | downstream name not found | — | `unknown model` (400) |
  | name exists but not bound to this key | `requested model is not bound to this key` | `model not allowed for this key` (400) |
  | candidate set empty | `no available model for this key` | `no available upstream model for this model` (400) |
  | credential missing/disabled/undecryptable | silently fell back to the model's own `api_key`; decrypt failure → 500 | skip to next candidate (`slog.Warn`); all candidates unusable → 500 `internal server error` + `slog.Error` |
  | unknown routing strategy | — | `routing strategy is not available` (400) |

  The BYOK-only message `the bound model requires a user-provided key, but none is configured
  on this binding` is removed with BYOK.
- **`AGENTS.md` compatibility exception**: the repository convention that v0.x keeps API and
  configuration backwards compatible is explicitly waived for this release (a deliberate,
  breaking refactor). The `decision` routing strategy remains the sole registered strategy;
  `DecisionCaller`/`BreakerSource` now key on `service_model_id` instead of `router_id`.
- **Version note**: the historical `[0.2.0]` section already contains the sentence "Version
  bumped to `0.3.0`" (it described a column-adding migration script at the time). That is a
  different, older statement and does not refer to this release; this `[0.3.0]` entry is the
  actual `internal/version.Version` value.
- **Dashboard / CLI**: the console's routing page becomes the "Service models" page
  (providers page keeps upstream models); `aigatectl` renames `models` → `provider-models`
  and `routers` → `service-models` (70 commands; 85 admin routes, 56 wrapped, 22 MCP/guardrail
  plus 3 request-log and 4 target endpoints not wrapped).

### Added

- `provider_models` / `service_models` / `service_model_targets` / `api_key_service_models`
  entities and schema, with a normalized `service_models.name_key` unique index and target
  uniqueness `(service_model_id, provider_model_id, scope, scope_id)`.
- Routing chain: most-specific scope tier (`key > user > group > global`) without tier
  fallback, candidate set ordered by `(priority, provider_model_id)`, per-request quota
  check once, and **in-candidate-set** fallback when retries are exhausted.
- Console "Service models" page and provider-model editing on the providers page; usage
  views show both `provider_model_id` and `service_model_id`.
- Import payload with `credentials` and `service_models`/`targets` sections; preview result
  is now `{service_model_id, strategy, provider_model_id, model_id, model_name, cause, detail}`
  with no `fallback` field (`cause` uses `first_candidate`).
- **Rate limiting on the three inference ingresses.** `POST /v1/chat/completions`,
  `POST /v1/messages` and `POST /v1/responses` now enforce three independent 60-second
  fixed-window bucket groups (RPM and TPM each): key overall (`api_keys.rpm_limit` /
  `tpm_limit`), key × downstream service model (new `api_key_model_rate_limits` table,
  exposed as `model_rpm_limit` / `model_tpm_limit` maps keyed by downstream
  `service_models.name`), and upstream provider model (`provider_models.rpm_limit` /
  `tpm_limit`, counted against the `provider_model_id` actually selected). `0` = unlimited.
  RPM is counted once per request and never refunded; TPM reserves the input estimate plus
  an output reserve (default 1024) and settles against real usage at request end
  (multi-return / less-make-up). An upstream whose bucket is full is skipped for the next
  candidate; all full with no attempt → `429` (breaker-only skips keep `502`), and
  `background:true` Responses reserves the primary upstream before creating the queued row.
  `/v1/decisions`, `/v1/systemone`, internal routing decision calls, the MCP plane and
  `GET /v1/models` are not rate limited.
- **Shared Redis counters and 429 semantics.** New `-redis-url` / `AIGATE_REDIS_URL`
  (default empty): without Redis the limiter is in-process and enforced per instance only
  (startup warning `redis is not configured; rate limits are enforced per instance only`);
  `redis://` / `rediss://` share counters across replicas through `aigate:rl:`-prefixed
  keys with a 60 s TTL, and an invalid URL rejects startup (`invalid redis-url: ...`).
  A failed startup Ping only warns; Redis command errors fail open with `slog.Warn` and no
  failover to in-process counting. Rate limiting is **always** `429` with `Retry-After`
  (seconds, ≥ 1), unrelated to `-quota-exceeded-status`; OpenAI-style error body on
  chat/responses, Anthropic `rate_limit_error` envelope on `/v1/messages`, with messages
  `Key rate limit exceeded (rpm|tpm)`, `Key model rate limit exceeded (rpm|tpm)` and
  `Upstream model rate limit exceeded`. No `X-RateLimit-*` headers or new webhook events.
- **Schema, admin fields and console.** `sql/init.sql` now creates **24 tables** (was 23),
  adding `api_key_model_rate_limits` (so it shipped in 0.3.0); `sql/20261216-rate-limit.sql`
  is the upgrade-only, non-idempotent MySQL script for pre-0.3.0 instances (0.3.0 fresh
  installs already include it; 0.4.0 is fresh-install only). Admin key CRUD accepts/returns `rpm_limit`, `tpm_limit`,
  `model_rpm_limit`, `model_tpm_limit` (negatives → 400 with English messages, unknown
  downstream names → 400; PUT maps are per-metric whole replacements), provider-model CRUD
  accepts `rpm_limit` / `tpm_limit`, the keys page gains RPM/TPM inputs plus a per-model
  limit editor and the provider models page gains RPM/TPM inputs. Import is deliberately
  not extended this release. Limits are read in real time so changes take effect
  immediately; deleting/disabling keys or models needs no bucket cleanup (60 s TTL).
  All fields are optional with default `0` = unlimited, so this remains backwards
  compatible in both API and configuration.

### Removed

- `model_routers` table/endpoints, `ai_models` table, `api_key_models`, `auto` pseudo-model,
  `user_key_required`/BYOK, `role`/`sort_order`, per-binding `api_key`, `llm_usage_logs.router_id`,
  `settings.auto_router_*`, `X-AIGate-Router-Id`, and the `provider/model_id` prefix matching.

## [0.2.11] - 2026-12-15

### Added

- **Model metadata aliases.** Upstream `/models` listings are now normalised into one capability
  truth shape (id, display name, context window, max output, image support, effort levels),
  accepting capability-rich responses as well as the legacy OpenAI / Anthropic /
  Gemini shapes. `POST /admin/models/discover` returns those parsed values in a new `model_info`
  array while `models` stays a `string[]`, and the console shows a capability summary per fetched
  model and saves it with the selected models. `GET /v1/models` now projects the same truth into
  the aliases downstream agents read (`name`, `display_name`, `context_length`,
  `max_input_tokens`, `input` / `input_modalities`, `output_modalities`, `mode`, `effort`,
  `supported_reasoning_levels`, `reasoning`) on top of the unchanged four capability fields.
  `max_input_tokens` is a derived input ceiling (`context_window - max_output_tokens`), never a
  pass-through of an upstream value; non-positive results are omitted. Capability-derived aliases
  are omitted when unconfigured, identity/constant aliases are always present. No schema change.
  See `docs/API.md` §2 (`GET /v1/models`) and §3.1 (`POST /admin/models/discover`).
- **MCP gateway (M1).** `/mcp`, `/mcp/{name}`, `/mcp/sse` and `/mcp/enabled` (originally behind
  a `-mcp-enabled` / `AIGATE_MCP_ENABLED` switch, default `false`; removed in Unreleased)
  aggregate registered upstream
  MCP servers behind `sk-` key authentication with per-key server/tool grants, server-prefixed
  tool names, Streamable HTTP and legacy SSE, and session-to-key binding. Admin CRUD, connectivity
  probes and tool catalogs live under `/admin/mcp/servers*`; keys carry a replaceable
  `mcp_servers: [{server_id, name, prefix, allowed_tools}]` grant view, and the console gains an
  MCP servers page. Tool calls are audited in `mcp_tool_calls` (metadata only, no bodies or
  credential plaintext) with `-mcp-call-retention-days` / `AIGATE_MCP_CALL_RETENTION_DAYS`
  (default 30). MySQL upgrades use the re-runnable `sql/20261214-mcp-gateway.sql`. See
  `docs/mcp.md` and `docs/API.md` §3.13/§5.
- **Log callbacks with Langfuse.** A new `-callback` / `AIGATE_CALLBACK` switch selects a
  pluggable log-callback implementation; the first one (`langfuse`) pushes one trace and one
  generation per inference request (chat completions, Anthropic messages and Responses, streamed
  or not, successes and failures) to the Langfuse ingestion API. Content is sent in full by
  default and can be redacted with `log_content=false`; credentials belong in
  `-callback-config-file`. Delivery is asynchronous and best-effort and never blocks the data
  plane. See `docs/log-callback.md` for coverage and limits.
- **Langfuse v4 (OTLP) callback.** A new `langfuse_otel` implementation sends one
  OTLP/HTTP JSON generation span per inference request to `/api/public/otel/v1/traces`,
  for Langfuse v4 `events_only` deployments where the legacy ingestion endpoint rejects
  trace and observation events. It shares the configuration parsing and the event field
  helpers with the existing `langfuse` implementation and needs no new dependencies. See
  `docs/log-callback.md`.

### Added

- **Guardrails now inspect request and response text on every inference ingress** — four
  kinds (`keyword`, `llm_judge`, `decision_model`, `http`), three stages (`pre_call`,
  `post_call`, `logging_only`) and site/model/key bindings, all configured through the new
  `/admin/guardrails*` and `/admin/guardrail-runs*` admin routes and the "Guardrails" console
  page. `pre_call` can block (`400 guardrail_violation`) or mask text before it reaches the
  upstream; `post_call` runs on the response side; `logging_only` only records hits and never
  changes traffic. Streaming uses `off` / `observe` / `buffer` modes, with v1 fixed to
  `block_only` rewriting. Guardrails are additive: with none configured the data-plane
  behaviour is unchanged apart from one atomic snapshot read.
- **Three incremental response headers and three webhook events make guardrail decisions
  observable.** `X-AIGate-Guardrails` lists the executed guardrails, `X-AIGate-Guardrail-Outcome`
  gives the final decision (`allow` / `flag` / `mask` / `block` / `error`), and
  `X-AIGate-Request-Id` (shared with the existing request-log contract) correlates a request
  with its `guardrail_runs` rows. The new `guardrail.blocked`, `guardrail.flagged` and
  `guardrail.error` event types can be subscribed to like any other webhook event. Error bodies
  keep the standard envelope but may set `type` to `guardrail_violation` (`400`),
  `guardrail_unavailable` (`503` under `fail_closed`), `unknown_guardrail` (`400`) or
  `guardrail_reload_failed` (`500` on the admin plane), plus `guardrail_name`,
  `guardrail_kind`, `stage` and `categories`.
- **Preset patterns, policy templates and a test panel** — 85 embedded content-filter
  patterns with RE2-compatible assertions (`/admin/guardrails/presets`, `/admin/guardrails/kinds`),
  16 policy templates that instantiate in one transaction and always produce **disabled,
  unbound** guardrails (`/admin/guardrails/templates`, `.../templates/{id}/instantiate`), and
  `POST /admin/guardrails/{id}/test` for trying a configuration against sample text. The test
  panel does not write `guardrail_runs` or emit webhooks, but judge/decision/HTTP guardrails
  **do make real upstream calls**, so it is rate-limited to 20 calls per minute per admin.
- **`-guardrail-run-retention-days`** (`AIGATE_GUARDRAIL_RUN_RETENTION_DAYS`, default `0` =
  keep forever, `0`–`36500`) controls pruning of `guardrail_runs` rows, with the same
  "prune once at startup, then hourly" behaviour as `webhook-delivery-retention-days` /
  `response-retention-days`. Audit records therefore do not grow forever only when an operator
  explicitly opts in.
- **MySQL schema migration** — three new tables (`guardrails`, `guardrail_bindings`,
  `guardrail_runs`) in `sql/init.sql` for fresh installs, plus the idempotent
  `sql/20261214-guardrails.sql` for in-place upgrades. No existing table is altered; SQLite
  continues to be handled by `AutoMigrate`. Deployment, operations and the v1 known limits are
  documented in `docs/guardrail.zh-CN.md`.
- **The caller cannot weaken a guardrail through the request.** `metadata.guardrails` only
  *names* guardrails to enable and is stripped before forwarding; there is no opt-out key, so
  disabling a guardrail is an admin-console action (`enabled=false` or removing bindings).

### Fixed

- **The provider form no longer discards an API key silently.** Typing a key without a
  credential name used to skip credential creation entirely while still saving the models, so
  every later "test connectivity" hit the upstream unauthenticated and reported
  `invalid_api_key` with no hint that the key was never stored. Saving now stops with an
  explicit message instead (masked values that mean "keep the stored key" are not affected, and
  leaving the key blank while keeping the credential name still means "keep the stored key").
- **The connectivity probe says when no local key is configured.** If a model resolves to an
  empty upstream key and the upstream answers 401, the failure message now appends
  `no upstream API key is configured for this model ...`, so a missing credential is not
  mistaken for a wrong one. `error_kind` stays `invalid_api_key`, and an empty key alone is not
  treated as a failure, because local Ollama / vLLM endpoints often need no auth.

### Changed

- **Minimum Go version raised to 1.27.** `go.mod`, the CI container image and the
  Dockerfile build stage now require Go 1.27; the GitHub workflows follow `go.mod`.
- **Private and loopback upstreams are now allowed by default.** A self-hosted gateway's
  upstreams are frequently local or on the intranet (Ollama / vLLM, a self-hosted model
  service, a local API proxy such as one-api), and strict-by-default made the console's
  "fetch model list" step fail with `network unreachable: target address not allowed:
  127.0.0.1` on a provider that was in fact reachable. `-allow-private-upstreams` /
  `AIGATE_ALLOW_PRIVATE_UPSTREAMS` now default to `true`; run with `=false` for the previous
  strict behaviour.
- **The always-denied set is unchanged.** Cloud metadata endpoints, link-local, unspecified,
  multicast/broadcast, `0.0.0.0/8`, `192.0.0.0/24`, `240.0.0.0/4` and the TEST-NET ranges stay
  blocked in every configuration, and URL, dial-time and redirect validation still run on every
  outbound request (upstreams and webhook receivers alike).

## [0.2.10] - 2026-12-09

### Added

- **Upstream failures no longer surface as user-visible errors** — three layers, all opt-in per
  model through `compat_options`, all defaulting to the previous behaviour:
  - **L1 retry** — `max_retries` now applies to **every** data-plane route (`/v1/chat/completions`,
    `/v1/messages`, the `chat` conversion route, the `messages` route and the
    `openai-responses` passthrough), not just the last two. Retries happen before any byte
    reaches the client, on connection failures, `429`, `5xx` and `529`, with the same 1 s / 3 s
    backoff. Request bodies are replayed through `GetBody`, and every abandoned response body is
    drained and closed so a retry cannot leak a connection.
  - **L2 circuit breaker** — `breaker_threshold` / `breaker_cooldown_seconds` open a per-model
    breaker after N consecutive availability failures **within a 60 s window**. While open, the model
    is skipped entirely (including as a fallback target), so a request is not sent into an upstream
    that is already down. The counter is cleared by a success, by a failure more than the window
    after the previous one, and by the cooldown elapsing — so a single blip never accumulates into a
    trip, a model that fails twice a day is never tripped, and an upstream that stays down still
    gets a probe after its cooldown instead of being skipped forever.
  - **L3 fallback** — `fallback: "on"` switches to the next `role=fallback` model bound to the key
    (by `sort_order`) once retries are exhausted. The model actually used is reported in the
    `X-AIGate-Fallback-Model` response header, on every ingress (`/v1/chat/completions`,
    `/v1/messages`, `/v1/responses`) and on both streaming and non-streaming requests; the header
    is set before the attempt starts, because response headers are only mutable before the first
    byte is written. Its absence means no fallback happened.
- **Three hard rules keep fallback from corrupting a response or hiding a bug**:
  - it only happens **before the first byte is written** — falling back mid-stream would emit a
    second `response.created` and break the client's SSE state machine;
  - a fallback target whose `context_window` cannot hold the same history is skipped, so the
    switch cannot immediately fail with a context-length error;
  - `4xx` responses never trigger a retry or a fallback — the request itself is at fault, and
    switching models would only mask the defect.

## [0.2.9] - 2026-12-09

### Fixed

- **Tool results containing images no longer blow past the upstream context window** — tools such
  as `view_image` return `[{"type":"input_image","image_url":"data:image/png;base64,..."}]`. The
  chat route only looked for a `text` field in those parts and, finding none, JSON-serialised the
  whole array into the `tool` message, so the base64 payload was tokenised as ordinary text. A
  single 1.6 MB screenshot costs about 1.13 M tokens that way — past minimax-m4's 1,024,000-token
  window — and the upstream answered with a blanket
  `400001 the request was rejected by an internal MaaS component`. Because clients resend the
  whole history every turn, one screenshot wedged the conversation permanently. The chat route now
  extracts images from tool results and sends them as real `image_url` parts on a `user` message
  following the tool results, matching what the Anthropic `messages` route has always done; the
  tool message keeps only its text parts plus a short marker. Measured on the failing conversation,
  the same 2 MB request drops from about 1.13 M prompt tokens to 110,299 and returns `200`.
  Images are flushed only after the whole run of tool results, so an assistant message's parallel
  `tool_calls` stay answered by contiguous `tool` messages.

## [0.2.8] - 2026-12-09

### Fixed

- **Histories that start with a tool call no longer fail on TokenPlan upstreams** — a Responses
  `input` whose first item is a `function_call` / `custom_tool_call` (common after compaction,
  trimming, or resuming mid-conversation) translated to a chat `messages` array that begins with
  an `assistant` message carrying `tool_calls`. Some chat-completions upstreams (Tencent Cloud
  TokenPlan's MiniMax and Kimi) require the first non-system message to be `user` and otherwise
  reject the request with `400001 the request was rejected by an internal MaaS component`.
  Because clients resend the whole history every turn, one such turn wedged the conversation
  permanently. The chat route now prepends a short, instruction-free `user` message when the
  sequence would otherwise start with `assistant` or `tool`; requests that already start with a
  `system` / `developer` / `user` message are left untouched.
- **Truncated histories ending on a tool call no longer fail on TokenPlan upstreams** — a history
  that stops right after a `function_call` / `custom_tool_call` (the call was issued but its result
  was never written back, e.g. after compaction, trimming, or resuming mid-conversation) translated
  to a chat `messages` array ending with an `assistant` message whose `tool_calls` are unanswered.
  The same upstreams reject that shape with the same `400001`, wedging the conversation for the
  same reason. The chat route now appends a placeholder `tool` result for every unanswered call;
  the placeholder says explicitly that no result was recorded, so the model does not mistake it for
  a real tool run. Already balanced sequences are left untouched.

## [0.2.7] - 2026-12-08

### Fixed

- **Codex MCP and `apply_patch` tools reach chat-completions upstreams** — when `/v1/responses`
  was translated to chat completions (e.g. Kimi, DeepSeek or any `openai-completions` model),
  only `function` tools were declared. Codex sends MCP servers as `namespace` tools and
  `apply_patch` as a `custom` tool, so the model saw none of them: it typically replied with one
  sentence about what it was going to do and the turn ended a few seconds later. The chat route
  now uses the same tool mapping as the Anthropic `messages` route: `namespace` tools are
  flattened to `namespace__name`, `custom` tools are projected to a single `input` string
  parameter, `additional_tools` input items are declared, and `tool_choice` naming a tool is
  rewritten to the flattened name. Calls come back as `function_call` with `namespace` or as
  `custom_tool_call` (streaming emits `response.custom_tool_call_input.done`), and history
  `custom_tool_call` / `custom_tool_call_output` items are replayed instead of dropped.
- **Completed chat streams are no longer billed as 502** — after `data: [DONE]` the gateway kept
  reading until the upstream closed the connection. Codex disconnects as soon as it receives
  `response.completed`, so the read failed with `context canceled` and a successful request was
  logged as `502` with zero tokens. The OpenAI-compatible stream now returns on `[DONE]`, and a
  read error after the upstream already finished is recorded as `200` with its usage (and the
  round is persisted when `store` is on).

## [0.2.6] - 2026-12-08

### Fixed

- **WebP screenshots no longer break Anthropic conversations** — Anthropic intermittently
  rejects some WebP images (large, lossless, ICC-tagged — the kind screenshot tools export)
  with `400 Could not process image`. Because Codex-style clients resend the whole history
  every turn, one such image made every following turn fail until the history was
  compacted. Inline images bound for an Anthropic upstream (the `/v1/responses` `messages`
  route and chat-to-Anthropic translation) are now normalized: WebP is re-encoded as PNG at
  its original size, and images over 8000 px or 5 MB are scaled down (PNG, falling back to
  JPEG q85). This includes extended WebP files that set the alpha flag on a lossless
  payload, which Go's decoder rejects on its own. Images that cannot be decoded, and GIFs,
  are forwarded unchanged, and conversions are cached so a repeated history image is
  decoded once.

## [0.2.5] - 2026-12-08

### Changed

- **The data-plane request body limit now defaults to 200 MiB** (was 1 MiB) —
  `-max-request-body-mb` / `AIGATE_MAX_REQUEST_BODY_MB` still accepts 1–1024, and the
  admin and user planes stay at 1 MiB. Codex-style clients resend the whole history plus
  screenshots on every turn, so the old default turned ordinary long conversations into
  `413 request body too large`, and context compaction (which also uploads the full
  history) failed for the same reason. Deployments that set the variable explicitly are
  unaffected.

## [0.2.4] - 2026-12-07

### Fixed

- **`developer` messages no longer break OpenAI-compatible chat upstreams** — Codex sends
  its instructions as `role: developer`. When a `/v1/responses` request was translated to
  `/v1/chat/completions`, that role was forwarded as is, and upstreams that only accept
  `system` / `user` / `assistant` / `tool` (for example Tencent Cloud TokenHub) rejected
  every turn with `400001 request parameters are malformed`. The gateway now rewrites
  `developer` to `system` before calling a chat-completions upstream; `developer` already
  has system-level priority, so the prompt meaning is unchanged.

## [0.2.1] - 2026-12-07

### Fixed

- **Model `context_window` / `max_output_tokens` now constrain forwarding, not just the
  console** — before, a client (Codex) that sized `max_output_tokens` from the capability
  table could send an output budget above what the upstream model accepts, and the upstream
  answered `400` while the gateway only reported a generic error. `/v1/responses` and
  `/v1/chat/completions` now cap the requested output to `min(model max_output_tokens,
  context_window − estimated input − 4096)`, with a floor of 1024 tokens. The cap only
  tightens; a stricter key-level limit still wins, and models without the two fields behave
  exactly as before.
- **Upstream 4xx/5xx bodies are passed through on the Responses stream path** — when a
  translated (`/v1/responses` ⇄ chat completions) request failed before any response event
  was produced, the gateway replaced the upstream error body with its own
  `upstream returned status N`. Callers now see the real cause (quota exhausted, invalid
  API key, `max_tokens` over limit, malformed parameters) instead of a status code.

## [0.2.0] - 2026-12-07

### Added

- **Model compatibility options (`compat_options`) for `/v1/responses`** — `ai_models`
  gains a `compat_options` JSON object (also on `POST`/`PUT /admin/models`, the model
  response and `POST /admin/import`), strictly validated (unknown fields and out-of-range
  values are rejected with a `400` naming the field). It adapts Responses traffic per
  model: default / capped `max_output_tokens`, default `reasoning.effort`, fixed
  `upstream_headers` (e.g. `anthropic-beta`), `reasoning_history` filtering for
  `openai-responses` passthrough (`keep` / `openai_only` / `drop`), `repair_history`
  (drops foreign or mismatched item ids and repairs tool-call history, so switching models
  mid-session no longer fails with `400`), and `strip_images`. Models without the option
  behave exactly as before. Upgrade path: `sql/20261130-model-compat-options.sql`.
- **Responses ⇄ Anthropic Messages route** — with `compat_options.responses_route:
  "messages"`, `anthropic-messages` models are translated directly instead of through chat
  completions, keeping `system`, signed thinking blocks (replayed on the next turn via
  `reasoning.encrypted_content`), adaptive or budget thinking with effort mapping,
  `custom` tools such as Codex `apply_patch` (returned as `custom_tool_call`), namespace
  tools and images inside tool results. History is repaired before conversion; the route
  retries before the first byte (`max_retries`), retries once without history thinking
  when a signature is rejected, enforces `stream_idle_timeout_seconds`, and turns a
  context-length `400` into `response.failed` with `code: context_length_exceeded` so
  Codex compacts and retries. Streaming, non-streaming, `store` and `background` are
  supported.
- **Configurable data-plane body limit** — `-max-request-body-mb` /
  `AIGATE_MAX_REQUEST_BODY_MB` (default `1`, range 1–1024) raises the `/v1/*` request body
  limit for agent clients that resend full histories and screenshots; admin and user
  planes stay at 1 MiB.

- **Request-log plugin capability (pluggable raw request/response capture)** — request
  logging is now a replaceable capability: one `requestlog.Plugin` interface, a named
  registry (`Register` / `Names` / `Open`), and an edge middleware that tees the raw
  client-side request and response bodies (including raw SSE bytes) for every inference
  ingress, then writes asynchronously through a bounded queue so the data plane is never
  blocked. Each captured request carries the request ID returned in the
  `X-AIGate-Request-Id` response header. Three implementations ship in-tree: `none`
  (no-op), `sqlite` (its own `request_logs` table in a local SQLite file) and `es`
  (Elasticsearch 8.x/9.x over stdlib `net/http`, no new dependency). Each implementation
  owns its own schema and configuration; the core `sql/init.sql` is untouched, so
  **no SQL migration is needed (不需要 SQL 迁移；核心 schema 未变)** — MySQL deployments
  need no incremental script. Enabled by three new flags: `-request-log` /
  `AIGATE_REQUEST_LOG` (default `none`), `-request-log-config` /
  `AIGATE_REQUEST_LOG_CONFIG` (default empty, inline JSON object) and
  `-request-log-config-file` / `AIGATE_REQUEST_LOG_CONFIG_FILE` (default empty, JSON file
  path; takes precedence, and is where ES credentials belong so they stay out of argv).
  The capability is **off by default (默认关闭)**: with `none` the middleware is not
  installed and no request/response body is written to disk. Admin read endpoints
  `GET /admin/request-logs` (paginated metadata-only rows) and
  `GET /admin/request-logs/{id}` (full entry with bodies and whitelisted headers) are
  registered only when a plugin is enabled; the list accepts **13 filter parameters**
  (`start`, `end`, `api_key_id`, `api_key_hash`, `model`, `path`, `status_code`,
  `stream`, `min_latency_ms`, `max_latency_ms`, `q`, `page`, `page_size`) with a shared
  half-open UTC `[start, end)` range and a 10000 result window. Credential headers are
  hashed, never stored, and the raw plugin config is never logged. A new **Request logs**
  page in the WebUI lists metadata and expands a row into the full request/response
  bodies. See `docs/request-log.md` / `docs/request-log.zh-CN.md` for the plugin
  contract, per-implementation configuration, retention and the three-step recipe to
  add another implementation.

- **Request-log `cls` implementation (Tencent Cloud Log Service)** — a fourth built-in
  implementation writes captured request/response records to Tencent Cloud CLS and fully
  implements `Write` / `Search` / `Get`, so the admin list/detail and the WebUI page work
  unchanged. Built on `tencentcloud-sdk-go` (`DescribeIndex` / `ModifyIndex` /
  `SearchLog` / `UploadLog`); the `LogGroupList` for `UploadLog` uses a hand-written
  protobuf encoder, so no `protoc` toolchain is needed. `Init` probes the topic index and
  creates or fills it automatically, validating field types (**fail-fast**: refuses to
  start if probing fails or an existing field has the wrong type), so the key needs
  `ModifyIndex`. Configuration is `region`, `topic_id`, `secret_id`,
  `secret_key`, `timeout`, `compress_type`. **No `retention_days`**: CLS cannot delete by
  condition, so retention is owned by the log topic lifecycle configuration and the
  gateway never prunes. `Search` / `Get` default to the last 7 days; `Search` issues two
  calls (results + `count(*)`) with `total` degrading to 0 if the count fails; `page_size`
  is capped at 500; `q` is escaped so it cannot open a CQL SQL pipe.

- **`auto` pseudo-model (cost-aware routing)** — `GET /v1/models` now lists an `auto`
  entry (owned_by `aigate`) when enabled, and `model: "auto"` on
  `/v1/chat/completions`, `/v1/messages` and `/v1/responses` is routed to the cheapest
  bound model that can handle the request. Candidates are the key's own bindings, using
  the same resolvability filter as `/v1/models` (a `user_key_required` binding with no
  key is excluded, so a routed request never fails for a reason the caller did not
  cause); decision-protocol models are always excluded. Short, single-turn requests that
  hit a local "this is simple" signal skip the classifier and take the cheapest priced
  candidate; everything else asks the configured decision model (a `choice` question
  built from the candidate list, described only by *relative* price tier, never absolute
  numbers). Every failure — no decision model, timeout, non-200, an unknown or
  out-of-pool choice — falls back to the key's primary model, so `auto` never turns a
  normal request into an error. A process-local circuit breaker (30s default cooldown)
  stops repeated timeouts. The response body still echoes `auto`; the model actually used
  is reported in the `X-AIGate-Routed-Model` header. If a key binds a real model named
  `auto`, that explicit binding wins over the pseudo-model. **Billing**: the decision
  call is recorded in usage detail but does *not* count toward quota — a new
  `llm_usage_logs.count_toward_quota` column (default `1`) excludes such rows from the
  global/user/key/group token sums and the cost sum, and the daily rollup is skipped for
  them, so `quota_day` is unaffected too. Existing rows default to `1`, so upgrading
  changes no current behavior. MySQL deployments need
  `sql/20261124-auto-routing.sql`.

- **Model routers (configurable routing rules)** — routing is now a first-class
  resource rather than a single site-wide switch. A new `model_routers` table holds one
  row per rule: a name, a **strategy**, strategy-private `config` JSON, a **scope**
  (`global` / `group` / `user` / `key`) plus scope id, a `priority`, and an enabled
  flag. Adding a strategy needs no schema change, no data-plane change and no page
  change: it is one Go type implementing the `Strategy` interface (`Name`, `Describe`,
  `ValidateConfig`, `Select`) registered in an `init`, and the admin API publishes each
  strategy's field list so the console renders its form from the server's descriptor.
  `decision` (the previous `auto` behavior) is the first strategy. A request is matched
  to exactly one rule: the most specific scope wins (`key` > `user` > `group` >
  `global`), and within one scope the lowest `priority` wins; duplicate
  `(scope, scope_id, priority)` is rejected at write time rather than resolving
  randomly at run time. Only requests naming `model: "auto"` are routed — a request
  naming a real model is untouched. The circuit breaker is per router, so one dead
  decision model does not stop the others. `llm_usage_logs` gains `router_id` so usage
  can be aggregated per rule, and the routed model and matched rule are returned in the
  `X-AIGate-Routed-Model` and `X-AIGate-Router-Id` response headers. Upgrading migrates
  an existing `settings.auto_router_*` configuration into one `global` `decision` rule
  named `auto` (only when it was enabled), so behavior is unchanged after the upgrade;
  the old settings columns are kept for one release as a rollback path and are no
  longer read. MySQL deployments need `sql/20261124-auto-routing.sql`.

- **Model routing admin API and console page** — seven admin endpoints manage rules:
  list, create, read, update, delete, plus `GET /admin/model-routers/strategies` and
  `POST /admin/model-routers/{id}/preview`. The strategies endpoint publishes each
  strategy's config field list (`string`/`int`/`bool`/`enum`/`model`, with defaults,
  ranges and required flags) so a client renders a strategy's form without hardcoding
  it; the preview endpoint runs a rule's strategy for a real key and reports the model
  and cause it would pick without sending anything upstream — including the case where
  it would fall back to the key's primary model. Structural validation (name, strategy,
  legal scope, scope id, unique priority) lives in the admin plane and config validation
  is delegated to the strategy, so a misconfigured rule is a `400` rather than a runtime
  surprise; the strategy normalizes `config` on write. The console gains a **Model
  routing** page (`/ui/model-routers`) with a rules table, an edit drawer whose strategy
  fields come from the server, and a preview panel. `aigatectl routers` is still to
  come.

- **Gemini upstream protocol** — `ai_models.model_type` gains `gemini-generate-content`,
  so a model can be backed by the Google Generative Language API
  (`https://generativelanguage.googleapis.com/v1beta`). All three chat ingresses reach it,
  cross-protocol translated as usual: text (single and multi-turn), tool calling
  (single-round and multi-round with `thoughtSignature` round-tripping), streaming, and
  images. Images become `inlineData` for base64 data URIs and `fileData` for `https` URLs
  with a known extension; the gateway never downloads an image itself, so the user-supplied
  URL is fetched by Google instead of becoming a new outbound request from the gateway.
  `thoughtSignature` rides on the returned tool-call `id` as `call_xxx_ts_<signature>` and is
  stripped back to the base id before the request reaches Gemini, with Gemini's
  `skip_thought_signature_validator` sentinel covering clients that do not echo the id.
  `reasoning_effort` maps to `thinkingBudget` on the 2.5 family (per-model ranges) and to
  `thinkingLevel` on Gemini 3 and later, because `thinkingBudget` was removed there; an
  unrecognised model name omits `thinkingConfig` rather than guessing a budget that would be
  rejected. `n > 1` returns 400, since only the first candidate would otherwise be returned.
  Known degradation: through `/v1/responses` the signature always falls back to the sentinel,
  because that ingress does not carry reasoning items.

- **Decision models (both protocols)** — the gateway now serves decision models, which
  answer typed questions with calibrated probabilities instead of text, on two new
  data-plane routes: `POST /v1/decisions` (OpenAI Decisions, aliases `/decisions`) and
  `POST /v1/systemone` (TypeSafe System One, alias `/systemone`). Two new
  `ai_models.model_type` values select the upstream format — `openai-decisions` and
  `systemone` — and either ingress reaches either upstream: same-protocol calls pass
  through, cross-protocol calls are translated through an internal representation
  (`predicate` <-> `noul`, `choices` <-> `criteria`, `levels` <-> `criteria` array,
  `box` <-> `box`, message arrays flattened into `state` with `\n\n`). Fields a target
  protocol cannot express (`assets`, `safety_identifier`, non-user input roles) are
  rejected with a 400 that names them rather than silently dropped. Neither route
  streams. The new `ai_models.billing_mode` column (`per_token` default, `input_only`
  for decision models) records decision usage as input-only, so usage rows carry
  `completion_tokens = 0` while responses keep the upstream `usage` verbatim. The admin
  API and console accept the new model types, `POST /admin/models/{id}/connectivity`
  probes a decision model with a yes/no question and replies `yes=<probability>`, and
  changing `model_type` across the chat/decision families is refused while the model is
  still bound to keys. MySQL deployments need
  `ALTER TABLE ai_models ADD COLUMN billing_mode VARCHAR(32) NOT NULL DEFAULT 'per_token' AFTER model_type;`

- **Build info everywhere** — a public, unauthenticated `GET /version` returns the running
  binary's `version`, `commit`, `build_time`, `dirty`, `go_version` and `started_at`, so an
  operator can confirm which code and commit a deployment actually serves. The value is
  assembled by the new `internal/version` package: `version` is injected at build time via
  `-ldflags` (Makefile and Docker `--build-arg VERSION`; the Makefile default is
  `git describe --tags --always --dirty`, so it is not strict SemVer), while `commit`/`build_time`
  fall back to the VCS metadata the Go toolchain stamps automatically, so even a bare
  `go build` reports a real commit. `dirty` is only meaningful for builds made from a
  working tree; Docker and CI builds copy a clean tree and always report `false`.
  `-version` now prints the same information,
  `aigatectl build-info` (alias `version --remote`, which prefixes a line naming the
  local binary and the gateway URL, written only after a successful response) queries
  the gateway, while bare `aigatectl version`
  keeps reporting the CLI binary itself, and the admin
  console shows the version and short commit at the bottom of the sidebar with the full
  details on hover. `/healthz` is unchanged.

- **`aigatectl` management CLI** — a second binary (`make build-cli` → `bin/aigatectl`)
  that exposes all 53 non-`/v1/*` endpoints (39 `/admin/*` + 12 `/api/user/*` +
  `GET /healthz` + `GET /version`) as discoverable commands, built on a reusable `internal/client` HTTP
  client and covered by end-to-end tests. Credentials are read only from the environment;
  see [docs/CLI.md](docs/CLI.md).
- **Model discovery** — `POST /admin/models/discover` lists the model ids an
  upstream exposes, using a stored credential or a one-off key. Outbound calls
  share the data-plane SSRF protection and reuse the connectivity `error_kind`
  enum. The admin console uses it to populate the model picker when a provider
  is added.
- **Admin Web UI** — a React SPA embedded in the same binary and served under
  `/ui/` (with `/` redirecting there). Covers models, credentials, keys, users,
  groups, usage (summary, request logs, CSV export), settings, webhooks and
  import; English and Simplified Chinese with instant switching. Built with
  pnpm + Vite and embedded via `go:embed` from `internal/webui`, so a plain
  `go build` still works without Node thanks to a committed `.gitkeep`
  placeholder. `make build` now builds the frontend first, the Dockerfile gains
  a Node stage, and CI adds a webui job with Vitest and Playwright.
- **Responses API ingress** — `POST /v1/responses` plus the lifecycle endpoints
  `GET /v1/responses/{id}`, `DELETE /v1/responses/{id}` and
  `POST /v1/responses/{id}/cancel`, authenticated by `sk-` data-plane keys.
  Streaming and non-streaming, with gateway-issued `resp_` IDs, Responses SSE
  events on the translation path, and a `response.deleted` reply for deletes.
- **`openai-responses` upstream protocol** — a new `ai_models.model_type` value
  alongside `openai-completions` and `anthropic-messages`, completing the 3×3
  ingress × upstream matrix: `/v1/responses` reaches every upstream type
  (passthrough for `openai-responses`, translation through chat completions
  otherwise), `/v1/chat/completions` and `/v1/messages` reach
  `openai-responses` upstreams through the provider adapter. All paths force
  the upstream `store:false`; the URL is joined as `<url>/responses`, so `url`
  must include `/v1` (unlike `anthropic-messages`, whose `url` is a bare host).
- **Stateful responses** — `store`, `previous_response_id`, `conversation` and
  `background` on `/v1/responses`, backed by a `response_states` table holding
  the cumulative item snapshot. **`store` defaults to `true`**, so a request
  that omits it is still persisted (7 days by default); `store:false` only
  stops the current turn from being written and does **not** prevent the
  gateway from reading a `previous_response_id`/`conversation` history.
  `background:true` returns a `queued` object immediately and runs the job
  asynchronously with cancel propagation to the upstream; rows abandoned by a
  restart are marked `failed` (`interrupted by restart`).
- **New configuration** — `-allow-response-storage` /
  `AIGATE_ALLOW_RESPONSE_STORAGE` (default `true`; `false` disables all stateful
  features and rejects an explicit `store:true` with `400` rather than silently
  rewriting it), `-response-retention-days` /
  `AIGATE_RESPONSE_RETENTION_DAYS` (default `7`, `0` = keep forever, `<= 36500`),
  and `-response-background-timeout` / `AIGATE_RESPONSE_BACKGROUND_TIMEOUT`
  (default `30m`, must be positive).

- **Cost billing** — the gateway can now account requests in **money** next to
  tokens. Each model carries append-only price snapshots with six raw unit
  prices (peak/off-peak × cache-hit input / cache-miss input / output, stored as
  integer micros per million tokens), written through the new
  `GET|POST /admin/models/{id}/prices` and `DELETE /admin/model-prices/{id}`;
  `ai_models` gains `currency`, `enable_peak_pricing` (default `false`) and
  `use_upstream_cost` (default `true`), and model responses echo them plus the
  currently effective `current_price`. Every usage row records two amounts
  frozen at accounting time — `cost_vendor_micros` in the model currency and
  `cost_platform_micros` in the new global `settings.platform_currency`
  (default `CNY`) — so later price, rate or currency changes never rewrite
  history; a request billed through a currency pair with no effective rate keeps
  its vendor amount and records `0` for the platform amount. Peak pricing is
  data, not code: each snapshot carries a `peak_hours` JSON schedule (IANA
  timezone, `HH:MM` windows on `time.Weekday` days, half-open,
  midnight-wrapping) and a new **billing calendar**
  (`GET|PUT /admin/billing-calendar`, `DELETE /admin/billing-calendar/{date}`)
  overrides the weekday rule with holidays and make-up working days.
  Off-peak is billed whenever `enable_peak_pricing` is `false`; an unevaluable
  schedule bills peak (fail-closed), and the admin plane rejects schedules that
  cannot be evaluated. FX rates are append-only snapshots too
  (`GET|POST /admin/currency-rates`, `DELETE /admin/currency-rates/{id}`,
  `rate_micros` meaning "1 unit `from` = `rate_micros`/1e6 units `to`", bounded
  to 1..1e9, same-currency pairs refused). Upstream-reported `usage.cost > 0`
  wins over computed prices when `use_upstream_cost` is on. Quota rules gain an
  optional `unit` (`token` default, or `cost` compared against settlement-currency
  micros, `limit` capped at 9e12), and requests that reach the upstream but fail
  (interrupted streams, upstream error bodies) are billed instead of being
  dropped. Admin writes invalidate the data plane's in-process caches
  immediately. The console gains the price editor, model pricing controls,
  `/billing-calendar`, `/currency-rates`, the settlement-currency setting, cost
  columns in usage and a spend card on the dashboard; `aigatectl` gains
  `prices`, `calendar` and `rates`.

### Fixed

- **Responses passthrough stream truncation** — the passthrough SSE writer now reports the
  full byte count to its caller, so long streams are no longer cut short.
- **Tool-call history when text follows a call** — assistant text emitted between a
  `function_call` and its output is merged into the same tool-calls message instead of
  being emitted as a separate assistant turn, so OpenAI-compatible upstreams no longer
  reject the replayed history.
- **Model capability declarations rendered in the console** — the model picker shows the
  declared context window and effort ladder instead of an unlabeled list.

### Added

- **Model capability declarations** — `ai_models` gains `context_window`,
  `max_output_tokens`, `supports_image` and `effort_levels` (also on
  `POST`/`PUT /admin/models` and in the model response), and `GET /v1/models`
  now includes all four per entry so a downstream agent can size its own
  requests: `context_window` and `max_output_tokens` as integers (or `null` when
  unconfigured), `supports_image` as a boolean, `effort_levels` as an ascending
  array (or `null`). They are **declarations only** — the gateway performs no
  logic on them: long prompts, image input and an unlisted `reasoning_effort`
  are all forwarded unchanged, and output length is still capped solely by the
  key's `max_tokens`. The model edit drawer in the WebUI edits them.
  `effort_levels` is validated (known levels, no duplicates) and stored in
  ascending ladder order. Upgrade path: `sql/20261124-model-capabilities.sql`.

### Changed

- **Pricing settings moved into the price drawer** — the model edit drawer no
  longer carries the pricing currency or the peak/upstream-cost switches; the
  price drawer now opens with a "Pricing settings" block that saves them back to
  the model (they stay model-level, not per price version) and then appends
  price snapshots in that currency. The provider list also shows each model's
  price status inline.
- **Usage reports carry amounts** — the usage summarize/log/export responses are
  extended, additively: summary rows gain `currency`, `cost_vendor_micros`,
  `cost_platform_micros` and, when a row spans currencies, `mixed_currency`
  (with `cost_vendor_micros` pinned to `0` outside `group_by=model`), the summary
  envelope gains `total_cost_platform_micros` and `platform_currency`, detail
  rows gain `currency`, `cost_vendor_micros` and `cost_platform_micros`, and the
  CSV export gains the two `cost_*_micros` columns before `created_at`. The
  user-plane `/api/user/quota` view gains `usages[].unit`. Quota rejections keep
  their status, message and `Retry-After`, but the error body now names the
  measurement with `unit` (`token` / `cost`) and, for cost rules, `currency`.
  Existing rows read back as `0`, which matches "billing starts when accounting
  starts", and rules without `unit` still mean tokens and are stored
  byte-identically.
- **Schema upgrade step** — `sql/20261123-cost-billing.sql` adds the three new
  tables (`ai_model_prices`, `billing_calendar`, `currency_rates`) and the new
  columns (`ai_models.currency` / `enable_peak_pricing` / `use_upstream_cost`,
  `llm_usage_logs.cost_vendor_micros` / `cost_platform_micros`,
  `daily_usage_summaries.cost_vendor_micros` / `cost_platform_micros` /
  `currency`, `settings.platform_currency`) for an **existing** MySQL database;
  `sql/init.sql` already contains all of it for fresh installs. The file is
  deliberately **not** idempotent — MySQL 8 has no `ADD COLUMN IF NOT EXISTS`,
  so re-running it fails loudly with `Duplicate column name` rather than
  silently skipping a missed change. SQLite deployments get everything from
  AutoMigrate at startup. Version bumped to `0.3.0`.

## [0.1.0] - 2026-10-02

First release: a single-binary, self-hostable LLM gateway with a data plane
(OpenAI-compatible + Anthropic Messages), an admin plane, a user-facing API, and
an outbound webhook event channel.

### Added

- **Core proxy** — `POST /v1/chat/completions` (streaming and non-streaming) and
  `GET /v1/models`, authenticated by `sk-` data-plane keys. Case-insensitive
  model resolution with primary fallback, forced replacement of the upstream
  model ID, `max_tokens` cap enforcement, and whitelisted custom-header
  passthrough. OpenAI-compatible and Anthropic Messages upstream adapters share
  a single request path. SSRF protection (URL validation, dial-time
  re-resolution, redirect validation) applies to every outbound request.
- **Anthropic ingress** — `POST /v1/messages` with `x-api-key` or Bearer
  authentication, native passthrough for Anthropic upstreams (`cache_control`
  preserved), and Anthropic → OpenAI request translation with response/SSE
  back-translation for OpenAI-compatible upstreams.
- **Quota engine** — rule-based token quotas over natural day/month/year and
  anchored custom windows with `429`/`Retry-After` rejection (configurable to
  `403`), including fail-closed handling of inactive windows and `limit=-1`.
  Checks run in four tiers — global → model daily → user → key — where the user
  tier resolves through the group policy → global default chain, the global tier
  supports group-level overrides (`groups.global_token_quota_rules`) with
  per-group accounting, and each key can carry its own `token_quota_rules`
  (unset or `[]` = no key-level limit).
- **Usage accounting and queries** — asynchronous per-request `llm_usage_logs`
  plus daily `daily_usage_summaries` (including cache read/write tokens),
  written through a bounded queue without blocking forwarding. Admin and
  user-facing query APIs (summary by date/model/key/user/group, paginated
  details), a streaming CSV/JSON export (`GET /admin/usage/export`), and a
  per-key daily trend endpoint (`GET /api/user/keys/{id}/usage`).
- **Key lifecycle** — optional per-key expiry (`expires_at`, RFC 3339; an
  explicit `null` clears it) with `expired_at` recording the first rejection:
  an expired key is rejected exactly like an invalid credential and emits
  `key.expired` once per validity window. Deleting a model promotes the affected
  keys' smallest-`sort_order` remaining binding to primary.
- **Bring your own key (BYOK)** — mark a model `user_key_required` and it stores
  no shared credential: each key binding carries its own upstream key (encrypted
  at rest, never echoed — only `has_key` is reported), resolved per request and
  isolated per binding; an unresolvable binding is rejected instead of silently
  falling back to the shared key. `/v1/models` skips bindings without a key.
- **Credential vault** — upstream credentials are managed separately from models
  and referenced by `credential_id`; secrets are masked on read and encrypted at
  rest with AES-256-GCM when a master key is configured (binding-level BYOK keys
  included); `-migrate-encrypt` re-seals existing plaintext rows.
- **Legacy import** — `POST /admin/import` ingests existing groups, users,
  models, and keys (with optional per-binding BYOK keys) in one idempotent,
  dry-run-capable call.
- **Connectivity testing** — `POST /admin/models/{id}/connectivity` probes an
  upstream with a minimal request and returns a structured error classification
  (BYOK models are reported as not probeable without a binding key).
- **Self-service keys** — users mint and rotate their own keys under
  `/api/user/keys`, bounded by a per-user limit and a model scope derived from
  their existing keys; per-key quotas are administrator-managed and read-only on
  the user plane.
- **Webhook event egress** — `/admin/webhooks` CRUD with write-only secrets
  (read-side masking), http/https URL validation, and `event_types` filtering.
  Asynchronous delivery with HMAC-SHA256 signatures (`X-Gateway-Signature`),
  10-second per-attempt timeout, up to 3 attempts with 1s/5s retry waits, and
  terminal `success`/`failed` status; delivery records are queryable via
  `GET /admin/webhooks/{id}/deliveries` and pruned after
  `-webhook-delivery-retention-days` (default 7, `0` = keep forever). Events:
  `request.completed`, `quota.exceeded` (`kind`: `global` / `model` / `user` /
  `key`), `key.disabled`, `key.expired`.
- **Admin and user planes** — Bearer-only authentication on `/admin/*` and
  `/api/user/*` (no frontend); users, groups, models, credentials, keys,
  settings, webhooks, import, and usage queries on the admin side; identity,
  quota view, usage queries, and self-service keys with row-level isolation on
  the user side.
- **Deployment** — single binary with SQLite for local evaluation and MySQL for
  production; explicit schema management (`sql/init.sql` as the single source of
  truth; in-place upgrades via `sql/YYYYMMDD-<slug>.sql`); multi-stage
  `Dockerfile`; graceful shutdown draining the usage and webhook queues;
  `GET /healthz`; `-version`.
