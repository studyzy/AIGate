import type { ProviderModel } from "@/api/types";

export type ProviderGroup = { key: string; models: ProviderModel[] };
export type ModelGroup = { key: string; modelId: string; rows: ProviderModel[]; rep: ProviderModel };

export function groupByProvider(models: ProviderModel[]): ProviderGroup[] {
  const groups = new Map<string, ProviderModel[]>();
  for (const model of models) {
    const key = model.provider;
    groups.set(key, [...(groups.get(key) ?? []), model]);
  }
  return [...groups.entries()].map(([key, list]) => ({ key, models: list })).sort((a, b) => a.key.localeCompare(b.key));
}

export function groupProviderModels(group: ProviderGroup): ModelGroup[] {
  const byModel = new Map<string, ProviderModel[]>();
  for (const model of group.models) {
    byModel.set(model.model_id, [...(byModel.get(model.model_id) ?? []), model]);
  }
  return [...byModel.entries()]
    .map(([modelId, rows]) => {
      const sorted = rows.slice().sort((a, b) => a.id - b.id);
      return { key: group.key + "\u0000" + modelId, modelId, rows: sorted, rep: sorted[0] };
    })
    .sort((a, b) => a.modelId.localeCompare(b.modelId));
}

export function uniqueCredentialIds(rows: ProviderModel[]): number[] {
  return [...new Set(rows.map((r) => r.credential_id))];
}

function stableStringify(value: unknown): string {
  if (value === null || typeof value !== "object") return JSON.stringify(value) ?? "null";
  if (Array.isArray(value)) return "[" + value.map(stableStringify).join(",") + "]";
  const obj = value as Record<string, unknown>;
  const keys = Object.keys(obj).filter((k) => obj[k] !== undefined).sort();
  return "{" + keys.map((k) => JSON.stringify(k) + ":" + stableStringify(obj[k])).join(",") + "}";
}

export function modelConfigInconsistent(rows: ProviderModel[]): boolean {
  if (rows.length < 2) return false;
  const sig = (r: ProviderModel) =>
    stableStringify([
      r.model_name, r.protocol_type, r.billing_mode, r.quota_day, r.currency,
      r.enable_peak_pricing, r.use_upstream_cost, r.context_window, r.max_output_tokens,
      r.supports_image, r.effort_levels, r.custom_http_headers ?? null, r.compat_options ?? {},
    ]);
  const base = sig(rows[0]);
  return rows.some((r) => sig(r) !== base);
}

export type PriceStatus = { kind: "ok"; currency: string } | { kind: "missing" } | { kind: "inconsistent" };

function priceSignature(r: ProviderModel): string | null {
  const p = r.current_price;
  if (!p) return null;
  return stableStringify([
    p.currency,
    p.effective_at,
    p.peak_hours,
    p.base,
    (p.rates ?? []).map((rate) => ({
      component: rate.component,
      period: rate.period,
      context_min_tokens: rate.context_min_tokens,
      amount_nanos: rate.amount_nanos,
    })),
  ]);
}

export function priceStatus(rows: ProviderModel[]): PriceStatus {
  const sigs = rows.map(priceSignature);
  if (sigs.every((s) => s === null)) return { kind: "missing" };
  if (sigs.some((s) => s === null) || new Set(sigs).size > 1) return { kind: "inconsistent" };
  return { kind: "ok", currency: rows[0].current_price!.currency };
}
