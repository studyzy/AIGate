# 护栏（Guardrail）部署与运维说明

[English API](API.md) | [中文 API](API.zh-CN.md) | [OpenAPI](openapi.yaml)

护栏在数据面转发前后扫描文本，配置与运行记录都在数据库中，管理面 `/admin/guardrails*`、
`/admin/guardrail-runs*` 与 WebUI「护栏」页提供配置入口。本文只讲部署、配置与运维口径；
字段级契约以 [docs/API.zh-CN.md](API.zh-CN.md) §3.13 与
[docs/openapi.yaml](openapi.yaml) 为准，完整设计见
[护栏实现设计](plans/2026-12-14-guardrail-design.md)。

## 1. 数据库与升级

护栏新增**三张表**，不改任何既有表结构：

| 表 | 用途 |
| --- | --- |
| `guardrails` | 护栏定义：`name` 唯一，`kind`、`enabled`、`event_hooks`（JSON 数组）、`action`、`failure_mode`、`stream_mode`、`timeout_ms`、`config`（JSON TEXT）。`failure_mode` **刻意没有列默认值**：按类型不同，由管理面写入时显式落值。 |
| `guardrail_bindings` | 绑定：`scope`（`site` / `model` / `key`）、`target_id`（`site` 为 0）、`enabled`，`(guardrail_id, scope, target_id)` 唯一。`scope=model` 的 `target_id` 指向**下游服务模型**（`down` 行的 `ai_model.id`）。删服务模型、删密钥时在同一事务内清理对应绑定。 |
| `guardrail_runs` | 运行记录：身份维度、`stage`、`action`、`latency_ms`、`score`、`detail`（结构化 JSON，**绝不含原文**）、`created_at`；三个索引分别服务按 `request_id` 关联、按 `created_at` 清理与按 `guardrail_id` 查询。 |

- **全新安装**：直接导入 `sql/init.sql`，其中已包含上述三张表；不要另跑增量脚本。
- **已部署实例（MySQL 不自动迁移）**：执行一次 `sql/20261214-guardrails.sql`。该文件是三段
  `CREATE TABLE IF NOT EXISTS`，幂等，DDL 与设计 §6.1 逐字一致
  （注意：该增量脚本与其余 `sql/2026*.sql` 一样只适用于 **0.2.x**；升级到 v0.3.0 的模型路由
  重构版本需用新版 `sql/init.sql` 全新安装，见 CHANGELOG）：

  ```bash
  mysql -u<USER> -p <DBNAME> < sql/20261214-guardrails.sql
  ```

- **SQLite（本地开发）**：由启动时的 `AutoMigrate` 建表，无需手工脚本。
- **回滚**：脚本只新增表，因此 `DROP TABLE guardrail_runs, guardrail_bindings, guardrails`
  并回退二进制即可；数据回滚后未装配护栏的旧二进制行为与升级前一致。
- 生产库改表前照例备份；三张表都没有外键约束（与仓库既有表一致），级联删除由数据层事务完成。

## 2. 配置项

本次只新增一个配置项，其余行为全部由数据库配置驱动。

| 配置 | 环境变量 | 默认 | 说明 |
| --- | --- | --- | --- |
| `-guardrail-run-retention-days` | `AIGATE_GUARDRAIL_RUN_RETENTION_DAYS` | `0` | `guardrail_runs` 保留天数；**`0` = 永不清理**；取值 `0`–`36500`，越界直接拒绝启动。配置为正数时网关启动时清理一次、此后每小时清理一次过期行。 |

保留期口径与 `-webhook-delivery-retention-days` / `-response-retention-days` 的「0 = 不清理」
一致：审计记录默认永久保留，需要清理时由运维**显式**配置天数。运行记录是异步写入
（队列 256、批量最多 64、每 2 秒或批次满时刷写，队满即丢弃并告警、绝不阻塞数据面），
因此短时窗口内 `guardrail_runs` 可能比请求晚到最多约 2 秒。

### `-allow-private-upstreams` 对远程护栏的影响

远程 HTTP 护栏复用数据面的 SSRF 防护（`provider.DoSSRFProtectedRequest`：URL 校验、拨号时
重解析、重定向校验），**与上游 URL 共用 `-allow-private-upstreams` /
`AIGATE_ALLOW_PRIVATE_UPSTREAMS` 开关**：

- 默认 `true`：私网/回环地址放行，内网自建的护栏服务可用。
- 置 `false` 收紧为严格模式时，**内网护栏服务会一起被挡掉**（表现是护栏失败，`fail_closed`
  下变成 503 `guardrail_unavailable`），不只是上游模型被挡。收紧前先确认所有
  `http` 类型护栏 `config.url` 指向公网可达地址，或把该护栏停用/改成 `fail_open`。
- 永久拒绝集（云元数据、link-local、未指定、多播、TEST-NET、`0.0.0.0/8`、
  `192.0.0.0/24` 等）在任何配置下都拦截；`http` 类型的 `url` 还禁止指向本网关自身的
  `/v1/*` 数据面路径，防止护栏调用递归进入数据面。
- 远程护栏鉴权只能引用 `credentials`（配置里不出现明文密钥）；凭据被停用按护栏失败处理，
  不做静默回退。
- **详情里的 `config` 已脱敏，不是可直接回写的 payload**：`GET /admin/guardrails*` 会掩码
  密钥类值（`header_secrets.Authorization: "api_key"` 显示为 `"ap***ey"`）。按「读详情 →
  改一个字段 → PUT 回去」操作时若把整个 `config` 一起回写，掩码会变成真实凭据键名，运行期
  随即报 `has no usable header secret`，默认 `fail_closed` 下绑定流量全部 503。服务端对含掩码
  的 `config` 明确返回 `400`；正确做法是省略 `config`（局部更新沿用库中原值）或重填原始
  `header_secrets` 键名。WebUI 的编辑表单也走同样的省略/重选口径。

## 3. 灰度、监控与可用性

### `fail_closed` 的可用性风险

`keyword`、`decision_model`、`http` 默认 `fail_closed`（`llm_judge` 恒 fail-open，不提供开关）。
**护栏可用性即数据面可用性**：远程护栏抖动、凭据停用、配置非法或快照校验失败，在
`fail_closed` 下都会把命中该护栏的请求放大成全站 503 `guardrail_unavailable`，而不是静默放行
未脱敏内容。上线前必须：

1. **先用 `logging_only` 灰度**：该事件永不改变流量，只写 `guardrail_runs` 与日志，用运行
   记录的失败率/命中率验证基线；也可用 `log` 动作或 `fail_open` 做同样的事。
2. **监控覆盖护栏失败率**：`guardrail_runs.action=error`、结构化日志
   （`guardrail` / `kind` / `stage` / `action` / `request_id` / `model`）、
   `guardrail.error` webhook 事件（`error_type` 字段），以及 503 `guardrail_unavailable`
   的比例；`guardrail.blocked` / `guardrail.flagged` 用于观察命中量。
3. 确认无异常后再切 `pre_call` / `post_call` 与 `fail_closed`；远程护栏的 `timeout_ms`
   （100–60000）与类型自带 `timeout` 要留足超时预算，避免上游抖动直接变成排队。
4. 关联排查用响应头 `X-AIGate-Request-Id`（32 位十六进制）与 `guardrail_runs.request_id`；
   启用请求日志时该头由请求日志中间件写入、护栏不覆盖，未启用时由护栏自行生成，此时只能靠
   响应头排查。

### 多实例与写后生效

引擎持有原子快照，请求路径只读；管理面写操作「先落库、再同步 Reload 当前实例」，
其余实例在 **30 秒 TTL** 内收敛。`GET /admin/guardrails` 的 `runtime` 子对象
（`invalid` / `last_error` / `effective_stream_mode` / `downgrade_reason`）是**本实例视角**，
多实例部署下每个实例各自一份，不能当作全集群事实。Reload 失败会返回 500
`guardrail_reload_failed`，但**配置已落库**，30 秒 TTL 会自愈——管理员同时看到「写入 500」
与「请求 503」往往是同一根因。

## 4. 请求方与测试接口的边界

- **请求方无法通过 `metadata` 关闭护栏**。请求体 `metadata.guardrails` 只能**点名启用**某条
  护栏（例如 `{"guardrails": ["pii"]}`），不提供 `disable_global_guardrails` /
  `guardrails_opt_out` 一类关闭键；网关也不读取任何此类键。读取后 `metadata.guardrails`
  会从转发 body 中剥离，避免把内部控制键发给上游（严格上游会 400）。关闭或停用护栏只能由
  管理员在管理台操作：`enabled=false` 或删除绑定。
- **`/test` 会真实消耗上游**。`POST /admin/guardrails/{id}/test` 使用护栏当前配置（即使
  `enabled=false`）、不受 `event_hooks` 限制，**不写 `guardrail_runs`、不发 webhook**，但
  `llm_judge` / `decision_model` / `http` 三类会发出真实调用，产生延迟与成本。输入文本只在
  内存中使用、不落库；因此接口按管理员维度限流（每管理员每分钟 20 次，超限 429）。
  带 `llm_enrichment` 的模板实例化同样会发起两次真实 chat 调用，并受
  100 个竞品上限与管理员 review 约束；产出恒 `enabled=false` 且不绑定。

## 5. 已知限制

1. **出站 `structured_messages` 仍是裁剪行**：远程 `http` 护栏发出的结构化消息
   `role=tool` 行缺 `tool_call_id`，严格的远端实现可能直接 400。建议对远程护栏先以
   `logging_only` 灰度，或把 `failure_mode` 设为 `fail_open`，确认远端兼容性后再切
   `fail_closed`。v1 也不发送 `tools`，因此第三方护栏无法改写工具定义。
2. **Responses 入口的三条已知限**（见设计 §5.3）：
   - `background:true` **不做 post_call**：该路径立即返回 queued 并起 goroutine，没有客户端
     响应可拦；`pre_call` 照常执行，后续 `GET /v1/responses/{id}` 读到的落库内容护栏不再介入。
   - `store:true` 的**落库内容不做 post_call 改写**：护栏若在写客户端前改写，落库内容仍是
     原文，`GET /v1/responses/{id}` 会回放未脱敏内容；需要强隔离时用 `store:false`。
   - **有状态请求会重复扫描历史**：`prepareResponsesState` 在护栏之前把
     `previous_response_id` / `conversation` 的历史拼进 `input`，因此每轮都重扫全量历史，
     成本与延迟随轮次线性增长；v1 不实现增量消息扫描。
3. **`fail_closed` 的可用性风险**：见第 3 节，护栏抖动会放大成全站 503；必须监控
   `guardrail.error` / `action=error` / 503 失败率，并优先用 `logging_only` 灰度。`llm_judge`
   恒 fail-open，是唯一不在此列的远程类护栏。
4. **内部调用先不记账**（设计裁决第 9 项）：裁判、决策与远程护栏的内部上游调用**先不记账**，
   只在 `guardrail_runs` 记录耗时与分数；这部分上游成本不可观测，与路由决策调用走
   `logDecisionCall` 的既有口径不同，后续版本再评估是否补齐。
5. 其他 v1 边界：流式响应固定 `block_only`（丢弃改写、原文本照常流出）；`buffer` 上限
   8 MiB、只支持 chat / messages，Responses 流式恒 `observe`；`during_call` 未实现；
   护栏只扫描文本，图片/音频/视频与 `tools[*].description` 不在扫描范围；降级到备用模型后
   不重新解析模型级绑定；请求日志插件不新增字段。

## 6. 可逆令牌化（keyword 的 tokenize 动作）

- 规则动作 `tokenize`：命中片段替换为 `[[AIGATE_PII:<TYPE>:<16 hex>]]` 令牌后转发上游，响应侧还原（含流式 SSE 与 Responses 的 `*.done` / `completed` 事件）。
- 映射存储：内存（单实例）或 Redis（`-redis-url`），值经主密钥 `AIGATE_MASTER_KEY` 加密；**未配主密钥时整体禁用**，`tokenize` 降级为 `mask_tag`。
- 作用域：虚拟密钥（APIKeyID）+ 会话标识；会话标识取 `X-AIGate-Session-Id` 头（优先）或 `metadata.session_id`（转发前剥离）。`session_id` 是 bearer 式标识，须不可猜测且不得跨用户复用。
- TTL：`tokenize.session_ttl` 默认 30m（1m–24h），`tokenize.request_ttl` 默认 5m（1m–1h）；每次 Put 按护栏配置刷新滑动窗口（Snapshot 只读不续期，避免默认值覆盖配置）。
- 容量：每 scope 1000 条，超限的新命中降级 `mask_tag`，不淘汰旧条目。
- 降级：Put/Snapshot 失败或主密钥缺失时以 `mask_tag` 或 `[<TYPE>_REDACTED]` 兜底，不向客户端下发令牌串。
- 日志与回调：requestlog / callback（含 Langfuse）**不落原文也不落令牌**，只记掩码片段（前 2 后 2 + 固定 4 星，≤4 字符整体 `****`）；规则未命中的 PII 仍会原样落日志（与既有行为一致）。
- 已知限制：模型改写令牌不还原；Responses `store:true` / `background:true` 落库为令牌文本，跨轮需会话作用域；非流式还原对响应字节整串扫描（覆盖 Surface 盲区）；流式不合成帧，令牌恰跨最后一个 delta 与收尾帧时 delta 流会残留半截令牌串（令牌不含原文）。
