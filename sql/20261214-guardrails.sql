-- ---------------------------------------------------------------------------
-- 护栏（Guardrail）：guardrails / guardrail_bindings / guardrail_runs 三张表。
--
-- 升级脚本：已部署实例执行一次本文件即可（三段 CREATE TABLE IF NOT EXISTS 均幂等）。
-- 全新安装直接导入 sql/init.sql，不要跑本文件（内容已包含在 init.sql 里）。
-- 执行方式：mysql -u... -p dbname < sql/20261214-guardrails.sql
--
-- 与设计文档 §6.1 的 DDL 逐字一致（docs/plans/2026-12-14-guardrail-design.md）：
--   * failure_mode 不设列默认值——默认值按护栏类型不同，由管理面写入时显式落值；
--   * guardrail_bindings 的 (guardrail_id, scope, target_id) 唯一；scope=model 的
--     target_id 指**下游** service_models.id（不是上游 provider model 的 ID），
--     这样换候选上游时护栏规则不随路由漂移（设计裁决 37）；
--   * guardrail_runs 的三个索引分别服务按请求关联、保留期清理与按护栏查询。
--
-- 注意：三张表都不加外键约束（与仓库既有表一致，级联删除由数据层同一事务内完成：
-- 删护栏、删下游模型、删密钥与删用户都会清理对应绑定）。删**上游** provider model
-- 不清理 scope=model 绑定：两个表的 ID 互相独立，按 ID 删会误伤同 ID 的下游绑定。
-- ---------------------------------------------------------------------------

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