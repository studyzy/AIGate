import { describe, expect, it } from "vitest";

import type { ProviderModel } from "@/api/types";
import { groupByProvider, groupProviderModels, modelConfigInconsistent, priceStatus, uniqueCredentialIds } from "./groups";

function row(over: Partial<ProviderModel>): ProviderModel {
  return {
    id: 1, provider: "openai", model_id: "gpt-4o", model_name: "GPT-4o", url: "https://up/v1",
    credential_id: 1, protocol_type: "openai-completions", billing_mode: "per_token",
    custom_http_headers: null, compat_options: {}, quota_day: -1, enabled: true, currency: "USD",
    enable_peak_pricing: false, use_upstream_cost: true, rpm_limit: 0, tpm_limit: 0,
    context_window: 0, max_output_tokens: 0,
    supports_image: false, effort_levels: [], current_price: null, created_at: "", updated_at: "",
    ...over,
  };
}

describe("provider groups", () => {
  it("groups rows by provider and then by model_id", () => {
    const models = [
      row({ id: 1, credential_id: 1 }),
      row({ id: 2, credential_id: 2 }),
      row({ id: 3, model_id: "gpt-4o-mini", model_name: "Mini", credential_id: 1 }),
    ];
    const groups = groupByProvider(models);
    expect(groups).toHaveLength(1);
    const modelGroups = groupProviderModels(groups[0]);
    expect(modelGroups.map((g) => g.modelId)).toEqual(["gpt-4o", "gpt-4o-mini"]);
    expect(modelGroups[0].rows).toHaveLength(2);
    expect(modelGroups[0].rep.id).toBe(1);
    expect(uniqueCredentialIds(groups[0].models).sort()).toEqual([1, 2]);
  });

  it("detects inconsistent model-level config and price state", () => {
    const rows = [row({ id: 1 }), row({ id: 2 })];
    expect(modelConfigInconsistent(rows)).toBe(false);
    expect(priceStatus(rows)).toEqual({ kind: "missing" });
    const priced = rows.map((r) => ({
      ...r,
      current_price: {
        id: r.id, provider_model_id: r.id, currency: "USD", effective_at: "2026-01-01T00:00:00Z",
        peak_hours: "{}",
        base: { input_nanos: "1000000000", output_nanos: "2000000000", cache_read_nanos: "0", cache_write_nanos: "0" },
        rates: [{ id: r.id, component: "output" as const, period: "peak" as const, context_min_tokens: 0, amount_nanos: "3000000000" }],
        usage_count: 0,
        created_at: "",
      },
    }));
    expect(priceStatus(priced)).toEqual({ kind: "ok", currency: "USD" });
    expect(priceStatus([priced[0], rows[1]])).toEqual({ kind: "inconsistent" });
    expect(modelConfigInconsistent([rows[0], row({ id: 2, context_window: 1000 })])).toBe(true);
    expect(modelConfigInconsistent([
      row({ id: 1, compat_options: { max_retries: 1 } }),
      row({ id: 2, compat_options: { max_retries: 2 } }),
    ])).toBe(true);
    expect(priceStatus([
      priced[0],
      { ...priced[1], current_price: { ...priced[1].current_price!, base: { ...priced[1].current_price!.base, output_nanos: "3000000000" } } },
    ])).toEqual({ kind: "inconsistent" });
    expect(priceStatus([
      priced[0],
      { ...priced[1], current_price: { ...priced[1].current_price!, rates: [{ ...priced[1].current_price!.rates[0], amount_nanos: "4000000000" }] } },
    ])).toEqual({ kind: "inconsistent" });
    expect(priceStatus([
      priced[0],
      { ...priced[1], current_price: { ...priced[1].current_price!, peak_hours: "{\"timezone\":\"UTC\"}" } },
    ])).toEqual({ kind: "inconsistent" });
    expect(priceStatus([
      priced[0],
      { ...priced[1], current_price: { ...priced[1].current_price!, currency: "CNY" } },
    ])).toEqual({ kind: "inconsistent" });
  });

  it("treats logically equal config as consistent regardless of key order or absent defaults", () => {
    expect(modelConfigInconsistent([
      row({ id: 1, compat_options: { max_retries: 1, nested: { a: 1, b: 2 } } }),
      row({ id: 2, compat_options: { nested: { b: 2, a: 1 }, max_retries: 1 } }),
    ])).toBe(false);
    expect(modelConfigInconsistent([
      row({ id: 1, compat_options: undefined }),
      row({ id: 2, compat_options: {} }),
    ])).toBe(false);
    expect(modelConfigInconsistent([
      row({ id: 1, custom_http_headers: null }),
      row({ id: 2, custom_http_headers: undefined }),
    ])).toBe(false);
  });

  it("keeps providers with trailing whitespace in separate groups", () => {
    const groups = groupByProvider([
      row({ id: 1, provider: "openai" }),
      row({ id: 2, provider: "openai " }),
    ]);
    expect(groups.map((g) => g.key)).toEqual(["openai", "openai "]);
    expect(groups.every((g) => g.models.length === 1)).toBe(true);
  });
});
