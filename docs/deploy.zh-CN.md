# 部署

[English](deploy.md) | [简体中文](deploy.zh-CN.md)

本文档说明如何运行 Tencent Cloud AIGate、完整的配置项参考、密钥加密、Docker 镜像、上游
SSRF 策略以及日常运维要点。项目概览见 [README](../README.zh-CN.md)。

网关是单二进制（内置 `/ui/` 管理台）。它需要一个数据库（本地用 SQLite，生产用 MySQL），以及到
其转发目标模型端点的网络连通性（如配置了 webhook，还需要到投递接收端的连通性）。

## 本地：SQLite

SQLite 用于本地开发与体验。它是单写数据库，无法以多副本方式部署。

```bash
make run
```

`make run` 会构建 `bin/aigate` 并基于 SQLite 文件启动：

```bash
bin/aigate -db-type sqlite -db-dsn aigate.db -init-admin-token dev-admin-token
```

走 SQLite 时，网关在启动阶段自动建表，无需任何 schema 步骤。`make build` 单独产出
二进制，`make test` 运行单测。执行 `bin/aigate -version` 会在不触碰数据库的情况下
打印版本号、commit、构建时间与 Go 版本。

## 生产：MySQL

本地体验之外的场景一律使用 MySQL。Schema 由外部显式管理：网关**不会**对 MySQL
做自动迁移，因此必须先导入 `sql/init.sql`。

```bash
# 1) 建库
mysql -h 127.0.0.1 -P 3306 -u root \
  -e "CREATE DATABASE aigate DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;"

# 2) 导入 schema
mysql -h 127.0.0.1 -P 3306 -u root aigate < sql/init.sql
```

`sql/init.sql` 会创建全部表（共 25 张：`users`、`ai_model`、`api_keys`、
`llm_usage_logs`、`daily_usage_summaries`、`user_groups`、`settings`、`credentials`、
`webhooks`、`webhook_deliveries`、`response_states`、`ai_model_prices`、
`ai_model_price_rates`、`ai_model_price_corrections`、`billing_calendar`、`currency_rates`、
`ai_model_targets`、`api_key_service_models`、
`api_key_model_rate_limits`、`mcp_servers`、`api_key_mcp_servers`、`mcp_tool_calls`、
`guardrails`、`guardrail_bindings`、`guardrail_runs`），并写入单例 `settings` 行，作为全局默认值的承载。
`ai_model` 一张表同时承载上下游模型行，由 `model_type` 区分（`up` 上游部署、`down` 公开下游名），
协议列为 `protocol_type`（`down` 行为空串）；`ai_model_targets` 是路由关联边（`router_id` 必须是
`down` 行，`upstream_id` 可以是 `up` 或 `down` 行），`api_key_service_models` 是密钥可见性（列
`model_id`）；`api_key_model_rate_limits` 是密钥 × 下游模型的限流配置；
`ai_model_price_rates` 是价目扩展费率行、`ai_model_price_corrections` 是价目纠错审计。三张 `mcp_*` 是 MCP 网关的服务器注册表、密钥级授权与
工具调用审计（见 [docs/mcp.zh-CN.md](mcp.zh-CN.md)）；三张 `guardrail*` 是护栏引擎的配置、
绑定与运行审计（见 [docs/guardrail.zh-CN.md](guardrail.zh-CN.md)）。

然后用 DSN 启动网关。DSN 采用 `go-sql-driver/mysql` 格式，且必须保留
`parseTime=True`：

```bash
bin/aigate \
  -db-type mysql \
  -db-dsn 'user:password@tcp(127.0.0.1:3306)/aigate?charset=utf8mb4&parseTime=True&loc=Local' \
  -timezone Asia/Shanghai \
  -init-admin-token '<引导管理员 token>' \
  -master-key '<64 hex 或 base64 主密钥>'
```

DSN 结构为 `user:password@tcp(host:port)/database?params`。请保留 `parseTime=True`
以保证时间列正确扫描，并设置 `charset=utf8mb4`。

schema 变更需在 GORM 模型与 `sql/init.sql` 两处同步（`init.sql` 是全新安装的单一
事实源）：直接修改 `sql/init.sql`。**0.4.0 不提供从 0.3.x 及更早的就地升级**（0.3.0 起也不支持）：既有
MySQL 实例（0.3.x 及更早）请先备份，再按新的 `sql/init.sql` 重新初始化并重新创建业务数据
（模型、路由、密钥等）；旧库无法原地推导新价目表与纳元化列。SQLite 开发库由启动时
AutoMigrate 重建（删除旧数据库文件）。0.4.0 相对 0.2.x/0.3.x 仅支持全新安装：截至 0.4.0 的
增量脚本（含仅适用于 pre-0.3.0 实例的 `sql/20261216-rate-limit.sql`）不得对 0.3.0 或 0.4.0
schema 执行。唯一适用于 0.4.0 MySQL schema 的增量脚本是自动服务模型发布新增的
`sql/20261216-auto-service-model.sql`（见下文「自动服务模型 schema 升级」）；用更新后的
`sql/init.sql` 全新安装的实例已包含这些列。

## 配置项

每项配置都同时提供命令行 flag 与 `AIGATE_*` 环境变量，优先级为：
**flag > 环境变量 > 默认值**。配置在启动阶段校验；非法取值（未知 `db-type`、非法
`timezone`、`usage-buffer < 1`、`webhook-buffer < 1`、`webhook-delivery-retention-days` 为负、
`response-retention-days` 为负或超过 36500、`response-background-timeout` 非正数、`redis-url` 非法、`quota-exceeded-status` 非
429/403、`mcp-call-retention-days` 为负或超过 36500、`addr`/`db-dsn` 为空、主密钥格式错误）会让进程直接退出，而不是静默兜底。

| Flag | 环境变量 | 默认值 | 校验 / 说明 |
|------|----------|--------|-------------|
| `-addr` | `AIGATE_ADDR` | `:8080` | 监听地址，不能为空。 |
| `-db-type` | `AIGATE_DB_TYPE` | `sqlite` | 取值 `sqlite` 或 `mysql`。 |
| `-db-dsn` | `AIGATE_DB_DSN` | `aigate.db` | SQLite 文件路径或 MySQL DSN，不能为空。 |
| `-timezone` | `AIGATE_TIMEZONE` | `Asia/Shanghai` | IANA 名称，用于配额窗口与日聚合标签；必须可加载。 |
| `-usage-buffer` | `AIGATE_USAGE_BUFFER` | `256` | 用量异步写入队列容量，须 >= 1。 |
| `-webhook-buffer` | `AIGATE_WEBHOOK_BUFFER` | `256` | webhook 事件投递队列容量，须 >= 1；非法取值在启动阶段直接拒绝，不做静默归一。 |
| `-webhook-delivery-retention-days` | `AIGATE_WEBHOOK_DELIVERY_RETENTION_DAYS` | `7` | `webhook_deliveries` 记录的保留天数（`0` = 永久保留）；投递器启动时清理一次、此后每小时清理过期记录；须 >= 0。 |
| `-allow-response-storage` | `AIGATE_ALLOW_RESPONSE_STORAGE` | `true` | 站点级 Responses 存储开关。为 `false` 时全部请求按 `store:false` 处理，`store` / `previous_response_id` / `conversation` / `background` 一律返回 `400`（显式 `store:true` 明确拒绝，不静默改写）。 |
| `-response-retention-days` | `AIGATE_RESPONSE_RETENTION_DAYS` | `7` | `response_states` 记录的保留天数（`0` = 永久保留）；网关启动时清理一次、此后每小时清理过期记录；须 >= 0 且 <= 36500。 |
| `-response-background-timeout` | `AIGATE_RESPONSE_BACKGROUND_TIMEOUT` | `30m` | `background:true` 任务的总时长上限；超时或进程重启遗留的行被置为 `failed`；须为正数。 |
| `-max-request-body-mb` | `AIGATE_MAX_REQUEST_BODY_MB` | `200` | 数据面（`/v1/*`）请求体上限（MiB，1–1024）。默认 200 MiB 已覆盖 Codex 等每轮携带完整历史与截图的 Agent 客户端；管理面与用户面固定 1 MiB。 |
| `-quota-exceeded-status` | `AIGATE_QUOTA_EXCEEDED_STATUS` | `429` | 仅支持 `429` 或 `403`；配额校验拒绝请求时使用的状态码。 |
| `-redis-url` | `AIGATE_REDIS_URL` | （空） | 限流与路由运行态（在途、延迟、健康冷却）共用的 Redis 连接串：`redis://` 或 `rediss://`（如 `redis://user:pass@host:6379/0`）。为空则用进程内限流器且路由指标仅在单实例生效，**只对单实例有效**；生产多副本**必须**配置 Redis，否则各副本各算各的、各自按本实例状态路由。非法 URL 拒绝启动（`invalid redis-url: ...`）；启动时 Ping 失败只告警。见「限流」与「路由运行态指标」。 |
| `-init-admin-token` | `AIGATE_INIT_ADMIN_TOKEN` | （空） | 引导管理员 token；为空表示「自动生成并打印一次」。 |
| `-allow-private-upstreams` | `AIGATE_ALLOW_PRIVATE_UPSTREAMS` | `true` | 放行私网/回环上游；置 false 收紧为 SSRF 严格模式。 |
| `-master-key` | `AIGATE_MASTER_KEY` | （空） | AES-256-GCM 主密钥：64 位 hex 或 base64（解码后 32 字节）。为空则禁用加密（明文存储 + 启动告警）。见「密钥加密」。 |
| `-migrate-encrypt` | — | `false` | 一次性启动开关：加密存量明文密钥行后退出（不起服务）。需同时配置 `-master-key`。见「密钥加密」。 |
| `-request-log` | `AIGATE_REQUEST_LOG` | `none` | 请求日志实现：`none`（默认，关闭）、`sqlite` 或 `es`；未知名字在启动阶段拒绝。启用后注册 `GET /admin/request-logs` 与 `GET /admin/request-logs/{id}`。 |
| `-request-log-config` | `AIGATE_REQUEST_LOG_CONFIG` | （空） | 内联 JSON 对象，原样交给请求日志插件；非空时必须是合法 JSON 对象。 |
| `-request-log-config-file` | `AIGATE_REQUEST_LOG_CONFIG_FILE` | （空） | JSON 配置文件路径，优先于 `-request-log-config`；**ES 凭据请放这里**，不要放内联 flag 或命令行。 |
| `-callback` | `AIGATE_CALLBACK` | `none` | 日志回调实现：`none`（默认，关闭）、`langfuse` 或 `langfuse_otel`；未知名字在启动阶段拒绝。 |
| `-callback-config` | `AIGATE_CALLBACK_CONFIG` | （空） | 内联 JSON 对象，原样交给回调插件；非空时必须是合法 JSON 对象。 |
| `-callback-config-file` | `AIGATE_CALLBACK_CONFIG_FILE` | （空） | JSON 配置文件路径，优先于 `-callback-config`；**Langfuse 凭据请放这里**。 |
| `-mcp-enabled` | `AIGATE_MCP_ENABLED` | `false` | MCP 网关站点级开关。默认关闭：整段 `/mcp*` 与 `/admin/mcp/*` 路由都不注册（404）；开启见 [docs/mcp.zh-CN.md](mcp.zh-CN.md)。 |
| `-mcp-call-retention-days` | `AIGATE_MCP_CALL_RETENTION_DAYS` | `30` | `mcp_tool_calls` 审计行的保留天数（`0` = 永久保留）；启动时清理一次、此后每小时清理；须 >= 0 且 <= 36500。 |

请求日志插件**默认关闭**；核心存储 schema 未变，启用**不需要 SQL 迁移**。实现专属配置
（含 ES 凭据）放在 `-request-log-config-file` 指向的 JSON 里，避免凭据出现在进程命令行，
见 [docs/request-log.zh-CN.md](request-log.zh-CN.md)。

启用 `-request-log=es` 时，**网关启动之前** ES 必须可达、索引必须可创建：`Init` 在启动时
探测/创建索引（受 `timeout` 约束，默认 `5s`），失败即拒绝启动。而运行期 ES 故障只产生告警，
绝不阻塞数据面。

日志回调同样**默认关闭**（`-callback=none`），启用 `-callback=langfuse` 时按请求向 Langfuse
异步投递 trace/generation，配置说明（含凭据文件、覆盖范围与限制）见
[docs/log-callback.zh-CN.md](log-callback.zh-CN.md)。自建的 Langfuse v4 `events_only` 部署
（如 docker-compose 部署）请改用 `-callback=langfuse_otel`（OTLP 端点）：旧摄取端点在此类部署
下只接受 score，返回 207 且每条事件 400，trace/generation 全被拒；两个实现配置键相同，凭据
文件同一份即可。

`-init-admin-token` 只在尚不存在管理员时生效。若管理员已存在，该 flag 被忽略并记
一条日志。token 以哈希入库，明文不落库。

`-version`（或 `--version`）会在任何配置/数据库动作之前打印多行构建信息
（`Tencent Cloud AIGate <版本号>`、`commit`、`dirty`、`build time`、`go version`）并退出；
它不接受其它 flag。同样的数据在运行时由 `GET /version` 提供（见 `API.zh-CN.md`），
额外包含 `started_at`。

各字段的取值方式：

- `version` 由构建期注入。`make build` 使用 `git describe --tags --always --dirty`，
  因此本地构建可能是 `v0.1.0-59-g6d75021-dirty` 而不是裸的 `v0.1.0`；Docker 镜像取
  `--build-arg VERSION=...`（CI 传 tag 名）。两种形式都不是严格 SemVer，不要按
  SemVer 解析 `version`；判断工作区是否有未提交改动请看独立的 `dirty` 字段。
- `commit` / `build_time` 未注入时取自 Go 工具链写入的 VCS 元数据。
- `dirty` 只对直接在工作区构建出的二进制有意义。Docker 与 CI 构建复制的是干净树，
  恒为 `false`。

## 限流

限流只覆盖三个推理入口：`POST /v1/chat/completions`、`POST /v1/messages` 与
`POST /v1/responses`。`/v1/decisions`、`/v1/systemone`、路由策略的内部决策调用、MCP 面与
`GET /v1/models` **不接入**限流。

**窗口与桶。** 每个桶都是固定 **60 秒**窗口，由 TTL 驱动；走 Redis 时桶 key 以
`aigate:rl:` 为前缀。窗口起点是该桶在本窗口的**首次写入**：首次 `INCRBY` 时用 `PEXPIRE`
设置 60 秒 TTL，`PTTL` 给出剩余窗口（用于 `Retry-After`），key 过期即开启下一个窗口。
Lua 脚本刻意**不调用** Redis `TIME`，因此不存在多实例时钟漂移，也便于用 miniredis
`FastForward` 推进 TTL 驱动窗口。固定窗口允许边界处的瞬时突发（相邻两个窗口合计最多约为
上限的两倍），这是固定窗口的固有行为，属预期。三组桶互不混用、各自独立检查：

1. 密钥整体 —— `api_keys.rpm_limit` / `tpm_limit`。
2. 密钥 × 下游服务模型 —— `api_key_model_rate_limits`，管理面密钥接口以 `model_rpm_limit` /
   `model_tpm_limit` 映射暴露，键为下游 `down` 行的 `ai_model.name`。
3. 上游供应商模型 —— 选中 `up` 行的 `ai_model.rpm_limit` / `tpm_limit`，按实际选中的
   `provider_model_id` 计数。

`0` = 不限（所有字段缺省为 0）。RPM 每请求只记一次、不退桶；TPM 在准入时预留「输入估算 +
输出预留」（缺省 `1024` token，且不超过最小生效 TPM 上限），请求结束时按真实用量结算
（多退少补）。占用后提前返回的路径全额退回预留。上游供应商模型桶在每次尝试上都会累加，即使
其配置的上限为 `0`（`0` 只关闭拒绝，不关闭计数），因此 `usage-based` 与策略限额预过滤能读到
真实用量。

**Redis 与 fail-open。** `-redis-url` 为空时使用进程内限流器，并记告警
`redis is not configured; rate limits are enforced per instance only`；多副本部署必须配置
`redis://` / `rediss://` 才能共享计数与路由运行态。非法 URL 拒绝启动（`invalid redis-url: ...`），启动时
Ping 失败只产生告警。运行期 Redis 命令出错按 fail-open 处理：记 `slog.Warn` 并放行本次请求，
**不会**自动切换到进程内计数（避免多副本下计数口径漂移）。桶 key 不含配置、上限实时查库，
因此改上限即时生效；删除或停用密钥/模型无需清理桶，靠 60 秒 TTL 自然过期。

**拒绝与路由。** 限流**恒为** `429` 并带 `Retry-After`（秒，≥ 1），与
`-quota-exceeded-status` 无关（后者只作用于用量配额）。chat/responses 用 OpenAI 风格错误体，
`/v1/messages` 用 Anthropic `rate_limit_error` 信封；文案为
`Key rate limit exceeded (rpm|tpm)`、`Key model rate limit exceeded (rpm|tpm)` 与
`Upstream model rate limit exceeded`。不回 `X-RateLimit-*` 响应头，也不新增 webhook 事件。
上游桶满时跳到候选链的下一个候选；全部已满且未发起任何尝试 → `429`（仅熔断跳过仍为 `502`，
一旦发起过尝试则既有失败语义不变）。`background: true` 的 Responses 在创建 queued 行之前
先预留主上游（满 → `429`，不建行）。

## 路由运行态指标

运行态感知的路由策略除了限流桶之外，还会读取每个上游的路由状态：在途尝试、最近的 TTFT/总延迟
样本与健康冷却。每次上游尝试运行期间都会增加在途数（10 分钟租约；Redis key TTL 20 分钟），每个
模型最多保留最近 50 条 TTFT 与总延迟样本（样本 key 保留 1 小时，每次写入刷新）；延迟只在成功
尝试上记录。可用性失败——连接/传输错误、可重试 5xx 响应、流式已开始后中断——计入失败；非可重试
4xx、429 与客户端取消记中性。60 秒窗口内 3 次失败会为该上游打开 30 秒冷却；一次成功会清除失败
计数与冷却。策略运行前统一剔除处于冷却的候选；若全部候选都在冷却，则保留全部（fail-open）。策略
的 RPM/TPM 预过滤把每个候选当前窗口的用量加上与强制阶段相同的 TPM 预留量（输入估算 + 输出预留，
按最小生效 TPM 上限封顶）与候选上限比较，因此预过滤与 `429` 的判定口径一致。

配置 `-redis-url` 后，在途、延迟与健康状态存放在 Redis 的 `aigate:route:` key 前缀下，由所有
副本共享，并与限流使用同一 client。指标读写有超时上限（快照 200 ms、结束 500 ms）；任何 Redis
命令错误均 fail-open——指标返回空/零值，绝不让请求失败——并触发 5 秒命令冷却，期间指标命令跳过
Redis（错误告警限频为每 10 秒一次）。`-redis-url` 为空时，在途、延迟与健康状态只在单实例内
生效，与进程内限流器一致。

## 密钥加密

有两列存放密钥：`credentials.secrets_json`（上游凭据，每个上游 `ai_model` 行以
`credential_id` 引用一个）与 `webhooks.secret`。模型行本身不带密钥。两列适用同一策略。

| 状态 | 行为 |
|------|------|
| 未配置主密钥 | 明文存储。启动时输出告警：`AIGATE_MASTER_KEY is not configured: credential secrets and upstream api keys will be stored in plaintext...`。 |
| 已配置主密钥 | 新写入以 AES-256-GCM 加密，落库形态为 `enc:v1:<base64(nonce‖ciphertext)>`；读取与转发时透明解密为明文发给上游。 |
| 主密钥非法 | 进程拒绝启动并给出原因。 |

**主密钥格式。** 必须解码为恰好 32 字节，形态为 64 位 hex 或 base64（标准或 URL-safe、
带或不带填充均可）。可用如下方式生成：

```bash
openssl rand -hex 32
```

**「配置后新写入加密」。** 开启 `-master-key` 只改变*新增与更新*值的写入方式，**不会**
改写已明文落库的存量行。过渡期转发不受影响：读取端把不带 `enc:v1:` 前缀的值一律按
明文处理（带前缀的则解密）。要把存量行就地加密，执行一次性迁移：

```bash
# 加密存量明文密钥行后退出（不会启动服务）
bin/aigate -db-type mysql \
  -db-dsn '<DSN>' \
  -master-key '<主密钥>' \
  -migrate-encrypt
```

迁移会输出一行汇总：

```text
encryption migration finished: migrated=<n> skipped=<n> failed=<n>
```

- `migrated` —— 本次被加密的明文行数。
- `skipped` —— 已是 `enc:v1:` 密文（或为空）而被跳过的行数。
- `failed` —— 加密失败的行数；迁移不会因单行失败而中断，请查看日志。

迁移是**幂等**的：重复执行会跳过已加密行，不会二次加密。它要求已配置主密钥；未配置
时会报错退出：`-migrate-encrypt requires a master key`。

> **务必备份并妥善保管主密钥。** 没有密钥托管或找回路径：主密钥一旦丢失，所有密文都
> 无法解密、上游调用会失败。请放入密钥管理服务，不要写进仓库或数据库。当前版本不支持
> 换钥——换用新主密钥需要专门的迁移。

## Docker

仓库提供多阶段 `Dockerfile`：先构建静态二进制（关闭 CGO；SQLite 使用纯 Go 驱动），
再拷贝到极简的 `alpine` 运行镜像，以非 root 用户（UID/GID 65532）运行。

```bash
docker build -t aigate .
```

用 SQLite（默认）运行。默认 DSN 为 `/data/aigate.db`，镜像已为非 root 用户预建可写的
`/data`，因此把宿主目录挂载到该处以持久化数据：

```bash
docker run -d --name aigate \
  -p 8080:8080 \
  -v "$PWD/gateway-data:/data" \
  -e AIGATE_INIT_ADMIN_TOKEN='<引导管理员 token>' \
  -e AIGATE_MASTER_KEY='<64 hex 或 base64 主密钥>' \
  aigate
```

说明：

- **端口** —— 镜像暴露 `8080`，按需发布（`-p 8080:8080`）。
- **数据目录** —— SQLite 默认落在容器工作目录下的 `/data/aigate.db`。把 volume 挂到
  `/data` 才能跨重启保留数据库；不挂载则容器重启即丢失全部数据。
- **主密钥** —— 传 `-e AIGATE_MASTER_KEY=…` 启用加密；不传则以明文运行（带启动告警），
  见「密钥加密」。
- **健康检查** —— 镜像声明了 `HEALTHCHECK`，每 30s 通过 `wget` 调用 `GET /healthz`，
  超时 3s、启动期 5s。`docker ps` 会显示 `healthy`/`unhealthy`；健康响应为
  `{"status":"ok"}`。
- **MySQL** —— 覆盖启动命令以指向外部数据库：
  `docker run ... aigate -db-type mysql -db-dsn '<DSN>' -master-key '<主密钥>'`。

## 上游 SSRF 策略

发往上游模型端点与 webhook 接收端的出站请求都会经过 SSRF 防护，覆盖三个点位：
请求前的 URL 校验、拨号时的地址校验（会重新解析 DNS）、以及每一个重定向目标的校验。

日志回调的 Langfuse 出口不在此策略内：目标由运维配置的 `host` 决定，使用标准库
HTTP 客户端、不经过 SSRF 拨号器，也不受 `-allow-private-upstreams` 约束。

被拒绝的地址分两档：

1. **永久拒绝** —— 与配置无关、始终拒绝，因为放行它们不存在合法用途。包含云元数据
   地址（`169.254.169.254`、`100.100.100.200`、`fd00:ec2::254`）、link-local
   （`169.254.0.0/16`、`fe80::/10`）、未指定地址（`0.0.0.0`、`::`）、多播/广播、
   `0.0.0.0/8`、`192.0.0.0/24`、`240.0.0.0/4`，以及 TEST-NET 网段
   （`192.0.2.0/24`、`198.51.100.0/24`、`203.0.113.0/24`）。
2. **仅严格模式拒绝** —— 默认放行，置 `-allow-private-upstreams=false` 后拒绝。
   包含回环（`127.0.0.0/8`、`::1`）、RFC1918（`10/8`、`172.16/12`、`192.168/16`）、
   CGNAT（`100.64.0.0/10`）、`198.18.0.0/15`、ULA（`fc00::/7`）与
   `2001:db8::/32`。

因此指向本机或内网的上游开箱可用（本机的 Ollama/vLLM、内网自建的模型服务、本地
API 代理等）。当上游与 webhook 目标只允许公网时，显式收紧：

```bash
bin/aigate ... -allow-private-upstreams=false
# 或
AIGATE_ALLOW_PRIVATE_UPSTREAMS=false bin/aigate ...
```

收紧后，解析到私网或回环地址的上游会被拒绝，报 `target address not allowed`。
该开关只控制这一档；永久拒绝集（含云元数据地址）在任何配置下都保持拦截。
同一策略也作用于 webhook 投递——内网接收端受同一开关控制。

上游请求**不使用环境变量代理**（`HTTP_PROXY` / `HTTPS_PROXY`）：一旦走代理，拨号层
校验的将是代理地址而非真实目标，与「SSRF 全链硬化」冲突。需要代理出口时请使用透明
代理或专用 NAT。

## 运维要点

### 启动与优雅停机

收到 `SIGINT`/`SIGTERM` 后，网关先停止接受新请求，最多等待 10 秒让在途请求完成，随后
按 `srv.Shutdown` → 请求日志 writer → 回调 Dispatcher → 用量队列 → webhook 队列的顺序
排空；各阶段共用同一 10 秒预算，预算耗尽时未排空事件会丢失。`stopped` 日志给出四个
计数：`usage_dropped` / `webhook_dropped` / `request_log_dropped` / `callback_dropped`
（后者只统计 `Submit` 侧丢弃）。队列都是异步写入，极端负载下可能丢失少量条目；网关
不承担计费真源职责，webhook 投递也是「尽力而为 + 重试」语义。

### 日志

日志为结构化输出，经 `log/slog` 写到 stderr。启动日志包含监听地址、DB 类型、时区与
SSRF 设置（未配置主密钥时含安全告警）；`stopped` 日志包含上述四个丢弃计数。请求
链路中的失败（模型解析、上游错误、用量写入失败）与 webhook 投递失败都会连同相关标识
一起记录。

### 首次启动的管理员 token

当不存在管理员且 `-init-admin-token` 为空时，网关会生成一个 token 并**只打印一次**
到 stdout，前缀为 `initial admin token (shown once):`。服务端只存哈希，因此 token
丢失无法找回——请改为通过管理面 API 重新签发。重启网关不会重建或重新打印管理员。

### 请求限制

请求体上限为 1 MiB。HTTP 服务使用 10 秒的请求头读取超时；上游调用使用 5 分钟客户端
超时（流式 `/v1/messages` 请求为 30 分钟）。

### 健康检查

`GET /healthz` 返回 `{"status":"ok"}`，免鉴权，可用于存活探针。Docker 镜像即用它作为
`HEALTHCHECK`。

### webhook 投递

webhook 订阅位于 `/admin/webhooks`；每条投递最多尝试 **3 次**（两次尝试之间分别等待
1s 与 5s），单次超时 10 秒，最终记录为 `success` 或 `failed`。信封、请求头与签名口径
见 API 参考的「webhook 事件交付」附录。

排查投递请使用可查询的投递记录：

```bash
# 查看某订阅的近期投递（分页、按时间倒序）
curl -sS "http://127.0.0.1:8080/admin/webhooks/1/deliveries?page=1&page_size=50" \
  -H "Authorization: Bearer <ADMIN_TOKEN>"
```

每条记录带 `status`、`attempts`、`last_status` 与 `last_error`，可区分「接收端不可达」
（`network_unreachable`、`last_status` 为 0）与「接收端返回错误」（`last_status` 5xx）。
由于投递是异步的，接收端缓慢或不可用不会影响数据面：事件队列（`-webhook-buffer`）满时
事件被丢弃并计数，而非阻塞调用方。

> **暂无保留策略。** 投递记录不会被网关裁剪或过期，会无限累积。当前没有内置 TTL 或
> 清理任务，请自行规划归档或删除旧的 `webhook_deliveries` 行。

## 构建与测试

```bash
make build      # 构建 bin/aigate
make test       # 单测
make vet        # go vet
make test-e2e       # 端到端冒烟（SQLite，无外部依赖）
make test-e2e-mysql # 同一套用例跑 MySQL（起 mysql:8.0 容器；需 Docker）
```

从源码构建需要 **Go 1.27+**（MCP 网关使用的 Go SDK 与 1.22 路由模式以此版本为准）。

`make test-e2e` 构建两个二进制，用 mock 上游驱动，后端是临时 SQLite 库（由网关启动时
AutoMigrate 建表，跑完删除）。`make test-e2e-mysql` 默认启动一次性 `mysql:8.0` 容器（需
Docker；宿主机没有 `mysql` 客户端时会自动 `docker exec` 进容器执行 SQL），重置专用
`aigate_e2e` 库、导入 `sql/init.sql` 后跑同一套用例；设置 `AIGATE_E2E_MYSQL_USE_EXISTING=1`
可改为复用已有 MySQL 实例。前置条件与环境变量覆盖见 `test/e2e/README.md`。

### 历史版本：从 0.1.0 升级到 0.2.0（仅适用于 0.2.x；0.4.0 仅支持全新安装）

MySQL 部署**不会**自动迁移；SQLite 部署由 AutoMigrate 在启动时补齐。MySQL 请在启动新版本前
按下面顺序执行五个增量脚本。全新安装只导入 `sql/init.sql` 就够了；前四个脚本不可重复执行，
第二次会以 `Duplicate column name` 报错，这是刻意为之，避免静默漏建。**第五个是例外**：
`sql/20261214-mcp-gateway.sql` 只含 `CREATE TABLE IF NOT EXISTS`，可以重复执行。

```bash
mysql -u... -p dbname < sql/20261123-cost-billing.sql         # billing_mode 与价格/汇率表
mysql -u... -p dbname < sql/20261124-auto-routing.sql         # 路由规则与 auto 伪模型
mysql -u... -p dbname < sql/20261124-model-capabilities.sql   # context_window、max_output_tokens、supports_image、effort_levels
mysql -u... -p dbname < sql/20261130-model-compat-options.sql # compat_options（存量行回填为 '{}'）
mysql -u... -p dbname < sql/20261214-mcp-gateway.sql         # MCP 三张表：mcp_servers / api_key_mcp_servers / mcp_tool_calls
```

五个脚本都只加列/建表、不重写已有数据，可以在线执行、无需停机；存量模型行为与升级前一致，
直到有人在管理面配置新字段。Responses 有状态调用所需的 `response_states` 表在 SQLite 由
AutoMigrate 创建，MySQL 侧已包含在 `sql/init.sql` 中——比它更早的实例请先补导入该脚本。
MCP 面还需显式开启 `-mcp-enabled=true`（默认 `false`），建表本身不会注册任何 MCP 路由。

**即使保持 `-mcp-enabled=false`，升级也必须先执行第 5 个增量脚本。** 本版本的既有密钥管理
接口会读 `api_key_mcp_servers`：`dto.BuildKeyResponse` / `ListKeyResponses` 调
`ListMCPServers`，凭据删除调 `CountMCPCredentialRefs`。存量 MySQL 未执行
`sql/20261214-mcp-gateway.sql` 时，既有密钥 CRUD/列表与凭据删除接口会直接 500。
启动新二进制前请按顺序执行完五个脚本；开关只控制 MCP 路由是否注册。

数据面请求体上限是启动参数而非表结构：`-max-request-body-mb` 默认 200，只作用于 `/v1/*`。

### 限流相关的 schema 升级（仅 pre-0.3.0）

> 历史说明：执行当时模型表还是 `provider_models` / `service_models`。在当前（合并为 `ai_model` 的）
> 版本上，唯一受支持的安装路径是全新导入 `sql/init.sql`（0.4.0 起的全新安装口径）；本脚本仅保留其
> 历史升级窗口。

`api_key_model_rate_limits` 与限流列随 **0.3.0** 发布（当时 `sql/init.sql` 为 24 张表；
0.4.0 为 26 张表并已包含）。`sql/20261216-rate-limit.sql` 仅适用于 0.3.0 之前创建
（pre-0.3.0 / 20261216 前）的 MySQL 实例，不得对 0.3.0 或 0.4.0 schema 执行；
**0.4.0 相对 0.2.x/0.3.x 仅支持全新安装**，请直接导入 `sql/init.sql`；下文的自动服务模型
脚本才是适用于 0.4.0 schema 的升级脚本。

```bash
mysql -u... -p dbname < sql/20261216-rate-limit.sql     # （历史，仅 pre-0.3.0）api_keys / provider_models 的 rpm_limit + tpm_limit，以及 api_key_model_rate_limits 表
```

该脚本**仅用于升级、不可重复执行**（`ALTER TABLE ... ADD COLUMN` + `CREATE TABLE`），第二次执行
会以 `Duplicate column name` 报错，这是刻意为之。SQLite 由 AutoMigrate 补齐列与新表。
脚本只加列/建表、不改写已有行，因此未配置上限时（全部为 0 = 不限）数据面行为与之前一致。

### 自动服务模型 schema 升级（仅 MySQL；0.4.0 schema → 自动服务模型版本）

> 历史说明：本脚本面向 0.4.0 schema，当时的模型表是 `provider_models` 与 `service_models` /
> `service_model_targets`。当前版本已将它们合并为 `ai_model` + `ai_model_targets`；请在新库上全新
> 导入当前 `sql/init.sql`，不要执行这些增量脚本。

自动创建服务模型能力新增 `service_models.auto_key`（`CHAR(64) NULL`，唯一键
`uk_service_models_auto_key`）、`service_model_targets.auto_created`（`TINYINT(1) NOT NULL
DEFAULT 0`）与 `settings.auto_service_model_backfill_v1`（`TINYINT(1) NOT NULL DEFAULT 0`）。
MySQL 请在启动新二进制前执行一次新增的增量脚本：

```bash
mysql -u... -p dbname < sql/20261216-auto-service-model.sql # auto_key + uk_service_models_auto_key、目标边 auto_created、回填标记
```

这是适用于**尚未包含这些列的 0.4.0 `sql/init.sql` 安装实例**的升级脚本。用更新后的
`sql/init.sql` 全新安装的实例已包含这三项，**不得**再执行该脚本。脚本仅用于升级、不可重复
执行（`ALTER TABLE ... ADD COLUMN` 与新增唯一索引）；第二次执行会以
`Duplicate column name` 报错，这是刻意为之。SQLite 由启动时 AutoMigrate 补齐列。脚本只加
列/索引、不改写已有行，因此升级前路由行为不变；新二进制首次启动时的一次性回填
（`settings.auto_service_model_backfill_v1`）会为每个既有 `(provider, model_id)` 模型组
创建一个服务模型、挂上 `auto_created=true` 关联边、名称冲突跳过并告警，然后置位回填标记。
