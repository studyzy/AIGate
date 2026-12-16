# 请求日志插件

请求日志是一个**可替换实现的能力**（能力级插件），不是插件链。一层边缘中间件包住数据面，
tee 每个推理入口在客户端侧看到的原始请求/响应对，交给所选实现；核心只认插件接口与三个
配置字符串。它**默认关闭**：`-request-log=none`（默认值）不安装中间件、不把任何请求/响应
正文写到磁盘、也不注册管理面读路由。启用**不需要 SQL 迁移**：核心 schema
（`sql/init.sql`）未变。

本文是插件契约、各实现配置与「如何新增实现」的事实源。HTTP 契约（端点、报文、错误码）
见 [API.zh-CN.md](API.zh-CN.md) §3.12 与 [openapi.yaml](openapi.yaml)；英文镜像见
[API.md](API.md) 与 [request-log.md](request-log.md)。
MCP 面（`/mcp*`）不走本插件，见「已知差异与限制」；其调用审计由
[docs/mcp.zh-CN.md](mcp.zh-CN.md) 描述的 `mcp_tool_calls` 承担。

## 核心配置

| Flag | 环境变量 | 默认值 | 说明 |
|------|----------|--------|------|
| `-request-log` | `AIGATE_REQUEST_LOG` | `none` | 实现名。 |
| `-request-log-config` | `AIGATE_REQUEST_LOG_CONFIG` | `""` | 内联 JSON 对象，原样交给实现。 |
| `-request-log-config-file` | `AIGATE_REQUEST_LOG_CONFIG_FILE` | `""` | JSON 文件路径，优先于内联配置。 |

优先级为 flag > 环境变量 > 默认值，且配置文件优先于内联配置。核心只校验**结构**：
实现名非空、非空的内联配置必须是 JSON 对象。对象内容归实现所有——核心里没有
`es_endpoints` 这类字段。未知实现名在启动阶段直接拒绝。

内置实现：`none`（空实现）、`sqlite`、`es`、`cls`。

## 插件契约

`internal/requestlog` 定义接口、具名注册表与选择器。契约文件只依赖标准库；实现文件可用
各自需要的库（sqlite 用 `gorm.io/gorm` + `github.com/glebarez/sqlite`，es 用 `net/http`，
cls 用 `tencentcloud-sdk-go`）。
管理面只依赖窄接口 `Reader`，永远不 import gorm。

```go
type Plugin interface {
    Name() string
    Init(ctx context.Context, raw json.RawMessage) error // 解析/校验自己的配置，建表/索引/连接
    Write(ctx context.Context, entries []Entry) error    // 批量写入，由异步队列调用
    Search(ctx context.Context, q Query) (Page, error)   // 列表读
    Get(ctx context.Context, id string) (*Entry, error)  // 详情读
    Prune(ctx context.Context, before time.Time) (int64, error)
    Retention() time.Duration                            // <= 0 时核心不启动清理循环
    Close() error
}

type Reader interface {   // 管理面只需要它
    Search(ctx context.Context, q Query) (Page, error)
    Get(ctx context.Context, id string) (*Entry, error)
}

type Factory func() Plugin
func Register(name string, f Factory)   // 各实现的 init 调用；重名 panic
func Names() []string                   // 排序输出，用于启动错误提示
func Open(ctx context.Context, name string, raw json.RawMessage) (Plugin, error)
```

`Open` 查注册表、创建实例并调用 `Init`；未知名字返回
`unknown request log implementation %q (available: cls, es, none, sqlite)` 并**拒绝启动**，
不静默兜底。`none` 本身也是注册在表里的实现，与其它名字走同一条代码路径。

`Entry` 是完整记录。`Row`（列表行）是 `Entry` 去掉四个大字段 `request_body`、
`response_body`、`request_headers`、`response_headers`——列表接口绝不回带正文。`Query`
携带全部筛选字段（UTC 值）；`Page` 含 `rows`、`total`、`page`、`page_size`。确切的
JSON 字段名见 [API.zh-CN.md](API.zh-CN.md) §3.12。

每个请求生成一个 16 随机字节（32 位十六进制）的 ID，在 handler 运行前写入响应头
`X-AIGate-Request-Id`，并作为行的 `id` 入库。

## 新增实现三步

所有实现都在**同一个包** `internal/requestlog` 内，因此新文件里的 `init()` 必然被编译进
二进制——`cmd/aigate` 不需要新增 import，核心也不需要改。

1. **在 `internal/requestlog` 新增文件**，实现 `requestlog.Plugin`（以及 `Reader`）：
   自带配置结构体、解析/校验配置并建表/索引的 `Init`，以及 `Write` / `Search` /
   `Get` / `Prune` / `Retention` / `Close`。它自带 schema 与配置，核心一概不知。
2. **在该文件的 `init()` 里调用 `Register(name, factory)`**，例如
   `func init() { Register("myimpl", func() Plugin { return &myImpl{} }) }`。名字必须唯一
   （重复注册直接 panic，与 `registerStrategy` 一致）。
3. **用 `-request-log=<name>` 选中它**，并通过 `-request-log-config` 或（放凭据时更推荐的）
   `-request-log-config-file` 提供它自己的配置。其余都不用改：中间件、队列、清理循环与
   管理面路由都与实现无关。

两种读实现的行为必须对齐：同一份 `Query` 必须返回同一套字段、同一套半开日期语义与同一套
分页窗口，绝不能出现某个筛选在一种实现里生效、在另一种里被悄悄忽略。

## 实现配置

配置是一个 JSON 对象。`{}`（或空值）表示「用实现默认值」；非法配置是启动错误，不做静默归一。

### sqlite

```json
{"path":"request-logs.db","retention_days":7}
```

| 键 | 默认值 | 说明 |
|----|--------|------|
| `path` | `request-logs.db` | SQLite 文件，相对进程工作目录。 |
| `retention_days` | `7` | `0` = 永不清理；上界 `36500`。 |

插件自己打开独立的 SQLite 文件并建 `request_logs` 表与索引。它是**本地单进程存储**——
MySQL 生产部署要共享、可检索的存储请用 `es`。它不改 `sql/init.sql`。

### es

```json
{"endpoints":["http://es:9200"],"index":"aigate-request-logs","retention_days":7,"timeout":"5s"}
```

认证字段（加进同一个对象）：

```json
{
  "endpoints": ["http://es:9200"],
  "index": "aigate-request-logs",
  "username": "elastic",
  "password": "<secret>",
  "api_key": "",
  "retention_days": 7,
  "timeout": "5s"
}
```

| 键 | 默认值 | 说明 |
|----|--------|------|
| `endpoints` | （必填） | ES REST 端点，非空。 |
| `index` | `aigate-request-logs` | 索引名；不存在时带 mappings 创建。 |
| `username` / `password` | `""` | Basic 认证。 |
| `api_key` | `""` | `Authorization: ApiKey <...>`；**与 `password` 二选一**（同时给出报错）。 |
| `retention_days` | `7` | `0` = 永不清理；上界 `36500`。 |
| `timeout` | `5s` | 用 `time.ParseDuration` 解析（如 `5s`、`10s`）。 |

只用标准库 `net/http`（`_bulk` / `_search` / `_doc` / `_delete_by_query`），无新依赖、
无版本探测；目标 ES 8.x/9.x。端点来自运维配置而非请求输入——不要把不可信地址写进去。

当前只使用 `endpoints` 的第一个元素，其余会被忽略；v1 不提供故障转移或负载均衡。

**启动即快速失败（fail-fast）。** 启用 `-request-log=es` 时，`Init` 会在网关启动服务前探测
索引（HEAD），缺失时带 mappings 创建（PUT）。因此**启动之前** ES 必须可达、索引必须可创建，
否则网关拒绝启动；探测受 `http.Client.Timeout`（`timeout`，默认 `5s`）约束。这与运行期行为
的不对称是刻意为之：启动之后 ES 故障只产生告警（异步写入器记录并丢弃批次、清理失败只记日志），
绝不阻塞数据面。

### cls

腾讯云日志服务（CLS）。完整实现 `Write` / `Search` / `Get`，管理面列表与详情、WebUI 请求日志页语义不变。

```json
{
  "region": "ap-guangzhou",
  "topic_id": "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx",
  "secret_id": "<AKID...>",
  "secret_key": "<secret>",
  "timeout": "10s",
  "compress_type": "lz4"
}
```

| 键 | 默认值 | 说明 |
|----|--------|------|
| `region` | （必填） | CLS 地域，如 `ap-guangzhou`。 |
| `topic_id` | （必填） | 日志主题 ID（不是名称）。 |
| `secret_id` / `secret_key` | （必填） | 永久密钥 AK/SK。 |
| `timeout` | `10s` | SDK 请求超时，单位秒（向上取整到秒）。 |
| `compress_type` | `""` | `lz4` / `zstd` / `""`（不压缩）。 |

**没有 `retention_days`。** CLS 无法按条件删除日志，保留期由**日志主题的生命周期配置**负责，
网关不清理（`Retention()` 恒为 `0`，不启动清理循环，`Prune` 是空操作）。

**权限。** 该密钥需要同时具备此主题的**写入**权限与 **`ModifyIndex`**（控制面）权限。凭据优先
通过 `-request-log-config-file` 提供，不要用内联配置，避免出现在进程命令行。

实现基于 `tencentcloud-sdk-go`（云 API 通用 SDK，非 CLS 专用 SDK）的 `DescribeIndex` /
`ModifyIndex` / `SearchLog` / `UploadLog`。`UploadLog` 的 `LogGroupList` 由本包手写的
protobuf 编码（`cls_pb.go`）生成，不依赖 `protoc` 工具链。

**启动即快速失败（fail-fast）。** `Init` 会 `DescribeIndex` 探测索引：不存在时自动 `ModifyIndex`
创建，存在时**校验字段类型**并补齐缺失字段（保留运维已加的规则）；探测失败、鉴权失败、主题不存在、
**已有字段类型不符**（如 `status_code` 被建成 `text`）都拒绝启动——索引类型决定检索语义，类型
错了筛选会静默失效，比启动失败更难排查。

索引字段（`cls.go` 的 `clsIndexFields` 是单一事实源）：`id` / `method` / `path` / `model` /
`api_key_hash` / `error` / `stream` / `truncated` 为 `text`（`stream` / `truncated` 的值为
`"true"` / `"false"`，CLS 无布尔索引），`status_code` / `latency_ms` 为 `long`。四个正文/头
字段**不建索引**。`created_at` **也不建索引**：时间范围由 `SearchLog` 的 `From` / `To` 参数
过滤日志时间戳，不走 CQL；它只作为字段写入，供详情接口还原时间。

**检索**：`SearchLog` 显式使用 CQL（`QuerySyntax=1`）。13 个筛选参数转成 CQL：字符串用
`field:"value"`，数值范围用 `field>=a AND field<=b`（CQL 不支持 `[a TO b]`）。`q` 是自由文本，
其中的 CQL 特殊符号（含 `|`）会被转义后按字面检索——`|` 若不转义会开启 SQL 管道，改变返回列。
最终检索条件超过 12KB（CLS 上限）时返回错误。

**时间窗口**：缺省查询最近 7 天（`Search` / `Get` 都是）。

**总数**：`SearchLogResponse` 没有直接的总数，`Search` 发两次调用——一次原始日志、一次
`<条件> | select count(*)`。count 失败时 `total` 降级为 `0`，结果照常返回。

**分页**：`page_size` 上限为 **500**（与 `queryparams.MaxPageSize` 一致）。CLS 的 `Limit`
可到 1000，但 CLS 无法像 es 的 `_source` 那样在服务端裁剪字段，每条结果都携带完整正文，
因此这里收紧以免一次列表请求占用过多内存。

**拆批与容错**：单 LogGroup 的字节上限 5MB，`Write` 按字节预算（含每字段编码开销）拆分多次
`UploadLog`；某批失败不中断其余批次，只返回首个错误供写入器告警。

## 读接口与全部 13 个筛选参数

`GET /admin/request-logs`（列表）与 `GET /admin/request-logs/{id}`（详情）**仅在启用插件时
注册**，都挂在既有管理面 Bearer 鉴权子树下。列表返回
`{"logs":[Row...],"total":N,"page":P,"page_size":S}`，只含元数据；详情返回完整 `Entry`
（列表行字段之外补出 `request_body`、`response_body`、`request_headers`、
`response_headers`）。

13 个筛选参数全部可选、可组合；`0` / 空串表示「不过滤」：

| # | 参数 | 含义 |
|---|------|------|
| 1 | `start` | 范围起点（含）。 |
| 2 | `end` | 范围终点（语义见下）。 |
| 3 | `api_key_id` | 密钥 ID；由管理面翻译成该密钥当前的 `proxy_token_hash`。密钥不存在 → 404；优先于 `api_key_hash`。 |
| 4 | `api_key_hash` | 直接按凭据 sha256 hex 过滤。 |
| 5 | `model` | 精确匹配从请求体解析出的模型名（下游服务模型名；响应侧回显用同一个下游名）。 |
| 6 | `path` | 精确匹配入口路径，如 `/v1/messages`。 |
| 7 | `status_code` | 精确匹配 HTTP 状态码。 |
| 8 | `stream` | 仅 `true` / `false`。 |
| 9 | `min_latency_ms` | 延迟下界（含端点）。 |
| 10 | `max_latency_ms` | 延迟上界（含端点）；`min > max` → 400。 |
| 11 | `q` | 全文，尽力而为：sqlite 用 `LIKE`、es 用 `multi_match`，不承诺打分一致。 |
| 12 | `page` | 从 1 开始，默认 `1`。 |
| 13 | `page_size` | 默认 `50`，上限 `500`。 |

## 日期与分页语义

两种实现消费同一份已归一化的**半开 UTC 区间 `[start, end)`**：
`created_at >= start AND created_at < end`（绝不用 `BETWEEN`，否则 `end` 当天 00:00
之后的记录会全部漏掉）。

- `start` / `end` 接受 `YYYY-MM-DD`（业务时区整天）或 RFC3339
  （`2026-11-25T10:30:00+08:00` / `...Z`）；取值含 `T` 时按 RFC3339 解析。
- **日期**形式的 `end` **含当日**：靠 `+1 天` 换算成排他上界；**RFC3339** 形式的 `end`
  所给时刻本身即排他上界。
- `start > end` → `400 invalid time range`。
- `page` / `page_size` 默认 `1` / `50`，`page_size` 上限 `500`，并共用
  **`maxResultWindow = 10000`**：`(page-1)*page_size + page_size > 10000` →
  `400 page out of range`。sqlite 的 `OFFSET` 没有该限制，因此校验放在共享解析器里，
  保证两种后端一致。结果按 `created_at DESC`（时间倒序）排列。
- `/admin/request-logs` 的 `YYYY-MM-DD` 按**配置的业务时区**（`-timezone`，默认
  `Asia/Shanghai`）解释为整天（`end` 含当日），与 `/admin/usage/logs` 沿用项目既有的
  「UTC 日历日日期标签」口径（`ParseUsageFilter` / `model.ParseDateLabel`）不同；不要假定
  两个接口的自然日边界一致。
- `created_at` 是**采集完成时刻**（响应写完/流结束），不是请求到达时刻；长时间 SSE 流可能
  跨天，因此按完成时刻所在日归档与筛选。

## rotate 兜底

`api_key_id` 在查询时被翻译成密钥**当前**的 `proxy_token_hash`。密钥 **rotate**（或删除）
后该 hash 会变，所以 `api_key_id` 只能查到 rotate **之后**的记录。**更早的历史行只能用
`api_key_hash` 查到**——即直接传旧凭据的 sha256 hex。这正是保留 `api_key_hash` 直查参数的
原因；若要审计已轮换的密钥，请自行留存旧 hash。

## 安全

- 凭据类头（`Authorization`、`x-api-key`、`Cookie`、`X-Api-Key`、任何 `*-token` /
  `*-key` 头）**一律不入库**；只存 `hex(sha256(token))`，算法与 `model.HashToken` 一致。
  只记录白名单头（`Content-Type`、`Accept`、`User-Agent`、`X-Request-Id`、
  `X-AIGate-*`）。
- **原始配置绝不写日志、绝不出现在 argv 展示里**：启动日志只带实现名。ES 的
  `password` / `api_key`、CLS 的 `secret_key` 就在这份配置里，因此**优先用
  `-request-log-config-file`**（权限受限的文件），不要用内联的 `-request-log-config`——
  后者会让凭据出现在进程命令行。
- 正文是客户端看到的原始字节，每侧上限 1 MiB（超限置 `truncated`）。其中可能含
  prompt 等用户数据，请按合规要求设置保留期；不要把不可信地址写进 `endpoints`。

## 保留期

保留期按实现各自配置，字段为 `retention_days`。`0` 表示**永不清理**；默认 `7` 天，
上界 `36500`（避免 `time.Duration` 溢出）。网关启动时清理一次、此后每小时调用
`Plugin.Prune(ctx, now-retention)` 清理一次；`none` 不启动清理循环。清理是尽力而为——
失败只记日志，不回给调用方。

**CLS 是例外**：它没有 `retention_days`，`Retention()` 恒为 `0`，不启动清理循环；
保留期由 CLS 日志主题的生命周期配置负责。

## schema 归属

每种实现**自带 schema**：sqlite 在自己的文件里对自己的 `request_logs` 表跑
`AutoMigrate`；es 自己创建索引与 mappings；cls 自己探测并创建日志主题的索引。核心
`sql/init.sql` **未改动**，不新增
`autoMigrateModels` 条目，**不需要 MySQL 迁移 / 增量脚本**。存量 MySQL 部署不会多出
新表；启用 `sqlite` 时写到本地独立文件，启用 `es` 时写到配置的集群。两种后端仍须返回
同一套字段、筛选与分页语义，保证管理面接口与 WebUI 契约一致。

## 已知差异与限制

- **M1 的请求日志插件不覆盖 MCP 路径。** `shouldCapture` 目前对 7 条固定推理入口 POST 路径做
  精确查表，`/mcp`、`/mcp/{name}`、`/mcp/sse` 都不在其中；M2 要把 MCP 纳入采集时须改成前缀
  匹配（光加 map 项覆盖不了 `/mcp/{name}`）。MCP 请求自己生成同格式的 32 位十六进制
  `X-AIGate-Request-Id`，但落的是 `mcp_tool_calls.request_id`，只记元数据、不记正文，
  保留期由 `-mcp-call-retention-days` 控制，与本插件的 `retention_days` 互不相干。
- **`q` 的匹配语义不同，不只是打分不同。** sqlite 用字面 `LIKE` 子串匹配，es 用分词的
  `multi_match`（按分析器切词）。同一 `q` 在两种后端可能命中不同的行——这是匹配语义差异，
  不只是上文提到的打分不一致。
- **超过 1 MiB 的正文会丢失尽力解析的元数据。** `model` / `stream` 只从截断后的请求体前缀
  （1 MiB 采集上限）解析；请求体超过 1 MiB 时，不完整的前缀通常解析失败，日志里这两个字段
  会留空。
- **同时带 `x-api-key` 与 `Authorization: Bearer`。** 客户端同时给两者时，日志记录
  `sha256(x-api-key)`（`x-api-key` 优先），但 `/v1/chat/completions` 用 Bearer 密钥鉴权。
  因此按该 Bearer 密钥的 `api_key_id` 过滤可能查不到这一行；应改用实际生效的 `x-api-key`
  的 `api_key_hash`。
- **未知配置键会被拒绝。** `sqlite` 与 `es` 都用 `DisallowUnknownFields`：拼错的键（如
  `retention_day`）是启动错误，不会静默回退到默认 7 天。
- **`es` 仅对 mock 测试，生产前请做真实集群冒烟。** `es` 实现的测试只在进程内的 mock
  Elasticsearch 上进行。生产使用前，请针对真实的 ES 8.x/9.x 集群及其实际 mappings/凭据做
  一次冒烟（建索引、`_bulk`、`_search`、`_delete_by_query`）。
- **`created_at` 精度。** `es` 把 `created_at` 映射为 `date_nanos`，并以 RFC3339Nano
  （纳秒精度）写入；sqlite 保留 Go `time.Time` 的完整精度。两种后端都按
  `created_at DESC, id DESC` 排序，用 `id` 打破并列以保证分页稳定。
- **`cls` 没有 `retention_days`。** 保留期由 CLS 主题的生命周期配置负责，网关不清理。
- **`cls` 必须给时间范围。** `Search` / `Get` 缺省查最近 7 天；`Get` 没有时间参数，因此
  **无法查到 7 天前的单条**。
- **`cls` 写入后不是立即可检索**，存在秒级延迟。
- **`cls` 的 `q` 语义不同**：走 CQL 检索语义，与 `sqlite` 的 `LIKE`、`es` 的 `multi_match`
  都不一致。
- **`cls` 的 `Search` 每次发两次调用**（结果 + `count(*)`），count 失败时 `total` 降级为 0。
- **`cls` 仅对 mock 测试，生产前请做真实集群冒烟。** `cls` 的测试只在进程内 mock 的 CLS
  云 API 上进行。生产前请针对真实 CLS 主题及其实际索引/凭据做一次冒烟（建索引、`UploadLog`、
  `SearchLog`、count）。
- **`cls` 需要 `ModifyIndex` 权限**，因为启动时会自动建索引。
