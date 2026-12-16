import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";

import type {
  PriceBase,
  PriceCorrectionInput,
  PriceCorrectionResp,
  PriceInput,
  PriceRate,
  ProviderModel,
  ProviderModelPrice,
} from "@/api/types";
import { ConfirmDialog, Drawer } from "@/components/ui/Overlay";
import { QueryError } from "@/components/ui/QueryError";
import { useToast } from "@/components/ui/Toast";
import { Badge, Button, EmptyState, ErrorText, Field, Input, Select, Spinner } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";
import type { MessageKey } from "@/i18n/en";
import { api } from "@/lib/api";
import { formatDateTime, toLocalInput } from "@/lib/format";
import { inputToNanos, nanosToInput } from "@/lib/nanos";

import { PeakHoursEditor, parsePeakHours } from "./PeakHoursEditor";

const BASE_FIELDS = ["input_nanos", "output_nanos", "cache_read_nanos", "cache_write_nanos"] as const;
type BaseField = (typeof BASE_FIELDS)[number];
type Component = "input" | "output" | "cache_read" | "cache_write";
type Period = "" | "peak" | "offpeak";

const COMPONENTS: readonly Component[] = ["input", "output", "cache_read", "cache_write"];
const PERIODS: readonly Period[] = ["", "peak", "offpeak"];

interface RateDraft {
  component: Component;
  period: Period;
  context_min_tokens: string; // 十进制整数文本
  amount: string; // 币种单位文本，提交转 amount_nanos 字符串
}

export interface FormDraft {
  base: Record<BaseField, string>;
  rates: RateDraft[];
}

// CURRENCY_OPTIONS 是计价币种下拉的常见选项；下拉只是便利，服务端只校验三位大写。
const CURRENCY_OPTIONS = ["CNY", "USD", "HKD", "EUR", "GBP", "JPY", "SGD", "AUD", "CAD", "KRW"];

/** CURRENCY_CUSTOM 是币种下拉里「手输」的哨兵值，不是合法币种。 */
const CURRENCY_CUSTOM = "__custom";

// 服务端 context_min_tokens 是 int64，但浏览器 JSON number 只能精确表示到 2^53-1。
const MAX_INT64 = 9_223_372_036_854_775_807n;
const MAX_SAFE_INTEGER = BigInt(Number.MAX_SAFE_INTEGER);

export function draftFrom(price: ProviderModelPrice | null): FormDraft {
  if (!price) {
    return {
      base: { input_nanos: "0", output_nanos: "0", cache_read_nanos: "0", cache_write_nanos: "0" },
      rates: [],
    };
  }
  return {
    base: {
      input_nanos: nanosToInput(price.base.input_nanos),
      output_nanos: nanosToInput(price.base.output_nanos),
      cache_read_nanos: nanosToInput(price.base.cache_read_nanos),
      cache_write_nanos: nanosToInput(price.base.cache_write_nanos),
    },
    rates: (price.rates ?? []).map((rate) => ({
      component: rate.component,
      period: rate.period,
      context_min_tokens: String(rate.context_min_tokens),
      amount: nanosToInput(rate.amount_nanos),
    })),
  };
}

export function buildBase(
  draft: FormDraft,
  t: (key: MessageKey, vars?: Record<string, string | number>) => string,
): PriceBase | string {
  const base: PriceBase = { input_nanos: "", output_nanos: "", cache_read_nanos: "", cache_write_nanos: "" };
  for (const field of BASE_FIELDS) {
    const nanos = inputToNanos(draft.base[field]);
    if (nanos === null) return t("price.invalidAmount", { field: t(BASE_FIELD_LABELS[field]) });
    base[field] = nanos;
  }
  return base;
}

export function buildRates(
  draft: FormDraft,
  t: (key: MessageKey, vars?: Record<string, string | number>) => string,
): PriceRate[] | string {
  const rates: PriceRate[] = [];
  const seen = new Set<string>();
  for (const row of draft.rates) {
    const ctx = row.context_min_tokens.trim();
    if (!/^\d+$/.test(ctx)) return t("price.invalidContext");
    const ctxValue = BigInt(ctx);
    if (ctxValue > MAX_INT64 || ctxValue > MAX_SAFE_INTEGER) return t("price.invalidContext");
    const amount = inputToNanos(row.amount);
    if (amount === null) return t("price.invalidAmount", { field: t("price.amount") });
    // 用 BigInt 规范化后再做去重键，避免 "01" 与 "1" 被当成不同档位。
    const canonicalCtx = ctxValue.toString();
    const key = row.component + "|" + row.period + "|" + canonicalCtx;
    if (seen.has(key)) return t("price.duplicateRate");
    seen.add(key);
    rates.push({
      component: row.component,
      period: row.period,
      context_min_tokens: Number(ctxValue),
      amount_nanos: amount,
    });
  }
  return rates;
}

/** timestampOf 把 datetime-local 文本解析成毫秒；空文本或非法值返回 NaN。 */
function timestampOf(local: string): number {
  return local ? new Date(local).getTime() : Number.NaN;
}

type PendingSubmit =
  | { mode: "append"; body: PriceInput }
  | { mode: "correct"; priceID: number; body: PriceCorrectionInput };

const BASE_FIELD_LABELS: Record<BaseField, MessageKey> = {
  input_nanos: "price.input",
  output_nanos: "price.output",
  cache_read_nanos: "price.cacheRead",
  cache_write_nanos: "price.cacheWrite",
};

const COMPONENT_LABELS: Record<Component, MessageKey> = {
  input: "price.component.input",
  output: "price.component.output",
  cache_read: "price.component.cache_read",
  cache_write: "price.component.cache_write",
};

const PERIOD_LABELS: Record<Period, MessageKey> = {
  "": "price.period.none",
  peak: "price.period.peak",
  offpeak: "price.period.offpeak",
};

/**
 * PriceEditor 是一个模型的价目快照抽屉：上方按生效时刻倒序列出版本，
 * 下方新增快照（调价，不回溯）或修正已有快照并重算历史（纠错）。
 * 单价以币种单位录入（如 1.5 元/百万 token），提交前换算为纳元十进制字符串；回显时反向换算。
 */
export function PriceEditor({ model, onClose }: { model: ProviderModel; onClose: () => void }) {
  const { t } = useI18n();
  const toast = useToast();
  const client = useQueryClient();
  const query = useQuery({
    queryKey: ["model-prices", model.id],
    queryFn: () => api<{ prices: ProviderModelPrice[] }>("/admin/provider-models/" + model.id + "/prices"),
  });

  const prices = query.data?.prices ?? [];
  const latest = prices[0] ?? null;
  const [draft, setDraft] = useState<FormDraft>(() => draftFrom(null));
  const [currency, setCurrency] = useState(model.currency);
  // 已有币种不在常见选项里时，下拉切到「手输」并保留原值。
  const [customCurrency, setCustomCurrency] = useState(
    model.currency !== "" && !CURRENCY_OPTIONS.includes(model.currency),
  );
  // 两个开关是上游模型级配置（provider_models 列），随本抽屉的「保存设置」提交，不随价目快照变化。
  const [peakPricing, setPeakPricing] = useState(model.enable_peak_pricing);
  const [upstreamCost, setUpstreamCost] = useState(model.use_upstream_cost);
  const [savingSettings, setSavingSettings] = useState(false);
  const [settingsError, setSettingsError] = useState("");
  const [effectiveAt, setEffectiveAt] = useState(() => toLocalInput(new Date()));
  const [peakHours, setPeakHours] = useState("{}");
  const [editingPrice, setEditingPrice] = useState<ProviderModelPrice | null>(null);
  const [pending, setPending] = useState<PendingSubmit | null>(null);
  const [confirmStep, setConfirmStep] = useState<"cache" | "correct" | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [deleting, setDeleting] = useState<ProviderModelPrice | null>(null);

  // 用最新版本预填表单，管理员改一个数就能生成新快照；只在首次取到数据后一次性回填。
  const [hydrated, setHydrated] = useState(false);
  if (!hydrated && query.isSuccess) {
    if (latest) {
      setDraft(draftFrom(latest));
      setPeakHours(latest.peak_hours || "{}");
      if (!model.currency) setCurrency(latest.currency);
    }
    setHydrated(true);
  }

  const peakEnabled = peakPricing;
  // 纠错模式下始终展示峰谷编辑器（即使模型关闭峰谷定价），避免把原快照的 peak_hours 静默抹掉。
  const peakEditorVisible = peakEnabled || editingPrice !== null;
  const activeCurrency = editingPrice ? editingPrice.currency : currency.trim().toUpperCase() || "—";
  const now = Date.now();
  let activePrice: ProviderModelPrice | null = null;
  let activePriceTime = Number.NEGATIVE_INFINITY;
  for (const price of prices) {
    const at = Date.parse(price.effective_at);
    if (!Number.isNaN(at) && at <= now && at > activePriceTime) {
      activePriceTime = at;
      activePrice = price;
    }
  }

  // saveSettings 把币种与两个开关一起写回模型：币种决定价目单位，必须在追加价目之前落地。
  async function saveSettings() {
    setSettingsError("");
    const code = currency.trim().toUpperCase();
    setSavingSettings(true);
    try {
      await api("/admin/provider-model-groups/" + model.id, {
        method: "PUT",
        body: JSON.stringify({
          currency: code,
          enable_peak_pricing: peakPricing,
          use_upstream_cost: upstreamCost,
        }),
      });
      await client.invalidateQueries({ queryKey: ["provider-models"] });
      await client.invalidateQueries({ queryKey: ["model-prices", model.id] });
      toast(t("common.saved"), "success");
    } catch (err) {
      setSettingsError(err instanceof Error ? err.message : String(err));
    } finally {
      setSavingSettings(false);
    }
  }

  function addRate() {
    setDraft((prev) => ({
      ...prev,
      rates: [...prev.rates, { component: "input", period: "", context_min_tokens: "0", amount: "0" }],
    }));
  }

  function updateRate(index: number, patch: Partial<RateDraft>) {
    setDraft((prev) => ({
      ...prev,
      rates: prev.rates.map((row, i) => (i === index ? { ...row, ...patch } : row)),
    }));
  }

  function removeRate(index: number) {
    setDraft((prev) => ({ ...prev, rates: prev.rates.filter((_, i) => i !== index) }));
  }

  function startCorrect(price: ProviderModelPrice) {
    setError("");
    setPending(null);
    setConfirmStep(null);
    setEditingPrice(price);
    setDraft(draftFrom(price));
    setPeakHours(price.peak_hours || "{}");
  }

  function cancelCorrect() {
    setError("");
    setPending(null);
    setConfirmStep(null);
    setEditingPrice(null);
    setDraft(draftFrom(latest));
    setPeakHours(latest?.peak_hours || "{}");
  }

  function submit() {
    setError("");
    const base = buildBase(draft, t);
    if (typeof base === "string") {
      setError(base);
      return;
    }
    const rates = buildRates(draft, t);
    if (typeof rates === "string") {
      setError(rates);
      return;
    }
    const schedule = parsePeakHours(peakHours);
    if (peakEditorVisible && schedule.windows.length > 0 && schedule.timezone === "") {
      setError(t("peak.timezoneRequired"));
      return;
    }
    const snapshotPeakHours = peakEditorVisible ? peakHours : "{}";

    let payload: PendingSubmit;
    if (editingPrice) {
      payload = {
        mode: "correct",
        priceID: editingPrice.id,
        body: { peak_hours: snapshotPeakHours, base, rates },
      };
    } else {
      const currencyCode = currency.trim().toUpperCase();
      if (currencyCode === "") {
        setError(t("price.currencyRequired"));
        return;
      }
      const when = timestampOf(effectiveAt);
      if (Number.isNaN(when)) {
        setError(t("price.effectiveRequired"));
        return;
      }
      if (latest && when === timestampOf(toLocalInput(new Date(latest.effective_at)))) {
        // 服务端对同一模型同一 effective_at 返回 409；这里先拦下来，省一次往返。
        setError(t("price.duplicateEffective"));
        return;
      }
      payload = {
        mode: "append",
        body: {
          currency: currencyCode,
          effective_at: new Date(when).toISOString(),
          peak_hours: snapshotPeakHours,
          base,
          rates,
        },
      };
    }

    // 缓存写入价为 0 表示免费，不再回退输入价；输入价大于 0 时要求二次确认。
    const cacheWriteFree = BigInt(base.cache_write_nanos) === 0n && BigInt(base.input_nanos) > 0n;
    if (payload.mode === "correct") {
      // 纠错始终需要确认；缓存写入免费提示合并进同一个确认框的说明里。
      setPending(payload);
      setConfirmStep("correct");
      return;
    }
    if (cacheWriteFree) {
      setPending(payload);
      setConfirmStep("cache");
      return;
    }
    void execute(payload);
  }

  function confirmPending() {
    const payload = pending;
    if (!payload) {
      setConfirmStep(null);
      return;
    }
    setConfirmStep(null);
    setPending(null);
    void execute(payload);
  }

  function cancelConfirm() {
    setConfirmStep(null);
    setPending(null);
  }

  async function execute(payload: PendingSubmit) {
    setBusy(true);
    try {
      if (payload.mode === "append") {
        await api("/admin/provider-model-groups/" + model.id + "/prices", {
          method: "POST",
          body: JSON.stringify(payload.body),
        });
        await client.invalidateQueries({ queryKey: ["model-prices", model.id] });
        await client.invalidateQueries({ queryKey: ["provider-models"] });
        toast(t("common.saved"), "success");
      } else {
        const resp = await api<PriceCorrectionResp>(
          "/admin/provider-model-groups/" + model.id + "/prices/" + payload.priceID + "/correct",
          {
            method: "POST",
            body: JSON.stringify(payload.body),
          },
        );
        await client.invalidateQueries({ queryKey: ["model-prices", model.id] });
        await client.invalidateQueries({ queryKey: ["provider-models"] });
        if (editingPrice) {
          const corrected = {
            ...editingPrice,
            peak_hours: payload.body.peak_hours,
            base: payload.body.base,
            rates: payload.body.rates,
          };
          setDraft(draftFrom(corrected));
          setPeakHours(corrected.peak_hours || "{}");
        }
        setEditingPrice(null);
        setHydrated(true);
        toast(
          t("price.correctDone", {
            affected: resp?.affected_usage_count ?? 0,
            skipped: resp?.skipped_upstream_count ?? 0,
          }),
          "success",
        );
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  async function remove(price: ProviderModelPrice) {
    if (price.usage_count > 0) return;
    setBusy(true);
    try {
      await api("/admin/provider-model-groups/" + model.id + "/prices/" + price.id, { method: "DELETE" });
      await client.invalidateQueries({ queryKey: ["model-prices", model.id] });
      await client.invalidateQueries({ queryKey: ["provider-models"] });
      if (editingPrice?.id === price.id) {
        const remaining = prices.find((p) => p.id !== price.id) ?? null;
        setEditingPrice(null);
        setDraft(draftFrom(remaining));
        setPeakHours(remaining?.peak_hours || "{}");
        setPending(null);
        setConfirmStep(null);
      }
      toast(t("common.saved"), "success");
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
      setDeleting(null);
    }
  }

  return (
    <Drawer
      open
      title={t("price.title", { model: model.model_name })}
      onClose={onClose}
      footer={<Button variant="secondary" onClick={onClose}>{t("common.close")}</Button>}
    >
      {query.isError ? (
        <QueryError error={query.error} onRetry={() => void query.refetch()} />
      ) : query.isLoading ? (
        <Spinner label={t("common.loading")} />
      ) : (
        <div className="space-y-4">
          <section className="space-y-3 rounded-lg border border-slate-200 bg-slate-50/60 p-3">
            <div className="text-sm font-medium text-slate-700">{t("price.settings")}</div>
            <Field label={t("price.currency")} hint={t("price.currencyHint")}>
              <Select
                value={customCurrency ? CURRENCY_CUSTOM : currency}
                onChange={(e) => {
                  if (e.target.value === CURRENCY_CUSTOM) {
                    setCustomCurrency(true);
                    return;
                  }
                  setCustomCurrency(false);
                  setCurrency(e.target.value);
                }}
                data-testid="price-currency-select"
              >
                <option value="">{t("price.currency.none")}</option>
                {CURRENCY_OPTIONS.map((code) => (
                  <option key={code} value={code}>
                    {code}
                  </option>
                ))}
                <option value={CURRENCY_CUSTOM}>{t("price.currency.custom")}</option>
              </Select>
            </Field>
            {customCurrency ? (
              <Field label={t("price.currencyCode")}>
                <Input
                  value={currency}
                  onChange={(e) => setCurrency(e.target.value)}
                  placeholder="CNY"
                  maxLength={3}
                  data-testid="price-currency-input"
                />
              </Field>
            ) : null}
            <label className="flex items-center gap-2 text-sm">
              <input
                type="checkbox"
                checked={peakPricing}
                onChange={(e) => setPeakPricing(e.target.checked)}
                data-testid="price-peak-pricing"
              />
              {t("price.enablePeakPricing")}
            </label>
            <p className="text-xs text-slate-500">{t("price.enablePeakPricingHint")}</p>
            {peakEnabled ? null : (
              <p className="text-xs text-amber-600" data-testid="price-peak-disabled-hint">
                {t("price.peakDisabledRatesHint")}
              </p>
            )}
            <label className="flex items-center gap-2 text-sm">
              <input
                type="checkbox"
                checked={upstreamCost}
                onChange={(e) => setUpstreamCost(e.target.checked)}
                data-testid="price-upstream-cost"
              />
              {t("price.useUpstreamCost")}
            </label>
            <p className="text-xs text-slate-500">{t("price.useUpstreamCostHint")}</p>
            <p className="text-xs text-slate-500">{t("price.settingsHint")}</p>
            {settingsError ? <ErrorText>{settingsError}</ErrorText> : null}
            <Button variant="secondary" onClick={() => void saveSettings()} disabled={savingSettings}>
              {t("price.saveSettings")}
            </Button>
          </section>

          <section>
            <div className="mb-2 text-sm font-medium text-slate-700">{t("price.versions")}</div>
            {prices.length === 0 ? (
              <EmptyState title={t("price.empty")} description={t("price.emptyHint")} />
            ) : (
              <div className="space-y-2" data-testid="price-versions">
                {prices.map((price) => {
                  const blocked = price.usage_count > 0;
                  const blockedID = "price-delete-blocked-" + price.id;
                  return (
                    <div
                      key={price.id}
                      className="rounded-lg border border-slate-200 p-3 text-sm"
                      data-testid="price-version"
                      data-price-id={price.id}
                    >
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <div className="flex items-center gap-2">
                          {activePrice?.id === price.id ? (
                            <Badge tone="green">{t("price.current")}</Badge>
                          ) : null}
                          <span className="font-medium">{formatDateTime(price.effective_at)}</span>
                          <Badge>{price.currency}</Badge>
                        </div>
                        <div className="flex items-center gap-1">
                          <Button
                            variant="ghost"
                            onClick={() => startCorrect(price)}
                            disabled={busy}
                            data-testid={"price-row-correct-" + price.id}
                          >
                            {t("price.correct")}
                          </Button>
                          <Button
                            variant="ghost"
                            className="text-red-600"
                            onClick={() => setDeleting(price)}
                            disabled={busy || blocked || editingPrice !== null}
                            title={blocked ? t("price.deleteBlocked") : undefined}
                            aria-describedby={blocked ? blockedID : undefined}
                            data-testid={"price-row-delete-" + price.id}
                          >
                            {t("common.delete")}
                          </Button>
                          {blocked ? (
                            <span id={blockedID} className="sr-only">
                              {t("price.deleteBlocked")}
                            </span>
                          ) : null}
                        </div>
                      </div>
                      <div className="mt-2 grid gap-1">
                        <BaseSummary price={price} />
                        <RatesSummary price={price} />
                      </div>
                    </div>
                  );
                })}
              </div>
            )}
          </section>

          <section className="space-y-3 rounded-lg border border-slate-200 p-3">
            <div className="flex items-center justify-between gap-2">
              <div className="text-sm font-medium text-slate-700">
                {editingPrice ? t("price.correctTitle") : t("price.appendTitle")}
              </div>
              {editingPrice ? (
                <Button variant="ghost" onClick={cancelCorrect} disabled={busy}>
                  {t("common.cancel")}
                </Button>
              ) : null}
            </div>
            {editingPrice ? null : <p className="text-xs text-slate-500">{t("price.appendHint")}</p>}

            {editingPrice ? (
              <div className="grid grid-cols-2 gap-2">
                <Field label={t("price.effectiveAt")}>
                  <Input
                    value={formatDateTime(editingPrice.effective_at)}
                    readOnly
                    data-testid="price-effective-at"
                  />
                </Field>
                <Field label={t("price.currency")}>
                  <Input value={editingPrice.currency} readOnly data-testid="price-currency-readonly" />
                </Field>
              </div>
            ) : (
              <>
                <div className="flex items-center gap-2 text-xs text-slate-600" data-testid="price-currency-unit">
                  <Badge>{currency.trim().toUpperCase() || "—"}</Badge>
                  <span>{t("price.currencyFromSettings")}</span>
                </div>
                <Field label={t("price.effectiveAt")}>
                  <Input
                    type="datetime-local"
                    value={effectiveAt}
                    onChange={(e) => setEffectiveAt(e.target.value)}
                    data-testid="price-effective-at"
                  />
                </Field>
              </>
            )}

            <div className="rounded-lg border border-slate-200 p-3">
              <div className="mb-2 text-xs font-medium text-slate-500">{t("price.base")}</div>
              <div className="grid grid-cols-2 gap-2">
                {BASE_FIELDS.map((field) => (
                  <Field key={field} label={t(BASE_FIELD_LABELS[field])}>
                    <Input
                      type="text"
                      inputMode="decimal"
                      value={draft.base[field]}
                      onChange={(e) =>
                        setDraft((prev) => ({ ...prev, base: { ...prev.base, [field]: e.target.value } }))
                      }
                      data-testid={"price-base-" + field}
                    />
                  </Field>
                ))}
              </div>
              <p className="mt-1 text-xs text-slate-500">{t("price.amountHint", { currency: activeCurrency })}</p>
            </div>

            <div className="rounded-lg border border-slate-200 p-3">
              <div className="mb-2 flex items-center justify-between gap-2">
                <div className="text-xs font-medium text-slate-500">{t("price.rates")}</div>
                <Button variant="secondary" onClick={addRate} data-testid="price-rate-add">
                  {t("price.rateAdd")}
                </Button>
              </div>
              {draft.rates.length === 0 ? (
                <p className="text-xs text-slate-500" data-testid="price-rate-empty">
                  {t("price.rateEmpty")}
                </p>
              ) : (
                <div className="space-y-2">
                  {draft.rates.map((row, index) => (
                    <div
                      key={index}
                      className="space-y-2 rounded-md border border-slate-100 p-2"
                      data-testid={"price-rate-" + index}
                    >
                      <div className="grid grid-cols-2 gap-2">
                        <Field label={t("price.component")}>
                          <Select
                            value={row.component}
                            onChange={(e) => updateRate(index, { component: e.target.value as Component })}
                            data-testid={"price-rate-" + index + "-component"}
                          >
                            {COMPONENTS.map((component) => (
                              <option key={component} value={component}>
                                {t(COMPONENT_LABELS[component])}
                              </option>
                            ))}
                          </Select>
                        </Field>
                        <Field label={t("price.period")}>
                          <Select
                            value={row.period}
                            onChange={(e) => updateRate(index, { period: e.target.value as Period })}
                            data-testid={"price-rate-" + index + "-period"}
                          >
                            {PERIODS.map((period) => (
                              <option key={period} value={period}>
                                {t(PERIOD_LABELS[period])}
                              </option>
                            ))}
                          </Select>
                        </Field>
                      </div>
                      <div className="grid grid-cols-2 gap-2">
                        <Field label={t("price.contextMinTokens")}>
                          <Input
                            type="text"
                            inputMode="numeric"
                            value={row.context_min_tokens}
                            onChange={(e) => updateRate(index, { context_min_tokens: e.target.value })}
                            data-testid={"price-rate-" + index + "-context"}
                          />
                        </Field>
                        <Field label={t("price.amount")}>
                          <Input
                            type="text"
                            inputMode="decimal"
                            value={row.amount}
                            onChange={(e) => updateRate(index, { amount: e.target.value })}
                            data-testid={"price-rate-" + index + "-amount"}
                          />
                        </Field>
                      </div>
                      <Button
                        variant="ghost"
                        className="text-red-600"
                        onClick={() => removeRate(index)}
                        data-testid={"price-rate-" + index + "-remove"}
                      >
                        {t("common.delete")}
                      </Button>
                    </div>
                  ))}
                </div>
              )}
            </div>

            {peakEditorVisible ? (
              <div>
                <div className="mb-1 text-sm font-medium text-slate-700">{t("price.peakHours")}</div>
                <PeakHoursEditor value={peakHours} onChange={setPeakHours} />
              </div>
            ) : null}

            {error ? <ErrorText>{error}</ErrorText> : null}
            {editingPrice ? (
              <Button onClick={() => void submit()} disabled={busy} data-testid="price-submit-correct">
                {t("price.correct")}
              </Button>
            ) : (
              <Button onClick={() => void submit()} disabled={busy} data-testid="price-submit-append">
                {t("price.add")}
              </Button>
            )}
          </section>
        </div>
      )}

      <ConfirmDialog
        open={deleting !== null}
        title={t("common.delete")}
        description={deleting ? formatDateTime(deleting.effective_at) : undefined}
        danger
        busy={busy}
        onCancel={() => setDeleting(null)}
        onConfirm={() => deleting && void remove(deleting)}
      />

      <ConfirmDialog
        open={confirmStep === "cache"}
        title={t("price.cacheWriteFreeWarning")}
        busy={busy}
        onCancel={cancelConfirm}
        onConfirm={confirmPending}
      />

      <ConfirmDialog
        open={confirmStep === "correct"}
        title={t("price.correctTitle")}
        description={
          pending?.mode === "correct" &&
          BigInt(pending.body.base.cache_write_nanos) === 0n &&
          BigInt(pending.body.base.input_nanos) > 0n
            ? t("price.cacheWriteFreeWarning") + " " + t("price.correctConfirm")
            : t("price.correctConfirm")
        }
        danger
        busy={busy}
        onCancel={cancelConfirm}
        onConfirm={confirmPending}
      />
    </Drawer>
  );
}

function BaseSummary({ price }: { price: ProviderModelPrice }) {
  const { t } = useI18n();
  return (
    <div className="flex flex-wrap gap-x-3 gap-y-1 text-xs text-slate-600" data-testid="price-row-base">
      {BASE_FIELDS.map((field) => (
        <span key={field}>
          {t(BASE_FIELD_LABELS[field])} {nanosToInput(price.base[field])}
        </span>
      ))}
    </div>
  );
}

function RatesSummary({ price }: { price: ProviderModelPrice }) {
  const { t } = useI18n();
  if (!price.rates || price.rates.length === 0) {
    return (
      <div className="text-xs text-slate-400" data-testid="price-row-rates">
        —
      </div>
    );
  }
  return (
    <div className="flex flex-wrap gap-x-3 gap-y-1 text-xs text-slate-600" data-testid="price-row-rates">
      {price.rates.map((rate, index) => (
        <span key={rate.id ?? index}>
          {t(COMPONENT_LABELS[rate.component])} · {t(PERIOD_LABELS[rate.period])} · ≥{rate.context_min_tokens}:{" "}
          {nanosToInput(rate.amount_nanos)}
        </span>
      ))}
    </div>
  );
}
