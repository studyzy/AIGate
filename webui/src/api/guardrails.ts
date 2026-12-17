// 护栏管理面契约，逐字对齐 internal/dto/guardrails.go 与 internal/admin/guardrails.go。
// 列表包裹键：/guardrails、/kinds、/presets 用 items，/guardrail-runs 用 runs，绑定用 bindings。

import { useQuery } from "@tanstack/react-query";

import type { ApiKey, Credential, ID, ProviderModel, ServiceModel } from "@/api/types";
import { api } from "@/lib/api";

/** config 是类型私有的 JSON 对象，形状由各 Kind 的 Validate 决定。 */
export type GuardrailConfig = Record<string, unknown>;

/** 本实例的运行态，不是数据库字段；多实例部署下每个实例各自一份（设计 §6.4）。 */
export interface GuardrailRuntime {
  invalid: boolean;
  last_error?: string;
  effective_stream_mode: string;
  downgrade_reason?: string;
}

/** DTO GuardrailBindingResponse。 */
export interface GuardrailBinding {
  id: ID;
  guardrail_id: ID;
  scope: string;
  target_id: ID;
  enabled: boolean;
  created_at: string;
}

/** DTO GuardrailResponse；config 里的密钥类字段由服务端掩码。 */
export interface Guardrail {
  id: ID;
  name: string;
  kind: string;
  enabled: boolean;
  event_hooks: string[];
  action: string;
  action_effective: boolean;
  failure_mode: string;
  stream_mode: string;
  timeout_ms: number;
  config: GuardrailConfig;
  bindings: GuardrailBinding[];
  runtime: GuardrailRuntime;
  created_at: string;
  updated_at: string;
}

/** DTO GuardrailKindResponse（能力矩阵）。 */
export interface KindCapability {
  name: string;
  actions: string[];
  /** 规则级合法动作（如 keyword 的 block/mask/log/tokenize）；缺省表示老后端未提供。 */
  rule_actions?: string[];
  supports_mask: boolean;
  events: string[];
  failure_modes: string[];
  default_failure_mode: string;
  buffer_ok: boolean;
}

/** DTO GuardrailPresetResponse（预置模式库）。 */
export interface GuardrailPreset {
  name: string;
  category: string;
  description: string;
  embedded: boolean;
  contextual: boolean;
  default_action: string;
}

/** template.Parameter（模板顶层参数，两个需要参数的模板都只有必填品牌名）。 */
export interface GuardrailTemplateParameter {
  name: string;
  label: string;
  type: string;
  required: boolean;
  placeholder: string;
}

/** template.TemplateSummary（GET /admin/guardrails/templates 的一项）。 */
export interface GuardrailTemplate {
  id: string;
  title: string;
  description: string;
  complexity: string;
  tags: string[];
  definition_count: number;
  requires_parameters: boolean;
  parameters?: GuardrailTemplateParameter[];
  estimated_latency_ms: number;
  available: boolean;
}

/** POST /admin/guardrails/templates/{id}/instantiate 的请求体，字段均可省略。 */
export interface GuardrailInstantiateInput {
  parameters?: Record<string, string>;
  model_id?: number;
  name_prefix?: string;
}

/** template.InstantiateResult + 服务端 note（产出恒停用且无绑定）。 */
export interface GuardrailInstantiateResult {
  created: string[];
  skipped: { name: string; reason: string }[];
  note: string;
}

/** DTO GuardrailRunResponse；detail 是结构化细节 JSON，绝不含原文。 */
export interface GuardrailRun {
  id: ID;
  request_id: string;
  api_key_id: ID;
  user_id: ID;
  group_id: ID;
  model: string;
  guardrail_id: ID;
  guardrail_name: string;
  kind: string;
  stage: string;
  action: string;
  latency_ms: number;
  score: number | null;
  detail: Record<string, unknown>;
  created_at: string;
}

/** GET /admin/guardrail-runs 的信封：runs 而非 items。 */
export interface GuardrailRunsResponse {
  runs: GuardrailRun[];
  total: number;
  page: number;
  page_size: number;
}

/** 运行记录的查询参数；取值均为字符串，与 URL search params 一致。 */
export interface GuardrailRunFilter {
  request_id?: string;
  guardrail_id?: string;
  action?: string;
  start?: string;
  end?: string;
  page?: string;
  page_size?: string;
}

export interface GuardrailBindingInput {
  scope: string;
  target_id: number;
  enabled: boolean;
}

/** POST/PUT /admin/guardrails 的请求体；http 不传 action，llm_judge 不传 failure_mode。 */
export interface GuardrailInput {
  name: string;
  kind: string;
  enabled?: boolean;
  event_hooks: string[];
  action?: string;
  failure_mode?: string;
  stream_mode: string;
  timeout_ms: number;
  /** 编辑且配置未改动时省略，后端用 DB 原串（指针字段区分未传与零值）。 */
  config?: GuardrailConfig;
  bindings: GuardrailBindingInput[];
}

/** DTO GuardrailResultResponse。 */
export interface GuardrailTestResult {
  guardrail_name: string;
  kind: string;
  action: string;
  event?: string;
  reason: string;
  categories?: string[];
  score?: number | null;
  latency_ms: number;
}

/** DTO GuardrailTestResponse；note 由服务端给出，UI 另行明示真实调用上游。 */
export interface GuardrailTestResponse {
  action: string;
  results: GuardrailTestResult[];
  note: string;
}

export interface GuardrailTestInput {
  texts: string[];
  metadata: {
    model?: string;
    stage?: string;
    route?: string;
    input_type?: string;
    request_id?: string;
    stream?: boolean;
  };
}

export const guardrailKeys = {
  all: ["guardrails"],
  kinds: ["guardrail-kinds"],
  presets: ["guardrail-presets"],
  templatesAll: ["guardrail-templates"],
  templates: (lang: string) => ["guardrail-templates", lang],
  bindings: (id: ID) => ["guardrail-bindings", id],
  runs: (filter: GuardrailRunFilter) => ["guardrail-runs", filter],
  runDetail: (id: ID) => ["guardrail-run", id],
  providerModels: ["provider-models"],
  serviceModels: ["service-models"],
  keys: ["keys"],
  credentials: ["credentials"],
};

/** 运行记录筛选统一在这里拼查询串，避免页面各自处理空值与时间边界。 */
export function guardrailRunsQuery(filter: GuardrailRunFilter): string {
  const search = new URLSearchParams();
  (Object.keys(filter) as (keyof GuardrailRunFilter)[]).forEach((key) => {
    const raw = filter[key];
    if (raw) search.set(key, raw);
  });
  return search.toString();
}

export function useGuardrails() {
  return useQuery({
    queryKey: guardrailKeys.all,
    queryFn: () => api<{ items: Guardrail[] }>("/admin/guardrails"),
  });
}

export function useKinds() {
  return useQuery({
    queryKey: guardrailKeys.kinds,
    queryFn: () => api<{ items: KindCapability[] }>("/admin/guardrails/kinds"),
  });
}

export function usePresets() {
  return useQuery({
    queryKey: guardrailKeys.presets,
    queryFn: () => api<{ items: GuardrailPreset[] }>("/admin/guardrails/presets"),
  });
}

export function useTemplates(lang: string) {
  return useQuery({
    queryKey: guardrailKeys.templates(lang),
    queryFn: () =>
      api<{ items: GuardrailTemplate[] }>(
        "/admin/guardrails/templates?lang=" + encodeURIComponent(lang),
      ),
  });
}

/** 批量实例化；产出恒 enabled=false 且无绑定，UI 需给出待启用清单逐条 review。 */
export function instantiateTemplate(id: string, input: GuardrailInstantiateInput) {
  return api<GuardrailInstantiateResult>(
    "/admin/guardrails/templates/" + encodeURIComponent(id) + "/instantiate",
    { method: "POST", body: JSON.stringify(input) },
  );
}

export function useBindings(id: ID | null) {
  return useQuery({
    queryKey: guardrailKeys.bindings(id ?? 0),
    queryFn: () => api<{ bindings: GuardrailBinding[] }>("/admin/guardrails/" + id + "/bindings"),
    enabled: id !== null,
  });
}

export function useRuns(filter: GuardrailRunFilter) {
  const queryString = guardrailRunsQuery(filter);
  return useQuery({
    queryKey: guardrailKeys.runs(filter),
    queryFn: () => api<GuardrailRunsResponse>("/admin/guardrail-runs?" + queryString),
  });
}

export function useRun(id: ID | null) {
  return useQuery({
    queryKey: guardrailKeys.runDetail(id ?? 0),
    queryFn: () => api<GuardrailRun>("/admin/guardrail-runs/" + id),
    enabled: id !== null,
  });
}

/**
 * useModels 返回**上游**模型，供护栏的 model_id（裁判/决策/enrichment 模型）直连选择。
 *
 * 护栏内部直连是站点级上游 provider model 直连、不经下游名（设计裁决 38），
 * 因此这里的 ID 口径与 scope=model 绑定（下游 service model）**刻意不同**。
 */
export function useModels() {
  return useQuery({
    queryKey: guardrailKeys.providerModels,
    queryFn: () => api<{ models: ProviderModel[] }>("/admin/provider-models"),
  });
}

/** useServiceModels 返回**下游**模型：scope=model 的护栏绑定与密钥绑定的口径。 */
export function useServiceModels() {
  return useQuery({
    queryKey: guardrailKeys.serviceModels,
    queryFn: () => api<{ service_models: ServiceModel[] }>("/admin/service-models"),
  });
}

export function useKeys() {
  return useQuery({
    queryKey: guardrailKeys.keys,
    queryFn: () => api<{ keys: ApiKey[] }>("/admin/keys"),
  });
}

export function useCredentials() {
  return useQuery({
    queryKey: guardrailKeys.credentials,
    queryFn: () => api<{ credentials: Credential[] }>("/admin/credentials"),
  });
}

/** 写操作集中在此，页面统一用 useApiMutation 包一层失效与错误提示。 */
export const guardrailApi = {
  create: (input: GuardrailInput) =>
    api<Guardrail>("/admin/guardrails", { method: "POST", body: JSON.stringify(input) }),
  update: (id: ID, input: GuardrailInput) =>
    api<Guardrail>("/admin/guardrails/" + id, { method: "PUT", body: JSON.stringify(input) }),
  remove: (id: ID) => api("/admin/guardrails/" + id, { method: "DELETE" }),
  toggle: (id: ID, enabled: boolean) =>
    api<Guardrail>("/admin/guardrails/" + id, { method: "PUT", body: JSON.stringify({ enabled }) }),
  replaceBindings: (id: ID, bindings: GuardrailBindingInput[]) =>
    api<{ bindings: GuardrailBinding[] }>("/admin/guardrails/" + id + "/bindings", {
      method: "PUT",
      body: JSON.stringify({ bindings }),
    }),
  instantiateTemplate,
  test: (id: ID, input: GuardrailTestInput) =>
    api<GuardrailTestResponse>("/admin/guardrails/" + id + "/test", {
      method: "POST",
      body: JSON.stringify(input),
    }),
};
