import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState } from "react";

import type {
  Credential,
  ID,
  ProviderModel,
  RouterScope,
  RouterStrategy,
  RouterStrategyField,
  ServiceModel,
  ServiceModelInput,
  ServiceModelPreview,
  ServiceModelTarget,
  ServiceModelTargetInput,
} from "@/api/types";
import { ConfirmDialog, Drawer } from "@/components/ui/Overlay";
import { QueryError } from "@/components/ui/QueryError";
import { Table, type Column } from "@/components/ui/Table";
import { useToast } from "@/components/ui/Toast";
import { Badge, Button, EmptyState, ErrorText, Field, Input, PageHeader, Select, Spinner } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";
import { parseTokenCount } from "@/lib/tokens";
import {
  type Translate,
  strategyDescription,
  strategyFieldDescription,
  strategyFieldTitle,
  strategyTitle,
} from "./strategyI18n";

// SCOPES 与后端 model.ValidRouterScope 对齐；顺序即匹配优先级（具体 → 宽泛）。
const SCOPES: RouterScope[] = ["key", "user", "group", "global"];

// SCOPE_LABEL 是作用域到文案 key 的显式映射：t() 只接受字面量 key，
// 拼接字符串会绕过类型检查，漏译在编译期就发现不了。
const SCOPE_LABEL = {
  key: "scope.key",
  user: "scope.user",
  group: "scope.group",
  global: "scope.global",
} as const;

// EFFORT_OPTIONS 是 reasoning_effort 的可选等级（升序）；与后端 model.effortLevelLadder 同口径。
const EFFORT_OPTIONS = ["none", "minimal", "low", "medium", "high", "xhigh", "max"];

// DEFAULT_STRATEGY 是新建下游名时的首选策略。策略目录按名字排序下发，
// 不能无脑取数组第一项，否则新增策略名排在 simple-shuffle 之前就会悄悄改掉默认值。
const DEFAULT_STRATEGY = "simple-shuffle";

function defaultStrategy(strategies: RouterStrategy[]): RouterStrategy | undefined {
  return strategies.find((s) => s.name === DEFAULT_STRATEGY) ?? strategies[0];
}

/**
 * WEIGHTS_FIELD 是唯一有可视化行编辑器的 json 字段（simple-shuffle 的 weights）。
 * 其余 json 字段仍用 JSON 文本承接，未知复合配置不丢编辑能力。
 */
const WEIGHTS_FIELD = "weights";

/** isWeightsField 判断策略字段是不是权重行编辑器。 */
function isWeightsField(field: RouterStrategyField): boolean {
  return field.type === "json" && field.key === WEIGHTS_FIELD;
}

/** weightObject 把任意 JSON 值收敛成 weights 对象：只保留正整数的条目。 */
function weightObject(raw: unknown): Record<string, number> {
  if (typeof raw !== "object" || raw === null || Array.isArray(raw)) return {};
  const out: Record<string, number> = {};
  for (const [key, value] of Object.entries(raw as Record<string, unknown>)) {
    const n = Number(value);
    if (!Number.isInteger(n) || n < 1 || n > 10000) continue;
    out[key] = n;
  }
  return out;
}

/**
 * defaultConfig 用策略下发的字段默认值拼出一个初始配置。
 * json 字段默认为 JSON 文本（文本域是受控输入）；weights 用对象承接行编辑器。
 */
function defaultConfig(strategy?: RouterStrategy): Record<string, unknown> {
  const cfg: Record<string, unknown> = {};
  for (const f of strategy?.fields ?? []) {
    if (isWeightsField(f)) cfg[f.key] = weightObject(f.default);
    else if (f.type === "json") cfg[f.key] = JSON.stringify(f.default ?? {});
    else if (f.default !== undefined) cfg[f.key] = f.default;
    else if (f.type === "bool") cfg[f.key] = false;
    else if (f.type === "int") cfg[f.key] = 0;
    else cfg[f.key] = "";
  }
  return cfg;
}

// parseConfig 容错解析策略配置：坏 JSON 时回落到空对象，避免整页崩掉。
function parseConfig(raw: string): Record<string, unknown> {
  try {
    const v = JSON.parse(raw);
    return typeof v === "object" && v !== null ? (v as Record<string, unknown>) : {};
  } catch {
    return {};
  }
}

/** formConfig 把库里的策略参数整理成表单态：weights 转对象，其余 json 字段转成 JSON 文本。 */
function formConfig(raw: string, strategy?: RouterStrategy): Record<string, unknown> {
  const cfg = parseConfig(raw);
  for (const f of strategy?.fields ?? []) {
    if (isWeightsField(f)) cfg[f.key] = weightObject(cfg[f.key] ?? f.default);
    else if (f.type === "json") cfg[f.key] = JSON.stringify(cfg[f.key] ?? f.default ?? {});
  }
  return cfg;
}

/**
 * strategyArgs 把表单态策略参数序列化回请求体。
 * json 字段必须是合法 JSON 对象（null / 数组 / 标量都拒绝），非法时抛错交给调用方提示。
 */
function strategyArgs(strategy: RouterStrategy | undefined, config: Record<string, unknown>): Record<string, unknown> {
  const out = { ...config };
  for (const f of strategy?.fields ?? []) {
    if (f.type === "model") {
      // model 类型是上游 provider model ID：下拉给的是字符串，请求体必须是数字。
      out[f.key] = Number(config[f.key] ?? 0) || 0;
      continue;
    }
    if (f.type !== "json") continue;
    if (isWeightsField(f)) {
      // 行编辑器已经把值收成对象：只保留正整数权重的条目，脏数据不提交。
      out[f.key] = weightObject(config[f.key]);
      continue;
    }
    let parsed: unknown;
    try {
      parsed = JSON.parse(String(config[f.key] ?? ""));
    } catch {
      throw new Error("invalid json strategy field");
    }
    if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) {
      throw new Error("invalid json strategy field");
    }
    out[f.key] = parsed;
  }
  return out;
}

/**
 * parseScopeID 解析作用域 ID 输入：空串与非法值都返回 null（表示「尚未给出」）。
 *
 * 必须区分「空」与 0：后端把作用域与库里的旧 scope_id 合并后统一走
 * NormalizeRouterScope，scope=key 配 scope_id=0 会被判非法。前端因此不能把
 * 空输入强转成 0，否则清空输入框就会发出一个必然失败的 PUT。
 */
function parseScopeID(raw: string): number | null {
  const text = raw.trim();
  if (text === "") return null;
  const value = Number(text);
  if (!Number.isSafeInteger(value) || value <= 0) return null;
  return value;
}

/** parsePriority 解析优先级输入：空串视为「未改动」，返回 null 表示不发请求。 */
function parsePriority(raw: string): number | null {
  const text = raw.trim();
  if (text === "") return null;
  const value = Number(text);
  return Number.isSafeInteger(value) ? value : null;
}

function emptyForm(strategies: RouterStrategy[]): ServiceModelInput {
  const strategy = defaultStrategy(strategies);
  return {
    name: "",
    display_name: "",
    description: "",
    enabled: true,
    routing_strategy: strategy?.name ?? "",
    routing_strategy_args: JSON.stringify(defaultConfig(strategy)),
    context_window: 0,
    max_output_tokens: 0,
    supports_image: false,
    effort_levels: [],
  };
}

function formFrom(model: ServiceModel): ServiceModelInput {
  return {
    name: model.name,
    display_name: model.display_name,
    description: model.description,
    enabled: model.enabled,
    routing_strategy: model.routing_strategy,
    routing_strategy_args: model.routing_strategy_args,
    context_window: model.context_window,
    max_output_tokens: model.max_output_tokens,
    supports_image: model.supports_image,
    effort_levels: model.effort_levels,
  };
}

/**
 * ServiceModelPage 是「模型服务」页：下游对外名清单 + 新建/路由设置/编辑/预览抽屉。
 *
 * 行操作按语义拆开：路由设置整合策略、参数与候选边；编辑只管模型自身信息与能力；
 * 新建一次配齐全部内容。表单不硬编码任何策略：策略与字段由
 * GET /admin/service-models/strategies 下发。
 */
export function ServiceModelPage() {
  const { t } = useI18n();
  const toast = useToast();
  const client = useQueryClient();
  const [editing, setEditing] = useState<ServiceModel | null>(null);
  const [creating, setCreating] = useState(false);
  const [deleting, setDeleting] = useState<ServiceModel | null>(null);
  const [routing, setRouting] = useState<ServiceModel | null>(null);
  const [previewing, setPreviewing] = useState<ServiceModel | null>(null);
  const [busy, setBusy] = useState(false);

  const listQuery = useQuery({
    queryKey: ["service-models"],
    queryFn: () => api<{ service_models: ServiceModel[] }>("/admin/service-models"),
  });
  const strategiesQuery = useQuery({
    queryKey: ["service-model-strategies"],
    queryFn: () => api<{ strategies: RouterStrategy[] }>("/admin/service-models/strategies"),
  });

  const serviceModels = listQuery.data?.service_models ?? [];
  const strategies = strategiesQuery.data?.strategies ?? [];

  async function remove(model: ServiceModel) {
    setBusy(true);
    try {
      await api("/admin/service-models/" + model.id, { method: "DELETE" });
      await client.invalidateQueries({ queryKey: ["service-models"] });
      toast(t("common.saved"), "success");
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
      setDeleting(null);
    }
  }

  async function toggle(model: ServiceModel, enabled: boolean) {
    try {
      await api("/admin/service-models/" + model.id, {
        method: "PUT",
        body: JSON.stringify({ enabled }),
      });
      await client.invalidateQueries({ queryKey: ["service-models"] });
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err));
    }
  }

  const columns: Column<ServiceModel>[] = [
    {
      key: "name",
      header: t("serviceModels.name"),
      render: (m) => (
        <div className="min-w-0">
          <div className="truncate font-medium text-slate-800">{m.display_name || m.name}</div>
          <div className="truncate font-mono text-xs text-slate-500" data-testid={"service-model-key-" + m.id}>
            {m.name}
          </div>
        </div>
      ),
    },
    {
      key: "strategy",
      header: t("serviceModels.strategy"),
      render: (m) => (
        <span className="rounded bg-slate-100 px-2 py-0.5 text-xs text-slate-700">
          {strategyTitle(t, m.routing_strategy)}
        </span>
      ),
    },
    {
      key: "capabilities",
      header: t("serviceModels.capabilities"),
      render: (m) => (
        <span className="text-xs text-slate-600">
          {t("provider.capabilitiesSummary", {
            context: m.context_window > 0 ? m.context_window : "—",
            output: m.max_output_tokens > 0 ? m.max_output_tokens : "—",
            efforts: m.effort_levels.join(",") || "—",
          })}
        </span>
      ),
    },
    {
      key: "enabled",
      header: t("serviceModels.enabled"),
      render: (m) => (
        <label className="inline-flex items-center gap-2">
          <input
            type="checkbox"
            checked={m.enabled}
            onChange={(e) => void toggle(m, e.target.checked)}
            data-testid={"service-model-enabled-" + m.id}
          />
          <span className={m.enabled ? "text-emerald-600" : "text-slate-500"}>
            {m.enabled ? t("common.on") : t("common.off")}
          </span>
        </label>
      ),
    },
    {
      key: "actions",
      header: "",
      className: "text-right",
      render: (m) => (
        <div className="flex justify-end gap-1">
          <Button variant="ghost" onClick={() => setRouting(m)} data-testid={"service-model-routing-" + m.id}>
            {t("serviceModels.targets")}
          </Button>
          <Button variant="ghost" onClick={() => setPreviewing(m)} data-testid={"service-model-preview-" + m.id}>
            {t("serviceModels.preview")}
          </Button>
          <Button variant="ghost" onClick={() => setEditing(m)} data-testid={"service-model-edit-" + m.id}>
            {t("common.edit")}
          </Button>
          <Button
            variant="ghost"
            className="text-red-600"
            onClick={() => setDeleting(m)}
            data-testid={"service-model-delete-" + m.id}
          >
            {t("common.delete")}
          </Button>
        </div>
      ),
    },
  ];

  if (listQuery.isError) {
    return <QueryError error={listQuery.error} onRetry={() => void listQuery.refetch()} />;
  }

  return (
    <section>
      <PageHeader
        title={t("serviceModels.title")}
        actions={
          <Button onClick={() => setCreating(true)} disabled={strategies.length === 0}>
            {t("serviceModels.new")}
          </Button>
        }
      />

      <p className="mb-3 text-xs text-slate-500">{t("serviceModels.hint")}</p>

      {listQuery.isLoading ? (
        <Spinner label={t("common.loading")} />
      ) : (
        <Table
          columns={columns}
          rows={serviceModels}
          rowKey={(m) => m.id}
          empty={
            <EmptyState
              title={t("serviceModels.empty")}
              description={t("serviceModels.emptyHint")}
              action={<Button onClick={() => setCreating(true)}>{t("serviceModels.new")}</Button>}
            />
          }
        />
      )}

      {creating ? (
        <NewServiceDrawer
          strategies={strategies}
          onClose={() => setCreating(false)}
          onSaved={async () => {
            await client.invalidateQueries({ queryKey: ["service-models"] });
            setCreating(false);
          }}
        />
      ) : null}

      {editing ? (
        <EditDrawer
          model={editing}
          onClose={() => setEditing(null)}
          onSaved={async () => {
            await client.invalidateQueries({ queryKey: ["service-models"] });
            setEditing(null);
          }}
        />
      ) : null}

      {routing ? (
        <RoutingDrawer
          key={routing.id}
          model={routing}
          strategies={strategies}
          onClose={() => setRouting(null)}
          onSaved={async () => {
            await client.invalidateQueries({ queryKey: ["service-models"] });
          }}
        />
      ) : null}

      <PreviewDrawer model={previewing} strategies={strategies} onClose={() => setPreviewing(null)} />

      <ConfirmDialog
        open={deleting !== null}
        title={t("serviceModels.deleteTitle")}
        description={t("serviceModels.deleteMessage", { name: deleting?.name ?? "" })}
        danger
        busy={busy}
        onCancel={() => setDeleting(null)}
        onConfirm={() => (deleting ? void remove(deleting) : undefined)}
      />
    </section>
  );
}

/** useCapabilityInputs 承载能力声明的两个 token 上限草稿与本地校验。 */
function useCapabilityInputs(model: ServiceModel | null) {
  const { t } = useI18n();
  // 两个 token 上限用字符串草稿承接：受控输入不能直接回写解析结果，
  // 否则输入 "128K" 会在敲到 "K" 之前就被改写成 "128"，简写根本打不进去。
  const [tokenDraft, setTokenDraft] = useState({
    contextWindow: model && model.context_window > 0 ? String(model.context_window) : "",
    maxOutputTokens: model && model.max_output_tokens > 0 ? String(model.max_output_tokens) : "",
  });
  const [tokenError, setTokenError] = useState<string | null>(null);

  /** setTokens 更新草稿并在可解析时同步到表单；非法值只报错、保留草稿原文。 */
  function setTokens(field: "contextWindow" | "maxOutputTokens", raw: string): number | null {
    setTokenDraft((draft) => ({ ...draft, [field]: raw }));
    const parsed = parseTokenCount(raw);
    if (parsed === null) {
      setTokenError(t("model.positiveIntegerRequired"));
      return null;
    }
    setTokenError(null);
    return parsed;
  }

  return { tokenDraft, tokenError, setTokens };
}

/**
 * StrategyEditor 渲染策略下拉 + 按策略 schema 动态生成的参数表单。
 *
 * 新建抽屉与路由设置抽屉共用一个块；策略字段来自 Describe().Fields，不写死策略。
 */
function StrategyEditor({
  strategies,
  strategyName,
  config,
  onStrategyChange,
  onConfigChange,
}: {
  strategies: RouterStrategy[];
  strategyName: string;
  config: Record<string, unknown>;
  onStrategyChange: (name: string) => void;
  onConfigChange: (next: Record<string, unknown>) => void;
}) {
  const { t } = useI18n();
  const activeStrategy = strategies.find((s) => s.name === strategyName);

  return (
    <>
      <Field
        label={t("serviceModels.strategy")}
        hint={
          activeStrategy
            ? strategyDescription(t, activeStrategy.name, activeStrategy.description)
            : undefined
        }
      >
        <Select
          value={strategyName}
          data-testid="service-model-strategy"
          onChange={(e) => onStrategyChange(e.target.value)}
        >
          {strategies.map((s) => (
            <option key={s.name} value={s.name}>
              {strategyTitle(t, s.name, s.title || s.name)}
            </option>
          ))}
        </Select>
      </Field>

      <div className="border-t border-line pt-4">
        <div className="mb-2 text-sm font-medium text-slate-700">{t("serviceModels.strategyConfig")}</div>
        <div className="space-y-3">
          {(activeStrategy?.fields ?? []).map((field) => (
            <StrategyFieldInput
              key={field.key}
              strategyName={activeStrategy?.name ?? strategyName}
              field={field}
              value={config[field.key]}
              onChange={(v) => onConfigChange({ ...config, [field.key]: v })}
            />
          ))}
        </div>
      </div>
    </>
  );
}

/**
 * missingStrategyFields 收集策略描述表里标了 required 但仍是空值的字段。
 *
 * 不能只按「名字非空」放行：decision 策略的 decision_model_id 是必填且默认 0，
 * 让用户能点 Save 只会换来一次必然的 400。判空口径与 StrategyFieldInput 的控件一致：
 * bool 恒有值，int/model 按 0 视为未填，string/enum 按空串视为未填。
 */
function missingStrategyFields(
  strategy: RouterStrategy | undefined,
  config: Record<string, unknown>,
): RouterStrategyField[] {
  return (strategy?.fields ?? []).filter((field) => {
    if (!field.required) return false;
    const raw = config[field.key];
    if (field.type === "bool") return false;
    if (field.type === "int" || field.type === "model") {
      return !Number.isSafeInteger(Number(raw)) || Number(raw) <= 0;
    }
    return String(raw ?? "").trim() === "";
  });
}

/** RequiredStrategyHint 提示缺失的必填策略字段（新建/路由设置抽屉共用）。 */
function RequiredStrategyHint({
  strategy,
  missing,
}: {
  strategy: RouterStrategy | undefined;
  missing: RouterStrategyField[];
}) {
  const { t } = useI18n();
  if (missing.length === 0) return null;
  return (
    <p className="text-xs text-amber-600" data-testid="service-model-required-hint">
      {t("serviceModels.requiredFields", {
        fields: missing.map((field) => strategyFieldTitle(t, strategy?.name ?? "", field)).join(", "),
      })}
    </p>
  );
}

/**
 * EditDrawer 只渲染模型自身信息与能力声明。
 *
 * 策略与候选上游由路由设置抽屉管理；这里不发 routing_strategy*，一次改名不会
 * 把路由配置悄悄覆盖掉。name_key 只读派生，不随 PUT 回传。
 */
function EditDrawer({
  model,
  onClose,
  onSaved,
}: {
  model: ServiceModel;
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const { t } = useI18n();
  const toast = useToast();
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [form, setForm] = useState<ServiceModelInput>(() => formFrom(model));
  const { tokenDraft, tokenError, setTokens } = useCapabilityInputs(model);

  const set = <K extends keyof ServiceModelInput>(key: K, value: ServiceModelInput[K]) =>
    setForm((f) => ({ ...f, [key]: value }));

  const canSave = form.name.trim() !== "" && tokenError === null;

  async function save() {
    setSaving(true);
    setError(null);
    try {
      // PUT 是局部更新：明确不带 routing_strategy* 与只读 name_key。
      const body = {
        name: form.name,
        display_name: form.display_name,
        description: form.description,
        enabled: form.enabled,
        context_window: form.context_window,
        max_output_tokens: form.max_output_tokens,
        supports_image: form.supports_image,
        effort_levels: form.effort_levels,
      };
      await api("/admin/service-models/" + model.id, { method: "PUT", body: JSON.stringify(body) });
      toast(t("common.saved"), "success");
      await onSaved();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  }

  return (
    <Drawer
      open
      title={t("serviceModels.editTitle")}
      onClose={onClose}
      footer={
        <div className="flex justify-end gap-2">
          <Button variant="secondary" onClick={onClose} disabled={saving}>
            {t("common.cancel")}
          </Button>
          <Button onClick={() => void save()} disabled={saving || !canSave} data-testid="service-model-save">
            {t("common.save")}
          </Button>
        </div>
      }
    >
      <div className="space-y-4">
        {error ? <div className="rounded bg-red-50 px-3 py-2 text-sm text-red-700">{error}</div> : null}

        <Field label={t("serviceModels.name")} hint={t("serviceModels.nameHint")}>
          <Input
            value={form.name}
            onChange={(e) => set("name", e.target.value)}
            data-testid="service-model-name"
          />
        </Field>
        <p className="-mt-2 text-xs text-slate-500">
          {t("serviceModels.nameKey")}: <span className="font-mono">{model.name_key}</span>
        </p>

        <Field label={t("serviceModels.displayName")} hint={t("serviceModels.displayNameHint")}>
          <Input
            value={form.display_name ?? ""}
            onChange={(e) => set("display_name", e.target.value)}
            data-testid="service-model-display-name"
          />
        </Field>

        <Field label={t("serviceModels.description")}>
          <Input value={form.description ?? ""} onChange={(e) => set("description", e.target.value)} />
        </Field>

        <label className="flex items-center gap-2 text-sm text-slate-700">
          <input
            type="checkbox"
            checked={form.enabled ?? true}
            onChange={(e) => set("enabled", e.target.checked)}
            data-testid="service-model-form-enabled"
          />
          {t("serviceModels.enabled")}
        </label>

        <div className="border-t border-line pt-4" data-testid="service-model-capabilities">
          <div className="mb-2 text-sm font-medium text-slate-700">{t("serviceModels.capabilities")}</div>
          <CapabilityFields
            contextWindow={tokenDraft.contextWindow}
            maxOutputTokens={tokenDraft.maxOutputTokens}
            onTokens={(field, raw) => {
              const parsed = setTokens(field, raw);
              if (parsed !== null) {
                set(field === "contextWindow" ? "context_window" : "max_output_tokens", parsed);
              }
            }}
            error={tokenError}
            supportsImage={form.supports_image ?? false}
            onSupportsImage={(next) => set("supports_image", next)}
            effortLevels={form.effort_levels ?? []}
            onEffortLevels={(next) => set("effort_levels", next)}
          />
        </div>
      </div>
    </Drawer>
  );
}

/** TargetRowDraft 是候选边表单行：字符串承接草稿，保存时再校验并转数字。 */
type TargetRowDraft = {
  provider_model_id: number;
  scope: RouterScope;
  scope_id: string;
  priority: string;
};

/** TargetDraft 是校验通过、待提交的候选边。 */
type TargetDraft = {
  provider_model_id: number;
  scope: RouterScope;
  scope_id: number;
  priority: number;
};

const emptyTargetRow: TargetRowDraft = { provider_model_id: 0, scope: "global", scope_id: "", priority: "0" };

/** draftToTarget 按路由设置抽屉的同一口径校验一行草稿；非法时返回错误文案。 */
function draftToTarget(row: TargetRowDraft, t: Translate): TargetDraft | string {
  if (row.provider_model_id <= 0) return t("serviceModels.targetRequired");
  // 作用域与 scope_id 必须成对合法：非 global 需要正整数 ID。
  const scopeID = row.scope === "global" ? 0 : parseScopeID(row.scope_id);
  if (scopeID === null) return t("serviceModels.scopeIdRequired");
  const priority = parsePriority(row.priority);
  if (priority === null) return t("model.positiveIntegerRequired");
  return { provider_model_id: row.provider_model_id, scope: row.scope, scope_id: scopeID, priority };
}

/**
 * TargetDraftEditor 是新建抽屉里的候选边区：内存草稿列表 + 新增区。
 *
 * 不即时写库——边要等服务创建成功拿到 id 后才能逐条 POST。新增区沿用路由设置
 * 抽屉的 testid 与校验，保存时把每条草稿转成 TargetDraft。
 */
function TargetDraftEditor({
  drafts,
  onChange,
}: {
  drafts: TargetDraft[];
  onChange: (next: TargetDraft[]) => void;
}) {
  const { t } = useI18n();
  const [adding, setAdding] = useState<TargetRowDraft>(emptyTargetRow);
  const [error, setError] = useState("");

  const providers = useQuery({
    queryKey: ["provider-models"],
    queryFn: () => api<{ models: ProviderModel[] }>("/admin/provider-models"),
  });
  const credentials = useQuery({
    queryKey: ["credentials"],
    queryFn: () => api<{ credentials: Credential[] }>("/admin/credentials"),
  });
  const credentialName = useMemo(() => {
    const map = new Map<number, string>();
    (credentials.data?.credentials ?? []).forEach((c) => map.set(c.id, c.name));
    return map;
  }, [credentials.data]);
  const providerNames = useMemo(() => {
    const map = new Map<number, string>();
    (providers.data?.models ?? []).forEach((m) => map.set(m.id, m.model_name || m.model_id));
    return map;
  }, [providers.data]);
  const providerCredentialName = useMemo(() => {
    const map = new Map<number, string>();
    (providers.data?.models ?? []).forEach((m) => {
      map.set(m.id, m.credential_id > 0 ? credentialName.get(m.credential_id) ?? "" : t("provider.noCredential"));
    });
    return map;
  }, [providers.data, credentialName, t]);

  function add() {
    const parsed = draftToTarget(adding, t);
    if (typeof parsed === "string") {
      setError(parsed);
      return;
    }
    setError("");
    onChange([...drafts, parsed]);
    setAdding(emptyTargetRow);
  }

  return (
    <div className="space-y-3">
      <p className="text-xs text-slate-500">{t("serviceModels.routingHint")}</p>
      {drafts.length === 0 ? (
        <p className="text-xs text-slate-500">{t("serviceModels.targetsEmpty")}</p>
      ) : (
        <div className="space-y-1">
          {drafts.map((draft, index) => (
            <div
              key={index}
              className="flex items-center justify-between gap-2 rounded border border-line px-2 py-1 text-sm"
              data-testid={"new-target-row-" + index}
            >
              <span className="min-w-0 truncate">
                {(providerNames.get(draft.provider_model_id) ?? "—") +
                  (providerCredentialName.get(draft.provider_model_id)
                    ? " · " + providerCredentialName.get(draft.provider_model_id)
                    : "") +
                  " · " +
                  t(SCOPE_LABEL[draft.scope]) +
                  (draft.scope === "global" ? "" : " #" + draft.scope_id) +
                  " · " +
                  draft.priority}
              </span>
              <Button
                variant="ghost"
                className="text-red-600"
                onClick={() => onChange(drafts.filter((_, i) => i !== index))}
                data-testid={"new-target-remove-" + index}
              >
                {t("common.delete")}
              </Button>
            </div>
          ))}
        </div>
      )}

      <div className="space-y-2 rounded-lg border border-line p-3">
        <div className="text-sm font-medium text-slate-700">{t("serviceModels.addTarget")}</div>
        <Field label={t("serviceModels.target")}>
          <Select
            value={adding.provider_model_id}
            data-testid="new-target-provider"
            onChange={(e) => setAdding({ ...adding, provider_model_id: Number(e.target.value) })}
          >
            <option value={0}>{t("common.select")}</option>
            {(providers.data?.models ?? []).map((m) => {
              const cred = providerCredentialName.get(m.id) ?? "";
              return (
                <option key={m.id} value={m.id}>
                  {(m.model_name || m.model_id) + (cred ? " · " + cred : "") + " (#" + m.id + ")"}
                </option>
              );
            })}
          </Select>
        </Field>
        <div className="grid grid-cols-2 gap-2">
          <Field label={t("scope.label")}>
            <Select
              value={adding.scope}
              data-testid="new-target-scope"
              onChange={(e) => setAdding({ ...adding, scope: e.target.value as RouterScope })}
            >
              {SCOPES.map((scope) => (
                <option key={scope} value={scope}>
                  {t(SCOPE_LABEL[scope])}
                </option>
              ))}
            </Select>
          </Field>
          <Field label={t("scope.id")}>
            <Input
              type="number"
              min={1}
              value={adding.scope_id}
              disabled={adding.scope === "global"}
              data-testid="new-target-scope-id"
              onChange={(e) => setAdding({ ...adding, scope_id: e.target.value })}
            />
          </Field>
        </div>
        <Field label={t("scope.priority")} hint={t("scope.priorityHint")}>
          <Input
            type="number"
            value={adding.priority}
            data-testid="new-target-priority"
            onChange={(e) => setAdding({ ...adding, priority: e.target.value })}
          />
        </Field>
        {error ? <ErrorText>{error}</ErrorText> : null}
        <Button onClick={add} data-testid="new-target-add">
          {t("serviceModels.addTarget")}
        </Button>
      </div>
    </div>
  );
}

/**
 * NewServiceDrawer 新建一个下游名：一个表单配齐基础信息、策略与参数、候选边与能力声明。
 *
 * 候选边是内存草稿：保存时先 POST 创建下游名拿到 id，再按顺序 POST 每条候选边；
 * 某条边失败就停下报错（服务本身已建好，后续保存不再重复 POST 服务）。
 */
function NewServiceDrawer({
  strategies,
  onClose,
  onSaved,
}: {
  strategies: RouterStrategy[];
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const { t } = useI18n();
  const toast = useToast();
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [form, setForm] = useState<ServiceModelInput>(() => emptyForm(strategies));
  const [config, setConfig] = useState<Record<string, unknown>>(() => defaultConfig(defaultStrategy(strategies)));
  const [drafts, setDrafts] = useState<TargetDraft[]>([]);
  const { tokenDraft, tokenError, setTokens } = useCapabilityInputs(null);
  // 建服务成功后记下 id：候选边重试时不再重复 POST 服务本身。
  const [createdID, setCreatedID] = useState<number | null>(null);
  // 已成功 POST 的草稿下标：某条边失败后重试时只补发剩下的边，
  // 否则已建成功的边会被重复 POST（四元组唯一，后端会 409）。
  const [postedDrafts, setPostedDrafts] = useState<Set<number>>(() => new Set());

  const activeStrategy = strategies.find((s) => s.name === form.routing_strategy);
  const set = <K extends keyof ServiceModelInput>(key: K, value: ServiceModelInput[K]) =>
    setForm((f) => ({ ...f, [key]: value }));

  const missingRequired = missingStrategyFields(activeStrategy, config);
  const canSave = form.name.trim() !== "" && missingRequired.length === 0 && tokenError === null;

  function switchStrategy(name: string) {
    set("routing_strategy", name);
    setConfig(defaultConfig(strategies.find((x) => x.name === name)));
  }

  async function save() {
    let args: Record<string, unknown>;
    try {
      args = strategyArgs(activeStrategy, config);
    } catch {
      setError(t("serviceModels.strategyJsonInvalid"));
      return;
    }
    setSaving(true);
    setError(null);
    try {
      let id = createdID;
      const body: ServiceModelInput = { ...form, routing_strategy_args: JSON.stringify(args) };
      if (id === null) {
        const created = await api<{ id: number }>("/admin/service-models", {
          method: "POST",
          body: JSON.stringify(body),
        });
        id = created.id;
        setCreatedID(id);
      } else {
        // 服务已建好但候选边上次失败：这次保存要把期间改过的字段一并 PUT（PUT 是局部更新，
        // 传完整表单即可），否则用户改过的名字/描述会被静默丢弃。
        await api("/admin/service-models/" + id, { method: "PUT", body: JSON.stringify(body) });
      }
      for (const [index, draft] of drafts.entries()) {
        if (postedDrafts.has(index)) continue;
        await api("/admin/service-models/" + id + "/targets", {
          method: "POST",
          body: JSON.stringify({
            provider_model_id: draft.provider_model_id,
            scope: draft.scope,
            scope_id: draft.scope_id,
            priority: draft.priority,
            enabled: true,
          }),
        });
        setPostedDrafts((prev) => new Set(prev).add(index));
      }
      toast(t("common.saved"), "success");
      await onSaved();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  }

  return (
    <Drawer
      open
      title={t("serviceModels.newTitle")}
      onClose={onClose}
      footer={
        <div className="flex justify-end gap-2">
          <Button variant="secondary" onClick={onClose} disabled={saving}>
            {t("common.cancel")}
          </Button>
          <Button onClick={() => void save()} disabled={saving || !canSave} data-testid="service-model-save">
            {t("common.save")}
          </Button>
        </div>
      }
    >
      <div className="space-y-4">
        {error ? <div className="rounded bg-red-50 px-3 py-2 text-sm text-red-700">{error}</div> : null}
        <RequiredStrategyHint strategy={activeStrategy} missing={missingRequired} />

        <Field label={t("serviceModels.name")} hint={t("serviceModels.nameHint")}>
          <Input
            value={form.name}
            onChange={(e) => set("name", e.target.value)}
            data-testid="service-model-name"
          />
        </Field>

        <Field label={t("serviceModels.displayName")} hint={t("serviceModels.displayNameHint")}>
          <Input
            value={form.display_name ?? ""}
            onChange={(e) => set("display_name", e.target.value)}
            data-testid="service-model-display-name"
          />
        </Field>

        <Field label={t("serviceModels.description")}>
          <Input value={form.description ?? ""} onChange={(e) => set("description", e.target.value)} />
        </Field>

        <label className="flex items-center gap-2 text-sm text-slate-700">
          <input
            type="checkbox"
            checked={form.enabled ?? true}
            onChange={(e) => set("enabled", e.target.checked)}
            data-testid="service-model-form-enabled"
          />
          {t("serviceModels.enabled")}
        </label>

        <StrategyEditor
          strategies={strategies}
          strategyName={form.routing_strategy}
          config={config}
          onStrategyChange={switchStrategy}
          onConfigChange={setConfig}
        />

        <div className="border-t border-line pt-4">
          <div className="mb-2 text-sm font-medium text-slate-700">{t("serviceModels.candidates")}</div>
          <TargetDraftEditor drafts={drafts} onChange={setDrafts} />
        </div>

        <div className="border-t border-line pt-4">
          <div className="mb-2 text-sm font-medium text-slate-700">{t("serviceModels.capabilities")}</div>
          <CapabilityFields
            contextWindow={tokenDraft.contextWindow}
            maxOutputTokens={tokenDraft.maxOutputTokens}
            onTokens={(field, raw) => {
              const parsed = setTokens(field, raw);
              if (parsed !== null) {
                set(field === "contextWindow" ? "context_window" : "max_output_tokens", parsed);
              }
            }}
            error={tokenError}
            supportsImage={form.supports_image ?? false}
            onSupportsImage={(next) => set("supports_image", next)}
            effortLevels={form.effort_levels ?? []}
            onEffortLevels={(next) => set("effort_levels", next)}
          />
        </div>
      </div>
    </Drawer>
  );
}

/** CapabilityFields 是下游名对外能力声明的输入块（仅展示，不参与网关强制）。 */
function CapabilityFields({
  contextWindow,
  maxOutputTokens,
  onTokens,
  error,
  supportsImage,
  onSupportsImage,
  effortLevels,
  onEffortLevels,
}: {
  /** 两个上限的输入草稿原文（保留 "128K" 这类写法直到解析成功）。 */
  contextWindow: string;
  maxOutputTokens: string;
  onTokens: (field: "contextWindow" | "maxOutputTokens", raw: string) => void;
  /** error 是两个 token 输入的本地校验错误（null 表示无错）。 */
  error: string | null;
  supportsImage: boolean;
  onSupportsImage: (next: boolean) => void;
  effortLevels: string[];
  onEffortLevels: (next: string[]) => void;
}) {
  const { t } = useI18n();
  return (
    <div className="space-y-2">
      <p className="text-xs text-slate-500">{t("serviceModels.capabilitiesHint")}</p>
      <Field label={t("model.contextWindow")} hint={t("model.contextWindowHint")}>
        <Input
          inputMode="text"
          value={contextWindow}
          onChange={(e) => onTokens("contextWindow", e.target.value)}
          placeholder="128000 或 128K"
          data-testid="service-model-context-window"
        />
      </Field>
      <Field label={t("model.maxOutputTokens")} hint={t("model.maxOutputTokensHint")}>
        <Input
          inputMode="text"
          value={maxOutputTokens}
          onChange={(e) => onTokens("maxOutputTokens", e.target.value)}
          placeholder="8192 或 8K"
          data-testid="service-model-max-output-tokens"
        />
      </Field>
      {error ? <ErrorText>{error}</ErrorText> : null}
      <label className="flex items-center gap-2 text-sm">
        <input
          type="checkbox"
          checked={supportsImage}
          onChange={(e) => onSupportsImage(e.target.checked)}
          data-testid="service-model-supports-image"
        />
        {t("model.supportsImage")}
      </label>
      <div className="text-sm">{t("model.effortLevels")}</div>
      <div className="flex flex-wrap gap-3 text-sm" data-testid="service-model-effort-levels">
        {EFFORT_OPTIONS.map((level) => (
          <label key={level} className="flex items-center gap-1">
            <input
              type="checkbox"
              checked={effortLevels.includes(level)}
              onChange={(e) => {
                onEffortLevels(
                  e.target.checked ? [...effortLevels, level] : effortLevels.filter((item) => item !== level),
                );
              }}
            />
            {level}
          </label>
        ))}
      </div>
    </div>
  );
}

/** 决策协议白名单：与后端 provider.IsDecisionModelType 对齐（openai-decisions / systemone）。 */
const DECISION_PROTOCOLS = ["openai-decisions", "systemone"];

/** upstreamLabel 是上游模型下拉与卡片共用的展示名：模型名 · 凭据 · (#id)。 */
function upstreamLabel(model: ProviderModel, credential: string): string {
  return (model.model_name || model.model_id) + (credential ? " · " + credential : "") + " (#" + model.id + ")";
}

/**
 * useUpstreamCatalog 拉取上游模型清单与凭据名，供参数编辑器与预览图共用。
 * 展示口径与候选边下拉一致：模型名 · 凭据 · (#id)；无凭据时用本地免认证文案。
 */
function useUpstreamCatalog() {
  const { t } = useI18n();
  const providers = useQuery({
    queryKey: ["provider-models"],
    queryFn: () => api<{ models: ProviderModel[] }>("/admin/provider-models"),
  });
  const credentials = useQuery({
    queryKey: ["credentials"],
    queryFn: () => api<{ credentials: Credential[] }>("/admin/credentials"),
  });
  const credentialName = useMemo(() => {
    const map = new Map<number, string>();
    (credentials.data?.credentials ?? []).forEach((c) => map.set(c.id, c.name));
    return map;
  }, [credentials.data]);
  /** credentialLabel 给出一行的凭据展示名；未知凭据返回空串（与候选边下拉一致）。 */
  const credentialLabel = useMemo(() => {
    const map = new Map<number, string>();
    (providers.data?.models ?? []).forEach((m) => {
      map.set(m.id, m.credential_id > 0 ? credentialName.get(m.credential_id) ?? "" : t("provider.noCredential"));
    });
    return map;
  }, [providers.data, credentialName, t]);
  return { models: providers.data?.models ?? [], credentialLabel, isLoading: providers.isLoading };
}

/** WeightRowDraft 是权重行草稿：weight 用字符串承接，清空输入框不会立刻塌成 0。 */
type WeightRowDraft = { id: number; providerID: string; weight: string };

let weightRowSeq = 0;

/**
 * weightsToRows 把保存的 weights 对象转成行草稿。
 * 按 provider_model_id 升序（数字键在 JSON.parse 后本就自动升序），回显顺序稳定。
 */
function weightsToRows(value: unknown): WeightRowDraft[] {
  return Object.entries(weightObject(value))
    .sort(([a], [b]) => Number(a) - Number(b))
    .map(([providerID, weight]) => ({
      id: ++weightRowSeq,
      providerID,
      weight: String(weight),
    }));
}

/**
 * rowsToWeights 把行草稿收敛成待提交的 weights 对象：空行/非法行一律忽略。
 *
 * 键由数字 ID 归一化（"09" 与 "9" 是同一个上游），行序即对象键序，
 * 这样 <select> 的数值回写不会被 JSON 的"整数键自动升序"打乱。
 */
function rowsToWeights(rows: WeightRowDraft[]): Record<string, number> {
  const out: Record<string, number> = {};
  for (const row of rows) {
    const id = Number(row.providerID);
    const weight = Number(row.weight);
    if (!Number.isSafeInteger(id) || id <= 0) continue;
    if (!Number.isInteger(weight) || weight < 1 || weight > 10000) continue;
    out[String(id)] = weight;
  }
  return out;
}


/**
 * WeightsEditor 是 weights 字段的行编辑器：逐行选上游 + 填权重（1..10000），增删行。
 *
 * 行草稿在组件内维护（value 是收敛后的对象），行变化时把 rowsToWeights 的结果回写表单；
 * 空行与非法权重不写入对象，因此清空输入不会把权重塌成 0，也不会留下 "0": 0 的脏数据。
 */
function WeightsEditor({
  value,
  onChange,
}: {
  value: Record<string, number>;
  onChange: (next: Record<string, number>) => void;
}) {
  const { t } = useI18n();
  const catalog = useUpstreamCatalog();
  // 行草稿自身便是受控状态；只有 value 不是本组件最近一次提交的那份时（例如切换策略
  // 重置配置、抽屉重新打开）才按外部值重建行。不能按对象 keys 回显：JSON 对象的整数键
  // 会自动升序，"12" 在 "9" 前，按回显重建会把行顺序悄悄换掉。
  const [rows, setRows] = useState<WeightRowDraft[]>(() => weightsToRows(value));
  // emittedRef 记最近一次提交给表单的对象：父组件回显它时不重建行，也不重跑下方 effect
  // （行增删会改动 rows，若用 state 做依赖会造成父子互相触发）。
  const emittedRef = useRef("");
  const externalKey = JSON.stringify(weightObject(value));
  useEffect(() => {
    if (externalKey === emittedRef.current) return;
    emittedRef.current = externalKey;
    setRows(weightsToRows(value));
  }, [externalKey]);

  function update(next: WeightRowDraft[]) {
    setRows(next);
    const emitted = rowsToWeights(next);
    emittedRef.current = JSON.stringify(emitted);
    onChange(emitted);
  }

  function setRow(id: number, patch: Partial<WeightRowDraft>) {
    update(rows.map((row) => (row.id === id ? { ...row, ...patch } : row)));
  }

  return (
    <div className="space-y-2">
      {rows.length === 0 ? (
        <p className="text-xs text-slate-500">{t("serviceModels.weights.empty")}</p>
      ) : (
        <div className="space-y-1">
          {rows.map((row, index) => {
            const known = catalog.models.some((m) => String(m.id) === row.providerID);
            return (
              <div
                key={row.id}
                className="flex items-center gap-2 rounded border border-line px-2 py-1"
                data-testid={"weights-row-" + index}
              >
                <Select
                  className="min-w-0 flex-1"
                  value={row.providerID}
                  data-testid={"weights-provider-" + index}
                  onChange={(e) => setRow(row.id, { providerID: e.target.value })}
                >
                  <option value="">{t("serviceModels.target")}</option>
                  {/* 已保存但上游清单里没有的 ID（已删/未加载）保留为选项，否则回显会悄悄丢权重。 */}
                  {known || row.providerID === "" ? null : (
                    <option value={row.providerID}>#{row.providerID}</option>
                  )}
                  {catalog.models.map((m) => (
                    <option key={m.id} value={String(m.id)}>
                      {upstreamLabel(m, catalog.credentialLabel.get(m.id) ?? "")}
                    </option>
                  ))}
                </Select>
                <Input
                  className="w-24"
                  type="number"
                  min={1}
                  max={10000}
                  value={row.weight}
                  aria-label={t("serviceModels.weights.weight")}
                  data-testid={"weights-value-" + index}
                  onChange={(e) => setRow(row.id, { weight: e.target.value })}
                />
                <Button
                  variant="ghost"
                  className="text-red-600"
                  onClick={() => update(rows.filter((item) => item.id !== row.id))}
                  data-testid={"weights-remove-" + index}
                >
                  {t("serviceModels.weights.remove")}
                </Button>
              </div>
            );
          })}
        </div>
      )}
      <Button onClick={() => update([...rows, { id: ++weightRowSeq, providerID: "", weight: "" }])} data-testid="weights-add">
        {t("serviceModels.weights.add")}
      </Button>
    </div>
  );
}

/**
 * DecisionModelSelect 是 model 类型字段的下拉：只列决策协议的上游行。
 *
 * 选项值仍是 provider_model_id 的字符串（与其它字段的表单态一致：空串表示未选，
 * 必填判空与提交时 Number() 归一的既有口径都由上层处理）。
 * 没有决策协议的上游时给出空态提示，而不是让用户面对一个永远选不出来的必填项。
 */
function DecisionModelSelect({
  fieldKey,
  value,
  onChange,
}: {
  fieldKey: string;
  value: unknown;
  onChange: (v: unknown) => void;
}) {
  const { t } = useI18n();
  const catalog = useUpstreamCatalog();
  const decisionModels = catalog.models.filter(
    (m) => m.kind !== "down" && DECISION_PROTOCOLS.includes(m.protocol_type),
  );
  const current = String(value ?? "");
  const hasCurrent = current !== "" && Number(current) > 0;

  return (
    <>
      <Select
        value={hasCurrent ? current : ""}
        onChange={(e) => onChange(e.target.value)}
        data-testid={"strategy-field-" + fieldKey}
      >
        <option value="">{t("serviceModels.decisionModel.placeholder")}</option>
        {decisionModels.map((m) => (
          <option key={m.id} value={String(m.id)}>
            #{m.id} · {m.model_name || m.model_id}
            {catalog.credentialLabel.get(m.id) ? " · " + catalog.credentialLabel.get(m.id) : ""}
          </option>
        ))}
      </Select>
      {!catalog.isLoading && decisionModels.length === 0 ? (
        <p className="mt-1 text-xs text-amber-600" data-testid="decision-model-empty">
          {t("serviceModels.decisionModel.empty")}
        </p>
      ) : null}
    </>
  );
}

/** StrategyFieldInput 按字段类型渲染控件（当前支持 string/int/bool/enum/model/json）。 */
function StrategyFieldInput({
  strategyName,
  field,
  value,
  onChange,
}: {
  strategyName: string;
  field: RouterStrategyField;
  value: unknown;
  onChange: (v: unknown) => void;
}) {
  const { t } = useI18n();
  const title = strategyFieldTitle(t, strategyName, field);
  const description = strategyFieldDescription(t, strategyName, field);

  if (field.type === "bool") {
    return (
      <label className="flex items-center gap-2 text-sm text-slate-700">
        <input type="checkbox" checked={Boolean(value)} onChange={(e) => onChange(e.target.checked)} />
        <span>{title}</span>
      </label>
    );
  }

  if (field.type === "enum") {
    return (
      <Field label={title} hint={description}>
        <Select value={String(value ?? "")} onChange={(e) => onChange(e.target.value)}>
          {(field.enum ?? []).map((o) => (
            <option key={o} value={o}>
              {o}
            </option>
          ))}
        </Select>
      </Field>
    );
  }

  if (field.type === "int") {
    return (
      <Field label={title} hint={description}>
        <Input
          type="number"
          min={field.min}
          max={field.max}
          value={Number(value ?? 0)}
          onChange={(e) => onChange(Number(e.target.value))}
          data-testid={"strategy-field-" + field.key}
        />
      </Field>
    );
  }

  if (field.type === "json") {
    if (isWeightsField(field)) {
      // weights 是唯一有行编辑器的 json 字段：逐行选上游 + 权重，提交回 {"<id>": n} 对象。
      return (
        <Field label={title} hint={description}>
          <WeightsEditor
            value={weightObject(value)}
            onChange={(next) => onChange(next)}
          />
        </Field>
      );
    }
    // 其余 json 字段保存策略的复合配置，用文本域承接原始 JSON（未知字段不丢编辑能力）。
    return (
      <Field label={title} hint={description}>
        <textarea
          className="h-28 w-full rounded-md border border-line-strong px-3 py-2 font-mono text-xs outline-none focus-visible:border-blue-500 focus-visible:ring-2 focus-visible:ring-blue-500/40"
          value={String(value ?? "")}
          onChange={(e) => onChange(e.target.value)}
          data-testid={"strategy-field-" + field.key}
        />
      </Field>
    );
  }

  if (field.type === "model") {
    // model 类型指上游 provider model ID（决策模型是站点级直连，不经下游名），
    // 下拉里只列决策协议的 ai_model 行，避免手抄 ID 选错协议。
    return (
      <Field label={title} hint={description}>
        <DecisionModelSelect fieldKey={field.key} value={value} onChange={onChange} />
      </Field>
    );
  }

  return (
    <Field label={title} hint={description}>
      <Input
        value={String(value ?? "")}
        onChange={(e) => onChange(e.target.value)}
        data-testid={"strategy-field-" + field.key}
      />
    </Field>
  );
}

/**
 * RoutingDrawer（路由设置）管理这个下游名的路由配置：策略下拉 + 参数表单 +
 * 候选上游关联边（作用域 / 优先级 / 启停）。
 *
 * 策略与参数由底部「保存」提交 PUT /admin/service-models/{id}；候选边仍是即时
 * 增删改（与之前 TargetsDrawer 行为一致）。
 */
function RoutingDrawer({
  model,
  strategies,
  onClose,
  onSaved,
}: {
  model: ServiceModel;
  strategies: RouterStrategy[];
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const { t } = useI18n();
  const toast = useToast();
  const client = useQueryClient();
  const [saving, setSaving] = useState(false);
  const [strategyError, setStrategyError] = useState<string | null>(null);
  const [strategyName, setStrategyName] = useState(model.routing_strategy);
  const [config, setConfig] = useState<Record<string, unknown>>(() =>
    formConfig(
      model.routing_strategy_args,
      strategies.find((s) => s.name === model.routing_strategy),
    ),
  );
  // 新建边也用字符串承接 scope_id / priority：空格与 "128K" 式误输入不该变成 0。
  const [adding, setAdding] = useState<{
    provider_model_id: number;
    scope: RouterScope;
    scope_id: string;
    priority: string;
  }>({ provider_model_id: 0, scope: "global", scope_id: "", priority: "0" });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  // 每行一个草稿：输入框按键只改草稿，blur/Enter 才发 PUT，
  // 否则输入 "12" 会先写 1 再写 12（以及作用域未定时的半成品请求）。
  const [drafts, setDrafts] = useState<Record<number, { scopeID: string; priority: string }>>({});

  const targets = useQuery({
    queryKey: ["service-model-targets", model.id],
    queryFn: () => api<{ targets: ServiceModelTarget[] }>("/admin/service-models/" + model.id + "/targets"),
  });
  // 候选上游清单：关联边只引上游 ID，下拉里用展示名降低手抄错误。
  const providers = useQuery({
    queryKey: ["provider-models"],
    queryFn: () => api<{ models: ProviderModel[] }>("/admin/provider-models"),
  });
  const credentials = useQuery({
    queryKey: ["credentials"],
    queryFn: () => api<{ credentials: Credential[] }>("/admin/credentials"),
  });
  const credentialName = useMemo(() => {
    const map = new Map<number, string>();
    (credentials.data?.credentials ?? []).forEach((c) => map.set(c.id, c.name));
    return map;
  }, [credentials.data]);
  const providerNames = useMemo(() => {
    const map = new Map<number, string>();
    (providers.data?.models ?? []).forEach((m) => map.set(m.id, m.model_name || m.model_id));
    return map;
  }, [providers.data]);
  const providerCredentialName = useMemo(() => {
    const map = new Map<number, string>();
    (providers.data?.models ?? []).forEach((m) => {
      map.set(m.id, m.credential_id > 0 ? credentialName.get(m.credential_id) ?? "" : t("provider.noCredential"));
    });
    return map;
  }, [providers.data, credentialName, t]);

  async function refresh() {
    await client.invalidateQueries({ queryKey: ["service-model-targets", model.id] });
    await client.invalidateQueries({ queryKey: ["service-models"] });
  }

  const activeStrategy = strategies.find((s) => s.name === strategyName);
  const missingRequired = missingStrategyFields(activeStrategy, config);
  const canSaveStrategy = missingRequired.length === 0;

  function switchStrategy(name: string) {
    setStrategyName(name);
    setConfig(defaultConfig(strategies.find((x) => x.name === name)));
  }

  async function saveStrategy() {
    let args: Record<string, unknown>;
    try {
      args = strategyArgs(activeStrategy, config);
    } catch {
      setStrategyError(t("serviceModels.strategyJsonInvalid"));
      return;
    }
    setSaving(true);
    setStrategyError(null);
    try {
      await api("/admin/service-models/" + model.id, {
        method: "PUT",
        body: JSON.stringify({ routing_strategy: strategyName, routing_strategy_args: JSON.stringify(args) }),
      });
      toast(t("common.saved"), "success");
      await onSaved();
    } catch (err) {
      setStrategyError(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  }

  async function add() {
    if (adding.provider_model_id <= 0) {
      setError(t("serviceModels.targetRequired"));
      return;
    }
    // 作用域与 scope_id 必须成对合法：非 global 需要正整数 ID。
    const scopeID = adding.scope === "global" ? 0 : parseScopeID(adding.scope_id);
    if (scopeID === null) {
      setError(t("serviceModels.scopeIdRequired"));
      return;
    }
    const priority = parsePriority(adding.priority);
    if (priority === null) {
      setError(t("model.positiveIntegerRequired"));
      return;
    }
    setBusy(true);
    setError("");
    try {
      await api("/admin/service-models/" + model.id + "/targets", {
        method: "POST",
        body: JSON.stringify({
          provider_model_id: adding.provider_model_id,
          scope: adding.scope,
          scope_id: scopeID,
          priority,
          enabled: true,
        }),
      });
      toast(t("common.saved"), "success");
      setAdding({ provider_model_id: 0, scope: "global", scope_id: "", priority: "0" });
      await refresh();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  async function patch(target: ServiceModelTarget, body: Partial<ServiceModelTargetInput>) {
    try {
      await api("/admin/service-models/" + model.id + "/targets/" + target.id, {
        method: "PUT",
        body: JSON.stringify(body),
      });
      // 提交成功后丢掉该行草稿，回到服务端真值，避免草稿与服务端漂移。
      setDrafts((prev) => {
        const next = { ...prev };
        delete next[target.id];
        return next;
      });
      await refresh();
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err));
    }
  }

  /** draftOf 取行草稿；未编辑过时回落到服务端的当前值。 */
  function draftOf(row: ServiceModelTarget) {
    return {
      // global 边的 scope_id 恒为 0，输入框留空而不是显示 "0"：
      // 否则用户点进去再离开就会被当成「填了非法 ID」。
      scopeID: drafts[row.id]?.scopeID ?? (row.scope === "global" ? "" : String(row.scope_id)),
      priority: drafts[row.id]?.priority ?? String(row.priority),
    };
  }

  function setDraft(row: ServiceModelTarget, next: Partial<{ scopeID: string; priority: string }>) {
    setDrafts((prev) => ({
      ...prev,
      [row.id]: { ...draftOf(row), ...prev[row.id], ...next },
    }));
  }

  /** dropDraft 丢掉该行的草稿，让输入框回到服务端真值。 */
  function dropDraft(id: number) {
    setDrafts((prev) => {
      const next = { ...prev };
      delete next[id];
      return next;
    });
  }

  /**
   * commitScope 提交一次完整的作用域切换：scope 与 scope_id 必须成对下发。
   *
   * 后端把请求里缺省的字段与库里旧值合并后再规范化，所以只发 scope 时
   * global 边的旧 scope_id=0 会让 scope=key 直接非法；而只发 scope_id 也同理。
   * 这里要求切换前已有非零 ID，否则不改作用域（避免"只能删了重建"）。
   */
  async function commitScope(row: ServiceModelTarget, scope: RouterScope) {
    if (scope === row.scope) return;
    if (scope === "global") {
      await patch(row, { scope, scope_id: 0 });
      return;
    }
    const scopeID = parseScopeID(draftOf(row).scopeID);
    if (scopeID === null) {
      // 没有可用 ID 就不发请求：留在这里只会换来一个必然失败的 PUT。
      toast(t("serviceModels.scopeIdRequired"));
      return;
    }
    await patch(row, { scope, scope_id: scopeID });
  }

  /** commitScopeID 在输入结束时提交作用域 ID；空串与非正整数一律不发请求。 */
  async function commitScopeID(row: ServiceModelTarget) {
    const raw = draftOf(row).scopeID;
    const scopeID = parseScopeID(raw);
    if (scopeID === null) {
      // 非法或空输入原样留在输入框会与库里的真值不一致，且会一直卡住作用域切换；
      // 直接回滚草稿并提示，用户能看到「没生效」这个结果。
      dropDraft(row.id);
      if (raw.trim() !== "") toast(t("serviceModels.scopeIdRequired"));
      return;
    }
    // global 边的 scope_id 恒为 0：这里只把输入留作草稿，
    // 等用户把作用域也切走时由 commitScope 成对提交。
    if (row.scope === "global") return;
    if (scopeID === row.scope_id) return;
    await patch(row, { scope: row.scope, scope_id: scopeID });
  }

  /** commitPriority 在输入结束时提交优先级；空串不改动。 */
  async function commitPriority(row: ServiceModelTarget) {
    const priority = parsePriority(draftOf(row).priority);
    if (priority === null) return;
    if (priority === row.priority) return;
    await patch(row, { priority });
  }

  async function remove(target: ServiceModelTarget) {
    try {
      await api("/admin/service-models/" + model.id + "/targets/" + target.id, { method: "DELETE" });
      await refresh();
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err));
    }
  }

  const columns: Column<ServiceModelTarget>[] = [
    {
      key: "provider",
      header: t("serviceModels.target"),
      render: (row) => {
        const credential = providerCredentialName.get(row.provider_model_id);
        return (
          <span className="text-sm" data-testid={"target-provider-" + row.provider_model_id}>
            {providerNames.get(row.provider_model_id) ?? "—"}
            {credential ? " · " + credential : ""}
            <span className="ml-1 font-mono text-xs text-slate-500">#{row.provider_model_id}</span>
            {row.auto_created ? (
              <span className="ml-2 align-middle" data-testid={"target-auto-" + row.id}>
                <Badge tone="amber">{t("serviceModels.autoCreated")}</Badge>
              </span>
            ) : null}
          </span>
        );
      },
    },
    {
      key: "scope",
      header: t("scope.label"),
      render: (row) => {
        // 切到非 global 作用域必须同时给出非零 scope_id，否则这次 PUT 必然非法。
        // 数字框始终可编辑，用户先填 ID、再切作用域即可；没有 ID 时只禁用「更具体」的选项
        // （global 永远可选，否则清空 ID 就再也回不去了）。
        const pendingID = parseScopeID(draftOf(row).scopeID);
        return (
          <Select
            value={row.scope}
            data-testid={"target-scope-" + row.id}
            onChange={(e) => void commitScope(row, e.target.value as RouterScope)}
            title={pendingID === null ? t("serviceModels.scopeIdRequired") : undefined}
          >
            {SCOPES.map((scope) => (
              <option key={scope} value={scope} disabled={scope !== "global" && pendingID === null}>
                {t(SCOPE_LABEL[scope])}
              </option>
            ))}
          </Select>
        );
      },
    },
    {
      key: "scope_id",
      header: t("scope.id"),
      render: (row) => (
        <Input
          type="number"
          min={1}
          value={draftOf(row).scopeID}
          data-testid={"target-scope-id-" + row.id}
          onChange={(e) => setDraft(row, { scopeID: e.target.value })}
          // 只在编辑结束时写库：逐键 PUT 会把 "12" 拆成 1 和 12 两次写入。
          onBlur={() => void commitScopeID(row)}
          onKeyDown={(e) => {
            if (e.key === "Enter") void commitScopeID(row);
          }}
        />
      ),
    },
    {
      key: "priority",
      header: t("scope.priority"),
      render: (row) => (
        <Input
          type="number"
          value={draftOf(row).priority}
          data-testid={"target-priority-" + row.id}
          onChange={(e) => setDraft(row, { priority: e.target.value })}
          onBlur={() => void commitPriority(row)}
          onKeyDown={(e) => {
            if (e.key === "Enter") void commitPriority(row);
          }}
        />
      ),
    },
    {
      key: "enabled",
      header: t("serviceModels.enabled"),
      render: (row) => (
        <input
          type="checkbox"
          checked={row.enabled}
          data-testid={"target-enabled-" + row.id}
          onChange={(e) => void patch(row, { enabled: e.target.checked })}
        />
      ),
    },
    {
      key: "actions",
      header: "",
      className: "text-right",
      render: (row) => (
        <Button variant="ghost" className="text-red-600" onClick={() => void remove(row)}>
          {t("common.delete")}
        </Button>
      ),
    },
  ];

  return (
    <Drawer
      open
      title={t("serviceModels.routingTitle", { name: model.name })}
      onClose={onClose}
      footer={
        <div className="flex justify-end gap-2">
          <Button variant="secondary" onClick={onClose} disabled={saving}>
            {t("common.close")}
          </Button>
          <Button
            onClick={() => void saveStrategy()}
            disabled={saving || !canSaveStrategy}
            data-testid="service-model-save"
          >
            {t("common.save")}
          </Button>
        </div>
      }
    >
      <div className="space-y-4">
        {strategyError ? (
          <div className="rounded bg-red-50 px-3 py-2 text-sm text-red-700">{strategyError}</div>
        ) : null}
        <RequiredStrategyHint strategy={activeStrategy} missing={missingRequired} />

        <StrategyEditor
          strategies={strategies}
          strategyName={strategyName}
          config={config}
          onStrategyChange={switchStrategy}
          onConfigChange={setConfig}
        />

        <div className="border-t border-line pt-4">
          <p className="text-xs text-slate-500">{t("serviceModels.routingHint")}</p>

          {targets.isError ? (
            <QueryError error={targets.error} onRetry={() => void targets.refetch()} />
          ) : targets.isLoading ? (
            <Spinner label={t("common.loading")} />
          ) : (
            <Table
              columns={columns}
              rows={targets.data?.targets ?? []}
              rowKey={(row) => row.id}
              empty={<EmptyState title={t("serviceModels.targetsEmpty")} />}
            />
          )}
        </div>

        <div className="space-y-2 rounded-lg border border-line p-3">
          <div className="text-sm font-medium text-slate-700">{t("serviceModels.addTarget")}</div>
          <Field label={t("serviceModels.target")}>
            <Select
              value={adding.provider_model_id}
              data-testid="new-target-provider"
              onChange={(e) => setAdding({ ...adding, provider_model_id: Number(e.target.value) })}
            >
              <option value={0}>{t("common.select")}</option>
              {(providers.data?.models ?? []).map((m) => {
                const cred = providerCredentialName.get(m.id) ?? "";
                return (
                  <option key={m.id} value={m.id}>
                    {(m.model_name || m.model_id) + (cred ? " · " + cred : "") + " (#" + m.id + ")"}
                  </option>
                );
              })}
            </Select>
          </Field>
          <div className="grid grid-cols-2 gap-2">
            <Field label={t("scope.label")}>
              <Select
                value={adding.scope}
                data-testid="new-target-scope"
                onChange={(e) => setAdding({ ...adding, scope: e.target.value as RouterScope })}
              >
                {SCOPES.map((scope) => (
                  <option key={scope} value={scope}>
                    {t(SCOPE_LABEL[scope])}
                  </option>
                ))}
              </Select>
            </Field>
            <Field label={t("scope.id")}>
              <Input
                type="number"
                min={1}
                value={adding.scope_id}
                disabled={adding.scope === "global"}
                data-testid="new-target-scope-id"
                onChange={(e) => setAdding({ ...adding, scope_id: e.target.value })}
              />
            </Field>
          </div>
          <Field label={t("scope.priority")} hint={t("scope.priorityHint")}>
            <Input
              type="number"
              value={adding.priority}
              data-testid="new-target-priority"
              onChange={(e) => setAdding({ ...adding, priority: e.target.value })}
            />
          </Field>
          {error ? <ErrorText>{error}</ErrorText> : null}
          <Button onClick={() => void add()} disabled={busy} data-testid="new-target-add">
            {t("serviceModels.addTarget")}
          </Button>
        </div>
      </div>
    </Drawer>
  );
}

/**
 * PreviewDrawer 用一段消息预览这个下游名会把请求路由到哪个上游。
 *
 * 运行后渲染三层 DOM 图（纯 DOM/CSS，不引图表库）：上游候选 → 路由策略 → 下游模型。
 * 上游候选全部平等展示（负载均衡语义，不标「选中」）；结果信息条给出实际命中的边。
 */
function PreviewDrawer({
  model,
  strategies,
  onClose,
}: {
  model: ServiceModel | null;
  strategies: RouterStrategy[];
  onClose: () => void;
}) {
  const { t } = useI18n();
  const catalog = useUpstreamCatalog();
  // 候选边只在抽屉打开时拉取：页面上的隐藏实例不该在列表页就发这个请求。
  const targets = useQuery({
    queryKey: ["service-model-targets", model?.id ?? 0],
    queryFn: () =>
      api<{ targets: ServiceModelTarget[] }>("/admin/service-models/" + (model?.id ?? 0) + "/targets"),
    enabled: model !== null,
  });
  const [keyID, setKeyID] = useState(0);
  const [message, setMessage] = useState("");
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<ServiceModelPreview | null>(null);
  const [error, setError] = useState<string | null>(null);

  const open = model !== null;
  const [openedFor, setOpenedFor] = useState<ID | null>(null);
  if (open && openedFor !== model.id) {
    setOpenedFor(model.id);
    setResult(null);
    setError(null);
  }

  const payload = useMemo(
    () => JSON.stringify({ api_key_id: Number(keyID), request: { messages: [{ role: "user", content: message }] } }),
    [keyID, message],
  );

  async function run() {
    if (!model) return;
    setBusy(true);
    setError(null);
    setResult(null);
    try {
      setResult(
        await api<ServiceModelPreview>("/admin/service-models/" + model.id + "/preview", {
          method: "POST",
          body: payload,
        }),
      );
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Drawer
      open={open}
      title={t("serviceModels.previewTitle")}
      onClose={onClose}
      footer={
        <div className="flex justify-end gap-2">
          <Button variant="secondary" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button onClick={() => void run()} disabled={busy || !model}>
            {t("serviceModels.previewRun")}
          </Button>
        </div>
      }
    >
      <div className="space-y-4">
        <p className="text-xs text-slate-500">{t("serviceModels.previewHint")}</p>
        <Field label={t("serviceModels.previewKey")}>
          <Input
            type="number"
            min={1}
            value={keyID}
            data-testid="preview-key"
            onChange={(e) => setKeyID(Number(e.target.value))}
          />
        </Field>
        <Field label={t("serviceModels.previewMessage")}>
          <Input value={message} onChange={(e) => setMessage(e.target.value)} data-testid="preview-message" />
        </Field>

        {error ? <div className="rounded bg-red-50 px-3 py-2 text-sm text-red-700">{error}</div> : null}
        {busy ? <Spinner label={t("common.loading")} /> : null}

        {result ? (
          <div className="rounded-lg border border-line bg-surface-muted p-3 text-sm" data-testid="service-model-preview-result">
            <div className="text-slate-500">{t("serviceModels.previewResult")}</div>
            <div className="mt-1 font-medium text-slate-800">{result.model_name || result.model_id}</div>
            {/* 结果信息条：策略名 + 命中原因 + 命中的上游行 ID（e2e 断言依赖这些文本）。 */}
            <div className="mt-2 flex flex-wrap gap-2 text-xs">
              <span className="rounded bg-slate-200 px-2 py-0.5">{strategyTitle(t, result.strategy)}</span>
              <span className="rounded bg-slate-200 px-2 py-0.5">{result.cause}</span>
              <span className="rounded bg-slate-200 px-2 py-0.5">#{result.provider_model_id}</span>
              {result.model_id ? <Badge>{result.model_id}</Badge> : null}
            </div>

            {model ? (
              <PreviewDiagram
                model={model}
                result={result}
                strategies={strategies}
                targets={targets.data?.targets ?? []}
                targetsLoading={targets.isLoading}
                targetsError={targets.isError}
                catalog={catalog}
              />
            ) : null}
          </div>
        ) : null}
      </div>
    </Drawer>
  );
}

/**
 * PreviewDiagram 是预览结果的三层路由图：上游候选 → 路由策略 → 下游模型。
 *
 * 上游层只读 GET /targets 的候选边并按上游去重：若边指向的是 down 行（下游模型），
 * 展示它的展示名；其余按上游模型展示「模型名 · 凭据 · #id」。所有卡片一视同仁，
 * 不标「选中」——策略决定的是分布而非单点，画成选中会误导用户。
 */
function PreviewDiagram({
  model,
  result,
  strategies,
  targets,
  targetsLoading,
  targetsError,
  catalog,
}: {
  model: ServiceModel;
  result: ServiceModelPreview;
  strategies: RouterStrategy[];
  targets: ServiceModelTarget[];
  targetsLoading: boolean;
  targetsError: boolean;
  catalog: ReturnType<typeof useUpstreamCatalog>;
}) {
  const { t } = useI18n();
  // 策略层以 result.strategy 为准：预览结果才是这次请求真实命中的策略。
  // 仅当保存的策略与结果一致时才展示保存的参数；否则该策略的参数不适用（不拿别的策略的参数混进来）。
  const strategy = strategies.find((s) => s.name === result.strategy);
  const args =
    result.strategy === model.routing_strategy ? parseConfig(model.routing_strategy_args) : {};

  // 候选上游按 provider_model_id 去重，保留第一条边的顺序（与路由优先级一致）。
  // 边里的 upstream_id 可能是 up（上游模型）或 down（下游模型）行：down 行只展示其展示名。
  const seen = new Set<number>();
  const candidates = targets
    .filter((edge) => {
      if (seen.has(edge.provider_model_id)) return false;
      seen.add(edge.provider_model_id);
      return true;
    })
    .map((edge) => {
      const upstream = catalog.models.find((m) => m.id === edge.provider_model_id);
      return {
        id: edge.provider_model_id,
        name: upstream ? upstream.model_name || upstream.model_id : "#" + edge.provider_model_id,
        credential: upstream ? catalog.credentialLabel.get(edge.provider_model_id) ?? "" : "",
      };
    });

  // 策略参数逐项展示：字段标题走 strategyFieldTitle（按策略名/字段 key 本地化），
  // 未在策略 schema 里的未知字段原样展示 key 与值。
  const fieldEntries = Object.entries(args).map(([key, value]) => {
    const field = strategy?.fields.find((f) => f.key === key);
    return {
      key,
      label: field ? strategyFieldTitle(t, result.strategy, field) : key,
      value: typeof value === "object" && value !== null ? JSON.stringify(value) : String(value),
    };
  });

  return (
    <div className="mt-3 space-y-2" data-testid="service-model-preview-diagram">
      {/* 上游候选层：候选边里出现的每个上游一张卡，全部平等。
          候选边异步加载：加载中/失败/为空都要有明确占位，不能留一块空白。 */}
      <div>
        <div className="mb-1 text-xs font-medium uppercase tracking-wide text-slate-500">
          {t("serviceModels.preview.upstream")}
        </div>
        {targetsLoading ? (
          <p className="text-xs text-slate-500" data-testid="preview-upstream-loading">
            {t("serviceModels.preview.upstreamLoading")}
          </p>
        ) : targetsError ? (
          <p className="text-xs text-red-600" data-testid="preview-upstream-error">
            {t("serviceModels.preview.upstreamError")}
          </p>
        ) : candidates.length === 0 ? (
          <p className="text-xs text-slate-500" data-testid="preview-upstream-empty">
            {t("serviceModels.preview.upstreamEmpty")}
          </p>
        ) : (
          <div className="flex flex-wrap gap-2">
            {candidates.map((upstream) => (
              <div
                key={upstream.id}
                className="rounded-lg border border-line bg-surface px-3 py-2 text-sm"
                data-testid={"preview-upstream-" + upstream.id}
              >
                <div className="font-medium text-slate-800">{upstream.name}</div>
                <div className="text-xs text-slate-500">
                  {upstream.credential ? upstream.credential + " · " : ""}#{upstream.id}
                </div>
              </div>
            ))}
          </div>
        )}
      </div>

      {/* 中间层：路由策略名 + 参数。 */}
      <div data-testid="preview-strategy" className="rounded-lg border border-line bg-surface px-3 py-2 text-sm">
        <div className="text-xs font-medium uppercase tracking-wide text-slate-500">
          {t("serviceModels.preview.strategy")}
        </div>
        <div className="mt-1 font-medium text-slate-800">
          {strategyTitle(t, result.strategy, strategy?.title)}
        </div>
        {fieldEntries.length === 0 ? (
          <div className="text-xs text-slate-500">{t("serviceModels.preview.noParams")}</div>
        ) : (
          <div className="mt-1 space-y-0.5 text-xs text-slate-600">
            {fieldEntries.map((entry) => (
              <div key={entry.key} className="flex items-baseline gap-2">
                <span className="text-slate-500">{entry.label}</span>
                <span className="font-mono text-slate-700">{entry.value}</span>
              </div>
            ))}
          </div>
        )}
      </div>

      {/* 下层：下游模型 + 对外能力摘要。 */}
      <div data-testid="preview-downstream" className="rounded-lg border border-line bg-surface px-3 py-2 text-sm">
        <div className="text-xs font-medium uppercase tracking-wide text-slate-500">
          {t("serviceModels.preview.downstream")}
        </div>
        <div className="font-medium text-slate-800">{model.display_name || model.name}</div>
        <div className="font-mono text-xs text-slate-500">{model.name}</div>
        <div className="mt-1 text-xs text-slate-600">
          {t("provider.capabilitiesSummary", {
            context: model.context_window > 0 ? model.context_window : "—",
            output: model.max_output_tokens > 0 ? model.max_output_tokens : "—",
            efforts: model.effort_levels.join(",") || "—",
          })}
        </div>
      </div>
    </div>
  );
}
