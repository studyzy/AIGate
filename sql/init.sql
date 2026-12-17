-- LLM Gateway schema (full table creation for the MySQL production environment)
-- Convention: one-to-one with the GORM models; keep the two in sync (see internal/model/*.go).
-- Migration strategy: this file is the single source of truth for a fresh install; apply schema changes by editing it directly.
-- If an already-deployed instance needs an in-place upgrade, add an incremental sql/YYYYMMDD-<slug>.sql (year-first date prefix, e.g. sql/20261002-add-foo.sql).
-- Note: the SQLite local-development path creates tables via GORM AutoMigrate and does not use this file.

CREATE TABLE IF NOT EXISTS `users` (
    `id`           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `username`         VARCHAR(128)    NOT NULL DEFAULT '',
    `role`             VARCHAR(16)     NOT NULL DEFAULT 'user',
    `group_id`         BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `api_token_hash`   VARCHAR(64)     NOT NULL DEFAULT '',
    `api_token_prefix` VARCHAR(32)     NOT NULL DEFAULT '',
    `enabled`          TINYINT(1)      NOT NULL DEFAULT 1,
    `created_at`       DATETIME(3)     NOT NULL,
    `updated_at`       DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_users_api_token_hash` (`api_token_hash`),
    KEY `idx_users_group_id` (`group_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- AI models: one table for upstream models (model_type = 'up') and downstream model
-- services (model_type = 'down'); a row is exactly one kind. Upstream-only columns are
-- zero on down rows and downstream-only columns are zero on up rows.
-- NOTE: the protocol column is `protocol_type` (e.g. openai-completions) -- NOT model_type,
-- which is the up/down discriminator. Down rows must have protocol_type = '' (no default is
-- applied on the down path), which is how recursive routing tells a down node apart.
CREATE TABLE IF NOT EXISTS `ai_model` (
    `id`                  BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `model_type`          VARCHAR(8)      NOT NULL DEFAULT '',
    `model_id`            VARCHAR(191)    NOT NULL DEFAULT '',
    `model_name`          VARCHAR(191)    NOT NULL DEFAULT '',
    `provider`            VARCHAR(64)     NOT NULL DEFAULT '',
    `url`                 VARCHAR(512)    NOT NULL DEFAULT '',
    `credential_id`       BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `protocol_type`       VARCHAR(32)     NOT NULL DEFAULT 'openai-completions',
    `billing_mode`        VARCHAR(32)     NOT NULL DEFAULT 'per_token',
    `custom_http_headers` TEXT            NOT NULL,
    `quota_day`           BIGINT          NOT NULL DEFAULT -1,
    -- rpm_limit / tpm_limit: per-upstream requests/tokens per minute; 0 = unlimited
    `rpm_limit`           INT             NOT NULL DEFAULT 0,
    `tpm_limit`           INT             NOT NULL DEFAULT 0,
    `enabled`             TINYINT(1)      NOT NULL DEFAULT 1,
    -- currency: model pricing currency (ISO 4217); '' = not configured, no monetary accounting
    `currency`            VARCHAR(3)      NOT NULL DEFAULT '',
    -- enable_peak_pricing: switch peak/off-peak pricing on (peak_hours lives in ai_model_prices)
    `enable_peak_pricing` TINYINT(1)      NOT NULL DEFAULT 0,
    -- use_upstream_cost: trust usage.cost reported by the upstream when > 0
    `use_upstream_cost`   TINYINT(1)      NOT NULL DEFAULT 1,
    -- context_window: context window in tokens (display only); 0 = not configured
    `context_window`      BIGINT          NOT NULL DEFAULT 0,
    -- max_output_tokens: per-model output ceiling; min() with api_keys.max_tokens; 0 = not configured
    `max_output_tokens`   BIGINT          NOT NULL DEFAULT 0,
    -- supports_image: capability flag (display only, not enforced); 0 = not configured
    `supports_image`      TINYINT(1)      NOT NULL DEFAULT 0,
    -- effort_levels: accepted reasoning_effort ladder, comma separated; '' = not configured
    `effort_levels`       VARCHAR(128)    NOT NULL DEFAULT '',
    -- compat_options: per-model upstream compatibility options (JSON object); '' or '{}' = none
    `compat_options`      TEXT            NOT NULL,
    -- downstream-only columns (zero on up rows)
    -- name_key is the normalized match key; name is display only.
    -- NOTE: no UNIQUE key on name_key -- up rows all carry '' and MySQL has no partial
    -- unique index; uniqueness is enforced in the store layer (model_type = 'down' filter).
    `name`                VARCHAR(191)    NOT NULL DEFAULT '',
    `name_key`            VARCHAR(191)    NOT NULL DEFAULT '',
    `display_name`        VARCHAR(191)    NOT NULL DEFAULT '',
    `description`         VARCHAR(512)    NOT NULL DEFAULT '',
    `routing_strategy`    VARCHAR(32)     NOT NULL DEFAULT '',
    -- routing_strategy_args: strategy-private JSON; capability columns are display-only
    `routing_strategy_args` TEXT          NOT NULL,
    -- auto_key: auto-maintained routing-instance ownership key; NULL for manual instances
    `auto_key`            CHAR(64)        NULL,
    `created_at`          DATETIME(3)     NOT NULL,
    `updated_at`          DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_ai_model_auto_key` (`auto_key`),
    KEY `idx_ai_model_credential_id` (`credential_id`),
    KEY `idx_ai_model_model_type` (`model_type`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS `api_keys` (
    `id`           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `name`         VARCHAR(128)    NOT NULL DEFAULT '',
    `user_id`     BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `group_id`     BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `proxy_token_hash`   VARCHAR(64)     NOT NULL DEFAULT '',
    `proxy_token_prefix` VARCHAR(32)     NOT NULL DEFAULT '',
    `max_tokens`   BIGINT          NOT NULL DEFAULT 0,
    -- token_quota_rules: per-key period quota JSON ('' = unlimited); checked as the 4th quota level
    `token_quota_rules` TEXT       NOT NULL,
    `enabled`      TINYINT(1)      NOT NULL DEFAULT 1,
    `expires_at`   DATETIME(3)     NULL DEFAULT NULL,
    `expired_at`   DATETIME(3)     NULL DEFAULT NULL,
    -- rpm_limit / tpm_limit: per-key requests/tokens per minute; 0 = unlimited
    `rpm_limit`    INT             NOT NULL DEFAULT 0,
    `tpm_limit`    INT             NOT NULL DEFAULT 0,
    `created_at`   DATETIME(3)     NOT NULL,
    `updated_at`   DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_api_keys_proxy_token_hash` (`proxy_token_hash`),
    KEY `idx_api_keys_user_id` (`user_id`),
    KEY `idx_api_keys_group_id` (`group_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS `llm_usage_logs` (
    `id`                        BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `api_key_id`                BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `user_id`                   BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `group_id`                  BIGINT UNSIGNED NOT NULL DEFAULT 0,
    -- provider_model_id: the upstream model that served the request (prices and cost key off it).
    `provider_model_id`         BIGINT UNSIGNED NOT NULL DEFAULT 0,
    -- service_model_id: the downstream model name the request resolved to (0 = none, e.g. internal calls).
    `service_model_id`          BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `model`                     VARCHAR(191)    NOT NULL DEFAULT '',
    `provider`                  VARCHAR(64)     NOT NULL DEFAULT '',
    `prompt_tokens`             BIGINT          NOT NULL DEFAULT 0,
    `completion_tokens`         BIGINT          NOT NULL DEFAULT 0,
    `total_tokens`              BIGINT          NOT NULL DEFAULT 0,
    `prompt_cache_read_tokens`  BIGINT          NOT NULL DEFAULT 0,
    `prompt_cache_write_tokens` BIGINT          NOT NULL DEFAULT 0,
    `status_code`               BIGINT          NOT NULL DEFAULT 0,
    `latency`                   BIGINT          NOT NULL DEFAULT 0,
    -- Two monetary columns only (integer nanos, 1 unit = 1e9 nanos); no per-tier breakdown.
    -- cost_vendor_nanos: amount in the model currency; the currency is provider_models.currency.
    -- cost_platform_nanos: amount in settings.platform_currency, fixed at accounting time.
    `cost_vendor_nanos`         BIGINT          NOT NULL DEFAULT 0,
    `cost_platform_nanos`       BIGINT          NOT NULL DEFAULT 0,
    -- Pricing context captured at accounting time (supports exact correction/recalculation).
    -- price_id: selected ai_model_prices snapshot (0 = unpriced).
    -- pricing_period: '' / peak / offpeak; pricing_source: computed / upstream / '' (unpriced).
    -- fx_rate_micros: model->platform exchange rate used at accounting time (0 = missing).
    `price_id`                  BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `pricing_period`            VARCHAR(16)     NOT NULL DEFAULT '',
    `pricing_source`            VARCHAR(16)     NOT NULL DEFAULT '',
    `fx_rate_micros`            BIGINT          NOT NULL DEFAULT 0,
    -- count_toward_quota: 1 = normal request, counted toward user/key/group/global quota.
    -- 0 = gateway-internal overhead (auto-router decision calls): cost is recorded, quota is not consumed.
    `count_toward_quota`        TINYINT(1)      NOT NULL DEFAULT 1,
    `created_at`                DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    KEY `idx_llm_usage_logs_api_key_id` (`api_key_id`),
    KEY `idx_llm_usage_logs_user_id` (`user_id`),
    KEY `idx_llm_usage_logs_group_id` (`group_id`),
    KEY `idx_llm_usage_logs_price_id` (`price_id`),
    KEY `idx_llm_usage_logs_created_at` (`created_at`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS `daily_usage_summaries` (
    `id`                        BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `date`                      DATETIME(3)     NOT NULL,
    `user_id`                   BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `api_key_id`                BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `provider_model_id`         BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `service_model_id`          BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `group_id`                  BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `prompt_tokens`             BIGINT          NOT NULL DEFAULT 0,
    `completion_tokens`         BIGINT          NOT NULL DEFAULT 0,
    `total_tokens`              BIGINT          NOT NULL DEFAULT 0,
    `prompt_cache_read_tokens`  BIGINT          NOT NULL DEFAULT 0,
    `prompt_cache_write_tokens` BIGINT          NOT NULL DEFAULT 0,
    `request_count`             BIGINT          NOT NULL DEFAULT 0,
    `cost_vendor_nanos`         BIGINT          NOT NULL DEFAULT 0,
    `cost_platform_nanos`       BIGINT          NOT NULL DEFAULT 0,
    -- currency: pricing currency of provider_model_id; set on first insert, never overwritten
    `currency`                  VARCHAR(3)      NOT NULL DEFAULT '',
    PRIMARY KEY (`id`),
    -- The rollup key carries both model dimensions: the same upstream reached through two
    -- downstream names is two distinct consumptions and must not be merged.
    UNIQUE KEY `uk_daily_usage` (`date`, `user_id`, `api_key_id`, `provider_model_id`, `service_model_id`),
    KEY `idx_daily_usage_summaries_group_id` (`group_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS `user_groups` (
    `id`                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `name`              VARCHAR(128)    NOT NULL DEFAULT '',
    `token_quota_rules` TEXT            NOT NULL,
    -- global_token_quota_rules: group-level global quota override ('' = fall back to site rules)
    `global_token_quota_rules` TEXT     NOT NULL,
    `created_at`        DATETIME(3)     NOT NULL,
    `updated_at`        DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS `settings` (
    `id`                             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `default_token_quota_rules`      TEXT            NOT NULL,
    `global_token_quota_rules`       TEXT            NOT NULL,
    `global_quota_scope`             VARCHAR(16)     NOT NULL DEFAULT 'site',
    `user_key_limit`                 INT             NOT NULL DEFAULT 5,
    -- platform_currency: single settlement currency for monetary quotas and reports
    `platform_currency`              VARCHAR(3)      NOT NULL DEFAULT 'CNY',
    `auto_service_model_backfill_v1` TINYINT(1)      NOT NULL DEFAULT 0,
    `updated_at`                     DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Default settings row. Kept to the columns that exist in EVERY version of the schema, so this
-- statement also succeeds when re-applied over an existing database (upgrade path); the new
-- columns simply fall back to their column defaults.
INSERT IGNORE INTO `settings` (`id`, `default_token_quota_rules`, `global_token_quota_rules`, `global_quota_scope`, `user_key_limit`, `updated_at`)
VALUES (1, '[]', '[]', 'site', 5, NOW(3));

-- Upstream credentials: a set of secret items, referenced by provider_models.credential_id and resolved at forward time.
-- secrets_json is encrypted per the master-key policy (AES-256-GCM, ciphertext prefix enc:v1:); plaintext JSON when no master key is configured.
CREATE TABLE IF NOT EXISTS `credentials` (
    `id`           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `name`         VARCHAR(128)    NOT NULL DEFAULT '',
    `description`  VARCHAR(1024)   NOT NULL DEFAULT '',
    `secrets_json` TEXT            NOT NULL,
    `enabled`      TINYINT(1)      NOT NULL DEFAULT 1,
    `created_at`   DATETIME(3)     NOT NULL,
    `updated_at`   DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Webhook event subscriptions: event_types is a JSON string array ("[]" means subscribe to all); secret is write-only and never read back.
CREATE TABLE IF NOT EXISTS `webhooks` (
    `id`          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `name`        VARCHAR(128)    NOT NULL DEFAULT '',
    `url`         VARCHAR(512)    NOT NULL DEFAULT '',
    `secret`      VARCHAR(512)    NOT NULL DEFAULT '',
    `event_types` TEXT            NOT NULL,
    `enabled`     TINYINT(1)      NOT NULL DEFAULT 1,
    `created_at`  DATETIME(3)     NOT NULL,
    `updated_at`  DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Webhook delivery records: each attempt updates attempts/last_status/last_error; terminal states are success/failed.
CREATE TABLE IF NOT EXISTS `webhook_deliveries` (
    `id`          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `webhook_id`  BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `event_type`  VARCHAR(64)     NOT NULL DEFAULT '',
    `payload`     TEXT            NOT NULL,
    `status`      VARCHAR(16)     NOT NULL DEFAULT 'pending',
    `attempts`    INT             NOT NULL DEFAULT 0,
    `last_status` INT             NOT NULL DEFAULT 0,
    `last_error`  VARCHAR(512)    NOT NULL DEFAULT '',
    `created_at`  DATETIME(3)     NOT NULL,
    `updated_at`  DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    KEY `idx_webhook_deliveries_webhook_id` (`webhook_id`),
    KEY `idx_webhook_deliveries_created_at` (`created_at`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Responses API session state: items is the accumulated conversation snapshot (complete input + output items),
-- response_body is the full Responses JSON returned by GET /v1/responses/{id}. Rows are pruned by created_at.
CREATE TABLE IF NOT EXISTS `response_states` (
    `id`                   VARCHAR(64)     NOT NULL,
    `conversation_id`      VARCHAR(64)     NOT NULL DEFAULT '',
    `owner_user_id`        BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `owner_api_key_id`     BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `request_model`        VARCHAR(191)    NOT NULL DEFAULT '',
    `previous_response_id` VARCHAR(64)     NOT NULL DEFAULT '',
    `status`               VARCHAR(16)     NOT NULL DEFAULT 'queued',
    `items`                LONGTEXT        NOT NULL,
    `response_body`        LONGTEXT        NOT NULL,
    `input_tokens`         INT             NOT NULL DEFAULT 0,
    `output_tokens`        INT             NOT NULL DEFAULT 0,
    `total_tokens`         INT             NOT NULL DEFAULT 0,
    `reasoning_tokens`     INT             NOT NULL DEFAULT 0,
    `error`                TEXT            NOT NULL,
    `created_at`           DATETIME(3)     NOT NULL,
    `updated_at`           DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    KEY `idx_response_states_created_at` (`created_at`),
    KEY `idx_response_states_owner` (`owner_user_id`, `owner_api_key_id`),
    KEY `idx_response_states_conversation` (`conversation_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Model price snapshots (cost billing). Rule header of an immutable version: four base prices
-- in integer nanos per million tokens plus the peak-hour schedule. Extended rate rows live in
-- ai_model_price_rates. A new price is appended with a new effective_at (price adjustment); a
-- mistaken snapshot is corrected explicitly with an audit trail.
-- peak_hours is JSON: {"timezone":"Asia/Shanghai","windows":[{"days":[1,2,3,4,5],"start":"09:00","end":"12:00"}]}
-- (days use Go time.Weekday, 0=Sunday; "{}" means no schedule).
CREATE TABLE IF NOT EXISTS `ai_model_prices` (
    `id`                      BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `provider_model_id`       BIGINT UNSIGNED NOT NULL DEFAULT 0,
    -- currency: snapshot of the model currency at insert time, so later model edits do not rewrite history
    `currency`                VARCHAR(3)      NOT NULL DEFAULT '',
    `effective_at`            DATETIME(3)     NOT NULL,
    `peak_hours`              TEXT            NOT NULL,
    `base_input_nanos`        BIGINT          NOT NULL DEFAULT 0,
    `base_output_nanos`       BIGINT          NOT NULL DEFAULT 0,
    `base_cache_read_nanos`   BIGINT          NOT NULL DEFAULT 0,
    `base_cache_write_nanos`  BIGINT          NOT NULL DEFAULT 0,
    `created_at`              DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_ai_model_prices_effective` (`provider_model_id`, `effective_at`),
    KEY `idx_ai_model_prices_provider_model_id` (`provider_model_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Extended price rate rows: optional per component/period/context-tier overrides on top of
-- ai_model_prices base columns. period uses '' (empty string) as wildcard, not NULL, so the
-- unique key actually enforces uniqueness on both MySQL and SQLite.
CREATE TABLE IF NOT EXISTS `ai_model_price_rates` (
    `id`                 BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `price_id`           BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `component`          VARCHAR(16)     NOT NULL,
    `period`             VARCHAR(16)     NOT NULL DEFAULT '',
    `context_min_tokens` BIGINT          NOT NULL DEFAULT 0,
    `amount_nanos`       BIGINT          NOT NULL DEFAULT 0,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_ai_model_price_rates_combo` (`price_id`, `component`, `period`, `context_min_tokens`),
    KEY `idx_ai_model_price_rates_price_id` (`price_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Price correction audit rows (append-only): records the before/after snapshot JSON and how
-- many usage rows were recalculated or skipped. Survives price/model deletion.
CREATE TABLE IF NOT EXISTS `ai_model_price_corrections` (
    `id`                     BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `price_id`               BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `provider_model_id`      BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `before_json`            TEXT            NOT NULL,
    `after_json`             TEXT            NOT NULL,
    `affected_usage_count`   BIGINT          NOT NULL DEFAULT 0,
    `skipped_upstream_count` BIGINT          NOT NULL DEFAULT 0,
    `corrected_at`           DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    KEY `idx_ai_model_price_corrections_price_id` (`price_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Billing calendar: workday overrides that correct the weekday matching of peak_hours
-- (public holidays = 0, make-up working days = 1). Unlisted dates follow the weekday rule.
-- date is a business-timezone date label, the same convention as daily_usage_summaries.date.
CREATE TABLE IF NOT EXISTS `billing_calendar` (
    `date`       DATE        NOT NULL,
    `is_workday` TINYINT(1)  NOT NULL DEFAULT 1,
    `note`       VARCHAR(128) NOT NULL DEFAULT '',
    `updated_at` DATETIME(3) NOT NULL,
    PRIMARY KEY (`date`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Currency exchange rates: 1 unit of from_currency = rate_micros/1e6 units of to_currency.
-- Append-only like prices; the rate effective at accounting time is used, so history never moves.
CREATE TABLE IF NOT EXISTS `currency_rates` (
    `id`            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `from_currency` VARCHAR(3)      NOT NULL,
    `to_currency`   VARCHAR(3)      NOT NULL,
    `effective_at`  DATETIME(3)     NOT NULL,
    `rate_micros`   BIGINT          NOT NULL,
    `created_at`    DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_currency_rates_effective` (`from_currency`, `to_currency`, `effective_at`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS `mcp_servers` (
    `id`              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `name`            VARCHAR(128)    NOT NULL DEFAULT '',
    `alias`           VARCHAR(128)    NOT NULL DEFAULT '',
    `prefix`          VARCHAR(128)    NOT NULL DEFAULT '',
    `description`     VARCHAR(1024)   NOT NULL DEFAULT '',
    `transport`       VARCHAR(16)     NOT NULL DEFAULT 'http',
    `url`             VARCHAR(512)    NOT NULL DEFAULT '',
    `auth_mode`       VARCHAR(32)     NOT NULL DEFAULT 'none',
    `credential_id`   BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `custom_headers`  TEXT            NOT NULL,
    `tool_allowlist`  TEXT            NOT NULL,
    `tool_denylist`   TEXT            NOT NULL,
    `timeout_seconds` INT             NOT NULL DEFAULT 60,
    `enabled`         TINYINT(1)      NOT NULL DEFAULT 1,
    `created_at`      DATETIME(3)     NOT NULL,
    `updated_at`      DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_mcp_servers_name` (`name`),
    UNIQUE KEY `uk_mcp_servers_prefix` (`prefix`),
    KEY `idx_mcp_servers_credential_id` (`credential_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Per-key MCP server grants: allowed_tools is a JSON array, empty means all tools of that server.
CREATE TABLE IF NOT EXISTS `api_key_mcp_servers` (
    `id`            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `api_key_id`    BIGINT UNSIGNED NOT NULL,
    `mcp_server_id` BIGINT UNSIGNED NOT NULL,
    `allowed_tools` TEXT            NOT NULL,
    `created_at`    DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_api_key_mcp_server` (`api_key_id`, `mcp_server_id`),
    KEY `idx_api_key_mcp_servers_mcp_server_id` (`mcp_server_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Append-only MCP tool call audit rows; pruned by created_at (retention days).
CREATE TABLE IF NOT EXISTS `mcp_tool_calls` (
    `id`                   BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `request_id`           VARCHAR(64)     NOT NULL DEFAULT '',
    `session_id`           VARCHAR(128)    NOT NULL DEFAULT '',
    `api_key_id`           BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `user_id`              BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `group_id`             BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `mcp_server_id`        BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `mcp_server_name`      VARCHAR(128)    NOT NULL DEFAULT '',
    `tool_name`            VARCHAR(191)    NOT NULL DEFAULT '',
    `namespaced_tool_name` VARCHAR(255)    NOT NULL DEFAULT '',
    `arguments_bytes`      INT             NOT NULL DEFAULT 0,
    `result_bytes`         INT             NOT NULL DEFAULT 0,
    `is_error`             TINYINT(1)      NOT NULL DEFAULT 0,
    `error_kind`           VARCHAR(32)     NOT NULL DEFAULT '',
    `latency_ms`           INT             NOT NULL DEFAULT 0,
    `cost_nanos`           BIGINT          NOT NULL DEFAULT 0,
    `created_at`           DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    KEY `idx_mcp_tool_calls_request_id` (`request_id`),
    KEY `idx_mcp_tool_calls_api_key_id` (`api_key_id`),
    KEY `idx_mcp_tool_calls_user_id` (`user_id`),
    KEY `idx_mcp_tool_calls_group_id` (`group_id`),
    KEY `idx_mcp_tool_calls_mcp_server_id` (`mcp_server_id`),
    KEY `idx_mcp_tool_calls_created_at` (`created_at`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Guardrails: one row per guardrail policy. `kind` selects the implementation and the shape of
-- `config` (JSON). `event_hooks` is a JSON array of pre_call / post_call / logging_only.
-- `failure_mode` intentionally has no column default: the default differs per kind and is written
-- explicitly by the admin layer (see docs/plans/2026-12-14-guardrail-design.md §6.1).
CREATE TABLE IF NOT EXISTS `guardrails` (
    `id`           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `name`         VARCHAR(128)    NOT NULL DEFAULT '',
    `kind`         VARCHAR(32)     NOT NULL DEFAULT '',
    `enabled`      TINYINT(1)      NOT NULL DEFAULT 1,
    `event_hooks`  VARCHAR(255)    NOT NULL DEFAULT '',
    `action`       VARCHAR(16)     NOT NULL DEFAULT 'block',
    `failure_mode` VARCHAR(16)     NOT NULL,
    `stream_mode`  VARCHAR(16)     NOT NULL DEFAULT 'observe',
    `timeout_ms`   INT             NOT NULL DEFAULT 5000,
    `config`       TEXT            NOT NULL,
    `created_at`   DATETIME(3)     NOT NULL,
    `updated_at`   DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_guardrails_name` (`name`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Guardrail bindings: where a guardrail applies. scope is site (target_id = 0),
-- model (service_models.id, the downstream name) or key (api_keys.id);
-- (guardrail_id, scope, target_id) is unique. The model scope is deliberately bound to the
-- downstream dimension so a rule survives upstream candidate drift. Bindings are removed in the
-- same transaction when the guardrail, its target service model, or its target key
-- (including via user deletion).
CREATE TABLE IF NOT EXISTS `guardrail_bindings` (
    `id`           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `guardrail_id` BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `scope`        VARCHAR(16)     NOT NULL DEFAULT 'site',
    `target_id`    BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `enabled`      TINYINT(1)      NOT NULL DEFAULT 1,
    `created_at`   DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_guardrail_binding` (`guardrail_id`, `scope`, `target_id`),
    KEY `idx_guardrail_bindings_scope_target` (`scope`, `target_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Guardrail runs: one row per guardrail execution, written asynchronously (bounded queue).
-- `detail` holds structured rule names / categories / scores only -- never the scanned text.
-- score is NULL for kinds that do not produce a numeric score.
CREATE TABLE IF NOT EXISTS `guardrail_runs` (
    `id`             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `request_id`     VARCHAR(64)     NOT NULL DEFAULT '',
    `api_key_id`     BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `user_id`        BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `group_id`       BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `model`          VARCHAR(191)    NOT NULL DEFAULT '',
    `guardrail_id`   BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `guardrail_name` VARCHAR(128)    NOT NULL DEFAULT '',
    `kind`           VARCHAR(32)     NOT NULL DEFAULT '',
    `stage`          VARCHAR(16)     NOT NULL DEFAULT '',
    `action`         VARCHAR(16)     NOT NULL DEFAULT '',
    `latency_ms`     INT             NOT NULL DEFAULT 0,
    `score`          DOUBLE          NULL,
    `detail`         TEXT            NOT NULL,
    `created_at`     DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    KEY `idx_guardrail_runs_request` (`request_id`),
    KEY `idx_guardrail_runs_created` (`created_at`),
    KEY `idx_guardrail_runs_guardrail` (`guardrail_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Service model targets: downstream-to-upstream edges carrying scope and ordering.
-- The four-tuple is unique; ordering is (priority, provider_model_id).
CREATE TABLE IF NOT EXISTS `service_model_targets` (
    `id`                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `service_model_id`  BIGINT UNSIGNED NOT NULL,
    `provider_model_id` BIGINT UNSIGNED NOT NULL,
    `scope`             VARCHAR(16)     NOT NULL DEFAULT 'global',
    `scope_id`          BIGINT UNSIGNED NOT NULL DEFAULT 0,
    `priority`          INT             NOT NULL DEFAULT 0,
    `enabled`           TINYINT(1)      NOT NULL DEFAULT 1,
    `auto_created`      TINYINT(1)      NOT NULL DEFAULT 0,
    `created_at`        DATETIME(3)     NOT NULL,
    `updated_at`        DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_service_model_targets` (`service_model_id`, `provider_model_id`, `scope`, `scope_id`),
    KEY `idx_service_model_targets_service_model_id` (`service_model_id`),
    KEY `idx_service_model_targets_provider_model_id` (`provider_model_id`),
    KEY `idx_service_model_targets_scope_id` (`scope_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Per-key grants of downstream service models (visibility only, no upstream key material).
CREATE TABLE IF NOT EXISTS `api_key_service_models` (
    `id`               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `api_key_id`       BIGINT UNSIGNED NOT NULL,
    `service_model_id` BIGINT UNSIGNED NOT NULL,
    `created_at`       DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_api_key_service_model` (`api_key_id`, `service_model_id`),
    KEY `idx_api_key_service_models_service_model_id` (`service_model_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Per-key rate limits scoped to a downstream service model (0 = unlimited). Keyed by
-- service_model_id so renaming the downstream name does not lose the configuration;
-- rows are removed in the same transaction when the key or the service model is deleted.
CREATE TABLE IF NOT EXISTS `api_key_model_rate_limits` (
    `id`               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    `api_key_id`       BIGINT UNSIGNED NOT NULL,
    `service_model_id` BIGINT UNSIGNED NOT NULL,
    `rpm_limit`        INT             NOT NULL DEFAULT 0,
    `tpm_limit`        INT             NOT NULL DEFAULT 0,
    `created_at`       DATETIME(3)     NOT NULL,
    `updated_at`       DATETIME(3)     NOT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_api_key_model_rate_limits` (`api_key_id`, `service_model_id`),
    KEY `idx_api_key_model_rate_limits_service_model_id` (`service_model_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;
