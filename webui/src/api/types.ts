// 手写类型，对齐 docs/openapi.yaml 与 internal/admin 的请求/响应结构。

export type ID = number;

/**
 * ProviderModel 是 ai_model 表的上游行（kind=up）：一行 = 供应商 + 凭据 + 单上游模型。
 * kind 区分上下游，协议值输出在 protocol_type（请求体仍用 model_type 表示协议）。
 * 密钥只经 credential_id 关联凭据（凭据表保持多密钥项，裁决 36），模型行上没有 api_key。
 */
export interface ProviderModel {
  id: ID;
  /** 资源种类：up / down（合并后的 ai_model 行）。 */
  kind?: string;
  provider: string;
  model_id: string;
  model_name: string;
  url: string;
  credential_id: ID;
  /** 协议值（openai-completions / anthropic-messages 等）；响应字段名 protocol_type。 */
  protocol_type: string;
  billing_mode: string;
  custom_http_headers: Record<string, string> | null;
  compat_options?: Record<string, unknown>;
  quota_day: number;
  enabled: boolean;
  /** 模型计价币种（ISO 4217 三位大写）；空串表示未配置，不参与金额记账。 */
  currency: string;
  /** 是否启用峰谷定价；时段随价目快照保存在 peak_hours。 */
  enable_peak_pricing: boolean;
  /** 是否优先采信上游自报的 usage.cost。 */
  use_upstream_cost: boolean;
  /** 上下文窗口 token 数；0 表示未配置（仅展示）。 */
  context_window: number;
  /** 模型级输出上限；0 表示未配置，>0 时与密钥级上限取较小者。 */
  max_output_tokens: number;
  /** 每分钟请求数上限；0 表示不限（60 秒窗口）。 */
  rpm_limit: number;
  /** 每分钟 token 数上限；0 表示不限（60 秒窗口）。 */
  tpm_limit: number;
  /** 是否支持图片输入（能力声明，当前不拦截）。 */
  supports_image: boolean;
  /** 支持的 reasoning_effort 等级（升序）；未配置时为空数组。 */
  effort_levels: string[];
  /** 当前生效的价目快照；无价目时为 null。 */
  current_price: ProviderModelPrice | null;
  created_at: string;
  updated_at: string;
}

export interface ProviderModelInput {
  provider: string;
  model_id: string;
  model_name: string;
  url: string;
  credential_id?: ID;
  model_type?: string;
  billing_mode?: string;
  custom_http_headers?: Record<string, string>;
  quota_day?: number;
  enabled?: boolean;
  currency?: string;
  enable_peak_pricing?: boolean;
  use_upstream_cost?: boolean;
  context_window?: number;
  max_output_tokens?: number;
  rpm_limit?: number;
  tpm_limit?: number;
  supports_image?: boolean;
  effort_levels?: string[];
}

export interface ProviderModelGroupInput extends Omit<ProviderModelInput, "credential_id"> {
  credential_ids: ID[];
}

export interface ProviderModelGroupUpdate {
  model_name?: string;
  model_type?: string;
  billing_mode?: string;
  custom_http_headers?: Record<string, string>;
  compat_options?: Record<string, unknown>;
  quota_day?: number;
  rpm_limit?: number;
  tpm_limit?: number;
  currency?: string;
  enable_peak_pricing?: boolean;
  use_upstream_cost?: boolean;
  context_window?: number;
  max_output_tokens?: number;
  supports_image?: boolean;
  effort_levels?: string[];
}

/** PeakWindow 是一个高峰时段窗口；days 用 Go time.Weekday 编号（0=周日 … 6=周六）。 */
export interface PeakWindow {
  /** 指窗口开始的那一天。 */
  days: number[];
  /** "HH:MM"；end <= start 表示跨午夜，"24:00" 合法。 */
  start: string;
  end: string;
}

/** PeakSchedule 是模型级的峰谷时段配置，时区为 IANA 名称。 */
export interface PeakSchedule {
  timezone: string;
  windows: PeakWindow[];
}

export type PriceComponent = "input" | "output" | "cache_read" | "cache_write";
export type PricePeriod = "" | "peak" | "offpeak";

export interface PriceBase {
  input_nanos: string;
  output_nanos: string;
  cache_read_nanos: string;
  cache_write_nanos: string;
}

export interface PriceRate {
  id?: ID;
  component: PriceComponent;
  period: PricePeriod;
  context_min_tokens: number;
  amount_nanos: string;
}

/**
 * ProviderModelPrice 是一份价目快照。金额字段均为「每百万 token 的纳元十进制字符串」，
 * 展示时除以 1e9 换成币种单位（禁止用 Number 承载，避免 >2^53 精度丢失）。
 */
export interface ProviderModelPrice {
  id: ID;
  provider_model_id: ID;
  currency: string;
  /** RFC3339 时间戳。 */
  effective_at: string;
  /** 服务端原样回显的 JSON 文本，便于直接核对厂商价目页；无时段时为 "{}"。 */
  peak_hours: string;
  base: PriceBase;
  rates: PriceRate[];
  usage_count: number;
  created_at: string;
}

export interface PriceInput {
  /** 缺省取模型当前币种。 */
  currency?: string;
  effective_at: string;
  peak_hours: string;
  base: PriceBase;
  rates: PriceRate[];
}

export interface PriceCorrectionInput {
  peak_hours: string;
  base: PriceBase;
  rates: PriceRate[];
}

export interface PriceCorrectionResp {
  models: ProviderModel[];
  affected_usage_count: number;
  skipped_upstream_count: number;
  resynced_usage_count: number;
}

/** BillingCalendarDay 是计费日历的一天：is_workday 为 false 强制判为非高峰。 */
export interface BillingCalendarDay {
  /** YYYY-MM-DD（业务时区日期）。 */
  date: string;
  is_workday: boolean;
  note: string;
}

export interface BillingCalendarInput {
  date: string;
  is_workday: boolean;
  note?: string;
}

/** CurrencyRate：1 单位 from_currency = rate_micros/1e6 单位 to_currency。 */
export interface CurrencyRate {
  id: ID;
  from_currency: string;
  to_currency: string;
  /** RFC3339 时间戳。 */
  effective_at: string;
  rate_micros: number;
  created_at: string;
}

export interface CurrencyRateInput {
  from_currency: string;
  to_currency: string;
  effective_at: string;
  rate_micros: number;
}

export interface SecretItem {
  key: string;
  value: string;
  location: string;
}

export interface Credential {
  id: ID;
  name: string;
  description: string;
  secrets: SecretItem[];
  model_refs: number;
  mcp_refs: number;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface CredentialInput {
  name: string;
  description: string;
  secrets: SecretItem[];
  enabled?: boolean;
}

/**
 * KeyServiceModelBinding 是密钥绑定的下游模型展示视图：只表达可见性。
 * 能力声明取自下游名（`service_models`），与实际路由到哪个上游无关。
 */
export interface KeyServiceModelBinding {
  service_model_id: ID;
  name: string;
  name_key: string;
  display_name: string;
  description: string;
  enabled: boolean;
  context_window: number;
  max_output_tokens: number;
  supports_image: boolean;
  /** 逗号分隔的 effort 等级（服务端原样回显）。 */
  effort_levels: string;
}

export interface ApiKey {
  id: ID;
  name: string;
  user_id: ID;
  group_id: ID;
  proxy_token_prefix: string;
  max_tokens: number;
  token_quota_rules: string;
  /** 每分钟请求数上限；0 表示不限（60 秒窗口）。 */
  rpm_limit: number;
  /** 每分钟 token 数上限；0 表示不限（60 秒窗口）。 */
  tpm_limit: number;
  /** 按下游模型名的每分钟请求数上限；只含非零项，未配置时为 {}。 */
  model_rpm_limit: Record<string, number>;
  /** 按下游模型名的每分钟 token 数上限；只含非零项，未配置时为 {}。 */
  model_tpm_limit: Record<string, number>;
  enabled: boolean;
  expires_at: string | null;
  expired_at: string | null;
  created_at: string;
  updated_at: string;
  bindings: KeyServiceModelBinding[];
  /** 密钥级 MCP 服务器授权；管理面列表/详情都会返回，旧服务端可能缺省。 */
  mcp_servers?: KeyMCPServerGrant[];
  token?: string;
}

/** BindingRequest 是密钥绑定请求体的一项：只表达「该密钥可见哪个下游模型」。 */
export interface BindingRequest {
  service_model_id: ID;
}

export interface KeyInput {
  name: string;
  user_id: ID;
  group_id: ID;
  max_tokens: number;
  token_quota_rules?: string;
  rpm_limit: number;
  tpm_limit: number;
  /** 按下游模型名的每分钟请求数上限；PUT 时按指标整体替换。 */
  model_rpm_limit?: Record<string, number>;
  /** 按下游模型名的每分钟 token 数上限；PUT 时按指标整体替换。 */
  model_tpm_limit?: Record<string, number>;
  expires_at?: string | null;
  bindings: BindingRequest[];
  /** 仅管理面 PUT 接受：非 nil 时全量替换授权（空数组 = 清空）。 */
  mcp_servers?: KeyMCPServerGrant[];
}

export interface User {
  id: ID;
  username: string;
  role: string;
  group_id: ID;
  api_token_prefix: string;
  enabled: boolean;
  created_at: string;
  updated_at: string;
  token?: string;
}

export interface UserInput {
  username: string;
  role: string;
  group_id: ID;
  enabled?: boolean;
}

export interface UserGroup {
  id: ID;
  name: string;
  token_quota_rules: string;
  global_token_quota_rules: string;
  created_at: string;
  updated_at: string;
}

export interface GroupInput {
  name: string;
  token_quota_rules?: string;
  global_token_quota_rules?: string;
}

export interface Settings {
  default_token_quota_rules: string;
  global_token_quota_rules: string;
  global_quota_scope: string;
  user_key_limit: number;
  /** 平台结算币种（ISO 4217 三位大写，全局唯一）。 */
  platform_currency: string;
}

export interface Webhook {
  id: ID;
  name: string;
  url: string;
  secret: string;
  event_types: string[];
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface WebhookInput {
  name: string;
  url: string;
  secret: string;
  event_types: string[];
  enabled?: boolean;
}

export interface WebhookDelivery {
  id: ID;
  webhook_id: ID;
  event_type: string;
  status: string;
  attempts: number;
  last_status: number;
  last_error: string;
  created_at: string;
  updated_at: string;
}

export interface UsageSummaryRow {
  date?: string;
  user_id?: ID;
  api_key_id?: ID;
  /** 上游模型维度：计价与成本口径按它。 */
  provider_model_id?: ID;
  /** 下游模型维度：请求命中的对外名。 */
  service_model_id?: ID;
  group_id?: ID;
  prompt_tokens: number;
  completion_tokens: number;
  total_tokens: number;
  prompt_cache_read_tokens: number;
  prompt_cache_write_tokens: number;
  request_count: number;
  /** 行金额的计价币种；只有 group_by=model 时唯一有意义，空串表示未配置。 */
  currency?: string;
  /** 模型币种金额（纳元十进制字符串）；只有 group_by=model 时可直接相加，其余维度恒为 0。 */
  cost_vendor_nanos: string;
  /** 平台结算币种金额（纳元十进制字符串）；记账时已统一到结算币种，任何维度都可相加。 */
  cost_platform_nanos: string;
  /** 该聚合行跨越了多个计价币种：模型币种金额不可跨模型求和。 */
  mixed_currency?: boolean;
}

/**
 * UsageSummary 是 /admin/usage/summary 的响应信封：顶层合计即当前筛选行的
 * cost_platform_nanos 之和，币种取平台的全局结算币种。
 */
export interface UsageSummary {
  group_by: GroupBy;
  rows: UsageSummaryRow[];
  total_cost_platform_nanos: string;
  platform_currency: string;
}

export interface UsageLogRow {
  id: ID;
  api_key_id: ID;
  user_id: ID;
  group_id: ID;
  /** 实际转发到的上游模型；cost_vendor_nanos 的币种按它取。 */
  provider_model_id: ID;
  /** 请求命中的下游对外模型。 */
  service_model_id: ID;
  model: string;
  provider: string;
  prompt_tokens: number;
  completion_tokens: number;
  total_tokens: number;
  prompt_cache_read_tokens: number;
  prompt_cache_write_tokens: number;
  status_code: number;
  latency: number;
  /** 结算币种，与 cost_platform_nanos 同币种；不适用于模型币种的 cost_vendor_nanos。 */
  currency: string;
  /** 记账时的模型币种金额（纳元十进制字符串），币种见模型的 currency。 */
  cost_vendor_nanos: string;
  /** 记账时的平台结算币种金额（纳元十进制字符串），币种见 currency。 */
  cost_platform_nanos: string;
  created_at: string;
}

export type GroupBy = "date" | "model" | "key" | "user" | "group";

export interface UsageFilter {
  start?: string;
  end?: string;
  user_id?: number;
  group_id?: number;
  api_key_id?: number;
  provider_model_id?: number;
  service_model_id?: number;
}

export interface ConnectivityResult {
  ok: boolean;
  latency_ms?: number;
  /** 上游真实返回的助手文本（探测要求模型回一个 hello）。 */
  reply?: string;
  /** 上游自报的请求 id 与模型名，便于和上游日志对齐。 */
  upstream_id?: string;
  upstream_model?: string;
  error_kind?: string;
  message?: string;
}

export interface ImportDetail {
  kind: string;
  ref: string;
  action: string;
  message?: string;
}

export interface ImportResult {
  dry_run: boolean;
  summary: { created: number; skipped: number; errors: number };
  details: ImportDetail[];
}

export interface QuotaRule {
  mode: "day" | "month" | "year" | "custom";
  limit: number;
  start?: number;
  end?: number;
  refresh?: "daily" | "monthly" | "yearly" | "none";
}

/** 网关构建信息，对齐 GET /version（公开端点，无需鉴权）。 */
export interface BuildInfo {
  version: string;
  commit: string;
  build_time: string;
  dirty: boolean;
  go_version: string;
  started_at: string;
}

/** 关联边作用域：越具体越优先（key > user > group > global）。 */
export type RouterScope = "global" | "group" | "user" | "key";

/** 策略配置字段；type 决定控件类型（string/int/bool/enum/model/json）。 */
export interface RouterStrategyField {
  key: string;
  type: "string" | "int" | "bool" | "enum" | "model" | "json";
  title: string;
  description?: string;
  default?: unknown;
  enum?: string[];
  min?: number;
  max?: number;
  required?: boolean;
}

export interface RouterStrategy {
  name: string;
  title: string;
  description?: string;
  fields: RouterStrategyField[];
}

/**
 * ServiceModel 是下游对外模型服务（`service_models`）：稳定的对外名 + 一份路由策略配置。
 * name 只作展示；name_key 由 name 归一化派生、只读，是数据面唯一匹配键。
 * 能力声明仅供 /v1/models 展示，不参与网关强制。
 */
export interface ServiceModel {
  id: ID;
  /** 资源种类：down（下游模型）；协议值输出在 protocol_type，down 行为空串。 */
  kind?: string;
  protocol_type?: string;
  name: string;
  /** 只读派生列：由 name 归一化生成（小写、trim、`/`/`:` → `-`）。 */
  name_key: string;
  display_name: string;
  description: string;
  enabled: boolean;
  routing_strategy: string;
  /** 策略私有配置 JSON 原文，形状由策略的 Describe/ValidateConfig 决定。 */
  routing_strategy_args: string;
  context_window: number;
  max_output_tokens: number;
  supports_image: boolean;
  effort_levels: string[];
  created_at: string;
  updated_at: string;
}

/** 新建下游模型；enabled 缺省为 true，策略配置缺失时按策略默认值补齐。 */
export interface ServiceModelInput {
  name: string;
  display_name?: string;
  description?: string;
  enabled?: boolean;
  routing_strategy: string;
  routing_strategy_args: string;
  context_window?: number;
  max_output_tokens?: number;
  supports_image?: boolean;
  effort_levels?: string[];
}

/**
 * ServiceModelTarget 是下游模型到上游模型的关联边，承载作用域与顺序元数据。
 * 四元组 (service_model_id, provider_model_id, scope, scope_id) 唯一；
 * 定序统一按 (priority, provider_model_id)。
 */
export interface ServiceModelTarget {
  id: ID;
  service_model_id: ID;
  provider_model_id: ID;
  scope: RouterScope;
  scope_id: number;
  priority: number;
  enabled: boolean;
  /** 由自动创建流程生成的候选边；手工建的边为 false，且权重只存在于 routing_strategy_args。 */
  auto_created: boolean;
  created_at: string;
  updated_at: string;
}

export interface ServiceModelTargetInput {
  provider_model_id: ID;
  scope: RouterScope;
  scope_id?: number;
  priority?: number;
  enabled?: boolean;
}

/**
 * ServiceModelPreview 是一次路由预览的结果。
 * 原生 primary 已删除（请求必须显式指定模型），因此没有 fallback 标志。
 */
export interface ServiceModelPreview {
  service_model_id: ID;
  strategy: string;
  provider_model_id: ID;
  model_id: string;
  model_name?: string;
  cause: string;
  detail?: Record<string, unknown>;
}

/** 请求日志列表行：对齐 GET /admin/request-logs，不含任何正文列或正文派生字段。 */
export interface RequestLogRow {
  id: string;
  created_at: string;
  method: string;
  path: string;
  model: string;
  api_key_hash: string;
  status_code: number;
  latency_ms: number;
  stream: boolean;
  error: string;
  truncated: boolean;
}

/** 请求日志详情：对齐 GET /admin/request-logs/{id}，在列表行之上补出正文与白名单头。 */
export interface RequestLogDetail extends RequestLogRow {
  request_body: string;
  response_body: string;
  request_headers: string;
  response_headers: string;
}

export interface RequestLogsResponse {
  logs: RequestLogRow[];
  total: number;
  page: number;
  page_size: number;
}

/** 列表接口的 13 个查询参数；页面把它们放在 URL search params 里，取值均为字符串。 */
export interface RequestLogFilter {
  start?: string;
  end?: string;
  api_key_id?: string;
  api_key_hash?: string;
  model?: string;
  path?: string;
  status_code?: string;
  stream?: string;
  min_latency_ms?: string;
  max_latency_ms?: string;
  q?: string;
  page?: string;
  page_size?: string;
}

/** MCP 服务器的管理面响应；凭据只回 credential_id，绝不回明文。 */
export interface MCPServer {
  id: ID;
  name: string;
  alias: string;
  /** 工具名前缀，由服务端按 alias（空则 name）计算。 */
  prefix: string;
  description: string;
  transport: string;
  url: string;
  auth_mode: string;
  credential_id: ID;
  custom_headers: Record<string, string>;
  tool_allowlist: string[];
  tool_denylist: string[];
  timeout_seconds: number;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

/** 创建/局部更新/未保存表单探测共用的入参；省略字段由服务端按列默认值补齐。 */
export interface MCPServerInput {
  name?: string;
  alias?: string;
  description?: string;
  transport?: string;
  url?: string;
  auth_mode?: string;
  credential_id?: ID;
  custom_headers?: Record<string, string>;
  tool_allowlist?: string[];
  tool_denylist?: string[];
  timeout_seconds?: number;
  enabled?: boolean;
}

/** 完整工具目录的一项；allowed 表示服务器级白/黑名单是否放行。 */
export interface MCPTool {
  name: string;
  description: string;
  allowed: boolean;
}

/** 工具摘要，出现在连通性探测结果里。 */
export interface MCPToolPreview {
  name: string;
  description: string;
}

/** 连通性探测结果：成功/失败都体现在 ok，HTTP 状态一律 200。 */
export interface MCPConnectionTest {
  ok: boolean;
  latency_ms: number;
  server_name: string;
  server_version: string;
  tool_count: number;
  tools_preview: MCPToolPreview[];
  error_kind: string;
  message: string;
}

/** 密钥级 MCP 授权；allowed_tools 为空数组表示该服务器的全部工具。 */
export interface KeyMCPServerGrant {
  server_id: ID;
  /** 服务端补出的只读字段；提交时只需 server_id 与 allowed_tools。 */
  name?: string;
  prefix?: string;
  allowed_tools: string[];
}
