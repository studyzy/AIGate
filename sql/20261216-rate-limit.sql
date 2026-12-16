-- ---------------------------------------------------------------------------
-- 限流（Rate Limiting）：密钥级 / 上游模型级限流列 + 密钥按下游模型限流表。
--
-- 升级脚本：仅适用于 0.3.0 之前（pre-0.3.0 / 20261216 前创建）的实例，执行一次即可；
-- 重复执行会因列已存在报错。api_key_model_rate_limits 已随 0.3.0 的 sql/init.sql 发布；
-- 0.3.0 及 0.4.0 的全新安装只导入 sql/init.sql（0.4.0 仅支持全新安装），不要跑本文件。
-- 执行方式：mysql -u... -p dbname < sql/20261216-rate-limit.sql
--
-- rpm_limit / tpm_limit 以 INT NOT NULL DEFAULT 0 落库，0 表示不限；本设计不新增 TEXT 列
-- （MySQL 的 TEXT 列不能带普通字面量默认值）。级联删除由数据层在同一事务内完成：
-- 删密钥或删下游模型都会清理 api_key_model_rate_limits 的对应行。
-- ---------------------------------------------------------------------------

ALTER TABLE `api_keys`
    ADD COLUMN `rpm_limit` INT NOT NULL DEFAULT 0,
    ADD COLUMN `tpm_limit` INT NOT NULL DEFAULT 0;

ALTER TABLE `provider_models`
    ADD COLUMN `rpm_limit` INT NOT NULL DEFAULT 0,
    ADD COLUMN `tpm_limit` INT NOT NULL DEFAULT 0;

CREATE TABLE `api_key_model_rate_limits` (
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
