# 日志回调（Langfuse）

日志回调是一个**可替换实现的能力**（能力级插件），不是插件链：数据面外层中间件 tee 推理
请求的正文与响应，proxy 在记账点注入结构化事实，请求结束后组装成事件，经异步投递器交给
所选实现，由实现把观测数据推到外部系统。它**默认关闭**：`-callback=none`（默认值）不安装
采集中间件、不启动投递器、不产生任何外发请求。v1 的实现为 `langfuse` 与 `langfuse_otel`；
**未知实现名在启动阶段直接拒绝**，不静默兜底。启用**不需要 SQL 迁移**：核心 schema
（`sql/init.sql`）未变，也**不新增任何 HTTP 路由**。回调与请求日志互不依赖，可单独或同时开启。

本文是配置、数据映射与限制的事实源；英文镜像见 [log-callback.md](log-callback.md)。

## 能力说明

默认实现 `langfuse` 使用 Langfuse 摄取 API `POST {host}/api/public/ingestion`（Basic auth +
`{"batch":[...]}`），**每次推理请求投递一条 `trace-create` 与一条 `generation-create`**。

实现 `langfuse_otel` 面向自建的 Langfuse v4 `events_only` 部署（如 docker-compose 部署），
这类部署**必须选 `langfuse_otel`**：旧 `langfuse` 实现走 `/api/public/ingestion`，在 v4
`events_only` 下只接受 score，返回 207 且每条事件 400，trace/generation 全被拒。两个实现共用
同一份配置字段，端点由实现名决定，详见「Langfuse v4（OTLP）」。

| 项目 | 覆盖范围 |
|------|----------|
| 入口 | `POST /v1/chat/completions`、`POST /v1/messages`、`POST /v1/responses`（精确路径 + POST，其余直通） |
| 形态 | 流式（SSE）与非流式；成功与失败（失败标 `ERROR` 级 + 错误信息：`langfuse` 的 `statusMessage` / `langfuse_otel` 的 `langfuse.observation.status_message`） |
| 不追踪 | 鉴权失败、配额拒绝等未走到记账点的请求（不产生 trace）；`background:true` 的 Responses（HTTP 响应提前返回、生成发生在后台，中间件返回后收集器事实被丢弃）；decisions/systemone 自定义入口 |
| 传输 | 异步、尽力而为；采集解析、队列满、投递失败只记 warn 与计数，绝不阻塞或改变数据面响应 |

**trace id 与请求 id**。网关生成 16 随机字节（32 位 hex）的请求 id，写入响应头
`X-AIGate-Request-Id`；未指定客户端 trace id 时 Langfuse 的 trace id 就是该请求 id，可直接与
[请求日志](request-log.zh-CN.md)的行 `id` 对账。客户端可用 `X-Langfuse-Trace-Id`
（取值须匹配 `^[a-zA-Z0-9_-]{1,64}$`，否则忽略）与 `X-Langfuse-Session-Id`（截断到 200 字节）
把跨系统、多轮请求关联到同一 trace / session。**风险提示**：客户端一旦指定 trace id，trace id
就**不再等于**请求 id；短 id 或重复 id 会把多条不同请求合并进 Langfuse 的同一条 trace。
网关请求 id 始终保留在事件 `metadata` 的 `request_id` 字段，需要按请求对账请用该字段。

## 核心配置

| Flag | 环境变量 | 默认值 | 说明 |
|------|----------|--------|------|
| `-callback` | `AIGATE_CALLBACK` | `none` | 日志回调实现：`none`（默认，关闭）、`langfuse` 或 `langfuse_otel`；未知名字在启动阶段拒绝。 |
| `-callback-config` | `AIGATE_CALLBACK_CONFIG` | （空） | 内联 JSON 对象，原样交给回调插件；非空时必须是合法 JSON 对象。 |
| `-callback-config-file` | `AIGATE_CALLBACK_CONFIG_FILE` | （空） | JSON 配置文件路径，优先于 `-callback-config`；**Langfuse 凭据请放这里**。 |

优先级为 flag > 环境变量 > 默认值，且配置文件优先于内联配置。核心只校验**结构**：实现名非空、
非空的内联配置必须是 JSON 对象、文件路径非空；对象内容归实现所有。内置实现为 `none`（空实现）、
`langfuse` 与 `langfuse_otel`。

**即使 `-callback=none`，仍会读取 `-callback-config[-file]`**（与 requestlog 一致）：文件
优先于内联，两者都为空时按 `{}` 处理；读取到的内容必须是合法 JSON 对象，否则启动失败。因此
`-callback=none` 时指向一个不存在的文件或一份非法 JSON，**依然会拒绝启动**。

## Langfuse 实现配置

两个 Langfuse 实现共用同一份配置解析：配置是一个 JSON 对象，`{}`（或空值）表示「用实现
默认值」；`DisallowUnknownFields`，拼错的键是启动错误，不做静默归一。

```json
{
  "host": "https://cloud.langfuse.com",
  "public_key": "pk-lf-...",
  "secret_key": "sk-lf-...",
  "environment": "production",
  "log_content": true,
  "timeout": "5s"
}
```

| 键 | 必填 | 默认值 | 说明 |
|----|------|--------|------|
| `host` | 否 | `https://cloud.langfuse.com` | Langfuse base URL（不带 `/api/public`），尾部斜杠会被去掉；仅 `http` / `https`，不得带凭据；自建实例填自己的地址。 |
| `public_key` | 是 | — | Langfuse 项目 public key。 |
| `secret_key` | 是 | — | Langfuse 项目 secret key。 |
| `environment` | 否 | `""` | 写入 trace 的 `environment` 字段，用于区分环境。 |
| `log_content` | 否 | `true` | 是否外发正文；`false` 时 `input` / `output` 一律替换为 `redacted-by-aigate`。 |
| `timeout` | 否 | `5s` | HTTP 投递超时，用 `time.ParseDuration` 解析，须为正数。 |

**默认外发 prompt/补全全文，属敏感行为**：会把用户数据与模型响应推到第三方 Langfuse 实例。
不需要内容时用 `log_content=false`；脱敏只作用于上报内容，`modelParameters` 仍从原始请求体
提取。凭据是密钥类信息，推荐放进 `-callback-config-file` 指向的文件（权限 0600），
**不要用内联 `-callback-config`**——它会出现在进程命令行。启动日志只带实现名，不打印配置。

## Langfuse 侧准备

1. 在 Langfuse（Cloud 或自建）创建项目，取得 `public_key` / `secret_key`；两者缺一即拒绝启动。
2. 自建实例把 `host` 设为自己的 base URL，后缀由实现名决定：`langfuse` →
   `/api/public/ingestion`，`langfuse_otel` → `/api/public/otel/v1/traces`；该地址来自运维
   配置而非请求输入，出站使用独立 `http.Client`（受 `timeout` 约束），不经过 SSRF 拨号器。
3. 需要区分环境时设 `environment`；需要把多轮请求聚合时由客户端传 `X-Langfuse-Session-Id`。
4. 凭据文件示例（权限 0600），自建实例内容如下：

```json
{
  "host": "https://langfuse.internal",
  "public_key": "pk-lf-...",
  "secret_key": "sk-lf-...",
  "environment": "production",
  "log_content": true,
  "timeout": "5s"
}
```

```bash
chmod 600 /etc/aigate/callback.json
aigate -callback=langfuse -callback-config-file=/etc/aigate/callback.json
# systemd：EnvironmentFile=/etc/aigate/callback.env
#   AIGATE_CALLBACK=langfuse
#   AIGATE_CALLBACK_CONFIG_FILE=/etc/aigate/callback.json
# Docker：docker run -e AIGATE_CALLBACK=langfuse \
#   -e AIGATE_CALLBACK_CONFIG_FILE=/etc/aigate/callback.json \
#   -v /etc/aigate/callback.json:/etc/aigate/callback.json:ro ...
```

网关启动时只做本地配置校验（必填 key、host 形态、timeout、未知字段），**不向 Langfuse 发起探测**；
凭据是否有效要到第一批事件投递时才会以 warn 日志暴露（网络错误或非 2xx 丢弃本批、不重试）。

## 数据映射

`langfuse` 实现下每条事件映射为两个摄取事件，body 用 Langfuse 摄取 API 的 camelCase 字段；
`langfuse_otel` 每请求一个根 generation span，见「Langfuse v4（OTLP）」。

### trace-create

| 字段 | 取值 |
|------|------|
| `id` | 事件 trace id（默认 = 网关请求 id，可被 `X-Langfuse-Trace-Id` 覆盖） |
| `name` | `aigate-chat` / `aigate-messages` / `aigate-responses` |
| `timestamp` | 请求开始时刻（RFC3339Nano UTC） |
| `input` / `output` | 请求体 / 重建后的响应体；`log_content=false` 时为 `redacted-by-aigate` |
| `userId` | 请求体 `user`，Anthropic 入口取 `metadata.user_id`；都没有则用网关用户 ID |
| `sessionId` | `X-Langfuse-Session-Id`（空则省略） |
| `tags` | `["aigate"]` |
| `environment` | 配置值（空则省略） |
| `metadata` | `request_id`、`api_key_id`、`user_id`、`group_id`、`path`、`status_code`、`billing_status_code`、`latency_ms`、`stream`、`attempts`、`truncated`、`model_requested`、`provider`（仅 ID 类字段、`billing_status_code` 及 `model_requested` / `provider` 零值/空值省略；`path`、`status_code`、`latency_ms`、`stream`、`attempts`、`truncated` 恒定上报） |

### generation-create

| 字段 | 取值 |
|------|------|
| `id` | 随机 32 位 hex |
| `traceId` | 同 trace id |
| `name` | 同 trace name |
| `model` | `ModelResolved`，缺省回退请求体解析出的 `model` |
| `startTime` / `endTime` / `completionStartTime` | 请求开始 / 请求结束 / 响应首字节时刻 |
| `input` / `output` | 同 trace |
| `usageDetails` | `input`（已扣除 `cache_read_input_tokens`）、`output`、`total`、`cache_read_input_tokens`、`cache_creation_input_tokens`（缓存键有值才写）；**usage 与计费同源**，取自同一记账点 |
| `modelParameters` | 请求体中标量参数白名单（`temperature`、`top_p`、`max_tokens`、`stream` 等）原样透传；`stop` / `stop_sequences` 的字符串数组也透传 |
| `level` / `statusMessage` | 状态码 >= 400 或带错误文案时为 `ERROR` / 错误信息；成功省略；`log_content=false` 时错误文案为 `redacted-by-aigate` |
| `metadata` | 与 trace 相同 |

**模型名口径。** `model`（`ModelResolved`）是实际服务请求的**上游** `model_id`——与计费和 Langfuse
共用的记账口径；未解析出上游时回退到 `model_requested`。`metadata.model_requested` 是请求体里
解析出的**下游服务模型名**（与数据面响应体回显一致）。两者刻意不同：回调报上游名，面向客户端的
响应报下游名。

`metadata.attempts` 是**模型级尝试次数（fallback 循环轮次）**，由三个 fallback 循环在每次
上游尝试开始时累计，**不是物理请求数**：L1 重试（连接失败、`429`、`5xx`、`529` 的自动重试）
发生在同一次尝试内部，对回调不可见。仅走到记账点但没经过尝试计数的路径按 1 次计。

## Langfuse v4（OTLP）

`-callback=langfuse_otel` 使用 **OTLP/HTTP JSON**：`POST {host}/api/public/otel/v1/traces`，
Basic auth（`public_key` / `secret_key`）、`Content-Type: application/json`，并带请求头
`x-langfuse-ingestion-version: 4`。配置键与 `langfuse` 完全相同（`host`、`public_key`、
`secret_key`、`environment`、`log_content`、`timeout`），端点由实现名决定，**凭据文件同一份
即可**；它不会向 `/api/public/ingestion` 发任何请求。

每次推理请求映射为**一个根 generation span**（不再拆成 `trace-create` + `generation-create`）：
`kind=1`（INTERNAL）、`spanId` 为随机 16 位 hex、起止时间为请求开始/结束的 Unix 纳秒十进制串；
失败时 `status.code=2`（ERROR）并带错误信息。整批 span 装进一个 `resourceSpans`
（`service.name=aigate`，scope `aigate.callback`）一次 POST；投递失败同样只告警、不重试。

主要属性名（OTLP 的 `stringValue` / `intValue`）：

| 属性 | 取值 |
|------|------|
| `langfuse.observation.type` | 固定 `generation` |
| `langfuse.observation.input` / `langfuse.observation.output` | 请求体 / 重建后的响应体的 JSON 字符串；`log_content=false` 时为裸标记串 `redacted-by-aigate` |
| `langfuse.observation.model.name` | 同旧实现 `model` 口径：`ModelResolved`，回退请求体解析出的 `model` |
| `langfuse.observation.model.parameters` | 同旧实现 `modelParameters` 口径的标量参数白名单（及字符串数组），JSON 字符串 |
| `langfuse.observation.usage_details` | 同旧实现 `usageDetails` 口径的 JSON 字符串：`input`（扣除 `cache_read_input_tokens`）、`output`、`total`，缓存键有值才写 |
| `langfuse.observation.level` / `langfuse.observation.status_message` | 状态码 >= 400 或带错误文案时为 `ERROR` / 错误信息；成功省略；错误文案为空时回退 `http.StatusText(status_code)`，仍为空则 `request failed`；`log_content=false` 时错误文案为 `redacted-by-aigate`（`status.code=2` 同带该文案） |
| `langfuse.observation.completion_start_time` | 响应首字节时刻（RFC3339Nano UTC），有值才发 |
| `langfuse.trace.name` / `langfuse.trace.tags` | `aigate-chat` / `aigate-messages` / `aigate-responses`；`["aigate"]`（JSON 字符串） |
| `langfuse.environment` | 配置值（空则省略） |
| `user.id` / `session.id` | 同旧实现 `userId` / `sessionId` 口径：请求体 `user` / Anthropic `metadata.user_id`，否则网关用户 ID；`X-Langfuse-Session-Id`；空值省略 |
| `gen_ai.usage.input_tokens` / `gen_ai.usage.output_tokens` | 有 usage 时与 `langfuse.observation.usage_details` 的 `input` / `output` 同值（整数）；无 usage 时这三个 usage 属性都不发 |
| `langfuse.observation.metadata` | 字段与省略规则同上文 `metadata` 行（含网关 `request_id`）的 JSON 字符串 |

**traceId 归一**：OTLP 要求 32 位 hex 的 `traceId`。默认取网关请求 id（本身即 32 hex）；
客户端自定义 `X-Langfuse-Trace-Id` 且不是 32 位 hex 时，经 **sha256 派生**（取前 16 字节的
hex）作为 `traceId`，此时 `traceId` 既不等于客户端传入值，也不等于网关请求 id。网关
`request_id` 始终在 `langfuse.observation.metadata` 里，按请求对账请用该字段；`session.id`
仍取 `X-Langfuse-Session-Id`。

凭据文件与启用命令示例（占位值，权限 0600），与上面的片段同风格：

```json
{
  "host": "http://localhost:3000",
  "public_key": "pk-lf-...",
  "secret_key": "sk-lf-...",
  "environment": "production",
  "log_content": true,
  "timeout": "5s"
}
```

```bash
chmod 600 /etc/aigate/callback.json
aigate -callback=langfuse_otel -callback-config-file=/etc/aigate/callback.json
# systemd：EnvironmentFile=/etc/aigate/callback.env
#   AIGATE_CALLBACK=langfuse_otel
#   AIGATE_CALLBACK_CONFIG_FILE=/etc/aigate/callback.json
# Docker：docker run -e AIGATE_CALLBACK=langfuse_otel \
#   -e AIGATE_CALLBACK_CONFIG_FILE=/etc/aigate/callback.json \
#   -v /etc/aigate/callback.json:/etc/aigate/callback.json:ro ...
```

## 限制与风险

- **内容默认外发**：`log_content=true`（默认）把 prompt/补全全文推给 Langfuse；`log_content=false`
  时 `input` / `output` 均为 `redacted-by-aigate`，错误文案同样脱敏为 `redacted-by-aigate`
  （`langfuse` 写在 `statusMessage`，`langfuse_otel` 写在 `langfuse.observation.status_message`）；
  模型参数与 metadata 仍按原样上报。凭据放 `-callback-config-file`（0600）。
- **脱敏边界明确**：`log_content=false` 时 `user.id`（请求体 `user` / Anthropic
  `metadata.user_id`）、`session.id`（`X-Langfuse-Session-Id` 头）与 `model.parameters`
  （`langfuse.observation.model.parameters`）里的 `stop` / `stop_sequences` 仍按原样上报；
  这些值都由客户端可控，`user.id` / `session.id` 各截断到 200 字节。
- **半截流也标 ERROR**：客户端可见状态码为 200 但记账点为 4xx/5xx（已输出部分 SSE 后上游中断）
  的请求也标 `ERROR`，`metadata.billing_status_code` 记录记账状态，`metadata.status_code` 仍是
  客户端可见状态。
- **尽力而为、会丢数据**：有界队列容量 **256**，满即丢弃（`Submit` 侧计数到 `callback_dropped`）；
  投递失败只告警、**不重试**；`langfuse` 实现还会把 2xx（含 207）响应体的 `errors` 聚合成
  一条 warn（`langfuse_otel` 不解析响应体），本批不重试。
- **正文两侧各 1 MiB 截断**：请求体前缀与响应累积各上限 1 MiB（与 `httpx.MaxBodyBytes` 一致），
  超限置 `metadata.truncated`；单批按 `len(Input)+len(Output)` 累计的**字节预算 8 MiB**
  （按原始正文累计，非序列化后大小），超预算先刷写已有批次，单条超预算事件独占一批，
  不拆分。单批最多 32 条事件、最长 2s 刷写一次。
  **8 MiB 只是单批 POST 预算，不限制排队内存**：队列 256 槽 × 两侧各 1 MiB，最坏约
  **512 MiB 正文排队**。
- **`attempts` 不是物理请求数**：见上文，L1 重试不可见。
- **停机共用 10s 预算**：`srv.Shutdown` → requestlog `writer.Stop` → `callbackDispatcher.Stop` →
  其余队列 Stop 共用同一 10s；预算耗尽时队列中**未排空事件会丢失**，并打一条 warn。
  `callback_dropped` **只统计 `Submit` 侧丢弃**，不含停机未排空与投递失败丢弃的事件。
- **trace id 覆盖风险**：客户端指定 `X-Langfuse-Trace-Id` 后 trace id 不等于请求 id，
  短/重复 id 会把多条请求合并进同一 trace；网关请求 id 仍在 metadata 的 `request_id`
  （`langfuse` 的 `metadata` / `langfuse_otel` 的 `langfuse.observation.metadata`）。
- **`background:true` 的 Responses 不追踪**，decisions/systemone 入口不采集；鉴权失败与
  配额拒绝也不产生 trace。
- **两个 Langfuse 实现下未知配置键都是启动错误**（`DisallowUnknownFields`），未知实现名
  同样是启动错误；`timeout` 由 `time.ParseDuration` 解析，非法、为 `0` 或为负都拒绝启动
  （默认 `5s`）。即使 `-callback=none` 仍读取 `-callback-config[-file]`，文件缺失或
  非法 JSON 会拒绝启动。
- **不发送凭据**：不上报 API key 明文、请求头或客户端凭据，身份只发数值 ID 与终端用户标识
  （`langfuse` 的 `userId` / `langfuse_otel` 的 `user.id`）。
- **不新增 HTTP 路由、无数据库 schema 变更**；核心 `sql/init.sql` 未改动，不需要 MySQL 迁移。
- **旧 `langfuse` 实现与自建 v4 `events_only` 部署不兼容**：该部署只接受 score，
  `/api/public/ingestion` 返回 207 且每条事件 400，trace/generation 全被拒；这类实例必须选
  `langfuse_otel`，见「Langfuse v4（OTLP）」。
- **OTLP 路由请求体上限**：`/api/public/otel/v1/traces` 注册为 `bodyParser: false`，由
  `LANGFUSE_OTEL_INGESTION_MAX_BODY_BYTES` 控制，默认 **512 MiB**（可配置调小），超过
  **16 MiB** 仅告警；4.5 MB 的 `bodyParser.sizeLimit` 属于旧 `/api/public/ingestion` 路由。
  Dispatcher 单批 **8 MiB** 字节预算按原始正文累计（非序列化后大小）；v1 不改常量。
- **`log_content=false` 且正文为空时仍发裸标记串**：`input` / `output` 属性仍写
  `redacted-by-aigate`（不带 JSON 引号），与旧 `langfuse` 实现一致；
  `langfuse.observation.model.parameters` 仍从原始请求体提取。

## 相关文档

- [部署与配置表](deploy.zh-CN.md)
- [请求日志插件](request-log.zh-CN.md)
- [API.zh-CN.md](API.zh-CN.md)、[openapi.yaml](openapi.yaml)
- [log-callback.md](log-callback.md)（英文镜像）
