<p align="center">
  <img src="assets/logo.svg" alt="Tencent Cloud AIGate" width="360">
</p>

<h1 align="center">一个二进制，路由、管控、记账每一次模型调用。</h1>

<p align="center">
  <a href="README.md">English</a> | <a href="README.zh-CN.md">简体中文</a>
</p>

<p align="center">
  <a href="https://github.com/TencentCloud/aigate/actions/workflows/ci.yml"><img src="https://github.com/TencentCloud/aigate/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="License: Apache-2.0"></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/Go-1.27%2B-00ADD8.svg" alt="Go 1.27+"></a>
  <a href="CHANGELOG.md"><img src="https://img.shields.io/badge/version-v0.1.0-informational.svg" alt="v0.1.0"></a>
</p>

**腾讯云 AIGate 是自托管、单二进制的 LLM 网关。** 它把 OpenAI 与 Anthropic
统一到一个入口，并把企业真正需要的能力——服务模型路由、四级 token 配额、
用量记账、签名 Webhook、SSRF 加固——做成默认行为，而不是附加项。

- **保留你的 SDK，也保留你的上游。** 客户端可用 OpenAI 或 Anthropic 协议，
  上游同样两种皆可；协议不一致时网关转换，一致时原生直通。
- **不用平台团队也能管控。** 模型绑定、配额、用量记账、密钥生命周期和事件
  Webhook、MCP 服务器注册与密钥级工具授权全部内置；不需要维护代理集群或边车。
- **像 CLI 一样运行，而不是像平台。** 单个静态二进制或非 root 容器；笔记本用
  SQLite，生产用 MySQL。

## 快速开始

Docker 最快：

```bash
docker run --rm -p 8080:8080 \
  -e AIGATE_INIT_ADMIN_TOKEN=dev-admin-token \
  -v aigate-data:/data \
  ghcr.io/tencentcloud/aigate:0.1.0
```

想看完整闭环——建模型、建用户、发 Key，并通过本地 mock 上游完成一次对话，
不需要任何外部 API Key：

```bash
./demo/quickstart.sh
```

或者从源码启动：

```bash
make run
```

启动后浏览器打开 <http://localhost:8080/ui/>，用 `-init-admin-token` 的值登录即可管理模型、
凭据、密钥与用量。

完整配置、MySQL、凭据加密和容器说明见
[docs/deploy.zh-CN.md](docs/deploy.zh-CN.md)。

`aigatectl` 管控命令行工具见 [docs/CLI.zh-CN.md](docs/CLI.zh-CN.md)。

## 为什么用 AIGate

- **为模型访问而做，不是通用 API 网关。** 路由、配额、凭据、用量和 Webhook
  都是一等概念，不是插件链上的补丁。一等概念不变，但**能力可替换实现**：请求日志
  以同一个接口提供 `none` / `sqlite` / `es` 三种实现（见
  [docs/request-log.zh-CN.md](docs/request-log.zh-CN.md)）。
- **从生产里抽出来。** AIGate 是
  [ClawPro](https://cloud.tencent.com/document/product/213/129156) 的模型接入层，
  行为对应已经跑过生产的请求模式和失败模式。
- **刻意保持简单。** 管控后台内嵌在同一个二进制里，没有独立前端服务、没有
  sidecar、没有代理集群；一个静态二进制，SQLite 或 MySQL。

## 什么情况下不该用 AIGate

- 需要面向最终用户的门户或 Web 管理后台——AIGate 坚持 API-only。
- 需要模型市场、转售或客户计费产品。
- 需要 Agent 编排或工作流引擎——这些属于相邻层；MCP 接入由网关提供。
- 需要 Python 原生插件生态，且不想运行 Go 服务。

## 与其它方案的关系

| | AIGate | LiteLLM | One API | Kong / Envoy AI Gateway |
|---|---|---|---|---|
| 形态 | 单个 Go 二进制 / 容器 | Python 代理 + SDK | Go 服务 + Web UI | 通用网关 + 插件 |
| 协议面 | OpenAI + Anthropic，入站与上游 | 广泛的厂商适配 | OpenAI 兼容 | 取决于插件 |
| 配额 | 四级内置 | 预算 / 限流 | 用户 / 渠道配额 | 插件或配置 |
| BYOK | 按 Key 绑定，加密落库 | 厂商 Key | 渠道 Key | 插件 |
| UI | 内置 `/ui/` 管理台 | 管理 UI | Web UI | 独立 |
| 适合 | 想自带治理、但不想养平台的团队 | Python 技术栈 | 多渠道 Key 分发 | 已有网关栈 |

> 方向性对比，选型前请以各项目最新文档为准。AIGate 刻意做得更少：它是网关，
> 不是平台。

<p align="center">
  <img src="assets/architecture.svg" alt="客户端以 sk- 密钥发送 OpenAI 或 Anthropic 格式请求；网关负责鉴权、模型路由、配额、用量记账、Webhook 事件与 SSRF 防护出站；上游为 OpenAI 兼容端点或 Anthropic Messages API" width="100%">
</p>

## 来历

AIGate 由 [ClawPro](https://cloud.tencent.com/document/product/213/129156)
孵化——腾讯云企业 AI 智能体管控平台。为整个组织做可控的模型接入，塑造了这个
网关：多租户配额、按 Key 的模型绑定、完整用量记账和出站安全加固都是默认能力，
不是附加项。完整故事见 [docs/why-aigate.zh-CN.md](docs/why-aigate.zh-CN.md)。

## 从这里开始

- [为什么做 AIGate](docs/why-aigate.zh-CN.md)
- [API 参考](docs/API.zh-CN.md)
- [部署](docs/deploy.zh-CN.md)
- [MCP 网关](docs/mcp.zh-CN.md)
- [路线图](docs/ROADMAP.zh-CN.md)
- [贡献指南](CONTRIBUTING.md)
- [安全策略](SECURITY.md)

## 特性

- **管控后台（Web UI）** —— 同一个二进制内嵌 React 单页应用，挂在 `/ui/`；覆盖模型、
  凭据、密钥、用户、分组、用量、设置、Webhook 与导入，中英双语，单页切换语言即时生效。
- **双协议数据面** —— `POST /v1/chat/completions`、`POST /v1/messages`
  （Anthropic Messages 入站）与 `GET /v1/models`，以 `sk-` 密钥鉴权；密钥只存哈希、
  不落明文。
- **Anthropic 入站与直通保真** —— 鉴权接受 `x-api-key`（优先）或
  `Authorization: Bearer`；`anthropic-messages` 上游收到原生请求（`cache_control`
  等 Anthropic 专有字段不丢失），OpenAI 兼容上游则完成请求/响应/SSE 的双向转换。
- **双上游适配** —— 同一条请求链路可到达 OpenAI 兼容端点或 Anthropic Messages
  端点。
- **下游服务模型与 1:N 路由** —— 客户端调用稳定的下游服务模型名；其路由策略
  （`decision`）从作用域化、有优先级的关联边里选出候选上游，并在该候选集内回退。
  上游模型名强制替换、`max_tokens` 上限强制，以及可选的请求头透传保持不变。
- **配额与用量记账** —— 四级 token 配额（全局 → 模型 → 用户 → 密钥），超限返回
  `429`/`Retry-After`；全局配额支持组级规则覆盖；请求级明细 + 日聚合（含 cache
  read/write token），异步写入，不阻塞转发；支持 CSV/JSON 用量导出与单密钥趋势。
- **凭据托管** —— 上游凭据与模型分离管理，由 `credential_id` 引用；读取时掩码，
  配置主密钥后以 AES-256-GCM 加密落库。
- **存量导入** —— `POST /admin/import` 一次导入存量分组、用户、凭据、上游模型、
  下游服务模型、路由边与密钥，幂等且支持干跑。
- **连通性测试** —— `POST /admin/provider-models/{id}/connectivity` 以最小请求探测
  上游，返回结构化的错误分类。
- **用户自助密钥** —— 用户在 `/api/user/keys` 下自行签发与 rotate 密钥，受每用户
  数量上限与「由既有密钥推导出的模型范围」约束；另提供单密钥用量趋势接口。
- **密钥生命周期** —— 密钥可选有效期（`expires_at`，RFC 3339；显式 `null` 清除），
  `expired_at` 记录首次过期拒绝：过期密钥按「无效凭据」拒绝并发出一次 `key.expired`
  （同一有效期内不重复）；删除上游模型时若仍有下游服务模型的关联边引用它则拒绝。
- **webhook 事件出口** —— `request.completed`、`quota.exceeded`、`key.disabled`、
  `key.expired` 异步投递，带 HMAC-SHA256 签名与失败重投，投递记录可查（超过
  `-webhook-delivery-retention-days` 的记录会被自动清理，默认 7 天）。
- **管理面 API** —— `/admin/*` 下提供模型、凭据、密钥、用户、分组、设置、webhook、
  导入与用量查询；仅 Bearer 鉴权，界面在 `/ui/` 管理台。
- **MCP 网关** —— 可选开启（`-mcp-enabled`，默认关闭）：把上游 MCP 服务器聚合成
  `/mcp` 与 `/mcp/{name}` 端点，以 `sk-` 密钥鉴权，按密钥授权服务器与工具，工具名带
  服务器前缀，调用写入 `mcp_tool_calls` 审计表（不记正文与凭据明文）；支持 Streamable
  HTTP 与旧版 SSE，管理面 `/admin/mcp/servers` 与 WebUI 页维护注册表，见
  [docs/mcp.zh-CN.md](docs/mcp.zh-CN.md)。
- **加固的出站链路** —— 所有上游请求（以及每次 webhook 投递）都经过 SSRF 防护：
  URL 校验、拨号时二次解析、重定向校验。
- **单二进制与容器** —— 静态编译；多阶段 `Dockerfile` 以非 root 用户运行并带健康检查。

## 从源码启动（SQLite）

需要 Go 1.27+。

```bash
make run
```

`make run` 会构建 `bin/aigate`，并基于本地 SQLite 文件启动。等价的显式命令为：

```bash
go run ./cmd/aigate -db-type sqlite -db-dsn aigate.db -init-admin-token dev-admin-token
```

指定 `-init-admin-token` 时，首次启动会用该 token 创建管理员；之后再启动是幂等的
（管理员已存在时该 flag 被忽略并记一条日志）。不指定该 flag 时，网关会自动生成
管理员 token 并在 stdout 打印一次（仅此一次）。

`-master-key` / `AIGATE_MASTER_KEY` 是**可选**的。未配置时，凭据密钥（`credentials.secrets_json`）
与 webhook 密钥以明文存储，网关会在启动时输出安全告警；配置后即加密落库（见
[docs/deploy.zh-CN.md](docs/deploy.zh-CN.md)）。

### 最小闭环示例

下面用到的 `1`（凭据）、`2`（上游模型）、`3`（服务模型）、`4`（关联边）、`5`（用户）是该流程在
全新数据库上创建的 ID，请按你自己调用返回的 ID 替换。

```bash
ADMIN=dev-admin-token
BASE=http://127.0.0.1:8080

# 1) 上游密钥存放在凭据里；上游模型行本身不保存密钥。
curl -sS "$BASE/admin/credentials" \
  -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"name": "zhipu",
       "secrets": [{"key": "Authorization", "value": "Bearer <上游密钥>"}]}'

# 2) 注册引用该凭据的上游模型。model_type 决定适配器：
#    - openai-completions：url 为 OpenAI 兼容基地址；网关仅在其后拼接 /chat/completions
#      （如 OpenAI 为 .../v1，智谱为 .../api/paas/v4）
#    - anthropic-messages：url 为 host（网关拼接 /v1/messages）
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

# 3) 创建下游服务模型（客户端发送的公开名），再把上游挂成它的关联边。
#    只有一条候选时 decision 策略直接短路选它（decision_model_id 仍是必填配置项）。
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

# 4) 创建数据面密钥的所属用户，并签发绑定下游服务模型的密钥
#    （sk- 明文只返回这一次）。
curl -sS "$BASE/admin/users" \
  -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"username": "demo"}'

curl -sS "$BASE/admin/keys" \
  -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"name": "demo-key", "user_id": 5,
       "bindings": [{"service_model_id": 3}]}'

# 5) 用 sk- 密钥经网关转发请求，指名下游服务模型。同一 token 也可用
#    x-api-key 走 Anthropic 兼容入站。
curl -sS "$BASE/v1/chat/completions" \
  -H "Authorization: Bearer sk-..." -H 'Content-Type: application/json' \
  -d '{"model": "glm-5.1", "messages": [{"role": "user", "content": "hello"}]}'

curl -sS "$BASE/v1/messages" \
  -H "x-api-key: sk-..." -H 'Content-Type: application/json' \
  -d '{"model": "glm-5.1", "max_tokens": 64,
       "messages": [{"role": "user", "content": "hello"}]}'
```

请求体的 `model` 必须是**下游服务模型**名，按归一化 `name_key` 匹配（大小写不敏感，
`/` 与 `:` 视为 `-`）。没有 `provider/model_id` 前缀匹配，也没有 primary 回退：不带
`model` 即 `400 model is required`。响应体回显下游名（`glm-5.1`），实际服务请求的上游
`model_id` 经 `X-AIGate-Routed-Model` 告知（fallback 生效时 `X-AIGate-Fallback-Model`）。
请求体加入 `"stream": true` 即走 SSE。`GET /v1/models` 列出该密钥已启用的下游模型，
`GET /healthz` 是免鉴权的存活探针。

## 生产部署（MySQL）

SQLite 仅用于本地（单写、无法多副本部署）。生产使用 MySQL：建库、导入
`sql/init.sql`，再把 `-db-dsn` 指向该库。完整步骤、配置项全表、凭据加密操作手册、
Docker 说明与上游 SSRF 策略见 [docs/deploy.zh-CN.md](docs/deploy.zh-CN.md)。

## 配置简表

每项配置都同时提供 flag 与 `AIGATE_*` 环境变量；优先级为 flag > 环境变量 > 默认值。

| Flag | 环境变量 | 默认值 | 说明 |
|------|----------|--------|------|
| `-addr` | `AIGATE_ADDR` | `:8080` | 监听地址 |
| `-db-type` | `AIGATE_DB_TYPE` | `sqlite` | `sqlite` 或 `mysql` |
| `-db-dsn` | `AIGATE_DB_DSN` | `aigate.db` | SQLite 文件路径或 MySQL DSN |
| `-timezone` | `AIGATE_TIMEZONE` | `Asia/Shanghai` | 配额窗口与日聚合使用的 IANA 时区 |
| `-usage-buffer` | `AIGATE_USAGE_BUFFER` | `256` | 用量异步写入队列容量（须 >= 1） |
| `-webhook-buffer` | `AIGATE_WEBHOOK_BUFFER` | `256` | webhook 事件投递队列容量（须 >= 1） |
| `-webhook-delivery-retention-days` | `AIGATE_WEBHOOK_DELIVERY_RETENTION_DAYS` | `7` | `webhook_deliveries` 记录保留天数（`0` = 永久保留；须 >= 0） |
| `-allow-response-storage` | `AIGATE_ALLOW_RESPONSE_STORAGE` | `true` | Responses 站点级存储开关；`false` 时 `store`/`previous_response_id`/`conversation`/`background` 一律 400 |
| `-response-retention-days` | `AIGATE_RESPONSE_RETENTION_DAYS` | `7` | `response_states` 记录保留天数（`0` = 永久保留；须 0–36500） |
| `-response-background-timeout` | `AIGATE_RESPONSE_BACKGROUND_TIMEOUT` | `30m` | `background:true` 任务超时（超时或重启遗留置 `failed`；须为正数） |
| `-max-request-body-mb` | `AIGATE_MAX_REQUEST_BODY_MB` | `200` | 数据面请求体上限（MiB，1–1024） |
| `-quota-exceeded-status` | `AIGATE_QUOTA_EXCEEDED_STATUS` | `429` | 配额超限状态码（`429` 或 `403`） |
| `-init-admin-token` | `AIGATE_INIT_ADMIN_TOKEN` | （空） | 初始管理员 token；为空时自动生成并打印一次 |
| `-allow-private-upstreams` | `AIGATE_ALLOW_PRIVATE_UPSTREAMS` | `true` | 放行私网/回环上游（默认；置 `false` 收紧为 SSRF 严格模式） |
| `-master-key` | `AIGATE_MASTER_KEY` | （空） | AES-256-GCM 主密钥（64 hex 或 base64 的 32 字节）；空 = 明文 + 告警 |
| `-migrate-encrypt` | — | `false` | 一次性开关：加密存量明文密钥行后退出（需主密钥） |
| `-request-log` | `AIGATE_REQUEST_LOG` | `none` | 请求日志实现：`none`（默认，关闭）、`sqlite` 或 `es` |
| `-request-log-config` | `AIGATE_REQUEST_LOG_CONFIG` | （空） | 内联 JSON 配置，原样交给请求日志插件 |
| `-request-log-config-file` | `AIGATE_REQUEST_LOG_CONFIG_FILE` | （空） | JSON 配置文件路径（优先）；ES 凭据放这里，避免出现在命令行 |
| `-callback` | `AIGATE_CALLBACK` | `none` | 日志回调实现：`none`（默认，关闭）、`langfuse` 或 `langfuse_otel`；未知名字在启动阶段拒绝。 |
| `-callback-config` | `AIGATE_CALLBACK_CONFIG` | （空） | 内联 JSON 对象，原样交给回调插件；非空时必须是合法 JSON 对象。 |
| `-callback-config-file` | `AIGATE_CALLBACK_CONFIG_FILE` | （空） | JSON 配置文件路径，优先于 `-callback-config`；**Langfuse 凭据请放这里**。 |

非法配置会在启动阶段被直接拒绝，而不是静默兜底。`-version` 打印版本号、commit、
构建时间与 Go 版本后退出；同样的数据在运行时由 `GET /version` 提供。权威配置表见
[docs/deploy.zh-CN.md](docs/deploy.zh-CN.md)。

## 文档索引

| 内容 | 位置 |
|------|------|
| 背景与设计理念 | [docs/why-aigate.zh-CN.md](docs/why-aigate.zh-CN.md) |
| API 参考 —— 端点、请求体与示例 | [docs/API.zh-CN.md](docs/API.zh-CN.md) |
| 部署、配置、加密与 Docker | [docs/deploy.zh-CN.md](docs/deploy.zh-CN.md) |
| OpenAPI 3.0 文档 | [docs/openapi.yaml](docs/openapi.yaml) |
| 变更日志 | [CHANGELOG.md](CHANGELOG.md) |

## 参与贡献

欢迎在仓库提 Issue 或 Pull Request。

## License

Apache-2.0 —— 见 [LICENSE](LICENSE) 和 [NOTICE](NOTICE)。
