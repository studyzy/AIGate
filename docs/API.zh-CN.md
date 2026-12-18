# API 参考

[English](API.md) | [简体中文](API.zh-CN.md)

Tencent Cloud AIGate 是自托管的 LLM API 网关。对外提供五个层面——数据面、管理面、用户面、MCP 面，以及一个免鉴权的健康检查；同一个二进制内还内置了 `/ui/` 管理控制台。

下文所有示例使用基础地址 `http://127.0.0.1:8080`。

## 1. 概览

### 层面与认证方式

| 层面 | 路径前缀 | 认证方式 | 凭据 |
|------|----------|----------|------|
| 数据面 | `/v1/*` | `Authorization: Bearer <token>`；`/v1/messages` 另接受 `x-api-key` | 数据面密钥（`sk-…`） |
| 管理面 | `/admin/*` | `Authorization: Bearer <token>` | `role=admin` 用户的访问 token（`gk-…`） |
| 用户面 | `/api/user/*` | `Authorization: Bearer <token>` | 任意启用用户的访问 token（`gk-…`） |
| MCP 面 | `/mcp/*` | `x-api-key`（优先）或 `Authorization: Bearer <token>` | 数据面密钥（`sk-…`） |
| 健康检查 | `/healthz` | 无 | — |
| 构建信息 | `/version` | 无 | — |

`Authorization` 头的值必须以 `Bearer ` 开头（管理面对 scheme 大小写不敏感；数据面要求精确的 `Bearer ` 前缀）。token 两端的空白会被去除。不接受来自查询串或其他头的 token。`/v1/messages` 与 MCP 面上若同时携带 `x-api-key` 与 `Authorization`，以 `x-api-key` 为准。

用户面上，`user` 角色 token 被强制作用于本人数据；`admin` 角色 token 可用 `?user_id=` 指定其他用户。

### 错误响应格式

各平面的所有错误响应形状一致，`code` 等于 HTTP 状态码：

```json
{
  "error": {
    "message": "invalid API key",
    "type": "error",
    "code": 401
  }
}
```

唯一例外是数据面的 `/v1/messages`，它使用 Anthropic 错误信封（见该端点）。

错误体可选的还会在必填三键之外带补充键：配额拒绝额外给出 `unit`（`token` 或 `cost`），
金额口径再给出 `currency` —— 见 §3.10。

### 管理员 token 引导

启动时网关确保至少存在一个 `role=admin` 用户：

| 情形 | 行为 |
|------|------|
| 已存在任一管理员 | 不创建任何用户。若指定了 `-init-admin-token`，该参数被忽略并输出一条日志。 |
| 无管理员，且指定 `-init-admin-token <TOKEN>` | 以该 token 创建用户 `admin`。 |
| 无管理员，且未指定 token | 自动生成一个 token，并**向 stdout 打印一次**：`initial admin token (shown once): gk-…` |

### token 与密钥安全语义

| 规则 | 说明 |
|------|------|
| 存储 | 只持久化 SHA-256 哈希与展示前缀（形如 `sk-abcd1234…wxyz`），明文永不落库。 |
| 一次性展示 | 明文仅在创建与 rotate 两个时机返回一次，任何列表/详情接口都不会回显。 |
| 上游凭据 | 只存于 `credentials.secrets_json`，`ai_model.credential_id`（上游行，`model_type='up'`）引用它；明文在任何响应中都不出现（见 §3.2）。模型行本身不带密钥。 |
| 凭据密钥 | 凭据中的密钥值在每次读取时都以掩码返回（见 §3.2），明文绝不回显。 |
| webhook secret | webhook 的 secret 只写不读回：读侧恒返回掩码（见 §3.8）。 |
| rotate | rotate 会替换存储的 token 哈希与前缀，旧凭据立即失效。 |
| 回显控制 | 除创建/rotate 外，响应中的 `token` 字段经 `omitempty` 省略。 |

### 请求体限制

- 数据面（`/v1/*`）请求体默认上限为 **200 MiB**，可用 `-max-request-body-mb`（`AIGATE_MAX_REQUEST_BODY_MB`，1–1024）调整；管理面与用户面仍为 1 MiB。超限**直接拒绝、不做截断**：数据面返回 `413`，管理面与用户面返回 `400`，文案均为 `request body too large`。
- 写接口要求 JSON 对象请求体；空请求体返回 `400`：数据面文案为 `invalid json body`，管理面与用户面附带解析器原因（如 `invalid json body: EOF`）。
- MCP 面（`/mcp*`）单独由 MCP SDK 限 **8 MiB**（`MaxRequestBodyBytes`），不受 `httpx` 的 1 MiB 约束；`tools/call` 的 arguments 可能是大段文本。

## 2. 数据面

### POST /v1/chat/completions

把 OpenAI 风格的对话补全请求转发给密钥绑定命中的上游模型。流式与非流式均支持；对
`anthropic-messages` 模型，请求与响应会与 Anthropic Messages API 互相转换。

**认证：** `Authorization: Bearer sk-…`

**请求字段**

请求体是一个 OpenAI Chat Completions 对象。网关只读取并改写下列字段，其余字段原样转发。

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `model` | string | **是** | 目标模型。必须非空，且解析到该密钥绑定的下游服务模型（`model_type='down'` 的 `ai_model.name_key`）（见解析规则）。 |
| `stream` | bool | 否 | 为 `true` 时走 SSE 流式。 |
| `max_tokens` | integer | 否 | 当密钥 `max_tokens` 上限 `> 0` 时被截断至该上限。 |
| `max_completion_tokens` | integer | 否 | 同样受上限截断。 |
| 其他任意字段 | — | 否 | 原样转发。 |

**网关改写（转发前）**

| 改写 | 规则 |
|------|------|
| 模型名替换 | body 中的 `model` 被替换为解析命中的上游 `model_id`（保留原始大小写）。客户端原值绝不原样转发。 |
| `max_tokens` 上限 | 仅在密钥 `max_tokens > 0` 时生效。若存在 `max_tokens` 与 `max_completion_tokens` 则一并封顶；若**两者都不存在**，则按上限注入 `max_tokens`。上限 `<= 0` 时 body 不做改动。模型级 `max_output_tokens` 是能力声明，从不压制请求。 |
| 参数归一化 | 对 OpenAI 类型上游，GPT-5+ 与 o 系列模型使用 `max_completion_tokens` 而非 `max_tokens`（其余模型相反）。 |
| 流式 | `stream: true` 时，OpenAI 类型上游还会收到 `stream: true` 与 `stream_options.include_usage: true`。 |
| 自定义请求头 | 见下文「自定义请求头透传」。 |

**模型解析规则**

请求给出的是**下游服务模型**名（`model_type='down'` 的 `ai_model` 行），不是上游行。下游名的 `name_key`
（`name` 小写、去空白、`/` `:` 归一为 `-`）是唯一匹配键：大小写与 `/`/`:`/`-` 差异都被归一吸收，
**没有** `provider/model_id` 前缀消歧。

| 客户端 `model` | 结果 |
|----------------|------|
| 缺失或空串 | `400 model is required`。没有默认（primary）模型。 |
| 命中一个**已绑定**且启用的下游服务模型，且其候选集非空 | 由该下游名的路由策略（`routing_strategy` / `routing_strategy_args`）选出候选上游并转发。实际选中的上游见 `X-AIGate-Routed-Model`。 |
| 没有该 `name_key` 的下游服务模型（未知或已停用） | `400 unknown model`。 |
| 下游名存在，但该密钥未绑定它 | `400 model not allowed for this key`。 |
| 已绑定，但候选集为空（最具体作用域档命中却全部上游停用/不可用） | `400 no available upstream model for this model`。不降档到更宽作用域。 |

下游服务模型从 `ai_model_targets` 关联边取**候选集**：按最具体匹配作用域档
`key` > `user` > `group` > `global` 取该档全部边；由下游名的 `routing_strategy` /
`routing_strategy_args` 选出候选（内置策略：`decision`、`simple-shuffle`、`least-busy`、
`latency-based`、`usage-based`、`cost-based`，见 §3.11）。并列与策略出错时按
`(priority, upstream_id)` 排序取首个候选。同一作用域档内优先级只是排序提示，
不是硬分档或唯一约束，多个上游可以同优先级。候选集同时就是 fallback 链：上游重试用尽失败且选中上游的
`compat_options.fallback` 为 `on` 时，按 `(priority, upstream_id)` 尝试下一个候选。

一条候选边可以指向 `up` 行（直接转发目标），**也可以指向另一条 `down` 行**（递归路由）：该
`down` 候选按它自己的路由策略与候选边再解析一次。递归口径：当前路径上重复出现某个 router 时
返回 `400 routing loop detected`；相对请求的下游名嵌套**超过 4 层**（more than 4 nested
levels）时返回 `400 routing depth limit exceeded`。递归跳转只考虑 `global` 作用域边（`down` 候选的
key / user / group 档不再重新评估，因为请求密钥并未绑定那个下游名）；密钥仍必须绑定**请求的**
服务模型（否则 `model not allowed for this key`）。fallback 链走到 `down` 候选时同样递归解析。
响应体与 `Resolved` 身份字段保留**最外层**请求的下游名，`X-AIGate-Routed-Model` 报最终选中的
`up` 行的 `model_id`。

候选受三层开关约束：下游服务模型行的 `enabled`、关联边 `ai_model_targets.enabled`、目标
`ai_model` 行的 `enabled` 全为真。停用下游名表现为 `unknown model`；命中档内停用上游表现为
`no available upstream model for this model`。

上游凭据从选中候选的 `credential_id` 实时解析（取首条 header 密钥）。凭据缺失/禁用/解密失败
**不是**终态错误：记一条 warn，跳过该候选尝试下一个；只有所有候选都不可用时才返回
`500 internal server error`。

同一套解析、配额与 `max_tokens` 逻辑同样作用于 `/v1/chat/completions`、`/v1/messages` 与 `/v1/responses`。

**响应头**

| 响应头 | 含义 |
|--------|------|
| `X-AIGate-Routed-Model` | 实际服务的上游 `model_id`。 |
| `X-AIGate-Fallback-Model` | 仅在 fallback 到另一候选成功时出现，携带该候选的上游 `model_id`；`X-AIGate-Routed-Model` 同步更新为最终目标。 |

响应体**回显客户端请求的下游名**（请求的 `down` 行的 `ai_model.name`），绝不携带上游 `model_id`。
`response_states.request_model`、webhook 事件与 `GET /v1/models` 同一回显口径（见 §2 `/v1/models`）。

**自定义请求头透传**

模型可声明 `custom_http_headers`（字符串值的 JSON 对象）。透传是全有或全无：

| 条件 | 行为 |
|------|------|
| 配置的每个头都在入站请求中**完全相等**地出现 | 这些头被转发到上游（头名做规范化）。 |
| 任一配置头缺失或值不同 | **不转发任何**自定义头，并记录一条告警。 |
| 模型未配置 `custom_http_headers` | 不做任何自定义头处理。 |

**请求示例**

```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer <SK_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "glm-5.1",
    "messages": [{"role": "user", "content": "hello"}],
    "stream": false
  }'
```

**响应 —— 非流式**

上游状态码与响应体**原样透传**（不重新包装）。因此 `200` 的内容就是上游返回的内容，例如：

```json
{
  "id": "chatcmpl-…",
  "object": "chat.completion",
  "created": 1730000000,
  "model": "glm-5.1",
  "choices": [
    {
      "index": 0,
      "message": {"role": "assistant", "content": "hi"},
      "finish_reason": "stop"
    }
  ],
  "usage": {"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7}
}
```

上游错误状态码（如 `400`、`429`）连同上游响应体同样原样透传。

**响应 —— 流式（`stream: true`）**

响应使用 `Content-Type: text/event-stream`，带 `Cache-Control: no-cache` 与
`X-Accel-Buffering: no`，并增量 flush。对 `anthropic-messages` 上游，Anthropic SSE
事件会被转成 OpenAI `chat.completion.chunk` 帧并以 `data: [DONE]` 收尾。若上游在流开始
前返回非 `200`，该状态码与响应体按 JSON 原样透传。用量在流结束后记录。

**错误**

| 状态码 | `message` | 原因 |
|--------|-----------|------|
| 401 | `missing API key` / `invalid API key` | 无 `Authorization` 头（missing）vs 格式错误、未知或已禁用（invalid）。 |
| 400 | `failed to read request body` | 请求体读取失败。 |
| 413 | `request body too large` | 请求体超过数据面上限（默认 200 MiB，`-max-request-body-mb`）；直接拒绝，不截断。 |
| 400 | `invalid json body` | 请求体不是 JSON 对象。 |
| 400 | `model is required` | 缺少 `model` 字段或为空。 |
| 400 | `unknown model` | 没有该 `name_key` 的启用下游服务模型（未知或已停用）。 |
| 400 | `model not allowed for this key` | 下游名存在且启用，但该密钥未绑定它。 |
| 400 | `no available upstream model for this model` | 最具体作用域档内无可用候选（如该档上游全停用）。不降档到更宽作用域。 |
| 400 | `routing strategy is not available` | 下游名的 `routing_strategy` 未注册（配置错误）。 |
| 400 | `routing loop detected` | `down` 候选重新进入当前解析路径上的 router。 |
| 400 | `routing depth limit exceeded` | 相对请求的下游名递归嵌套超过 4 层。 |
| 429 / 403 | `Global token quota exceeded` / `Model daily token quota exceeded` / `User token quota exceeded` / `Key token quota exceeded` | 配额校验拒绝请求。状态码取 `-quota-exceeded-status`（默认 `429`），并带 `Retry-After` 头。响应体还标出计量口径：`unit`（`token` / `cost`），金额规则另带 `currency` —— 见 §3.10。 |
| 429 | `Key rate limit exceeded (rpm\|tpm)` / `Key model rate limit exceeded (rpm\|tpm)` / `Upstream model rate limit exceeded` | 限流桶已满。恒为 `429` 并带 `Retry-After`（秒，≥ 1），与 `-quota-exceeded-status` 无关；见下文「429 限流」。 |
| 500 | `internal server error` | 模型解析失败（数据库错误），或所有候选的凭据都缺失/禁用/解密失败。 |
| 500 | `streaming not supported by server` | `stream: true` 但服务端无法 flush 响应。 |
| 502 | `failed to connect to LLM backend` | 非流式：到上游的 DNS/连接/TLS/超时失败。细节（含上游地址）只记服务端日志，不回显给调用方。 |

#### 429 限流（Rate Limiting）

本入口（与 `/v1/messages`、`/v1/responses` 一样）由三组互不混用的桶限流：密钥整体
（`api_keys.rpm_limit` / `tpm_limit`）、密钥 × 下游服务模型（密钥上的 `model_rpm_limit` /
`model_tpm_limit`）、选中的上游供应商模型（选中的 `up` 行的 `ai_model.rpm_limit` / `tpm_limit`）。
`0` = 不限。桶采用固定 **60 秒**窗口（由 TTL 驱动，Redis key 前缀 `aigate:rl:`），因此窗口边界
可能出现瞬时突发。RPM 每请求只记一次、不退桶；TPM 在准入时预留「输入估算 + 输出预留」
（缺省 1024），请求结束时按真实用量结算（多退少补）。改上限即时生效；Redis 命令出错按
fail-open 处理并记 `slog.Warn`（**不**回退到进程内计数），见 `docs/deploy.zh-CN.md` 的「限流」。

被限流的请求**恒返回** `429` 并带 `Retry-After`（秒，≥ 1），与 `-quota-exceeded-status` 无关
（该 flag 只作用于用量配额拒绝）。本入口与 `/v1/responses` 使用 OpenAI 风格错误体；
`/v1/messages` 使用 Anthropic `rate_limit_error` 信封，同样带 `Retry-After`。文案为
`Key rate limit exceeded (rpm|tpm)`、`Key model rate limit exceeded (rpm|tpm)` 与
`Upstream model rate limit exceeded`。不回 `X-RateLimit-*` 响应头，也不新增 webhook 事件。

上游桶满时跳到候选链的下一个候选；全部已满且未发起任何尝试时返回 `429`（仅熔断跳过仍为
`502`；一旦发起过尝试，既有失败语义不变）。`background: true` 的 Responses 在创建 queued 行
之前先预留主上游（满 → `429`，不建行）。`/v1/decisions`、`/v1/systemone`、路由策略的内部决策
调用、MCP 面与 `GET /v1/models` **不接入**限流；`/v1/embeddings` 接入同一套桶。

### POST /v1/messages

Anthropic Messages 入站。把 Anthropic 格式的请求转发给密钥绑定命中的上游模型：对
Anthropic 上游保留 Anthropic 语义，对 OpenAI 兼容上游做转换。支持流式与非流式、文本、
图片与工具调用。

**认证：** `x-api-key: sk-…`（优先）或 `Authorization: Bearer sk-…`。鉴权失败一律使用
Anthropic 错误信封。

**请求字段**

请求体是一个 Anthropic Messages 对象。网关只校验并改写下列字段。

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `model` | string | **是** | 必须非空。解析规则与 `/v1/chat/completions` 完全一致（下游服务模型 `name_key`；`model is required` / `unknown model` / `model not allowed for this key` / `no available upstream model for this model`）。 |
| `max_tokens` | integer | **是** | 必须为整数且 `> 0`。当密钥 `max_tokens` 上限 `> 0` 时被截断至该上限。 |
| `stream` | bool | 否 | 为 `true` 时走 Anthropic SSE 流式。 |
| `messages` / `system` / `tools` / `tool_choice` / `thinking` / `stop_sequences` | — | 否 | 见下方两条上游路径。 |
| 其他任意字段 | — | 否 | 直通路径保留；转换路径按可映射范围转发。 |

校验顺序：`model` 缺失 → `400 model is required`；`max_tokens` 缺失或 `<= 0` → `400 max_tokens is required`。

**上游路径**

命中上游模型的 `protocol_type` 决定走哪条路径：

| 上游 | 行为 |
|------|------|
| `anthropic-messages` | **原生直通。** 入站 body 原样转发，仅两处修改：`model` 替换为解析命中的上游 ID，`max_tokens` 施加密钥上限。因此 `cache_control` 等 Anthropic 专有字段端到端保留。上游响应（JSON 或 SSE）原样回传。 |
| `openai-completions`（及其它类型） | **转换。** Anthropic 请求转换为 OpenAI 请求（`system` → system 消息、图片 → data URI、`tool_use`/`tool_result` → `tool_calls`/`role=tool`，`tools`/`tool_choice`/`stop_sequences` 映射），OpenAI 响应或 SSE 流再回译为 Anthropic 格式。 |

直通请求头：`x-api-key`（解析出的上游密钥）、`anthropic-version`（入站值，缺省
`2023-06-01`）、`anthropic-beta`（存在时转发），以及命中的 `custom_http_headers`。

上游超时：非流式 5 分钟，流式 30 分钟。

**流式事件序列**

转换路径的 SSE 流是一条合法的 Anthropic 事件序列：

```text
message_start → content_block_start → content_block_delta* → content_block_stop
             → （后续 block）→ message_delta → message_stop
```

直通路径原样转发上游自身的 Anthropic 事件流。两条路径都在流结束后记录用量（输入/cache
计数取自 `message_start.message.usage`，输出取自 `message_delta.usage`）。

**响应 —— 非流式**

`200` 返回 Anthropic Messages 响应对象（直通路径原样，转换路径由 OpenAI 响应回译）。

**错误**

所有错误使用 Anthropic 信封：

```json
{
  "type": "error",
  "error": {"type": "invalid_request_error", "message": "max_tokens is required"}
}
```

| 状态码 | `error.type` | 原因 |
|--------|--------------|------|
| 401 | `authentication_error` | 密钥缺失或无效/已禁用。 |
| 400 | `invalid_request_error` | 请求体不可读、JSON 非法、`model` 缺失，或 `max_tokens` 缺失/为 0；解析失败的 `unknown model` / `model not allowed for this key` / `no available upstream model for this model`；也包括转换失败。 |
| 413 | `invalid_request_error` | 请求体超过数据面上限（默认 200 MiB，`-max-request-body-mb`）；直接拒绝，不截断。 |
| 429 / 403 | `rate_limit_error` | 配额超限（状态码同 `-quota-exceeded-status` 配置）；带 `Retry-After` 头。 |
| 429 | `rate_limit_error` | 限流超限；**恒为** `429`（与 `-quota-exceeded-status` 无关），带 `Retry-After`（秒，≥ 1）。见下文「429 限流」。 |
| 500 | `api_error` | 内部错误，或服务端不支持流式。 |
| 502 | `api_error` | 无法连接上游，或上游响应无法转换。 |

#### 429 限流（Rate Limiting）

与 `/v1/chat/completions` 使用同一套 60 秒固定窗口限流（见其「429 限流」）：三组互不混用的桶
——密钥整体、密钥 × 下游服务模型、选中的上游供应商模型——`0` = 不限。限流**恒为** `429` 并带
`Retry-After`（秒，≥ 1），与 `-quota-exceeded-status` 无关；本入口错误体是 Anthropic
`{"type": "error", "error": {"type": "rate_limit_error", "message": "…"}}` 信封，chat/responses
则用 OpenAI 风格错误体。文案为 `Key rate limit exceeded (rpm|tpm)`、
`Key model rate limit exceeded (rpm|tpm)` 与 `Upstream model rate limit exceeded`。不回
`X-RateLimit-*` 响应头，也不新增 webhook 事件。

上游桶满时跳到下一个候选；全部已满且未发起任何尝试 → `429`（仅熔断跳过仍为 `502`）。
`/v1/decisions`、`/v1/systemone`、路由策略的内部决策调用、MCP 面与 `GET /v1/models`
**不接入**限流；`/v1/embeddings` 接入同一套桶。

**已知限制**

- 转换路径（OpenAI 兼容上游）对 OpenAI 无对应概念的字段是**有损**的——`cache_control`
  尤其会被丢弃。需要 cache 断点时请使用 `anthropic-messages` 上游。
- 未知请求字段被忽略而非拒绝（前向兼容）。

```bash
curl http://127.0.0.1:8080/v1/messages \
  -H "x-api-key: <SK_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4",
    "max_tokens": 256,
    "messages": [{"role": "user", "content": "hello"}]
  }'
```

### GET /v1/models

以 OpenAI list 格式列出该密钥可用的模型。

**认证：** `Authorization: Bearer sk-…`

**响应**

| 字段 | 类型 | 说明 |
|------|------|------|
| `object` | string | 恒为 `"list"`。 |
| `data[].id` | string | **下游服务模型 `name`**（客户端传的 `model` 同名）。 |
| `data[].object` | string | 恒为 `"model"`。 |
| `data[].created` | integer | 请求时刻的 Unix 秒（非存储时间戳）。 |
| `data[].owned_by` | string | 恒为 `"aigate"`。 |
| `data[].context_window` | integer \| null | 上下文窗口 token 数，供下游 Agent 估算提示预算；未配置时为 `null`。 |
| `data[].max_output_tokens` | integer \| null | 模型单次最多能产出的 token 数；未配置时为 `null`。不要与密钥级 `max_tokens`（网关侧上限）混淆。 |
| `data[].supports_image` | bool | 是否支持图片输入；未配置时为 `false`。 |
| `data[].effort_levels` | string[] \| null | 支持的 `reasoning_effort` 取值，升序（`none`、`minimal`、`low`、`medium`、`high`、`xhigh`、`max`）；未配置时为 `null`。 |
| `data[].name` | string | 显示名（`model_name`），为空时回退 `id`。 |
| `data[].display_name` | string | 与 `name` 同值；Claude Code 网关发现读取的别名。 |
| `data[].context_length` | integer | 与 `context_window` 同值；未配置时省略。 |
| `data[].max_input_tokens` | integer | 派生的输入上限：`context_window - max_output_tokens`，未配输出上限时取 `context_window`；减法结果 `<= 0` 或未配置时省略。这是**派生值**，不是上游数字的透传。 |
| `data[].input` / `data[].input_modalities` | string[] | `supports_image` 为 true 时 `["text","image"]`，否则 `["text"]`。 |
| `data[].output_modalities` | string[] | 恒为 `["text"]`。 |
| `data[].mode` | string | 由该下游模型的候选上游协议族推导：任一候选为嵌入族（`openai-embeddings`）→ `"embedding"`；否则任一候选为决策族（`openai-decisions` / `systemone`）→ `"decisions"`；其余（含没有候选边）→ `"chat"`。下游行本身不保存上游协议，`mode` 每次请求按 `ai_model_targets` 边的候选上游计算。 |
| `data[].effort.supported_levels` | string[] | `effort_levels` 去掉 `none`；未配置、或只配了 `none`（过滤后无可下发档位）时省略。 |
| `data[].supported_reasoning_levels` / `data[].reasoning.supported_efforts` | string[] | `effort_levels` 去掉 `minimal`（保留 `none` 作为关闭开关）；未配置或过滤后无档位时省略。 |

只返回该密钥绑定的**启用**下游服务模型，每个以其 `name` 出现一次；不再注入合成的 `auto` 项。
持有通配绑定（`service_model_id: 0`）的密钥列出全部已启用下游服务模型（含以后新增的）。

**从 `max_input_tokens` 是真实输入上限的上游拉取时**，该数字会被当作上下文窗口，
因此下游 `max_input_tokens` 等于它减去模型的输出上限。`POST /admin/provider-models/discover` 返回的是上游
声明的原值，若上游那两个数字是输入上限而非总容量，保存前请先核对 `model_info`。

上述别名都是同一组能力真值的投影。由身份或网关行为即可推出的字段（`name`、`display_name`、
`input`、`input_modalities`、`output_modalities`、`mode`）每行都发；能力派生字段
（`context_length`、`max_input_tokens`、`effort`、`supported_reasoning_levels`、`reasoning`）
在真值未配置、或过滤后已无可下发档位时**省略**，不会下发 `null`/空数组/空对象。`context_window` 的语义是
**输入与输出 token 合计**（[DeepSeek 官方定义](https://api-docs.deepseek.com/zh-cn/api/list-models.md)），
`context_length` 与它同值。`auto` 伪模型仍只发四个骨架字段。网关没有默认档位的真值，
因此不下发 `default_level` / `default_effort`。

这四个能力字段是**纯声明**：在管理面配置，原样下发，供下游 Agent 自行决定请求规模。
网关不据此做任何强制——不会因提示过长、含图片或 `reasoning_effort` 不在列表里而拒绝请求；
输出长度仍只由密钥级 `max_tokens` 限制。

```bash
curl http://127.0.0.1:8080/v1/models \
  -H "Authorization: Bearer <SK_TOKEN>"
```

```json
{
  "object": "list",
  "data": [
    {
      "id": "glm-5.1",
      "object": "model",
      "created": 1730000000,
      "owned_by": "zhipu",
      "context_window": 200000,
      "max_output_tokens": 128000,
      "supports_image": true,
      "effort_levels": ["low", "medium", "high"]
    }
  ]
}
```

**错误**

| 状态码 | `message` |
|--------|-----------|
| 401 | `missing API key` / `invalid API key` |
| 500 | `internal server error` |

### POST /v1/responses

OpenAI Responses API 入站。把 Responses 请求转发给密钥绑定命中的上游模型：对
`openai-responses` 上游直通，对 `openai-completions` / `anthropic-messages` 上游经 chat
completions 转换。支持流式与非流式、文本、图片与函数工具调用，以及 `store` /
`previous_response_id` / `conversation` / `background` 四项有状态能力。

**认证：** `Authorization: Bearer sk-…`。错误统一使用本文件的 `ErrorResponse` 信封
（**不是** Anthropic 信封），`code` 等于 HTTP 状态码。

> ⚠️ **隐私警示一：`store` 缺省为 `true`——不传 `store` 也会落库。**
>
> OpenAI 语义下 `store` 的默认值是 `true`。因此**客户端完全不带 `store` 字段时，网关同样会把
> 本轮对话正文写入数据库**，默认保留 7 天（`-response-retention-days`）。这与「只有显式要求
> 才保存」的直觉相反。
>
> | 需求 | 做法 |
> |------|------|
> | 本轮不落库 | 请求里**显式**传 `"store": false`。 |
> | 站点整体禁止落库 | 以 `-allow-response-storage=false`（或 `AIGATE_ALLOW_RESPONSE_STORAGE=false`）启动：所有请求按 `store:false` 处理，有状态能力整体不可用。 |
> | 缩短保留期 | `-response-retention-days`（默认 `7`，`0` = 永不清理）。 |
>
> 站点关闭存储后，**显式**传 `"store": true` 会返回 `400 response storage is disabled on this
> gateway`——网关明确拒绝，而不是静默改写为 `store:false` 让你以为数据存下了、实际没有。

> ⚠️ **隐私警示二：`store: false` ≠ 不读库。**
>
> 只要请求带了 `previous_response_id` 或 `conversation`，网关**仍会读取**父行的历史内容，
> 并把它前置拼进本次 `input` 发给上游。`store: false` 只表示「**本轮结果不再写入存储**」，
> 它**不是**隐私开关：上一轮的正文依然会作为上下文被读出、发往上游。
>
> 要完全不碰历史，就既不要传 `previous_response_id` / `conversation`，又显式传
> `"store": false`。

**请求字段**

请求体是一个 OpenAI Responses 对象。网关只读取并改写下列字段，其余字段在直通路径上原样转发。

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `model` | string | 否 | 目标模型，解析规则与 `/v1/chat/completions` 完全一致（下游服务模型；`model is required` / `unknown model` / `model not allowed for this key` / `no available upstream model for this model`）。 |
| `input` | string \| array | **是** | 字符串，或 input item 数组。转换路径上若无法产出任何 chat 消息则 `400 invalid input`。 |
| `instructions` | string | 否 | 系统提示。转换路径映射为 system 消息；**不写入**会话历史快照（避免续接时重复注入）。 |
| `stream` | bool | 否 | 为 `true` 时走 SSE 流式。 |
| `max_output_tokens` | integer | 否 | 当密钥 `max_tokens` 上限 `> 0` 时被截断至该上限。 |
| `tools` | array | 否 | Responses 扁平工具数组；非数组返回 `400 invalid tools`。 |
| `tool_choice` / `text` / 其他任意字段 | — | 否 | 直通路径原样转发；转换路径按可映射范围转发。 |
| `store` | bool | 否 | **缺省 `true`**（即缺省落库，见上方警示一）。非布尔值返回 `400 invalid store`。 |
| `previous_response_id` | string | 否 | 以前一轮为前缀续接（见上方警示二）。 |
| `conversation` | string \| `{"id": "…"}` | 否 | 以会话中最新完成的一行为前缀续接（见上方警示二）。 |
| `background` | bool | 否 | 为 `true` 时异步执行（见下文「后台执行」）。 |

**有状态规则**

| 情形 | 行为 |
|------|------|
| `previous_response_id` 与 `conversation` 同时出现 | `400 previous_response_id and conversation are mutually exclusive`。 |
| `previous_response_id` 指向的行不存在、**不属于本用户**，或已被保留期清理 | `404 previous response not found`。三种情形**同码同文**，不给枚举他人响应 ID 留缝隙。 |
| `conversation` 指定的会话尚无可用行 | 按新会话处理（不报错）。 |
| 会话中最新一行被 `DELETE` 删除 | 该 `conversation` 回退到上一行；若无更早的行，则按新会话处理。 |
| 父行 `items` 快照损坏 | 降级为「无历史」（不让整条请求失败）。 |
| 站点 `-allow-response-storage=false` + 任何有状态字段 | `400`：`previous_response_id`/`conversation` 报 `response storage is disabled on this gateway, previous_response_id and conversation are unavailable`；`background:true` 报 `response storage is disabled on this gateway, background is unavailable`。 |

续接用的历史是**累积快照**：每行的快照 = 上一次的历史 + 本轮 `input` + 本轮输出 items，**不含**
`instructions`。同一用户的另一把数据面密钥可以续接本人的行（归属只按用户校验，不按密钥）。

> ⚠️ **同一用户下的所有数据面密钥共享同一个会话空间。**
> 归属校验的粒度是**用户**，不是密钥——这样设计是为了让密钥轮换（`rotate`）后既有会话不断掉。
> 代价是：若你用同一用户建了多把密钥分别给**不同的下游应用**，应用 A 生成的
> `previous_response_id`，应用 B 若拿到这个 ID 就能读到 A 的完整对话历史。
> `conversation` 尤其要注意：它的 ID 由**客户端任意指定**，同名 `conversation` 在本用户下
> 指向同一片历史。
> **需要按应用隔离时，请为每个应用开独立用户**，不要用同一用户的多把密钥区分应用。

**上游路径**

命中上游模型的 `protocol_type` 决定走哪条路径：

| 上游 | 行为 |
|------|------|
| `openai-responses` | **直通。** 请求体原样转发（仅把 `model` 替换为上游 ID，并**强制** `store:false`）到 `<url>/responses`。上游响应与 SSE 流原样回传，只改写终态事件的 `id` / `model`。 |
| `openai-completions` / `anthropic-messages` | **转换。** Responses 请求转换为 OpenAI chat 请求（`instructions`/system → system 消息、input items → messages、`max_output_tokens` → `max_tokens`、`text.format` → `response_format`、扁平 `tools` → 嵌套 `tools`），chat 响应或 SSE 增量再回译为 Responses 响应 / 事件序列。 |

两条路径都**强制上游 `store: false`**——网关不会把数据同时写进上游厂商的存储。
两条路径的上游超时一致：非流式 5 分钟，流式 30 分钟。

**响应 —— 非流式**

`200` 返回 Responses 响应对象。`id` 恒为网关生成的 `resp_` + 32 位十六进制，不直接透传上游
ID；上游 ID 既不记录也不对外暴露。

```json
{
  "id": "resp_0f3a6c1d8b2e4a7c9d5f1b3e6a8c0d2e",
  "object": "response",
  "model": "glm-5.1",
  "status": "completed",
  "output": [
    {
      "type": "message",
      "role": "assistant",
      "content": [{"type": "output_text", "text": "hi", "annotations": []}]
    }
  ],
  "usage": {
    "input_tokens": 5,
    "output_tokens": 2,
    "total_tokens": 7,
    "input_tokens_details": {"cached_tokens": 0},
    "output_tokens_details": {"reasoning_tokens": 0}
  }
}
```

`status` 取值：`queued`、`in_progress`、`completed`、`incomplete`、`failed`、`cancelled`。
上游 `finish_reason=length` 时状态为 `incomplete`，并带
`incomplete_details: {"reason": "max_output_tokens"}`——截断显式告知，不静默当作成功。
`failed` 时带 `error: {"message": "…", "type": "background_error"}`，常见 `message` 有
`failed to connect to LLM backend`、`upstream returned status <code>`、`invalid upstream response`、
`internal server error`。

**响应 —— 流式（`stream: true`）**

`Content-Type: text/event-stream`，带 `Cache-Control: no-cache` 与 `X-Accel-Buffering: no`。
转换路径的事件顺序为：

```text
response.created → response.in_progress
  → response.output_item.added → response.output_text.delta*
  → response.completed（或 response.incomplete / response.failed）
```

直通路径原样转发上游自身的 Responses 事件流，仅改写终态事件里的 `id` / `model`。用量在流结束后记录。

**模型兼容选项（`compat_options`）**

模型的 `compat_options`（见 §3.1 `POST /admin/provider-models`）用于让 `/v1/responses` 流量适配其上游。所有字段均可选；空对象表示「不做适配」，行为与上文一致。

| 字段 | 类型 | 作用 |
|------|------|------|
| `default_max_output_tokens` | integer | 客户端未给 `max_output_tokens` 时补上的默认值（否则 Anthropic 默认 4096，Agent 长任务会以 `incomplete` 结束）。 |
| `max_output_tokens_limit` | integer | `max_output_tokens` 的模型级封顶；密钥 `max_tokens` 仍生效，取更严者。 |
| `default_reasoning_effort` | string | 客户端未给 `reasoning.effort` 时补上的默认值（`none`、`minimal`、`low`、`medium`、`high`、`xhigh`、`max`）。 |
| `upstream_headers` | object | 每次上游调用都附带的固定头（如 `anthropic-beta`），优先于透传的 `custom_http_headers`；鉴权与传输层头会被拒绝；最多 32 项。 |
| `responses_route` | string | 仅 `anthropic-messages` 模型：`chat`（默认）经 chat completions 转换；`messages` 直接做 Responses ⇄ Anthropic Messages 转换，见下文。 |
| `anthropic_thinking` | object | `messages` 路线：原样下发的 `thinking` 对象（如 `{"type":"adaptive"}`）。`type: adaptive` 时 `reasoning.effort` 映射为 `output_config.effort`；未配置时按 `reasoning.effort` 生成 `{"type":"enabled","budget_tokens":N}`。 |
| `reasoning_history` | string | `openai-responses` 模型：转发哪些历史 `reasoning` 项——`keep`（默认）、`openai_only`（丢弃明文推理与非 OpenAI 密文，用于会话中途从其他模型切入）或 `drop`。 |
| `strip_images` | bool | 把输入图片替换为一句文字说明（上游拒绝或静默忽略图片时使用）。 |
| `repair_history` | bool | `openai-responses` 模型：直通前修复历史——去掉其他上游格式或前缀与类型不符的 item id（会话中途切换模型后严格上游会拒绝）、修复或丢弃非法工具参数、重命名重复 `call_id`、丢弃 `__unknown_tool__` 占位调用、展开被序列化为 `[{type=text, text=…}]` 的助手文本。`messages` 路线恒做这些修复，并额外丢弃未配对的调用/结果。 |
| `max_retries` | integer | 全部数据面路线：**向客户端写出任何字节之前**，对连接失败、`429`、`5xx`、`529` 的重试次数（0–5，退避 1 秒、3 秒）。请求体可重放；被放弃的响应体会读空并关闭。`4xx` 永不重试。 |
| `stream_idle_timeout_seconds` | integer | `messages` 路线：两次上游 SSE 事件之间允许的最长静默（0–3600，`0` 不限）；超时以 `response.failed` 结束。 |
| `fallback` | string | `off`（默认）或 `on`。为 `on` 时，重试用尽仍失败的请求会在**同一下游服务模型的候选集内**按 `(priority, upstream_id)` 切到下一个候选（排除已试过的），候选集即最具体匹配作用域档的关联边。只在**首字节写出之前**生效；`4xx` 永不换模型；`context_window` 放不下同一份历史的目标会被跳过。实际使用的上游经 `X-AIGate-Fallback-Model` 响应头告知，`X-AIGate-Routed-Model` 同步更新为它。 |
| `breaker_threshold` | integer | **60 秒窗口内**连续多少次可用性失败后打开该模型的熔断（0–100，`0` 表示不熔断）。熔断打开期间该模型完全不参与转发（含 fallback 候选）。一次成功、距上次失败超过 60 秒的失败、以及冷却期结束都会清零计数（因此每天失败两次的模型不会被熔断，持续挂掉的上游在冷却后仍能得到探测）。 |
| `breaker_cooldown_seconds` | integer | 熔断打开后的冷却时长（0–3600；配置了 `breaker_threshold` 时默认 30）。必须与 `breaker_threshold` 同时配置。 |

`messages` 路线保留了 chat 转换会丢失的信息：`instructions` 与开头的 `system` / `developer` 消息合并为 `system`；思考块以 `reasoning` 项返回，其 `encrypted_content`（前缀 `aigate-anthropic-thinking-v1:`）在下一轮回放带签名的原始块；`custom` 工具（如 Codex 的 `apply_patch`）投影为只有一个 `input` 字符串参数的函数，并以 `custom_tool_call` 返回；`namespace` 工具被展平；托管工具被丢弃；工具结果中的图片挪到独立的 user 消息。转换前会修复历史（非对象参数、重复 `call_id`、未配对的调用/结果）。上游以 `400` 拒绝回放的思考签名时，去掉历史思考块重试一次。流式请求遇到上下文超限的 `400` 时以 `response.failed`（`code: context_length_exceeded`）结束，Codex 据此压缩历史后重试。任何路线下，`messages` 路线产生的推理项在 `openai-responses` 直通前都会被丢弃。发往 Anthropic 上游的内联（base64）图片会先做规整：WebP 重新编码为 PNG（Anthropic 对部分大尺寸、无损或带 ICC 的 WebP 会不稳定地返回 `400 Could not process image`，图片留在历史里后会让之后每一轮都失败），超过 8000 像素或 5 MB 的图片等比缩小。无法解码的图片和 GIF 原样转发。


**后台执行（`background: true`）**

1. 网关先完成鉴权、模型解析与配额校验——**被拒的请求不会在库里留下行**；随后建一行
   `status: queued`，**立即返回该对象**（HTTP `200`）。
2. 后台任务把状态推进为 `in_progress`，最终落到 `completed` / `failed`（或取消后的 `cancelled`）。
3. 客户端用 `GET /v1/responses/{id}` 轮询。`POST` 的回包与后台写回之前的 `GET` 是**同一行、
   逐字相同**的内容。
4. 任务总时长受 `-response-background-timeout` 限制（默认 `30m`）。

`background: true` 要求落库（结果要有地方存放）：`store` 恒为 `true`，显式 `store: false` 返回
`400 background requires store to be true`（这是参数自身的矛盾，先于站点开关判定）。

进程重启会留下无人推进的在途行：启动后网关每分钟把「老过后台超时」的 `queued` / `in_progress`
行标记为 `failed`，`error.message` 为 `interrupted by restart`。多实例部署下，后台任务由**接收
请求的那个实例**执行，不迁移；状态在数据库中，因此轮询打到别的实例也能读到正确状态。

**错误**

| 状态码 | `message` | 原因 |
|--------|-----------|------|
| 401 | `missing API key` / `invalid API key` | 无 `Authorization` 头 vs 格式错误、未知或已禁用。 |
| 400 | `failed to read request body` | 请求体读取失败。 |
| 413 | `request body too large` | 请求体超过数据面上限（默认 200 MiB，`-max-request-body-mb`）；直接拒绝，不截断。 |
| 400 | `invalid json body` | 请求体不是 JSON 对象。 |
| 400 | `invalid input` / `invalid tools` | `input` 无法产出任何消息 / `tools` 不是数组（转换路径）。 |
| 400 | `invalid store` / `invalid background` | 字段不是布尔值。 |
| 400 | `previous_response_id and conversation are mutually exclusive` | 两个续接字段同时出现。 |
| 404 | `previous response not found` | 父行不存在、不属于本用户或已被清理。 |
| 400 | `background requires store to be true` | `background:true` 与显式 `store:false` 冲突。 |
| 400 | `response storage is disabled on this gateway` | 站点关闭存储，但客户端显式要求 `store:true`。 |
| 400 | `response storage is disabled on this gateway, previous_response_id and conversation are unavailable` | 站点关闭存储，但带续接字段。 |
| 400 | `response storage is disabled on this gateway, background is unavailable` | 站点关闭存储，但请求 `background:true`。 |
| 400 | `model is required` / `unknown model` / `model not allowed for this key` / `no available upstream model for this model` | 模型解析失败（规则同 `/v1/chat/completions`）。 |
| 429 / 403 | 同 `/v1/chat/completions` 的配额文案 | 配额校验拒绝；状态码取 `-quota-exceeded-status`，带 `Retry-After`。 |
| 429 | `Key rate limit exceeded (rpm\|tpm)` / `Key model rate limit exceeded (rpm\|tpm)` / `Upstream model rate limit exceeded` | 限流超限；**恒为** `429`（与 `-quota-exceeded-status` 无关），带 `Retry-After`（秒，≥ 1）。见下文「429 限流」。 |
| 500 | `internal server error` | 内部错误（含无法生成 `resp_` ID 的熵源故障）。 |
| 502 | `failed to connect to LLM backend` / `invalid upstream response` | 无法连接上游 / 上游响应无法解析。 |

#### 429 限流（Rate Limiting）

与 `/v1/chat/completions` 使用同一套 60 秒固定窗口限流（见其「429 限流」）：三组互不混用的桶
——密钥整体、密钥 × 下游服务模型、选中的上游供应商模型——`0` = 不限。限流**恒为** `429` 并带
`Retry-After`（秒，≥ 1），与 `-quota-exceeded-status` 无关；本入口与 chat 使用 OpenAI 风格错误体，
`/v1/messages` 则用 Anthropic `rate_limit_error` 信封。文案为
`Key rate limit exceeded (rpm|tpm)`、`Key model rate limit exceeded (rpm|tpm)` 与
`Upstream model rate limit exceeded`。不回 `X-RateLimit-*` 响应头，也不新增 webhook 事件。

上游桶满时跳到下一个候选；全部已满且未发起任何尝试 → `429`（仅熔断跳过仍为 `502`）。
`background: true` 在创建 queued 行之前先预留主上游（满 → `429`，不建行）。`/v1/decisions`、
`/v1/systemone`、路由策略的内部决策调用、MCP 面与 `GET /v1/models` **不接入**限流；`/v1/embeddings` 接入同一套桶。

**不支持的能力**

- **内置工具**（`web_search`、`file_search`、`code_interpreter` 等）：转换路径没有对应物，
  **被丢弃**。`function` 工具原样映射；`namespace` 工具（如 Codex 的 MCP server）展平为
  `namespace__name`；`custom` 工具（如 Codex 的 `apply_patch`）投影为只有一个 `input` 字符串参数的函数。
  工具调用以 `function_call`（原工具有 namespace 时带 `namespace` 字段）或 `custom_tool_call` 返回，
  历史中两类调用都按同样的展平名回放。会话中途通过 `additional_tools` 输入项追加的工具同样会声明。
- **Responses 专有结构**：`reasoning` item、`encrypted_content`、内置工具输出、`annotations`
  等在转换路径上**有损**（被丢弃）。需要端到端保留这些结构时请使用 `openai-responses` 上游。
- **非函数工具、上游侧 `store`**：上游 `store` 恒被强制为 `false`，网关不接受让上游代存。
- 未知请求字段在直通路径原样转发，在转换路径被忽略而非拒绝（前向兼容）。

**请求示例 —— 无状态（显式不落库）**

```bash
curl http://127.0.0.1:8080/v1/responses \
  -H "Authorization: Bearer <SK_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "glm-5.1",
    "input": "hello",
    "store": false
  }'
```

**请求示例 —— 有状态续接**

```bash
# 第一轮：缺省 store=true，本轮会被保存
curl http://127.0.0.1:8080/v1/responses \
  -H "Authorization: Bearer <SK_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"model": "glm-5.1", "input": "你好"}'
# → {"id": "resp_0f3a…", "status": "completed", …}

# 第二轮：以上一轮为前缀续接
curl http://127.0.0.1:8080/v1/responses \
  -H "Authorization: Bearer <SK_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "glm-5.1",
    "input": "再说一遍",
    "previous_response_id": "resp_0f3a…"
  }'
```

### GET /v1/responses/{id}

读取一行已存储的响应。返回的响应对象与 `POST /v1/responses` 同一形状。

**认证：** `Authorization: Bearer sk-…`

**响应**：`200` 返回该行的响应对象——后台任务尚未写回时是 `status: queued` 的对象，写回后是
终态对象（`completed` / `incomplete` / `failed` / `cancelled`）。

```bash
curl http://127.0.0.1:8080/v1/responses/resp_0f3a… \
  -H "Authorization: Bearer <SK_TOKEN>"
```

**错误**

| 状态码 | `message` |
|--------|-----------|
| 401 | `missing API key` / `invalid API key` |
| 404 | `previous response not found`（不存在 / 不属于本用户 / 已过期清理，三者同文同码） |
| 500 | `internal server error` |

### DELETE /v1/responses/{id}

删除已完成的响应。**仅终态**（`completed` / `failed` / `incomplete` / `cancelled`）可删除；
在途的行必须先 `cancel`。

**认证：** `Authorization: Bearer sk-…`

**响应**：`200`

```json
{"id": "resp_0f3a…", "object": "response.deleted", "deleted": true}
```

删除会话中最新一行会使该 `conversation` 回退到上一行；若无更早的行，按新会话处理。删除后该
ID 不能再作为 `previous_response_id` 使用（返回 404）。

**错误**

| 状态码 | `message` | 原因 |
|--------|-----------|------|
| 401 | `missing API key` / `invalid API key` | — |
| 404 | `previous response not found` | 不存在 / 不属于本用户 / 已过期清理。 |
| 400 | `response is still running, cancel it before deleting` | 行仍在 `queued` / `in_progress`。 |
| 500 | `internal server error` | — |

### POST /v1/responses/{id}/cancel

取消一个在途（`queued` / `in_progress`）的响应：状态置为 `cancelled`，**并中断其正在进行的上游
请求**（避免算力与配额白烧到后台超时）。

**认证：** `Authorization: Bearer sk-…`

**响应**：`200` 返回取消后的响应对象（`status: "cancelled"`）。

**已终态的行不可取消**，返回 `400`，响应体是错误信封**加上当前响应对象**——客户端不必再发一次
GET 就能拿到结果或失败原因：

```json
{
  "error": {
    "message": "response already finished and cannot be cancelled",
    "type": "invalid_request_error"
  },
  "response": {
    "id": "resp_0f3a…",
    "object": "response",
    "status": "completed",
    "output": []
  }
}
```

取消与完成竞争时**以先到者为准**：若终态已被写入，取消只会返回该终态。

**错误**

| 状态码 | `message` | 原因 |
|--------|-----------|------|
| 401 | `missing API key` / `invalid API key` | — |
| 404 | `previous response not found` | 不存在 / 不属于本用户 / 已过期清理。 |
| 400 | `response already finished and cannot be cancelled` | 行已终态（响应体另含 `response` 字段）。 |
| 500 | `internal server error` | — |

### POST /v1/embeddings（嵌入模型）

把 OpenAI 兼容的嵌入请求（`input` 字符串或数组，可选 `dimensions` / `encoding_format`）转发到 `protocol_type` 为 `openai-embeddings` 的上游。入口与 `/v1/chat/completions` 使用同一条模型解析链（密钥绑定、配额、路由策略、候选集），再转发到 `<url>/embeddings`，请求体只把 `model` 替换为解析出的上游 `model_id`。

- **协议守卫**：只接受 `openai-embeddings` 模型；chat 或决策模型在该入口的候选集里被协议族过滤，返回 `400 no available upstream model for this model`，不会到达上游。
- **响应**：`Content-Type: application/json`，状态码透传；只有 2xx 响应体的顶层 `model` 会回显为下游服务模型名，非 2xx 的上游错误体逐字原样透传。不支持流式。
- **限流、熔断与降级**：与 `/v1/chat/completions` 同一套 60 秒窗口桶（密钥整体、密钥 × 下游服务模型、选中的上游模型）。嵌入请求没有输出 token，TPM 预留只按估算输入（不叠加默认输出预留）；fallback 候选只保留同一协议族（嵌入）。
- **计费**：嵌入模型默认 `billing_mode: input_only`；200 响应的用量行记 `completion_tokens = 0`、`total_tokens = prompt_tokens`，响应体里的 `usage` 仍保持上游原值。上游未返回 `usage` 时，provider 按输入文本估算兜底。

```bash
curl http://127.0.0.1:8080/v1/embeddings \
  -H "Authorization: Bearer sk-your-data-plane-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"text-embedding-3-small","input":"hello world"}'
```

### POST /v1/decisions 与 POST /v1/systemone（决策模型）

决策模型不生成文本，只回答「有类型的问题」并返回概率。网关同时开放两种协议入口，
任一入口都能落到任一上游格式（跨协议由网关翻译）：

| 入口 | 协议 | 上游 `protocol_type` | 说明 |
|------|------|-------------------|------|
| `POST /v1/decisions`（别名 `POST /decisions`） | OpenAI Decisions | `openai-decisions` 或 `systemone` | `input` + `questions` 数组 |
| `POST /v1/systemone`（别名 `POST /systemone`） | TypeSafe System One | `systemone` 或 `openai-decisions` | `state` + `questions` 对象 |

两条入口都**不支持流式**：请求体出现 `stream: true` 直接返回 `400`。

这两条入口（以及 `decision` 路由策略发起的内部决策调用）**不接入**限流；只有
`/v1/chat/completions`、`/v1/messages`、`/v1/responses` 与 `/v1/embeddings` 接入。

#### 请求：OpenAI Decisions 形态

```bash
curl -X POST http://127.0.0.1:8080/v1/decisions \
  -H "Authorization: Bearer sk-xxx" -H "Content-Type: application/json" \
  -d '{"model":"luna","input":"Customer wrote: I was charged twice.",
       "questions":[{"type":"predicate","name":"is_refund","instructions":"Refund request?"},
                    {"type":"choice","name":"dept","instructions":"Team?",
                     "choices":[{"value":"billing"},{"value":"technical"}]},
                    {"type":"score","name":"frustration","instructions":"How angry?",
                     "levels":[{"label":"calm"},{"label":"angry"}]}]}'
```

| 字段 | 规则 |
|------|------|
| `model` | 必填，必须是该密钥绑定的模型名 |
| `input` | 必填；字符串，或 `{role, content}` 消息数组（content 为字符串或 `input_text` / `input_image` part） |
| `questions` | 1..128 项；`type` 为 `predicate` / `choice` / `score` / `box`；`name` 缺省按序号 |
| `questions[].choices` | 2..255 项，`value` 为字符串或布尔，且互不重复 |
| `questions[].levels` | 2..10 项，`label` 必填 |
| `safety_identifier` | 可选；仅在 `openai-decisions` 上游生效，落到 `systemone` 上游返回 400 |

#### 请求：System One 形态

```bash
curl -X POST http://127.0.0.1:8080/v1/systemone \
  -H "Authorization: Bearer sk-xxx" -H "Content-Type: application/json" \
  -d '{"model":"jev","state":"Customer wrote: I was charged twice.",
       "questions":{"is_refund":{"type":"noul","instructions":"Refund request?"},
                    "dept":{"type":"choice","instructions":"Team?","criteria":{"billing":"","technical":""}},
                    "frustration":{"type":"score","instructions":"How angry?","criteria":["calm","angry"]}}}'
```

| 字段 | 规则 |
|------|------|
| `state` | 必填；字符串、对象或数组 |
| `questions` | 对象，1..128 个 key（**key 的顺序即答案顺序**）；`type` 为 `noul` / `choice` / `score` / `box` |
| `questions[].criteria` | choice：1..255 个 key；score：1..10 个字符串 |
| `images` / `assets` | 可选；`assets` 无法翻译到 `openai-decisions` 上游，跨协议时返回 400 |

两种入口的 `type` 互不通用：在 `/v1/decisions` 上写 `noul`、在 `/v1/systemone` 上写
`predicate` 都会返回 400，并提示应使用的等价类型。

#### 响应

响应永远与**入口**协议一致：

- `/v1/decisions`：`answers` 为数组，顺序与请求 `questions` 一致，每项带 `name` 与 `type`；
- `/v1/systemone`：`answers` 为对象，key 与请求 `questions` 一致。

两边都保留上游 `usage`（`input_tokens` / `output_tokens` / `total_tokens`）。上游拒答时：
OpenAI 入口返回 `{"type":"refusal","name":...}`；System One 上游的 422 `decision_refused`
原样透传到客户端。

#### 跨协议映射

| 概念 | OpenAI Decisions | System One |
|------|------------------|------------|
| 上下文 | `input`（字符串或消息数组） | `state`；消息数组按 `\n\n` 拍平成字符串 |
| 二元判断 | `predicate` → `probability` | `noul` → `noul` |
| 多选 | `choices[{value,description}]`（value 可为布尔） | `criteria{key: description}`（key 恒为字符串） |
| 打分 | `levels[{label,description}]` | `criteria: [label, ...]` |
| 框选 | `box` | `box` |

有损字段一律 400，不静默丢弃：`assets`（→ OpenAI）、`safety_identifier`（→ System One）、
`input` 里非 `user` / `system` / `developer` 角色的消息。

#### 用量计费

决策模型的 `ai_model.billing_mode` 默认 `input_only`：用量表记
`completion_tokens = 0`、`total_tokens = prompt_tokens`，响应体里的 `usage` 仍是上游原值。
显式设成 `per_token` 时按上游返回值如实记账。

## 3. 管理面

所有 `/admin/*` 路由都要求 `Authorization: Bearer <ADMIN_TOKEN>`，且该 token 属于
`role=admin` 用户。路径 `{id}` 必须为正整数；非数字或 0 返回
`400 invalid <model|credential|key|user|group|webhook|service model|target> id`。目标不存在返回
`404 <model|credential|key|user|group|webhook|service model|target> not found`。

`401` 与 `403` 的语义见附录「鉴权失败语义」。

上游模型（§3.1）与下游服务模型（§3.11）是同一张 `ai_model` 表的两类行，由 `model_type`
（`up` | `down`）区分，并经由两条按它过滤的资源路径提供。`ai_model.protocol_type` 保存上游
协议值（原字段名 `model_type`）；管理面模型响应把它输出为 `protocol_type`，并带只读的 `kind`。

### 3.1 上游模型

**上游供应商模型**是一行可直连的上游部署：供应商 + 单凭据 + 单上游 `model_id`；它与下游服务模型
（§3.11）共用同一张 `ai_model` 表，由 `model_type` 区分（上游行 `up`，下游行 `down`），一行
只能是其一。管理面保留两条资源路径（`/admin/provider-models` 与 `/admin/service-models`），各自
按 `model_type` 过滤同一张表。模型对象的字段（`/admin/provider-models*` 路由返回 `kind: "up"` 的行）：

| 字段 | 类型 | 说明 |
|------|------|------|
| `id` | integer | 服务端分配。 |
| `kind` | string | 只读资源种类：本资源为 `up`（§3.11 的下游服务模型响应返回 `down`）。两者共用 `ai_model`。 |
| `provider` | string | 自由标签。 |
| `model_id` | string | 发给上游的模型标识。 |
| `model_name` | string | 展示名。 |
| `url` | string | 上游基础地址。 |
| `credential_id` | integer | 引用的凭据 ID；`0` 表示未引用。 |
| `protocol_type` | string | 上游协议（`ai_model.protocol_type`，原 `model_type`）：`openai-completions`、`anthropic-messages`、`openai-responses`、`openai-decisions`、`systemone`、`gemini-generate-content` 或 `openai-embeddings`。同时决定 `url` 的拼接方式（见 §8「运行须知」）。 |
| `billing_mode` | string | 计费口径：`per_token`（默认，如实记账）或 `input_only`（completion 记 0）。决策类 `protocol_type` 与 `openai-embeddings` 创建时缺省为 `input_only`。 |
| `custom_http_headers` | object \| null | 允许透传的头（字符串值）。 |
| `compat_options` | object | `/v1/responses` 的模型兼容选项（见 §2 `POST /v1/responses`「模型兼容选项」）；未配置时为 `{}`。 |
| `quota_day` | integer | 模型级日 token 配额；`-1` 表示不限。 |
| `rpm_limit` | integer | 该上游模型的每分钟请求数；`0` = 不限。计入独立的一组 60 秒桶（见 §2「429 限流」）。 |
| `tpm_limit` | integer | 该上游模型的每分钟 token 数；`0` = 不限。准入时预留、请求结束时按真实用量结算。 |
| `enabled` | bool | 禁用后立即不可路由。 |
| `currency` | string | 计价币种（ISO 4217）。`""` 表示未配置，该模型不参与金额记账（见 §3.10「计费与金额」）。 |
| `enable_peak_pricing` | bool | 峰谷定价开关（默认 `false`）。关闭时时段维度固定为 `""`，只使用基础价与 `period=""` 的通配费率行（忽略 `peak` / `offpeak` 行）。 |
| `use_upstream_cost` | bool | 是否优先采信上游自报的 `usage.cost`（默认 `true`）。开启且上游自报 `cost > 0` 时直接采用，不再按价目自算。 |
| `context_window` | integer | 上下文窗口 token 数；`0` 表示未配置。纯能力声明，经 `GET /v1/models` 下发。 |
| `max_output_tokens` | integer | 模型单次最多能产出的 token 数；`0` 表示未配置。纯能力声明，经 `GET /v1/models` 下发，**不参与任何强制逻辑**（输出上限只由密钥级 `max_tokens` 决定）。 |
| `supports_image` | bool | 是否支持图片输入。纯能力声明，不拦截含图请求。 |
| `effort_levels` | string[] | 支持的 `reasoning_effort` 等级，按阶梯升序归一化（`none`、`minimal`、`low`、`medium`、`high`、`xhigh`、`max`）；`[]` 表示未配置。纯能力声明，不按等级校验请求。 |
| `current_price` | object \| null | 当前生效的价目快照（`effective_at` 不晚于当前时刻的最新一条）；无价目时为 `null`。形状同价目行（含 `base` 与 `rates`，见 §3.10）。单模型读取、列表与模型组接口均会填充，包括 `GET /admin/provider-models`。 |
| `created_at` / `updated_at` | string | RFC 3339 时间戳。 |

`api_key` **绝不**出现在任何响应中：上游模型行不保存密钥。上游密钥从 `credential_id`
的凭据首条 header 密钥实时解析（§3.2）；凭据缺失、禁用或解密失败使该候选在数据面不可用
（`slog.Warn`，顺延下一个候选）。

创建上游模型时会为它的 `(provider, model_id)` 模型组确保一个**自动创建的服务模型**，并把
组内变体作为 `auto_created=true` 的 `global` 关联边挂到它下面（见 §3.11「自动创建的服务模型」）。
创建模型组、新增变体时同样会执行该 ensure。通过 `PUT /admin/provider-models/{id}` 修改
`provider` / `model_id` 按 §3.11 的重命名规则维护自动归属（旧身份仍有其他行时旧组保留自动
实例、只把该行改挂目的地实例；最后一行重命名迁移归属键；目的地 key 冲突时改挂既有目的地
实例并保留旧实例、记录 warning）。删除模型行或变体行时，先清理它自己的
`auto_created=true` 关联边；剩余手工边仍以 `409` 拒绝删除，此情形下自动服务模型保留。
否则若自动服务模型（`auto_key` 非空）的候选边归零且无其他路由以其为候选目标，则在同一事务内
级联删除该自动服务模型及其附属数据（详见 §3.11）。

#### POST /admin/provider-models

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|------|------|------|--------|------|
| `provider` | string | 否 | `""` | |
| `model_id` | string | **是** | — | 去空白后必须非空。 |
| `model_name` | string | 否 | `""` | |
| `url` | string | **是** | — | 去空白后必须非空。 |
| `credential_id` | integer | 否 | `0` | 必须引用存在的凭据，否则 `400 credential <id> not found`。 |
| `model_type` | string | **是** | — | 新上游行的协议值（写入 `ai_model.protocol_type`；**响应**字段为 `protocol_type`）。必须为 `openai-completions`、`anthropic-messages`、`openai-responses`、`openai-decisions`、`systemone`、`gemini-generate-content` 或 `openai-embeddings`。 |
| `billing_mode` | string | 否 | 按 `protocol_type` 推 | `per_token` 或 `input_only`；决策类模型缺省为 `input_only`。 |
| `custom_http_headers` | object | 否 | 无 | 字符串值的 JSON 对象；`null` 存为空值。 |
| `compat_options` | object | 否 | `{}` | 严格校验：未知字段或越界取值返回 `400`，文案指明字段（如 `compat_options.responses_route must be one of: chat, messages`）。 |
| `quota_day` | integer | 否 | `-1` | |
| `rpm_limit` | integer | 否 | `0` | 该上游模型的每分钟请求数；`0` = 不限。负值 → `400 rpm_limit must not be negative`。 |
| `tpm_limit` | integer | 否 | `0` | 该上游模型的每分钟 token 数；`0` = 不限。负值 → `400 tpm_limit must not be negative`。 |
| `enabled` | bool | 否 | `true` | |
| `currency` | string | 否 | `""` | 计价币种，ISO 4217 三位字母（大小写不敏感，归一为大写）。否则返回 `400 currency must be a 3-letter ISO 4217 code`。 |
| `enable_peak_pricing` | bool | 否 | `false` | |
| `use_upstream_cost` | bool | 否 | `true` | |
| `context_window` | integer | 否 | `0` | 必须 `>= 0`，否则 `400 context_window must not be negative`。 |
| `max_output_tokens` | integer | 否 | `0` | 必须 `>= 0`，否则 `400 max_output_tokens must not be negative`。 |
| `supports_image` | bool | 否 | `false` | |
| `effort_levels` | string[] | 否 | `[]` | 未知取值或重复取值返回 `400`。大小写不敏感，按阶梯升序落库。 |

```bash
curl -X POST http://127.0.0.1:8080/admin/provider-models \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "provider": "zhipu",
    "model_id": "glm-5.1",
    "model_name": "GLM-5.1",
    "url": "https://open.bigmodel.cn/api/paas/v4",
    "credential_id": 1,
    "model_type": "openai-completions",
    "quota_day": -1,
    "enabled": true
  }'
```

响应 `201 Created` —— 上述模型对象。自动服务模型及 `auto_created=true` 关联边在同一事务内
写入；若默认名与既有服务模型冲突，创建仍成功，自动 ensure 跳过并记录 warning（见 §3.11）。

| 状态码 | 条件 |
|--------|------|
| 201 | 已创建。 |
| 400 | JSON 非法；`model_id` 为空；`url` 为空；`model_type` 非法；`custom_http_headers` 格式错误；`credential_id` 不存在；`rpm_limit` / `tpm_limit` 为负（`... must not be negative`）。 |
| 401 / 403 | 鉴权 / 授权失败。 |
| 500 | 数据库错误。 |

#### GET /admin/provider-models

响应 `200 OK`：

```json
{"models": [ /* 模型对象 */ ]}
```

无模型时数组为 `[]`。每个模型对象的 `current_price` 都会填充（当前生效的快照，或 `null`），与单模型读取一致。

#### GET /admin/provider-models/{id}

响应 `200 OK` —— 单个模型对象；不存在时 `404 model not found`。

#### PUT /admin/provider-models/{id}

局部更新：只修改请求体中出现的字段（未出现的不动）。
修改 `provider` 和/或 `model_id` 按 §3.11 的自动归属规则处理：旧身份仍有其他行时旧组保留
自动实例、只把该行改挂目的地实例；最后一行重命名迁移归属键（保留实例名与已有边）；目的地
key 已被占用时由既有目的地实例接管该行并保留旧实例、记录 warning。

| 字段 | 类型 | 说明 |
|------|------|------|
| `provider` | string | |
| `model_id` | string | 为空返回 `400`。 |
| `model_name` | string | |
| `url` | string | 为空返回 `400`。 |
| `credential_id` | integer | `> 0` 必须引用存在的凭据；`0` 解除引用。 |
| `model_type` | string | 协议值（请求字段名；落库到 `ai_model.protocol_type`）。必须是合法枚举。 |
| `custom_http_headers` | object \| null | 对象则替换；`null` 清空。 |
| `compat_options` | object \| null | 对象则整体替换；`null` 或 `{}` 清空；校验同创建。 |
| `quota_day` | integer | |
| `rpm_limit` | integer | `>= 0`；`0` = 不限。负值 → `400 rpm_limit must not be negative`。 |
| `tpm_limit` | integer | `>= 0`；`0` = 不限。负值 → `400 tpm_limit must not be negative`。 |
| `enabled` | bool | |
| `currency` | string | ISO 4217 三位字母；`""` 清除计价币种。改动后立即失效该模型的计价缓存，且不改写已记账的历史行。 |
| `context_window` | integer | `>= 0`。 |
| `max_output_tokens` | integer | `>= 0`；`0` 清除模型级上限（密钥级上限仍生效）。 |
| `supports_image` | bool | |
| `effort_levels` | string[] | 整体替换；`[]` 清除。校验同创建。 |
| `enable_peak_pricing` | bool | |
| `use_upstream_cost` | bool | |

```bash
curl -X PUT http://127.0.0.1:8080/admin/provider-models/1 \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"enabled": false}'
```

响应 `200 OK` —— 更新后的模型对象。

| 状态码 | 条件 |
|--------|------|
| 200 | 已更新。 |
| 400 | JSON 非法；`model_id`/`url` 为空；`model_type` 非法；`custom_http_headers` 格式错误；`credential_id` 不存在；`rpm_limit` / `tpm_limit` 为负（`... must not be negative`）；id 非法；跨 chat/decision 族改 `model_type`（协议）而该模型仍被下游服务模型的**手工**关联边（`auto_created=false`）引用（`upstream model is a target of N service model(s); detach it before changing model_type family`）。自动创建边不阻塞。 |
| 404 | 模型不存在。 |

#### DELETE /admin/provider-models/{id}

删除上游模型。同一事务内先清理由自动创建流程产生的关联边（`auto_created=true`）；若仍有
**手工**关联边引用该行，则什么都不删并返回 `409`，需先解除这些手工边。若删边后某个自动创建的
服务模型（`auto_key` 非空）的候选边归零、且没有其他路由以其为候选目标，则在同一事务内**级联
删除**该自动服务模型及其附属数据（密钥绑定、密钥级模型限流、`scope=model` 护栏绑定）；手工创建的
服务模型（`auto_key` 为空）不在此列。

删除会在同一事务内**级联**清理该模型的价目快照与费率行，即使历史 `llm_usage_logs.price_id`
引用了这些快照；用量明细行与 `ai_model_price_corrections` 纠错审计行保留。直接调用
`DELETE /admin/model-prices/{id}` 仍保留 `409` 已计费用量保护。

响应 `200 OK`：

```json
{"ok": true}
```

| 状态码 | 条件 |
|--------|------|
| 200 | 已删除；价目快照与费率行在同一事务内级联删除（即使有历史用量引用；用量与纠错审计行保留）。 |
| 400 | id 非法。 |
| 404 | 模型不存在。 |
| 409 | `provider model is referenced by N service model target(s); detach them before deleting`（自动边已排除后统计的剩余手工边）。 |

#### POST /admin/provider-models/{id}/connectivity

以最小请求（单条 user 消息，要求模型只回一个 `hello`，`max_tokens=8`）探测上游，验证地址可达、凭据有效且模型可调用。

**探测结果一律以 HTTP `200` 返回**，成功/失败体现在 body 的 `ok`：

| Body | 含义 |
|------|------|
| `{"ok": true, "latency_ms": N, "reply": "hello", "upstream_id": "…", "upstream_model": "…"}` | 成功。`latency_ms` 是完整往返毫秒数（读完响应体才计时，不是收到响应头就停），取整且至少为 `1`；`reply` 为上游真实返回的助手文本；`upstream_id`/`upstream_model` 是上游自报的请求 id 与模型名，便于和上游日志对齐。 |
| `{"ok": false, "error_kind": "…", "message": "…"}` | 失败。`error_kind` 为封闭枚举，`message` 为人类可读原因。 |

`error_kind` 取值：

| 取值 | 原因 |
|------|------|
| `network_unreachable` | DNS/连接/TLS/超时，或被 SSRF 拦截（默认兜底项）。 |
| `invalid_api_key` | 上游拒绝凭据。 |
| `forbidden` | 上游禁止该请求。 |
| `rate_limited` | 上游对探测限流。 |
| `upstream_server` | 上游返回 5xx。 |
| `upstream_client` | 上游返回其它 4xx。 |

模型没有 `credential_id` 引用时，探测不会发送 `Authorization` 头；上游若因此回 401，
`error_kind` 仍是 `invalid_api_key`，但 `message` 末尾会补一句
`no upstream API key is configured for this model ...`，提示这是本地未配置密钥而非密钥填错。
空密钥本身不判失败（本地 Ollama / vLLM 等常无需鉴权）。

出站请求复用数据面一致的 SSRF 防护：私网/回环上游默认放行，启动加
`-allow-private-upstreams=false` 收紧为严格模式，收紧后才会被拦截并归类为
`network_unreachable`。上游密钥从凭据首条 header 密钥实时解析；解析失败属服务端配置问题，
按 `500` 返回而非探测结果。

仅路径 id 非法（`400`）与模型不存在（`404`）走统一错误体。

| 状态码 | 条件 |
|--------|------|
| 200 | 探测完成（无论 `ok` 真假）。 |
| 400 | id 非法。 |
| 404 | 模型不存在。 |
| 500 | 凭据/密钥解析失败。 |

#### POST /admin/provider-models/discover

用一把密钥向上游查询可用模型 ID，供管理界面列出候选模型，避免手工抄写 `model_id`。

请求体：

| 字段 | 类型 | 说明 |
|------|------|------|
| `model_type` | string，必填 | `openai-completions`、`anthropic-messages` 或 `gemini-generate-content`。 |
| `url` | string，必填 | 与 `model.url` 语义一致：`openai-completions` 是带 `/v1` 的 base，`anthropic-messages` 是 host。 |
| `api_key` | string，可选 | 直接使用（适用于尚未落库的新密钥）；保留兼容。 |
| `credential_id` | number，可选 | 改用已保存凭据的第一个 header 密钥；`0` 表示不使用凭据。 |

两种密钥来源都是可选的；同时给时以 `api_key` 为准。当 `api_key` 为空且 `credential_id` 为 `0`（或未传）时，以匿名请求上游 `/models`，不发送 `Authorization` 头。

返回沿用连通性探测的口径：一律 HTTP `200`，成功/失败体现在 body：

| Body | 含义 |
|------|------|
| `{"ok": true, "models": ["gpt-4o", …]}` | 上游 `/models` 返回的模型 ID 列表。 |
| `{"ok": false, "error_kind": "…", "message": "…"}` | `error_kind` 与连通性探测同一枚举。 |

成功时还会返回 `model_info`：解析后的能力真值形状数组（`id`，以及可选的 `name`、
`context_window`、`max_output_tokens`、`supports_image`、`effort_levels`、`mode`），与 `models` 一一对应、
顺序一致；只包含上游确实声明过的字段，上游只给 id 时每项也只有 `id`。`models` 仍是
`string[]`，失败响应不变。解析器同时接受 DeepSeek 标准格式、能力字段格式以及
OpenAI / Anthropic / Gemini 的老形状，把各路别名归一到这一套字段。

`mode` 取自上游模型项的 `mode`（别名优先级 `mode` > `model_info.mode` > `architecture.mode`），
只保留 `chat` / `embedding` / `decisions` 三种；LiteLLM 的 `evaluation` 归一为 `decisions`，
缺失或未知值省略该字段（如 LiteLLM 返回的无 `mode` 模型）。新建供应商时，控制台按此字段自动
选择模型协议：`embedding` → `openai-embeddings`，`decisions` → `openai-decisions`，其余沿用
表单选择的协议。

出站请求复用数据面 SSRF 防护：私网/回环地址默认放行，启动加 `-allow-private-upstreams=false` 收紧后才会被拦截，归类为 `network_unreachable`。

| 状态码 | 条件 |
|--------|------|
| 200 | 探测完成（无论 `ok` 真假）。 |
| 400 | `model_type`/`url` 非法，或正数 `credential_id` 对应的凭据没有 header 密钥。 |
| 404 | 正数 `credential_id` 不存在。 |

#### 模型组

**模型组**是共享 `(provider, model_id)` 的一组上游 `ai_model` 行（`model_type='up'`）：一个逻辑上游模型可带一个或多个凭据/URL 变体。每个变体仍是一行普通的上游模型；下文 `{id}` 可以是组内任意一行的 ID，服务端按该行的 `(provider, model_id)` 解析整组。

**字段归属：**

- **模型级（组共享）字段** —— `model_name`、`model_type`、`billing_mode`、`custom_http_headers`、`compat_options`、`quota_day`、`rpm_limit`、`tpm_limit`、`currency`、`enable_peak_pricing`、`use_upstream_cost`、`context_window`、`max_output_tokens`、`supports_image`、`effort_levels` —— 每组只配置一次，并在同一事务内写入全部变体行。
- **变体级字段** —— `credential_id`、`url`、`enabled` —— 属于各自行；通过新增变体或 `PUT /admin/provider-models/{id}` 维护，组更新接口不会修改它们；`enabled` 也可在创建模型组时设置（作用于全部新建变体）。
- `provider` 与 `model_id` 是组身份，组更新接口不接收也不修改它们。

模型组的所有写操作都在单个事务内完成：要么全部变体成功，要么全部不生效。删除组会在同一事务内删除全部变体及其价目快照；只要有变体仍被下游服务模型的关联边引用，就整体拒绝。组价目的新增/删除/纠错同样事务性作用到每个变体；新增变体时对组加锁，串行化同组并发写，避免重复凭据校验被绕过。

##### POST /admin/provider-model-groups

按去重后的 `credential_ids` 每条创建一个变体。请求体字段与 `POST /admin/provider-models` 相同，只是用 `credential_ids` 取代 `credential_id`，其余字段应用到每个创建行。`model_id`、`url`、`model_type` 与 `credential_ids` 必填；`provider` 可选，缺省为空串 `""`。

`credential_ids` 必须是非空数组；重复 ID 去重并保留首次出现顺序；`0`（无凭据）不能与正数 ID 混用；每个正数 ID 必须引用存在的凭据（否则 `400 credential <id> not found`）。

响应 `201 Created`：

```json
{"models": [ /* 每个去重后的 credential_id 对应一个模型对象，顺序一致 */ ]}
```

该模型组的自动服务模型以及每个新建变体对应的 `auto_created=true` 关联边在同一事务内
ensure；名称冲突只跳过并告警（见 §3.11）。

| 状态码 | 条件 |
|--------|------|
| 201 | 已创建。 |
| 400 | JSON 非法；必填字段缺失/非法；`credential_ids` 为空；`0` 与真实凭据混用；凭据不存在。 |
| 401 / 403 | 鉴权 / 授权失败。 |
| 409 | 相同 `provider` 与 `model_id` 的模型组已存在。 |
| 500 | 数据库错误。 |

##### PUT /admin/provider-model-groups/{id}

在一个事务内把请求体里的模型级字段应用到组内全部变体，并返回更新后的整组。请求体接受与 `PUT /admin/provider-models/{id}` 相同的字段，但去掉 `provider`、`model_id`、`url`、`credential_id` 与 `enabled`（身份字段和变体级字段不在请求体中，也不会被修改）。当任一变体仍被下游服务模型的**手工**关联边（`auto_created=false`）引用时，跨 chat/decision 族修改 `model_type` 返回 `400`；自动创建边不阻塞。

响应 `200 OK`：

```json
{"models": [ /* 更新后的模型对象，均带 current_price */ ]}
```

| 状态码 | 条件 |
|--------|------|
| 200 | 已更新。 |
| 400 | JSON 非法；id 非法；字段取值非法；`custom_http_headers`/`compat_options` 格式错误；某变体仍被手工关联边引用时跨族改 `model_type`。 |
| 401 / 403 | 鉴权 / 授权失败。 |
| 404 | 模型/模型组不存在。 |
| 500 | 数据库错误。 |

##### DELETE /admin/provider-model-groups/{id}

在一个事务内删除组内全部变体及其全部价目快照与费率行。删除会**级联**清理，即使历史 `llm_usage_logs.price_id` 引用了这些快照；用量明细行与 `ai_model_price_corrections` 纠错审计行保留（直接调用 `DELETE /admin/provider-model-groups/{id}/prices/{price_id}` 与 `DELETE /admin/model-prices/{id}` 仍保留 `409` 已计费用量保护）。自动创建流程产生的关联边（`auto_created=true`）先被清理；只要任一变体仍被**手工**关联边引用，就不删除任何行并返回 `409 provider model is referenced by N service model target(s); detach them before deleting`。组删除后若某自动创建的服务模型（`auto_key` 非空）的候选边归零且没有其他路由以其为候选目标，则在同一事务内**级联删除**该自动服务模型及其附属数据。

响应 `200 OK`：

```json
{"ok": true}
```

| 状态码 | 条件 |
|--------|------|
| 200 | 已删除；全部变体、价目快照与费率行级联删除（用量与纠错审计行保留）。 |
| 400 | id 非法。 |
| 401 / 403 | 鉴权 / 授权失败。 |
| 404 | 模型/模型组不存在。 |
| 409 | 仍被一个或多个下游服务模型的关联边引用。 |
| 500 | 数据库错误。 |

##### POST /admin/provider-model-groups/{id}/prices

在一个事务内为组内每个变体追加同一条价目快照。请求体与 `POST /admin/provider-models/{id}/prices` 完全相同：`base` 四个 `*_nanos` 纳元十进制字符串必填，`rates[]` 可省略且每行 `amount_nanos` 必填，`peak_hours` 为 JSON 字符串，`effective_at` 必填（见 §3.10）。任一变体在该 `effective_at` 已有价目时返回 `409 a price for model <id> already exists at <RFC3339>`。

响应 `201 Created`：

```json
{"models": [ /* 整组模型对象，均带 current_price */ ]}
```

| 状态码 | 条件 |
|--------|------|
| 201 | 已为全部变体追加。 |
| 400 | JSON 非法；id 非法；价目字段非法。 |
| 401 / 403 | 鉴权 / 授权失败。 |
| 404 | 模型/模型组不存在。 |
| 409 | 该 `effective_at` 已有价目。 |
| 500 | 数据库错误。 |

##### DELETE /admin/provider-model-groups/{id}/prices/{price_id}

在一个事务内删除组内每个变体在 `price_id` 对应 `effective_at` 的价目快照及其费率行。`price_id` 必须属于组内某一行，否则返回 `404 price not found`。若任何 `llm_usage_logs` 行引用被删除的任一份快照，则不删除任何行并返回 `409 price snapshot has billed usage; correct it instead of deleting`。与这种直接删价不同，删除整个上游模型或模型组会级联删除价目快照/费率行而不再因引用拒绝，同时保留用量与纠错审计行。

响应 `200 OK`：

```json
{"ok": true}
```

| 状态码 | 条件 |
|--------|------|
| 200 | 整组已删除。 |
| 400 | id 或 `price_id` 非法。 |
| 401 / 403 | 鉴权 / 授权失败。 |
| 404 | 模型/模型组不存在，或价目不属于该组。 |
| 409 | 该 `effective_at` 的任一变体快照已被用量引用（`price snapshot has billed usage; correct it instead of deleting`）。 |
| 500 | 数据库错误。 |

##### POST /admin/provider-model-groups/{id}/prices/{price_id}/correct

在一个事务内纠错组内每个变体在 `price_id` 对应 `effective_at` 的价目快照，并重算引用任一快照的历史自算用量。请求体与 `POST /admin/model-prices/{id}/correct` 相同：必须显式给出 `peak_hours`、`base`（四个 `*_nanos` 字段全必填）与 `rates`（每行 `amount_nanos` 必填），且出现 `provider_model_id`、`currency` 或 `effective_at` 任一字段时返回 `400`。`price_id` 必须属于组内某一行，否则返回 `404 price not found`。重算语义与单快照纠错一致（见 §3.10），作用于组内全部变体快照；任一失败整体回滚，提交后失效各模型的计价缓存。

响应 `200 OK`：

```json
{"models": [ /* 整组模型对象，均带 current_price */ ], "affected_usage_count": 0, "skipped_upstream_count": 0, "resynced_usage_count": 0}
```

| 状态码 | 条件 |
|--------|------|
| 200 | 已整组纠错并重算。 |
| 400 | JSON 非法；id 或 `price_id` 非法；价目字段非法/缺失；带了不可变字段。 |
| 401 / 403 | 鉴权 / 授权失败。 |
| 404 | 模型/模型组不存在，或价目不属于该组。 |
| 500 | 数据库错误。 |

##### POST /admin/provider-model-groups/{id}/variants

在一个事务内为模型组新增一个凭据变体。新行复制目标行的全部模型级字段，复制代表行当前生效的价目快照（如有），`url` 省略/为空时缺省用代表行的 `url`。
新增变体同时会 ensure 该模型组的自动服务模型，并把新行挂为 `auto_created=true` 关联边（名称冲突跳过并告警，见 §3.11）。

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|------|------|------|--------|------|
| `credential_id` | integer | **是** | — | 必须引用存在的凭据；`0` 表示无凭据；不能与组内其它变体的 `credential_id` 重复。 |
| `url` | string | 否 | 代表行的 `url` | 空白时复制代表行的 `url`。 |
| `enabled` | bool | 否 | `true` | |

响应 `201 Created`：

```json
{"model": { /* 新建的变体，带 current_price */ }}
```

| 状态码 | 条件 |
|--------|------|
| 201 | 变体已创建。 |
| 400 | JSON 非法；id 非法；缺少 `credential_id`；凭据不存在。 |
| 401 / 403 | 鉴权 / 授权失败。 |
| 404 | 模型/模型组不存在。 |
| 409 | `a variant with this credential already exists in the model group`。 |
| 500 | 数据库错误。 |

### 3.2 凭据

上游凭据把一条或多条密钥组织在一起，由模型的 `credential_id` 引用。上游密钥只取凭据的首条
`location=header` 密钥，并在转发时实时解析（不使用快照）；模型行不保存 `api_key`。凭据缺失、
已禁用、解密失败或无 header 密钥时该候选不可用：网关会在候选之间绕过它尝试下一个，只有全部
候选都不可用时才返回 `500 internal server error`。

凭据对象的字段：

| 字段 | 类型 | 说明 |
|------|------|------|
| `id` | integer | 服务端分配。 |
| `name` | string | 去空白并忽略大小写后唯一。 |
| `description` | string | |
| `secrets` | array | 密钥项；`value` 恒为掩码。 |
| `enabled` | bool | 禁用后引用该凭据的候选在转发时不可用，网关会在候选间尝试下一个。 |
| `model_refs` | integer | 只读。引用该凭据的上游 `ai_model` 行（`model_type='up'`）数。 |
| `mcp_refs` | integer | 只读。引用该凭据的 `mcp_servers` 行数。 |
| `created_at` / `updated_at` | string | RFC 3339 时间戳。 |

密钥项对象：

| 字段 | 类型 | 说明 |
|------|------|------|
| `key` | string | 头名。 |
| `value` | string | 读取时掩码：长度 > 4 时保留首 2 + `*`*(n-4) + 末 2；更短时整体为 `*`。 |
| `location` | string | 仅支持 `header`；省略/空串会归一化为 `header`。 |

#### POST /admin/credentials

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|------|------|------|--------|------|
| `name` | string | **是** | — | 去空白后必须非空；去空白并忽略大小写后必须唯一，重名返回 `400 credential name already exists`。 |
| `description` | string | 否 | `""` | |
| `secrets` | array | 否 | 无 | 每项 `key` 必填；`location` 必须为 `header`。 |
| `enabled` | bool | 否 | `true` | |

```bash
curl -X POST http://127.0.0.1:8080/admin/credentials \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "zhipu-prod",
    "description": "生产上游密钥",
    "secrets": [{"key": "Authorization", "value": "Bearer <上游密钥>", "location": "header"}]
  }'
```

响应 `201 Created` —— 带掩码 `secrets` 的凭据对象。

| 状态码 | 条件 |
|--------|------|
| 201 | 已创建。 |
| 400 | JSON 非法；`name` 为空；`name` 重名（`credential name already exists`）；某条密钥 `key` 为空或 `location` 非 `header`。 |
| 500 | 数据库错误。 |

#### GET /admin/credentials

```json
{"credentials": [ /* 凭据对象，secrets 已掩码 */ ]}
```

#### GET /admin/credentials/{id}

响应 `200 OK` —— 单个凭据对象（secrets 掩码）；不存在时 `404 credential not found`。

#### PUT /admin/credentials/{id}

局部更新。

| 字段 | 类型 | 说明 |
|------|------|------|
| `name` | string | 为空返回 `400`。去空白后与当前名称不同时才校验唯一性（去空白并忽略大小写，排除自身），重名返回 `400 credential name already exists`。 |
| `description` | string | |
| `secrets` | array | 出现时**整体替换**；不传则该字段不动。 |
| `enabled` | bool | |

响应 `200 OK` —— 更新后的凭据对象。

#### DELETE /admin/credentials/{id}

删除凭据。若仍有模型或 MCP 服务器引用它，请求被拒绝并返回 `409`，message 含引用数量（`credential is referenced by N model(s); detach them before deleting` 或 `credential is referenced by N mcp server(s); detach them before deleting`）：

```json
{
  "error": {
    "message": "credential is referenced by 2 model(s); detach them before deleting",
    "type": "error",
    "code": 409
  }
}
```

请先解除引用（把模型的 `credential_id` 置 `0` 或改指其它凭据，并解除 MCP 服务器的引用）。

| 状态码 | 条件 |
|--------|------|
| 200 | 已删除（`{"ok": true}`）。 |
| 404 | 凭据不存在。 |
| 409 | 仍被一个或多个模型或 MCP 服务器引用。 |

### 3.3 密钥

数据面密钥（`sk-…`）归属于某个用户，并可绑定一组下游服务模型。

密钥对象的字段：

| 字段 | 类型 | 说明 |
|------|------|------|
| `id` | integer | 服务端分配。 |
| `name` | string | |
| `user_id` | integer | 属主用户 ID。 |
| `group_id` | integer | 可选分组，未设置时为 `0`。 |
| `proxy_token_prefix` | string | 展示前缀，形如 `sk-abcd1234…wxyz`。 |
| `max_tokens` | integer | 请求侧上限；`<= 0` 表示不限。 |
| `rpm_limit` | integer | 密钥整体的每分钟请求数；`0` = 不限。 |
| `tpm_limit` | integer | 密钥整体的每分钟 token 数；`0` = 不限。 |
| `model_rpm_limit` | object | 按下游模型的每分钟请求数，键为下游 `down` 行的 `ai_model.name`；只含非零项，未配置时为 `{}`。 |
| `model_tpm_limit` | object | 按下游模型的每分钟 token 数，键为下游 `down` 行的 `ai_model.name`；只含非零项，未配置时为 `{}`。 |
| `token_quota_rules` | string | 密钥级周期配额（规范化后的规则 JSON）；`""` = 无密钥级限制。用户面只读。 |
| `enabled` | bool | 禁用后数据面鉴权返回 `401`。 |
| `expires_at` | string / null | 可选有效期（RFC 3339，UTC）；`null` = 永不过期。 |
| `expired_at` | string / null | 首次因过期被拒绝的观测时间；`null` = 未发生。 |
| `created_at` / `updated_at` | string | RFC 3339 时间戳。 |
| `bindings` | array | 绑定视图（无绑定时为 `[]`）。 |
| `mcp_servers` | array | MCP 服务器授权视图（无授权时为 `[]`）；见下。 |
| `token` | string | **仅**在创建与 rotate 响应中出现。 |

绑定视图对象 —— 绑定只表达**可见性**（该密钥可调用哪些下游服务模型）；路由到哪个上游属于下游模型，
不属于绑定：

| 字段 | 类型 | 说明 |
|------|------|------|
| `service_model_id` | integer | 引用的下游服务模型 ID；`0` 为通配项。 |
| `name` | string | 下游服务模型 `name`；通配项为 `"*"`。 |
| `name_key` | string | 归一化匹配键。 |
| `display_name` | string | 展示名。 |
| `description` | string | 描述。 |
| `enabled` | bool | 下游服务模型是否启用。 |
| `context_window` | integer | 能力声明。 |
| `max_output_tokens` | integer | 能力声明。 |
| `supports_image` | bool | 能力声明。 |
| `effort_levels` | string | 能力声明（逗号分隔的升序等级）。 |

持有通配绑定的密钥，其 `bindings` 视图首位补出一个
`{service_model_id: 0, name: "*", enabled: true}` 项（其余字段为零值）；详情与列表响应一致。

MCP 授权视图对象（`mcp_servers[]`）：

| 字段 | 类型 | 说明 |
|------|------|------|
| `server_id` | integer | 引用的 MCP 服务器 ID。 |
| `name` | string | 服务器名；由服务器配置补出，请求侧只读。 |
| `prefix` | string | 工具名前缀；由服务器配置补出，请求侧只读。 |
| `allowed_tools` | array | 该服务器下允许的工具（上游原始名）；`[]` = 全部工具，仍受服务器级白/黑名单约束。 |

#### POST /admin/keys

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|------|------|------|--------|------|
| `name` | string | 否 | `""` | |
| `user_id` | integer | **是** | — | 必须引用存在的用户，否则 `400 user_id does not exist`。 |
| `group_id` | integer | 否 | `0` | |
| `max_tokens` | integer | 否 | `0` | `<= 0` 表示不封顶。 |
| `rpm_limit` | integer | 否 | `0` | 密钥整体的每分钟请求数；`0` = 不限。负值 → `400 rpm_limit must not be negative`。 |
| `tpm_limit` | integer | 否 | `0` | 密钥整体的每分钟 token 数；`0` = 不限。负值 → `400 tpm_limit must not be negative`。 |
| `model_rpm_limit` | object | 否 | `{}` | 下游模型名（`down` 行的 `ai_model.name`）→ 每分钟请求数的映射；该模型的 `0` = 不限。负值、空键、未知下游名均返回 `400`。 |
| `model_tpm_limit` | object | 否 | `{}` | 下游模型名（`down` 行的 `ai_model.name`）→ 每分钟 token 数的映射；该模型的 `0` = 不限。负值、空键、未知下游名均返回 `400`。 |
| `token_quota_rules` | string | 否 | `""` | 密钥级周期配额（规则数组 JSON，会做校验与规范化）。`""` = 无密钥级限制；`"[]"` = 显式不限。 |
| `expires_at` | string | 否 | `null` | RFC 3339 时间戳；缺省/`null` = 永不过期。无法解析时报 `400 expires_at must be an RFC3339 timestamp`。 |
| `bindings` | array | 否 | 无 | 见下。 |

每个绑定对象：

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `service_model_id` | integer | **是** | `> 0` 且引用存在的下游服务模型，或为 `0` 表示所有已启用下游模型（含以后新增的）；`0` 必须独占。 |

`bindings` 是下游服务模型 ID 的**集合**：`[]` 表示不可调用任何模型；`0` 是独占的通配哨兵，
表示所有已启用下游模型（含以后新增的），运行时按通配解析，不能与其它 ID 混用或重复。
重复 ID 返回 `duplicate service model binding: service_model_id N`（含 `N=0`），`0` 与正 ID
混用返回 `service_model_id 0 must be exclusive`。
没有 `role`、`sort_order` 或绑定级 `api_key`。

注意：每用户 `settings.user_key_limit` 只作用于自助接口（§4.4），**不**约束管理面创建的密钥。

```bash
curl -X POST http://127.0.0.1:8080/admin/keys \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "team-a default",
    "user_id": 2,
    "group_id": 0,
    "max_tokens": 8192,
    "bindings": [
      {"service_model_id": 1},
      {"service_model_id": 2}
    ]
  }'
```

响应 `201 Created` —— 密钥对象，其 `token` 字段为一次性明文（`sk-…`）。除 rotate 外这是唯一一次返回。

| 状态码 | 条件 |
|--------|------|
| 201 | 已创建。 |
| 400 | JSON 非法；`user_id` 不存在；`service_model_id` 不存在；绑定重复（`duplicate service model binding: service_model_id N`）；`0` 与正 ID 混用（`service_model_id 0 must be exclusive`）；限流值为负（`rpm_limit must not be negative` / `tpm_limit must not be negative` / `model_rpm_limit must not be negative` / `model_tpm_limit must not be negative`）；映射键为空（`model_rpm_limit key must not be empty`）；未知下游名（`unknown service model "…"`）。 |
| 401 / 403 | 鉴权 / 授权失败。 |
| 500 | 数据库错误。 |

#### GET /admin/keys

响应 `200 OK`：

```json
{"keys": [ /* 密钥对象，不含 token */ ]}
```

#### GET /admin/keys/{id}

响应 `200 OK` —— 单个密钥对象（无 `token`）；不存在时 `404 key not found`。

#### PUT /admin/keys/{id}

局部更新。

| 字段 | 类型 | 说明 |
|------|------|------|
| `name` | string | |
| `max_tokens` | integer | |
| `rpm_limit` | integer | `>= 0`；`0` = 不限。负值 → `400 rpm_limit must not be negative`。 |
| `tpm_limit` | integer | `>= 0`；`0` = 不限。负值 → `400 tpm_limit must not be negative`。 |
| `model_rpm_limit` | object | 出现时**按指标整体替换**所有下游模型的 RPM 上限；`{}` 清空。映射键为下游模型名（`down` 行的 `ai_model.name`），值 `>= 0`（`0` = 不限）；不传则不变。 |
| `model_tpm_limit` | object | 出现时**按指标整体替换**所有下游模型的 TPM 上限；`{}` 清空。映射键为下游模型名（`down` 行的 `ai_model.name`），值 `>= 0`（`0` = 不限）；不传则不变。 |
| `token_quota_rules` | string | `""` 清除密钥级配额；否则必须是合法规则数组（会做校验与规范化）。 |
| `enabled` | bool | |
| `expires_at` | string / null | RFC 3339 值 = 设置新有效期（并清空 `expired_at`）；显式 `null` = 两者都清除；其余非法值为 `400`。 |
| `bindings` | array | 出现时**整体替换**；`[]` 清空（不可调用任何模型）。`[{service_model_id: 0}]` 设为通配（所有已启用下游模型，含以后新增的），且 `0` 必须独占；重复或混用同样返回 `400`。不传则保持原绑定。 |
| `mcp_servers` | array | 出现时**整体替换**该密钥的 MCP 服务器授权；`[]` 清空。不传则不改动。各项只需 `server_id` 与 `allowed_tools`，`name` / `prefix` 被忽略。引用不存在的服务器返回 `400 mcp server not found`。 |

`user_id` 与 `group_id` 不可更新。

```bash
curl -X PUT http://127.0.0.1:8080/admin/keys/1 \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"enabled": false, "bindings": []}'
```

响应 `200 OK` —— 更新后的密钥对象（无 `token`）。

| 状态码 | 条件 |
|--------|------|
| 200 | 已更新。 |
| 400 | JSON 非法；绑定集合非法；MCP 授权集合非法或引用不存在的服务器；`model_rpm_limit` / `model_tpm_limit` 含负值、空键或未知下游名（`... must not be negative`、`model_..._limit key must not be empty`、`unknown service model "…"`）；id 非法。 |
| 404 | 密钥不存在。 |

#### DELETE /admin/keys/{id}

删除密钥及其绑定。响应 `200 OK`：

```json
{"ok": true}
```

#### POST /admin/keys/{id}/rotate

换发新的 `sk-` 凭据，旧凭据立即失效。密钥的绑定与设置保留。

响应 `200 OK` —— 带一次性 `token` 的密钥对象。

| 状态码 | 条件 |
|--------|------|
| 200 | 已 rotate。 |
| 400 | id 非法。 |
| 404 | 密钥不存在。 |

### 3.4 用户

用户持有访问 token（`gk-…`），用于管理面（`role=admin` 时）与用户面鉴权。

用户对象的字段：

| 字段 | 类型 | 说明 |
|------|------|------|
| `id` | integer | 服务端分配。 |
| `name` | string | |
| `role` | string | `admin` 或 `user`。 |
| `group_id` | integer | 未设置时为 `0`。 |
| `api_token_prefix` | string | 展示前缀。 |
| `enabled` | bool | 禁用后鉴权返回 `401`。 |
| `created_at` / `updated_at` | string | RFC 3339 时间戳。 |
| `token` | string | **仅**在创建与 rotate 响应中出现。 |

#### POST /admin/users

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|------|------|------|--------|------|
| `name` | string | 否 | `""` | |
| `role` | string | 否 | `user` | 必须为 `admin` 或 `user`。 |
| `group_id` | integer | 否 | `0` | |
| `enabled` | bool | 否 | `true` | |

```bash
curl -X POST http://127.0.0.1:8080/admin/users \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"username": "alice", "role": "user", "group_id": 0}'
```

响应 `201 Created` —— 用户对象，其 `token` 为一次性明文（`gk-…`）。

| 状态码 | 条件 |
|--------|------|
| 201 | 已创建。 |
| 400 | JSON 非法；`role` 非法。 |
| 500 | 数据库错误。 |

#### GET /admin/users

响应 `200 OK`：

```json
{"users": [ /* 用户对象，不含 token */ ]}
```

没有单用户 `GET /admin/users/{id}` 端点。

#### PUT /admin/users/{id}

局部更新。

| 字段 | 类型 | 说明 |
|------|------|------|
| `name` | string | |
| `role` | string | 必须为 `admin` 或 `user`。 |
| `group_id` | integer | |
| `enabled` | bool | |

响应 `200 OK` —— 更新后的用户对象（无 `token`）；不存在时 `404 user not found`。

#### DELETE /admin/users/{id}

删除用户，并级联删除其密钥及绑定。历史用量日志保留。

响应 `200 OK`：

```json
{"ok": true}
```

#### POST /admin/users/{id}/rotate

换发新的访问 token，旧 token 立即失效。

响应 `200 OK` —— 带一次性 `token` 的用户对象。

### 3.5 分组

分组承载 token 配额策略，用户通过 `user.group_id` 归属。数据面配额判定时，用户所属组的
策略是解析链的第一档（组策略 → 全局默认）。

分组对象的字段：

| 字段 | 类型 | 说明 |
|------|------|------|
| `id` | integer | 服务端分配。 |
| `name` | string | |
| `token_quota_rules` | string | 规则数组的 JSON **文本**。`""` 表示**未配置**（回退全局默认）；`"[]"` 表示显式不限；其余为规范化后的规则 JSON。 |
| `global_token_quota_rules` | string | 组级全局配额覆盖。`""` = 未配置（回退站点规则与 `global_quota_scope`）；`"[]"` = 显式不限；否则为组自身规则，且**固定按组计量**。 |
| `created_at` / `updated_at` | string | RFC 3339 时间戳。 |

#### POST /admin/user-groups

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|------|------|------|--------|------|
| `name` | string | 否 | `""` | |
| `token_quota_rules` | string | 否 | `""` | 省略/空串 = 未配置；否则必须是合法 JSON 数组（会做规则校验与规范化）。 |
| `global_token_quota_rules` | string | 否 | `""` | 可选的组级全局配额覆盖；校验同上。配置后（含 `"[]"`）该组按自身规则、以组用量判定。 |

```bash
curl -X POST http://127.0.0.1:8080/admin/user-groups \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"name": "team-a", "token_quota_rules": "[{\"mode\":\"day\",\"limit\":1000000}]"}'
```

响应 `201 Created` —— 分组对象。

| 状态码 | 条件 |
|--------|------|
| 201 | 已创建。 |
| 400 | JSON 非法；`token_quota_rules` 不是 JSON 数组或规则校验失败。 |
| 500 | 数据库错误。 |

#### GET /admin/user-groups

```json
{"user_groups": [ /* 分组对象 */ ]}
```

#### GET /admin/user-groups/{id}

响应 `200 OK` —— 单个分组对象；不存在时 `404 group not found`。

#### PUT /admin/user-groups/{id}

局部更新。

| 字段 | 类型 | 说明 |
|------|------|------|
| `name` | string | |
| `token_quota_rules` | string | 校验同创建。 |
| `global_token_quota_rules` | string | 校验同创建；`""` 清除组级覆盖。 |

响应 `200 OK` —— 更新后的分组对象。

#### DELETE /admin/user-groups/{id}

只删除分组本身，**不**级联用户/密钥。`group_id` 变为悬空的用户回退全局默认规则。

响应 `200 OK`：

```json
{"ok": true}
```

### 3.6 用量查询

#### GET /admin/usage/summary

聚合 token 用量。查询参数：

| 参数 | 类型 | 说明 |
|------|------|------|
| `group_by` | string | `date`（默认）、`model`、`key`、`user` 或 `group`。 |
| `start` / `end` | string | `YYYY-MM-DD`，按业务时区解释；`end` 含当日整天。 |
| `user_id` / `group_id` / `api_key_id` / `provider_model_id` / `service_model_id` | integer | 可选过滤。`provider_model_id` 是实际转发到的上游模型；`service_model_id` 是请求命中的下游服务模型。 |

```json
{
  "group_by": "date",
  "rows": [
    {
      "date": "2026-09-01T16:00:00Z",
      "prompt_tokens": 120,
      "completion_tokens": 40,
      "total_tokens": 160,
      "prompt_cache_read_tokens": 0,
      "prompt_cache_write_tokens": 0,
      "request_count": 3,
      "currency": "",
      "cost_vendor_nanos": "0",
      "cost_platform_nanos": "500000000"
    }
  ],
  "total_cost_platform_nanos": "500000000",
  "platform_currency": "CNY"
}
```

`date` 字段仅在 `group_by=date` 时出现。无数据时 `rows` 为 `[]`。

金额字段（口径详见 §3.10；金额字段都是十进制字符串，单位为纳元）：

| 字段 | 说明 |
|------|------|
| `cost_platform_nanos` | 结算币种金额（纳元，十进制字符串）。记账时刻已统一到 `platform_currency`，任何聚合维度都可相加。 |
| `cost_vendor_nanos` | 模型币种金额（纳元，十进制字符串）。**仅 `group_by=model` 时有意义**；其余维度可能跨币种、不可相加，恒为 `"0"`。 |
| `currency` | 本行金额的币种。仅 `group_by=model` 时唯一；其余维度取 `MAX(currency)`。 |
| `mixed_currency` | 本行跨越多个计价币种时出现且为 `true`；此时金额要按模型分别看。 |
| `total_cost_platform_nanos` / `platform_currency` | 信封级合计：当前返回各行结算金额之和（纳元，十进制字符串）及其币种。 |

#### GET /admin/usage/logs

逐请求用量明细，按时间倒序。接受与 `summary` 相同的时间区间与 id 过滤，外加 `page`
（默认 1）与 `page_size`（默认 50，上限 500）。

```json
{
  "logs": [
    {
      "id": 1,
      "api_key_id": 3,
      "user_id": 2,
      "group_id": 1,
      "provider_model_id": 1,
      "service_model_id": 2,
      "model": "glm-5.1",
      "provider": "zhipu",
      "prompt_tokens": 120,
      "completion_tokens": 40,
      "total_tokens": 160,
      "prompt_cache_read_tokens": 0,
      "prompt_cache_write_tokens": 0,
      "status_code": 200,
      "latency": 512,
      "currency": "CNY",
      "cost_vendor_nanos": "500000000",
      "cost_platform_nanos": "500000000",
      "created_at": "2026-09-01T16:00:00Z"
    }
  ],
  "total": 42,
  "page": 1,
  "page_size": 50
}
```

两者的错误：日期 / `group_by` / id 过滤非法返回 `400`；数据库错误返回 `500`。

#### GET /admin/usage/export

以文件流导出用量明细（字段与 `/admin/usage/logs` 一致）；过滤参数与 `logs` 同源；导出按批流式写出（不会整表载入内存）。

| 参数 | 类型 | 说明 |
|------|------|------|
| `format` | string | `csv`（默认）或 `json`；其余取值返回 `400 format must be csv or json`。 |
| `start` / `end` / `user_id` / `group_id` / `api_key_id` / `provider_model_id` / `service_model_id` | — | 语义同 `/admin/usage/logs`。 |

- `format=csv` → `text/csv` 附件，首行为表头（`id,api_key_id,user_id,group_id,provider_model_id,service_model_id,model,provider,prompt_tokens,completion_tokens,total_tokens,prompt_cache_read_tokens,prompt_cache_write_tokens,status_code,latency,cost_vendor_nanos,cost_platform_nanos,created_at`）。
- `format=json` → `{"logs": [ … ]}` 流式输出，行对象与 `logs` 一致（含 `cost_vendor_nanos`、`cost_platform_nanos` 与 `currency`）。

两种格式里的金额都是**整数纳元**的十进制数字串（CSV 列与 JSON 字段同名），单位与两列含义见 §3.10。

```bash
curl -OJ "http://127.0.0.1:8080/admin/usage/export?format=csv&start=2026-09-01" \
  -H "Authorization: Bearer <ADMIN_TOKEN>"
```

### 3.7 全局设置

全局设置以单行存储。

| 字段 | 类型 | 说明 |
|------|------|------|
| `default_token_quota_rules` | string | 规则数组的 JSON 文本，作用于无组策略的用户。 |
| `global_token_quota_rules` | string | 规则数组的 JSON 文本，即全局档。 |
| `global_quota_scope` | string | `site` 或 `group`，决定全局用量的统计口径。 |
| `user_key_limit` | integer | 每用户自助密钥数量上限，默认 `5`；`0` = 不限（见 §4.4）。 |
| `platform_currency` | string | 平台结算币种（ISO 4217 大写），默认 `CNY`。每笔请求的 `cost_platform_nanos` 按记账时刻汇率折算到该币种并定死。 |

#### GET /admin/settings

返回当前设置，首次访问时创建默认行。默认为 `"[]"`、`"[]"`、`site`、`5`、`CNY`。

```json
{
  "default_token_quota_rules": "[]",
  "global_token_quota_rules": "[]",
  "global_quota_scope": "site",
  "user_key_limit": 5,
  "platform_currency": "CNY"
}
```

#### PUT /admin/settings

局部更新。

| 字段 | 类型 | 说明 |
|------|------|------|
| `default_token_quota_rules` | string | 必须是合法 JSON **数组**（空串或 `null` 被拒绝）。 |
| `global_token_quota_rules` | string | 必须是合法 JSON 数组。 |
| `global_quota_scope` | string | 必须为 `site` 或 `group`。 |
| `user_key_limit` | integer | 必须 `>= 0`；`0` 表示不限。 |
| `platform_currency` | string | 必须是 ISO 4217 三位字母；空串被拒绝（结算币种没有「未配置」态）。大小写不敏感，落库为大写。改动只影响此后记账的请求。 |

```bash
curl -X PUT http://127.0.0.1:8080/admin/settings \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"global_quota_scope": "group", "user_key_limit": 10}'
```

响应 `200 OK` —— 完整的设置对象。

| 状态码 | 条件 |
|--------|------|
| 200 | 已更新。 |
| 400 | JSON 非法；规则不是 JSON 数组；scope 非法；`user_key_limit < 0`；`platform_currency` 非法。 |
| 500 | 数据库错误。 |

### 3.8 webhook

webhook 订阅用于接收出站事件。投递是异步且带签名的；确切语义见附录。

webhook 对象的字段：

| 字段 | 类型 | 说明 |
|------|------|------|
| `id` | integer | 服务端分配。 |
| `name` | string | |
| `url` | string | 接收端地址；必须为 `http` 或 `https`。 |
| `secret` | string | **恒为掩码**（只写不读回）。 |
| `event_types` | array | 订阅的事件类型；`[]` 表示订阅全部。 |
| `enabled` | bool | 禁用后不接收任何投递。 |
| `created_at` / `updated_at` | string | RFC 3339 时间戳。 |

#### POST /admin/webhooks

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|------|------|------|--------|------|
| `name` | string | 否 | `""` | |
| `url` | string | **是** | — | 必须能解析为带 host 的 `http`/`https` URL。 |
| `secret` | string | 否 | `""` | 用于签名投递（至多 256 字节）；绝不回读。 |
| `event_types` | array | 否 | `[]` | 非空字符串；`[]`（或省略）表示订阅全部。 |
| `enabled` | bool | 否 | `true` | |

```bash
curl -X POST http://127.0.0.1:8080/admin/webhooks \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"name": "siem", "url": "https://example.com/hooks/llm",
       "secret": "<HMAC_SECRET>", "event_types": ["quota.exceeded"]}'
```

响应 `201 Created` —— webhook 对象；`secret` 为掩码。

| 状态码 | 条件 |
|--------|------|
| 201 | 已创建。 |
| 400 | JSON 非法；URL 非法；`event_types` 含空串。 |
| 500 | 数据库错误。 |

#### GET /admin/webhooks

```json
{"webhooks": [ /* webhook 对象，secret 已掩码 */ ]}
```

#### GET /admin/webhooks/{id}

响应 `200 OK` —— 单个 webhook 对象（secret 掩码）；不存在时 `404 webhook not found`。

#### PUT /admin/webhooks/{id}

局部更新。

| 字段 | 类型 | 说明 |
|------|------|------|
| `name` | string | |
| `url` | string | 必须是合法 `http(s)` URL。 |
| `secret` | string | **空串表示保持不变**——该字段不可读回，因此也无法用空值清空。 |
| `event_types` | array | 整体替换订阅集合；`[]` 表示订阅全部。 |
| `enabled` | bool | |

响应 `200 OK` —— 更新后的 webhook 对象。

#### DELETE /admin/webhooks/{id}

响应 `200 OK`：

```json
{"ok": true}
```

#### GET /admin/webhooks/{id}/deliveries

该订阅的投递记录，按时间倒序分页（`page` 默认 1，`page_size` 默认 50，上限 500）。

| 字段 | 类型 | 说明 |
|------|------|------|
| `id` | integer | 投递 ID。 |
| `webhook_id` | integer | 所属订阅。 |
| `event_type` | string | 投递的事件类型。 |
| `status` | string | `pending`、`success` 或 `failed`。 |
| `attempts` | integer | 已尝试次数。 |
| `last_status` | integer | 最后一次尝试的 HTTP 状态码（网络错误为 `0`）。 |
| `last_error` | string | 最后一次尝试的错误文本。 |
| `created_at` / `updated_at` | string | RFC 3339 时间戳。 |

```json
{
  "deliveries": [
    {"id": 11, "webhook_id": 1, "event_type": "quota.exceeded", "status": "success",
     "attempts": 2, "last_status": 200, "last_error": "",
     "created_at": "2026-09-01T16:00:00Z", "updated_at": "2026-09-01T16:00:06Z"}
  ],
  "total": 1,
  "page": 1,
  "page_size": 50
}
```

### 3.9 导入

一次性导入存量数据（分组、用户、凭据、上游模型、下游模型、路由边与密钥）。这是唯一的**批量**写入入口——
每个实体另有各自的 `POST` 端点，`GET /admin/usage/export` 是用量明细导出，与本接口无关。

**处理顺序**固定为
`user_groups → users → credentials → provider_models → service_models → targets → auto service models → keys`：
后者可引用同一请求中先前创建的实体（上游模型按名字引用凭据、路由边引用下游名与上游模型、
密钥引用下游名）。`dry_run=true` 只做校验与计划，不写库。`auto service models` 步骤位于
显式 `service_models` 与 `targets` 之后：本次新建的每个 `(provider, model_id)` 模型组都会
ensure 其自动服务模型与 `auto_created=true` 关联边（见 §3.11），因此显式导入的同名服务模型
优先，自动 ensure 按 skipped 告警。

payload 的分节名（`provider_models[]`、`service_models[]`、`targets[]`、`keys[]`）是**导入契约**，
保持不变；合并后的 schema 下它们分别创建 `model_type='up'` / `model_type='down'` 的 `ai_model`
行与 `ai_model_targets` 边。

**幂等键** —— 已存在的实体记为 `skipped`，因此重跑同一份 payload 不会产生重复数据：

| 种类 | 幂等键 |
|------|--------|
| `user_groups` | `name` |
| `users` | `name` |
| `credentials` | `name` |
| `provider_models` | `(provider, model_id)`（up 行内） |
| `service_models` | `name_key`（由 `name` 归一化生成，down 行内） |
| `targets` | `(下游名 name_key, (provider, model_id), scope, scope_id)` —— 按上游**身份** `(provider, model_id)` 而不是数值 ID 做键，因此 `dry_run` 下新建行也能一致解析 |
| `keys` | `token`（哈希后比较） |

**同一份 payload 内**重复出现的条目按同一口径处理（第二条记为 `skipped`），因此 payload 里
出现重复是合法的。

自动服务模型及其 `auto_created` 关联边按本次新建的上游模型组维护，并在 `details` 中以
`service_model` / `target` 记录。名称键冲突时记一条 `service_model` 的 `skipped` 告警，
`message` 为 `auto service model skipped: name key already taken`（计入 `skipped`，不计入
`errors`）。`dry_run=true` 同样报告计划中的自动 `created` / `skipped` 明细，但不写库。

**请求体**

| 字段 | 类型 | 说明 |
|------|------|------|
| `dry_run` | bool | 只做计划，不写库。 |
| `user_groups[].name` | string | 必填。 |
| `user_groups[].token_quota_rules` | string | 可选；校验同 `/admin/user-groups`。 |
| `users[].username` | string | 必填。 |
| `users[].role` | string | `admin` 或 `user`；默认 `user`。 |
| `users[].group` | string | 分组**名**；空 = 不指定。必须能解析到库中/本次计划的分组。 |
| `credentials[].name` | string | 必填。 |
| `credentials[].description` | string | 可选。 |
| `credentials[].enabled` | bool | 可选；默认 `true`。 |
| `credentials[].secrets` | array | 与 `POST /admin/credentials` 同一形态与校验：`[{key, value, location}]`；`key` 必填，`location` 只支持 `header`（省略即 `header`）。value 加密落库、绝不回显。 |
| `provider_models[].provider` / `model_id` | string | `model_id` 必填；`(provider, model_id)` 为幂等键。 |
| `provider_models[].url` | string | 必填。 |
| `provider_models[].credential` | string | 凭据**名**；空 = 不引用凭据。必须能解析到库中/本次计划的凭据。 |
| `provider_models[].model_type` | string | 协议值（写入 `ai_model.protocol_type`）：`openai-completions`、`anthropic-messages`、`openai-responses`、`openai-decisions`、`systemone`、`gemini-generate-content` 或 `openai-embeddings`。 |
| `provider_models[].model_name` | string | 可选展示名。 |
| `provider_models[].quota_day` / `enabled` | integer / bool | 可选；默认 `-1` / `true`。 |
| `provider_models[].context_window` | integer | 可选能力声明；须 `>= 0`（校验同 `POST /admin/provider-models`），并复制到自动创建的服务模型。 |
| `provider_models[].max_output_tokens` | integer | 可选能力声明；须 `>= 0`，并复制到自动创建的服务模型。 |
| `provider_models[].supports_image` | bool | 可选能力声明；复制到自动创建的服务模型。 |
| `provider_models[].effort_levels` | array | 可选；校验与归一化同 `POST /admin/provider-models`，并复制到自动创建的服务模型。 |
| `provider_models[].compat_options` | object | 可选；校验同 `POST /admin/provider-models`。 |
| `service_models[].name` | string | 必填。对外下游名；`name_key` 由它派生。 |
| `service_models[].display_name` / `description` | string | 可选。 |
| `service_models[].enabled` | bool | 可选；默认 `true`。 |
| `service_models[].routing_strategy` | string | 必填；必须是已注册策略（见 `GET /admin/service-models/strategies`）。 |
| `service_models[].routing_strategy_args` | string | 策略私有配置 JSON；校验与规范化同 `POST /admin/service-models`。 |
| `service_models[].context_window` / `max_output_tokens` / `supports_image` / `effort_levels` | integer / integer / bool / array | 可选能力声明；仅供 `/v1/models` 展示，不参与网关强制。 |
| `targets[].service_model` | string | 下游**名**；必填且必须能解析。 |
| `targets[].provider` / `model_id` | string | 上游模型引用；必填且必须解析到库中/本次计划的上游行（`model_type='up'` 的 `ai_model`）。 |
| `targets[].scope` / `scope_id` | string / integer | 可选；默认 `global` / `0`。非 global 作用域必须给 `scope_id`。 |
| `targets[].priority` | integer | 可选；默认 `0`。同一作用域档内越小越先尝试。 |
| `targets[].enabled` | bool | 可选；默认 `true`。 |
| `keys[].token` | string | **明文**，必填。导入时哈希，明文不落库、不回显。 |
| `keys[].user` | string | 属主**名**，必填且必须可解析。 |
| `keys[].group` | string | 分组名；空 = 不指定。 |
| `keys[].name` / `max_tokens` | string / integer | 可选。 |
| `keys[].service_models` | array | 该密钥可调用的下游**名**；空 = 该密钥不能调用任何模型。同一条目内重复会被拒绝。 |

上游密钥**不**在模型行里：写进 `credentials[].secrets`，再由 `provider_models[].credential`
按名引用。

导入的关联边**没有 weight 字段**，也不能设置 `auto_created`；路由权重只存在于所属服务模型的
`routing_strategy_args`（见 §3.11），导入的手工边一律落为 `auto_created=false`。

**响应**

```json
{
  "dry_run": false,
  "summary": {"created": 7, "skipped": 1, "errors": 1},
  "details": [
    {"kind": "group", "ref": "team-a", "action": "created"},
    {"kind": "provider_model", "ref": "zhipu/glm-5.1", "action": "created"},
    {"kind": "target", "ref": "glm-5.1→zhipu/glm-5.1", "action": "created"},
    {"kind": "key", "ref": "[REDACTED]…wxyz", "action": "error", "message": "user not found: bob"}
  ]
}
```

- `details[].kind` 取值 `group` / `user` / `credential` / `provider_model` / `service_model` /
  `target` / `key`。
- `details[].action` 取值 `created` / `skipped` / `error`；错误时给出 `message`。
  自动创建同名冲突表现为 `service_model` 条目、`action=skipped`，并带 `message`
  （`auto service model skipped: name key already taken`）。
- `details[].ref` 只承载非敏感标识——名字、`provider/model_id`、
  `下游名→provider/model_id`（非 global 边追加 `@scope:scope_id` 后缀）、或 token 展示前缀，
  绝不含 token 明文，也绝不含密钥值。

单条失败会被记录且不中断其余条目；请求本身返回 `200`。导入的用户**不返回**访问 token
（内部生成随机 token 并丢弃明文）；需要时用 `POST /admin/users/{id}/rotate` 换发。

```bash
curl -X POST http://127.0.0.1:8080/admin/import \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{
    "dry_run": true,
    "user_groups": [{"name": "team-a", "token_quota_rules": "[{\"mode\":\"day\",\"limit\":1000000}]"}],
    "users": [{"username": "bob", "role": "user", "group": "team-a"}],
    "credentials": [{"name": "zhipu", "secrets": [{"key": "Authorization", "value": "Bearer <上游密钥>"}]}],
    "provider_models": [{"provider": "zhipu", "model_id": "glm-5.1", "url": "https://open.bigmodel.cn/api/paas/v4",
                         "credential": "zhipu", "model_type": "openai-completions"}],
    "service_models": [{"name": "glm-5.1", "routing_strategy": "decision",
                        "routing_strategy_args": "{\"decision_model_id\": 1}"}],
    "targets": [{"service_model": "glm-5.1", "provider": "zhipu", "model_id": "glm-5.1"}],
    "keys": [{"name": "bob-default", "user": "bob", "group": "team-a", "token": "sk-legacy-…",
              "service_models": ["glm-5.1"]}]
  }'
```

### 3.10 计费与金额

网关可以在 token 之外**按钱**计量：每个模型可配价目，每笔请求记录花了多少，配额可以按
金额限额，用量报表也能给出金额。这些都默认关闭——模型不配 `currency` 时一切照旧记 `0`。

#### 金额一律是纳元（JSON 字符串）

API 里所有金额都是**整数纳元**（字段后缀 `_nanos`），1 纳元 = `1e-9` 个币种单位，
1 个币种单位 = `1000000000` 纳元。因此 0.075 元/百万 token 记作单价 `"75000000"`，
1 token 的成本是 `75` 纳元，不再像微元那样被截断为 0。

跨 JSON API 的 `*_nanos` 字段——价目的 `base.*_nanos` 与 `rates[].amount_nanos`、
用量的 `cost_vendor_nanos` / `cost_platform_nanos`、汇总的
`total_cost_platform_nanos`——一律用**十进制字符串**（`"75000000"`，匹配
`^[0-9]+$`）传输；服务端内部为 int64。原因是 JS `Number` 的安全整数上限约 `9e15`，
纳元下约 900 万币种单位就会越界。请求中 `*_nanos` 使用 JSON 数字、负数、非数字字符串
或超过 int64 的值都返回 400。CSV 导出使用同名的 `cost_vendor_nanos` /
`cost_platform_nanos` 列，值是十进制数字串。`/api/user/quota` 的 `used` 也统一为
字符串（token 与 cost 一致），`limit` 保持 JSON 数字。

单价单位仍是**每百万 token 的金额单位数**，现在刻度是纳元：「1 元/百万 token」记作
`"1000000000"`，「0.075 元/百万」记作 `"75000000"`。成本公式为
`Σ(组件 token 数 × 组件单价_nanos) / 1_000_000`，128 位乘加、结果饱和到 int64 上界。
**`currency_rates.rate_micros` 不变**：汇率仍是微元比率（JSON 数字），折算公式仍是
`amount × rate_micros / 1e6`，只是 `amount` 现在以纳元计。

#### 两个金额列、两种币种

每行用量带两个金额，都在记账时刻定死（字段为纳元十进制字符串）：

| 字段 | 币种 | 含义 |
|------|------|------|
| `cost_vendor_nanos` | 记账时选中上游行的 `ai_model.currency` | 这笔请求在厂商币种下花了多少。 |
| `cost_platform_nanos` | `settings.platform_currency`（默认 `CNY`） | 同一笔花费按记账时刻生效的汇率折算到结算币种的结果。 |

两列只在请求记账时写一次。此后追加价目、改模型币种、改汇率或改 `platform_currency`
**都不会改写历史**（显式价目纠错重算除外，见下）：老行保持当时记账的金额。模型币种与
结算币种相同时无需汇率（`platform = vendor`）。两者不同且记账时刻没有可用汇率时，
模型币种金额照常落库，平台金额记 `"0"`。

用量行不冗余币种：`cost_vendor_nanos` 的币种要去 `ai_model.currency`（上游行）取。这也是为什么
汇总行的 `currency` 只描述 `cost_platform_nanos`（以及 `group_by=model` 时的模型币种金额），
以及为什么 `cost_vendor_nanos` 在 `group_by=model` 之外恒为 `"0"`。

#### 价目快照：base + rates 扩展费率

价目以**追加式快照**保存。每份快照由规则头、四个**基础价** `base` 与若干**扩展费率行**
`rates` 组成，不再有固定的峰谷六列：

| 字段 | 说明 |
|------|------|
| `base.input_nanos` / `base.output_nanos` / `base.cache_read_nanos` / `base.cache_write_nanos` | 基础输入 / 输出 / 缓存读 / 缓存写价（纳元/百万 token，十进制字符串）。任何组件找不到扩展行时的最终回退值；`0` 是合法价格。 |
| `rates[].component` | `input` / `output` / `cache_read` / `cache_write`。 |
| `rates[].period` | `peak` / `offpeak` / `""`（空串 = 不分时段的通配行）。 |
| `rates[].context_min_tokens` | 该行生效的最小 prompt token 数（整数，`>= 0`，`0` = 基础档）。 |
| `rates[].amount_nanos` | 该行单价（纳元/百万 token，十进制字符串）。 |

扩展费率行按 `(component, period, context_min_tokens)` 唯一。计价过程：

1. **Token 拆分**：`prompt = max(0, prompt_tokens)`；
   `cache_read = min(max(0, prompt_cache_read_tokens), prompt)`；
   `cache_write = min(max(0, prompt_cache_write_tokens), prompt - cache_read)`；
   `input = prompt - cache_read - cache_write`；`output = max(0, completion_tokens)`。
   四个分量都非负且 `input + cache_read + cache_write == prompt`。
2. **每个组件独立选价**：候选行必须 component 匹配、`context_min_tokens <= prompt_tokens`、
   `period` 等于当前时段或为空串（当前时段为 `""` 时只匹配空串行）。先取
   `context_min_tokens` 最大的档位（**档位优先于时段精确度**）；同档内精确 `period`
   优先于空串通配；没有候选时回退 `base.<component>_nanos`。支持只有部分组件/档位配置了
   扩展价。
3. **金额**：`Σ(组件 token 数 × 组件单价_nanos) / 1_000_000` 得纳元（128 位乘加，超界
   饱和到 int64 上界）。
4. **`cache_write` 独立计价**：缓存写入 token 不再并入输入未命中档，而是按
   `cache_write` 组件计价；未配置匹配行时使用 `base.cache_write_nanos`，其默认 `0`
   即**免费**，**不会**自动回退输入价。
5. **上游自报优先**：`use_upstream_cost` 为 `true`（默认）且上游响应带 `usage.cost > 0`
   时，直接采信该值（四舍五入到纳元；NaN/Inf/非正值按 0）作为 `cost_vendor_nanos`，
   不再查价目。
6. **否则网关自算**，`enable_peak_pricing` 决定时段维度：
   - `enable_peak_pricing = false`（默认）→ 时段固定为 `""`，**只使用基础价与
     `period=""` 的扩展行**，忽略所有 `peak` / `offpeak` 行。这是破坏性变化：旧实现
     关闭峰谷时恒取空闲价三列；若只配置了 `peak` / `offpeak` 行而基础价为 `0`，现在
     会按 `0` 计费。
   - `enable_peak_pricing = true` → 按下面的峰谷规则判定；时段**无法评估**（没配
     `peak_hours`、时区非法、窗口格式错、`days` 全越界）时按**高峰价**计价——fail-closed，
     绝不静默打折。只有显式开启峰谷的模型会走到这条路径。

**调价 ≠ 纠错**：调整正式价格请 `POST /admin/provider-models/{id}/prices` **追加新快照**
（从 `effective_at` 起影响新请求，不回溯历史）。若某份已有快照是录入错误，必须用
`POST /admin/model-prices/{id}/correct` 修正并重算引用它的历史用量。

#### 峰谷时段与计费日历

`peak_hours` 按价目快照配置，以 JSON **字符串**传递：

```json
{
  "timezone": "Asia/Shanghai",
  "windows": [
    {"days": [1, 2, 3, 4, 5], "start": "09:00", "end": "12:00"},
    {"days": [1, 2, 3, 4, 5], "start": "14:00", "end": "18:00"}
  ]
}
```

- `timezone` 为 IANA 名称；配了时区就必须有非空 `windows`。
- `days` 用 Go `time.Weekday` 编号（`0` = 周日 … `6` = 周六），指窗口**开始**的那一天。
- `start`/`end` 为 `HH:MM`（`24:00` 合法）。区间半开 `[start, end)`；`end <= start`
  表示跨午夜，此时次日 `[00:00, end)` 也算。
- `{}`、空串与字面量字符串 `"null"` 均表示无时段配置；JSON `null` 在纠错请求中作为缺失必填字段返回 `400`（创建时解码为空串，同样表示无时段）。
- **计费日历**修正星期规则：登记 `is_workday: false` 的日期（节假日）整日判为非高峰，
  登记 `true` 的（调休上班）照常按工作日判定。未登记的日期回落到「周一至周五为工作日」。
- 管理面写入时会拒绝无法评估的 `peak_hours`（时区非法、时钟串格式错、`days` 不可用），
  因为这样的配置会让该模型一直按高峰价计费。

#### 路由与校验

| 路由 | 用途 |
|------|------|
| `GET /admin/provider-models/{id}/prices` | 列价目快照，新版本在前：`{"prices": [...]}`。每份快照含 `base`、`rates` 与 `usage_count`。 |
| `POST /admin/provider-models/{id}/prices` | **追加**一份快照（调价，不影响历史）；成功返回 `201` 与价目行。`effective_at`（RFC 3339）必填；`currency` 缺省取模型币种；同模型同 `effective_at` 重复追加返回 `409`。 |
| `DELETE /admin/model-prices/{id}` | 按**价目行** id 删除：`{"ok": true}`。若任何 `llm_usage_logs.price_id = id` 的用量行引用该快照，返回 `409`（`price snapshot has billed usage; correct it instead of deleting`）；未被引用的快照仍可删除，已有纠错审计行不删除。删除上游模型或模型组则改为级联删除其全部快照/费率行（即使有用量引用），并保留用量与审计行。 |
| `POST /admin/model-prices/{id}/correct` | **纠错**已有快照并回溯重算历史自算用量；请求体必须显式给出 `peak_hours`、`base`、`rates`（见下），成功返回 `200` 与 `{"price", "affected_usage_count", "skipped_upstream_count", "resynced_usage_count"}`；价目不存在返回 `404`。 |
| `POST /admin/provider-model-groups/{id}/prices` | 为组内每个变体追加同一份 `base + rates` 快照；成功返回 `201` 与 `{"models": [...]}`。任一变体该 `effective_at` 已有价目返回 `409`。 |
| `DELETE /admin/provider-model-groups/{id}/prices/{price_id}` | 删除组内该 `effective_at` 的全部变体快照及其费率行；任一快照被用量引用返回 `409`。 |
| `POST /admin/provider-model-groups/{id}/prices/{price_id}/correct` | 纠错组内该 `effective_at` 的全部变体快照并回溯重算历史自算用量；请求体同单快照纠错的必填 `peak_hours` + `base` + `rates`；成功返回 `200` 与 `{"models": [...], "affected_usage_count", "skipped_upstream_count", "resynced_usage_count"}`。 |
| `GET /admin/billing-calendar?year=2026[&month=10]` | 该年（或该月）已登记的日期：`{"year": 2026, "days": [...]}`。`year` 缺省取业务时区当年。 |
| `PUT /admin/billing-calendar` | 按日期 upsert：`{"days": [{"date": "2026-10-01", "is_workday": false, "note": "国庆"}]}`。数组不可为空、`date` 不可重复、`is_workday` 每条必填；响应用同一形状。 |
| `DELETE /admin/billing-calendar/{date}` | 删除某天（`YYYY-MM-DD`）的登记：`{"ok": true}`。 |
| `GET /admin/currency-rates?from=USD&to=CNY` | 列该币种对的汇率快照（两个参数均必填）：`{"from_currency": "USD", "to_currency": "CNY", "rates": [...]}`。 |
| `POST /admin/currency-rates` | 追加一条汇率：`{"from_currency", "to_currency", "effective_at", "rate_micros"}` → `201`。同币种返回 `400`；同 `effective_at` 重复返回 `409`。 |
| `DELETE /admin/currency-rates/{id}` | 按 id 删除汇率行：`{"ok": true}`。 |

创建与纠错共用的校验规则（错误文案英文，一律 `400`）：

- `currency`：ISO 4217 三位字母（大小写不敏感，落库大写）；创建时缺省取模型当前币种，
  两处都没有或非法 → `400`；纠错不可修改。
- `effective_at`：RFC 3339 时间戳必填；同一模型同一 `effective_at` 重复返回 `409`；纠错不可修改。
- `peak_hours`：JSON 字符串；空串、字面量字符串 `"null"` 与 `{}` 表示无时段，其余须
  可评估（上述规则）。JSON `null` 在纠错请求中作为缺失必填字段返回 `400`；创建时解码为
  空串（同样表示无时段）。
- `base`：创建与纠错均必填；必须是 JSON 对象且 `input_nanos` / `output_nanos` /
  `cache_read_nanos` / `cache_write_nanos` 四个字段全部存在且非 null（省略、`null`、
  `{}` 或任一字段缺失/null 均返回 `400`）。每个值必须是合法非负十进制整数字符串
  （`^[0-9]+$` 且不超过 int64）；JSON 数字、负数、非法字符串均 `400`。不再有隐式零默认值。
- `rates`：创建时可省略或为空数组（纠错时必须提供）；每行要求 `component` ∈
  `input|output|cache_read|cache_write`，`period` ∈ `""|peak|offpeak`，
  `context_min_tokens` 为整数且 `>= 0`，`amount_nanos` 为非 null 的非负十进制整数字符串
  （缺失或 null 的 `amount_nanos` 返回 `400`）；同一快照内
  `(component, period, context_min_tokens)` 重复 `400`。
- 纠错额外要求：`peak_hours`、`base`、`rates` 三项都必须显式提供（省略或 `null` 返回
  `400`，整份替换，不会静默按零值落库）；`base` 四个字段必须全部提供且非 null（部分
  字段或 `{}` 返回 `400`）；请求中若出现 `provider_model_id`、`currency` 或
  `effective_at` 任一字段（无论取值）返回 `400`。
- 旧六列峰谷价目请求字段不再被读取：未知 JSON 字段会被忽略；沿用旧请求体因缺少 `base`
  会返回 `400`，请改用 `base + rates`。

价目对象字段：`id`、`provider_model_id`、`currency`、`effective_at`、`peak_hours`、
`base`、`rates`（每行含 `id`）、`usage_count`（引用该快照的用量明细条数；列表与纠错
响应给出实际值，创建响应与模型 `current_price` 中为 `0`）、`created_at`。`rates` 按
`(component, period, context_min_tokens)` 排序。`DELETE` 只对 `usage_count == 0` 的快照
成功；被引用的快照只能纠错。

**纠错重算语义**（`POST /admin/model-prices/{id}/correct`）：在单个事务内完成，任一步
失败整体回滚；提交后立即失效该模型的计价缓存。

- 只更新 `peak_hours`、`base` 并整体替换该快照的 `rates`；`provider_model_id`、
  `currency`、`effective_at` 保持不变。
- 扫描 `llm_usage_logs WHERE price_id = id`：`pricing_source='computed'` 的行重算
  成本并更新，`pricing_source='upstream'` 的行金额不变并计入 `skipped_upstream_count`。
- 重算沿用行上记录的 `pricing_period`；若 `peak_hours` 变化且原 `pricing_period` 非空，
  按新调度与**当前** `billing_calendar` 在该行 `created_at` 重新判定峰谷并写回；原
  `pricing_period` 为 `""`（关闭峰谷计价）时保持 `""`。
- 平台金额按行上记录的 `fx_rate_micros` 折算（`0` 保持 `0`；同币种 `1e6` 等价于不折算）。
- 日聚合按每条重算行的新旧差额增量更新已有 `daily_usage_summaries` 行（仅
  `count_toward_quota=true` 且 `total_tokens > 0` 的行；不新增聚合行）。
- 写入 `ai_model_price_corrections` 审计行：规范化前后快照 JSON、`affected_usage_count`、
  `skipped_upstream_count`、`corrected_at`；审计只追加，不随价目/模型删除而删除。
- 纠错事务提交后，handler 先失效该模型缓存，再在独立事务中执行提交后重同步：重新读取
  修正后的快照并再次扫描自算行（兜住纠错事务期间并发落库的行），按记录的
  `pricing_period` 重算（`peak_hours` 变化时重判峰谷），仅更新金额或时段实际变化的行，
  按差额增量修正日聚合，且不写审计行；`resynced_usage_count` 给出该轮更新的行数。
  重同步失败只记服务端警告，因纠错已提交仍返回 `200`；提交后的快照/用量条数回读失败同样
  记警告并以请求值兜底构造响应，不返回 `500`。
- 无任何用量引用该快照时仍可纠错，计数为 `0`。

`rate_micros` 的含义是「1 单位 `from_currency` = `rate_micros/1e6` 单位 `to_currency`」
（FX 报价惯例，折算直接相乘），取值 `1` 到 `1000000000`：这是**汇率比率**，仍以微元
计并保持 JSON 数字，不变更为 `rate_nanos`。

每个写操作成功后都会失效数据面进程内的对应缓存，下一个请求就能看到新价目、新日历或新
汇率——无需重启。

**创建示例**（`POST /admin/provider-models/1/prices`）：

```json
{
  "currency": "CNY",
  "effective_at": "2026-12-16T00:00:00Z",
  "peak_hours": "{}",
  "base": {
    "input_nanos": "75000000",
    "output_nanos": "300000000",
    "cache_read_nanos": "15000000",
    "cache_write_nanos": "93750000"
  },
  "rates": [
    {"component": "input", "period": "peak", "context_min_tokens": 0, "amount_nanos": "150000000"},
    {"component": "output", "period": "offpeak", "context_min_tokens": 128000, "amount_nanos": "600000000"}
  ]
}
```

`201` 响应（其中 `id` 与 `created_at` 为示例值）：

```json
{
  "id": 7,
  "provider_model_id": 1,
  "currency": "CNY",
  "effective_at": "2026-12-16T00:00:00Z",
  "peak_hours": "{}",
  "base": {
    "input_nanos": "75000000",
    "output_nanos": "300000000",
    "cache_read_nanos": "15000000",
    "cache_write_nanos": "93750000"
  },
  "rates": [
    {"id": 11, "component": "input", "period": "peak", "context_min_tokens": 0, "amount_nanos": "150000000"},
    {"id": 12, "component": "output", "period": "offpeak", "context_min_tokens": 128000, "amount_nanos": "600000000"}
  ],
  "usage_count": 0,
  "created_at": "2026-12-16T01:02:03Z"
}
```

**纠错示例**（`POST /admin/model-prices/7/correct`，全部三个可变字段必填）：

```json
{
  "peak_hours": "{}",
  "base": {
    "input_nanos": "75000000",
    "output_nanos": "200000000",
    "cache_read_nanos": "15000000",
    "cache_write_nanos": "93750000"
  },
  "rates": []
}
```

`200` 响应：

```json
{
  "price": {
    "id": 7,
    "provider_model_id": 1,
    "currency": "CNY",
    "effective_at": "2026-12-16T00:00:00Z",
    "peak_hours": "{}",
    "base": {
      "input_nanos": "75000000",
      "output_nanos": "200000000",
      "cache_read_nanos": "15000000",
      "cache_write_nanos": "93750000"
    },
    "rates": [],
    "usage_count": 12,
    "created_at": "2026-12-16T01:02:03Z"
  },
  "affected_usage_count": 10,
  "skipped_upstream_count": 2,
  "resynced_usage_count": 0
}
```

```bash
# 上游按美元计价、平台按人民币结算时，配一条汇率（rate_micros 仍为微元比率）
curl -X POST http://127.0.0.1:8080/admin/currency-rates \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"from_currency": "USD", "to_currency": "CNY", "effective_at": "2026-11-01T00:00:00Z", "rate_micros": 7100000}'
```

#### 按金额限额的配额规则

配额规则新增可选的 `unit`：

| `unit` | 窗口用量与 `limit` 的比较 |
|--------|---------------------------|
| `""` / `"token"`（缺省） | `SUM(total_tokens)` —— 存量规则行为完全不变。 |
| `"cost"` | `SUM(cost_platform_nanos)` 与 `limit × 1_000_000_000` 比较；`limit` 是结算币种的**整单位**金额，上限 `9,223,372,036`（`MaxCostLimit`；超过返回 `400 cost limit must be <= 9223372036`）。 |

其余取值写入时被拒绝。`unit=token`（含空串）会被规范化掉，故存量规则文本逐字节不变。
逐条规则的视图里怎么体现见 `/api/user/quota`（§4.2）。`/api/user/quota` 的 `used` 是
十进制字符串；cost 规则下为平台结算币种纳元。配额拒绝触发的 `quota.exceeded` webhook 中，
`used` 同样在 cost 规则下为纳元、token 规则下为 token 数（`limit` 仍为规则配置值）。

#### 配额拒绝带 `unit` 与 `currency`

配额拒绝的文案与状态码不变（仍为 `… token quota exceeded`、`-quota-exceeded-status`
默认 `429`、带 `Retry-After`），但错误体现在会标出计量口径：

```json
{
  "error": {
    "message": "User token quota exceeded",
    "type": "error",
    "code": 429,
    "unit": "cost",
    "currency": "CNY"
  }
}
```

`unit` 恒出现（`token` 或 `cost`；没写 `unit` 的规则报 `token`）。`currency` 只在金额
规则下出现，为平台结算币种。`/v1/messages` 仍是 Anthropic 信封，不带这两个键。

### 3.11 服务模型（下游模型名与路由）

**服务模型**是客户端作为 `model` 发送的公开稳定模型名；它是 `model_type='down'` 的 `ai_model`
行（上游行是 `model_type='up'`，§3.1）。两者共用一张 `ai_model` 表，但保留两条资源路径——
`/admin/service-models` 按 `model_type='down'` 过滤。服务模型承载路由配置
（一种策略加它的私有 JSON 配置），以及通过**关联边**（`ai_model_targets`）挂上来的候选上游。
没有单独的路由规则表，也没有 `auto` 伪模型：每个请求都指名一个服务模型，每个服务模型与它的
路由配置 1:1。候选边可以指向 `up` 行或另一条 `down` 行（递归路由，见 §2）。

**服务模型对象**

| 字段 | 类型 | 说明 |
|------|------|------|
| `id` | integer | 服务端分配。 |
| `kind` | string | 只读。本资源恒为 `"down"`（上游模型响应返回 `"up"`）。 |
| `protocol_type` | string | `down` 行恒为空串（协议值只出现在 `up` 行）。 |
| `name` | string | 公开名；回显给客户端。`name_key` 由它派生。 |
| `name_key` | string | 只读归一化匹配键（`name` 小写、去空白、`/` `:` → `-`），全局唯一。数据面只按它匹配。 |
| `display_name` / `description` | string | 可选。 |
| `enabled` | bool | 停用的服务模型解析为 `unknown model`。 |
| `routing_strategy` | string | 已注册策略名：`decision`、`simple-shuffle`、`least-busy`、`latency-based`、`usage-based` 或 `cost-based`。 |
| `routing_strategy_args` | string | 策略私有配置 JSON 字符串。写入时由策略解析、校验并规范化；未知字段会被拒绝。各策略接受的字段见下文「策略」。 |
| `context_window` / `max_output_tokens` / `supports_image` / `effort_levels` | int / int / bool / string[] | 能力声明，仅由 `/v1/models` 展示，不参与强制。 |
| `created_at` / `updated_at` | string | RFC 3339 时间戳。 |

**关联边对象**

| 字段 | 类型 | 说明 |
|------|------|------|
| `id` | integer | 服务端分配。 |
| `service_model_id` | integer | 所属服务模型（`ai_model_targets.router_id`；必须是 `down` 行）。 |
| `provider_model_id` | integer | 目标 `ai_model.id`（`ai_model_targets.upstream_id`）；可以是 `up` 行或另一条 `down` 行（递归路由）。 |
| `scope` / `scope_id` | string / integer | `global`（默认，scope_id `0`）、`key`、`user` 或 `group`；未知作用域 → `400`。 |
| `priority` | integer | 同一作用域档内的排序提示；多个边可同优先级。 |
| `enabled` | bool | 边级开关。 |
| `auto_created` | bool | 只读。由自动创建流程产生/维护的边为 `true`，手工创建的边为 `false`。创建/更新请求体不接受该字段（未知 JSON 字段会被忽略）。 |
| `created_at` / `updated_at` | string | RFC 3339 时间戳。 |

关联边唯一约束为 `(service_model_id, provider_model_id, scope, scope_id)`，落在
`ai_model_targets(router_id, upstream_id, scope, scope_id)` 上：同一上游不能在同一
作用域档重复；跨档可以重复。
关联边**没有 weight 字段**；路由权重只存在于所属服务模型的 `routing_strategy_args`
（见下文 `simple-shuffle`）。

自动创建的服务模型内部归属键 `auto_key` **不对外暴露**；它在接口响应中与普通服务模型无差别。

**路由**

| 路由 | 说明 |
|------|------|
| `GET /admin/service-models` | 列出服务模型：`{"service_models": [...]}`。 |
| `POST /admin/service-models` | 新建：`{"name", "display_name", "description", "enabled", "routing_strategy", "routing_strategy_args", "context_window", "max_output_tokens", "supports_image", "effort_levels"}` → `201`。`enabled` 缺省为 `true`。`name_key` 重复 → `409 a service model with the same name already exists`。 |
| `GET /admin/service-models/{id}` | 读取单个服务模型。 |
| `PUT /admin/service-models/{id}` | 局部更新；未出现字段不变。策略配置重新校验，规范化结果写回。 |
| `DELETE /admin/service-models/{id}` | 删除：`204`。同一事务内清掉它的关联边、密钥绑定与 `guardrail_bindings.scope=model` 绑定。 |
| `GET /admin/service-models/strategies` | 可用策略及其配置字段：`{"strategies": [...]}`。数据面未装配时返回 `503`。 |
| `POST /admin/service-models/{id}/preview` | 用一个真实密钥跑一次该服务模型的策略判断，不发出转发请求：`{"api_key_id", "request": {...}}` → `{"service_model_id", "strategy", "provider_model_id", "model_id", "model_name", "cause", "detail"}`。`cause` 为 `single_candidate` / `short_circuit` / `llm_classifier` / `non-chat request` / `simple_shuffle` / `least_busy` / `latency_based` / `usage_based` / `cost_based` / `first_candidate` 之一（`first_candidate`：策略未给出可用结论时按 `(priority, upstream_id)` 取首个候选；`non-chat request`：请求没有 chat messages（如嵌入请求），`decision` 策略跳过决策模型、直接返回首个已定价候选）。`decision` 策略会真实调用决策模型。 |
| `GET /admin/service-models/{id}/targets` | 列出关联边：`{"targets": [...]}`。 |
| `POST /admin/service-models/{id}/targets` | 新建关联边：`{"provider_model_id", "scope", "scope_id", "priority", "enabled"}` → `201`。`provider_model_id` 可以是 `up` 行或另一条 `down` 行（`ai_model.id`）。四元组重复 → `409 this upstream model is already a target in the same scope`；`provider_model_id` 不存在 → `400 upstream model N not found`。 |
| `PUT /admin/service-models/{id}/targets/{target_id}` | 局部更新属于服务模型 `{id}` 的边；属于别的服务模型的边返回 `404 target not found`。 |
| `DELETE /admin/service-models/{id}/targets/{target_id}` | 删除关联边：`204`。若 `{id}` 是自动创建的服务模型（`auto_key` 非空）且删边后候选边归零、没有其他路由以其为候选目标，则在同一事务内级联删除该自动服务模型及其附属数据。 |

**策略是可插拔的。** `GET /admin/service-models/strategies` 下发每种策略的配置字段，
客户端据此渲染表单，不需要硬编码任何策略。字段含 `key`、`type`
（`string` | `int` | `bool` | `enum` | `model` | `json`）、`title`、`description`、`default`、
`enum`、`min`、`max`、`required`。

**校验。** 管理面做结构性校验——名称必填、策略必填且已注册（`400 unknown routing strategy: <名>`）、
能力取值非负、作用域合法——再加上策略自身的校验器（必填、未知与越界字段）；两者都在写库前执行，
因此配错的服务模型是 `400`，而不是运行期意外。`routing_strategy_args` 由策略在写入时规范化。

**策略。** 内置六种策略。策略名与 `routing_strategy_args` 字段名是 AIGate 自己的命名；
选择语义沿用常见路由策略，配置自成体系：没有 `ttl` / `ttft_percentile` 参数，
`priority` 不是硬分档，权重也不设置在关联边上——权重只存在于路由实例的
`routing_strategy_args`。所有策略都会拒绝未知字段（`400`），并在写入时规范化配置。

- `decision`：用一个决策协议模型判断候选里哪个最便宜且仍能胜任。配置项：
  `decision_model_id`（必填，`ai_model.id`，必须是 `protocol_type` 为决策协议
  ——`openai-decisions` 或 `systemone`——的 `up` 行；指向其它行时决策调用报
  `decision model is not a decision-protocol model`。它是一个站点级 ID，本身不进候选集）、
  `max_candidates`、`max_short_tokens`、`max_context_tokens`、
  `max_chars`、`timeout_ms`、`cooldown_seconds`、`short_circuit_enabled`。`cause`：
  `single_candidate`、`short_circuit`、`llm_classifier`、`non-chat request`（嵌入等非 chat 请求跳过决策模型）。
- `simple-shuffle`：按配置在本路由实例上的权重对候选加权随机。配置项：`weights`（JSON 对象，
  键为规范的十进制正整数 `provider_model_id` 字符串——如 `"12"`，不接受 `"0"`、`"+1"`、
  `"01"` 或带空白——值为 1..10000 的整数）与 `default_weight`（1..10000 的整数，默认 `1`，
  `weights` 未列出的候选使用它）。空输入会被接受并规范化为
  `{"weights":{},"default_weight":1}`。权重键引用候选的 `ai_model` ID（上游行，或递归路由时
  的 `down` 行）。自动创建的路由实例默认使用本策略。`cause`：`simple_shuffle`。
- `least-busy`：取在途请求数最少的候选，并列随机。配置只能是 `{}`。`cause`：`least_busy`。
- `latency-based`：在平均延迟处于最低均值 `buffer_percent`% 范围内的候选里随机选择；
  流式取 TTFT、非流式取总延迟，对应序列为空回退另一序列，仍无样本按 `0` ms（新候选预热语义）。
  配置项：`max_samples`（1..50 的整数，默认 `10`，每次取最近 N 个样本平均）与
  `buffer_percent`（0..100 的整数，默认 `0`）。`cause`：`latency_based`。
- `usage-based`：取当前 1 分钟窗口 TPM 用量最低的候选（与上游限流使用同一计数器），
  并列随机。配置只能是 `{}`。`cause`：`usage_based`。
- `cost-based`：取当前生效价目最低的候选；无价目的候选排在有价目候选之后，同价保持候选顺序。
  配置只能是 `{}`。`cause`：`cost_based`。

除 `decision` 外，这些策略会先过滤掉已达到上游 `rpm_limit` / `tpm_limit` 的候选（与产生
`429` 的是同一份 1 分钟计数器）；`cost-based` 仅在候选多于一个时做此过滤。TPM 判定与强制使用
同一预留量：输入估算 + 输出预留（取请求中
首个为正的 `max_tokens` / `max_completion_tokens` / `max_output_tokens`，否则 1024），并以密钥
整体、密钥 × 下游模型限流行与全部候选上游的最小正 TPM 上限封顶（至少 1）。`decision` 与
`cost-based` 在候选集恰好只有一个候选时、在任何上游限额过滤之前直接短路为 `single_candidate`
（因此唯一的候选即使已超限也会被返回；`cost-based` 在初始候选多于一个时，即使过滤后只剩一个
有效候选也仍返回 `cost_based`）。`simple-shuffle`、`least-busy`、`latency-based`、`usage-based`
这四个过滤策略先做上游限额过滤，仅在过滤后恰好只剩一个有效候选时返回 `single_candidate`；
唯一候选若已超上游限额会被过滤掉并回退到 `first_candidate`。策略无法给出可用结论时（包括所有
候选都超上游限额、决策模型失败等），网关按 `(priority, upstream_id)` 排序回退到首个候选，
`cause` 为 `first_candidate`。

**运行态指标与冷却。** 运行态感知策略还会读取每个上游的在途尝试数、最近的 TTFT/总延迟样本与健康
冷却，并与上面同一份当前窗口上游 RPM/TPM 用量合并。上游 RPM/TPM 桶在每次尝试上都计数，即使其
上限为 `0`（`0` 只关闭拒绝，不关闭计数），因此 `usage-based` 与限额预过滤能看到真实用量。每次
尝试以 10 分钟租约增加在途数；每个模型最多保留最近 50 条 TTFT 与总延迟样本（保留 1 小时，每次
写入刷新）；延迟样本只在成功尝试上记录。可用性失败——连接/传输错误、可重试 5xx 响应、流式已
开始后中断——计入失败；非可重试 4xx、429 与客户端取消记中性。60 秒窗口内累计 3 次失败会为该
上游打开 30 秒冷却；一次成功会清除失败计数与冷却。策略运行前会统一剔除处于冷却的候选；若全部
候选都在冷却，则保留全部候选（fail-open）。配置 `-redis-url` 后，在途、延迟与健康状态经 Redis
在副本间共享（key 前缀 `aigate:route:`），与限流共用同一 client；指标读写有超时上限（快照
200 ms、结束 500 ms），任何 Redis 命令错误均 fail-open（返回空/零值指标，绝不让请求失败）并触发
5 秒命令冷却。`-redis-url` 为空时，在途、延迟、健康与限流计数均只在单实例内生效。

**自动创建的服务模型。** 为了让每个已配置的上游模型都能立即以公开名调用，网关为每个
`(provider, model_id)` 模型组维护一个自动创建的路由实例。归属记录在内部 `auto_key`
（`sha256(provider + "\x00" + model_id)` 的十六进制）中，不对外暴露；手工创建的服务模型没有
`auto_key`，也不会被该流程认领。

- **触发入口。** 创建上游模型（`POST /admin/provider-models`）、创建模型组、新增模型组变体、
  导入上游模型（在显式 `service_models` / `targets` 导入分节之后），以及启动时的一次性回填。
- **默认名。** `<provider>/<model_id>`，按普通服务模型规则归一化出 `name_key`。若名字或归一化后的
  `name_key` 超过 191 个 rune，则截断并追加 `-` 加 `auto_key` 前 12 位十六进制作为后缀。
- **默认值。** `display_name` = 上游 `model_name`（为空则用 `model_id`）、`enabled=true`、
  `routing_strategy=simple-shuffle`、`routing_strategy_args="{}"`；能力字段
  （`context_window`、`max_output_tokens`、`supports_image`、`effort_levels`）复制自上游模型。
  组内变体挂为 `global` / `scope_id=0` / `priority=0` / `enabled=true` /
  `auto_created=true` 的关联边。
- **手工实例优先。** 若算出的 `name_key` 已被手工服务模型（或另一实例）占用，ensure 步骤
  **不会**接管、改名、修改或往它下面挂边：直接跳过并记录 warning。上游模型/模型组/变体的写
  接口仍然成功；导入时记一条 `skipped` 明细，`message` 为
  `auto service model skipped: name key already taken`。
- **非破坏性维护。** 自动实例存在后，ensure 只补挂缺失的 `auto_created` 关联边，绝不覆盖管理员
  改过的名称、策略、策略参数、能力或 `enabled`，也不会在手工边已占用同一四元组时重复建边。
- **生命周期。** 通过单行 `PUT /admin/provider-models/{id}` 重命名上游 `provider` / `model_id`
  （模型组更新禁止改这两个字段）时，自动归属按如下规则更新：旧身份仍有其他行时，**不**移动旧
  实例的 `auto_key`，先删除被重命名行的 `auto_created` 关联边，再 ensure 目的地模型组（新身份
  的全部行），使该行挂到目的地自动实例（不存在则创建，名称冲突按既有跳过规则处理）；旧组保留
  其自动实例与剩余行。被重命名行是旧身份最后一行且旧自动实例存在时，把旧实例的 `auto_key` 迁
  到新身份（保留实例、名称与已有边），再 ensure 目的地组以给既有目的地行补挂自动边。若新
  `auto_key` 已被其他自动实例占用，则不覆盖：删除该行的 `auto_created` 关联边，由目的地实例
  接管该行，旧实例保留（成为孤儿）并记录 warning。若旧身份没有自动实例，则只 ensure 目的地组。
  重命名不会修改手工边、实例名、策略、策略参数与能力声明；除上述情形删除被重命名行的
  `auto_created` 边外，不把自动边从一个服务模型搬到另一个服务模型。删除上游模型、变体行或模型
  组时，先清理其 `auto_created=true` 关联边；仍有手工边时返回 `409` 且该上游的自动服务模型保留；
  否则（无手工边）在同一事务内，若某自动服务模型（`auto_key` 非空）的候选边归零且没有其他路由以其为
  候选目标，则级联删除该自动服务模型及其附属数据（密钥绑定、密钥级模型限流、`scope=model` 护栏绑定）。
  手工创建的服务模型（`auto_key` 为空）不在此列。
  删掉自动服务模型会移除其归属；之后新增上游/变体/模型组（或重新导入）可能按默认值重建它，但
  一次性回填标记置位后不会复活它。
- **一次性启动回填。** 启动时检查内部标记 `settings.auto_service_model_backfill_v1`
  （`/admin/settings` 不暴露）。为 false 时，对所有既有 `(provider, model_id)` 模型组执行
  ensure，名称冲突跳过并记录 warning，然后置为 true。失败只记录 warning 并保持 false，
  下次启动重试。

**计费与可观测性。** 决策调用以 `count_toward_quota = 0` 记入用量明细：成本可见，
但不消耗用户配额。用量行同时记录 `provider_model_id`（实际服务的上游）与 `service_model_id`
（请求命中的下游名）。实际选中的上游 `model_id` 经 `X-AIGate-Routed-Model` 响应头告知
（fallback 生效时 `X-AIGate-Fallback-Model` 给出最终目标，`X-AIGate-Routed-Model` 更新为它）；
响应体回显客户端所问的下游 `name`。没有路由标识响应头，也没有 `router_id` 用量列。

### 3.12 请求日志

请求日志记录每个推理入口在客户端侧看到的原始请求/响应对。该能力**默认关闭**
（`-request-log=none`）：只有启用插件时才会注册下面两个路由，否则返回 `404`。仅管理员
可读（挂在既有 `/admin/` 鉴权子树下）。每个被采集的请求都会带一个
`X-AIGate-Request-Id` 响应头，取值与日志行的 `id` 一致。插件契约、各实现的配置、
保留期与「如何新增实现」见 [docs/request-log.zh-CN.md](request-log.zh-CN.md)。

#### GET /admin/request-logs

请求日志分页列表，按时间倒序。**列表行只含元数据**——不含请求/响应正文，也不含头列；
完整字段需调 `GET /admin/request-logs/{id}`。13 个筛选参数全部可选、可组合；`0` / 空串
表示「不过滤」。

| 参数 | 类型 | 说明 |
|------|------|------|
| `start` / `end` | string | 时间范围。`YYYY-MM-DD`（业务时区整天，`end` 含当日）或 RFC3339（`2026-11-25T10:30:00+08:00` / `...Z`）。两侧统一归一为半开 UTC 区间 `[start, end)`：日期形式的 `end` 靠 +1 天变成排他上界，RFC3339 形式的 `end` 本身即排他。取值含 `T` 时按 RFC3339 解析。`start > end` → `400 invalid time range`。 |
| `api_key_id` | integer | 按密钥过滤。管理面取出该密钥当前的 `proxy_token_hash` 后据此过滤；密钥不存在 → `404 api key not found`。与 `api_key_hash` 同时给出时以 `api_key_id` 为准。 |
| `api_key_hash` | string | 直接按凭据 sha256 hex 过滤。**密钥 rotate 之后，旧日志只能用本参数查到**，不能用 `api_key_id`。 |
| `model` | string | 精确匹配从请求体解析出的模型名。 |
| `path` | string | 精确匹配入口路径，如 `/v1/messages`。 |
| `status_code` | integer | 精确匹配 HTTP 状态码。 |
| `stream` | bool | `true` / `false`，只取流式或非流式行。 |
| `min_latency_ms` / `max_latency_ms` | integer | 延迟区间（毫秒，含端点）。`min > max` → `400 invalid latency range`。 |
| `q` | string | 全文，尽力而为：sqlite 用 `LIKE`、ES 用 `multi_match`，不承诺打分一致。 |
| `page` / `page_size` | integer | 默认 `1` / `50`，`page_size` 上限 `500`。`(page-1)*page_size + page_size` 不得超过共享的 `10000` 结果窗口，否则 `400 page out of range`。 |

```json
{
  "logs": [
    {
      "id": "0123456789abcdef0123456789abcdef",
      "created_at": "2026-11-25T08:12:34.512Z",
      "method": "POST",
      "path": "/v1/chat/completions",
      "model": "glm-5.1",
      "api_key_hash": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
      "status_code": 200,
      "latency_ms": 512,
      "stream": false,
      "error": "",
      "truncated": false
    }
  ],
  "total": 42,
  "page": 1,
  "page_size": 50
}
```

无匹配时 `logs` 为 `[]`（不会是 `null`）。两种实现返回同一套字段、同一套筛选与分页
语义。`created_at` 为 UTC；`error` 仅在 `status_code >= 400` 时填状态归类；
`truncated` 表示正文在 1 MiB 采集上限处被截断。

错误码：`400`（参数非法、时间/延迟区间非法或页码超出结果窗口）、`401`（凭据缺失或无效）、
`403`（非管理员）、`404`（`api_key_id` 指向的密钥不存在时返回 `api key not found`）、
`500`（存储错误）。

#### GET /admin/request-logs/{id}

返回单条请求的完整记录：列表行字段之外，补出 `request_body`、`response_body`、
`request_headers`、`response_headers`。`request_body` 是客户端发来的原始请求体文本；
`response_body` 是原始响应体文本（流式响应为原始 SSE 字节）。头字段是白名单头的
JSON 对象。凭据类头一律不入库。

路径参数 `id` —— 取自 `X-AIGate-Request-Id` 的 32 位十六进制请求 ID。

```json
{
  "id": "0123456789abcdef0123456789abcdef",
  "created_at": "2026-11-25T08:12:34.512Z",
  "method": "POST",
  "path": "/v1/chat/completions",
  "model": "glm-5.1",
  "api_key_hash": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
  "status_code": 200,
  "latency_ms": 512,
  "stream": false,
  "error": "",
  "truncated": false,
  "request_body": "{\"model\":\"glm-5.1\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}",
  "response_body": "{\"id\":\"chatcmpl-1\",\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}",
  "request_headers": "{\"Content-Type\":[\"application/json\"],\"User-Agent\":[\"openai-python/1.0\"]}",
  "response_headers": "{\"Content-Type\":[\"application/json\"],\"X-AIGate-Request-Id\":[\"0123456789abcdef0123456789abcdef\"]}"
}
```

错误码：`400`（id 为空）、`401`（凭据缺失或无效）、`403`（非管理员）、
`404`（`request log not found`）、`500`（存储错误）。

### 3.13 MCP 服务器

管理面登记上游 MCP 服务器、探测连通性并读取工具目录。全部挂在既有 `/admin/` 子树下，
始终注册。管理面仍用 `role=admin` 的 `gk-…` token，与下游 MCP 面的 `sk-…` 密钥鉴权互不相干。

| 方法 | 路径 | 说明 |
|------|------|------|
| GET | `/admin/mcp/servers` | 列表（含停用）；可选 `enabled=true|false`、`keyword`（名称/别名/前缀/描述子串，大小写不敏感） |
| POST | `/admin/mcp/servers` | 创建，201 |
| POST | `/admin/mcp/servers/test` | 对未保存表单做连通性测试 |
| GET | `/admin/mcp/servers/{id}` | 详情 |
| PUT | `/admin/mcp/servers/{id}` | 局部更新 |
| DELETE | `/admin/mcp/servers/{id}` | 删除，同事务清理引用它的密钥授权行 |
| POST | `/admin/mcp/servers/{id}/test` | 对已保存服务器做连通性测试 |
| GET | `/admin/mcp/servers/{id}/tools` | 完整工具目录（含被过滤掉的，逐项标 `allowed`） |

服务器对象：

| 字段 | 类型 | 说明 |
|------|------|------|
| `id` | integer | 服务端分配。 |
| `name` | string | 唯一名称，也是 `/mcp/{name}` 的路径名。 |
| `alias` | string | 可选别名；非空时用作工具名前缀。 |
| `prefix` | string | 工具名前缀，写入时由 `alias`（空则 `name`）算出并唯一；不接受入参。 |
| `description` | string | 描述。 |
| `transport` | string | `http`（Streamable HTTP）或 `sse`；默认 `http`。 |
| `url` | string | 上游 MCP 服务器地址。 |
| `auth_mode` | string | `none`（默认）或 `credential`；M1 只支持这两种。 |
| `credential_id` | integer | `auth_mode=credential` 时必填且 `> 0`，其它模式必须为 `0`。响应只回 ID，绝不回显凭据明文。 |
| `custom_headers` | object | 自定义头的 JSON 对象；value 必须是字符串，且禁止设置 `Authorization` / `x-api-key`；空对象为 `{}`。 |
| `tool_allowlist` / `tool_denylist` | array | 服务器级工具白/黑名单，黑名单优先；空数组 = 不启用该名单。 |
| `timeout_seconds` | integer | 单次 RPC 的 context 超时（秒，默认 60）；不设 client 级超时，SSE 长连接不会被截断。 |
| `enabled` | bool | 默认 `true`；停用后不出现在注册表与工具目录里。 |
| `created_at` / `updated_at` | string | RFC 3339 时间戳。 |

`name` 与 `alias` 必须匹配 `^[A-Za-z0-9][A-Za-z0-9_.]{0,63}$`（不允许 `-`，它是工具名分隔符），
且不能是路由保留字 `enabled` / `sse` / `toolsets`；违规报
`400 prefix must match ^[A-Za-z0-9][A-Za-z0-9_.]{0,63}$ (hyphen is the tool-name separator)` 或
`400 prefix "<name>" is a reserved route word`。`custom_headers` 的 value 非字符串报
`400 custom headers value for "<key>" must be a string`；凭据头冲突报
`400 custom headers must not set credential header "<key>"`。名称或前缀重复报
`409 mcp server name or prefix already exists`。路径 `id` 非法报 `400 invalid mcp server id`。

创建、局部更新与「未保存表单探测」共用一份入参对象（字段同上，除 `id` / `prefix` /
`created_at` / `updated_at` 外全部可选）：创建时未传字段按列默认值补齐，更新时只改出现的字段，
改 `name` / `alias` 会重算 `prefix`。写操作后立即重载进程内注册表并失效工具目录缓存。

`GET /admin/mcp/servers` 响应 `200 OK`：

```json
{"mcp_servers": [ /* 服务器对象 */ ]}
```

无记录、过滤无结果时 `mcp_servers` 为 `[]`（不是 `null`）。`enabled` 非 `true`/`false` 报
`400 enabled must be true or false`。

`POST /admin/mcp/servers/test` 与 `POST /admin/mcp/servers/{id}/test` 连接上游、完成
`initialize` 并拉取 `tools/list`，沿用 §3.1「连通性测试」的口径：成功/失败**一律 200**，
体现在 `ok` 字段，只有「服务器不存在」(404)、「id 非法」(400)、凭据解析失败 (500) 走统一错误体：

| 字段 | 类型 | 说明 |
|------|------|------|
| `ok` | bool | 是否成功。 |
| `latency_ms` | integer | 往返耗时（毫秒）。 |
| `server_name` / `server_version` | string | 上游 `initialize` 返回的服务器信息。 |
| `tool_count` | integer | 完整上游工具目录数量。 |
| `tools_preview` | array | `[{name, description}]`，最多 10 项；失败时为 `[]`。 |
| `error_kind` | string | 失败归类（如 `timeout` / `unauthorized` / `unreachable`）；成功为 `""`。 |
| `message` | string | 失败提示；不回显原始上游错误链（可能含 URL 与凭据明文）。 |

`GET /admin/mcp/servers/{id}/tools` 响应 `200 OK`，含被服务器级白/黑名单过滤掉的工具：

```json
{"tools": [{"name": "echo", "description": "Echo the input", "allowed": true}]}
```

`DELETE /admin/mcp/servers/{id}` 与其余 `DELETE` 一样返回 `200 OK` 的 `{"ok": true}`。

删除仍被 MCP 服务器引用的凭据时，`DELETE /admin/credentials/{id}` 返回
`409 credential is referenced by %d mcp server(s); detach them before deleting`
（模型引用则是 `... %d model(s) ...`，两者依次检查，MCP 引用优先）。

### 3.14 护栏 Guardrails

护栏在 `pre_call`、`post_call` 与 `logging_only` 三个阶段扫描请求与响应文本。配置落在三张
MySQL 表（`guardrails`、`guardrail_bindings`、`guardrail_runs`）；部署与运维说明见
[docs/guardrail.zh-CN.md](guardrail.zh-CN.md)。以下路由统一经 `auth.RequireAdmin`，写操作
「先落库、再由当前实例同步 Reload 引擎快照」，其余实例在 30 秒快照 TTL 内收敛。

四个已注册类型：`keyword`（本地关键词/正则）、`llm_judge`（LLM 裁判）、
`decision_model`（决策模型）、`http`（通用远程 HTTP 护栏）。

`keyword` 的规则动作接受 `block` / `mask` / `log` / `tokenize`。`tokenize` 把命中片段替换为可逆令牌
（`[[AIGATE_PII:<TYPE>:<16 hex>]]`）后再转发上游，并在响应里还原；映射存在内存或 Redis
（`-redis-url`），经主密钥加密。作用域 = 虚拟密钥 + 可选会话标识（`X-AIGate-Session-Id` 头优先，
`metadata.session_id` 次之并在转发前剥离）。未配主密钥或存储失败时 `tokenize` 降级为不可逆的
`mask_tag`。请求/响应日志与回调记录掩码片段（如 `ab****om`），不落原文。

**护栏对象**（列表、详情、创建与更新的响应）：

| 字段 | 类型 | 说明 |
|------|------|------|
| `id` | integer | 服务端分配。 |
| `name` | string | 唯一，1–128 字符。 |
| `kind` | string | 已注册的类型之一。 |
| `enabled` | bool | 只有管理员能停用护栏。 |
| `event_hooks` | array | `pre_call` / `post_call` / `logging_only` 的非空子集。 |
| `action` | string | 默认处置（省略为 `block`）；`action_effective=false` 表示该类型只用其作展示。 |
| `action_effective` | bool | 仅 `llm_judge` 的顶层 action 才是动作来源。 |
| `failure_mode` | string | `fail_open` / `fail_closed`，由管理面显式落值；`keyword` 恒 `fail_closed`，`llm_judge` 恒 `fail_open`。 |
| `stream_mode` | string | `off` / `observe` / `buffer`（存储态）。 |
| `timeout_ms` | integer | 100–60000，默认 5000。 |
| `config` | object | 类型专属 JSON，经 `DisallowUnknownFields` 校验；读接口对密钥类值脱敏，**读回的 `config` 不是可直接回写的 payload**。 |
| `bindings` | array | 绑定对象；未绑定时为 `[]`。 |
| `runtime` | object | **本实例**运行态：`invalid`、`last_error`（可选）、`effective_stream_mode`、`downgrade_reason`（可选）。不是数据库字段。 |
| `created_at` / `updated_at` | string | RFC 3339 时间戳。 |

**绑定对象**：`id`、`guardrail_id`、`scope`（`site` / `model` / `key`）、`target_id`
（`site` 时为 `0`）、`enabled`、`created_at`。`scope=model` 指向**下游服务模型**（`down` 行的 `ai_model.id`），
绑定公开名不随其路由候选变化而漂移。删除服务模型或密钥时在同一事务内清理其绑定。

**运行记录对象**（`guardrail_runs`）：`id`、`request_id`、`api_key_id`、`user_id`、
`group_id`、`model`、`guardrail_id`、`guardrail_name`、`kind`、`stage`、`action`、
`latency_ms`、`score`（可空）、`detail`（结构化 JSON，**绝不含原文**）、`created_at`。

#### GET /admin/guardrails

```json
{"items": [ /* 带 bindings 与 runtime 的护栏对象 */ ]}
```

`items` 恒为 `[]`（不是 `null`）。`runtime` 是进程内状态，多实例部署下此处看到的降级
不是全集群事实。

#### POST /admin/guardrails

| 字段 | 类型 | 必填 | 默认 | 说明 |
|------|------|------|------|------|
| `name` | string | **是** | — | 唯一，1–128 字符。 |
| `kind` | string | **是** | — | 必须是已注册类型。 |
| `enabled` | bool | 否 | `true` | |
| `event_hooks` | array | **是** | — | 非空，只含三个阶段，重复项被拒。 |
| `action` | string | 否 | `block` | `llm_judge` / `decision_model` 只接受 `block` / `log`；`keyword` / `decision_model` 拒绝 `mask`；`http` **写了即拒绝**。 |
| `failure_mode` | string | 否 | 按类型默认值 | `keyword` 只接受 `fail_closed`；`decision_model` / `http` 接受 `fail_open` / `fail_closed`；`llm_judge` **写了即拒绝**（恒 fail-open）。 |
| `stream_mode` | string | 否 | `observe` | `off` / `observe` / `buffer`。 |
| `timeout_ms` | integer | 否 | `5000` | 100–60000；类型自带的 `config.timeout` 优先。 |
| `config` | object | **是** | — | 由对应 Kind 校验，未知键被拒。`http` 额外拒绝指向 `/v1/*` 的 `url` 与不存在的 `credential_id`。 |
| `bindings` | array | 否 | — | 整体替换绑定；每项 `{scope, target_id, enabled}`。 |

```bash
curl -X POST http://127.0.0.1:8080/admin/guardrails \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"name": "prompt-injection-filter", "kind": "keyword",
       "event_hooks": ["pre_call"], "failure_mode": "fail_closed",
       "config": {"words": [{"value": "ignore previous instructions", "action": "block"}]},
       "bindings": [{"scope": "site", "target_id": 0, "enabled": true}]}'
```

响应 `201 Created` —— 护栏对象。状态码：`400`（JSON 非法、未知字段、校验失败、重名、
绑定非法）、`401`、`403`、`500`（存储错误或 `guardrail_reload_failed`）。

#### GET /admin/guardrails/{id}

响应 `200 OK` —— 单个护栏对象，含完整（脱敏后）配置与绑定。
`400`（路径 id 非法）、`401`、`403`、`404`（`guardrail not found`）、`500`。

#### PUT /admin/guardrails/{id}

局部更新；创建请求体的任一字段都可出现。指针字段区分「未传」与「显式零值」，因此
`enabled: false`、`config: {}`、`bindings: []` 都会生效。出现 `bindings` 时整体替换；
若护栏行已落库、绑定替换失败，则先 Reload 再返回 `400`/`500`，文案为
`guardrail saved, but bindings were not replaced: …`。响应 `200 OK` —— 更新后的护栏对象。

**不要把 `GET` 读到的 `config` 原样 PUT 回去**：读接口对密钥类值脱敏（例如
`header_secrets.Authorization: "api_key"` 返回 `"ap***ey"`），回写掩码会把真实凭据键名替换掉，
运行期随即报 `has no usable header secret`（`fail_closed` 下放大成 503）。含掩码的 `config`
会被明确拒绝为 `400`；要么重填原始键名，要么省略 `config` 沿用库中原值（`POST` 同理）。

#### DELETE /admin/guardrails/{id}

删除护栏及其绑定，返回 `200 OK` `{"ok": true}`；错误码同上。

#### GET /admin/guardrails/kinds

```json
{"items": [{"name": "keyword", "actions": ["allow", "flag", "mask", "block"],
            "supports_mask": true,
            "events": ["pre_call", "post_call", "logging_only"],
            "failure_modes": ["fail_closed"], "default_failure_mode": "fail_closed",
            "buffer_ok": false}]}
```

每个已注册类型一项（有序）：支持的 `actions`、`supports_mask`、支持的 `events`、
允许的 `failure_modes`、`default_failure_mode`，以及能否用于 `stream_mode=buffer`
（`buffer_ok`）。

#### GET /admin/guardrails/presets

```json
{"items": [{"name": "us_ssn", "category": "PII", "description": "…",
            "embedded": true, "contextual": false, "default_action": "block"}]}
```

内嵌预置模式库；`embedded` 表示网关内嵌实现，`contextual` 表示带邻近关键词约束，
`default_action` 是预置自带的默认动作（9 条自带）。

#### GET /admin/guardrails/templates

```json
{"items": [ /* 模板摘要：id、title、description、complexity、tags、定义条数、参数、是否可用 */ ]}
```

列出 16 个内嵌策略模板。可选查询参数 `lang` 选择模板卡片展示字段（`title`、`description`、
`complexity`、`tags` 与参数 `label`/`placeholder`）的语言：`zh-CN` 返回内嵌中文覆盖后的值；
`en`、缺省或未知值返回英文；缺译字段回退英文。状态码：`401`、`403`、`503`（内嵌模板数据加载失败）。

#### POST /admin/guardrails/templates/{id}/instantiate

单事务实例化一个模板。请求体字段均可省略：`parameters`（字符串 map）、`model_id`
（`llm_enrichment` 使用的 chat 模型）、`name_prefix`。

```json
{"created": [ /* 新建护栏的名字列表 */ ],
 "skipped": [{"name": "…", "reason": "name already exists"}],
 "note": "created guardrails are disabled and unbound; review and enable them individually; …"}
```

产出的护栏**恒 `enabled=false` 且不绑定**。`llm_enrichment` 模板会发起两次真实上游调用，
失败即整次实例化回滚。状态码：`400`（请求体/参数非法）、`401`、`403`、
`404`（未知模板）、`500`、`502`（`llm_enrichment` 失败）、`503`（依赖不可用）。

#### GET /admin/guardrails/{id}/bindings

```json
{"bindings": [ /* 绑定对象 */ ]}
```

`400`、`401`、`403`、`404`（`guardrail not found`）、`500`。

#### PUT /admin/guardrails/{id}/bindings

整体替换；`bindings` 必填，传 `[]` 即清空。`scope` ∈ `site|model|key`；
`scope=site` 要求 `target_id=0`，`model`（`down` 行的 `ai_model.id`）/`key`（`api_keys.id`）的目标必须存在，同一护栏内
`(scope,target_id)` 不可重复。响应 `200 OK` —— `{"bindings": [...]}`（落库后的行）。

#### POST /admin/guardrails/{id}/test

```json
{"texts": ["用户提示词"], "metadata": {"model": "gpt-4o", "stage": "pre_call"}}
```

`texts` 必填且非空；`metadata` 可带 `model`、`stage`（默认 `pre_call`）、`route`、
`input_type`、`request_id`、`stream`。测试使用护栏**当前**配置，即使 `enabled=false`
也可测试，且不受 `event_hooks` 限制；**不写 `guardrail_runs`、不发 webhook**，但
`llm_judge`、`decision_model`、`http` 三类**会真实调用并消耗上游**。

```json
{"action": "block",
 "results": [{"guardrail_name": "pii", "kind": "keyword", "action": "block",
              "event": "pre_call", "reason": "…", "categories": ["secret"],
              "score": null, "latency_ms": 2}],
 "note": "test is not restricted by event_hooks; …"}
```

状态码：`400`（请求体非法、未知护栏或非法配置）、`401`、`403`、`500`、
`429`（按管理员维度的限流：每分钟 20 次）、`503`（护栏不可用 / 未装配引擎）。

#### GET /admin/guardrail-runs

运行记录分页查询，按时间倒序。可选参数：`request_id`、`guardrail_id`、`action`、
`start` / `end`（`YYYY-MM-DD` 或 RFC3339，归一为半开 UTC 区间 `[start, end)`）、
`page`（默认 `1`）、`page_size`（默认 `50`，上限 `500`）。

```json
{"runs": [ /* 运行记录；detail 为结构化 JSON，绝不含原文 */ ],
 "total": 42, "page": 1, "page_size": 50}
```

状态码：`400`（过滤参数非法）、`401`、`403`、`500`。

#### GET /admin/guardrail-runs/{id}

响应 `200 OK` —— 单条运行记录（含 `detail`）。`400`、`401`、`403`、
`404`（`guardrail run not found`）、`500`。

**数据面契约。** 护栏新增三个增量响应头：`X-AIGate-Request-Id`（32 位十六进制，与
`guardrail_runs.request_id` 及请求日志一致）、`X-AIGate-Guardrails`（本次 `pre_call`
执行过的护栏名，逗号分隔、按 ID 序）、`X-AIGate-Guardrail-Outcome`（结论确定时为
`allow` / `flag` / `mask` / `block` / `error`）。错误仍用 `{"error": {...}}` 信封，
`type` 可为 `guardrail_violation`（命中 block，`400`）、`guardrail_unavailable`
（`fail_closed` 下护栏失败，`503`）、`unknown_guardrail`（`400`）；管理面快照 Reload
失败用 `guardrail_reload_failed`（`500`）。错误详情可补 `guardrail_name`、
`guardrail_kind`、`stage`、`categories`。请求体 `metadata.guardrails` 只能**点名启用**
护栏，不提供任何关闭键，且转发前会被剥离。

## 4. 用户面

前缀 `/api/user/*`。任意启用用户 token（`user` 或 `admin`）均可访问。`user` 角色 token
被强制作用于本人数据（其中的 `user_id` 被忽略）；`admin` 角色 token 可用 `?user_id=`
指定其他用户。

### 4.1 GET /api/user/me

返回调用者身份，含分组名（未分组或分组已删除时为空串）。

```json
{"id": 2, "username": "alice", "role": "user", "group_id": 1, "group_name": "team-a"}
```

### 4.2 GET /api/user/quota

目标用户生效规则的逐条视图（经由组策略 → 全局默认链解析）。

| 字段 | 类型 | 说明 |
|------|------|------|
| `user_id` | integer | 解析后的目标用户。 |
| `usages[]` | array | 每条生效规则一项。 |
| `usages[].rule_index` | integer | 规则在解析集合中的序号。 |
| `usages[].mode` | string | `day`、`month`、`year` 或 `custom`。 |
| `usages[].limit` | integer | `-1` 表示参与窗口计算但不限用量。`unit=cost` 时是结算币种的整单位金额（上限 `9,223,372,036`，见 §3.10）。 |
| `usages[].unit` | string | `token` 或 `cost`，恒为字面量：没写 `unit` 的规则报 `token`。 |
| `usages[].used` | string | 当前窗口用量，十进制字符串（token 与 cost 统一为字符串）：`unit=token` 时为 token 数，`unit=cost` 时为平台结算币种**纳元**（1 单位 = `1e9` 纳元）。 |
| `usages[].active` | bool | 规则当前是否生效。 |
| `usages[].period_start` / `period_end` | integer \| null | 窗口起止（Unix 秒）；`end` 为 `null` 表示无终止。 |

```json
{
  "user_id": 2,
  "usages": [
    {"rule_index": 0, "mode": "day", "limit": 1000000, "unit": "token", "used": "25310",
     "active": true, "period_start": 1758038400, "period_end": 1758124800}
  ]
}
```

### 4.3 用量查询

`GET /api/user/usage/summary`、`GET /api/user/usage/logs` 与
`GET /api/user/usage/by-model` 与管理面对应端点同源，但行级隔离：`user` 角色 token
无论带什么 `user_id` 过滤都只能看到自己的用量。

| 端点 | 说明 |
|------|------|
| `GET /api/user/usage/summary` | 参数与响应同 `/admin/usage/summary`（`group_by`、`start`/`end`、id 过滤）。 |
| `GET /api/user/usage/logs` | 同 `/admin/usage/logs`，带 `page` / `page_size` 分页（时间倒序）。 |
| `GET /api/user/usage/by-model` | 同 `summary`，但固定按 `model` 聚合；`group_by` 参数被忽略。 |

### 4.4 自助密钥

`/api/user/keys` 让用户自行签发与管理数据面密钥。三条护栏：

- **数量上限** —— `settings.user_key_limit`（默认 `5`；`0` = 不限）。超限返回
  `400 key limit reached (limit N)`。
- **模型范围** —— 新建或更新的密钥只能绑定「该用户名下**任意**已有密钥出现过的模型」。
  绑定集合外模型返回 `400 model not available for this user`；若用户完全没有可绑定模型，
  返回 `400 no available models, please contact an administrator`。
  通配绑定（`service_model_id: 0`）不扩大该范围：仅持有通配密钥的用户仍视为无可绑定模型。
- **MCP 授权范围** —— 用户面可读 `mcp_servers`（§3.3），新建或更新时也只能选「该用户名下
  已有密钥已授予的服务器与工具并集」（用户级并集，不是全站级）。超出返回
  `403 mcp server not available for this user` 或 `403 mcp tool not available for this user`；
  请求在落库前整体校验，不会留下半更新。

隔离：密钥不存在**或**不属于本人一律返回 `404 key not found`，避免通过 id 探测。

方法：`POST /api/user/keys`、`GET /api/user/keys`、`GET /api/user/keys/{id}`、
`PUT /api/user/keys/{id}`、`DELETE /api/user/keys/{id}`、
`POST /api/user/keys/{id}/rotate`。

密钥对象形状与管理面一致（§3.3）。`token` 仅在创建与 rotate 时返回。

#### POST /api/user/keys

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|------|------|------|--------|------|
| `name` | string | 否 | `""` | |
| `max_tokens` | integer | 否 | `0` | `<= 0` 表示不封顶。 |
| `bindings` | array | 否 | 无 | `[{service_model_id}]`；每一项都必须在用户范围内（该用户已有任一密钥绑定过的下游服务模型）。不接受通配 `service_model_id: 0`，返回 `403 model not available for this user`。 |
| `mcp_servers` | array | 否 | 无 | `[{server_id, allowed_tools}]`；必须在已有密钥的授权并集内，`allowed_tools` 为空表示「该服务器全部工具」，但不得绕开已收窄的工具上限。 |

`token_quota_rules`（密钥级配额）在用户面**只读**：接口会返回该字段，但用户面的写入会被忽略（仅管理员可配置密钥级配额）。

```bash
curl -X POST http://127.0.0.1:8080/api/user/keys \
  -H "Authorization: Bearer <USER_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"name": "my-key", "max_tokens": 4096,
       "bindings": [{"service_model_id": 1}]}'
```

响应 `201 Created` —— 带一次性 `token` 的密钥对象。

| 状态码 | 条件 |
|--------|------|
| 201 | 已创建。 |
| 400 | JSON 非法；已达数量上限；模型超出允许范围；无可绑定模型；绑定集合非法。 |
| 403 | `mcp_servers` 超出用户级授权并集；`bindings` 含 `service_model_id: 0`（`model not available for this user`）。 |
| 404 | 目标用户不存在。 |

#### GET /api/user/keys

```json
{"keys": [ /* 密钥对象，不含 token */ ]}
```

#### GET /api/user/keys/{id}

响应 `200 OK` —— 单个密钥对象（无 `token`）；不存在或非本人时 `404 key not found`。

#### PUT /api/user/keys/{id}

局部更新。

| 字段 | 类型 | 说明 |
|------|------|------|
| `name` | string | |
| `max_tokens` | integer | |
| `enabled` | bool | |
| `bindings` | array | 出现时整体替换绑定，并重新按模型范围校验；不接受通配 `service_model_id: 0`（`403 model not available for this user`）。 |
| `mcp_servers` | array | 出现时整体替换 MCP 服务器授权，并重新按用户级并集校验；`[]` 清空。 |

#### DELETE /api/user/keys/{id}

响应 `200 OK`：

```json
{"ok": true}
```

#### POST /api/user/keys/{id}/rotate

换发新的 `sk-` 凭据，旧凭据立即失效。响应 `200 OK` —— 带一次性 `token` 的密钥对象。

#### GET /api/user/keys/{id}/usage

单个密钥的按日用量趋势（与 `/api/user/usage/summary` 同一套日聚合）。`user` 角色只能查询自己名下的密钥（其余返回 `404 key not found`）；`admin` 可用 `?user_id=` 查询任意密钥。

| 参数 | 类型 | 说明 |
|------|------|------|
| `start` / `end` | string | `YYYY-MM-DD`（业务时区，含首含尾）；两者都不传时默认**最近 30 天**。 |

```json
{
  "key_id": 3,
  "group_by": "date",
  "start": "2026-09-03",
  "end": "2026-10-02",
  "rows": [
    {"date": "2026-10-02T00:00:00Z", "prompt_tokens": 120, "completion_tokens": 40,
     "total_tokens": 160, "prompt_cache_read_tokens": 0, "prompt_cache_write_tokens": 0,
     "request_count": 1}
  ]
}
```

## 5. MCP 面

MCP 面把管理面登记的上游 MCP 服务器聚合成带鉴权、密钥级授权与工具调用审计的下游
MCP 端点。路由始终注册；未登记任何上游服务器时列表为空。接入方式、三张表与保留期见
[docs/deploy.zh-CN.md](deploy.zh-CN.md)，能力说明、客户端接入示例与授权语义见
[docs/mcp.zh-CN.md](mcp.zh-CN.md)。

| 方法 | 路径 | 说明 |
|------|------|------|
| POST | `/mcp` | 聚合端点，Streamable HTTP JSON-RPC |
| GET | `/mcp` | 聚合端点的 SSE 流 |
| DELETE | `/mcp` | 结束会话 |
| GET | `/mcp/enabled` | 开关探测，免鉴权，只回 `{"enabled": true}` |
| POST | `/mcp/{name}` | 单服务器端点（Streamable HTTP JSON-RPC） |
| GET | `/mcp/{name}` | 单服务器端点的 SSE 流 |
| DELETE | `/mcp/{name}` | 结束会话 |
| GET | `/mcp/sse` | 旧版 SSE：建流 |
| POST | `/mcp/sse` | 旧版 SSE：消息回传（带 `?sessionid=`） |

静态路由比 `/mcp/{name}` 优先：`/mcp/enabled`、`/mcp/sse` 都命中自己的 handler；
`/mcp/a/b` 为 404。`GET /mcp/enabled` 只能返回布尔开关，不返回目录或授权信息。
`/mcp/sse/messages` **不注册**：旧版 SSE 的 `endpoint` 事件直接给出带 `?sessionid=` 的
回传 URL，客户端按该 URL POST 即可。

### 鉴权与授权

- 每个 MCP HTTP 请求（含带 session id 的 GET/POST/DELETE）都重新鉴权一次。取 token 时
  `x-api-key` 优先，回落 `Authorization: Bearer`；两者都是数据面密钥 `sk-…`。
  缺失返回 `401 missing API key`，密钥不存在/禁用/过期返回 `401 invalid API key`（不可区分），
  过期密钥同样发出一次 `key.expired` 事件。
- 准入后按 `api_key_mcp_servers` 计算本次可访问的服务器集合；停用/删除的服务器不在注册表内，
  不会被凭空造出来。聚合端点可用 `?servers=a,b` 或 `x-mcp-servers: a,b`（查询参数优先）
  **收窄**范围，绝不能扩大；`/mcp/{name}` 要求该 name 在授权集合内，否则
  `403 MCP server is not available to this key`。
  该收窄在每个走 `sk-` 鉴权的 Streamable HTTP 请求上逐次重算（含带会话 id 的 GET/DELETE）。
  旧版 `/mcp/sse` 是例外：服务器集合在建流 GET 时确定，之后逐请求与当前授权求交，SSE POST
  不接受这两个参数；收窄也不作用于单服务器端点 `/mcp/{name}`。
- 密钥级 `allowed_tools` 再收窄工具：`[]` 表示该服务器全部工具。服务器级
  `tool_denylist` 优先于 `tool_allowlist`，两者对所有密钥生效，不能被密钥授权绕过。
- 会话与建连时的密钥绑定：旧版 SSE 用别人 `sessionid` POST 返回 `401`；Streamable HTTP
  复用别人的 `Mcp-Session-Id` 返回 `403 session does not belong to this key`，都不得复用
  别人的工具范围。

工具名 = `{prefix}-{tool}`，`prefix` 取服务器 `alias`（空则 `name`），工具目录默认缓存 60 秒（上游 TTL 提示更短时取更短者）并在
管理面写操作后失效。`tools/list` 只列该密钥可见的工具；`tools/call` 传未授权工具名返回
JSON-RPC `-32602`，上游不可用/超时/凭据停用返回 `-32603`（不回落到其他凭据）。工具目录总数
超过 2000 时截断并在 `_meta["aigate/truncated"]` 标记。

每个请求生成一个 32 位十六进制 `X-AIGate-Request-Id` 响应头，与 `mcp_tool_calls.request_id`
对账。审计表只记元数据（会话 id、密钥/用户/分组 id、服务器、工具名、请求/响应字节数、
`is_error`、`error_kind`、`latency_ms`），**不记工具调用正文，也不记任何凭据明文**；
`error_kind` 是封闭枚举：`""`、`upstream_timeout`、`upstream_unreachable`、`upstream_error`、
`invalid_arguments`、`tool_not_found`、`forbidden`。写入异步、队列满即丢弃计数，绝不阻塞
MCP 请求；保留期由 `-mcp-call-retention-days`（默认 30，`0` = 永久保留）控制。

## 6. 健康检查

### GET /healthz

无需鉴权。

响应 `200 OK`：

```json
{"status": "ok"}
```

## 7. 构建信息

### GET /version

无需鉴权。返回当前运行二进制的构建与启动身份，供运维核对一次部署实际服务的是哪份代码、哪个 commit。
响应只含构建元数据，不含任何配置、依赖或内部端点信息。

响应 `200 OK`：

```json
{
  "version": "v0.1.0",
  "commit": "b5744933e2f316b6d50f780ed7f7c7fb1cb87dcc",
  "build_time": "2026-11-23T03:49:23Z",
  "dirty": true,
  "go_version": "go1.27.5",
  "started_at": "2026-11-23T05:56:29Z"
}
```

| 字段 | 含义 |
|------|------|
| `version` | 构建期注入的字符串（`-ldflags`），未注入时回落到编译内置默认值。`make build` 注入的是 `git describe --tags --always --dirty`（例如 `v0.1.0-59-g6d75021-dirty`），**不是**严格 SemVer，不要按 SemVer 解析。 |
| `commit` | 完整 git commit；优先取注入值，其次取 Go 工具链写入的 VCS 元数据，都没有时为 `unknown`。 |
| `build_time` | 构建（即 commit）时间，RFC3339 UTC；不可得时为 `unknown`。 |
| `dirty` | 构建时工作区是否有未提交改动；为 `true` 说明该二进制不对应任何 git commit。只对直接在工作区构建出的二进制有意义：Docker 与 CI 构建复制的是干净树，恒为 `false`。 |
| `go_version` | 编译所用的 Go 工具链版本。 |
| `started_at` | 进程启动时间，RFC3339 UTC；未记录时为 `unknown`。 |

## 8. 附录

### 状态码汇总

| 状态码 | 出现位置 | 含义 |
|--------|----------|------|
| 200 | 全部层面 | 成功；`DELETE` 返回 `{"ok": true}`。 |
| 201 | 管理面写接口（models、credentials、keys、users、groups、webhooks、mcp servers）与用户面密钥创建 | 资源已创建。 |
| 400 | 全部层面 | 请求体格式错误、路径 id 非法，或字段/业务校验失败。 |
| 401 | 全部层面 | 凭据缺失、格式错误、不存在或已禁用。 |
| 403 | 管理面 / 用户面 / MCP 面 | 管理面：凭据有效但角色不是 `admin`；用户面：`mcp_servers` 超出用户级授权并集；MCP 面：服务器未授权或会话不属于该密钥。 |
| 404 | 管理面 / 用户面 | 目标资源不存在（或不属于本人）。 |
| 409 | 管理面 | 凭据仍被模型或 MCP 服务器引用，无法删除；MCP 服务器名称/前缀重复；同一 `effective_at` 的价目或汇率已存在。 |
| 429 / 403 | 数据面 | 配额超限；确切状态码由 `-quota-exceeded-status` 决定（默认 `429`），并带 `Retry-After` 头。响应体带 `unit`（`token` / `cost`），金额规则另带 `currency`（§3.10）。 |
| 429 | 数据面 | 限流超限（仅三个入口）；**恒为** `429`，与 `-quota-exceeded-status` 无关，带 `Retry-After`（秒，≥ 1）。chat/responses 用 OpenAI 风格错误体，`/v1/messages` 用 Anthropic `rate_limit_error` 信封（§2「429 限流」）。 |
| 500 | 全部层面 | 内部错误。 |
| 503 | 数据面 / 护栏测试接口 | `fail_closed` 护栏失败（`guardrail_unavailable`），或护栏引擎不可用。 |
| 502 | 数据面 | 上游连接失败，或上游响应无法转换。 |

### 鉴权失败语义：401 vs 403

| 条件 | 状态码 | `message` |
|------|--------|-----------|
| 头缺失、非 `Bearer …`，或 token 不存在 | 401 | `missing or invalid bearer token` |
| token 有效但用户被禁用 | 401 | `user is disabled` |
| token 有效、用户启用，但角色不允许 | 403 | `insufficient role` |

数据面上，未携带凭据返回 `401 missing API key`；「密钥不存在」与「密钥被禁用」不可区分，
均返回 `401 invalid API key`。在 `/v1/messages` 上，同类情形返回 `401` 且
`error.type = authentication_error`。

MCP 面沿用 `401 missing API key` / `401 invalid API key`，并增加
`403 MCP server is not available to this key` 与 `403 session does not belong to this key`；
用户面越权自授 MCP 服务器/工具返回 `403 mcp server not available for this user` /
`403 mcp tool not available for this user`。MCP 会话内发生的工具错误走 JSON-RPC 错误码
（`-32602` / `-32603`），不是 HTTP 状态码。

### webhook 事件交付

**信封。** 每次投递向订阅 URL `POST` 一个 JSON body：

```json
{
  "id": "11",
  "type": "quota.exceeded",
  "created_at": "2026-09-01T16:00:00Z",
  "data": { }
}
```

`id` 即投递 ID（与 `/admin/webhooks/{id}/deliveries` 的行 id 一致）；`created_at` 为 UTC。

**请求头。**

| 头 | 值 |
|----|----|
| `Content-Type` | `application/json` |
| `X-Gateway-Event` | 事件类型（如 `request.completed`） |
| `X-Gateway-Delivery` | 投递 ID |
| `X-Gateway-Signature` | `sha256=<hex(hmac-sha256(secret, 原始 body))>` |

校验签名：用订阅 secret 对**原始请求 body** 计算 HMAC-SHA256 并 hex 编码，与 `sha256=`
之后的值比较。

**投递语义。**

- 投递异步、由单 consumer 串行处理，绝不阻塞数据面。
- 单次尝试超时 **10 秒**；非 2xx 响应或网络错误都会触发重试。
- **至多 3 次尝试**；第 2、3 次尝试前分别等待 **1s** 与 **5s**。
- 每次尝试都更新投递记录（`attempts`、`last_status`、`last_error`），最终落终态
  `success` 或 `failed`。
- 事件队列（`-webhook-buffer`，默认 `256`）有界：队满时新事件被丢弃并计数
  （`webhook_dropped`），而非阻塞调用方。
- 重试复用同一投递 ID，因此接收端可能多次收到同一事件。请按**至少一次**语义处理，并用
  `X-Gateway-Delivery` 去重。最后一次尝试失败后事件不再重发。

**事件类型与 `data` 字段。**

| `type` | 触发时机 | `data` 字段 |
|--------|----------|-------------|
| `request.completed` | 一次数据面转发（含流式）完成。 | `api_key_id`、`user_id`、`group_id`、`model`、`provider`、`status_code`、`latency_ms`、`usage`（`prompt_tokens`、`completion_tokens`、`total_tokens`、`prompt_cache_read_tokens`、`prompt_cache_write_tokens`） |
| `quota.exceeded` | 请求因配额校验被拒绝。 | `api_key_id`、`user_id`、`group_id`、`model`、`kind`（`global` / `model` / `user` / `key`）、`limit`、`used`（`unit=cost` 的规则为平台结算币种纳元，token 规则为 token 数；`limit` 为规则配置值） |
| `key.disabled` | 管理员禁用或删除密钥。 | `key_id`、`name`、`user_id`、`reason`（`disabled` / `deleted`） |
| `key.expired` | 密钥在 `expires_at` 之后被使用（首次拒绝时发出，同一有效期内只发一次）。 | `key_id`、`name`、`user_id` |
| `guardrail.blocked` | `pre_call` 或 `post_call` 护栏拒绝内容。 | `request_id`、`guardrail`、`kind`、`stage`、`model`、`categories` |
| `guardrail.flagged` | 护栏命中但只记录（`log` / `flag`）。 | `request_id`、`guardrail`、`kind`、`stage`、`model`、`categories` |
| `guardrail.error` | 护栏自身失败（含 `fail_closed` 不可用）。 | `request_id`、`guardrail`、`kind`、`stage`、`model`、`categories`、`error_type` |

只有 `enabled=true` 且 `event_types` 为空或包含该类型的订阅才会收到。

### 密钥加密

网关可用 AES-256-GCM 对密钥类列做静态加密：

| 事项 | 说明 |
|------|------|
| 覆盖列 | `credentials.secrets_json`、`webhooks.secret`。模型行不再自带密钥，上游密钥只存在于凭据库。 |
| 密文格式 | `enc:v1:` + base64(nonce ‖ ciphertext)；带前缀的值按密文处理，其余按明文。 |
| 主密钥 | 64 位 hex 或 base64（解码后 32 字节），经 `-master-key` / `AIGATE_MASTER_KEY` 注入。 |
| 未配置 | 明文存储并在启动时输出告警；读取照常可用。 |
| 已配置 | 新增/更新值加密；存量明文行在迁移前保持原样。 |
| 迁移 | `-migrate-encrypt` 就地加密存量明文行后退出，输出 `migrated`/`skipped`/`failed`；幂等且需主密钥。 |

完整操作手册（含「务必备份主密钥」的告诫——主密钥丢失将使所有密文不可读）见
[docs/deploy.zh-CN.md](deploy.zh-CN.md)。

### 运行须知

| 事项 | 说明 |
|------|------|
| 请求日志 / 回调采集 | 请求/响应采集（请求日志与 callback 中间件）只覆盖 `/v1/chat/completions`、`/v1/messages`、`/v1/responses`、`/v1/decisions`、`/v1/systemone`；本次 `/v1/embeddings` **不采集**。 |
| 上游 URL 拼接 | 见下方「上游 URL 拼接规则」。`url` 末尾的斜杠会被去除。 |
| SSRF 策略 | 出站请求（上游与 webhook 接收端）始终经 URL、拨号与重定向校验。私网/回环地址**默认放行**；以 `-allow-private-upstreams=false`（或 `AIGATE_ALLOW_PRIVATE_UPSTREAMS=false`）启动收紧为严格模式。永久拒绝集（云元数据、link-local、未指定、多播、TEST-NET）在任何配置下都拦截。 |
| 请求体大小 | 数据面默认每请求 200 MiB（可用 `-max-request-body-mb` 调整）、管理面与用户面 1 MiB；超限直接拒绝（数据面 413、管理面/用户面 400），不截断。 |
| 业务时区 | 仅影响配额窗口与用量/日期记账口径，不改变 API 响应。 |
| 用量写入 | 用量异步写入；极端负载下可能丢失少量条目，网关不承担计费真源职责。 |
| 投递保留 | `webhook_deliveries` 记录无限保留——没有 TTL、裁剪或表容量上限。 |

#### 上游 URL 拼接规则

`ai_model.protocol_type`（`up` 行的协议值，请求字段仍为 `model_type`）的取值 `url` 语义**不一致**——配置模型时务必逐条对照：

| `protocol_type` | `url` 应写成 | 网关实际请求的地址 |
|--------------|--------------|--------------------|
| `openai-completions` | `<host>/v1` | `<url>/chat/completions` |
| `openai-responses` | `<host>/v1` | `<url>/responses` |
| `anthropic-messages` | `<host>`（**不含** `/v1`） | `<url>/v1/messages` |
| `openai-decisions` | `<host>/v1` | `<url>/decisions` |
| `systemone` | `<host>/v1` | `<url>/systemone` |
| `gemini-generate-content` | `https://generativelanguage.googleapis.com/v1beta` | `<url>/models/{model}:generateContent`（流式 `<url>/models/{model}:streamGenerateContent?alt=sse`） |
| `openai-embeddings` | `<host>/v1` | `<url>/embeddings` |

`url` 末尾的斜杠会被去除。因此：
`https://api.openai.com/v1` 配 `openai-responses` → `https://api.openai.com/v1/responses`；
同一条 `url` 配 `anthropic-messages` → 变成 `https://api.openai.com/v1/v1/messages`（错误）。

`protocol_type` 为空或未知取值时按 `openai-completions` 处理（兼容历史数据）；新建模型建议显式填写。

#### Gemini 上游（`gemini-generate-content`）的限制

- **只支持单候选**：`n > 1` 返回 400。
- **图片**：`image_url` 只能是 `https://` 且带文件扩展名（`.png`/`.jpg`/`.jpeg`/`.webp`/`.gif`/`.heic`/`.heif`），
  或 base64 data URI。网关**不会下载**图片，`https` URL 由 Google 抓取；
  扩展名缺失或 `http://` 直接 400。
- **思考签名**：Gemini 3.x / 2.5 的多轮工具调用依赖 `thoughtSignature`，网关把它编进
  返回的 `tool_calls[].id`（形如 `call_xxx_ts_<签名>`）。客户端回传时需原样带回 `id`。
  经 `/v1/responses` 入口时签名会降级为 Gemini 的跳过哨兵（该入口不保留 reasoning）。
- **不支持**：音频、视频、PDF 输入；`googleSearch` / `codeExecution` 等 Google 侧工具；
  Vertex AI 端点；`cachedContents` 显式缓存管理。

#### Responses 有状态能力与保留期

| 事项 | 说明 |
|------|------|
| 存储开关 | `-allow-response-storage`（`AIGATE_ALLOW_RESPONSE_STORAGE`，默认 `true`）。置 `false` 后全部请求按 `store:false` 处理，`store:true` / `previous_response_id` / `conversation` / `background` 一律 `400`。 |
| 保留期 | `-response-retention-days`（`AIGATE_RESPONSE_RETENTION_DAYS`，默认 `7`）：`response_states` 行的保留天数；`0` = 永不清理；取值须在 `0`–`36500` 之间。网关启动时清理一次，此后每小时清理一次。 |
| 后台超时 | `-response-background-timeout`（`AIGATE_RESPONSE_BACKGROUND_TIMEOUT`，默认 `30m`）：`background:true` 任务的总时长上限；须为正数。 |
| 落库内容 | 每行保存请求体改写后的 `items` 累积快照（不含 `instructions`）与响应体。**对话正文属于用户数据**，请据保留期与合规要求配置开关。 |
| 过期 | 行被清理后，其 ID 不能再作为 `previous_response_id`（`404`）；以它为最新行的 `conversation` 回退到上一行。 |

### 请求日志配置

请求日志是可替换实现的能力，**默认关闭**。核心只保留下面三项「如何把配置交给插件」
的设置；JSON 内容归实现所有（见
[docs/request-log.zh-CN.md](request-log.zh-CN.md)）。

| Flag | 环境变量 | 默认值 | 说明 |
|------|----------|--------|------|
| `-request-log` | `AIGATE_REQUEST_LOG` | `none` | 实现名：`none` / `sqlite` / `es`；未知名字在启动阶段拒绝。 |
| `-request-log-config` | `AIGATE_REQUEST_LOG_CONFIG` | （空） | 内联 JSON 对象，原样交给实现；非空时必须是合法 JSON 对象。 |
| `-request-log-config-file` | `AIGATE_REQUEST_LOG_CONFIG_FILE` | （空） | JSON 配置文件路径，优先于 `-request-log-config`；ES 凭据建议放这里，避免出现在命令行。 |

核心存储 schema 未变，**不需要 SQL 迁移**。
