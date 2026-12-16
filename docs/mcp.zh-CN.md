# MCP 网关

MCP 网关是**可选开启的能力**（站点级开关，不是插件链）。它把管理面登记的上游 MCP
服务器聚合成一个下游 MCP 端点：用同一把数据面密钥（`sk-…`）鉴权，按密钥授权服务器与工具，
给工具名加服务器前缀，逐请求复核会话归属，并把工具调用元数据写入审计表。它**默认关闭**：
`-mcp-enabled=false`（默认）时整段 `/mcp*` 与 `/admin/mcp/*` 路由都不注册，全部返回 404，
既有 LLM 数据面行为不变；启用不需要额外服务，但 MySQL 存量实例要补增量脚本。

本文是能力说明、客户端接入示例与鉴权/授权语义的事实源。HTTP 契约（端点、字段、错误码）
见 [API.zh-CN.md](API.zh-CN.md) §3.13 与 §5、[openapi.yaml](openapi.yaml)；部署与配置见
[deploy.zh-CN.md](deploy.zh-CN.md)；管理台页面见 [WEBUI.zh-CN.md](WEBUI.zh-CN.md)。
英文镜像见 [mcp.md](mcp.md)、[API.md](API.md) 与 [deploy.md](deploy.md)。

## 核心配置

| Flag | 环境变量 | 默认值 | 说明 |
|------|----------|--------|------|
| `-mcp-enabled` | `AIGATE_MCP_ENABLED` | `false` | 站点级开关；`false` 时不注册任何 MCP 路由。 |
| `-mcp-call-retention-days` | `AIGATE_MCP_CALL_RETENTION_DAYS` | `30` | `mcp_tool_calls` 保留天数（`0` = 永久保留）；须 >= 0 且 <= 36500。 |

优先级为 flag > 环境变量 > 默认值。完整配置表见 [deploy.zh-CN.md](deploy.zh-CN.md)。
上游单次调用超时按服务器配 `timeout_seconds`（默认 60），只作用于单次 RPC 的 context，
不设 `http.Client.Timeout`：SSE 是长连接，client 级超时会周期性掐断会话。
工具目录默认缓存 60 秒（上游声明更短 TTL 提示时取更短者），目录并发上限 16，单次 `tools/list` 工具总数上限 2000
（超限截断并在 `_meta["aigate/truncated"]` 标记）。

## 启用步骤

1. **建表**：全新安装导入 `sql/init.sql` 即可（已含全部表）；已部署的 MySQL 实例执行
   `sql/20261214-mcp-gateway.sql`。该脚本只含 `CREATE TABLE IF NOT EXISTS`，**可以重复执行**，
   与另外四个不可重跑的增量脚本不同。SQLite 由 AutoMigrate 在启动时补齐。
2. **开开关**：以 `-mcp-enabled=true`（或 `AIGATE_MCP_ENABLED=true`）重启网关。
   此时 `GET /mcp/enabled` 免鉴权返回 `{"enabled": true}`，只回布尔开关、不含目录或授权信息。
3. **登记上游服务器**：`POST /admin/mcp/servers`，必要时先建凭据再用
   `auth_mode=credential`。可用 `POST /admin/mcp/servers/test` 在未保存前探测连通性，
   或 `POST /admin/mcp/servers/{id}/test` 探测已保存服务器；`GET /admin/mcp/servers/{id}/tools`
   看完整工具目录（含被过滤掉的，逐项标 `allowed`）。写操作会立刻重载注册表并失效目录缓存。
4. **给密钥授权**：`PUT /admin/keys/{id}` 的 `mcp_servers` 是**全量替换**字段，形如
   `[{"server_id": 1, "allowed_tools": ["echo"]}]`；`allowed_tools` 为 `[]` 表示该服务器
   全部工具（仍受服务器级白/黑名单约束）。省略该字段表示不改动。管理面 `POST /admin/keys`
   **不接受**该字段；用户面 `POST|PUT /api/user/keys` 接受，但只能选「该用户名下已有密钥
   已授予的服务器与工具并集」，超出即 403，防止普通用户自授任意 MCP 服务器。
5. **客户端接入**：见下文「客户端接入示例」。

三张表：`mcp_servers`（注册表）、`api_key_mcp_servers`（密钥级授权）、
`mcp_tool_calls`（工具调用审计）。删除服务器会同事务清掉引用它的授权行；删除仍被 MCP
服务器引用的凭据会返回 409
`credential is referenced by %d mcp server(s); detach them before deleting`。

## 端点

| 方法 | 路径 | 说明 |
|------|------|------|
| POST | `/mcp` | 聚合端点，Streamable HTTP JSON-RPC |
| GET | `/mcp` | 聚合端点的 SSE 流 |
| DELETE | `/mcp` | 结束会话 |
| GET | `/mcp/enabled` | 免鉴权开关探测，只回 `{"enabled": true}` |
| POST / GET / DELETE | `/mcp/{name}` | 单服务器端点，只暴露这一台 |
| GET | `/mcp/sse` | 旧版 SSE：建流 |
| POST | `/mcp/sse` | 旧版 SSE：消息回传（带 `?sessionid=`） |

`/mcp/enabled`、`/mcp/sse` 是字面量路由，比 `/mcp/{name}` 优先；`/mcp/a/b` 为 404。
`/mcp/sse/messages` **不注册**：旧版 SSE 的 `endpoint` 事件给出带 `?sessionid=` 的回传
URL，客户端按该 URL POST 即可。聚合端点可用 `?servers=a,b` 或 `x-mcp-servers: a,b`
（查询参数优先）**收窄**本次范围，名字按 `name` 或 `alias` 匹配，绝不能扩大授权集合。
该收窄在**每个**走 `sk-` 鉴权的 Streamable HTTP 请求上逐次重算（含带会话 id 的
GET/DELETE）。旧版 `/mcp/sse` 不同：服务器范围在 `GET /mcp/sse` 建流时确定（SDK 的
handler ctx 派生自该 GET），之后每个请求只把该冻结集合与密钥当前授权求交（只收窄不扩大），
密钥级 `allowed_tools` 每请求重读。`/mcp/sse` 的消息回传 POST **不支持** `?servers=` /
`x-mcp-servers` 收窄参数；单服务器端点 `/mcp/{name}` 不做收窄。

## 鉴权与授权语义

- 每个 MCP HTTP 请求（含带 session id 的 GET/POST/DELETE）都重新鉴权一次。取 token 时
  `x-api-key` 优先、回落 `Authorization: Bearer`，两者都是 `sk-…` 数据面密钥；不接受
  查询串里的 token。密钥哈希查库、`enabled` 与过期判定同数据面口径（过期同样发出一次
  `key.expired` 事件）。缺失为 `401 missing API key`，不存在/禁用/过期统一为
  `401 invalid API key`，不区分具体原因。
- 准入后按 `api_key_mcp_servers` 算本次可访问的服务器集合；停用/删除的服务器不在注册表内，
  不会被凭空造出来。单服务器端点还要求 `name` 在授权集合内，否则
  `403 MCP server is not available to this key`。Streamable HTTP 的范围逐请求现算，经内部头
  交给中间件；SDK handler ctx 派生自建连请求，只承载收窄回落值。旧版 SSE 是例外：建流 GET 的
  服务器范围放进该 GET 的 ctx（SDK handler ctx 由此派生），之后逐请求只与当前授权求交；
  工具级授权仍每请求重读，`?servers=` / `x-mcp-servers` 不作用于 SSE POST。
- 三层工具收窄依次生效：服务器级 `tool_denylist`（优先）→ 服务器级 `tool_allowlist` →
  密钥级 `allowed_tools`。任何一层都不能被下层绕过；`tools/list` 只列最终可见的工具，
  `tools/call` 传未授权工具名返回 JSON-RPC `-32602`。
- 上游凭据由 `auth_mode` 注入：`none` 不注入，`credential` 引用凭据保险柜里的凭据，
  按调用实时解析（停用后调用返回 `-32603` 且不回落到其它凭据）。`custom_headers` 只接受
  字符串 value，禁止设置 `Authorization` / `x-api-key`；跨主机重定向会剥掉凭据头，
  出站链路沿用 [deploy.zh-CN.md](deploy.zh-CN.md) 的 SSRF 策略（云元数据地址等永久拒绝集
  在任何配置下都拦截）。
- 响应、WebUI 页面与审计表都不出现上游凭据明文；管理面服务器对象只回 `credential_id`。

**会话绑定。** 建连时把会话 id 绑定到那把密钥，逐请求复核：旧版 SSE 用另一把密钥向同一
`sessionid` POST 返回 401；Streamable HTTP 带别人的 `Mcp-Session-Id` 返回
`403 session does not belong to this key`。两种传输都不允许复用别人的工具范围。

## 工具命名与目录

工具名 = `{prefix}-{tool}`，`prefix` 取服务器 `alias`（空则 `name`），写入时算出并唯一；
`name` / `alias` 必须匹配 `^[A-Za-z0-9][A-Za-z0-9_.]{0,63}$`（`-` 是分隔符，不允许），
且不得是路由保留字 `enabled` / `sse` / `toolsets`。反解工具名按已知前缀最长匹配，
不按第一个 `-` 切。目录拉取会跟随上游 `tools/list` 分页，默认缓存 60 秒（上游 TTL 提示更短时取更短者）；单台服务器失败
不影响聚合端点其它服务器，全部失败才返回 `-32603`。

## 审计与保留期

每次 `tools/call` 写一行 `mcp_tool_calls`：32 位十六进制 `request_id`（同时是
`X-AIGate-Request-Id` 响应头）、`session_id`、密钥/用户/分组 id、服务器、上游原始工具名与
带前缀工具名、请求/响应字节数、`is_error`、`error_kind`、`latency_ms`；`cost_nanos` 列已由 0.4.0 从旧微元列更名为纳元（当前无读写方，仅预留）。**不记调用正文、
不记凭据明文**。`error_kind` 是封闭枚举：`""`、`upstream_timeout`、`upstream_unreachable`、
`upstream_error`、`invalid_arguments`、`tool_not_found`、`forbidden`。写入是异步有界队列，
满即丢弃计数、绝不阻塞请求；网关启动时清理一次、此后每小时按
`-mcp-call-retention-days` 清理过期行。请求日志插件（`-request-log`）在 M1 **不覆盖**
MCP 路径，见 [request-log.zh-CN.md](request-log.zh-CN.md)。

## 客户端接入示例

示例里的 `<SK_TOKEN>`、`<ADMIN_TOKEN>`、`<AIGATE_PUBLIC_HOST>` 都是占位符；不要提交真实
token 或内部端点。`http://127.0.0.1:8080` 只是本地默认监听地址。

### Claude Code

```bash
claude mcp add --transport http aigate http://127.0.0.1:8080/mcp \
  --header "x-api-key: <SK_TOKEN>"
```

或在 `~/.claude.json` 里配置：

```json
{
  "mcpServers": {
    "aigate": {
      "type": "http",
      "url": "http://127.0.0.1:8080/mcp",
      "headers": {"x-api-key": "<SK_TOKEN>"}
    }
  }
}
```

只连某一台服务器时用 `http://127.0.0.1:8080/mcp/<name>`；客户端只支持旧版 SSE
时用 `http://127.0.0.1:8080/mcp/sse`。

### Cursor

项目级 `.cursor/mcp.json`：

```json
{
  "mcpServers": {
    "aigate": {
      "url": "http://127.0.0.1:8080/mcp",
      "headers": {"x-api-key": "<SK_TOKEN>"}
    }
  }
}
```

不支持 `x-api-key` 的客户端可改用 `Authorization: Bearer <SK_TOKEN>`；两者等价，
`x-api-key` 优先。可在 URL 上加 `?servers=<name1>,<name2>` 主动收窄可见工具范围。

### OpenAI SDK（远程 MCP 工具）

```python
from openai import OpenAI

client = OpenAI()
resp = client.responses.create(
    model="<MODEL_ID>",
    input="Use the registered tools to answer the question.",
    tools=[{
        "type": "mcp",
        "server_label": "aigate",
        "server_url": "https://<AIGATE_PUBLIC_HOST>/mcp",
        "headers": {"x-api-key": "<SK_TOKEN>"},
        "require_approval": "never",
    }],
)
print(resp.output_text)
```

注意：`server_url` 由 OpenAI 服务端发起调用，必须是它可访问的地址（本地回环地址不行，
且通常需要 HTTPS）；密钥经 `headers` 传给 AIGate，OpenAI 侧不会替你做 AIGate 的授权。
M1 没有内嵌桥接（`/v1/responses` 里的 `aigate_proxy` 工具循环属 M4），这里走的是标准
远程 MCP 工具。

### 管理面示例

```bash
# 登记一台上游服务器（先确认它已在凭据保险柜里有凭据）
curl -X POST http://127.0.0.1:8080/admin/mcp/servers \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"name":"github","alias":"gh","transport":"http",
       "url":"https://<UPSTREAM_HOST>/mcp","auth_mode":"credential",
       "credential_id":1,"timeout_seconds":60}'

# 给密钥 7 授权该服务器与 echo 工具（全量替换）
curl -X PUT http://127.0.0.1:8080/admin/keys/7 \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"mcp_servers":[{"server_id":1,"allowed_tools":["echo"]}]}'
```

`POST /admin/mcp/servers/test` 与 `POST /admin/mcp/servers/{id}/test` 一律 200 + `ok`
响应（`{ok, latency_ms, server_name, server_version, tool_count, tools_preview,
error_kind, message}`），失败不回显原始上游错误链。

## 已知限制（后续里程碑）

- M1 只有 `auth_mode=none` / `credential`；上游 OAuth（含 RFC 9728 下游发现）、
  `passthrough` 属 M3，`/.well-known/oauth-protected-resource` 尚未注册。
- toolset、`/mcp-rest/*`、虚拟工具、按次计价与请求日志插件覆盖 MCP 路径属 M2；
  `/v1/responses` / `/v1/chat/completions` 的内嵌工具循环与护栏属 M4。
- 上游 SSE 重连/续传在 M1 关闭；`protocol_version` 由 SDK 协商，不由管理员配置。
- M1 每次 `tools/call` 与目录缓存 miss 都新建上游 client/session，无连接复用与空闲回收
  （§8.3 的上游会话池属 M2）；代价是每次调用多一次 `initialize` 与凭据读，M2 补会话池。
- stateful Streamable/SSE 下客户端直接 TCP 断连在 SDK handler 内不可观测（§8.9 step 7 的
  M1 waiver）：可能在单次 RPC 超时后留下一行虚假的 `upstream_timeout` 审计记录，
  M2 在重连/续传语义期评估。
