-- ---------------------------------------------------------------------------
-- 自动 ServiceModel 与内置路由策略：候选边 auto_created、路由实例归属 auto_key、
-- 一次性回填标记。
-- 适用于 schema 尚缺这三列的 MySQL 实例（例如由 0.4.0 版 sql/init.sql 安装的库）；
-- 使用更新后 sql/init.sql 的新安装已包含这三列，不要执行。执行一次；重复执行会因列已存在报错。
-- 执行方式：mysql -u... -p dbname < sql/20261216-auto-service-model.sql
-- ---------------------------------------------------------------------------

ALTER TABLE `service_models`
    ADD COLUMN `auto_key` CHAR(64) NULL,
    ADD UNIQUE KEY `uk_service_models_auto_key` (`auto_key`);

ALTER TABLE `service_model_targets`
    ADD COLUMN `auto_created` TINYINT(1) NOT NULL DEFAULT 0;

ALTER TABLE `settings`
    ADD COLUMN `auto_service_model_backfill_v1` TINYINT(1) NOT NULL DEFAULT 0;
